package main

import (
	"crypto/ed25519"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var testCredentials = sync.OnceValues(issueCredentials)

func TestLocalTickets(t *testing.T) {
	t.Parallel()
	c, err := testCredentials()
	require.NoError(t, err)
	require.False(t, c.serverKey.Equal(c.clientKey.Public()))
	data := []byte("roomdemo")
	require.NoError(t, security.VerifyECDHCliPubKey(data, ed25519.Sign(c.clientKey, data)))
	sig, err := security.SignECDHSvrPubKey(data)
	require.NoError(t, err)
	require.True(t, ed25519.Verify(c.serverKey, data, sig))
	for i, uid := range [...]int64{17, 82} {
		raw, err := security.DecryptAccountToken(c.tickets[i])
		require.NoError(t, err)
		var token gate.AuthToken
		require.NoError(t, proto.Unmarshal(raw, &token))
		require.Equal(t, uid, token.AccountId)
		require.Equal(t, "blue", token.Color)
		require.NotEmpty(t, token.Rand)
		require.Greater(t, token.Timeout, time.Now().Unix())
		require.LessOrEqual(t, token.Timeout, time.Now().Add(time.Minute).Unix())
	}
}
