package github

import (
	"context"
	"fmt"
	"net/http"
)

// InstallationToken returns an installation token of the Client's App for
// the repository's installation (cached and renewed like every token the
// Client uses itself), or ErrNotInstalled.
//
// It exists for one caller: the controller's server-side source bundler
// (internal/gcp.SourceBundler), which fetches the attempt's commit over
// smart HTTP with the reader App (contracts/infrastructure.md, *Credential
// handoff* step 1). The token stays in the controller process: it is used
// as the fetch's BasicAuth password and is never written to a record, an
// artifact, a log or a worker's environment (constitution V).
func (c *Client) InstallationToken(ctx context.Context, owner, repo string) (string, error) {
	return c.token(ctx, owner, repo)
}

// RecordingToken mints a fresh token limited to a single repository and the
// three permissions used by the trusted recording publisher. The broad
// installation token cache is deliberately separate from this mint.
func (c *Client) RecordingToken(ctx context.Context, owner, repo string) (string, error) {
	return c.scopedToken(ctx, owner, repo, map[string]string{
		"actions":       "read",
		"contents":      "write",
		"pull_requests": "write",
	})
}

// RecordingPollerToken mints a fresh read-only token limited to a single
// repository for polling open pull requests, workflow runs, workflow files,
// and pull request comments.
func (c *Client) RecordingPollerToken(ctx context.Context, owner, repo string) (string, error) {
	return c.scopedToken(ctx, owner, repo, map[string]string{
		"actions":       "read",
		"contents":      "read",
		"pull_requests": "read",
	})
}

func (c *Client) scopedToken(ctx context.Context, owner, repo string, permissions map[string]string) (string, error) {
	id, err := c.InstallationForRepository(ctx, owner, repo)
	if err != nil {
		return "", err
	}
	jwt, err := c.App.JWT(ctx)
	if err != nil {
		return "", err
	}
	request := map[string]any{
		"repositories": []string{repo},
		"permissions":  permissions,
	}
	var reply struct {
		Token string `json:"token"`
	}
	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", c.apiBase(), id)
	if _, err := call(ctx, c.http(), http.MethodPost, endpoint, jwt, request, &reply); err != nil {
		return "", err
	}
	if reply.Token == "" {
		return "", fmt.Errorf("%w: empty recording token", ErrRemote)
	}
	return reply.Token, nil
}
