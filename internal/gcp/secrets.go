package gcp

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"regexp"
)

// DefaultSecretManagerBase is the Secret Manager API.
const DefaultSecretManagerBase = "https://secretmanager.googleapis.com"

// SecretReader reads one secret payload by its SecretReference name
// (`projects/{p}/secrets/{s}`, optionally `/versions/{v}`; absent means
// `latest`). The payload goes to the caller and nowhere else.
type SecretReader interface {
	Read(ctx context.Context, name string) ([]byte, error)
}

// SecretManager is the SecretReader over the Secret Manager REST API with
// the controller's own token.
type SecretManager struct {
	Tokens AccessTokens
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
	// Base is the API; empty means DefaultSecretManagerBase.
	Base string
}

var secretPattern = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/secrets/[A-Za-z0-9_-]{1,255}(/versions/(latest|[0-9]+))?$`)

// ErrInvalidSecretName is returned when the name is not a SecretReference resource name.
var ErrInvalidSecretName = fmt.Errorf("%w: secret name", ErrInvalidDeps)

// Read implements SecretReader.
func (s *SecretManager) Read(ctx context.Context, name string) ([]byte, error) {
	if s == nil || s.Tokens == nil {
		return nil, fmt.Errorf("%w: secret manager: Tokens is nil", ErrInvalidDeps)
	}
	if !secretPattern.MatchString(name) {
		return nil, fmt.Errorf("%w %q", ErrInvalidSecretName, name)
	}
	if !versioned.MatchString(name) {
		name += "/versions/latest"
	}
	token, err := s.Tokens.AccessToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcp: secret token: %w", err)
	}
	base := s.Base
	if base == "" {
		base = DefaultSecretManagerBase
	}
	var out struct {
		Payload struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if err := postJSON(ctx, orDefault(s.HTTP), "secretmanager", http.MethodGet, base+"/v1/"+name+":access", token, nil, &out); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(out.Payload.Data)
	if err != nil || len(data) == 0 {
		return nil, fmt.Errorf("%w: secretmanager: payload is not base64", ErrRemote)
	}
	return data, nil
}

var versioned = regexp.MustCompile(`/versions/[^/]+$`)
