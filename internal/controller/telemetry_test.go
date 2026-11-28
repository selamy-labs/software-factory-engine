package controller_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/proto"
)

func TestTelemetryClaimPersistsTheSameCarrierInExistingRecords(t *testing.T) {
	ctx := telemetryContext(t)
	f := newFixture(t)
	f.admit("item-a")
	claim, err := f.c.Claim(ctx)
	if err != nil || claim == nil {
		t.Fatalf("claim: %v %v", claim, err)
	}
	data, _, err := f.state.Get(ctx, controller.JobRequestName("items/item-a", 1))
	if err != nil {
		t.Fatal(err)
	}
	req := &factoryv1.JobRequest{}
	if err := proto.Unmarshal(data, req); err != nil {
		t.Fatal(err)
	}
	item := f.item("item-a")
	if len(req.GetTraceParent()) != 55 || item.GetTraceParent() != req.GetTraceParent() {
		t.Fatalf("missing or inconsistent durable trace context")
	}
	f.assertGlobals()
}

func TestTelemetryInvalidOptionalCarrierDoesNotRefuseObservation(t *testing.T) {
	for _, carrier := range []string{"", "invalid-token", "00-00000000000000000000000000000000-0000000000000000-01"} {
		t.Run(carrier, func(t *testing.T) {
			f := newFixture(t)
			f.admit("item-a")
			f.claim()
			item := f.item("item-a")
			item.TraceParent = carrier
			f.write(item.GetName(), item)
			if _, err := f.c.Observe(telemetryContext(t), item.GetName()); err != nil {
				t.Fatal(err)
			}
			f.assertGlobals()
		})
	}
}

func telemetryContext(t *testing.T) context.Context {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Type", "application/x-protobuf") }))
	t.Cleanup(server.Close)
	config := fmt.Sprintf(`{"enabled":true,"endpoint":%q,"sample_rate":1,"queue_size":32,"batch_size":8,"export_timeout_ms":100,"export_interval_ms":100,"shutdown_timeout_ms":500}`, server.URL)
	ctx, closeTelemetry := telemetry.Boot(context.Background(), func(credentials.Key) string { return config }, "controller", "test-release")
	t.Cleanup(closeTelemetry)
	return ctx
}
