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
		require.Equal(t, demoSID, token.ServerId)
		require.Equal(t, demoLocation, token.Location)
		require.Equal(t, demoColor, token.Color)
		require.NotEmpty(t, token.Rand)
		require.Greater(t, token.Timeout, time.Now().Unix())
		require.LessOrEqual(t, token.Timeout, time.Now().Add(time.Minute).Unix())
	}
}

func TestIssuePositiveTicketValidation(t *testing.T) {
	t.Parallel()
	c, err := testCredentials()
	require.NoError(t, err)

	for _, tc := range []struct {
		uid   int64
		sid   int64
		color string
	}{
		{uid: 17, sid: 1, color: demoColor},
		{uid: 18, sid: 2, color: demoColor},
		{uid: 21, sid: 5, color: "green"},
		{uid: 1114368, sid: 7, color: demoColor},
	} {
		ticket, err := c.issuePositiveTicket(tc.uid, tc.sid, tc.color)
		require.NoError(t, err)
		raw, err := security.DecryptAccountToken(ticket)
		require.NoError(t, err)
		var token gate.AuthToken
		require.NoError(t, proto.Unmarshal(raw, &token))
		require.Equal(t, tc.uid, token.AccountId)
		require.Equal(t, tc.sid, token.ServerId)
		require.Equal(t, demoLocation, token.Location)
		require.Equal(t, tc.color, token.Color)
		require.EqualValues(t, 1, token.Status)
		require.NotEmpty(t, token.Rand)
		require.Greater(t, token.Timeout, time.Now().Unix())
	}

	var nilCreds *credentials
	_, err = nilCreds.issuePositiveTicket(17, 1, demoColor)
	require.Error(t, err)
	_, err = (&credentials{}).issuePositiveTicket(17, 1, demoColor)
	require.Error(t, err)

	for _, tc := range []struct {
		name  string
		uid   int64
		sid   int64
		color string
	}{
		{name: "zero_uid", uid: 0, sid: 1, color: demoColor},
		{name: "negative_uid", uid: -1, sid: 1, color: demoColor},
		{name: "zero_sid", uid: 17, sid: 0, color: demoColor},
		{name: "negative_sid", uid: 17, sid: -7, color: demoColor},
		{name: "empty_color", uid: 17, sid: 1, color: ""},
		{name: "uppercase_color", uid: 17, sid: 1, color: "BLUE"},
		{name: "leading_digit_color", uid: 17, sid: 1, color: "1blue"},
		{name: "space_color", uid: 17, sid: 1, color: "bad color"},
		{name: "too_long_color", uid: 17, sid: 1, color: "a01234567890123456789012345678901"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := c.issuePositiveTicket(tc.uid, tc.sid, tc.color)
			require.Error(t, err)
		})
	}
}
