package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/store"
)

type brokenObjects struct{ store.Store }

func (s brokenObjects) Get(context.Context, string) ([]byte, int64, error) {
	return nil, 0, errors.New("storage unavailable")
}
func (s brokenObjects) Put(context.Context, string, []byte, int64) (int64, error) {
	return 0, errors.New("storage unavailable")
}

type failedWriteObjects struct{ store.Store }

func (s failedWriteObjects) Put(context.Context, string, []byte, int64) (int64, error) {
	return 0, errors.New("write failed")
}

func TestLocalObjectsRejectInvalidCapabilities(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)
	// Act
	_, invalidMethod := signer.SignedURL("item", http.MethodDelete, time.Now().Add(time.Minute))
	_, expired := signer.SignedURL("item", http.MethodGet, time.Now().Add(-time.Minute))
	_, empty := signer.SignedURL("", http.MethodGet, time.Now().Add(time.Minute))
	// Assert
	if invalidMethod == nil || expired == nil || empty == nil {
		t.Fatalf("method=%v expired=%v empty=%v", invalidMethod, expired, empty)
	}
}

func TestLocalObjectsRejectMalformedPathsAndUnsupportedMethods(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)
	bad := httptest.NewRecorder()
	method := httptest.NewRecorder()
	// Act
	signer.ServeHTTP(bad, httptest.NewRequest(http.MethodGet, "/elsewhere", nil))
	signer.serveObject(method, httptest.NewRequest(http.MethodDelete, "/", nil), "item")
	// Assert
	if bad.Code != http.StatusNotFound || method.Code != http.StatusMethodNotAllowed {
		t.Fatalf("bad=%d method=%d", bad.Code, method.Code)
	}
}

func TestLocalObjectsPropagateStorageErrors(t *testing.T) {
	// Arrange
	broken := brokenObjects{Store: store.NewMemory()}
	signer := &LocalObjects{store: broken, maxBytes: 100}
	read := httptest.NewRecorder()
	write := httptest.NewRecorder()
	// Act
	signer.getObject(read, httptest.NewRequest(http.MethodGet, "/", nil), "item")
	signer.putObject(write, httptest.NewRequest(http.MethodPut, "/", strings.NewReader("value")), "item")
	// Assert
	if read.Code != http.StatusInternalServerError || write.Code != http.StatusInternalServerError {
		t.Fatalf("read=%d write=%d", read.Code, write.Code)
	}
}

func TestLocalObjectsRejectFailedWrite(t *testing.T) {
	// Arrange
	signer := &LocalObjects{store: failedWriteObjects{Store: store.NewMemory()}, maxBytes: 100}
	response := httptest.NewRecorder()
	// Act
	signer.putObject(response, httptest.NewRequest(http.MethodPut, "/", strings.NewReader("value")), "item")
	// Assert
	if response.Code != http.StatusConflict {
		t.Fatalf("status=%d", response.Code)
	}
}

func TestLocalObjectsRejectInvalidListenerAndStore(t *testing.T) {
	// Arrange
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// Act
	_, missing := NewLocalObjects(l, nil, 1)
	_, limit := NewLocalObjects(l, store.NewMemory(), 0)
	// Assert
	if missing == nil || limit == nil {
		t.Fatalf("missing=%v limit=%v", missing, limit)
	}
}

func TestLocalObjectsReportMissingObject(t *testing.T) {
	// Arrange
	signer := &LocalObjects{store: store.NewMemory(), maxBytes: 100}
	response := httptest.NewRecorder()
	// Act
	signer.getObject(response, httptest.NewRequest(http.MethodGet, "/", nil), "missing")
	// Assert
	if response.Code != http.StatusNotFound {
		t.Fatalf("status=%d", response.Code)
	}
}

func TestLocalObjectsRejectTamperedCapability(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)
	address, err := signer.SignedURL("item", http.MethodGet, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("signature", "invalid")
	parsed.RawQuery = query.Encode()
	response := httptest.NewRecorder()
	// Act
	signer.ServeHTTP(response, httptest.NewRequest(http.MethodGet, parsed.String(), nil))
	// Assert
	if response.Code != http.StatusForbidden {
		t.Fatalf("status=%d", response.Code)
	}
}

func TestLocalObjectsRejectCapabilityReusedForAnotherObject(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)
	first, err := signer.SignedURL("attempts/first/manifest.json", http.MethodGet, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	second, err := signer.SignedURL("attempts/second/manifest.json", http.MethodGet, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	firstURL, err := url.Parse(first)
	if err != nil {
		t.Fatal(err)
	}
	secondURL, err := url.Parse(second)
	if err != nil {
		t.Fatal(err)
	}
	firstURL.Path = secondURL.Path
	response := httptest.NewRecorder()

	// Act
	signer.ServeHTTP(response, httptest.NewRequest(http.MethodGet, firstURL.String(), nil))

	// Assert
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-attempt capability returned status %d", response.Code)
	}
}

func TestAttemptObjectHandlerRejectsAnotherAttemptsValidCapability(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)
	handler, err := signer.AttemptHandler("job-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	address, err := signer.SignedURL("attempts/job-2/1/manifest.json", http.MethodGet, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()

	// Act
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, address, nil))

	// Assert
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-attempt request returned status %d", response.Code)
	}
}

func TestAttemptObjectHandlerAllowsOwnValidCapability(t *testing.T) {
	// Arrange
	signer, _, objects := localObjectsFixture(t)
	handler, err := signer.AttemptHandler("job-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	name := "attempts/job-1/1/manifest.json"
	if _, err := objects.Put(context.Background(), name, []byte("ok"), 0); err != nil {
		t.Fatal(err)
	}
	address, err := signer.SignedURL(name, http.MethodGet, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()

	// Act
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, address, nil))

	// Assert
	if response.Body.String() != "ok" {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestAttemptObjectHandlerRejectsInvalidScope(t *testing.T) {
	// Arrange
	signer, _, _ := localObjectsFixture(t)

	// Act
	_, err := signer.AttemptHandler("../other", 1)

	// Assert
	if err == nil {
		t.Fatal("invalid item scope was accepted")
	}
}

func localObjectsFixture(t *testing.T) (*LocalObjects, *http.Client, *store.Memory) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	objects := store.NewMemory()
	handler, err := NewLocalObjects(listener, objects, 16)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return handler, http.DefaultClient, objects
}

func TestSignedObjectUploadPersistsBytes(t *testing.T) {
	// Arrange
	signer, client, objects := localObjectsFixture(t)
	address, err := signer.SignedURL("attempts/a/1/manifest.json", http.MethodPut, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPut, address, bytes.NewBufferString("result"))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _, err := objects.Get(context.Background(), "attempts/a/1/manifest.json")

	// Assert
	if err != nil || response.StatusCode != http.StatusOK || string(data) != "result" {
		t.Fatalf("status=%d data=%q error=%v", response.StatusCode, data, err)
	}
}

func TestSignedObjectRejectsWrongMethod(t *testing.T) {
	// Arrange
	signer, client, _ := localObjectsFixture(t)
	address, err := signer.SignedURL("a", http.MethodPut, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	response, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	// Assert
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status=%d", response.StatusCode)
	}
}

func TestSignedObjectRejectsOversizedUpload(t *testing.T) {
	// Arrange
	signer, client, objects := localObjectsFixture(t)
	address, err := signer.SignedURL("a", http.MethodPut, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPut, address, bytes.NewReader(make([]byte, 17)))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	_, _, getErr := objects.Get(context.Background(), "a")

	// Assert
	if response.StatusCode != http.StatusRequestEntityTooLarge || getErr != store.ErrNotFound {
		t.Fatalf("status=%d store error=%v", response.StatusCode, getErr)
	}
}

func TestSignedObjectReadsStoredBytes(t *testing.T) {
	// Arrange
	signer, client, objects := localObjectsFixture(t)
	if _, err := objects.Put(context.Background(), "a", []byte("input"), 0); err != nil {
		t.Fatal(err)
	}
	address, err := signer.SignedURL("a", http.MethodGet, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	response, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)

	// Assert
	if err != nil || response.StatusCode != http.StatusOK || string(data) != "input" {
		t.Fatalf("status=%d data=%q error=%v", response.StatusCode, data, err)
	}
}

func TestSignedObjectRejectsExpiredCapability(t *testing.T) {
	// Arrange
	signer, client, _ := localObjectsFixture(t)
	now := time.Now()
	signer.now = func() time.Time { return now }
	address, err := signer.SignedURL("a", http.MethodGet, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	signer.now = func() time.Time { return now.Add(2 * time.Minute) }

	// Act
	response, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	// Assert
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status=%d", response.StatusCode)
	}
}

func TestLocalObjectServerStopsOnCancellation(t *testing.T) {
	// Arrange
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewLocalObjects(listener, store.NewMemory(), 16)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- handler.Run(ctx) }()

	// Act
	cancel()
	err = <-finished

	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
}
