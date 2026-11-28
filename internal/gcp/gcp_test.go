package gcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// tokens is an AccessTokens and TokenSource fake.
type tokens struct {
	value string
	err   error
}

func (t tokens) AccessToken(context.Context) (string, error) { return t.value, t.err }
func (t tokens) InstallationToken(context.Context, string, string) (string, error) {
	return t.value, t.err
}

// recorded is one request an httptest server saw.
type recorded struct {
	Method, Path, Auth, Flavor, ContentType string
	Body                                    []byte
}

// serve returns a server answering every request with status and body and
// recording the last request.
func serve(t *testing.T, status int, body string) (*httptest.Server, *recorded) {
	t.Helper()
	rec := &recorded{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		*rec = recorded{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"),
			Flavor: r.Header.Get("Metadata-Flavor"), ContentType: r.Header.Get("Content-Type"), Body: data}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestMetadataAccessTokenAndEmailShapeTheRequest(t *testing.T) {
	// Arrange
	srv, rec := serve(t, http.StatusOK, `{"access_token":"ya29.x","expires_in":3599}`)
	m := &Metadata{Base: srv.URL}

	// Act
	token, err := m.AccessToken(context.Background())

	// Assert
	if err != nil || token != "ya29.x" {
		t.Fatalf("token %q err %v", token, err)
	}
	if rec.Flavor != "Google" || rec.Path != metadataAccount+"token" || rec.Method != http.MethodGet {
		t.Fatalf("request %+v", rec)
	}
}

func TestMetadataEmailTrimsAndRefusesEmpty(t *testing.T) {
	// Arrange
	srv, rec := serve(t, http.StatusOK, "controller@p.iam.gserviceaccount.com\n")
	m := &Metadata{Base: srv.URL, HTTP: srv.Client()}

	// Act
	email, err := m.Email(context.Background())

	// Assert
	if err != nil || email != "controller@p.iam.gserviceaccount.com" || rec.Path != metadataAccount+"email" {
		t.Fatalf("email %q err %v path %s", email, err, rec.Path)
	}
	empty, _ := serve(t, http.StatusOK, "  ")
	if _, err := (&Metadata{Base: empty.URL}).Email(context.Background()); !errors.Is(err, ErrRemote) {
		t.Fatalf("want ErrRemote for an empty email, got %v", err)
	}
}

func TestMetadataErrorMapping(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		want   error
	}{
		"forbidden":   {http.StatusForbidden, "no", ErrUnauthorized},
		"not found":   {http.StatusNotFound, "no", ErrNotFound},
		"server":      {http.StatusBadGateway, strings.Repeat("x", 2*maxErrorBody), ErrRemote},
		"empty token": {http.StatusOK, `{"access_token":""}`, ErrRemote},
		"not json":    {http.StatusOK, `nope`, ErrRemote},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			srv, _ := serve(t, tc.status, tc.body)

			// Act
			_, err := (&Metadata{Base: srv.URL}).AccessToken(context.Background())

			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			var apiErr *APIError
			if errors.As(err, &apiErr) && len(apiErr.Body) > maxErrorBody {
				t.Fatalf("error body not truncated: %d", len(apiErr.Body))
			}
		})
	}
}

func TestMetadataTransportFailureWrapsErrRemote(t *testing.T) {
	// Arrange
	srv, _ := serve(t, http.StatusOK, "")
	srv.Close()

	// Act
	_, err := (&Metadata{Base: srv.URL}).AccessToken(context.Background())

	// Assert
	if !errors.Is(err, ErrRemote) {
		t.Fatalf("want ErrRemote, got %v", err)
	}
}

func TestAPIErrorMessageNamesServiceAndStatus(t *testing.T) {
	// Arrange
	err := &APIError{Service: "svc", Status: 418, Body: "teapot"}

	// Act
	msg := err.Error()

	// Assert
	if msg != "svc: HTTP 418: teapot" || !errors.Is(err, ErrRemote) {
		t.Fatalf("got %q / %v", msg, errors.Unwrap(err))
	}
}

// Signer.

func signBlobServer(t *testing.T, status int, signedBlob string) (*httptest.Server, *recorded) {
	t.Helper()
	return serve(t, status, `{"keyId":"k1","signedBlob":"`+signedBlob+`"}`)
}

func TestSignerProducesAV4URLSignedThroughSignBlob(t *testing.T) {
	// Arrange
	sig := base64.StdEncoding.EncodeToString([]byte("signature-bytes"))
	srv, rec := signBlobServer(t, http.StatusOK, sig)
	s := &Signer{Bucket: "artifacts", ServiceAccount: "ctl@p.iam.gserviceaccount.com", Tokens: tokens{value: "tok"}, Base: srv.URL, HTTP: srv.Client()}
	expiry := time.Date(2026, 10, 28, 13, 0, 0, 0, time.UTC)

	// Act
	signed, err := s.SignedURL("attempts/i/1/credentials.json", http.MethodGet, expiry)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	switch {
	case u.Host != "storage.googleapis.com" || u.Path != "/artifacts/attempts/i/1/credentials.json":
		t.Fatalf("url %s", signed)
	case q.Get("X-Goog-Algorithm") != "GOOG4-RSA-SHA256" || !strings.HasPrefix(q.Get("X-Goog-Credential"), "ctl@p.iam.gserviceaccount.com/"):
		t.Fatalf("query %v", q)
	case q.Get("X-Goog-Signature") != "7369676e61747572652d6279746573":
		t.Fatalf("signature %q", q.Get("X-Goog-Signature"))
	case rec.Method != http.MethodPost || rec.Path != "/v1/projects/-/serviceAccounts/ctl@p.iam.gserviceaccount.com:signBlob":
		t.Fatalf("signBlob request %+v", rec)
	case rec.Auth != "Bearer tok" || rec.ContentType != "application/json":
		t.Fatalf("headers %+v", rec)
	}
	var body struct {
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal(rec.Body, &body); err != nil {
		t.Fatal(err)
	}
	if raw, err := base64.StdEncoding.DecodeString(body.Payload); err != nil || !strings.HasPrefix(string(raw), "GOOG4-RSA-SHA256\n") {
		t.Fatalf("payload %q is not the V4 string-to-sign (%v)", body.Payload, err)
	}
}

func TestSignerMapsFailures(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("s"))
	cases := map[string]struct {
		signer func(*httptest.Server) *Signer
		status int
		blob   string
		want   error
	}{
		"nil signer": {func(*httptest.Server) *Signer { return nil }, 200, sig, ErrInvalidDeps},
		"no bucket":  {func(s *httptest.Server) *Signer { return &Signer{ServiceAccount: "a", Tokens: tokens{}} }, 200, sig, ErrInvalidDeps},
		"no account": {func(s *httptest.Server) *Signer { return &Signer{Bucket: "b", Tokens: tokens{}} }, 200, sig, ErrInvalidDeps},
		"no tokens":  {func(s *httptest.Server) *Signer { return &Signer{Bucket: "b", ServiceAccount: "a"} }, 200, sig, ErrInvalidDeps},
		"token failure": {func(s *httptest.Server) *Signer {
			return &Signer{Bucket: "b", ServiceAccount: "a", Tokens: tokens{err: errBoom}, Base: s.URL}
		}, 200, sig, errBoom},
		"forbidden": {func(s *httptest.Server) *Signer {
			return &Signer{Bucket: "b", ServiceAccount: "a", Tokens: tokens{}, Base: s.URL}
		}, 403, sig, ErrUnauthorized},
		"not base64": {func(s *httptest.Server) *Signer {
			return &Signer{Bucket: "b", ServiceAccount: "a", Tokens: tokens{}, Base: s.URL}
		}, 200, "***", ErrRemote},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			srv, _ := signBlobServer(t, tc.status, tc.blob)

			// Act
			_, err := tc.signer(srv).SignedURL("o", http.MethodGet, time.Now().Add(time.Hour))

			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
}

func TestSignerRefusesAnExpiryInThePast(t *testing.T) {
	// Arrange
	srv, _ := signBlobServer(t, http.StatusOK, base64.StdEncoding.EncodeToString([]byte("s")))
	s := &Signer{Bucket: "b", ServiceAccount: "a", Tokens: tokens{}, Base: srv.URL}

	// Act
	_, err := s.SignedURL("o", http.MethodGet, time.Time{})

	// Assert
	if err == nil {
		t.Fatal("want an error for a zero expiry")
	}
}

// A PUT URL signs the content-length-range bound (default 64 MiB, or the
// configured one); a GET signs no extension header.
func TestSignerBoundsPutUploads(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte("s"))
	cases := map[string]struct {
		method string
		max    int64
	}{
		"put default":    {http.MethodPut, 0},
		"put configured": {http.MethodPut, 1024},
		"get":            {http.MethodGet, 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			srv, _ := signBlobServer(t, http.StatusOK, sig)
			s := &Signer{Bucket: "b", ServiceAccount: "a", Tokens: tokens{value: "tok"}, Base: srv.URL, MaxUploadBytes: tc.max}

			// Act
			signed, err := s.SignedURL("attempts/i/1/manifest.json", tc.method, time.Now().Add(time.Hour))

			// Assert
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(signed)
			headers := u.Query().Get("X-Goog-SignedHeaders")
			if !strings.Contains(headers, "host") || strings.Contains(headers, "x-goog-content-length-range") != (tc.method == http.MethodPut) {
				t.Fatalf("signed headers %q", headers)
			}
		})
	}
	if v := (&Signer{}).UploadHeaderValue(); v != "0,67108864" {
		t.Fatalf("default bound %q", v)
	}
	if v := (&Signer{MaxUploadBytes: 1024}).UploadHeaderValue(); v != "0,1024" {
		t.Fatalf("configured bound %q", v)
	}
}

// signBlob runs under the pass context: a cancelled Signer.Context (or a
// cancelled SignedURLContext argument) fails the signing.
func TestSignerHonoursThePassContext(t *testing.T) {
	// Arrange
	srv, _ := signBlobServer(t, http.StatusOK, base64.StdEncoding.EncodeToString([]byte("s")))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &Signer{Bucket: "b", ServiceAccount: "a", Tokens: tokens{value: "t"}, Base: srv.URL, Context: ctx}

	// Act
	_, viaField := s.SignedURL("o", http.MethodGet, time.Now().Add(time.Hour))
	_, viaArg := (&Signer{Bucket: "b", ServiceAccount: "a", Tokens: tokens{value: "t"}, Base: srv.URL}).
		SignedURLContext(ctx, "o", http.MethodGet, time.Now().Add(time.Hour))
	_, live := (&Signer{Bucket: "b", ServiceAccount: "a", Tokens: tokens{value: "t"}, Base: srv.URL}).
		SignedURL("o", http.MethodGet, time.Now().Add(time.Hour))

	// Assert
	cancelled := func(err error) bool { return err != nil && strings.Contains(err.Error(), context.Canceled.Error()) }
	if !cancelled(viaField) || !cancelled(viaArg) || live != nil {
		t.Fatalf("field %v arg %v live %v", viaField, viaArg, live)
	}
}

var errBoom = errors.New("boom")

// SecretManager.

func TestSecretManagerReadsLatestByDefault(t *testing.T) {
	// Arrange
	srv, rec := serve(t, http.StatusOK, `{"name":"n","payload":{"data":"`+base64.StdEncoding.EncodeToString([]byte("sk-or-parent"))+`"}}`)
	sm := &SecretManager{Tokens: tokens{value: "tok"}, Base: srv.URL, HTTP: srv.Client()}

	// Act
	data, err := sm.Read(context.Background(), parentRef)

	// Assert
	if err != nil || string(data) != "sk-or-parent" {
		t.Fatalf("data %q err %v", data, err)
	}
	if rec.Method != http.MethodGet || rec.Path != "/v1/"+parentRef+"/versions/latest:access" || rec.Auth != "Bearer tok" {
		t.Fatalf("request %+v", rec)
	}
}

func TestSecretManagerKeepsAnExplicitVersion(t *testing.T) {
	// Arrange
	srv, rec := serve(t, http.StatusOK, `{"payload":{"data":"`+base64.StdEncoding.EncodeToString([]byte("v3"))+`"}}`)
	sm := &SecretManager{Tokens: tokens{}, Base: srv.URL}

	// Act
	_, err := sm.Read(context.Background(), "projects/example-factory/secrets/s/versions/3")

	// Assert
	if err != nil || !strings.HasSuffix(rec.Path, "/secrets/s/versions/3:access") {
		t.Fatalf("path %s err %v", rec.Path, err)
	}
}

func TestSecretManagerMapsFailures(t *testing.T) {
	good := "projects/example-factory/secrets/s"
	cases := map[string]struct {
		sm     func(*httptest.Server) *SecretManager
		name   string
		status int
		body   string
		want   error
	}{
		"nil":      {func(*httptest.Server) *SecretManager { return nil }, good, 200, "", ErrInvalidDeps},
		"bad name": {func(s *httptest.Server) *SecretManager { return &SecretManager{Tokens: tokens{}, Base: s.URL} }, "secrets/x", 200, "", ErrInvalidSecretName},
		"token failure": {func(s *httptest.Server) *SecretManager {
			return &SecretManager{Tokens: tokens{err: errBoom}, Base: s.URL}
		}, good, 200, "", errBoom},
		"forbidden":     {func(s *httptest.Server) *SecretManager { return &SecretManager{Tokens: tokens{}, Base: s.URL} }, good, 403, `{"error":{}}`, ErrUnauthorized},
		"not found":     {func(s *httptest.Server) *SecretManager { return &SecretManager{Tokens: tokens{}, Base: s.URL} }, good, 404, `{"error":{}}`, ErrNotFound},
		"empty payload": {func(s *httptest.Server) *SecretManager { return &SecretManager{Tokens: tokens{}, Base: s.URL} }, good, 200, `{"payload":{"data":""}}`, ErrRemote},
		"bad json":      {func(s *httptest.Server) *SecretManager { return &SecretManager{Tokens: tokens{}, Base: s.URL} }, good, 200, `{`, ErrRemote},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			srv, _ := serve(t, tc.status, tc.body)

			// Act
			_, err := tc.sm(srv).Read(context.Background(), tc.name)

			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
}

// ModelKeys.

type secrets map[string][]byte

func (s secrets) Read(_ context.Context, name string) ([]byte, error) {
	data, ok := s[name]
	if !ok {
		return nil, ErrNotFound
	}
	return data, nil
}

const parentRef = "projects/example-factory/secrets/example-model-parent"

func newModelKeys(srv *httptest.Server) *ModelKeys {
	return &ModelKeys{
		Secrets:      secrets{parentRef: []byte("sk-or-mgmt-parent\n")},
		ParentSecret: parentRef,
		Base:         srv.URL,
		HTTP:         srv.Client(),
		Now:          func() time.Time { return time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC) },
	}
}

func TestMintChildPostsTheDocumentedBodyWithTheParentAsBearer(t *testing.T) {
	// Arrange
	srv, rec := serve(t, http.StatusCreated, `{"key":"sk-or-v1-child","data":{"hash":"abc123","name":"n","limit":3,"expires_at":"2026-10-28T13:40:00Z"}}`)
	k := newModelKeys(srv)

	// Act
	key, id, err := k.MintChild(context.Background(), parentRef, 3_000_000, 100*time.Minute)

	// Assert
	if err != nil || key != "sk-or-v1-child" || id != "abc123" {
		t.Fatalf("key %q id %q err %v", key, id, err)
	}
	if rec.Method != http.MethodPost || rec.Path != "/api/v1/keys" || rec.Auth != "Bearer sk-or-mgmt-parent" || rec.ContentType != "application/json" {
		t.Fatalf("request %+v", rec)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["limit"] != 3.0 || body["expires_at"] != "2026-10-28T13:40:00Z" || !strings.HasPrefix(body["name"].(string), "factory-attempt-") {
		t.Fatalf("body %v", body)
	}
	if strings.Contains(string(rec.Body), "sk-or-mgmt-parent") {
		t.Fatal("parent key leaked into the body")
	}
}

func TestMintChildLimitIsCreditInUSD(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		micros := rapid.Int64Range(1, 1_000_000_000_000).Draw(rt, "micros")
		var got float64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in childRequest
			_ = json.NewDecoder(r.Body).Decode(&in)
			got = in.Limit
			_, _ = fmt.Fprintf(w, `{"key":"k","data":{"hash":"h","limit":%v,"expires_at":%q}}`, in.Limit, in.ExpiresAt)
		}))
		defer srv.Close()

		// Act
		_, _, err := newModelKeys(srv).MintChild(context.Background(), parentRef, micros, time.Minute)

		// Assert
		if err != nil || got != float64(micros)/1e6 {
			rt.Fatalf("micros %d: limit %v err %v", micros, got, err)
		}
	})
}

func TestMintChildRejectsMismatchedCapProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		micros := rapid.Int64Range(1, 1_000_000_000_000).Draw(rt, "micros")
		delta := rapid.Int64Range(1, 1_000_000).Draw(rt, "delta")
		if rapid.Bool().Draw(rt, "negate") && micros > delta {
			delta = -delta
		}
		reportedUSD := float64(micros+delta) / 1e6
		var revoked string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"key":"sk-or-v1-child","data":{"hash":"h-prop","limit":%v}}`, reportedUSD)
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/keys/"):
				revoked = strings.TrimPrefix(r.URL.Path, "/api/v1/keys/")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"deleted":true}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		// Act
		key, id, err := newModelKeys(srv).MintChild(context.Background(), parentRef, micros, time.Minute)

		// Assert
		if !errors.Is(err, ErrRemote) || key != "" || id != "" || revoked != "h-prop" {
			rt.Fatalf("micros %d delta %d: key %q id %q revoked %q err %v", micros, delta, key, id, revoked, err)
		}
	})
}

func TestMintChildVerifiesCapViaReadBackWhenCreateOmitsLimit(t *testing.T) {
	// Arrange
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer sk-or-mgmt-parent" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"key":"sk-or-v1-child","data":{"hash":"abc123","name":"n"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/keys/abc123":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"data":{"hash":"abc123","limit":3,"limit_remaining":3,"limit_reset":null,"include_byok_in_limit":false,"disabled":false,"expires_at":"2026-10-28T13:40:00Z"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Act
	key, id, err := newModelKeys(srv).MintChild(context.Background(), parentRef, 3_000_000, 100*time.Minute)

	// Assert
	if err != nil || key != "sk-or-v1-child" || id != "abc123" {
		t.Fatalf("key %q id %q err %v", key, id, err)
	}
	wantCalls := "POST /api/v1/keys,GET /api/v1/keys/abc123"
	if got := strings.Join(calls, ","); got != wantCalls {
		t.Fatalf("calls %q, want %q", got, wantCalls)
	}
}

func TestMintChildFailsClosedAndRevokesOnInvalidOrUnverifiableCap(t *testing.T) {
	cases := map[string]struct {
		createBody     string
		readBackStatus int
		readBackBody   string
		wantErr        error
		wantGet        bool
	}{
		"create null limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":null}}`,
			wantErr:    ErrRemote,
		},
		"create zero limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":0}}`,
			wantErr:    ErrRemote,
		},
		"create negative limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":-3}}`,
			wantErr:    ErrRemote,
		},
		"create higher limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":5}}`,
			wantErr:    ErrRemote,
		},
		"create lower limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":2.999999}}`,
			wantErr:    ErrRemote,
		},
		"create sub-micro fractional limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3.0000004}}`,
			wantErr:    ErrRemote,
		},
		"create sub-micro high within old 1e-3 tolerance": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3.0000000005}}`,
			wantErr:    ErrRemote,
		},
		"create sub-micro low within old 1e-3 tolerance": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":2.9999999995}}`,
			wantErr:    ErrRemote,
		},
		"create non-string key with valid hash": {
			createBody: `{"data":{"hash":"abc123","limit":null},"key":123}`,
			wantErr:    ErrRemote,
		},
		"create missing key with valid hash": {
			createBody: `{"data":{"hash":"abc123","limit":3}}`,
			wantErr:    ErrRemote,
		},
		"create trailing Data type error after valid hash": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3},"Data":123}`,
			wantErr:    ErrRemote,
		},
		"create leading Data type error before valid hash": {
			createBody: `{"key":"sk-or-v1-child","Data":123,"data":{"hash":"abc123","limit":3}}`,
			wantErr:    ErrRemote,
		},
		"create extreme negative exponent limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":1e-1000001}}`,
			wantErr:    ErrRemote,
		},
		"create extreme negative exponent limit_remaining": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3,"limit_remaining":1e-1000001}}`,
			wantErr:    ErrRemote,
		},
		"create string limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":"3"}}`,
			wantErr:    ErrRemote,
		},
		"create object limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":{"usd":3}}}`,
			wantErr:    ErrRemote,
		},
		"create absurd limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":1e12}}`,
			wantErr:    ErrRemote,
		},
		"create resetting limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3,"limit_reset":"daily"}}`,
			wantErr:    ErrRemote,
		},
		"create malformed limit_reset": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3,"limit_reset":123}}`,
			wantErr:    ErrRemote,
		},
		"create disabled key": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3,"disabled":true}}`,
			wantErr:    ErrRemote,
		},
		"create malformed disabled": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3,"disabled":"false"}}`,
			wantErr:    ErrRemote,
		},
		"create null limit_remaining": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3,"limit_remaining":null}}`,
			wantErr:    ErrRemote,
		},
		"create mismatched limit_remaining": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3,"limit_remaining":4}}`,
			wantErr:    ErrRemote,
		},
		"create malformed include_byok_in_limit": {
			createBody: `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":3,"include_byok_in_limit":"false"}}`,
			wantErr:    ErrRemote,
		},
		"omitted in create and omitted in read-back": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusOK,
			readBackBody:   `{"data":{"hash":"abc123"}}`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
		"omitted in create and null in read-back": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusOK,
			readBackBody:   `{"data":{"hash":"abc123","limit":null}}`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
		"omitted in create and mismatched in read-back": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusOK,
			readBackBody:   `{"data":{"hash":"abc123","limit":4}}`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
		"omitted in create and hash mismatch in read-back": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusOK,
			readBackBody:   `{"data":{"hash":"other","limit":3}}`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
		"omitted in create and malformed hash in read-back": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusOK,
			readBackBody:   `{"data":{"hash":123,"limit":3}}`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
		"omitted in create and read-back 404": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusNotFound,
			readBackBody:   `{"error":"not found"}`,
			wantErr:        ErrNotFound,
			wantGet:        true,
		},
		"omitted in create and read-back 500": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusInternalServerError,
			readBackBody:   `{"error":"upstream down"}`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
		"omitted in create and read-back malformed json": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusOK,
			readBackBody:   `{bad`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
		"omitted in create and read-back disabled key": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusOK,
			readBackBody:   `{"data":{"hash":"abc123","limit":3,"disabled":true}}`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
		"omitted in create and extreme negative exponent in read-back": {
			createBody:     `{"key":"sk-or-v1-child","data":{"hash":"abc123"}}`,
			readBackStatus: http.StatusOK,
			readBackBody:   `{"data":{"hash":"abc123","limit":1e-1000001}}`,
			wantErr:        ErrRemote,
			wantGet:        true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("unexpected panic: %v", r)
				}
			}()
			// Arrange
			var sawGet, sawDelete bool
			var deleteAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, tc.createBody)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/keys/abc123":
					sawGet = true
					w.WriteHeader(tc.readBackStatus)
					_, _ = io.WriteString(w, tc.readBackBody)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/keys/abc123":
					sawDelete = true
					deleteAuth = r.Header.Get("Authorization")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"deleted":true}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			// Act
			key, id, err := newModelKeys(srv).MintChild(context.Background(), parentRef, 3_000_000, 100*time.Minute)

			// Assert
			if !errors.Is(err, tc.wantErr) || key != "" || id != "" {
				t.Fatalf("want %v, got key=%q id=%q err=%v", tc.wantErr, key, id, err)
			}
			if sawGet != tc.wantGet {
				t.Fatalf("sawGet=%v, want %v", sawGet, tc.wantGet)
			}
			if !sawDelete || deleteAuth != "Bearer sk-or-mgmt-parent" {
				t.Fatalf("expected compensating DELETE with parent bearer, sawDelete=%v auth=%q", sawDelete, deleteAuth)
			}
			if strings.Contains(err.Error(), "sk-or-v1-child") || strings.Contains(err.Error(), "sk-or-mgmt-parent") {
				t.Fatalf("secret leaked in error: %v", err)
			}
		})
	}
	t.Run("maxLimitMicros upper bound rejects sub-micro and 1-micro drift", func(t *testing.T) {
		for _, badLimit := range []string{"999999999.9999998", "999999999.999999"} {
			var sawDelete bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
					w.WriteHeader(http.StatusCreated)
					_, _ = fmt.Fprintf(w, `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":%s}}`, badLimit)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/keys/abc123":
					sawDelete = true
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"deleted":true}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			key, id, err := newModelKeys(srv).MintChild(context.Background(), parentRef, maxLimitMicros, time.Minute)
			srv.Close()
			if !errors.Is(err, ErrRemote) || key != "" || id != "" || !sawDelete {
				t.Fatalf("badLimit=%s: got key=%q id=%q sawDelete=%v err=%v", badLimit, key, id, sawDelete, err)
			}
		}
		exactSrv, _ := serve(t, http.StatusCreated, `{"key":"sk-or-v1-child","data":{"hash":"abc123","limit":1000000000,"expires_at":"2026-10-28T12:01:00Z"}}`)
		if key, id, err := newModelKeys(exactSrv).MintChild(context.Background(), parentRef, maxLimitMicros, time.Minute); err != nil || key != "sk-or-v1-child" || id != "abc123" {
			t.Fatalf("exact maxLimitMicros: key=%q id=%q err=%v", key, id, err)
		}
	})
}

func TestMintChildRevokesWithDetachedContextWhenCallerCancelsDuringReadBack(t *testing.T) {
	// Arrange
	ctx, cancel := context.WithCancel(context.Background())
	var sawDelete bool
	var deleteCtxErr error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"key":"sk-or-v1-child","data":{"hash":"h-cancel"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/keys/h-cancel":
			cancel()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"data":{"hash":"h-cancel","limit":null}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/keys/h-cancel":
			sawDelete = true
			deleteCtxErr = r.Context().Err()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"deleted":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Act
	key, id, err := newModelKeys(srv).MintChild(ctx, parentRef, 3_000_000, time.Minute)

	// Assert
	if err == nil || key != "" || id != "" {
		t.Fatalf("expected failure and empty credentials, got key=%q id=%q err=%v", key, id, err)
	}
	if !sawDelete || deleteCtxErr != nil {
		t.Fatalf("expected compensating DELETE on live context, sawDelete=%v ctxErr=%v", sawDelete, deleteCtxErr)
	}
}

func TestMintChildSurfacesRevokeFailureWithoutSwallowingPrimaryCapError(t *testing.T) {
	cases := map[string]struct {
		deleteStatus int
		deleteBody   string
		wantSentinel error
	}{
		"http 403": {
			deleteStatus: http.StatusForbidden,
			deleteBody:   `{"error":"revoke denied"}`,
			wantSentinel: ErrUnauthorized,
		},
		"deleted false": {
			deleteStatus: http.StatusOK,
			deleteBody:   `{"deleted":false}`,
			wantSentinel: ErrRemote,
		},
		"unacknowledged empty object": {
			deleteStatus: http.StatusOK,
			deleteBody:   `{}`,
			wantSentinel: ErrRemote,
		},
		"malformed delete json": {
			deleteStatus: http.StatusOK,
			deleteBody:   `{bad`,
			wantSentinel: ErrRemote,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			var sawDelete bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, `{"key":"sk-or-v1-child","data":{"hash":"h-revfail","limit":99}}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/keys/h-revfail":
					sawDelete = true
					w.WriteHeader(tc.deleteStatus)
					_, _ = io.WriteString(w, tc.deleteBody)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			// Act
			key, id, err := newModelKeys(srv).MintChild(context.Background(), parentRef, 3_000_000, time.Minute)

			// Assert
			if key != "" || id != "" || !sawDelete {
				t.Fatalf("key=%q id=%q sawDelete=%v", key, id, sawDelete)
			}
			if !errors.Is(err, ErrRemote) || !errors.Is(err, tc.wantSentinel) {
				t.Fatalf("want ErrRemote and %v, got %v", tc.wantSentinel, err)
			}
			if !strings.Contains(err.Error(), "revoke unverified key h-revfail") {
				t.Fatalf("expected joined revoke failure context in error, got %v", err)
			}
		})
	}
}

func assertErrorTreeRedacted(t *testing.T, label string, err error, secrets []string) int {
	t.Helper()
	if err == nil {
		return 0
	}
	for _, secret := range secrets {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("%s: error node %T leaked %q in Error(): %q", label, err, secret, err.Error())
		}
	}
	apiCount := 0
	if apiErr, ok := err.(*APIError); ok {
		apiCount++
		for _, secret := range secrets {
			if strings.Contains(apiErr.Body, secret) {
				t.Fatalf("%s: *APIError (status %d) leaked %q in Body: %q", label, apiErr.Status, secret, apiErr.Body)
			}
		}
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for i, child := range multi.Unwrap() {
			apiCount += assertErrorTreeRedacted(t, fmt.Sprintf("%s[%d]", label, i), child, secrets)
		}
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		apiCount += assertErrorTreeRedacted(t, label+".unwrap", single.Unwrap(), secrets)
	}
	return apiCount
}

func TestModelKeysRedactsLeakedCredentialsFromErrors(t *testing.T) {
	// Arrange
	const childSecret = "sk-or-v1-child-secret-token-1234567890abcdef"
	const otherSecret = "sk-or-v1-other-secret-token-abcdef1234567890"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"key":"`+childSecret+`","data":{"hash":"h-redact"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/keys/h-redact":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `upstream echoed Bearer sk-or-mgmt-parent and `+childSecret+` and `+otherSecret)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/keys/h-redact":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `revoke failed for sk-or-mgmt-parent`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `bad token sk-or-mgmt-parent`)
		}
	}))
	defer srv.Close()
	k := newModelKeys(srv)

	// Act
	_, _, mintErr := k.MintChild(context.Background(), parentRef, 3_000_000, time.Minute)
	revokeErr := k.Revoke(context.Background(), "h-other")
	_, usageErr := k.KeyUsage(context.Background(), "h-other")

	// Assert
	forbidden := []string{"sk-or-mgmt-parent", childSecret, otherSecret}
	for name, err := range map[string]error{"mint": mintErr, "revoke": revokeErr, "usage": usageErr} {
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		apiCount := assertErrorTreeRedacted(t, name, err, forbidden)
		if name == "mint" && apiCount != 2 {
			t.Fatalf("mint: expected 2 redacted *APIError nodes in joined error tree, got %d", apiCount)
		}
	}
	leafProbes := map[string]error{
		"plain leaf":   redactError(errors.New("leaf Bearer sk-or-mgmt-parent and "+childSecret+" and "+otherSecret), "sk-or-mgmt-parent", childSecret),
		"wrapped leaf": redactError(fmt.Errorf("wrap: %w", errors.New("inner sk-or-mgmt-parent and "+childSecret)), "sk-or-mgmt-parent", childSecret),
		"joined leaves": redactError(errors.Join(
			errors.New("left "+childSecret),
			errors.New("right sk-or-mgmt-parent and "+otherSecret),
		), "sk-or-mgmt-parent", childSecret),
	}
	for _, name := range []string{"plain leaf", "wrapped leaf", "joined leaves"} {
		err := leafProbes[name]
		t.Run(name, func(t *testing.T) {
			assertErrorTreeRedacted(t, name, err, forbidden)
		})
	}
	if got := redactError(ErrRemote, "sk-or-mgmt-parent"); got != ErrRemote {
		t.Fatalf("expected safe sentinel identity preserved, got %v", got)
	}
}

func TestMintChildMapsFailures(t *testing.T) {
	cases := map[string]struct {
		edit   func(*ModelKeys)
		parent string
		credit int64
		ttl    time.Duration
		status int
		body   string
		want   error
	}{
		"no secrets":       {func(k *ModelKeys) { k.Secrets = nil }, parentRef, 1, time.Minute, 201, `{}`, ErrInvalidDeps},
		"zero credit":      {func(*ModelKeys) {}, parentRef, 0, time.Minute, 201, `{}`, ErrInvalidDeps},
		"excessive credit": {func(*ModelKeys) {}, parentRef, maxLimitMicros + 1, time.Minute, 201, `{}`, ErrInvalidDeps},
		"zero ttl":         {func(*ModelKeys) {}, parentRef, 1, 0, 201, `{}`, ErrInvalidDeps},
		"unknown parent":   {func(*ModelKeys) {}, "projects/example-factory/secrets/other", 1, time.Minute, 201, `{}`, ErrNotFound},
		"empty parent":     {func(k *ModelKeys) { k.Secrets = secrets{parentRef: []byte(" \n")} }, parentRef, 1, time.Minute, 201, `{}`, ErrParentKey},
		"not management":   {func(*ModelKeys) {}, parentRef, 1, time.Minute, 403, `{"error":"management key required"}`, ErrUnauthorized},
		"rate limited":     {func(*ModelKeys) {}, parentRef, 1, time.Minute, 429, `{}`, ErrRemote},
		"no key":           {func(*ModelKeys) {}, parentRef, 1, time.Minute, 201, `{"data":{"hash":"h"}}`, ErrRemote},
		"no hash":          {func(*ModelKeys) {}, parentRef, 1, time.Minute, 201, `{"key":"k","data":{}}`, ErrRemote},
		"malformed json":   {func(*ModelKeys) {}, parentRef, 1, time.Minute, 201, `{bad`, ErrRemote},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			srv, _ := serve(t, tc.status, tc.body)
			k := newModelKeys(srv)
			tc.edit(k)

			// Act
			key, _, err := k.MintChild(context.Background(), tc.parent, tc.credit, tc.ttl)

			// Assert
			if !errors.Is(err, tc.want) || key != "" {
				t.Fatalf("want %v, got %v (key %q)", tc.want, err, key)
			}
		})
	}
}

func TestRevokeDeletesByHashAndTreatsUnknownAsNoOp(t *testing.T) {
	// Arrange
	srv, rec := serve(t, http.StatusOK, `{"deleted":true}`)
	k := newModelKeys(srv)

	// Act
	err := k.Revoke(context.Background(), "abc123")

	// Assert
	if err != nil || rec.Method != http.MethodDelete || rec.Path != "/api/v1/keys/abc123" || rec.Auth != "Bearer sk-or-mgmt-parent" {
		t.Fatalf("err %v request %+v", err, rec)
	}
	unack, _ := serve(t, http.StatusOK, `{"deleted":false}`)
	if err := newModelKeys(unack).Revoke(context.Background(), "abc123"); !errors.Is(err, ErrRemote) {
		t.Fatalf("want ErrRemote for deleted=false, got %v", err)
	}
	gone, _ := serve(t, http.StatusNotFound, `{}`)
	if err := newModelKeys(gone).Revoke(context.Background(), "abc123"); err != nil {
		t.Fatalf("want a no-op for an unknown hash, got %v", err)
	}
	if err := newModelKeys(gone).Revoke(context.Background(), "  "); !errors.Is(err, ErrInvalidDeps) {
		t.Fatalf("want ErrInvalidDeps for an empty hash, got %v", err)
	}
}

func TestRevokeMapsFailures(t *testing.T) {
	cases := map[string]struct {
		edit   func(*ModelKeys)
		status int
		want   error
	}{
		"no secrets":     {func(k *ModelKeys) { k.Secrets = nil }, 200, ErrInvalidDeps},
		"no parent":      {func(k *ModelKeys) { k.ParentSecret = "" }, 200, ErrInvalidDeps},
		"bad parent":     {func(k *ModelKeys) { k.ParentSecret = "projects/example-factory/secrets/x" }, 200, ErrNotFound},
		"forbidden":      {func(*ModelKeys) {}, 403, ErrUnauthorized},
		"server down":    {func(*ModelKeys) {}, 500, ErrRemote},
		"unacknowledged": {func(*ModelKeys) {}, 200, ErrRemote},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			srv, _ := serve(t, tc.status, `{}`)
			k := newModelKeys(srv)
			tc.edit(k)

			// Act
			err := k.Revoke(context.Background(), "h")

			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
}

func TestModelKeysDefaults(t *testing.T) {
	// Arrange
	k := &ModelKeys{}

	// Act
	base, now := k.base(), k.now()

	// Assert
	if base != DefaultOpenRouterBase || now.IsZero() {
		t.Fatalf("base %q now %v", base, now)
	}
}

func TestKeyUsageReadsUSDAsMicros(t *testing.T) {
	// Arrange
	srv, rec := serve(t, http.StatusOK, `{"data":{"hash":"abc123","usage":0.123456,"limit":3}}`)
	k := newModelKeys(srv)

	// Act
	micros, err := k.KeyUsage(context.Background(), "abc123")

	// Assert
	if err != nil || micros != 123_456 {
		t.Fatalf("micros %d err %v", micros, err)
	}
	if rec.Method != http.MethodGet || rec.Path != "/api/v1/keys/abc123" || rec.Auth != "Bearer sk-or-mgmt-parent" {
		t.Fatalf("request %+v", rec)
	}
}

func TestKeyUsageMapsFailures(t *testing.T) {
	cases := map[string]struct {
		edit   func(*ModelKeys)
		id     string
		status int
		body   string
		want   error
	}{
		"empty hash":     {func(*ModelKeys) {}, "", 200, `{}`, ErrInvalidDeps},
		"no secrets":     {func(k *ModelKeys) { k.Secrets = nil }, "h", 200, `{}`, ErrInvalidDeps},
		"no parent":      {func(k *ModelKeys) { k.ParentSecret = "" }, "h", 200, `{}`, ErrInvalidDeps},
		"unknown hash":   {func(*ModelKeys) {}, "h", 404, `{}`, ErrNotFound},
		"forbidden":      {func(*ModelKeys) {}, "h", 403, `{}`, ErrUnauthorized},
		"no usage":       {func(*ModelKeys) {}, "h", 200, `{"data":{"hash":"h"}}`, ErrRemote},
		"negative usage": {func(*ModelKeys) {}, "h", 200, `{"data":{"usage":-1}}`, ErrRemote},
		"absurd usage":   {func(*ModelKeys) {}, "h", 200, `{"data":{"usage":1e12}}`, ErrRemote},
		"not json":       {func(*ModelKeys) {}, "h", 200, `nope`, ErrRemote},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			srv, _ := serve(t, tc.status, tc.body)
			k := newModelKeys(srv)
			tc.edit(k)

			// Act
			micros, err := k.KeyUsage(context.Background(), tc.id)

			// Assert
			if !errors.Is(err, tc.want) || micros != 0 {
				t.Fatalf("want %v, got %d %v", tc.want, micros, err)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestMintChild_ReturnedLimitAndExpiryVerification(t *testing.T) {
	cases := []struct {
		name       string
		limitUSD   *float64
		expiryStr  string
		expiryRaw  string
		wantError  bool
		wantRevoke bool
	}{
		{
			name:       "correct values",
			limitUSD:   ptr(3.0),
			expiryStr:  "2026-10-28T13:40:00Z",
			wantError:  false,
			wantRevoke: false,
		},
		{
			name:       "missing limit",
			limitUSD:   nil,
			expiryStr:  "2026-10-28T13:40:00Z",
			wantError:  true,
			wantRevoke: true,
		},
		{
			name:       "larger limit",
			limitUSD:   ptr(5.0),
			expiryStr:  "2026-10-28T13:40:00Z",
			wantError:  true,
			wantRevoke: true,
		},
		{
			name:       "longer expiry",
			limitUSD:   ptr(3.0),
			expiryStr:  "2026-10-28T18:00:00Z",
			wantError:  true,
			wantRevoke: true,
		},
		{
			name:       "missing expiry",
			limitUSD:   ptr(3.0),
			expiryStr:  "",
			wantError:  true,
			wantRevoke: true,
		},
		{
			name:       "null expiry",
			limitUSD:   ptr(3.0),
			expiryRaw:  "null",
			wantError:  true,
			wantRevoke: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sawDelete bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/keys":
					w.WriteHeader(http.StatusCreated)
					var dataParts []string
					dataParts = append(dataParts, `"hash":"h-test"`)
					if tc.limitUSD != nil {
						dataParts = append(dataParts, fmt.Sprintf(`"limit":%v`, *tc.limitUSD))
					}
					if tc.expiryRaw != "" {
						dataParts = append(dataParts, fmt.Sprintf(`"expires_at":%s`, tc.expiryRaw))
					} else if tc.expiryStr != "" {
						dataParts = append(dataParts, fmt.Sprintf(`"expires_at":%q`, tc.expiryStr))
					}
					body := fmt.Sprintf(`{"key":"sk-or-v1-child","data":{%s}}`, strings.Join(dataParts, ","))
					_, _ = io.WriteString(w, body)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/keys/h-test":
					w.WriteHeader(http.StatusOK)
					var dataParts []string
					dataParts = append(dataParts, `"hash":"h-test"`)
					if tc.limitUSD != nil {
						dataParts = append(dataParts, fmt.Sprintf(`"limit":%v`, *tc.limitUSD))
					}
					if tc.expiryRaw != "" {
						dataParts = append(dataParts, fmt.Sprintf(`"expires_at":%s`, tc.expiryRaw))
					} else if tc.expiryStr != "" {
						dataParts = append(dataParts, fmt.Sprintf(`"expires_at":%q`, tc.expiryStr))
					}
					body := fmt.Sprintf(`{"data":{%s}}`, strings.Join(dataParts, ","))
					_, _ = io.WriteString(w, body)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/keys/h-test":
					sawDelete = true
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"deleted":true}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			k := newModelKeys(srv)
			key, id, err := k.MintChild(context.Background(), parentRef, 3_000_000, 100*time.Minute)
			if tc.wantError {
				if err == nil || !errors.Is(err, ErrRemote) {
					t.Fatalf("expected ErrRemote, got err=%v", err)
				}
				if key != "" || id != "" {
					t.Fatalf("expected empty key and id, got key=%q id=%q", key, id)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if key != "sk-or-v1-child" || id != "h-test" {
					t.Fatalf("expected key=sk-or-v1-child, id=h-test, got key=%q id=%q", key, id)
				}
			}
			if sawDelete != tc.wantRevoke {
				t.Fatalf("sawDelete=%v, want %v", sawDelete, tc.wantRevoke)
			}
		})
	}
}

func TestParseExpiryTime_RejectsMissingOrNull(t *testing.T) {
	cases := []struct {
		name string
		raw  json.RawMessage
	}{
		{"nil", nil},
		{"empty", json.RawMessage("")},
		{"whitespace", json.RawMessage("   ")},
		{"null", json.RawMessage("null")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseExpiryTime(tc.raw)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "missing or null expires_at") {
				t.Fatalf("unexpected error message: %v", err)
			}
		})
	}
}
