package probe

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	playerpb "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roompb "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

type challengeRoom struct {
	roompb.UnimplementedTunnelServiceServer
}

func (challengeRoom) Tunnel(s roompb.TunnelService_TunnelServer) error {
	in, err := s.Recv()
	if err != nil {
		return err
	}
	if !proto.Equal(in, &roompb.TunnelRequest{Data: in.GetData()}) {
		return status.Error(codes.InvalidArgument, "unexpected challenge")
	}
	if _, err := s.Recv(); !errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "missing half-close")
	}
	return s.Send(&roompb.TunnelResponse{Data: []byte("b/current")})
}

type trailerCase struct {
	name     string
	values   []string
	want     outcome
	eligible bool
}

func (tc trailerCase) intercept(service, identity string) grpc.StreamServerInterceptor {
	return func(srv any, s grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		md, _ := metadata.FromIncomingContext(s.Context())
		if ids := md.Get("pantheon-probe"); len(ids) != 1 || ids[0] != identity || len(md.Get(xcontext.CtxUID)) != 0 {
			return status.Error(codes.InvalidArgument, "wrong observer")
		}
		if err := s.SetHeader(metadata.Pairs("pantheon-admission", "b")); err != nil {
			return err
		}
		if len(tc.values) > 0 {
			s.SetTrailer(metadata.MD{"pantheon-admission": tc.values})
		}
		if err := next(srv, s); err != nil {
			return err
		}
		switch tc.name {
		case "bad-status":
			return status.Error(codes.Unavailable, "late tunnel failure")
		case "observer-rejected":
			return status.Error(codes.Aborted, "unconfirmed probe")
		case "second-reply":
			if service == room {
				return s.SendMsg(&roompb.TunnelResponse{})
			}
			return s.SendMsg(&playerpb.TunnelResponse{})
		}
		return nil
	}
}

func TestAdmissionTrailer(t *testing.T) {
	t.Parallel()
	for _, service := range []string{player, room} {
		for _, tc := range []trailerCase{
			{"open", []string{"b"}, healthy, true},
			{"missing", nil, healthy, false},
			{"closed", []string{"closed"}, healthy, false},
			{"other-boot", []string{"a"}, healthy, false},
			{"duplicate", []string{"b", "b"}, healthy, false},
			{"ambiguous", []string{"b", "closed"}, healthy, false},
			{"bad-status", []string{"b"}, failed, false},
			{"observer-rejected", []string{"b"}, unknown, false},
			{"stale-nonce", []string{"b"}, unknown, false},
			{"wrong-boot", []string{"a"}, unknown, false},
			{"second-reply", []string{"b"}, failed, false},
		} {
			t.Run(service+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				identity := "DEV/" + service + "/red/g1/12"
				server := grpc.NewServer(grpc.StreamInterceptor(tc.intercept(service, identity)))
				playerpb.RegisterTunnelServiceServer(server, &challengePlayer{})
				roompb.RegisterTunnelServiceServer(server, challengeRoom{})
				l := bufconn.Listen(1 << 20)
				done := make(chan error, 1)
				go func() { done <- server.Serve(l) }()
				defer func() { server.Stop(); require.NoError(t, <-done) }()
				batch := []target{{addr: "127.0.0.1:9100", boot: "b", nonce: "current"}}
				switch tc.name {
				case "stale-nonce":
					batch[0].nonce = "old"
				case "wrong-boot":
					batch[0].boot = "a"
				}
				dial := grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) })
				challenge(t.Context(), batch, service, "red", identity, dial)
				require.Equal(t, tc.want, batch[0].result)
				votes := 0
				boots := reportBatch(t.Context(), batch, func(v target, ev string) bool {
					require.Equal(t, "b", v.boot)
					require.Equal(t, "b", ev)
					votes++
					return true
				})
				if tc.want == healthy {
					require.Equal(t, 1, votes)
				} else {
					require.Zero(t, votes)
				}
				if tc.eligible {
					require.Len(t, boots, 1)
					require.Positive(t, time.Until(boots["b"]))
					require.LessOrEqual(t, time.Until(boots["b"]), admission.Freshness)
				} else {
					require.Empty(t, boots)
				}
			})
		}
	}
}
