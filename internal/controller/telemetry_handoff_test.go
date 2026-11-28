package controller_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"cloud.google.com/go/storage"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// This exercises the real controller and durable protobuf boundary with a new
// process with the production Store reader over a loopback object server,
// not a live GCS service or the launcher/publisher business binaries.
func TestTelemetryDurableHandoffAcrossProcesses(t *testing.T) {
	receiver := &handoffReceiver{}
	server := httptest.NewServer(receiver)
	defer server.Close()
	dir := t.TempDir()
	config := handoffConfig(server.URL)
	carrier := persistHandoff(t, dir, config)
	runHandoffProcess(t, dir, config)
	// The same decoder must tolerate malformed optional persisted context. It
	// produces independent spans and must not manufacture a link to the claim.
	invalidateHandoff(t, dir)
	runHandoffProcess(t, dir, config)
	receiver.assertLinks(t, carrier)
}

func persistHandoff(t *testing.T, dir, config string) string {
	t.Helper()
	ctx, closeTelemetry := telemetry.Boot(context.Background(), func(credentials.Key) string { return config }, "controller", "test-release")
	f := newFixture(t)
	f.admit("item-a")
	claim, err := f.c.Claim(ctx)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	persistStoreObject(t, f, controller.JobRequestName("items/item-a", 1), filepath.Join(dir, "request.binpb"))
	persistStoreObject(t, f, "items/item-a", filepath.Join(dir, "item.binpb"))
	closeTelemetry() // The child must not depend on this provider or its context.
	f.assertGlobals()
	return f.item("item-a").GetTraceParent()
}

func persistStoreObject(t *testing.T, f *fixture, object, filename string) {
	t.Helper()
	data, _, err := f.state.Get(context.Background(), object)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runHandoffProcess(t *testing.T, dir, config string) {
	t.Helper()
	objectServer := handoffObjectServer(t, dir)
	defer objectServer.Close()
	command := exec.Command(os.Args[0], "-test.run=^TestTelemetryHandoffChild$", "-test.count=1")
	command.Env = append(os.Environ(), "FACTORY_HANDOFF_CHILD="+dir, "FACTORY_HANDOFF_CONFIG="+config, "FACTORY_HANDOFF_STORE="+objectServer.URL)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("fresh process: %v\n%s", err, output)
	}
}

func TestTelemetryHandoffChild(t *testing.T) {
	dir := os.Getenv("FACTORY_HANDOFF_CHILD")
	if dir == "" {
		t.Skip("subprocess helper")
	}
	req := &factoryv1.JobRequest{}
	item := &factoryv1.Item{}
	readStoredHandoff(t, "request.binpb", req)
	readStoredHandoff(t, "item.binpb", item)
	if req.GetItem() != item.GetName() || req.GetEpoch() != item.GetEpoch() {
		t.Fatal("serialized business identity changed")
	}
	childOperation(os.Getenv("FACTORY_HANDOFF_CONFIG"), "launcher", "run", req.GetTraceParent())
	childOperation(os.Getenv("FACTORY_HANDOFF_CONFIG"), "publisher", "publish", item.GetTraceParent())
}

func childOperation(config, role, stage, carrier string) {
	ctx, closeTelemetry := telemetry.Boot(context.Background(), func(credentials.Key) string { return config }, role, "test-release")
	_, operation := telemetry.Start(ctx, stage, carrier)
	operation.End(nil)
	closeTelemetry()
}

func readHandoff(t *testing.T, filename string, message proto.Message) {
	t.Helper()
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(data, message); err != nil {
		t.Fatal(err)
	}
}

func invalidateHandoff(t *testing.T, dir string) {
	t.Helper()
	req := &factoryv1.JobRequest{}
	item := &factoryv1.Item{}
	readHandoff(t, filepath.Join(dir, "request.binpb"), req)
	readHandoff(t, filepath.Join(dir, "item.binpb"), item)
	req.TraceParent, item.TraceParent = "invalid-untrusted-context", "invalid-untrusted-context"
	writeHandoff(t, filepath.Join(dir, "request.binpb"), req)
	writeHandoff(t, filepath.Join(dir, "item.binpb"), item)
}

func writeHandoff(t *testing.T, filename string, message proto.Message) {
	t.Helper()
	data, err := proto.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func handoffConfig(endpoint string) string {
	return fmt.Sprintf(`{"enabled":true,"endpoint":%q,"sample_rate":1,"queue_size":32,"batch_size":8,"export_timeout_ms":500,"export_interval_ms":100,"shutdown_timeout_ms":1000}`, endpoint)
}

type handoffReceiver struct {
	mu          sync.Mutex
	spans       []*tracepb.Span
	decodeError error
}

func (r *handoffReceiver) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Content-Type", "application/x-protobuf")
	if request.URL.Path != "/v1/traces" {
		return
	}
	data, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	decoded := &collectortrace.ExportTraceServiceRequest{}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := proto.Unmarshal(data, decoded); err != nil {
		r.decodeError = err
		http.Error(w, "decode", http.StatusBadRequest)
		return
	}
	r.spans = append(r.spans, handoffSpans(decoded)...)
}

func handoffSpans(request *collectortrace.ExportTraceServiceRequest) []*tracepb.Span {
	var spans []*tracepb.Span
	for _, resource := range request.GetResourceSpans() {
		for _, scope := range resource.GetScopeSpans() {
			spans = append(spans, scope.GetSpans()...)
		}
	}
	return spans
}

func (r *handoffReceiver) assertLinks(t *testing.T, carrier string) {
	t.Helper()
	parts := strings.Split(carrier, "-")
	if len(parts) != 4 {
		t.Fatalf("persisted carrier missing: %q", carrier)
	}
	traceID, _ := hex.DecodeString(parts[1])
	spanID, _ := hex.DecodeString(parts[2])
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.decodeError != nil {
		t.Fatal(r.decodeError)
	}
	groups := map[string][]*tracepb.Span{}
	for _, span := range r.spans {
		groups[span.GetName()] = append(groups[span.GetName()], span)
	}
	claims := groups["factory.claim"]
	if len(claims) != 1 {
		t.Fatalf("claim exports %d", len(claims))
	}
	if !bytes.Equal(claims[0].GetTraceId(), traceID) || !bytes.Equal(claims[0].GetSpanId(), spanID) {
		t.Fatal("stored context differs from real controller claim")
	}
	assertStageLinks(t, groups["factory.run"], traceID, spanID)
	assertStageLinks(t, groups["factory.publish"], traceID, spanID)
}

func assertStageLinks(t *testing.T, spans []*tracepb.Span, traceID, spanID []byte) {
	t.Helper()
	if len(spans) != 2 {
		t.Fatalf("stage exports %d, want linked and invalid-context trials", len(spans))
	}
	linked := 0
	for _, span := range spans {
		if len(span.GetParentSpanId()) != 0 || bytes.Equal(span.GetTraceId(), traceID) {
			t.Fatal("restart span reused ended trace as its parent")
		}
		linked += matchingLinks(t, span, traceID, spanID)
	}
	if linked != 1 {
		t.Fatalf("matching links %d, want exactly one; malformed context must be ignored", linked)
	}
}

func matchingLinks(t *testing.T, span *tracepb.Span, traceID, spanID []byte) int {
	t.Helper()
	if len(span.GetLinks()) == 0 {
		return 0
	}
	if len(span.GetLinks()) != 1 {
		t.Fatal("unexpected link count")
	}
	link := span.GetLinks()[0]
	if !bytes.Equal(link.GetTraceId(), traceID) || !bytes.Equal(link.GetSpanId(), spanID) {
		t.Fatal("wrong persisted causal link")
	}
	return 1
}

// The restarted process reads through the production GCS Store adapter and
// Google client. A loopback object server serves persisted bytes; cloud bucket
// semantics remain the separate store contract/live qualification, not this test.
func handoffObjectServer(t *testing.T, dir string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/handoff/")
		if name != "request.binpb" && name != "item.binpb" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Goog-Generation", "1")
		w.Header().Set("X-Goog-Metageneration", "1")
		http.ServeFile(w, r, filepath.Join(dir, name))
	}))
}
func readStoredHandoff(t *testing.T, name string, message proto.Message) {
	t.Helper()
	ctx := context.Background()
	client, err := storage.NewClient(ctx, option.WithEndpoint(os.Getenv("FACTORY_HANDOFF_STORE")+"/storage/v1/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	data, gen, err := store.NewGCS(client, "handoff").Get(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if gen != 1 {
		t.Fatalf("generation=%d", gen)
	}
	if err := proto.Unmarshal(data, message); err != nil {
		t.Fatal(err)
	}
}
