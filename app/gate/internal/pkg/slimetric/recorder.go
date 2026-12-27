// Package slimetric exposes low-cardinality SLI metrics for Janus Gate on the
// existing /metrics endpoint. Gate TCP/WS metrics measure ingress/forward
// admission only (never downstream business completion or end-to-end latency),
// and continuation fragments are excluded from request/error/latency counts.
package slimetric

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const serviceName = "gate"

type Op string

const (
	OpHeartbeat     Op = "heartbeat"
	OpRoomForward   Op = "room_forward"
	OpPlayerForward Op = "player_forward"
	OpPush          Op = "push"
	OpOther         Op = "other"
)

type Outcome string

const (
	OutcomeOK       Outcome = "ok"
	OutcomeRejected Outcome = "rejected"
	OutcomeError    Outcome = "error"
)

type Reason string

const (
	ReasonAdmissionClosed  Reason = "admission_closed"
	ReasonRoomBindRejected Reason = "room_bind_rejected"
	ReasonInvalidPacket    Reason = "invalid_packet"
	ReasonOther            Reason = "other"
)

type ErrorClass string

const (
	ErrorInternal    ErrorClass = "internal"
	ErrorTimeout     ErrorClass = "timeout"
	ErrorUnavailable ErrorClass = "unavailable"
	ErrorInvalid     ErrorClass = "invalid"
	ErrorOther       ErrorClass = "other"
)

var (
	allOps = [...]Op{OpHeartbeat, OpRoomForward, OpPlayerForward, OpPush, OpOther}
	allRej = [...]Reason{ReasonAdmissionClosed, ReasonRoomBindRejected, ReasonInvalidPacket, ReasonOther}
	allErr = [...]ErrorClass{ErrorInternal, ErrorTimeout, ErrorUnavailable, ErrorInvalid, ErrorOther}

	durationBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0}

	defaultOnce sync.Once
	defaultRec  *Recorder
)

type opSlot struct {
	reqOK  prometheus.Counter
	reqRej prometheus.Counter
	reqErr prometheus.Counter
	dur    prometheus.Observer
	errs   [len(allErr)]prometheus.Counter
}

// Recorder holds pre-bound Prometheus collectors for zero-allocation hot-path updates.
type Recorder struct {
	ops  [len(allOps)]opSlot
	rejs [len(allRej)]prometheus.Counter
}

// Default returns the process-wide singleton registered once on prometheus.DefaultRegisterer.
func Default() *Recorder {
	defaultOnce.Do(func() {
		defaultRec = NewRecorder(prometheus.DefaultRegisterer)
	})
	return defaultRec
}

// NewRecorder creates and registers a fresh Recorder on reg (use prometheus.NewRegistry in tests).
func NewRecorder(reg prometheus.Registerer) *Recorder {
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pantheon_service_requests_total",
		Help: "Total logical gateway ingress/forward and control requests by op and outcome.",
	}, []string{"service", "op", "outcome"})
	errVec := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pantheon_service_errors_total",
		Help: "Total gateway errors by op and error_class.",
	}, []string{"service", "op", "error_class"})
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "pantheon_service_request_duration_seconds",
		Help:    "In-process gateway admission/forward duration in seconds by op.",
		Buckets: durationBuckets,
	}, []string{"service", "op"})
	rejections := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pantheon_service_rejections_total",
		Help: "Total gateway rejections by bounded reason.",
	}, []string{"service", "reason"})

	if reg != nil {
		reg.MustRegister(requests, errVec, duration, rejections)
	}

	r := &Recorder{}
	for i, op := range allOps {
		opStr := string(op)
		slot := &r.ops[i]
		slot.reqOK = requests.WithLabelValues(serviceName, opStr, string(OutcomeOK))
		slot.reqRej = requests.WithLabelValues(serviceName, opStr, string(OutcomeRejected))
		slot.reqErr = requests.WithLabelValues(serviceName, opStr, string(OutcomeError))
		slot.dur = duration.WithLabelValues(serviceName, opStr)
		for j, cls := range allErr {
			slot.errs[j] = errVec.WithLabelValues(serviceName, opStr, string(cls))
		}
	}
	for i, reason := range allRej {
		r.rejs[i] = rejections.WithLabelValues(serviceName, string(reason))
	}
	return r
}

func opIndex(op Op) int {
	switch op {
	case OpHeartbeat:
		return 0
	case OpRoomForward:
		return 1
	case OpPlayerForward:
		return 2
	case OpPush:
		return 3
	default:
		return 4
	}
}

func reasonIndex(reason Reason) int {
	switch reason {
	case ReasonAdmissionClosed:
		return 0
	case ReasonRoomBindRejected:
		return 1
	case ReasonInvalidPacket:
		return 2
	default:
		return 3
	}
}

func errIndex(cls ErrorClass) int {
	switch cls {
	case ErrorInternal:
		return 0
	case ErrorTimeout:
		return 1
	case ErrorUnavailable:
		return 2
	case ErrorInvalid:
		return 3
	default:
		return 4
	}
}

func (r *Recorder) RecordOK(op Op, d time.Duration) {
	slot := &r.ops[opIndex(op)]
	slot.reqOK.Inc()
	slot.dur.Observe(d.Seconds())
}

func (r *Recorder) RecordRejected(op Op, reason Reason, d time.Duration) {
	slot := &r.ops[opIndex(op)]
	slot.reqRej.Inc()
	r.rejs[reasonIndex(reason)].Inc()
	slot.dur.Observe(d.Seconds())
}

func (r *Recorder) RecordError(op Op, cls ErrorClass, d time.Duration) {
	slot := &r.ops[opIndex(op)]
	slot.reqErr.Inc()
	slot.errs[errIndex(cls)].Inc()
	slot.dur.Observe(d.Seconds())
}

// Middleware records Kratos HTTP/gRPC control-plane requests (PushService and other).
func (r *Recorder) Middleware() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			op := OpOther
			if tr, ok := transport.FromServerContext(ctx); ok {
				if isPushOperation(tr.Operation()) {
					op = OpPush
				}
			}
			start := time.Now()
			recorded := false
			defer func() {
				if !recorded {
					r.RecordError(op, ErrorInternal, time.Since(start))
				}
			}()
			reply, err := next(ctx, req)
			elapsed := time.Since(start)
			recorded = true
			if err == nil {
				r.RecordOK(op, elapsed)
				return reply, nil
			}
			if reason, rejected := classifyControlRejection(err); rejected {
				r.RecordRejected(op, reason, elapsed)
			} else {
				r.RecordError(op, ClassifyError(err), elapsed)
			}
			return reply, err
		}
	}
}

func isPushOperation(operation string) bool {
	return operation == pushv1.OperationPushServicePush ||
		strings.HasPrefix(operation, "/gate.service.push.v1.PushService/")
}

func classifyControlRejection(err error) (Reason, bool) {
	// Entry admission closure (503/Unavailable) is already handled by httpFilter/unary
	// before entering Middleware; post-admission 503/Unavailable must classify as ErrorUnavailable.
	if se := kerrors.FromError(err); se != nil {
		switch int(se.Code) {
		case http.StatusBadRequest:
			return ReasonInvalidPacket, true
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
			return ReasonOther, true
		}
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.InvalidArgument:
			return ReasonInvalidPacket, true
		case codes.Unauthenticated, codes.PermissionDenied, codes.ResourceExhausted:
			return ReasonOther, true
		}
	}
	return "", false
}

// ClassifyError maps an error into a bounded low-cardinality ErrorClass.
func ClassifyError(err error) ErrorClass {
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorTimeout
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.DeadlineExceeded:
			return ErrorTimeout
		case codes.Unavailable:
			return ErrorUnavailable
		case codes.InvalidArgument:
			return ErrorInvalid
		case codes.Internal:
			return ErrorInternal
		}
	}
	if se := kerrors.FromError(err); se != nil {
		switch int(se.Code) {
		case http.StatusRequestTimeout, http.StatusGatewayTimeout:
			return ErrorTimeout
		case http.StatusServiceUnavailable:
			return ErrorUnavailable
		case http.StatusBadRequest:
			return ErrorInvalid
		case http.StatusInternalServerError:
			return ErrorInternal
		}
	}
	return ErrorOther
}
