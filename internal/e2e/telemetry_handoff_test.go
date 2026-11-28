package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

const telemetryPoison = "POISON_TASK_INPUT_NEVER_EXPORT"

type flowReceiver struct {
	mu     sync.Mutex
	bodies map[string][][]byte
	status int
	server *httptest.Server
}

func newFlowReceiver(t *testing.T, status int) *flowReceiver {
	t.Helper()
	r := &flowReceiver{bodies: map[string][][]byte{}, status: status}
	r.server = httptest.NewServer(http.HandlerFunc(r.receive))
	t.Cleanup(r.server.Close)
	return r
}

func (r *flowReceiver) receive(w http.ResponseWriter, q *http.Request) {
	b, err := io.ReadAll(io.LimitReader(q.Body, 2<<20))
	if err != nil {
		http.Error(w, "read failed", http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.bodies[q.URL.Path] = append(r.bodies[q.URL.Path], b)
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(r.status)
}

// TestTelemetryHandoffPreservesFixtureOutcome exercises real controller,
// publisher and launcher processes. GCS/Batch/GitHub remain simulated ports;
// this is not real-GCS, deployed-worker or model-provider evidence.
func TestTelemetryHandoffPreservesFixtureOutcome(t *testing.T) {
	var baseline []string
	for _, scenario := range []struct {
		name    string
		enabled bool
		status  int
	}{
		{"disabled", false, 200}, {"healthy", true, 200}, {"unavailable", true, 503},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			rec := newFlowReceiver(t, scenario.status)
			w := newWorld(t, evidence)
			w.specText = append(w.specText, []byte("\n"+telemetryPoison+"\n")...)
			shutdown := configureFlowTelemetry(t, w, rec.server.URL, scenario.enabled)
			w.admit()
			driveTelemetryFixture(w)
			shutdown()
			got := flowOutcome(w)
			if baseline == nil {
				baseline = got
			} else if !reflect.DeepEqual(got, baseline) {
				t.Fatalf("telemetry changed business/custody outcome: got %v, baseline %v", got, baseline)
			}
			assertFlowTelemetry(t, w, rec, scenario.enabled)
		})
	}
}

func configureFlowTelemetry(t *testing.T, w *world, endpoint string, enabled bool) func() {
	t.Helper()
	if !enabled {
		return func() {}
	}
	rate := 1.0
	c := telemetry.Config{Enabled: &enabled, Endpoint: endpoint, SampleRate: &rate, QueueSize: 256, BatchSize: 64, ExportTimeoutMS: 100, ExportIntervalMS: 5000, ShutdownTimeoutMS: 1000}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	w.telemetryConfig = string(b)
	getenv := func(key credentials.Key) string {
		if key == credentials.KeyFactoryTelemetryConfig {
			return string(b)
		}
		return ""
	}
	var controllerClose, publisherClose func()
	w.ctx, controllerClose = telemetry.Boot(context.Background(), getenv, "controller", "e2e-v1")
	w.publisherContext, publisherClose = telemetry.Boot(context.Background(), getenv, "publisher", "e2e-v1")
	close := func() { controllerClose(); publisherClose() }
	t.Cleanup(close)
	return close
}

func driveTelemetryFixture(w *world) {
	w.t.Helper()
	for n := 1; n <= maxSteps; n++ {
		w.step(n)
		if w.item().GetState() == factoryv1.Item_STATE_READY {
			return
		}
	}
	w.t.Fatal("fixture did not reach READY")
}

func flowOutcome(w *world) []string {
	w.t.Helper()
	item := w.item()
	w.assertA4()
	w.assertA5A6()
	w.assertA7(w.head())
	w.assertArtifactsWithdrawn()
	completed := w.assertA1()
	out := []string{item.GetState().String(), fmt.Sprint(item.GetEpoch()), fmt.Sprint(len(completed)), fmt.Sprint(w.maxLive), w.pilot().GetActiveItem()}
	for _, a := range item.GetAttempts() {
		out = append(out, fmt.Sprintf("%d/%s/%s/reserved=%d/settled=%d", a.GetEpoch(), a.GetKind(), a.GetOutcome(), a.GetReservedMicros(), a.GetSettledMicros()))
	}
	return out
}

func assertFlowTelemetry(t *testing.T, w *world, r *flowReceiver, enabled bool) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, log := range w.launcherLogs {
		if strings.Contains(log, telemetryPoison) {
			t.Fatal("task payload leaked into launcher log")
		}
	}
	if !enabled {
		if len(r.bodies) != 0 {
			t.Fatal("disabled flow exported")
		}
		return
	}
	for _, path := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		assertFlowBodies(t, path, r.bodies[path])
	}
	assertFlowSpans(t, r.bodies["/v1/traces"])
}

func assertFlowBodies(t *testing.T, path string, bodies [][]byte) {
	t.Helper()
	if len(bodies) == 0 {
		t.Fatalf("no %s from real flow", path)
	}
	for _, b := range bodies {
		if bytes.Contains(b, []byte(telemetryPoison)) {
			t.Fatal("task payload leaked to receiver")
		}
	}
}

type receivedSpan struct {
	service string
	span    *tracepb.Span
}

func decodeFlowSpans(t *testing.T, bodies [][]byte) []receivedSpan {
	t.Helper()
	var out []receivedSpan
	for _, body := range bodies {
		var req collectortrace.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		for _, rs := range req.ResourceSpans {
			out = append(out, resourceFlowSpans(rs)...)
		}
	}
	return out
}

func resourceFlowSpans(rs *tracepb.ResourceSpans) []receivedSpan {
	service := ""
	for _, attr := range rs.GetResource().GetAttributes() {
		if attr.GetKey() == "service.name" {
			service = attr.GetValue().GetStringValue()
		}
	}
	var out []receivedSpan
	for _, scope := range rs.ScopeSpans {
		for _, span := range scope.Spans {
			out = append(out, receivedSpan{service, span})
		}
	}
	return out
}

func assertFlowSpans(t *testing.T, bodies [][]byte) {
	t.Helper()
	spans := decodeFlowSpans(t, bodies)
	seen := map[string]bool{}
	claims := map[string]bool{}
	for _, received := range spans {
		seen[received.service+"/"+received.span.Name] = true
		if received.service == "factory-controller" && received.span.Name == "factory.claim" {
			claims[spanKey(received.span.TraceId, received.span.SpanId)] = true
		}
	}
	for _, name := range []string{"factory-controller/factory.claim", "factory-controller/factory.observe", "factory-publisher/factory.publish", "factory-launcher/factory.prepare", "factory-launcher/factory.run", "factory-launcher/factory.review"} {
		if !seen[name] {
			t.Fatalf("missing real service stage %s: %v", name, seen)
		}
	}
	for _, received := range spans {
		assertFlowLink(t, received, claims)
	}
}

func assertFlowLink(t *testing.T, r receivedSpan, claims map[string]bool) {
	t.Helper()
	if r.service != "factory-launcher" {
		return
	}
	if len(r.span.Links) != 1 {
		t.Fatalf("launcher stage %s did not link to durable request", r.span.Name)
	}
	l := r.span.Links[0]
	if !claims[spanKey(l.TraceId, l.SpanId)] {
		t.Fatalf("launcher stage %s link is not a controller claim", r.span.Name)
	}
	if bytes.Equal(l.TraceId, r.span.TraceId) {
		t.Fatal("launcher reused controller trace rather than starting linked execution")
	}
}

func spanKey(traceID, spanID []byte) string { return fmt.Sprintf("%x/%x", traceID, spanID) }
