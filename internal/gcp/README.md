# internal/gcp

**Purpose.** The controller's real adapters for the three
`internal/credentials` ports, on nothing beyond the modules already in
`go.mod` (contracts/infrastructure.md *Credential handoff*, FR-007,
FR-026):

- `Signer` (`credentials.Signer`): V4 signed URLs via
  `storage.SignedURL` with `SignBytes` calling the IAM Credentials REST
  `projects/-/serviceAccounts/{email}:signBlob` endpoint, so the controller
  signs as its own service account with no key file
  (`iam.serviceAccountTokenCreator` on itself, layer 4). `signBlob` runs
  under `Signer.Context` (the pass context; `SignedURLContext` takes one
  per call). Every PUT URL signs `x-goog-content-length-range:
  0,{MaxUploadBytes}` (default 64 MiB, `UploadHeaderValue`), so the
  uploader must send that header verbatim and Cloud Storage refuses a
  larger body.
- `ModelKeys` (`credentials.ModelKeys`): OpenRouter child keys.
  `MintChild` reads the parent through a `SecretReader`, then
  `POST /api/v1/keys` with body `{name, limit, expires_at}` (`limit` is
  `credit_micros / 1e6` USD, `expires_at` is now + ttl in RFC 3339 with
  seconds); the key is `key` in the answer, the revocation ID
  `data.hash`. `Revoke` is `DELETE /api/v1/keys/{hash}`; 404 is a no-op.
  `KeyUsage` is `GET /api/v1/keys/{hash}`, `data.usage` USD as micro-USD
  (the controller's `UsageReader`, read before `Revoke`); any failure is
  an error, and the controller then settles the full model credit.
  The parent is read per call and never stored, returned or logged.
- `SourceBundler` (`credentials.SourceBundler`): in process over go-git's
  smart-HTTP transport, no `git` executable. One upload-pack request to
  `<host>/<owner>/<repo>.git` that wants the commit and has nothing
  (no depth, no side band, no thin pack), with the reader App
  installation token for that repository (`TokenSource.InstallationToken
  (ctx, owner, repo)`, implemented by `internal/github.Client`) as the
  BasicAuth password of user `x-access-token`. The pack is streamed to a
  temporary file in `TempDir`, bounded by `MaxBytes` (default 512 MiB,
  below the launcher's own bound), parsed once from that file with
  bounded memory (checksum, commit present; go-git's seekable parser, no
  in-memory object store), and returned as a v2 bundle stream written
  by hand: `# v2 git bundle`, `<sha> refs/heads/factory-source`, a blank
  line, then the pack read from the staged file (no second copy); closing
  the stream removes the file. On Cloud Run the staged file is in memory
  (contracts/infrastructure.md, *Controller memory*).
- Identity sources: `Metadata` (`AccessToken`, `Email` from the Compute
  metadata server) and `SecretManager` (`SecretReader` over the REST
  `:access` endpoint, `latest` when the reference names no version).

**What to read first.** The error set and `do`/`postJSON` in `gcp.go`;
then one adapter and its test.

**API.** `Signer`, `ModelKeys`, `SourceBundler`, `Metadata`,
`SecretManager`; ports `AccessTokens`, `TokenSource`, `SecretReader`;
`APIError` and the sentinels `ErrInvalidDeps`, `ErrUnauthorized`,
`ErrNotFound`, `ErrRemote`, `ErrInvalidSecretName`, `ErrParentKey`,
`ErrInvalidSource`; the `Default*Base` constants.

**Decisions this package makes.**

- **OpenRouter API shape.** Checked against the published reference on
  2026-10-28 (`openrouter.ai/docs/api-reference/api-keys/create-api-key`,
  `docs/features/provisioning-api-keys`): the key-management endpoints
  require a *management* key (an ordinary inference key answers 403), so
  the secret `factory-openrouter-parent` must hold a management key, and
  the child key is what workers spend with. `limit_reset` and
  `include_byok_in_limit` are left at their defaults (no reset; BYOK not
  counted). The child's name is `factory-attempt-<unix nanos>`: the port's
  `MintChild` carries no item or epoch.
- **Revoke needs the parent.** The port's `Revoke` carries only the hash
  and runs in a later pass than the mint, so `ModelKeys.ParentSecret`
  binds the adapter to the pilot's one allowlisted parent
  (`infra/profiles/model-keys.json`). The pilot's two tenants share that
  one parent (D-C); a tenant with its own parent would be a port change,
  not an adapter change.
- **Bundler: full ancestry, not depth 1.** go-git can fetch one commit
  by hash at depth 1, but a v2 bundle cannot express a shallow boundary
  (only prerequisites the receiver already holds), so `git clone`
  refuses a bundle whose commit lacks its parents. The bundle carries
  the commit and its whole ancestry and nothing newer. The host must
  allow wanting an unadvertised reachable commit (GitHub does:
  `allow-reachable-sha1-in-want`). Transport errors map as below:
  authentication or authorization refusals → `ErrUnauthorized`, a
  missing repository → `ErrNotFound`, everything else (unknown commit,
  unreadable pack, over the bound) → `ErrRemote`. The controller image
  stays distroless.
- **Error mapping.** 401/403 → `ErrUnauthorized`, 404 → `ErrNotFound`,
  anything else non-2xx and every transport failure → `ErrRemote`;
  `errors.As` yields the `*APIError` with the first 512 bytes of the body.
  No request body is ever echoed into an error.

**How to use and test.** Build each adapter with its `Base`, `HTTP` and
token source; `cmd/controller` does so in `wire.go`. `bazelisk test
//internal/gcp:gcp_test` (rapid, seed 336) runs every adapter over
httptest servers (request shaping, error mapping) and the bundler end to
end against the host's `git http-backend`: the produced bundle is read
back by `git bundle list-heads` and `git clone` (the launcher's two
commands) with `GIT_CONFIG_GLOBAL=/dev/null`. The host `git` is the
reference implementation in this test only; its absence fails the test. The live signer case runs only with
`FACTORY_SIGNER_TEST_BUCKET=<bucket>
FACTORY_SIGNER_TEST_SERVICE_ACCOUNT=<email> bazelisk test
//internal/gcp:gcp_test --test_env=FACTORY_SIGNER_TEST_BUCKET
--test_env=FACTORY_SIGNER_TEST_SERVICE_ACCOUNT` from a machine with the
metadata server; otherwise it skips.

**Owner.** Feature 002, T026.
