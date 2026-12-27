package slimetric_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type stubTransporter struct {
	op string
}

func (stubTransporter) Kind() transport.Kind            { return transport.KindGRPC }
func (stubTransporter) Endpoint() string                { return "" }
func (s stubTransporter) Operation() string             { return s.op }
func (stubTransporter) RequestHeader() transport.Header { return nil }
func (stubTransporter) ReplyHeader() transport.Header   { return nil }

func gatherMap(t *testing.T, reg *prometheus.Registry) map[string]*dto.MetricFamily {
	t.Helper()
	fams, err := reg.Gather()
	require.NoError(t, err)
	out := make(map[string]*dto.MetricFamily, len(fams))
	for _, f := range fams {
		out[f.GetName()] = f
	}
	return out
}

func TestRecorderConservationCardinalityAndLabelWhitelist(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := slimetric.NewRecorder(reg)

	rec.RecordOK(slimetric.OpHeartbeat, 2*time.Millisecond)
	rec.RecordOK(slimetric.OpRoomForward, 5*time.Millisecond)
	rec.RecordOK(slimetric.OpPlayerForward, 3*time.Millisecond)
	rec.RecordRejected(slimetric.OpRoomForward, slimetric.ReasonRoomBindRejected, 1*time.Millisecond)
	rec.RecordRejected(slimetric.OpOther, slimetric.ReasonAdmissionClosed, 1*time.Millisecond)
	rec.RecordError(slimetric.OpPlayerForward, slimetric.ErrorUnavailable, 4*time.Millisecond)
	// Unknown values must fold to "other", never creating dynamic series.
	rec.RecordOK(slimetric.Op("uid=12345"), time.Millisecond)
	rec.RecordRejected(slimetric.Op("room=999"), slimetric.Reason("custom_leak"), time.Millisecond)
	rec.RecordError(slimetric.Op("session=abc"), slimetric.ErrorClass("raw_err"), time.Millisecond)

	fams := gatherMap(t, reg)
	require.Len(t, fams, 4)

	allowedLabels := map[string]map[string]bool{
		"pantheon_service_requests_total":           {"service": true, "op": true, "outcome": true},
		"pantheon_service_errors_total":             {"service": true, "op": true, "error_class": true},
		"pantheon_service_request_duration_seconds": {"service": true, "op": true},
		"pantheon_service_rejections_total":         {"service": true, "reason": true},
	}

	var totalSeries int
	var reqTotal, reqOK, reqRej, reqErr, errTotal, rejTotal, durCount float64
	for name, fam := range fams {
		allowed := allowedLabels[name]
		require.NotNil(t, allowed, "unexpected metric family %s", name)
		for _, m := range fam.GetMetric() {
			for _, lp := range m.GetLabel() {
				require.True(t, allowed[lp.GetName()], "disallowed label %s on %s", lp.GetName(), name)
				require.False(t, strings.Contains(lp.GetValue(), "12345"))
				require.False(t, strings.Contains(lp.GetValue(), "999"))
				require.False(t, strings.Contains(lp.GetValue(), "abc"))
			}
			switch name {
			case "pantheon_service_requests_total":
				totalSeries++
				v := m.GetCounter().GetValue()
				reqTotal += v
				for _, lp := range m.GetLabel() {
					if lp.GetName() == "outcome" {
						switch lp.GetValue() {
						case "ok":
							reqOK += v
						case "rejected":
							reqRej += v
						case "error":
							reqErr += v
						}
					}
				}
			case "pantheon_service_errors_total":
				totalSeries++
				errTotal += m.GetCounter().GetValue()
			case "pantheon_service_rejections_total":
				totalSeries++
				rejTotal += m.GetCounter().GetValue()
			case "pantheon_service_request_duration_seconds":
				// 11 finite buckets + +Inf + _sum + _count = 14 series per label set
				totalSeries += len(m.GetHistogram().GetBucket()) + 3
				durCount += float64(m.GetHistogram().GetSampleCount())
			}
		}
	}

	require.LessOrEqual(t, totalSeries, 114)
	require.Equal(t, float64(9), reqTotal)
	require.Equal(t, float64(4), reqOK)
	require.Equal(t, float64(3), reqRej)
	require.Equal(t, float64(2), reqErr)
	require.Equal(t, reqTotal, durCount)
	require.Equal(t, reqErr, errTotal)
	require.Equal(t, reqRej, rejTotal)
}

func TestMiddlewareClassificationAndIsolation(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := slimetric.NewRecorder(reg)
	mw := rec.Middleware()

	ctxPush := transport.NewServerContext(t.Context(), stubTransporter{op: pushv1.OperationPushServicePush})
	_, err := mw(func(context.Context, any) (any, error) { return "ok", nil })(ctxPush, nil)
	require.NoError(t, err)

	_, err = mw(func(context.Context, any) (any, error) {
		return nil, kerrors.BadRequest("BAD", "bad")
	})(ctxPush, nil)
	require.Error(t, err)

	_, err = mw(func(context.Context, any) (any, error) {
		return nil, status.Error(codes.Unavailable, "down")
	})(ctxPush, nil)
	require.Error(t, err)

	_, err = mw(func(context.Context, any) (any, error) {
		return nil, kerrors.ServiceUnavailable("DOWN", "backend down")
	})(ctxPush, nil)
	require.Error(t, err)

	_, err = mw(func(context.Context, any) (any, error) {
		return nil, errors.New("boom")
	})(t.Context(), nil)
	require.Error(t, err)

	// Panic inside handler without outer recovery must still be recorded as internal error and re-panicked.
	require.Panics(t, func() {
		_, _ = mw(func(context.Context, any) (any, error) {
			panic("handler exploded")
		})(ctxPush, nil)
	})

	fams := gatherMap(t, reg)
	var reqTotal, durCount, errTotal, rejTotal, errUnavail, errInternal float64
	for _, m := range fams["pantheon_service_requests_total"].GetMetric() {
		reqTotal += m.GetCounter().GetValue()
	}
	for _, m := range fams["pantheon_service_request_duration_seconds"].GetMetric() {
		durCount += float64(m.GetHistogram().GetSampleCount())
	}
	for _, m := range fams["pantheon_service_errors_total"].GetMetric() {
		v := m.GetCounter().GetValue()
		errTotal += v
		for _, lp := range m.GetLabel() {
			if lp.GetName() == "error_class" && lp.GetValue() == "unavailable" {
				errUnavail += v
			}
			if lp.GetName() == "error_class" && lp.GetValue() == "internal" {
				errInternal += v
			}
		}
	}
	for _, m := range fams["pantheon_service_rejections_total"].GetMetric() {
		rejTotal += m.GetCounter().GetValue()
	}
	// 6 calls: 1 ok, 1 BadRequest(rejected), 2 Unavailable(error/unavailable), 1 generic error(internal via Kratos 500), 1 panic(error/internal)
	require.Equal(t, float64(6), reqTotal)
	require.Equal(t, reqTotal, durCount)
	require.Equal(t, float64(1), rejTotal)
	require.Equal(t, float64(4), errTotal)
	require.Equal(t, float64(2), errUnavail)
	require.Equal(t, float64(2), errInternal)
}

func BenchmarkSLIMetrics(b *testing.B) {
	reg := prometheus.NewRegistry()
	rec := slimetric.NewRecorder(reg)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec.RecordOK(slimetric.OpRoomForward, time.Millisecond)
		}
	})
}
