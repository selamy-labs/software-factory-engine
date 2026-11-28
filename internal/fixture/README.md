# internal/fixture

**Purpose.** The `model_route: none` path of T028: the deterministic
fixture worker and the scripted critic (`critic_route: none`) that let the
pilot run end to end without spending on a model
(specs/002-single-worker-batch-pilot/contracts/review.md, *Critic route and
budget*; contracts/job.md, *Launcher* step 5). Both run real `git` in the
launcher's clone with no user or system git configuration. The worker commits
as the tenant's `commit_author` from the signed request (`WorkInput.AuthorName`
and `AuthorEmail`); `Git` seeds `Software Factory <factory@example.invalid>`, which
`Env` overrides.

- **Worker** (`Work`): appends `- {item} attempt {epoch}` to
  `specs/002-single-worker-batch-pilot/evidence/fixture.md` (created when
  absent), stages that one path and commits
  `test(fixture): record attempt {epoch} of {item}` with the trailers
  `WorkInput.Trailers` exactly and in order (the request's
  `policy.commit_trailers`, rendered from the tenant policy; there is no
  default co-author, `ValidateTrailers` refuses an empty or non-round-
  tripping block). Installed hooks run as for
  any commit. `Pack` renders the new commit as a self-contained packfile
  (`git pack-objects --revs --stdout`, never a thin `git bundle`), which is
  what the publisher imports.
- **Critic** (`Review`): `git diff --name-only base_sha reviewed_sha` and
  the reviewed commit's message; C01 (every path under a prefix of the
  spec's `### Scope` section, parsed like the intake form) and C11 (the
  three trailers, `type(scope): subject`). SHIP with no findings, else
  REVISE with one BLOCKER per violated criterion (C01 `ACCEPTANCE`, C11
  `STYLE`), IDs `R{round}-{nn}`, `rubric_sha256` over the rubric bytes.
  The rubric must carry C01 and C11 (`ErrRubricCriterion`), or the
  controller would reject the manifest.

**What to read first.** `Work` and `Pack` in `work.go`; `Review` in
`critic.go`; `ScopePrefixes`/`InScope` in `scope.go`;
`ParseCommitMessage` in `commit.go`.

**API.** `Git{Dir, Env}` with `Run`/`RunRaw`; `WorkInput`, `WorkResult`,
`Work`, `Message`, `Pack`, `EvidencePath`, `ValidateTrailers`,
`TrailerLine`;
`ReviewInput`, `Review`, `CriterionScope`, `CriterionTrailers`;
`ScopePrefixes`, `InScope`; `CommitMessage`, `ParseCommitMessage`,
`SubjectOK`, `RequiredTrailers`; errors `ErrGit`, `ErrInvalidWork`,
`ErrInvalidReview`, `ErrRubricCriterion`.

**How to use and test.** `cmd/launcher` calls `Work` + `Pack` for
`KIND_WORK`/`none` and `Review` for `KIND_REVIEW`/`none`.
`bazelisk test //internal/fixture:fixture_test` (rapid, seed 336) runs
real `git` in temporary repositories (`GIT_CONFIG_GLOBAL=/dev/null`, a
temporary `HOME`, `commit.gpgsign=false`), imports the pack into a second
clone with `git unpack-objects`, and checks every critic manifest with
`review.ValidateManifest`.

**Owner.** Feature 002, T028.
