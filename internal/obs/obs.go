// Package obs holds stewrd's Prometheus metrics and tracing helpers.
//
// Metrics are package-level and registered in Registry; servers expose them through their own
// handler (see server.MetricsHandler), adding per-server collectors.
package obs

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Registry holds every stewrd metric, plus the Go runtime and process collectors.
var Registry = prometheus.NewRegistry()

var (
	HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "stewrd_http_requests_total", Help: "HTTP requests by route pattern, method and status code.",
	}, []string{"route", "method", "code"})
	HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "stewrd_http_request_duration_seconds", Help: "HTTP request latency by route pattern.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"route", "method"})
	CheckpointBytes = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "stewrd_checkpoint_bytes", Help: "Size of checkpoints the CLI sent (full, verbatim or delta), after decompression.",
		Buckets: prometheus.ExponentialBuckets(1024, 4, 10), // 1 KiB .. 256 MiB
	}, []string{"kind"})
	KeyCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "stewrd_key_service_calls_total", Help: "Wrap/unwrap calls to key providers, by result (ok or error).",
	}, []string{"provider", "op", "result"})
	BlobCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "stewrd_blob_calls_total", Help: "Checkpoint store calls, by result (ok or error).",
	}, []string{"op", "result"})
	LeaseExpiries = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "stewrd_lease_expiries_total", Help: "Operations abandoned because their lease expired (the CLI went away).",
	})
	LiveConnections = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "stewrd_live_view_connections", Help: "Open live-view streams in the web console.",
	})
	RateLimited = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "stewrd_rate_limited_total", Help: "Requests rejected with 429, by limit (token, ip or sign-in).",
	}, []string{"limit"})
)

func init() {
	Registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		HTTPRequests, HTTPDuration, CheckpointBytes, KeyCalls, BlobCalls, LeaseExpiries, LiveConnections, RateLimited)
}

// Tracer is stewrd's tracer. It uses the global provider, so it's a no-op until one is set up.
func Tracer() trace.Tracer { return otel.Tracer("stewrd") }

// Span starts a span; end it with End(err).
func Span(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, *Ended) {
	ctx, s := Tracer().Start(ctx, name, trace.WithAttributes(attrs...))
	return ctx, &Ended{s}
}

type Ended struct{ s trace.Span }

// End records err (if any) on the span and ends it. It returns "ok" or "error" for metric labels.
func (e *Ended) End(err error) string {
	defer e.s.End()
	if err != nil {
		e.s.RecordError(err)
		e.s.SetStatus(codes.Error, err.Error())
		return "error"
	}
	return "ok"
}
