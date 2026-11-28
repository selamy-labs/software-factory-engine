package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	collectorlog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetric "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

type receiver struct {
	server  *httptest.Server
	mu      sync.Mutex
	bodies  map[string][][]byte
	status  atomic.Int64
	delay   atomic.Int64
	partial atomic.Bool
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{bodies: map[string][][]byte{}}
	r.status.Store(200)
	r.server = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.server.Close)
	return r
}
func (r *receiver) serve(w http.ResponseWriter, q *http.Request) {
	b, _ := io.ReadAll(q.Body)
	r.mu.Lock()
	r.bodies[q.URL.Path] = append(r.bodies[q.URL.Path], b)
	r.mu.Unlock()
	time.Sleep(time.Duration(r.delay.Load()))
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(int(r.status.Load()))
	if r.partial.Load() {
		_, _ = w.Write(r.partialBody(q.URL.Path))
		return
	}
	if r.status.Load() != 200 {
		_, _ = io.WriteString(w, "POISON_RECEIVER_SECRET")
	}
}
func (r *receiver) partialBody(path string) []byte {
	var m proto.Message
	switch path {
	case "/v1/traces":
		m = &collectortrace.ExportTraceServiceResponse{PartialSuccess: &collectortrace.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: "POISON_RECEIVER_SECRET"}}
	case "/v1/logs":
		m = &collectorlog.ExportLogsServiceResponse{PartialSuccess: &collectorlog.ExportLogsPartialSuccess{RejectedLogRecords: 1, ErrorMessage: "POISON_RECEIVER_SECRET"}}
	default:
		m = &collectormetric.ExportMetricsServiceResponse{PartialSuccess: &collectormetric.ExportMetricsPartialSuccess{RejectedDataPoints: 1, ErrorMessage: "POISON_RECEIVER_SECRET"}}
	}
	b, _ := proto.Marshal(m)
	return b
}
func (r *receiver) all(path string) [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.bodies[path]...)
}
func testConfig(endpoint string) Config {
	on := true
	sample := 1.0
	return Config{Enabled: &on, Endpoint: endpoint, SampleRate: &sample, QueueSize: 64, BatchSize: 16, ExportTimeoutMS: 100, ExportIntervalMS: 5000, ShutdownTimeoutMS: 1000}
}
func newRuntime(t *testing.T, c Config) *Runtime {
	t.Helper()
	r, err := New(context.Background(), c, "controller", "sha256:abc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}
func emit(r *Runtime, stage, carrier string) string {
	ctx, span := Start(Bind(context.Background(), r), stage, carrier)
	next := Carrier(ctx)
	span.End(nil)
	return next
}
func traces(t *testing.T, r *receiver) []*tracepb.Span {
	t.Helper()
	var spans []*tracepb.Span
	for _, body := range r.all("/v1/traces") {
		var req collectortrace.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		for _, rs := range req.ResourceSpans {
			for _, scope := range rs.ScopeSpans {
				spans = append(spans, scope.Spans...)
			}
		}
	}
	return spans
}
func TestRealOTLPThreeSignalsAndLink(t *testing.T) {
	rec := newReceiver(t)
	r := newRuntime(t, testConfig(rec.server.URL))
	parent := emit(r, "claim", "")
	emit(r, "run", parent)
	ctx, op := Start(Bind(context.Background(), r), "publish", parent)
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("prompt", "POISON_PROMPT"))
	trace.SpanFromContext(ctx).SetName("POISON_NAME")
	trace.SpanFromContext(ctx).AddEvent("POISON_EVENT")
	op.End(errors.New("POISON_ISSUE_SIGNED_URL_TOKEN"))
	if len(LogAttrs(ctx)) != 2 {
		t.Fatal("missing correlation")
	}
	report := r.Close()
	if report.AcknowledgedSpans != 3 || report.AcknowledgedLogs != 3 || report.AcknowledgedMetricPoints < 2 {
		t.Fatalf("incomplete receiver proof: %+v", report)
	}
	spans := traces(t, rec)
	if len(spans) != 3 {
		t.Fatalf("got %d spans", len(spans))
	}
	assertLinked(t, spans)
	assertSignalsSafe(t, rec)
}
func assertLinked(t *testing.T, spans []*tracepb.Span) {
	t.Helper()
	root := spans[0]
	for _, s := range spans[1:] {
		if len(s.Links) != 1 {
			t.Fatalf("%s: no durable link", s.Name)
		}
		if !bytes.Equal(s.Links[0].TraceId, root.TraceId) || !bytes.Equal(s.Links[0].SpanId, root.SpanId) {
			t.Fatal("wrong link")
		}
		if bytes.Equal(s.TraceId, root.TraceId) {
			t.Fatal("boundary reused trace root")
		}
	}
}
func assertSignalsSafe(t *testing.T, r *receiver) {
	t.Helper()
	assertNoPoison(t, r)
	var logs collectorlog.ExportLogsServiceRequest
	if err := proto.Unmarshal(r.all("/v1/logs")[0], &logs); err != nil {
		t.Fatal(err)
	}
	record := logs.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if len(record.TraceId) != 16 || len(record.SpanId) != 8 {
		t.Fatal("logs lack trace correlation")
	}
	var metrics collectormetric.ExportMetricsServiceRequest
	if err := proto.Unmarshal(r.all("/v1/metrics")[0], &metrics); err != nil {
		t.Fatal(err)
	}
	if got := logs.ResourceLogs[0].Resource.Attributes[0].Key; got == "" {
		t.Fatal("resource missing")
	}
}
func TestReceiverFailureRecoveryNoReplay(t *testing.T) {
	for _, code := range []int{400, 401, 429, 503} {
		t.Run(http.StatusText(code), func(t *testing.T) { testRecovery(t, code) })
	}
}
func testRecovery(t *testing.T, code int) {
	rec := newReceiver(t)
	rec.status.Store(int64(code))
	r := newRuntime(t, testConfig(rec.server.URL))
	emit(r, "claim", "")
	_ = r.traces.ForceFlush(context.Background())
	_ = r.logs.ForceFlush(context.Background())
	failed := r.Snapshot()
	if failed.FailedRequests < 2 {
		t.Fatalf("failure hidden: %+v", failed)
	}
	rec.status.Store(200)
	emit(r, "observe", "")
	report := r.Close()
	if report.AcknowledgedSpans != 1 || report.SpansEnded != 2 || report.UnconfirmedSpans != 1 {
		t.Fatalf("replay or loss hidden: %+v", report)
	}
	if len(traces(t, rec)) != 2 {
		t.Fatal("SDK retried rejected batch")
	}
}
func TestPartialRejectionAccounting(t *testing.T) {
	rec := newReceiver(t)
	rec.partial.Store(true)
	r := newRuntime(t, testConfig(rec.server.URL))
	emit(r, "claim", "")
	s := r.Close()
	if s.RejectedRecords < 2 || s.AcknowledgedSpans != 0 || s.UnconfirmedSpans != 1 {
		t.Fatalf("false acceptance: %+v", s)
	}
}
func TestSaturationAndBoundedShutdown(t *testing.T) {
	rec := newReceiver(t)
	rec.delay.Store(int64(200 * time.Millisecond))
	c := testConfig(rec.server.URL)
	c.QueueSize = 1
	c.BatchSize = 1
	c.ExportTimeoutMS = 30
	c.ShutdownTimeoutMS = 40
	r := newRuntime(t, c)
	start := time.Now()
	for range 2000 {
		emit(r, "run", "")
	}
	if time.Since(start) > time.Second {
		t.Fatal("business path blocked on saturated receiver")
	}
	start = time.Now()
	s := r.Close()
	if time.Since(start) > 300*time.Millisecond {
		t.Fatal("unbounded shutdown")
	}
	if s.UnconfirmedSpans == 0 {
		t.Fatal("loss hidden")
	}
}
func TestDisabledAndAmbientIsolation(t *testing.T) {
	rec := newReceiver(t)
	for _, key := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"} {
		t.Setenv(key, rec.server.URL+"/POISON")
	}
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=POISON,factory.config.digest=POISON")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	t.Setenv("OTEL_SDK_DISABLED", "true")
	c, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	r := newRuntime(t, c)
	emit(r, "claim", "")
	r.Close()
	if len(rec.all("/v1/traces")) != 0 {
		t.Fatal("disabled export")
	}
	if _, err := New(context.Background(), testConfig(rec.server.URL), "controller", "v1"); err == nil {
		t.Fatal("ambient config accepted")
	}
	ctx, close := Boot(context.Background(), func(credentials.Key) string { b, _ := json.Marshal(testConfig(rec.server.URL)); return string(b) }, "controller", "v1")
	defer close()
	_, op := Start(ctx, "claim", "")
	op.End(nil)
	if len(rec.all("/v1/traces")) != 0 {
		t.Fatal("refused ambient config exported")
	}

}
func TestSamplingZeroAndMalformedCarrier(t *testing.T) {
	rec := newReceiver(t)
	c := testConfig(rec.server.URL)
	zero := 0.0
	c.SampleRate = &zero
	r := newRuntime(t, c)
	emit(r, "run", strings.Repeat("POISON", 1000))
	s := r.Close()
	if s.AcknowledgedSpans != 0 || s.AcknowledgedLogs != 1 || s.UnconfirmedSpans != 1 {
		t.Fatalf("explicit zero ignored: %+v", s)
	}
}
func TestConfigRefusesAmbiguity(t *testing.T) {
	invalid := []string{`null`, `{}`, `{"enabled":null}`, `{"enabled":false,"Enabled":true}`, `{"enabled":false,"enabled":true}`, `{"enabled":false} {}`, `{"enabled":false,"secret":"POISON"}`, `{"enabled":true}`, `{"enabled":false,"queue_size":1}`}
	for _, raw := range invalid {
		if _, err := Parse(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{"", `{"enabled":false}`} {
		if _, err := Parse(raw); err != nil {
			t.Error(err)
		}
	}
	c := testConfig("http://127.0.0.1:4318")
	raw, _ := json.Marshal(c)
	alias := strings.Replace(string(raw), `"enabled":true`, `"enabled":false,"Enabled":true`, 1)
	if _, err := Parse(alias); err == nil {
		t.Fatal("case alias bypassed explicit false")
	}
	if _, err := Parse(string(raw)); err != nil {
		t.Fatal(err)
	}
}
func TestConfigBoundsAndIdentity(t *testing.T) {
	for _, endpoint := range []string{"ftp://localhost", "http://a:b@localhost", "http://localhost/path", "http://localhost?secret=x", "http://localhost#fragment"} {
		c := testConfig(endpoint)
		if c.validate() == nil {
			t.Errorf("accepted %s", endpoint)
		}
	}
	c := testConfig("http://localhost")
	c.QueueSize = 0
	if c.validate() == nil {
		t.Fatal("zero queue accepted")
	}
	if validIdentity("POISON", "v1") == nil {
		t.Fatal("untrusted role accepted")
	}
}

// TestCollectorSmoke is explicitly opt-in and uses only the operator-supplied
// local viewer. The default test suite never contacts an external collector.
func TestCollectorSmoke(t *testing.T) {
	endpoint := os.Getenv("FACTORY_TEST_COLLECTOR")
	if endpoint == "" {
		t.Skip("local collector smoke not requested")
	}
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatal("smoke requires loopback")
	}
	r := newRuntime(t, testConfig(endpoint))
	parent := emit(r, "claim", "")
	emit(r, "run", parent)
	emit(r, "publish", parent)
	s := r.Close()
	if s.AcknowledgedSpans != 3 || s.AcknowledgedLogs != 3 || s.AcknowledgedMetricPoints < 2 {
		t.Fatalf("collector incomplete: %+v", s)
	}
	t.Logf("collector acknowledgement: %+v", s)
}

func TestWrongContentTypeNotAcknowledged(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(200)
	}))
	defer server.Close()
	runtime := newRuntime(t, testConfig(server.URL))
	emit(runtime, "claim", "")
	s := runtime.Close()
	if s.AcknowledgedSpans != 0 || s.FailedRequests == 0 {
		t.Fatalf("HTTP success claimed as OTLP acceptance: %+v", s)
	}
}

func assertNoPoison(t *testing.T, r *receiver) {
	t.Helper()
	for _, path := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		assertSignalClean(t, r, path)
	}
}
func assertSignalClean(t *testing.T, r *receiver, path string) {
	t.Helper()
	all := r.all(path)
	if len(all) == 0 {
		t.Fatalf("missing %s", path)
	}
	for _, b := range all {
		if bytes.Contains(b, []byte("POISON")) {
			t.Fatalf("payload leak in %s", path)
		}
	}
}

func TestTraceStateAndArbitraryAnnotationsNeverExport(t *testing.T) {
	rec := newReceiver(t)
	r := newRuntime(t, testConfig(rec.server.URL))
	state, _ := trace.ParseTraceState("secret=POISON_TRACE_STATE")
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled, TraceState: state})
	ctx := trace.ContextWithSpanContext(Bind(context.Background(), r), parent)
	ctx, op := Start(ctx, "model", "")
	trace.SpanFromContext(ctx).AddLink(trace.Link{SpanContext: parent, Attributes: []attribute.KeyValue{attribute.String("prompt", "POISON_LINK")}})
	op.End(nil)
	r.Close()
	assertNoPoison(t, rec)
}
func TestMalformedAmbientEnvironmentNeverConstructsSDK(t *testing.T) {
	rec := newReceiver(t)
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "POISON_MALFORMED")
	if _, err := New(context.Background(), testConfig(rec.server.URL), "controller", "v1"); err == nil {
		t.Fatal("malformed ambient config accepted")
	}
	if len(rec.all("/v1/traces")) != 0 {
		t.Fatal("SDK exported")
	}
}
func TestConfigOnlyEndpointChange(t *testing.T) {
	first, second := newReceiver(t), newReceiver(t)
	for _, rec := range []*receiver{first, second} {
		r := newRuntime(t, testConfig(rec.server.URL))
		emit(r, "claim", "")
		if r.Close().AcknowledgedSpans != 1 {
			t.Fatal("endpoint change ignored")
		}
	}
	if len(traces(t, first)) != 1 || len(traces(t, second)) != 1 {
		t.Fatal("endpoint ignored")
	}
}
func BenchmarkStageDisabled(b *testing.B) {
	for b.Loop() {
		_, op := Start(context.Background(), "claim", "")
		op.End(nil)
	}
}
func BenchmarkStageEnabled(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	runtime, err := New(context.Background(), testConfig(server.URL), "controller", "benchmark")
	if err != nil {
		b.Fatal(err)
	}
	defer runtime.Close()
	ctx := Bind(context.Background(), runtime)
	b.ResetTimer()
	for b.Loop() {
		_, op := Start(ctx, "claim", "")
		op.End(nil)
	}
}

func TestBootLifecycleAndConfigRefusal(t *testing.T) {
	rec := newReceiver(t)
	raw, _ := json.Marshal(testConfig(rec.server.URL))
	ctx, closeRuntime := Boot(context.Background(), func(credentials.Key) string { return string(raw) }, "controller", "release-v1")
	_, op := Start(ctx, "claim", "")
	op.End(nil)
	closeRuntime()
	if len(traces(t, rec)) != 1 {
		t.Fatal("composition root failed to export")
	}
	_, closeInvalid := Boot(context.Background(), func(credentials.Key) string { return "POISON_INVALID_CONFIG" }, "controller", "release-v1")
	closeInvalid()
	if len(LogAttrs(context.Background())) != 0 {
		t.Fatal("invalid context acquired IDs")
	}
}
func TestConfigAllBounds(t *testing.T) {
	changes := []func(*Config){
		func(c *Config) { c.Enabled = nil }, func(c *Config) { c.SampleRate = nil }, func(c *Config) { v := -.1; c.SampleRate = &v }, func(c *Config) { v := 1.1; c.SampleRate = &v },
		func(c *Config) { c.BatchSize = c.QueueSize + 1 }, func(c *Config) { c.ExportTimeoutMS = 0 }, func(c *Config) { c.ShutdownTimeoutMS = 5001 }, func(c *Config) { c.Endpoint = "http://[invalid" },
	}
	for _, change := range changes {
		c := testConfig("http://localhost")
		change(&c)
		if _, err := New(context.Background(), c, "controller", "v1"); err == nil {
			t.Error("invalid typed config accepted")
		}
	}
	invalid := []string{`{"enabled":false,"shutdown_timeout_ms":1}`, `{"enabled":false,"sample_rate":0}`, `{"enabled":true,"queue_size":"bad"}`, `{"enabled":`, strings.Repeat("x", 4097)}
	for _, raw := range invalid {
		if _, err := Parse(raw); err == nil {
			t.Errorf("invalid JSON config accepted")
		}
	}
	if _, err := New(context.Background(), testConfig("http://localhost"), "controller", ""); err == nil {
		t.Fatal("missing build identity accepted")
	}
}
func TestMalformedReceiverResponses(t *testing.T) {
	for _, body := range [][]byte{{0xff}, bytes.Repeat([]byte{'x'}, (1<<16)+1)} {
		t.Run(string(body[:1]), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-protobuf")
				_, _ = w.Write(body)
			}))
			defer server.Close()
			runtime := newRuntime(t, testConfig(server.URL))
			emit(runtime, "claim", "")
			s := runtime.Close()
			if s.AcknowledgedSpans != 0 || s.FailedRequests == 0 {
				t.Fatalf("malformed response acknowledged: %+v", s)
			}
		})
	}
}
func TestOutageDoesNotBlockStage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	endpoint := server.URL
	server.Close()
	runtime := newRuntime(t, testConfig(endpoint))
	emit(runtime, "claim", "")
	s := runtime.Close()
	if s.FailedRequests == 0 || s.UnconfirmedSpans != 1 {
		t.Fatalf("outage hidden: %+v", s)
	}
}
