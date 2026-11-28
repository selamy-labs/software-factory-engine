# internal/github

**Purpose.** The two GitHub ports of the factory and their one adapter.
`Reader` is what intake needs (FR-001, FR-002, FR-004, FR-005a): App
installation, one issue, branch existence, default branch head.
`Publisher` is what the publisher needs (contracts/publication.md): branch
head, a commit's recursive tree, a plain fast-forward push, draft pull
requests, readiness, the consolidated comment, feedback events, the
protected check run, and the squash merge. `Client` implements both over
the REST API (plus the one GraphQL mutation REST lacks: the draft toggle)
as a GitHub App, minting installation tokens from the App key it reads by
`SecretReference` through the `Secrets` port. No token is returned to a
caller except by `InstallationToken`, whose one caller is the
controller's server-side source bundler (constitution V; see
*Decisions*).

**What to read first.** `Publisher` and its errors in `publisher.go`; the
rulesets in `FakePublisher` (`fakepublisher.go`); `PushFastForward` in
`push.go` for how the push is fenced.

**API.** `Reader`, `Issue` (now with `Title`), `FakeReader`; `Publisher`,
`PullRequest`, `TreeEntry`, `ErrBranchMoved` / `BranchMovedError` /
`ObservedHead`, `ErrNotFastForward`, `ErrForbidden`,
`ErrPullRequestNotFound`, `ErrObjectNotFound`, `ErrPackInvalid`,
`ErrRemote` / `APIError`, `ReadyLabel`, `Conclusion`; `FakePublisher`
(`Objects`, `SetBranch`, `MoveBranch`, `DeleteBranch`, `History`,
`AddEvent`, `AddCheckRun`, `PR`, `ReadyCalls`, `Errors`, `AsPublisher`),
`Protected`, `ListTree`, `ModeString`; `App` (`JWT`, `ParseRSAPrivateKey`,
`SignRS256`), `Client` (with `InstallationToken`), `Secrets`,
`FakeSecrets`; the object builders
`Commit`, `WriteBlob`, `WriteTree`, `WriteCommit`, `Reachable`, `Pack`,
`EncodePack`, `File`, `Identity`.

**How the push works.** `PushFastForward` sends one smart-HTTP
receive-pack request (go-git's transport, `BasicAuth` with the
installation token) whose command line is `<expectedOld> <new>
refs/heads/<branch>` (`expectedOld` zero for creation). The server compares
`expectedOld` with the ref before updating it, the semantics of
`--force-with-lease=<branch>:<old>`, and the rulesets refuse any
non-fast-forward; no `+` and no force flag is ever sent. The pack is the
worker's self-contained packfile, read once locally first so a thin or
broken pack never reaches GitHub. After a refusal the head is re-read:
a head that is not `expectedOld` is `ErrBranchMoved` with the observed
head; otherwise the report text maps to `ErrNotFastForward`, `ErrForbidden`
or `ErrRemote`. The mapping of report text is the one judgement the
adapter makes; the fence itself is the server's.

**Rulesets in the fake.** On `factory/*` (`ProtectedPrefix`) the fake
refuses every non-fast-forward move and every deletion for everyone
(ruleset A) and every creation or update by a non-publisher identity
(ruleset B); `AsPublisher` and `MoveBranch`'s `asPublisher` play the two
identities. Objects are real git objects in a go-git memory store, so a
push carries a real pack and `Tree` walks real trees (F21).

**How to use and test.** `bazelisk test //internal/github:github_test`
(rapid, seed 336) runs the fakes, the App JWT and token cache, and the
REST and receive-pack adapter against an in-process fake of the GitHub
API. `TestClientAgainstRepository` runs the read-only part of the adapter
against a real repository when `FACTORY_GITHUB_TEST_REPO`,
`FACTORY_GITHUB_APP_ID` and `FACTORY_GITHUB_APP_KEY_FILE` are set
(`--test_env` each); it skips otherwise and never writes.

**Decisions this package makes that the contract leaves open.**

- `Client.InstallationToken(ctx, owner, repo)` is the one exported path
  to a token, for one caller: the controller's server-side source
  bundler (`internal/gcp.SourceBundler`, contracts/infrastructure.md
  *Credential handoff* step 1), which uses the reader App's token as the
  BasicAuth password of its fetch. The token stays in the controller
  process and never reaches a record, an artifact, a log or a worker.

- The `Secrets` port is structurally `internal/gcp.SecretReader`, so the
  controller's REST Secret Manager adapter serves the App key too; no
  Secret Manager client library was added.
- RS256 is `crypto/rsa` + `encoding/base64` (`SignRS256`); no JWT library.
- `CheckRun` takes the check name and the App ID, so trust in the check
  run is decided by the tenant policy, never by the name alone.
- `Conclusion` maps `success` and `failure`; anything else concluded
  (cancelled, skipped, timed out) is `OTHER`, which the publisher treats as
  not concluded.
- Installation tokens are cached per installation and renewed two minutes
  before expiry.
- List calls follow `Link: rel="next"` only to a URL on the API base's
  scheme and host, under its path and without user info; any other next
  link is `ErrRemote` and is never requested, so the installation token
  goes nowhere but `APIBase`.
- The draft toggle is GraphQL (`markPullRequestReadyForReview`,
  `convertPullRequestToDraft`); the label is REST. `SetReady` is
  idempotent.
- `FindPullRequest` (by head branch) exists so a crash between creating
  the draft pull request and recording its number opens no second one.
- `MergeSHA` on `PullRequest` lets the publisher adopt a merge that landed
  before a crash instead of merging twice.

**Owner.** Feature 002, T021 (Reader, fake) and T023 (Publisher, adapter).
