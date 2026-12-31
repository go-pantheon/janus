package service

import (
	"bytes"
	"compress/zlib"
	"testing"

	"github.com/go-pantheon/fabrica-net/xnet"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"github.com/stretchr/testify/require"
)

func buildZlibBomb(t *testing.T, uncompressedSize int) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	require.NoError(t, err)
	zeros := make([]byte, 64<<10)
	remaining := uncompressedSize
	for remaining > 0 {
		n := min(remaining, len(zeros))
		_, err = w.Write(zeros[:n])
		require.NoError(t, err)
		remaining -= n
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestBoundedDecompressAndHandleRejectsBomb(t *testing.T) {
	t.Parallel()

	// Exact boundary (maxRoomRequestBytes = 4 MiB) succeeds.
	atLimit := buildZlibBomb(t, maxRoomRequestBytes)
	got, err := boundedDecompress(atLimit, maxRoomRequestBytes)
	require.NoError(t, err)
	require.Len(t, got, maxRoomRequestBytes)

	// One byte over limit fails cleanly without returning oversized data.
	overOne := buildZlibBomb(t, maxRoomRequestBytes+1)
	got, err = boundedDecompress(overOne, maxRoomRequestBytes)
	require.Error(t, err)
	require.Nil(t, got)
	require.Contains(t, err.Error(), "exceeds limit")

	// 32 MiB bomb rejected cleanly.
	bomb32M := buildZlibBomb(t, 32<<20)
	got, err = boundedDecompress(bomb32M, maxRoomRequestBytes)
	require.Error(t, err)
	require.Nil(t, got)

	// End-to-end Service.Handle rejects a single-frame (<16 KiB) 16 MiB zlib bomb.
	bomb16M := buildZlibBomb(t, 16<<20)
	require.Less(t, len(bomb16M), int(xnet.MaxPackSize))

	s := sessionService(new(sessionClient))
	ss := authenticate(t, s, t.Context(), 17, "blue")
	require.NoError(t, s.OnConnected(t.Context(), ss))

	raw := encode(t, &pkt.Packet{
		Mod:      int32(mod.ModuleID_User),
		Seq:      1,
		Compress: true,
		Data:     bomb16M,
	})
	err = s.Handle(t.Context(), ss, captureManager{c: new(captureTunnel)}, raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds limit")
}
