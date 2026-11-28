package gcp

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestSignerAgainstTheRealBucket signs a GET on a real bucket with the
// metadata server's identity and expects Cloud Storage to accept the
// signature (200 for an object that exists, 404 for one that does not;
// never 403). It skips unless FACTORY_SIGNER_TEST_BUCKET and
// FACTORY_SIGNER_TEST_SERVICE_ACCOUNT are set, so CI stays credentialless.
func TestSignerAgainstTheRealBucket(t *testing.T) {
	// Arrange
	bucket, account := os.Getenv("FACTORY_SIGNER_TEST_BUCKET"), os.Getenv("FACTORY_SIGNER_TEST_SERVICE_ACCOUNT")
	if bucket == "" || account == "" {
		t.Skip("FACTORY_SIGNER_TEST_BUCKET and FACTORY_SIGNER_TEST_SERVICE_ACCOUNT are not set; skipping the live signer test")
	}
	s := &Signer{Bucket: bucket, ServiceAccount: account, Tokens: &Metadata{}}

	// Act
	signed, err := s.SignedURL("live-test/absent-"+time.Now().Format("20060102T150405"), http.MethodGet, time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, signed, nil)
	resp, err := http.DefaultClient.Do(req)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("signed GET answered %d; the signature was not accepted", resp.StatusCode)
	}
}
