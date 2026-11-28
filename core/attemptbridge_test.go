package core

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAttemptBridgeServesScopedCapability(t *testing.T) {
	// Arrange
	signer, _, objects := localObjectsFixture(t)
	name := "attempts/job-1/1/manifest.json"
	if _, err := objects.Put(context.Background(), name, []byte("ok"), 0); err != nil {
		t.Fatal(err)
	}
	address, err := signer.SignedURL(name, http.MethodGet, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "objects.sock")
	bridge, err := signer.OpenAttemptBridge(socket, "job-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	go func() { _ = bridge.Serve() }()
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}

	// Act
	response, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	// Assert
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
}

func TestAttemptBridgeRejectsPublicSocketDirectory(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}

	// Act
	_, err := signer.OpenAttemptBridge(filepath.Join(dir, "unsafe.sock"), "job-1", 1)

	// Assert
	if err == nil {
		t.Fatal("public socket directory accepted")
	}
}

func TestAttemptBridgeRemovesSocketOnClose(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "objects.sock")
	bridge, err := signer.OpenAttemptBridge(socket, "job-1", 1)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	if err := bridge.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = os.Stat(socket)

	// Assert
	if !os.IsNotExist(err) {
		t.Fatalf("socket remains after close: %v", err)
	}
}

func TestAttemptBridgeRejectsRelativeSocket(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)

	// Act
	_, err := signer.OpenAttemptBridge("relative.sock", "job-1", 1)

	// Assert
	if err == nil {
		t.Fatal("relative path accepted")
	}
}

func TestAttemptBridgeRejectsInvalidAttempt(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)

	// Act
	_, err := signer.OpenAttemptBridge(filepath.Join(t.TempDir(), "objects.sock"), "../bad", 1)

	// Assert
	if err == nil {
		t.Fatal("invalid attempt accepted")
	}
}

func TestAttemptBridgeRejectsOccupiedSocketPath(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "objects.sock")
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}

	// Act
	_, err := signer.OpenAttemptBridge(path, "job-1", 1)

	// Assert
	if err == nil {
		t.Fatal("occupied socket path accepted")
	}
}
