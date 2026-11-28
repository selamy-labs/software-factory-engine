# cmd/launcher

**Purpose.** The worker image's entry point (T027;
specs/002-single-worker-batch-pilot/contracts/job.md, *Launcher*;
contracts/infrastructure.md, *Credential handoff*; contracts/hooks.md
FR-009). `//infra/image:worker_image` packs it at
`/usr/local/bin/launcher`; the image's entry point execs it and fails
explicitly (exit 70, with its own message) if it is missing.

One attempt, in order:

1. Read `FACTORY_REQUEST_URL`, `FACTORY_REQUEST_SHA256`,
   `FACTORY_CREDENTIALS_URL` (the only capabilities in the environment).
2. GET the request, verify its SHA-256, decode `JobRequest`; refuse a
   `REVIEW` request with `review_round` 0 (`request-invalid: review_round`),
   a spec, issue or (review) rubric pin that does not name this attempt's
   own `task/` object, an invalid `policy.commit_trailers` block, an absent
   or malformed `policy.commit_author` (`display_name`, `email`;
   `request-invalid: commit_author`), an
   `openrouter` request without `policy.agent_model`, and a present `cache`
   (`cache-configured`, FR-021: no remote-cache flags are ever rendered).
3. GET `credentials.json` once (`internal/credentials.Bundle`; an optional
   `feedback` member is a work attempt's `feedback.json`, an optional
   `critic_findings` member a review attempt's own earlier findings,
   `critic-findings-invalid` when it does not parse); its epoch must
   equal the request's (I2).
4. GET the task inputs through `task_urls`: `task/spec.md`, `task/issue.md`
   (the issue body as admitted: the task description) and, for a review,
   `task/rubric.md`; each must hash to its pin (`spec-digest-mismatch`,
   `issue-digest-mismatch`, `rubric-digest-mismatch`). Nothing is read
   from the clone of the target repository, which carries none of them.
5. GET `source.bundle` to disk; `git bundle list-heads` must name
   `parent_sha` (`bundle-tip-mismatch`); `git clone`, `git checkout
   --detach parent_sha` (`clone_duration`).
6. `bazelisk run //tools/hooks:install` in the clone when
   `tools/hooks/BUILD.bazel` exists (`hook_latency["install"]`), else
   `infra_failure` / `hooks-missing` before any worker runs (H6).
7. Dispatch on `(kind, model_route)` with a deadline of task start +
   `run_bound` − `min(UploadReserve (3 min), run_bound/2)`, so the manifest
   is uploaded before Batch's `maxRunDuration` kills the task:
   `WORK`/`none` → `fixture.Work` with exactly `policy.commit_trailers` +
   `fixture.Pack` (`hook_latency["pre-commit"]` is the commit's
   wall-clock); `REVIEW`/`none` → `fixture.Review`, its finding IDs
   numbered `R{review_round}-nn` from `review.NextFindingNumber` over the
   earlier findings;
   `WORK`/`openrouter` → `opencode run` with `task.md` (the issue, exactly
   the policy's trailers and the spec), `feedback.json` and the child key
   in that child's environment only, then the new HEAD is packed; `REVIEW`/`openrouter` → `opencode run` with the rubric verbatim
   as a file, a review `task.md` (the issue and the spec; no trailers, no
   feedback) and `findings.json` (its own earlier findings, `[]` before
   the first receipt); it is told to number its findings
   `R{review_round}-nn` from the round's next free number, computes the
   diff itself and writes
   `review/manifest.json`, over which the launcher stamps the request's
   item, epoch, shas, round (the request's `review_round`) and rubric
   digest, and renumbers the findings `R{review_round}-nn` from that next
   free number in the order written (`readAgentManifest`), so an ID the
   model chose (an earlier round's ID, a duplicate) cannot fail the
   publisher's ID checks. The scripted critic stamps the same round. Every failure of a
   `REVIEW` attempt (`critic-no-manifest`, `critic-manifest-invalid`,
   `agent-exit-N`, `run-bound`, …) is reported as `infra_failure`
   (contracts/review.md: a failed review attempt counts as infra).
8. Measure peak memory (`/proc/self/status` VmHWM and children's
   `ru_maxrss`), disk (`du -sb`) and inodes (`statfs`); PUT `manifest.json`
   then `logs/launcher.log` to the signed URLs from `credentials.json` and
   nowhere else.

**manifest.json.** `{epoch, outcome: succeeded|semantic_failure|infra_failure,
reason, metrics (protojson AttemptMetrics), artifact?: {commit_sha,
parent_sha, bundle_base64, sha256, subject, trailers}, review?: protojson
ReviewManifest}`. The controller reads the first four
(`internal/controller.Manifest`); the publisher imports `artifact` (a
self-contained packfile, SHA-256 over the raw bytes); the receipt step
reads `review`.

**Exit codes.** 0: the manifest was uploaded (its `outcome` says how the
attempt ended). 70: refused before any work (`env-missing`,
`request-digest-mismatch`, `request-invalid`, `cache-configured`,
`credential-expired`, `credentials-invalid`). 1: the manifest could not be
uploaded.

**Secrecy.** No key or signed URL is ever printed; every log line is
redacted with `internal/intake`'s key pattern (which also redacts 40-hex
commit SHAs); child processes get a minimal environment with no
`FACTORY_*` variable; the child key reaches only the OpenCode process as
`OPENROUTER_API_KEY`.

**OpenCode invocation (flags from `opencode run --help`, 1.18.x; the end-to-end
behaviour with a live model is M1 evidence, not yet verified).**
`opencode run --dir <clone> --format json --auto --model <policy.agent_model>
[--variant high] --file <task.md> --file <feedback.json> -- "<instructions>"`
for work, or `--file <rubric.md> --file <task.md> --file <findings.json> -- "<instructions>"`
for review, run from the attempt root (`--` terminates OpenCode's greedy
`--file` array option before the positional prompt). For `openrouter/google/gemini-3.8-flash`, `--variant high`
is passed and `$HOME/.config/opencode/opencode.json` declares the agent variant
so that OpenCode enforces Patrick-selected High reasoning effort instead of
disabling thinking. No other environment variable is read: the
trailers and the model come from the signed request.

**What to read first.** `run` and `prepare` in `launcher.go`; the step
functions and the `routes` table in `steps.go`; `agent.go`.

**How to use and test.** `bazelisk test //cmd/launcher:launcher_test`
(rapid, seed 336): `run()` against an `httptest` server for every signed
URL, a temporary repository bundled with `git bundle`, a fake `bazelisk`
and fake `opencode` scripts; refusal, infra-failure, fixture work, scripted
critic (SHIP/REVISE, checked with `review.ValidateManifest`), agent work
and critic, upload failures, the P08 assertion that only the provided URLs
are addressed, and a property that no key-shaped token survives in the
log. P08 on the real image (as user 65532) is deployed evidence (T031).

**Owner.** Feature 002, T027.

## Tenant commit identity

The controller renders the tenant's approved name and email into the signed
request. Every child tool receives GIT_AUTHOR_NAME, GIT_AUTHOR_EMAIL,
GIT_COMMITTER_NAME and GIT_COMMITTER_EMAIL from those fields; the fixture
worker passes the same values explicitly to its Git subprocess. There is no
production fallback to the fixture seed identity. These fields are independent
of the Co-Authored-By trailer. The publisher verifies actual signatures because
an agent can deliberately override its environment. Missing legacy request
fields are refused before credential fetch; roll out compatible controller
and launcher images together. Tenant identity decisions remain unset here.
