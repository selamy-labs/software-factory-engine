package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

type contextKey struct{}

// Runtime owns private providers: it never replaces global providers,
// propagators or error handlers, and it never consumes OTEL_* configuration.
type Runtime struct {
	config     Config
	traces     *sdktrace.TracerProvider
	metrics    *sdkmetric.MeterProvider
	logs       *sdklog.LoggerProvider
	tracer     trace.Tracer
	logger     otellog.Logger
	count      metric.Int64Counter
	duration   metric.Float64Histogram
	audit      *auditTransport
	offered    atomic.Int64
	ended      atomic.Int64
	emitted    atomic.Int64
	closed     atomic.Bool
	once       sync.Once
	shutdownOK atomic.Bool
}

// Boot is the sole environment boundary. An invalid telemetry configuration
// disables diagnostics and prints a constant, payload-free refusal; business
// behavior is unchanged. Operators must inspect this diagnostic before enabling.
func Boot(ctx context.Context, getenv func(credentials.Key) string, role, release string) (context.Context, func()) {
	var val string
	if getenv != nil {
		val = getenv(credentials.KeyFactoryTelemetryConfig)
	}
	c, err := Parse(val)
	if err != nil {
		return bootRefused(ctx)
	}
	r, err := New(ctx, c, role, release)
	if err != nil {
		return bootRefused(ctx)
	}
	return Bind(ctx, r), func() {
		report := r.Close()
		if r.traces != nil {
			fmt.Fprintf(os.Stderr, "telemetry shutdown: %+v\n", report)
		}
	}
}
func bootRefused(ctx context.Context) (context.Context, func()) {
	fmt.Fprintln(os.Stderr, "telemetry disabled: invalid configuration or SDK initialization")
	return ctx, func() {}
}
func Bind(ctx context.Context, r *Runtime) context.Context {
	return context.WithValue(ctx, contextKey{}, r)
}

// Report distinguishes offered records from receiver acknowledgements. Acks
// prove only OTLP acceptance, never durable retention. Unconfirmed includes
// sampled-out, queued, dropped and failed spans; it is not an exact loss count.
type Report struct {
	SpansOffered             int64
	SpansEnded               int64
	LogsOffered              int64
	Requests                 int64
	AcknowledgedSpans        int64
	AcknowledgedLogs         int64
	AcknowledgedMetricPoints int64
	RejectedRecords          int64
	FailedRequests           int64
	UnconfirmedSpans         int64
	ShutdownComplete         bool
}

func (r *Runtime) Snapshot() Report {
	if r == nil || r.audit == nil {
		return Report{ShutdownComplete: true}
	}
	s := r.audit.snapshot()
	s.SpansOffered = r.offered.Load()
	s.SpansEnded = r.ended.Load()
	s.LogsOffered = r.emitted.Load()
	s.UnconfirmedSpans = max(0, s.SpansEnded-s.AcknowledgedSpans)
	s.ShutdownComplete = r.shutdownOK.Load()
	return s
}

// Close grants all providers one shared, bounded shutdown budget. It never
// returns a business error. SIGKILL has no drain guarantee.
func (r *Runtime) Close() Report {
	if r == nil || r.traces == nil {
		return Report{ShutdownComplete: true}
	}
	r.once.Do(func() {
		r.closed.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), millis(r.config.ShutdownTimeoutMS))
		defer cancel()
		var wg sync.WaitGroup
		var failed atomic.Bool
		for _, close := range []func(context.Context) error{r.traces.Shutdown, r.metrics.Shutdown, r.logs.Shutdown} {
			wg.Add(1)
			go func(f func(context.Context) error) {
				defer wg.Done()
				if f(ctx) != nil {
					failed.Store(true)
				}
			}(close)
		}
		wg.Wait()
		r.shutdownOK.Store(!failed.Load() && ctx.Err() == nil)
	})
	return r.Snapshot()
}

var stages = map[string]bool{"claim": true, "prepare": true, "run": true, "observe": true, "publish": true, "review": true, "model": true}

// Operation accepts no arbitrary attributes, error messages or payload text.
type Operation struct {
	runtime *Runtime
	span    trace.Span
	ctx     context.Context
	stage   string
	start   time.Time
	once    sync.Once
}

// Start uses a fresh trace linked to durable context at process boundaries.
// Invalid context is ignored, never admitted as authority or a business error.
func Start(ctx context.Context, stage, carrier string) (context.Context, *Operation) {
	r, _ := ctx.Value(contextKey{}).(*Runtime)
	if r == nil || r.tracer == nil || r.closed.Load() || !stages[stage] {
		return ctx, &Operation{}
	}
	opts := []trace.SpanStartOption{trace.WithAttributes(stageAttributes(stage)...)}
	if carrier != "" {
		opts = append(opts, boundaryOptions(carrier)...)
	}
	ctx, span := r.tracer.Start(ctx, "factory."+stage, opts...)
	r.offered.Add(1)
	return ctx, &Operation{runtime: r, span: span, ctx: ctx, stage: stage, start: time.Now()}
}
func boundaryOptions(carrier string) []trace.SpanStartOption {
	opts := []trace.SpanStartOption{trace.WithNewRoot()}
	sc := parseCarrier(carrier)
	if sc.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{SpanContext: sc}))
	}
	return opts
}
func (o *Operation) End(err error) { o.EndOK(err == nil) }
func (o *Operation) EndOK(ok bool) {
	if o.runtime == nil {
		return
	}
	o.once.Do(func() { o.finish(ok) })
}
func (o *Operation) finish(ok bool) {
	outcome := "success"
	if !ok {
		outcome = "failure"
		o.span.SetStatus(codes.Error, "stage failed")
	}
	attrs := []attribute.KeyValue{attribute.String("factory.stage", o.stage), attribute.String("factory.outcome", outcome)}
	o.span.SetAttributes(attrs...)
	o.runtime.count.Add(o.ctx, 1, metric.WithAttributes(attrs...))
	o.runtime.duration.Record(o.ctx, time.Since(o.start).Seconds(), metric.WithAttributes(attrs...))
	o.emitLog(outcome)
	o.span.End()
	o.runtime.ended.Add(1)
}
func (o *Operation) emitLog(outcome string) {
	var record otellog.Record
	record.SetTimestamp(time.Now())
	record.SetObservedTimestamp(time.Now())
	record.SetSeverity(otellog.SeverityInfo)
	record.SetBody(attribute.StringValue("factory.stage.complete"))
	record.AddAttributes(attribute.String("factory.stage", o.stage), attribute.String("factory.outcome", outcome))
	o.runtime.logger.Emit(o.ctx, record)
	o.runtime.emitted.Add(1)
}

func parseCarrier(s string) trace.SpanContext {
	if len(s) != 55 || s[:3] != "00-" {
		return trace.SpanContext{}
	}
	ctx := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{"traceparent": s})
	return trace.SpanContextFromContext(ctx)
}

// Carrier carries no baggage, tracestate, request IDs, secrets or authority.
func Carrier(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return ""
	}
	c := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, c)
	return c.Get("traceparent")
}

// LogAttrs supports trace correlation for trusted process logs. It exports no
// log messages; only explicitly constructed stage completion records use OTLP.
func LogAttrs(ctx context.Context) []slog.Attr {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return nil
	}
	return []slog.Attr{slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String())}
}

var errExport = errors.New("telemetry export failed")

func stageAttributes(stage string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{attribute.String("factory.stage", stage)}
	if stage == "model" {
		attrs = append(attrs, attribute.String("gen_ai.operation.name", "invoke_agent"), attribute.String("gen_ai.provider.name", "openrouter"))
	}
	return attrs
}
