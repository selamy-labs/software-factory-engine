package gcp

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"time"

	"cloud.google.com/go/storage"
)

// DefaultIAMCredentialsBase is the IAM Service Account Credentials API.
const DefaultIAMCredentialsBase = "https://iamcredentials.googleapis.com"

// Signer is the credentials.Signer over one bucket: V4 signed URLs signed
// by the controller service account through `signBlob` (the account has
// `iam.serviceAccountTokenCreator` on itself; no key file exists,
// contracts/infrastructure.md layer 4 and *Credential handoff* step 4).
type Signer struct {
	// Bucket is the artifacts bucket name.
	Bucket string
	// ServiceAccount is the signing identity (GoogleAccessID).
	ServiceAccount string
	// Tokens yields the OAuth token signBlob is called with.
	Tokens AccessTokens
	// HTTP is the client for signBlob; nil means http.DefaultClient.
	HTTP *http.Client
	// Base is the IAM Credentials API; empty means
	// DefaultIAMCredentialsBase.
	Base string
	// Context is the pass context every signBlob call derives from (the
	// credentials.Signer port carries none); nil means
	// context.Background(). SignedURLContext overrides it per call.
	Context context.Context
	// MaxUploadBytes bounds every signed PUT: the URL signs the header
	// `x-goog-content-length-range: 0,{MaxUploadBytes}`, which the uploader
	// must send verbatim and Cloud Storage enforces (a larger body is
	// refused). Zero means DefaultMaxUploadBytes.
	MaxUploadBytes int64
}

// DefaultMaxUploadBytes bounds an object uploaded through a signed PUT
// (manifest.json and every log object): 64 MiB.
const DefaultMaxUploadBytes = 64 << 20

// ContentLengthRangeHeader is the signed header that bounds a PUT.
const ContentLengthRangeHeader = "x-goog-content-length-range"

// UploadHeaderValue is the value a PUT to a URL this signer produced must
// send in ContentLengthRangeHeader.
func (s *Signer) UploadHeaderValue() string {
	limit := s.MaxUploadBytes
	if limit <= 0 {
		limit = DefaultMaxUploadBytes
	}
	return fmt.Sprintf("0,%d", limit)
}

func (s *Signer) validate() error {
	switch {
	case s == nil:
		return fmt.Errorf("%w: signer is nil", ErrInvalidDeps)
	case s.Bucket == "":
		return fmt.Errorf("%w: signer: Bucket is empty", ErrInvalidDeps)
	case s.ServiceAccount == "":
		return fmt.Errorf("%w: signer: ServiceAccount is empty", ErrInvalidDeps)
	case s.Tokens == nil:
		return fmt.Errorf("%w: signer: Tokens is nil", ErrInvalidDeps)
	}
	return nil
}

// SignedURL implements credentials.Signer: a V4 URL for method on object
// until expiry, signed under Signer.Context. A PUT URL signs the
// content-length-range bound (UploadHeaderValue).
func (s *Signer) SignedURL(object, method string, expiry time.Time) (string, error) {
	return s.SignedURLContext(s.passContext(), object, method, expiry)
}

func (s *Signer) passContext() context.Context {
	if s == nil || s.Context == nil {
		return context.Background()
	}
	return s.Context
}

// SignedURLContext is SignedURL with the signBlob call bounded by ctx.
func (s *Signer) SignedURLContext(ctx context.Context, object, method string, expiry time.Time) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	var headers []string
	if method == http.MethodPut {
		headers = []string{ContentLengthRangeHeader + ":" + s.UploadHeaderValue()}
	}
	var signErr error
	url, err := storage.SignedURL(s.Bucket, object, &storage.SignedURLOptions{
		Scheme:         storage.SigningSchemeV4,
		GoogleAccessID: s.ServiceAccount,
		Method:         method,
		Expires:        expiry,
		Headers:        headers,
		SignBytes: func(b []byte) ([]byte, error) {
			sig, err := s.signBlob(ctx, b)
			signErr = err
			return sig, err
		},
	})
	if signErr != nil {
		return "", signErr
	}
	if err != nil {
		return "", fmt.Errorf("gcp: sign %s: %w", object, err)
	}
	return url, nil
}

// signBlob asks the IAM Credentials API to sign payload as ServiceAccount.
func (s *Signer) signBlob(ctx context.Context, payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	token, err := s.Tokens.AccessToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcp: signBlob token: %w", err)
	}
	base := s.Base
	if base == "" {
		base = DefaultIAMCredentialsBase
	}
	url := fmt.Sprintf("%s/v1/projects/-/serviceAccounts/%s:signBlob", base, s.ServiceAccount)
	in := struct {
		Payload string `json:"payload"`
	}{Payload: base64.StdEncoding.EncodeToString(payload)}
	var out struct {
		SignedBlob string `json:"signedBlob"`
	}
	if err := postJSON(ctx, orDefault(s.HTTP), "iamcredentials", http.MethodPost, url, token, in, &out); err != nil {
		return nil, err
	}
	sig, err := base64.StdEncoding.DecodeString(out.SignedBlob)
	if err != nil || len(sig) == 0 {
		return nil, fmt.Errorf("%w: iamcredentials: signedBlob is not base64", ErrRemote)
	}
	return sig, nil
}
