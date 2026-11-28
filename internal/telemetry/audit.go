package telemetry

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"

	collectorlog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetric "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// auditTransport has no environment proxy, automatic redirect or SDK retry.
// Rejection messages are stripped before SDK error handling sees them.
type auditTransport struct {
	base   *http.Transport
	mu     sync.Mutex
	report Report
}

func newAuditTransport() *auditTransport {
	return &auditTransport{base: &http.Transport{Proxy: nil, MaxIdleConns: 3, MaxConnsPerHost: 3, MaxIdleConnsPerHost: 3, IdleConnTimeout: 30 * time.Second, ResponseHeaderTimeout: 5 * time.Second}}
}
func (a *auditTransport) snapshot() Report { a.mu.Lock(); defer a.mu.Unlock(); return a.report }
func (a *auditTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(io.LimitReader(req.Body, (1<<20)+1))
	if err != nil {
		return nil, errExport
	}
	req.Body.Close()
	if len(body) > 1<<20 {
		return nil, errExport
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	n, err := requestCount(req.URL.Path, body)
	if err != nil {
		return nil, errExport
	}
	a.mu.Lock()
	a.report.Requests++
	a.mu.Unlock()
	response, err := a.base.RoundTrip(req)
	if err != nil {
		a.failed()
		return nil, errExport
	}
	return a.inspectResponse(req.URL.Path, n, response)
}
func (a *auditTransport) failed() { a.mu.Lock(); a.report.FailedRequests++; a.mu.Unlock() }
func (a *auditTransport) inspectResponse(path string, n int64, r *http.Response) (*http.Response, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, (1<<16)+1))
	r.Body.Close()
	if err != nil || len(data) > 1<<16 {
		a.failed()
		return nil, errExport
	}
	if r.StatusCode != http.StatusOK {
		a.failed()
		r.Body = io.NopCloser(bytes.NewReader(nil))
		r.ContentLength = 0
		return r, nil
	}
	if !protobufResponse(r) {
		a.failed()
		return nil, errExport
	}
	rejected, clean, err := cleanResponse(path, data)
	if err != nil || rejected < 0 || rejected > n {
		a.failed()
		return nil, errExport
	}
	a.acknowledge(path, n-rejected, rejected)
	r.Body = io.NopCloser(bytes.NewReader(clean))
	r.ContentLength = int64(len(clean))
	return r, nil
}
func (a *auditTransport) acknowledge(path string, accepted, rejected int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.report.RejectedRecords += rejected
	switch path {
	case "/v1/traces":
		a.report.AcknowledgedSpans += accepted
	case "/v1/logs":
		a.report.AcknowledgedLogs += accepted
	case "/v1/metrics":
		a.report.AcknowledgedMetricPoints += accepted
	}
}
func requestCount(path string, b []byte) (int64, error) {
	switch path {
	case "/v1/traces":
		return traceCount(b)
	case "/v1/logs":
		return logCount(b)
	case "/v1/metrics":
		return metricCount(b)
	default:
		return 0, errExport
	}
}
func traceCount(b []byte) (int64, error) {
	var req collectortrace.ExportTraceServiceRequest
	if err := proto.Unmarshal(b, &req); err != nil {
		return 0, err
	}
	var n int64
	for _, r := range req.ResourceSpans {
		for _, s := range r.ScopeSpans {
			n += int64(len(s.Spans))
		}
	}
	return n, nil
}
func logCount(b []byte) (int64, error) {
	var req collectorlog.ExportLogsServiceRequest
	if err := proto.Unmarshal(b, &req); err != nil {
		return 0, err
	}
	var n int64
	for _, r := range req.ResourceLogs {
		for _, s := range r.ScopeLogs {
			n += int64(len(s.LogRecords))
		}
	}
	return n, nil
}
func metricCount(b []byte) (int64, error) {
	var req collectormetric.ExportMetricsServiceRequest
	if err := proto.Unmarshal(b, &req); err != nil {
		return 0, err
	}
	var n int64
	for _, r := range req.ResourceMetrics {
		for _, s := range r.ScopeMetrics {
			for _, m := range s.Metrics {
				n += metricPoints(m)
			}
		}
	}
	return n, nil
}
func metricPoints(m *metricpb.Metric) int64 {
	switch d := m.Data.(type) {
	case *metricpb.Metric_Sum:
		return int64(len(d.Sum.DataPoints))
	case *metricpb.Metric_Histogram:
		return int64(len(d.Histogram.DataPoints))
	case *metricpb.Metric_Gauge:
		return int64(len(d.Gauge.DataPoints))
	case *metricpb.Metric_ExponentialHistogram:
		return int64(len(d.ExponentialHistogram.DataPoints))
	default:
		return 0
	}
}
func cleanResponse(path string, b []byte) (int64, []byte, error) {
	switch path {
	case "/v1/traces":
		return cleanTrace(b)
	case "/v1/logs":
		return cleanLog(b)
	case "/v1/metrics":
		return cleanMetric(b)
	default:
		return 0, nil, errExport
	}
}
func cleanTrace(b []byte) (int64, []byte, error) {
	var r collectortrace.ExportTraceServiceResponse
	if err := proto.Unmarshal(b, &r); err != nil {
		return 0, nil, err
	}
	n := r.GetPartialSuccess().GetRejectedSpans()
	if r.PartialSuccess != nil {
		r.PartialSuccess.ErrorMessage = ""
	}
	clean, err := proto.Marshal(&r)
	return n, clean, err
}
func cleanLog(b []byte) (int64, []byte, error) {
	var r collectorlog.ExportLogsServiceResponse
	if err := proto.Unmarshal(b, &r); err != nil {
		return 0, nil, err
	}
	n := r.GetPartialSuccess().GetRejectedLogRecords()
	if r.PartialSuccess != nil {
		r.PartialSuccess.ErrorMessage = ""
	}
	clean, err := proto.Marshal(&r)
	return n, clean, err
}
func cleanMetric(b []byte) (int64, []byte, error) {
	var r collectormetric.ExportMetricsServiceResponse
	if err := proto.Unmarshal(b, &r); err != nil {
		return 0, nil, err
	}
	n := r.GetPartialSuccess().GetRejectedDataPoints()
	if r.PartialSuccess != nil {
		r.PartialSuccess.ErrorMessage = ""
	}
	clean, err := proto.Marshal(&r)
	return n, clean, err
}

func protobufResponse(r *http.Response) bool {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && kind == "application/x-protobuf"
}
