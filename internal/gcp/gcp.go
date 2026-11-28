// Package gcp holds the controller's real adapters for the three
// credentials ports (internal/credentials: Signer, ModelKeys,
// SourceBundler) and the two identity sources they need, built on nothing
// beyond the modules already in go.mod: V4 signed URLs through the IAM
// Credentials `signBlob` REST endpoint, Secret Manager through its REST
// `:access` endpoint, OpenRouter child keys through its management API,
// and git bundles in process over go-git's smart-HTTP transport. Every
// adapter takes its base URL and HTTP client from its struct so a test
// stands in an httptest server; the network wiring is the adapter, not a
// layer beneath it.
//
// Identity. The controller's own OAuth token comes from the Compute
// metadata server (Metadata), the GitHub reader App's installation token
// from a TokenSource the caller provides (internal/github owns App
// authentication, T023). No adapter here holds a long-lived credential; the
// OpenRouter parent key is read from Secret Manager per mint and never
// leaves ModelKeys.
package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Errors every adapter maps its transport's failures onto.
var (
	// ErrInvalidDeps: an adapter is missing a required field.
	ErrInvalidDeps = errors.New("gcp: invalid adapter")
	// ErrUnauthorized: the remote refused the credential (401 or 403).
	ErrUnauthorized = errors.New("gcp: unauthorized")
	// ErrNotFound: the remote has no such resource (404).
	ErrNotFound = errors.New("gcp: not found")
	// ErrRemote: any other non-2xx answer; the APIError carries the detail.
	ErrRemote = errors.New("gcp: remote error")
)

// APIError is a non-2xx answer. Body is truncated and never carries a
// credential: every endpoint used here answers errors with JSON status
// messages, and the request body is not echoed.
type APIError struct {
	Service string
	Status  int
	Body    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %s", e.Service, e.Status, e.Body)
}

// Unwrap maps the status onto the package's sentinel errors.
func (e *APIError) Unwrap() error {
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrUnauthorized
	case http.StatusNotFound:
		return ErrNotFound
	}
	return ErrRemote
}

// AccessTokens yields the controller service account's OAuth access token.
type AccessTokens interface {
	AccessToken(ctx context.Context) (string, error)
}

// TokenSource yields a GitHub App installation token of the reader App
// (contents:read) for one repository's installation.
// internal/github.Client implements it.
type TokenSource interface {
	InstallationToken(ctx context.Context, owner, repo string) (string, error)
}

// Metadata is the Compute metadata server as seen from a Cloud Run Job:
// the default service account's token and email.
type Metadata struct {
	// Base is the metadata server; empty means DefaultMetadataBase.
	Base string
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
}

// DefaultMetadataBase is the metadata server's URL inside Google Cloud.
const DefaultMetadataBase = "http://metadata.google.internal"

const metadataAccount = "/computeMetadata/v1/instance/service-accounts/default/"

// AccessToken implements AccessTokens.
func (m *Metadata) AccessToken(ctx context.Context) (string, error) {
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := m.get(ctx, "token", &body); err != nil {
		return "", err
	}
	if body.AccessToken == "" {
		return "", fmt.Errorf("%w: metadata: empty access token", ErrRemote)
	}
	return body.AccessToken, nil
}

// Email returns the default service account's email, the GoogleAccessID a
// Signer signs as.
func (m *Metadata) Email(ctx context.Context) (string, error) {
	data, err := m.raw(ctx, "email")
	if err != nil {
		return "", err
	}
	email := strings.TrimSpace(string(data))
	if email == "" {
		return "", fmt.Errorf("%w: metadata: empty email", ErrRemote)
	}
	return email, nil
}

func (m *Metadata) get(ctx context.Context, leaf string, out any) error {
	data, err := m.raw(ctx, leaf)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: metadata: decode %s: %v", ErrRemote, leaf, err)
	}
	return nil
}

func (m *Metadata) raw(ctx context.Context, leaf string) ([]byte, error) {
	base := m.Base
	if base == "" {
		base = DefaultMetadataBase
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+metadataAccount+leaf, nil)
	if err != nil {
		return nil, fmt.Errorf("metadata: %w", err)
	}
	req.Header.Set("Metadata-Flavor", "Google")
	return do(orDefault(m.HTTP), "metadata", req)
}

func orDefault(c *http.Client) *http.Client {
	if c == nil {
		return http.DefaultClient
	}
	return c
}

// maxErrorBody bounds what an APIError keeps of a response.
const maxErrorBody = 512

// do sends the request and returns the body of a 2xx answer; a non-2xx
// answer is an *APIError, a transport failure wraps ErrRemote.
func do(client *http.Client, service string, req *http.Request) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrRemote, service, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: read body: %v", ErrRemote, service, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body := string(data)
		if len(body) > maxErrorBody {
			body = body[:maxErrorBody]
		}
		return nil, &APIError{Service: service, Status: resp.StatusCode, Body: strings.TrimSpace(body)}
	}
	return data, nil
}

// postJSON sends body as JSON with a bearer token and decodes a 2xx answer
// into out (nil to discard).
func postJSON(ctx context.Context, client *http.Client, service, method, url, bearer string, body, out any) error {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("%s: encode: %w", service, err)
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return fmt.Errorf("%s: %w", service, err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	data, err := do(client, service, req)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: %s: decode: %v", ErrRemote, service, err)
	}
	return nil
}

// callTimeout bounds one signBlob call (the Signer's SignBytes callback)
// inside the pass context.
const callTimeout = 30 * time.Second
