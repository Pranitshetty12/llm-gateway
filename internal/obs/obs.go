// Package obs holds metrics and tracing. Labels are bounded and never contain
// tenants, keys, prompts or provider text.
package obs

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

var buckets = []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}

// Metrics exported by a gateway.
var (
	Requests = promauto.NewCounterVec(prometheus.CounterOpts{Name: "gateway_requests_total", Help: "Chat requests by outcome code."}, []string{"code"})
	Duration = promauto.NewHistogramVec(prometheus.HistogramOpts{Name: "gateway_request_seconds", Help: "Chat request duration.", Buckets: buckets}, []string{"stream"})
	Attempts = promauto.NewCounterVec(prometheus.CounterOpts{Name: "gateway_attempts_total", Help: "Provider attempts by how their money ended."}, []string{"provider", "outcome"})
	Ledger   = promauto.NewHistogramVec(prometheus.HistogramOpts{Name: "gateway_ledger_seconds", Help: "Ledger call duration.", Buckets: buckets}, []string{"op"})
	Overruns = promauto.NewCounter(prometheus.CounterOpts{Name: "gateway_reservation_exceeded_total", Help: "Charges above the reservation."})
	Cache    = promauto.NewCounterVec(prometheus.CounterOpts{Name: "gateway_cache_total", Help: "Cache lookups."}, []string{"result"})
	Pending  = promauto.NewGauge(prometheus.GaugeOpts{Name: "gateway_ledger_writes_pending", Help: "Ledger writes being retried in the background."})
	Streams  = promauto.NewGauge(prometheus.GaugeOpts{Name: "gateway_active_streams", Help: "Client streams in progress."})
)

// Serve exposes /metrics on an internal address.
func Serve(addr string, pool *pgxpool.Pool, inflight func() int64) {
	promauto.NewGaugeFunc(prometheus.GaugeOpts{Name: "gateway_in_flight", Help: "Requests in flight."}, func() float64 { return float64(inflight()) })
	promauto.NewGaugeFunc(prometheus.GaugeOpts{Name: "gateway_db_conns_acquired", Help: "Database connections in use."}, func() float64 { return float64(pool.Stat().AcquiredConns()) })
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.Handler())
	go (&http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}).ListenAndServe()
}

// Tracing exports spans when an OTLP endpoint is configured. Export is batched
// and asynchronous; a dead collector cannot slow or fail requests.
func Tracing(ctx context.Context, name string) (func(context.Context) error, error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return func(context.Context) error { return nil }, nil
	}
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "llm-gateway"), attribute.String("service.instance.id", name))))
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

// Span starts a span. Without an exporter this is a cheap no-op.
func Span(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return otel.Tracer("llm-gateway").Start(ctx, name, trace.WithAttributes(attrs...))
}

// Op times one ledger call.
func Op(ctx context.Context, op string) (context.Context, func()) {
	start := time.Now()
	ctx, sp := Span(ctx, "ledger."+op)
	return ctx, func() { sp.End(); Ledger.WithLabelValues(op).Observe(time.Since(start).Seconds()) }
}
