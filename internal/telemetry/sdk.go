package telemetry

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	loghttp "go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	metrichttp "go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	tracehttp "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/exemplar"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// New creates no exporters when disabled. Identity comes only from the trusted
// command boundary. Resource environment detectors and global providers are not used.
func New(ctx context.Context, c Config, role, release string) (*Runtime, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	r := &Runtime{config: c}
	if !*c.Enabled {
		return r, nil
	}
	if ambientPresent() {
		return nil, errors.New("ambient OTEL configuration refused")
	}
	if err := validIdentity(role, release); err != nil {
		return nil, err
	}
	res := resource.NewSchemaless(attribute.String("service.name", "factory-"+role), attribute.String("service.version", release), attribute.String("factory.config.digest", c.digest()))
	r.audit = newAuditTransport()
	client := &http.Client{Transport: r.audit, Timeout: millis(c.ExportTimeoutMS), CheckRedirect: func(*http.Request, []*http.Request) error { return errExport }}
	if err := r.initProviders(ctx, res, client); err != nil {
		return nil, err
	}
	r.tracer = r.traces.Tracer("factory.telemetry")
	r.logger = r.logs.Logger("factory.telemetry")
	meter := r.metrics.Meter("factory.telemetry")
	var err error
	r.count, err = meter.Int64Counter("factory.stage.completed")
	if err != nil {
		return nil, err
	}
	r.duration, err = meter.Float64Histogram("factory.stage.duration", metric.WithUnit("s"))
	return r, err
}
func validIdentity(role, release string) error {
	if role != "controller" && role != "launcher" && role != "publisher" {
		return errors.New("invalid telemetry service")
	}
	if !identityPattern.MatchString(release) {
		return errors.New("invalid telemetry release")
	}
	return nil
}
func (r *Runtime) initProviders(ctx context.Context, res *resource.Resource, client *http.Client) error {
	t, err := r.traceExporter(ctx, client)
	if err != nil {
		return err
	}
	m, err := r.metricExporter(ctx, client)
	if err != nil {
		_ = t.Shutdown(ctx)
		return err
	}
	l, err := r.logExporter(ctx, client)
	if err != nil {
		_ = t.Shutdown(ctx)
		_ = m.Shutdown(ctx)
		return err
	}
	c := r.config
	r.traces = sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithSampler(sdktrace.TraceIDRatioBased(*c.SampleRate)), sdktrace.WithRawSpanLimits(sdktrace.SpanLimits{AttributeValueLengthLimit: 128, AttributeCountLimit: 8, EventCountLimit: 0, LinkCountLimit: 1, AttributePerEventCountLimit: 0, AttributePerLinkCountLimit: 0}), sdktrace.WithBatcher(safeTrace{SpanExporter: t, resource: res}, sdktrace.WithMaxQueueSize(c.QueueSize), sdktrace.WithMaxExportBatchSize(c.BatchSize), sdktrace.WithBatchTimeout(millis(c.ExportIntervalMS)), sdktrace.WithExportTimeout(millis(c.ExportTimeoutMS))))
	r.metrics = sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithCardinalityLimit(32), sdkmetric.WithExemplarFilter(exemplar.AlwaysOffFilter), sdkmetric.WithReader(sdkmetric.NewPeriodicReader(safeMetric{m}, sdkmetric.WithInterval(millis(c.ExportIntervalMS)), sdkmetric.WithTimeout(millis(c.ExportTimeoutMS)))))
	r.logs = sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithAttributeCountLimit(8), sdklog.WithAttributeValueLengthLimit(128), sdklog.WithProcessor(sdklog.NewBatchProcessor(safeLog{l}, sdklog.WithMaxQueueSize(c.QueueSize), sdklog.WithExportMaxBatchSize(c.BatchSize), sdklog.WithExportInterval(millis(c.ExportIntervalMS)), sdklog.WithExportTimeout(millis(c.ExportTimeoutMS)))))
	return nil
}
func (r *Runtime) traceExporter(ctx context.Context, client *http.Client) (sdktrace.SpanExporter, error) {
	c := r.config
	return tracehttp.New(ctx, tracehttp.WithEndpointURL(strings.TrimRight(c.Endpoint, "/")+"/v1/traces"), tracehttp.WithEncoding(tracehttp.EncodingProtobuf), tracehttp.WithHeaders(map[string]string{}), tracehttp.WithCompression(tracehttp.NoCompression), tracehttp.WithRetry(tracehttp.RetryConfig{Enabled: false}), tracehttp.WithTimeout(millis(c.ExportTimeoutMS)), tracehttp.WithMaxRequestSize(1<<20), tracehttp.WithMaxResponseSize(1<<16), tracehttp.WithHTTPClient(client))
}
func (r *Runtime) metricExporter(ctx context.Context, client *http.Client) (sdkmetric.Exporter, error) {
	c := r.config
	return metrichttp.New(ctx, metrichttp.WithEndpointURL(strings.TrimRight(c.Endpoint, "/")+"/v1/metrics"), metrichttp.WithHeaders(map[string]string{}), metrichttp.WithCompression(metrichttp.NoCompression), metrichttp.WithRetry(metrichttp.RetryConfig{Enabled: false}), metrichttp.WithTimeout(millis(c.ExportTimeoutMS)), metrichttp.WithMaxRequestSize(1<<20), metrichttp.WithMaxResponseSize(1<<16), metrichttp.WithHTTPClient(client), metrichttp.WithTemporalitySelector(func(sdkmetric.InstrumentKind) metricdata.Temporality { return metricdata.DeltaTemporality }))
}
func (r *Runtime) logExporter(ctx context.Context, client *http.Client) (sdklog.Exporter, error) {
	c := r.config
	return loghttp.New(ctx, loghttp.WithEndpointURL(strings.TrimRight(c.Endpoint, "/")+"/v1/logs"), loghttp.WithHeaders(map[string]string{}), loghttp.WithCompression(loghttp.NoCompression), loghttp.WithRetry(loghttp.RetryConfig{Enabled: false}), loghttp.WithTimeout(millis(c.ExportTimeoutMS)), loghttp.WithMaxRequestSize(1<<20), loghttp.WithMaxResponseSize(1<<16), loghttp.WithHTTPClient(client))
}

// Exporter errors contain no receiver-supplied text, URLs or headers. SDK error
// handling therefore cannot leak an error body through the default logger.
type safeTrace struct {
	sdktrace.SpanExporter
	resource *resource.Resource
}

func (s safeTrace) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	safe := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, span := range spans {
		safe[i] = safeSpan{ReadOnlySpan: span, resource: s.resource}
	}
	if s.SpanExporter.ExportSpans(ctx, safe) != nil {
		return errExport
	}
	return nil
}

type safeMetric struct{ sdkmetric.Exporter }

func (s safeMetric) Export(ctx context.Context, m *metricdata.ResourceMetrics) error {
	if s.Exporter.Export(ctx, m) != nil {
		return errExport
	}
	return nil
}

type safeLog struct{ sdklog.Exporter }

func (s safeLog) Export(ctx context.Context, records []sdklog.Record) error {
	if s.Exporter.Export(ctx, records) != nil {
		return errExport
	}
	return nil
}

// ambientPresent refuses ambiguous SDK configuration before constructors can
// consume or log untrusted OTEL_* values. No environment is mutated.
func ambientPresent() bool {
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "OTEL_") {
			return true
		}
	}
	return false
}
