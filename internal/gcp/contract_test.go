package gcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/github"
)

func TestSecretsContract(t *testing.T) {
	// Arrange
	name := "projects/example-project/secrets/test"
	srv, _ := serve(t, http.StatusOK, `{"payload":{"data":"dmFsdWU="}}`)
	cases := []struct {
		name string
		port github.Secrets
	}{{"fake", github.FakeSecrets{name: []byte("value")}}, {"http", &SecretManager{Tokens: tokens{value: "token"}, Base: srv.URL, HTTP: srv.Client()}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			got, err := tc.port.Read(context.Background(), name)
			// Assert
			if err != nil || string(got) != "value" {
				t.Fatalf("value=%q err=%v", got, err)
			}
		})
	}
}

func TestSignerContract(t *testing.T) {
	// Arrange
	srv, _ := signBlobServer(t, http.StatusOK, base64.StdEncoding.EncodeToString([]byte("signature")))
	cases := []struct {
		name string
		port credentials.Signer
	}{{"fake", &credentials.FakeSigner{}}, {"http", &Signer{Bucket: "artifacts", ServiceAccount: "ctl@example.com", Tokens: tokens{value: "token"}, Base: srv.URL, HTTP: srv.Client()}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			signed, err := tc.port.SignedURL("attempts/job/result", http.MethodGet, time.Now().Add(time.Hour))
			parsed, parseErr := url.Parse(signed)
			// Assert
			if err != nil || parseErr != nil || parsed.Scheme != "https" || !strings.HasSuffix(parsed.Path, "/attempts/job/result") {
				t.Fatalf("url=%q err=%v parse=%v", signed, err, parseErr)
			}
		})
	}
}

func TestSourceBundlerContract(t *testing.T) {
	// Arrange
	src := newSourceRepo(t)
	srv, _ := serveGit(t, src.root, "token")
	real := &SourceBundler{Tokens: tokens{value: "token"}, Base: srv.URL}
	stream, err := real.Bundle(context.Background(), "o/r", src.wanted)
	if err != nil {
		t.Fatal(err)
	}
	want := readBundle(t, stream)
	fake := credentials.NewFakeBundler()
	fake.Bundles[credentials.BundleKey("o/r", src.wanted)] = want
	cases := []struct {
		name string
		port credentials.SourceBundler
	}{{"fake", fake}, {"git-http", real}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			gotStream, err := tc.port.Bundle(context.Background(), "o/r", src.wanted)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(gotStream)
			_ = gotStream.Close()
			// Assert
			if err != nil || !bytes.HasPrefix(got, []byte("# v2 git bundle\n")) || !bytes.Contains(got, []byte(src.wanted)) {
				t.Fatalf("bundle mismatch or read failure: %v", err)
			}
		})
		t.Run(tc.name+" missing source", func(t *testing.T) {
			// Act
			stream, err := tc.port.Bundle(context.Background(), "o/r", "bad")
			// Assert
			if err == nil || stream != nil {
				t.Fatalf("missing source accepted: stream=%v err=%v", stream, err)
			}
		})
	}
}

type revokeRecorder struct {
	target    chan string
	duplicate atomic.Bool
}

func (r *revokeRecorder) record(id string) {
	select {
	case r.target <- id:
	default:
		r.duplicate.Store(true)
	}
}

func (r *revokeRecorder) revoked(id string) bool {
	select {
	case got := <-r.target:
		return got == id && !r.duplicate.Load()
	default:
		return false
	}
}

func modelKeysContractHandler(rec *revokeRecorder) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			rec.record(strings.TrimPrefix(r.URL.Path, "/api/v1/keys/"))
			_, _ = io.WriteString(w, `{"deleted":true}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"key":"child","data":{"hash":"child-id","limit":3,"expires_at":"2026-10-28T13:40:00Z"}}`)
	})
}

func TestModelKeysContract(t *testing.T) {
	// Arrange
	recorder := &revokeRecorder{target: make(chan string, 1)}
	srv := httptest.NewServer(modelKeysContractHandler(recorder))
	defer srv.Close()
	fake := credentials.NewFakeModelKeys()
	cases := []struct {
		name    string
		port    credentials.ModelKeys
		revoked func(string) bool
	}{
		{"fake", fake, func(id string) bool {
			key, exists := fake.Key(id)
			return exists && key.Revoked
		}},
		{"http", newModelKeys(srv), recorder.revoked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			key, id, err := tc.port.MintChild(context.Background(), parentRef, 3_000_000, 100*time.Minute)
			if err == nil {
				err = tc.port.Revoke(context.Background(), id)
			}
			// Assert
			if err != nil || key == "" || id == "" || !tc.revoked(id) {
				t.Fatalf("mint/revoke: key present=%v id=%q err=%v", key != "", id, err)
			}
		})
	}
}

func TestModelKeysContractHandlerRejectsDuplicateObservationWithoutBlocking(t *testing.T) {
	// Arrange
	recorder := &revokeRecorder{target: make(chan string, 1)}
	handler := modelKeysContractHandler(recorder)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/api/v1/keys/child-id", nil))
	done := make(chan struct{})

	// Act
	go func() {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/api/v1/keys/child-id", nil))
		close(done)
	}()

	// Assert
	select {
	case <-done:
		if recorder.revoked("child-id") {
			t.Fatal("duplicate DELETE must fail the observation")
		}
	case <-time.After(time.Second):
		t.Fatal("duplicate DELETE blocked the fixture")
	}
}
