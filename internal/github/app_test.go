package github_test

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

const keySecret = "projects/p/secrets/factory-publisher-key"

var testKey = mustKey()

func mustKey() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}

func pkcs1PEM(k *rsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
}

func pkcs8PEM(t *testing.T, k *rsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestJWTIsRS256OverTheClaims(t *testing.T) {
	// Arrange: an App whose key is in the fake secrets.
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	app := &github.App{ID: 42, KeySecret: keySecret, Secrets: github.FakeSecrets{keySecret: pkcs1PEM(testKey)}, Now: func() time.Time { return now }}

	// Act.
	token, err := app.JWT(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// Assert: three parts, RS256 header, claims iat/exp/iss, and a
	// signature the public key verifies.
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", token)
	}
	header, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if string(header) != `{"alg":"RS256","typ":"JWT"}` {
		t.Fatalf("header %s", header)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Iat, Exp, Iss int64
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Iss != 42 || claims.Iat != now.Add(-time.Minute).Unix() || claims.Exp != now.Add(9*time.Minute).Unix() {
		t.Fatalf("claims %+v", claims)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testKey.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
}

func TestParseRSAPrivateKeyFormats(t *testing.T) {
	// Arrange / Act / Assert: both PEM formats parse; junk and a non-RSA
	// PKCS#8 key do not.
	for name, pemBytes := range map[string][]byte{"pkcs1": pkcs1PEM(testKey), "pkcs8": pkcs8PEM(t, testKey)} {
		k, err := github.ParseRSAPrivateKey(pemBytes)
		if err != nil || k.N.Cmp(testKey.N) != 0 {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, pemBytes := range map[string][]byte{
		"not pem":   []byte("nope"),
		"bad der":   pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1, 2, 3}}),
		"not rsa":   ed25519PEM(t),
		"empty pem": pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY"}),
	} {
		if _, err := github.ParseRSAPrivateKey(pemBytes); !errors.Is(err, github.ErrInvalidApp) {
			t.Fatalf("%s: got %v, want ErrInvalidApp", name, err)
		}
	}
}

func ed25519PEM(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestAppValidation(t *testing.T) {
	// Arrange: Apps missing one field each, and one whose secret is absent.
	secrets := github.FakeSecrets{keySecret: pkcs1PEM(testKey)}
	cases := map[string]*github.App{
		"nil":        nil,
		"no id":      {KeySecret: keySecret, Secrets: secrets},
		"no secret":  {ID: 1, Secrets: secrets},
		"no secrets": {ID: 1, KeySecret: keySecret},
	}
	for name, app := range cases {
		// Act / Assert.
		if _, err := app.JWT(context.Background()); !errors.Is(err, github.ErrInvalidApp) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
	missing := &github.App{ID: 1, KeySecret: "projects/p/secrets/other", Secrets: secrets}
	if _, err := missing.JWT(context.Background()); err == nil || errors.Is(err, github.ErrInvalidApp) {
		t.Fatalf("missing secret: got %v", err)
	}
	if _, err := (github.FakeSecrets{}).Read(context.Background(), "x"); err == nil {
		t.Fatal("FakeSecrets read of an absent name succeeded")
	}
}

func TestInstallationTokenMintFailures(t *testing.T) {
	// Arrange: an API that answers the mint with an empty token, then 500.
	var status atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/installation") {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7})
			return
		}
		if s := status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": ""})
	}))
	defer srv.Close()
	app := &github.App{ID: 42, KeySecret: keySecret, Secrets: github.FakeSecrets{keySecret: pkcs1PEM(testKey)}, APIBase: srv.URL}
	client := &github.Client{App: app, APIBase: srv.URL}

	// Act / Assert: both are ErrRemote.
	if _, _, err := client.BranchHead(context.Background(), owner, repo, "main"); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("empty token: %v", err)
	}
	status.Store(http.StatusInternalServerError)
	if _, _, err := client.BranchHead(context.Background(), owner, repo, "main"); !errors.Is(err, github.ErrRemote) {
		t.Fatalf("500: %v", err)
	}
}
