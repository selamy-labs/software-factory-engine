package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// DefaultAPIBase is the GitHub REST and GraphQL API.
const DefaultAPIBase = "https://api.github.com"

// ErrInvalidApp is returned when an App is missing a field or its key is
// not an RSA private key.
var ErrInvalidApp = errors.New("github: invalid app")

// App authenticates as a GitHub App: it signs the App JWT (RS256) with the
// private key it reads from Secret Manager by reference and exchanges it
// for installation tokens, cached until shortly before they expire. No
// token leaves the App except to the Authorization header of the calls
// the Client makes with it; callers never see one (contracts/
// infrastructure.md, *Credential handoff*; constitution V).
type App struct {
	// ID is the App ID, the JWT issuer.
	ID int64
	// KeySecret is the SecretReference name of the PEM private key.
	KeySecret string
	// Secrets reads the key.
	Secrets Secrets
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
	// APIBase is the API; empty means DefaultAPIBase.
	APIBase string
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu     sync.Mutex
	key    *rsa.PrivateKey
	tokens map[int64]installationToken
}

type installationToken struct {
	token  string
	expiry time.Time
}

// tokenRenewMargin is how long before expiry a cached token is renewed.
const tokenRenewMargin = 2 * time.Minute

func (a *App) validate() error {
	switch {
	case a == nil:
		return fmt.Errorf("%w: nil", ErrInvalidApp)
	case a.ID <= 0:
		return fmt.Errorf("%w: ID %d", ErrInvalidApp, a.ID)
	case a.KeySecret == "":
		return fmt.Errorf("%w: KeySecret is empty", ErrInvalidApp)
	case a.Secrets == nil:
		return fmt.Errorf("%w: Secrets is nil", ErrInvalidApp)
	}
	return nil
}

func (a *App) now() time.Time {
	if a.Now == nil {
		return time.Now()
	}
	return a.Now()
}

func (a *App) apiBase() string {
	if a.APIBase == "" {
		return DefaultAPIBase
	}
	return a.APIBase
}

func (a *App) http() *http.Client {
	if a.HTTP == nil {
		return http.DefaultClient
	}
	return a.HTTP
}

// privateKey reads and parses the key once.
func (a *App) privateKey(ctx context.Context) (*rsa.PrivateKey, error) {
	if a.key != nil {
		return a.key, nil
	}
	pemBytes, err := a.Secrets.Read(ctx, a.KeySecret)
	if err != nil {
		return nil, fmt.Errorf("github: read app key: %w", err)
	}
	key, err := ParseRSAPrivateKey(pemBytes)
	if err != nil {
		return nil, err
	}
	a.key = key
	return key, nil
}

// ParseRSAPrivateKey parses a PEM-encoded PKCS#1 or PKCS#8 RSA private key
// (the two formats GitHub issues App keys in).
func ParseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("%w: key is not PEM", ErrInvalidApp)
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: key is neither PKCS#1 nor PKCS#8: %v", ErrInvalidApp, err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%w: key is not RSA", ErrInvalidApp)
	}
	return key, nil
}

// JWT lifetime per GitHub's rules: at most 10 minutes, issued slightly in
// the past to absorb clock skew.
const (
	jwtBackdate = time.Minute
	jwtLifetime = 9 * time.Minute
)

// JWT returns a signed App JWT for the current time.
func (a *App) JWT(ctx context.Context) (string, error) {
	if err := a.validate(); err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	key, err := a.privateKey(ctx)
	if err != nil {
		return "", err
	}
	now := a.now()
	return SignRS256(key, map[string]any{"iat": now.Add(-jwtBackdate).Unix(), "exp": now.Add(jwtLifetime).Unix(), "iss": a.ID})
}

// SignRS256 returns the compact JWS of claims signed RS256 with key.
func SignRS256(key *rsa.PrivateKey, claims map[string]any) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("github: encode claims: %w", err)
	}
	signingInput := header + "." + base64.RawURLEncoding.EncodeToString(payload)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("github: sign jwt: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// InstallationToken returns a token for the installation, minting one
// when none is cached or the cached one is within tokenRenewMargin of its
// expiry. It is unexported from the port on purpose: only the Client's
// own calls carry it.
func (a *App) installationToken(ctx context.Context, installationID int64) (string, error) {
	a.mu.Lock()
	cached, ok := a.tokens[installationID]
	a.mu.Unlock()
	if ok && a.now().Add(tokenRenewMargin).Before(cached.expiry) {
		return cached.token, nil
	}
	jwt, err := a.JWT(ctx)
	if err != nil {
		return "", err
	}
	var body struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	url := fmt.Sprintf("%s/app/installations/%d/access_tokens", a.apiBase(), installationID)
	if _, err := call(ctx, a.http(), http.MethodPost, url, jwt, nil, &body); err != nil {
		return "", fmt.Errorf("github: mint installation token: %w", err)
	}
	if body.Token == "" {
		return "", fmt.Errorf("%w: empty installation token", ErrRemote)
	}
	a.mu.Lock()
	if a.tokens == nil {
		a.tokens = map[int64]installationToken{}
	}
	a.tokens[installationID] = installationToken{token: body.Token, expiry: body.ExpiresAt}
	a.mu.Unlock()
	return body.Token, nil
}
