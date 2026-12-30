package main

import (
	"bytes"
	"strings"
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
	for _, badDownlink := range [][]string{
		{"-downlink"},
		{"--downlink=true"},
		{"--downlink=false"},
		{"--downlink=1"},
		{"--downlink", "--downlink"},
		{"--downlink", "--"},
		{"--downlink", "--help"},
		{"--downlink", "-h"},
		{"--help", "--downlink"},
		{"-h", "--downlink"},
		{"-downlink", "--help"},
		{"--help", "-downlink"},
		{"--downlink=false", "--help"},
		{"--downlink=true", "-h"},
		{"--help", "--downlink=false"},
		{"-h", "--downlink=true"},
	} {
		var out bytes.Buffer
		require.ErrorContains(t, runWithOutput(badDownlink, &out), "用法: janus-room --downlink", "args=%v", badDownlink)
		require.Empty(t, out.String(), "args=%v", badDownlink)
	}

	require.ErrorContains(t, run([]string{"--downlink-discovery", "--room", "72"}), "--downlink-discovery")
	require.ErrorContains(t, run([]string{"--downlink-discovery", "--resume"}), "--downlink-discovery")
	require.ErrorContains(t, run([]string{"--downlink-discovery", "--downlink"}), "--downlink-discovery")
	require.ErrorContains(t, run([]string{"--downlink", "--downlink-discovery"}), "--downlink-discovery")
	require.ErrorContains(t, run([]string{"--downlink-discovery", "--guild", "setup", "--addr", "127.0.0.1:1", "--boot", "demo"}), "--downlink-discovery")
	require.ErrorContains(t, run([]string{"--downlink-discovery", "extra"}), "用法")
	require.ErrorContains(t, run([]string{"--downlink-discovery", "--unexpected"}), "unexpected")
	for _, badDiscovery := range [][]string{
		{"-downlink-discovery"},
		{"--downlink-discovery=true"},
		{"--downlink-discovery=false"},
		{"--downlink-discovery=1"},
		{"--downlink-discovery", "--downlink-discovery"},
		{"--downlink-discovery", "--"},
		{"--downlink-discovery", "--help"},
		{"--downlink-discovery", "-h"},
		{"--help", "--downlink-discovery"},
		{"-h", "--downlink-discovery"},
		{"-downlink-discovery", "--help"},
		{"--help", "-downlink-discovery"},
		{"--downlink-discovery=false", "--help"},
		{"--downlink-discovery=true", "-h"},
		{"--help", "--downlink-discovery=false"},
		{"-h", "--downlink-discovery=true"},
	} {
		var out bytes.Buffer
		require.ErrorContains(t, runWithOutput(badDiscovery, &out), "用法: janus-room --downlink-discovery", "args=%v", badDiscovery)
		require.Empty(t, out.String(), "args=%v", badDiscovery)
	}

	for _, helpArg := range []string{"--help", "-h"} {
		var out bytes.Buffer
		require.NoError(t, runWithOutput([]string{helpArg}, &out), "arg=%s", helpArg)
		helpText := out.String()
		require.Contains(t, helpText, "janus-room --downlink\n")
		require.Contains(t, helpText, "janus-room --downlink-discovery\n")
		for _, tok := range strings.Fields(helpText) {
			require.NotEqual(t, "-downlink", tok)
			require.NotEqual(t, "-downlink-discovery", tok)
		}
	}
	require.ErrorContains(t, run([]string{"--guild", "invalid", "--addr", "127.0.0.1:1", "--boot", "demo"}), "setup|approve|restore")
	require.ErrorContains(t, run([]string{"--guild", "", "--addr", "127.0.0.1:1", "--boot", "demo"}), "setup|approve|restore")
	require.ErrorContains(t, run([]string{"--guild", "setup", "--room", "72", "--addr", "127.0.0.1:1", "--boot", "demo"}), "--guild")
	require.ErrorContains(t, run([]string{"--guild", "setup", "--resume", "--addr", "127.0.0.1:1", "--boot", "demo"}), "--guild")
	require.ErrorContains(t, run([]string{"--guild", "setup", "--addr", "127.0.0.1:1", "--boot", "demo", "extra"}), "用法")
	require.Error(t, run([]string{"--guild", "setup", "--addr", "192.0.2.1:9000", "--boot", "demo"}))
	require.Error(t, run([]string{"--guild", "setup", "--addr", "127.0.0.1:1"}))

	require.ErrorContains(t, run([]string{"--guild-health", "--room", "72", "--addr", "127.0.0.1:1", "--boot", "demo"}), "--guild-health")
	require.ErrorContains(t, run([]string{"--guild-health", "--resume", "--addr", "127.0.0.1:1", "--boot", "demo"}), "--guild-health")
	require.ErrorContains(t, run([]string{"--guild-health", "--guild", "setup", "--addr", "127.0.0.1:1", "--boot", "demo"}), "--guild-health")
	require.ErrorContains(t, run([]string{"--guild-health", "--addr", "127.0.0.1:1", "--boot", "demo", "extra"}), "用法")
	require.Error(t, run([]string{"--guild-health", "--addr", "192.0.2.1:9000", "--boot", "demo"}))
	require.Error(t, run([]string{"--guild-health", "--addr", "127.0.0.1:1"}))

	require.ErrorContains(t, run([]string{"--client-frames", "--room", "72"}), "--client-frames")
	require.ErrorContains(t, run([]string{"--client-frames", "--downlink"}), "--client-frames")
	require.ErrorContains(t, run([]string{"--client-frames", "--downlink-discovery"}), "--client-frames")
	require.ErrorContains(t, run([]string{"--client-frames", "--guild", "setup", "--addr", "127.0.0.1:1", "--boot", "demo"}), "--client-frames")
	require.ErrorContains(t, run([]string{"--client-frames", "--guild-health", "--addr", "127.0.0.1:1", "--boot", "demo"}), "--client-frames")
	require.ErrorContains(t, run([]string{"--client-frames", "extra"}), "用法")
	require.ErrorContains(t, run([]string{"--client-frames", "--unexpected"}), "unexpected")
}

func TestDownlinkMissingSiblingFailsFast(t *testing.T) {
	t.Parallel()
	err := run([]string{"--downlink"})
	require.ErrorContains(t, err, downlinkSiblingName)
}

func TestDownlinkDiscoveryMissingSiblingFailsFast(t *testing.T) {
	t.Parallel()
	err := run([]string{"--downlink-discovery"})
	require.ErrorContains(t, err, downlinkSiblingName)
}
