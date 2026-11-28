package telemetry

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"strings"
)

// SDK spans are accessible through context, so enforce the signal contract
// again at export. Even accidental third-party span annotation cannot export
// prompts, events, arbitrary names, error descriptions or resource attributes.
type safeSpan struct {
	sdktrace.ReadOnlySpan
	resource *resource.Resource
}

func (s safeSpan) Resource() *resource.Resource { return s.resource }
func (s safeSpan) Name() string {
	stage := strings.TrimPrefix(s.ReadOnlySpan.Name(), "factory.")
	if !stages[stage] {
		return "factory.unknown"
	}
	return "factory." + stage
}
func (s safeSpan) Attributes() []attribute.KeyValue {
	var attrs []attribute.KeyValue
	for _, a := range s.ReadOnlySpan.Attributes() {
		if allowed(a) {
			attrs = append(attrs, a)
		}
	}
	return attrs
}
func allowed(a attribute.KeyValue) bool {
	if a.Value.Type() != attribute.STRING {
		return false
	}
	switch a.Key {
	case "factory.stage":
		return stages[a.Value.AsString()]
	case "gen_ai.operation.name":
		return a.Value.AsString() == "invoke_agent"
	case "gen_ai.provider.name":
		return a.Value.AsString() == "openrouter"
	case "factory.outcome":
		return a.Value.AsString() == "success" || a.Value.AsString() == "failure"
	default:
		return false
	}
}
func (s safeSpan) Events() []sdktrace.Event { return nil }
func (s safeSpan) Links() []sdktrace.Link {
	links := s.ReadOnlySpan.Links()
	for i := range links {
		links[i].Attributes = nil
		links[i].SpanContext = links[i].SpanContext.WithTraceState(trace.TraceState{})
	}
	return links
}
func (s safeSpan) Status() sdktrace.Status {
	status := s.ReadOnlySpan.Status()
	status.Description = ""
	if status.Code == codes.Error {
		status.Description = "stage failed"
	}
	return status
}

func (s safeSpan) SpanContext() trace.SpanContext {
	return s.ReadOnlySpan.SpanContext().WithTraceState(trace.TraceState{})
}
