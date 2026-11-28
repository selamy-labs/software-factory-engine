package github

import "context"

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
