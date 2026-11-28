package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

// httpDoer is the one HTTP method the launcher uses.
type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// unixObjectTransport accepts only HTTP loopback capability URLs and sends
// them through the attempt socket. It never falls back to the network.
type unixObjectTransport struct {
	socket string
}

func (t unixObjectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ip := net.ParseIP(req.URL.Hostname())
	if req.URL.Scheme != "http" || ip == nil || !ip.IsLoopback() || !filepath.IsAbs(t.socket) || filepath.Clean(t.socket) != t.socket {
		return nil, fmt.Errorf("invalid local object transport")
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", t.socket)
	}, DisableKeepAlives: true}
	return transport.RoundTrip(req)
}

func objectClient(socket string) *http.Client {
	client := &http.Client{Timeout: 10 * time.Minute}
	if socket != "" {
		client.Transport = unixObjectTransport{socket: socket}
	}
	return client
}

// statusError is a non-2xx response. It never carries the URL.
type statusError struct {
	method string
	code   int
}

func (e *statusError) Error() string { return fmt.Sprintf("%s: http %d", e.method, e.code) }

// fetch GETs a signed URL and returns the body (up to maxBody bytes).
func fetch(ctx context.Context, client httpDoer, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("get: invalid url")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get: transport error")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, &statusError{http.MethodGet, resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("get: read body")
	}
	return data, nil
}

// maxBody bounds any object the launcher reads (the source bundle is the
// largest).
const maxBody = 2 << 30

// The controller's signer (internal/gcp.Signer) signs every PUT URL with
// `x-goog-content-length-range: 0,{DefaultMaxUploadBytes}`; Cloud Storage
// refuses an upload that does not send exactly that header, or whose body
// is larger. The literal is repeated here rather than imported so the
// launcher does not link the GCP adapters.
const (
	contentLengthRangeHeader = "x-goog-content-length-range"
	maxUploadBytes           = 64 << 20
)

// contentLengthRange is the header value every PUT sends.
var contentLengthRange = fmt.Sprintf("0,%d", maxUploadBytes)

// put uploads data to a signed URL. A body over maxUploadBytes is refused
// here, since Cloud Storage would refuse it anyway.
func put(ctx context.Context, client httpDoer, url, contentType string, data []byte) error {
	if len(data) > maxUploadBytes {
		return fmt.Errorf("put: %d bytes exceeds the %d-byte upload bound", len(data), maxUploadBytes)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("put: invalid url")
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(contentLengthRangeHeader, contentLengthRange)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("put: transport error")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return &statusError{http.MethodPut, resp.StatusCode}
	}
	return nil
}
