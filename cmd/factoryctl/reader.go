package main

import (
	"context"
	"fmt"
	"os"

	"google.golang.org/api/option"
	"google.golang.org/api/transport"

	"github.com/selamy-labs/software-factory-engine/internal/gcp"
	"github.com/selamy-labs/software-factory-engine/internal/github"
)

// Endpoints and credential options; a test points them at local
// stand-ins. adcOptions are appended to the cloud-platform scope when the
// operator's Application Default Credentials are looked up.
var (
	githubAPIBase     = github.DefaultAPIBase
	secretManagerBase = gcp.DefaultSecretManagerBase
	adcOptions        []option.ClientOption
)

// cloudPlatformScope is the OAuth scope of the Secret Manager read.
const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

// readerFactory builds the GitHub reader: internal/github.Client as the
// `factory-reader` App (contents:read, issues:read, metadata:read; B2).
// The private key is read either from Secret Manager by reference with the
// operator's Application Default Credentials, or from a local PEM file the
// operator holds (--reader-app-key-file). A JWT is signed before the
// reader is returned, so a missing, unreadable or malformed key fails here,
// before anything is read from GitHub or written to the state bucket. The
// key and every token stay inside the client; nothing prints them.
func readerFactory(ctx context.Context, s admitSettings) (github.Reader, error) {
	app := &github.App{ID: s.ReaderAppID, KeySecret: s.ReaderKeySecret, APIBase: githubAPIBase}
	if s.ReaderKeyFile != "" {
		app.KeySecret, app.Secrets = s.ReaderKeyFile, keyFile{}
	} else {
		app.Secrets = &gcp.SecretManager{Tokens: adcTokens{}, Base: secretManagerBase}
	}
	if _, err := app.JWT(ctx); err != nil {
		return nil, fmt.Errorf("factoryctl: reader app: %w", err)
	}
	return &github.Client{App: app, APIBase: githubAPIBase}, nil
}

// keyFile is the github.Secrets over a local file: the "name" is the path.
type keyFile struct{}

// Read implements github.Secrets.
func (keyFile) Read(_ context.Context, path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("factoryctl: reader app key file: %w", err)
	}
	return data, nil
}

// adcTokens is the gcp.AccessTokens over Application Default Credentials
// (the operator's `gcloud auth application-default login`, or the
// machine's service account).
type adcTokens struct{}

// AccessToken implements gcp.AccessTokens.
func (adcTokens) AccessToken(ctx context.Context) (string, error) {
	creds, err := transport.Creds(ctx, append([]option.ClientOption{option.WithScopes(cloudPlatformScope)}, adcOptions...)...)
	if err != nil {
		return "", fmt.Errorf("factoryctl: application default credentials: %w", err)
	}
	token, err := creds.TokenSource.Token()
	if err != nil {
		return "", fmt.Errorf("factoryctl: application default credentials: %w", err)
	}
	return token.AccessToken, nil
}
