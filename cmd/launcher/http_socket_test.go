package main

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func TestUnixObjectTransportRejectsNonLoopbackURL(t *testing.T) {
	// Arrange
	transport := unixObjectTransport{socket: "/tmp/attempt.sock"}
	request, err := http.NewRequest(http.MethodGet, "http://192.0.2.1/object", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	_, err = transport.RoundTrip(request)

	// Assert
	if err == nil {
		t.Fatal("non-loopback object URL was accepted")
	}
}

func TestUnixObjectTransportRejectsRelativeSocket(t *testing.T) {
	// Arrange
	transport := unixObjectTransport{socket: "relative.sock"}
	request, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/object", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	_, err = transport.RoundTrip(request)

	// Assert
	if err == nil {
		t.Fatal("relative socket was accepted")
	}
}

func TestUnixObjectTransportUsesSocketForLoopbackURL(t *testing.T) {
	// Arrange
	socket := filepath.Join(t.TempDir(), "objects.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := objectClient(socket)

	// Act
	response, err := client.Get("http://127.0.0.1/objects/test")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	// Assert
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d", response.StatusCode)
	}
}
