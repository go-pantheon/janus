package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvalidRoomArgs(t *testing.T) {
	t.Parallel()
	require.ErrorContains(t, run([]string{"--resume", "--room", "0"}), "正整数")
	for _, id := range []string{"", "0", "-1", "9223372036854775808", "0x48", "1.2"} {
		require.ErrorContains(t, run([]string{"--room", id, "--addr", "127.0.0.1:1", "--boot", "demo"}), "正整数")
	}
	for _, boot := range []string{"", "bad boot", "x\n"} {
		require.ErrorContains(t, run([]string{"--addr", "127.0.0.1:1", "--boot", boot}), "boot")
	}
	require.ErrorContains(t, run([]string{"--downlink", "--room", "72"}), "--downlink")
	require.ErrorContains(t, run([]string{"--downlink", "--resume"}), "--downlink")
	require.ErrorContains(t, run([]string{"--downlink", "extra"}), "用法")
	require.ErrorContains(t, run([]string{"--downlink", "--unexpected"}), "unexpected")
}

func TestDownlinkMissingSiblingFailsFast(t *testing.T) {
	t.Parallel()
	err := run([]string{"--downlink"})
	require.ErrorContains(t, err, downlinkSiblingName)
}
