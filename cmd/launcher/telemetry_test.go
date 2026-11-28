package main

import (
	"fmt"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOptionalTraceContextCannotRefuseFixtureWork(t *testing.T) {
	for _, carrier := range []string{"", "untrusted-not-a-traceparent"} {
		t.Run(carrier, func(t *testing.T) {
			r := newRepo(t, true)
			h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeNone)
			h.env["FACTORY_TELEMETRY_CONFIG"] = launcherTelemetryConfig(t)
			h.env["FACTORY_RELEASE"] = "test-release"
			h.req.TraceParent = carrier
			h.render()
			if code := h.run(); code != ExitOK {
				t.Fatalf("exit %d", code)
			}
			if got := h.s.manifest(t).Outcome; got != OutcomeSucceeded {
				t.Fatalf("outcome %s", got)
			}
		})
	}
}

func launcherTelemetryConfig(t *testing.T) string {
	t.Helper()
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Type", "application/x-protobuf") }))
	t.Cleanup(receiver.Close)
	return fmt.Sprintf(`{"enabled":true,"endpoint":%q,"sample_rate":1,"queue_size":32,"batch_size":8,"export_timeout_ms":100,"export_interval_ms":100,"shutdown_timeout_ms":500}`, receiver.URL)
}
