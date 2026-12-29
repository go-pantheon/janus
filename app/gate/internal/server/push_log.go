package server

import (
	"context"
	"log/slog"
	nethttp "net/http"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/logging"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
)

const (
	pushRequestLogMessage  = "server request"
	pushRecoveryLogMessage = "panic recovered"
	pushLogKindServer      = "server"
	pushLogUnknown         = "unknown"
)

func pushMiddlewareList(rec *slimetric.Recorder, reqLogger, recLogger *slog.Logger) []middleware.Middleware {
	return []middleware.Middleware{
		rec.Middleware(),
		recovery.Recovery(recovery.WithLogger(recLogger)),
		metadata.Server(),
		tracing.Server(),
		metrics.Server(),
		logging.Server(reqLogger),
	}
}

func basePushLogHandler(logger *slog.Logger) slog.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return logger.Handler()
}

func newPushRequestLogger(logger *slog.Logger) *slog.Logger {
	return slog.New(pushRequestLogHandler{next: basePushLogHandler(logger)})
}

func newPushRecoveryLogger(logger *slog.Logger) *slog.Logger {
	return slog.New(pushRecoveryLogHandler{next: basePushLogHandler(logger)})
}

func sanitizePushComponent(component string) string {
	switch component {
	case transport.KindHTTP.String(), transport.KindGRPC.String():
		return component
	default:
		return pushLogUnknown
	}
}

func sanitizePushOperation(operation string) string {
	switch operation {
	case pushv1.OperationPushServicePush:
		return operation
	default:
		return pushLogUnknown
	}
}

func sanitizePushRequestAttr(a slog.Attr) (slog.Attr, bool) {
	val := a.Value.Resolve()
	switch a.Key {
	case "kind":
		if val.Kind() == slog.KindString && val.String() == pushLogKindServer {
			return slog.String("kind", pushLogKindServer), true
		}
		return slog.String("kind", pushLogUnknown), true
	case "component":
		if val.Kind() == slog.KindString {
			return slog.String("component", sanitizePushComponent(val.String())), true
		}
		return slog.String("component", pushLogUnknown), true
	case "operation":
		if val.Kind() == slog.KindString {
			return slog.String("operation", sanitizePushOperation(val.String())), true
		}
		return slog.String("operation", pushLogUnknown), true
	case "code":
		if val.Kind() == slog.KindInt64 {
			return slog.Int64("code", val.Int64()), true
		}
	case "latency":
		if val.Kind() == slog.KindFloat64 {
			return slog.Float64("latency", val.Float64()), true
		}
	}
	return slog.Attr{}, false
}

// pushRequestLogHandler strips request payloads, reasons, errors, and stacks
// emitted by Kratos logging.Server, forwarding only a fixed-message summary.
type pushRequestLogHandler struct {
	next slog.Handler
}

func (h pushRequestLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h pushRequestLogHandler) Handle(ctx context.Context, r slog.Record) error {
	summary := slog.NewRecord(r.Time, r.Level, pushRequestLogMessage, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if safe, ok := sanitizePushRequestAttr(a); ok {
			summary.AddAttrs(safe)
		}
		return true
	})
	return h.next.Handle(ctx, summary)
}

func (h pushRequestLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	safe := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		if filtered, ok := sanitizePushRequestAttr(a); ok {
			safe = append(safe, filtered)
		}
	}
	if len(safe) == 0 {
		return h
	}
	return pushRequestLogHandler{next: h.next.WithAttrs(safe)}
}

func (h pushRequestLogHandler) WithGroup(name string) slog.Handler {
	return pushRequestLogHandler{next: h.next.WithGroup(name)}
}

// pushRecoveryLogHandler drops panic values, requests, and stacks emitted by
// Kratos recovery.Recovery and attaches safe transport summary fields from ctx.
type pushRecoveryLogHandler struct {
	next slog.Handler
}

func (h pushRecoveryLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h pushRecoveryLogHandler) Handle(ctx context.Context, r slog.Record) error {
	component := pushLogUnknown
	operation := pushLogUnknown
	if tr, ok := transport.FromServerContext(ctx); ok {
		component = sanitizePushComponent(tr.Kind().String())
		operation = sanitizePushOperation(tr.Operation())
	}

	summary := slog.NewRecord(r.Time, r.Level, pushRecoveryLogMessage, r.PC)
	summary.AddAttrs(
		slog.String("kind", pushLogKindServer),
		slog.String("component", component),
		slog.String("operation", operation),
		slog.Int64("code", int64(nethttp.StatusInternalServerError)),
	)
	return h.next.Handle(ctx, summary)
}

func (h pushRecoveryLogHandler) WithAttrs([]slog.Attr) slog.Handler {
	return h
}

func (h pushRecoveryLogHandler) WithGroup(name string) slog.Handler {
	return pushRecoveryLogHandler{next: h.next.WithGroup(name)}
}
