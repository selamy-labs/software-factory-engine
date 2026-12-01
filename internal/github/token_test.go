package github_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

func TestInstallationTokenIsTheRepositorysCachedToken(t *testing.T) {
	// Arrange
	g := newFakeGitHub(t)
	c := g.client(t)

	// Act
	first, err := c.InstallationToken(context.Background(), owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.InstallationToken(context.Background(), owner, repo)

	// Assert: one mint serves both calls.
	if err != nil || first != "ghs_1" || second != first || g.mints != 1 {
		t.Fatalf("tokens %q %q err %v mints %d", first, second, err, g.mints)
	}
}

func TestInstallationTokenRefusesAnUninstalledRepository(t *testing.T) {
	// Arrange
	g := newFakeGitHub(t)
	g.installation = 0
	c := g.client(t)

	// Act
	token, err := c.InstallationToken(context.Background(), owner, repo)

	// Assert
	if !errors.Is(err, github.ErrNotInstalled) || token != "" {
		t.Fatalf("token %q err %v", token, err)
	}
}

// captureRecordingMint witnesses the authorization request over a real HTTP
// request body before forwarding to the existing authenticated GitHub fixture.
type captureRecordingMint struct {
	t           *testing.T
	count       int
	permissions map[string]any
}

func (c *captureRecordingMint) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/access_tokens") {
		c.count++
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		var payload map[string]any
		if err := json.Unmarshal(b, &payload); err != nil {
			c.t.Fatal(err)
		}
		expected := map[string]any{"repositories": []any{repo}, "permissions": c.permissions}
		if !reflect.DeepEqual(payload, expected) {
			c.t.Fatal("recording token failed scope check")
		}
		req.Body = io.NopCloser(bytes.NewReader(b))
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestScopedRecordingToken(t *testing.T) {
	g := newFakeGitHub(t)
	c := g.client(t)
	capture := &captureRecordingMint{
		t:           t,
		permissions: map[string]any{"actions": "read", "contents": "write", "pull_requests": "write"},
	}
	c.HTTP = &http.Client{Transport: capture}
	for i := 0; i < 2; i++ {
		result, err := c.RecordingToken(context.Background(), owner, repo)
		if err != nil || result == "" {
			t.Fatal("recording token failed", err)
		}
	}
	if capture.count != 2 {
		t.Fatalf("got %d scoped mints, want two", capture.count)
	}
}

func TestScopedRecordingPollerToken(t *testing.T) {
	g := newFakeGitHub(t)
	c := g.client(t)
	capture := &captureRecordingMint{
		t:           t,
		permissions: map[string]any{"actions": "read", "contents": "read", "pull_requests": "read"},
	}
	c.HTTP = &http.Client{Transport: capture}
	result, err := c.RecordingPollerToken(context.Background(), owner, repo)
	if err != nil || result == "" {
		t.Fatal("recording poller token failed", err)
	}
	if capture.count != 1 {
		t.Fatalf("got %d scoped mints, want one", capture.count)
	}
}
