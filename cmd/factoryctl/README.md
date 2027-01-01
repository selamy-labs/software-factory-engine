# cmd/factoryctl

**Purpose.** The operator CLI: `admit` builds an `IntakeRequest` from
flags, runs `intake.Admit` against the state bucket and the GitHub
reader, and prints the `IntakeDecision` as protojson. `park` parks one
item for the operator. `submit`, `status`, and `result` call the local Core
loopback gRPC service (`cli.Run` over `--endpoint`, default `127.0.0.1:8080`,
with optional `--token-file`).

```text
bazelisk run //cmd/factoryctl -- admit \
  --repository owner/name --issue N [--label factory] \
  --model-key projects/<p>/secrets/<s> \
  [--total-usd 25 --per-attempt-usd 5 --model-credit-usd 3] \
  [--requester fixture:<name>] \
  [--model-keys infra/profiles/model-keys.json] \
  [--spec specs/002-single-worker-batch-pilot/spec.md] \
  [--tenants infra/profiles/tenants] \
  [--checkout <checkout root>] \
  [--state-bucket <bucket>] \
  [--reader-app-id <id>] \
  [--reader-app-key-secret projects/<p>/secrets/factory-reader-app-key | --reader-app-key-file <local PEM>]
```

```text
bazelisk run //cmd/factoryctl -- park --item items/<id> --reason <text> \
  [--state-bucket <bucket>]
```

```text
bazelisk run //cmd/factoryctl -- submit --repository owner/name --issue N \
  --key <key> [--label <label>] [--model-key <secret>] [--requester <name>] \
  [--endpoint 127.0.0.1:8080] [--token-file <path>]

bazelisk run //cmd/factoryctl -- status --name items/<id> \
  [--endpoint 127.0.0.1:8080] [--token-file <path>]

bazelisk run //cmd/factoryctl -- result --name items/<id> --epoch <n> \
  [--artifact manifest] [--endpoint 127.0.0.1:8080] [--token-file <path>]
```

`park` moves the item to `PARKED` (`PARKED_REASON_OPERATOR`, the reason
in `parked_detail`, `ready_sha` cleared) by compare-and-swap on the item,
which frees K and the active item: the tool for a READY item whose PR was
merged outside the factory, or any item the operator abandons. It refuses
(exit 2, nothing written) a terminal item, a `PUBLISHING` item, an item
whose attempt is live and an item that holds the worker slot, and a CAS
lost to a concurrent pass (re-run it); it needs only the state bucket,
read and written with the operator's Application Default Credentials.
Exit 0 parked, 1 error.

Defaults from the environment: `--state-bucket` from
`FACTORY_STATE_BUCKET`, `--reader-app-id` from `FACTORY_READER_APP_ID`,
`--reader-app-key-secret` from `FACTORY_READER_APP_KEY_SECRET`. The
bucket, the App ID and one key source are required.

Exit codes: 0 admitted, 2 rejected (the decision with its reasons is
printed and recorded as `decisions/{item}` either way), 1 error. USD
limits left at 0 stay absent so intake fills the pilot defaults (D10);
`--requester fixture:<name>` selects the deterministic fixture worker
(`model_route: none`); pair it with
`--spec specs/002-single-worker-batch-pilot/fixture-task.md`. Admitting a
`fixture:` item against the default spec (`spec.md`, which has no `Scope`) or a
spec whose `Scope` omits `fixture.EvidencePath`
is refused at admission before any item or decision record is created (exit 1),
preventing wasted Cloud Batch runs, whereas real GitHub issue
admission uses the issue's `### Scope` section.

**What to read first.** `run`, `admit` and `loadConfig` in `main.go`;
`park` and `parkable` in `park.go`; `cli.Run` in `cli/cli.go`.

**Dry run.** `dryrun_test.go` runs `admit` over the checked-in tenant files,
`model-keys.json`, form and specs, with only GitHub and the bucket faked.
`example-org.json` has `commit_author` decided (`example-publisher[bot]`) and
admits, while `example-partner.json` still leaves `commit_author` blank and is
refused `TENANT_POLICY_UNDECIDED` (`TestDryRunCommitAuthorIsTheOnlyRefusal`).

**Decisions.**

- The allowlist is read from `infra/profiles/model-keys.json` and the
  pinned spec from the checkout, so the CLI runs from a checkout of this
  repository at the revision being deployed; the item records the spec's
  SHA-256 (FR-005a) and intake stores those exact bytes as
  `items/{id}/spec.md`, the copy every attempt of the item receives
  (the controller image carries no spec). The spec's path is a label;
  its bytes are the working tree's, committed or not, and are not
  compared with `HEAD` (the digest pins what attempts receive; admit from
  a clean checkout for a committed spec).
- Paths never depend on the process's working directory, which under
  `bazelisk run` is the runfiles tree. The checkout root is `--checkout`,
  else `BUILD_WORKSPACE_DIRECTORY` (set by `bazelisk run`), else the
  working directory; the defaults of `--model-keys`, `--spec` and
  `--tenants` resolve against it. A relative path given on the command
  line (including `--reader-app-key-file` and `--checkout`) resolves
  against the directory the command was typed in
  (`BUILD_WORKING_DIRECTORY`, else the working directory). The spec must
  lie inside the checkout (exit 1 otherwise), and the item pins it by its
  path relative to the checkout root (`specs/002-...`), however `--spec`
  was spelled. `park` reads no file.
- The tenant policies are read from `infra/profiles/tenants` in the same
  checkout (`--tenants`), the files the controller and publisher images
  bake: an issue whose owner has no policy, or an undecided one, is
  refused `TENANT_POLICY_UNDECIDED` (exit 2) instead of being admitted and
  then failing every controller pass; a policy file that cannot be parsed,
  and a tenants directory that is missing or unreadable (a wrong path, not
  an undecided tenant), is exit 1 with no decision recorded.
- GitHub is read as the `factory-reader` App (`readerFactory` in
  `reader.go`, `internal/github.Client`). Exactly one key source is
  required: the SecretReference (read from Secret Manager with the
  operator's Application Default Credentials, `gcloud auth
  application-default login`, needing `secretmanager.versions.access` on
  that secret) or `--reader-app-key-file`, a PEM file the operator holds;
  a file on the command line replaces a secret from the environment. The
  key is never printed or logged. A JWT is signed before the reader is
  returned, so a missing, unreadable or malformed key fails with exit 1
  before GitHub is read or anything is written.
- Item IDs are `item-<12 hex>` from `crypto/rand`, within intake's
  `^[a-z0-9-]{1,63}$`.

**How to use and test.** `bazelisk test //cmd/factoryctl:factoryctl_test`
(rapid, seed 336): admission, rejection, every usage error, every
dependency failure, the reader App over a key file and over Secret
Manager with Application Default Credentials (against a local stand-in
for the OAuth token endpoint, Secret Manager and GitHub), the key
failures that stop before any write, the GCS store opening against a
local endpoint, and `park` (a READY item parked and the next issue
admitted; every refusal, the lost CAS, every usage error). Only `main`
is untested.

**Owner.** Feature 002.
