package server

import (
	"context"
	"net/http"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func httpFilter(g *admission.Gate) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !g.Enter() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			defer g.Leave()
			next.ServeHTTP(w, r)
		})
	}
}

func unary(g *admission.Gate) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if !g.Enter() {
			return nil, status.Error(codes.Unavailable, "gateway unavailable")
		}
		defer g.Leave()
		return next(ctx, req)
	}
}
