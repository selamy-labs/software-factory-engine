package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/api/option"

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

var (
	keyOnce sync.Once
	testKey *rsa.PrivateKey
)

// appKey is one RSA key for every test (generation is slow).
func appKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	keyOnce.Do(func() {
		var err error
		if testKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	return testKey
}

func pkcs1(t *testing.T) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(appKey(t))}))
}

func pkcs8(t *testing.T) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(appKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// fakeGoogleAndGitHub answers the OAuth token exchange, the Secret
// Manager read of readerKey and the GitHub installation lookup, recording
// each request's method, path and authorization scheme.
func fakeGoogleAndGitHub(t *testing.T, pemKey string) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+strings.SplitN(r.Header.Get("Authorization"), " ", 2)[0])
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/token":
			_, _ = w.Write([]byte(`{"access_token":"ya29.operator","token_type":"Bearer","expires_in":3600}`))
		case strings.HasSuffix(r.URL.Path, ":access"):
			_ = json.NewEncoder(w).Encode(map[string]any{"payload": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(pemKey))}})
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id":1001}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func pointAt[T any](t *testing.T, v *T, value T) {
	t.Helper()
	old := *v
	*v = value
	t.Cleanup(func() { *v = old })
}

func TestReaderFactoryReadsTheKeyFromAFileTheOperatorHolds(t *testing.T) {
	// Arrange
	srv, seen := fakeGoogleAndGitHub(t, "")
	pointAt(t, &githubAPIBase, srv.URL)
	s := admitSettings{ReaderAppID: 101, ReaderKeyFile: writeFile(t, "reader.pem", pkcs1(t))}

	// Act
	reader, err := readerFactory(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	id, err := reader.InstallationForRepository(context.Background(), owner, repo)

	// Assert: the installation is looked up with the App JWT.
	if err != nil || id != 1001 {
		t.Fatalf("installation %d err %v", id, err)
	}
	client := reader.(*github.Client)
	if client.App.ID != 101 || strings.Join(*seen, "\n") != "GET /repos/"+owner+"/"+repo+"/installation Bearer" {
		t.Fatalf("app %d requests %v", client.App.ID, *seen)
	}
}

func TestReaderFactoryReadsTheKeyFromSecretManagerWithApplicationDefaultCredentials(t *testing.T) {
	// Arrange: a service-account credential whose token endpoint is local.
	srv, seen := fakeGoogleAndGitHub(t, pkcs1(t))
	creds, err := json.Marshal(map[string]string{
		"type": "service_account", "project_id": "p", "private_key_id": "k1", "private_key": pkcs8(t),
		"client_email": "operator@p.iam.gserviceaccount.com", "client_id": "1", "token_uri": srv.URL + "/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	pointAt(t, &secretManagerBase, srv.URL)
	pointAt(t, &githubAPIBase, srv.URL)
	pointAt(t, &adcOptions, []option.ClientOption{option.WithAuthCredentialsJSON(option.ServiceAccount, creds)})
	s := admitSettings{ReaderAppID: 101, ReaderKeySecret: readerKey}

	// Act
	reader, err := readerFactory(context.Background(), s)

	// Assert: the secret was read with a bearer token before any GitHub call.
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(*seen, "\n"); !strings.Contains(got, "GET /v1/"+readerKey+"/versions/latest:access Bearer") {
		t.Fatalf("requests:\n%s", got)
	}
	if reader.(*github.Client).App.KeySecret != readerKey {
		t.Fatal("key secret not wired")
	}
}

func TestReaderFactoryFailsBeforeAnythingIsReadOrWritten(t *testing.T) {
	cases := map[string]struct {
		settings func(t *testing.T) admitSettings
		adc      []option.ClientOption
		want     string
	}{
		"missing key file": {func(t *testing.T) admitSettings {
			return admitSettings{ReaderAppID: 1, ReaderKeyFile: filepath.Join(t.TempDir(), "nope.pem")}
		}, nil, "key file"},
		"key file not PEM": {func(t *testing.T) admitSettings {
			return admitSettings{ReaderAppID: 1, ReaderKeyFile: writeFile(t, "k.pem", "not a key")}
		}, nil, "not PEM"},
		"no application default credentials": {func(*testing.T) admitSettings {
			return admitSettings{ReaderAppID: 1, ReaderKeySecret: readerKey}
		}, []option.ClientOption{option.WithAuthCredentialsFile(option.ServiceAccount, "/nonexistent/creds.json")}, "application default credentials"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			pointAt(t, &adcOptions, tc.adc)
			f := newFixture(t)
			d := f.deps()
			d.newReader = readerFactory
			args := []string{"admit", "--repository", owner + "/" + repo, "--issue", "42", "--model-key", parentKey,
				"--checkout", f.checkout, "--state-bucket", "state", "--reader-app-id", "1"}
			s := tc.settings(t)
			if s.ReaderKeyFile != "" {
				args = append(args, "--reader-app-key-file", s.ReaderKeyFile)
			} else {
				args = append(args, "--reader-app-key-secret", s.ReaderKeySecret)
			}
			var out, errOut bytes.Buffer

			// Act
			code := run(args, noEnv, &out, &errOut, d)

			// Assert
			if code != exitError || out.Len() != 0 || !strings.Contains(errOut.String(), tc.want) {
				t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
			}
			if names, _ := f.store.List(context.Background(), ""); len(names) != 0 {
				t.Fatalf("nothing should be written, got %v", names)
			}
		})
	}
}

func TestADCTokenFailureIsReported(t *testing.T) {
	// Arrange: a credential whose token endpoint refuses.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	t.Cleanup(srv.Close)
	creds, _ := json.Marshal(map[string]string{
		"type": "service_account", "private_key_id": "k1", "private_key": pkcs8(t),
		"client_email": "operator@p.iam.gserviceaccount.com", "token_uri": srv.URL + "/token",
	})
	pointAt(t, &adcOptions, []option.ClientOption{option.WithAuthCredentialsJSON(option.ServiceAccount, creds)})

	// Act
	token, err := adcTokens{}.AccessToken(context.Background())

	// Assert
	if err == nil || token != "" || !strings.Contains(err.Error(), "application default credentials") {
		t.Fatalf("token %q err %v", token, err)
	}
}
