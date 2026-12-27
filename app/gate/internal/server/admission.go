package server

import (
	"context"
	"net/http"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func httpFilter(g *admission.Gate) func(http.Handler) http.Handler {
	return httpFilterWithRecorder(g, slimetric.Default())
}

func httpFilterWithRecorder(g *admission.Gate, rec *slimetric.Recorder) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			if !g.Enter() {
				rec.RecordRejected(slimetric.OpOther, slimetric.ReasonAdmissionClosed, time.Since(start))
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			defer g.Leave()
			next.ServeHTTP(w, r)
		})
	}
}

func unary(g *admission.Gate) grpc.UnaryServerInterceptor {
	return unaryWithRecorder(g, slimetric.Default())
}

func unaryWithRecorder(g *admission.Gate, rec *slimetric.Recorder) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		start := time.Now()
		if !g.Enter() {
			rec.RecordRejected(slimetric.OpOther, slimetric.ReasonAdmissionClosed, time.Since(start))
			return nil, status.Error(codes.Unavailable, "gateway unavailable")
		}
		defer g.Leave()
		return next(ctx, req)
	}
}
