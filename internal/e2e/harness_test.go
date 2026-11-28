package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

// The simulated tenant: one target repository, one issue, one operator.
const (
	owner      = "example-org"
	repo       = "e2e-target"
	repository = owner + "/" + repo
	issueNo    = int64(7)
	optIn      = "factory"
	operator   = "example-operator"
	ciName     = "ci"
	ciApp      = int64(123456)
	itemID     = "e2e-fixture"
	itemName   = "items/" + itemID
	branch     = "factory/" + itemID
	parentKey  = "projects/example-factory/secrets/example-model-parent"
	specPath   = "specs/002-single-worker-batch-pilot/fixture-task.md"
	rubricPath = "specs/002-single-worker-batch-pilot/rubric.md"
	evidence   = "specs/002-single-worker-batch-pilot/evidence/"
	// maxSteps bounds the drive loop; one step is observe, claim, run the
	// job, publisher pass and CI.
	maxSteps = 40
)

var start = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)

// rubric is a verbatim copy of specs/002-single-worker-batch-pilot/rubric.md
// (that file has no Bazel package to depend on). It is baked into the
// controller (credentials.Task) and pinned by the controller and the
// publisher; the launcher fetches it from its attempt object, exactly as in
// production. The target repository carries neither it nor the spec.
const rubric = "# Review rubric (pinned by SHA-256 in every review job request)\n\n" +
	"The critic reports every criterion it can establish is violated, as a\n" +
	"`Finding` with the criterion ID. Uncertainty is a blocker of class\n" +
	"`CORRECTNESS`. The rubric is passed verbatim; the controller never edits it\n" +
	"between rounds.\n\n" +
	"| ID | Criterion | Default class |\n" +
	"| --- | --- | --- |\n" +
	"| C01 | Every path in the diff is inside the issue's declared Scope | `ACCEPTANCE` |\n" +
	"| C02 | Every item of the issue's Acceptance Criteria checklist is satisfied by the diff, with a test that would fail without the change | `ACCEPTANCE` |\n" +
	"| C03 | No behaviour is changed without a test; no test asserts only that code ran | `CORRECTNESS` |\n" +
	"| C04 | No lint, test or coverage suppression was added; no gate was weakened; no floor lowered | `SECURITY` |\n" +
	"| C05 | No placeholder: no TODO-only function, no stub contract, no interface with one speculative implementation | `MAINTAINABILITY` |\n" +
	"| C06 | No premature abstraction: a helper, interface or package introduced for a single call site is justified in the commit message | `MAINTAINABILITY` |\n" +
	"| C07 | No secret, token, key or credential-shaped literal anywhere in the diff | `SECURITY` |\n" +
	"| C08 | No input reaches a shell, a query or a file path without validation | `SECURITY` |\n" +
	"| C09 | Errors are handled or returned; none are swallowed | `CRASH` |\n" +
	"| C10 | Data written by the change is read back by a test (no write-only state) | `DATA_CORRUPTION` |\n" +
	"| C11 | Commit carries `Factory-Item`, `Factory-Attempt` and `Co-Authored-By` trailers; subject follows `type(scope): subject` | `STYLE` |\n" +
	"| C12 | Documentation touched by the change (README, spec, contract) is updated in the same diff | `MAINTAINABILITY` |\n"

// issueBody is the factory issue form as GitHub renders it.
const issueBody = intake.DefaultFormMarker + "\n\n" +
	"### Summary\n\nRecord one fixture attempt in the evidence log.\n\n" +
	"### Acceptance criteria\n\n- [ ] `evidence/fixture.md` names the item and the attempt\n\n" +
	"### Scope\n\n" + evidence + "\n"

// coAuthor is the tenant's `Co-Authored-By`, deliberately not the factory
// identity: the commit carries it only if the controller rendered the
// tenant policy into the request and the launcher wrote exactly that.
const coAuthor = "Example E2E Tenant <e2e-tenant@example.invalid>"

// taskSpec is the pinned task specification the scripted critic reads; its
// Scope bounds C01. scope is the section's text.
func taskSpec(scope string) string {
	return "# Fixture task\n\nAppend one line per attempt to the evidence log.\n\n### Scope\n\n" + scope + "\n"
}

// fakeClock is the one clock every component reads; it advances only when
// the drive loop or a cancel-and-wait says so.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.advance(d)
	return nil
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// signedObjects is the artifacts bucket behind V4-shaped signed URLs: the
// Signer issues `http://127.0.0.1:<port>/o/<object>?m=<method>&exp=<unix>`
// and the server honours exactly the URLs it issued, for their method,
// until their expiry on the shared clock, and a PUT only with the signed
// content-length-range header (403 otherwise, as GCS would).
type signedObjects struct {
	t         *testing.T
	artifacts store.Store
	clock     *fakeClock
	srv       *httptest.Server

	mu     sync.Mutex
	issued map[string]issuedURL
	// accesses are "METHOD object" in order, for P08-style assertions.
	accesses []string
	// delivered maps an epoch to the feedback IDs its credentials.json
	// carried when the launcher fetched it (A8).
	delivered map[int64][]string
	// criticFindings maps a review epoch to the earlier finding IDs its
	// credentials.json carried (critic_findings).
	criticFindings map[int64][]string
	// refused counts 403 responses.
	refused int
}

type issuedURL struct {
	object, method string
	expiry         time.Time
}

// The header internal/gcp.Signer signs into every PUT URL, with its
// default bound; the launcher must send it verbatim.
const (
	contentLengthRangeHeader = "x-goog-content-length-range"
	contentLengthRange       = "0,67108864"
)

func newSignedObjects(t *testing.T, artifacts store.Store, clock *fakeClock) *signedObjects {
	s := &signedObjects{t: t, artifacts: artifacts, clock: clock, issued: map[string]issuedURL{}, delivered: map[int64][]string{}, criticFindings: map[int64][]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

// SignedURL implements credentials.Signer.
func (s *signedObjects) SignedURL(object, method string, expiry time.Time) (string, error) {
	uri := "/o/" + object + "?m=" + method + "&exp=" + strconv.FormatInt(expiry.Unix(), 10)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issued[uri] = issuedURL{object: object, method: method, expiry: expiry}
	return s.srv.URL + uri, nil
}

func (s *signedObjects) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	u, ok := s.issued[r.URL.RequestURI()]
	if !ok || u.method != r.Method || s.clock.Now().After(u.expiry) ||
		(r.Method == http.MethodPut && r.Header.Get(contentLengthRangeHeader) != contentLengthRange) {
		s.refused++
		s.mu.Unlock()
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	s.accesses = append(s.accesses, r.Method+" "+u.object)
	s.mu.Unlock()
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		data, _, err := s.artifacts.Get(ctx, u.object)
		if errors.Is(err, store.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.noteDelivery(u.object, data)
		_, _ = w.Write(data)
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, gen, err := s.artifacts.Get(ctx, u.object)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := s.artifacts.Put(ctx, u.object, data, gen); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

// noteDelivery records the feedback IDs, and the earlier critic finding
// IDs, a credentials.json carried.
func (s *signedObjects) noteDelivery(object string, data []byte) {
	if !strings.HasSuffix(object, "/credentials.json") {
		return
	}
	var b credentials.Bundle
	if err := json.Unmarshal(data, &b); err != nil {
		return
	}
	var items []struct {
		ID string `json:"id"`
	}
	if len(b.Feedback) > 0 {
		_ = json.Unmarshal(b.Feedback, &items)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := []string{}
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	s.delivered[b.Epoch] = ids
	if len(b.CriticFindings) > 0 {
		earlier, _ := review.ParseEarlierFindings(b.CriticFindings)
		for _, f := range earlier {
			s.criticFindings[b.Epoch] = append(s.criticFindings[b.Epoch], f.ID)
		}
	}
}

// gitBundler is the test SourceBundler: it exports the fake repository's
// objects reachable from sha into a temporary bare repository and runs the
// host `git bundle create` there, with no user or system git configuration.
type gitBundler struct {
	t       *testing.T
	objects *memory.Storage
	calls   []string
}

func gitEnv(home string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.invalid", "GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.invalid",
	}
}

func runGit(dir string, stdin []byte, args ...string) error {
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = gitEnv(dir)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v: %v: %s", args, err, out)
	}
	return nil
}

// Bundle implements credentials.SourceBundler.
func (b *gitBundler) Bundle(_ context.Context, repo, sha string) (io.ReadCloser, error) {
	if repo != repository {
		return nil, fmt.Errorf("bundler: unknown repository %q", repo)
	}
	b.calls = append(b.calls, sha)
	pack, err := github.Pack(b.objects, plumbing.NewHash(sha), plumbing.ZeroHash)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(b.t.TempDir(), "bundle-")
	if err != nil {
		return nil, err
	}
	out := filepath.Join(dir, "source.bundle")
	bare := filepath.Join(dir, "repo.git")
	for _, step := range []struct {
		dir   string
		stdin []byte
		args  []string
	}{
		{dir, nil, []string{"init", "--quiet", "--bare", "-b", "main", bare}},
		{bare, pack, []string{"unpack-objects", "-q"}},
		{bare, nil, []string{"update-ref", "refs/heads/main", sha}},
		{bare, nil, []string{"bundle", "create", out, "HEAD", "main"}},
	} {
		if err := runGit(step.dir, step.stdin, step.args...); err != nil {
			return nil, err
		}
	}
	return os.Open(out)
}

// world is one simulated pilot: every package is the real one; only the
// external systems (GCS, Batch, GitHub, CI) are fakes, and the worker is
// the real launcher binary executed per job.
type world struct {
	t         *testing.T
	ctx       context.Context
	clock     *fakeClock
	state     *store.Memory
	art       *store.Memory
	gh        *github.FakePublisher
	reader    *github.FakeReader
	objects   *memory.Storage
	base      plumbing.Hash
	jobs      *batch.Fake
	signer    *signedObjects
	bundler   *gitBundler
	ctrl      *controller.Controller
	policy    publisher.TenantPolicy
	pubCfg    publisher.Config
	specText  []byte
	specPath  string
	launcher  string
	bin       string
	configSHA string
	// Telemetry tests use independent service providers and pass the reviewed
	// configuration to the actual launcher subprocess, never through the task.
	telemetryConfig  string
	publisherContext context.Context
	launcherLogs     []string

	passes    int
	checkRuns int64
	ciHeads   map[string]bool
	// jobSpecs is every Batch job's spec, captured at creation (A6).
	jobSpecs map[string]batch.JobSpec
	// maxLive is the largest Live() count seen after any step (A5).
	maxLive int
	// states is the item's state sequence with the actor that moved it.
	states []string
	last   string
	// readySeen records every (state, ready_sha, head) where the item was
	// READY, for the negative twin.
	readySeen []string
}

func newWorld(t *testing.T, specScope string) *world {
	t.Helper()
	w := &world{
		t: t, ctx: context.Background(), clock: &fakeClock{now: start},
		state: store.NewMemory(), art: store.NewMemory(),
		gh: github.NewFakePublisher(), reader: github.NewFakeReader(),
		ciHeads: map[string]bool{}, jobSpecs: map[string]batch.JobSpec{},
	}
	w.launcher = launcherPath(t)
	w.bin = fakeBin(t)
	w.specPath = specPath
	w.specText = []byte(taskSpec(specScope))

	// The target repository: main carries the hooks target only, like a
	// tenant repository; the spec, rubric and issue reach the worker as
	// attempt objects.
	w.objects = w.gh.Objects(owner, repo)
	prekConfig := `repos:
  - repo: local
    hooks:
      - id: go-format
        name: go-format
        entry: tools/hooks/run.sh gate go-format
        language: system
      - id: shell-lint
        name: shell-lint
        entry: tools/hooks/run.sh gate shell-lint
        language: system
      - id: affected-tests
        name: affected-tests
        entry: tools/hooks/run.sh affected-tests
        language: system
        stages: [pre-push]
      - id: suppressions
        name: suppressions
        entry: tools/hooks/run.sh gate suppressions
        language: system
`
	runSh := `#!/bin/sh
case "$1" in
  gate)
    case "$2" in
      go-format)
        if [ -f .reject-hook ]; then
          echo "hook rejection: .reject-hook present" >&2
          exit 1
        fi
        if command -v gofmt >/dev/null 2>&1; then
          unformatted=$(gofmt -l . 2>&1 || true)
          if [ -n "$unformatted" ]; then
            echo "unformatted files detected: $unformatted" >&2
            exit 1
          fi
        fi
        exit 0
        ;;
      shell-lint)
        sh -n tools/hooks/run.sh || exit 1
        exit 0
        ;;
      suppressions)
        target="NO""LINT"
        if grep -rn "$target" . --exclude="*.git*" --exclude="run.sh" 2>/dev/null; then
          echo "forbidden suppression detected" >&2
          exit 1
        fi
        exit 0
        ;;
      *)
        exit 1
        ;;
    esac
    ;;
  install)
    prek install --install-hooks -t pre-commit -t commit-msg -t pre-push
    ;;
  affected-tests)
    if [ -f tests/run_test.sh ]; then
      sh tests/run_test.sh || exit 1
    fi
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`
	prekHash := sha256.Sum256([]byte(prekConfig))
	w.configSHA = hex.EncodeToString(prekHash[:])
	testRunScript := `#!/bin/sh
if [ -f tests/assertion.txt ]; then
  grep -q '^pass$' tests/assertion.txt || { echo "test failed: assertion mismatch" >&2; exit 1; }
fi
exit 0
`
	base, err := github.Commit(w.objects, plumbing.ZeroHash, map[string]github.File{
		"README.md":               {Content: "# e2e target\n"},
		"tools/hooks/BUILD.bazel": {Content: "sh_binary(\n    name = \"install\",\n    srcs = [\"run.sh\"],\n    args = [\"install\"],\n)\n"},
		"tools/hooks/run.sh":      {Mode: filemode.Executable, Content: runSh},
		"tests/run_test.sh":       {Mode: filemode.Executable, Content: testRunScript},
		"tests/assertion.txt":     {Content: "pass\n"},
		".pre-commit-config.yaml": {Content: prekConfig},
	}, "chore(repo): initial commit\n")
	if err != nil {
		t.Fatal(err)
	}
	w.base = base
	w.gh.SetBranch(owner, repo, "main", base.String())
	w.reader.Installations[github.RepositoryKey(owner, repo)] = 1
	w.reader.Heads[github.RepositoryKey(owner, repo)] = base.String()
	w.reader.Issues[github.IssueKey(owner, repo, issueNo)] = github.Issue{
		Number: issueNo, State: github.IssueStateOpen, Title: "Record a fixture attempt", Body: issueBody, Labels: []string{optIn},
	}

	// The tenant policy, decided: operator account, protected check `ci`
	// and its App ID.
	w.policy = publisher.TenantPolicy{
		Policy:                feedback.Policy{OperatorAccounts: []string{operator}, CICheckName: ciName, CIAppID: ciApp},
		Owner:                 owner,
		PublisherApp:          "factory-publisher",
		CommitTrailers:        []string{publisher.TrailerItem, publisher.TrailerAttempt, publisher.TrailerCoAuthored},
		CoAuthoredBy:          coAuthor,
		CommitAuthor:          publisher.CommitIdentity{Name: github.Identity.Name, Email: github.Identity.Email},
		CriticCommentIdentity: "factory-critic[bot]",
	}
	w.policy.BillingSecret.Secret = parentKey
	w.pubCfg = publisher.DefaultConfig()
	w.pubCfg.Rubric = publisher.PinRubric(rubricPath, []byte(rubric))

	w.jobs = batch.NewFake(w.clock.Now)
	w.signer = newSignedObjects(t, w.art, w.clock)
	w.bundler = &gitBundler{t: t, objects: w.objects}
	profileBytes := readRunfile(t, "infra/profiles/standard-v1.json")
	profile, err := deploy.ParseProfile(profileBytes)
	if err != nil {
		t.Fatal(err)
	}
	cfg := controller.DefaultConfig()
	cfg.WorkerImage = "us-central1-docker.pkg.dev/example-factory/factory/worker"
	cfg.WorkerImageDigest = "sha256:" + strings.Repeat("ab", 32)
	cfg.WorkerServiceAccount = "worker@example-factory.iam.gserviceaccount.com"
	cfg.Profile, cfg.ProfileBytes = profile, profileBytes
	cfg.Rubric = &factoryv1.PinnedFile{Path: rubricPath, Sha256: w.pubCfg.Rubric.SHA256}
	cfg.TargetEvidence = w
	cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		repository: {
			Repository: repository, PinnedCommit: w.base.String(), ConfigSHA256: w.configSHA,
			DeclaredGates: fixtureDeclaredGates(), AllowDescendant: true,
		},
	}
	w.ctrl = &controller.Controller{
		State: w.state, Artifacts: w.art, Jobs: w.jobs, Clock: w.clock, Config: cfg,
		Preparer: &credentials.Preparer{
			Artifacts: w.art, Signer: w.signer, Bundler: w.bundler, Keys: credentials.NewFakeModelKeys(), Now: w.clock.Now,
			Task: &credentials.Task{
				Rubric: []byte(rubric), Admitted: w.state,
				Tenants: controller.TenantDir(w.tenantsDir()), AgentModel: "openrouter/e2e-unused",
			},
		},
	}
	return w
}

func fixtureDeclaredGates() []runner.GateDefinition {
	return []runner.GateDefinition{
		{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
		{Gate: runner.GateLinter, Command: "prek run --all-files shell-lint"},
		{Gate: runner.GateTestRunner, Command: "prek run --all-files affected-tests --hook-stage pre-push"},
		{Gate: runner.GateSuppressions, Command: "prek run --all-files suppressions"},
	}
}

// tenantsDir writes the tenant policy as the controller image bakes it,
// `{owner}.json`, so the controller renders the trailers through the same
// parser the publisher verifies with.
func (w *world) tenantsDir() string {
	w.t.Helper()
	dir := w.t.TempDir()
	data, err := json.Marshal(w.policy)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, owner+".json"), data, 0o644); err != nil {
		w.t.Fatal(err)
	}
	return dir
}

// launcherPath resolves the //cmd/launcher binary from the test's runfiles.
func launcherPath(t *testing.T) string {
	t.Helper()
	rel := os.Getenv("FACTORY_E2E_LAUNCHER")
	if rel == "" {
		t.Fatal("FACTORY_E2E_LAUNCHER is not set; run through bazelisk test //internal/e2e:e2e_test")
	}
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append([]string{filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel)}, candidates...)
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			p, err := filepath.Abs(c)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
	}
	t.Fatalf("launcher binary %s not found in runfiles (tried %v)", rel, candidates)
	return ""
}

// fakeBin is a directory holding a fake `bazelisk` that records its
// arguments in the bin directory and exits 0; it precedes the host PATH.
// It also provides the real `prek` binary for runner admission and gates.
func fakeBin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "bazelisk.args")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"//tools/hooks:install\" ]; then\n  if [ -f tools/hooks/run.sh ]; then\n    sh tools/hooks/run.sh install || exit 1\n  fi\nfi\nexit 0\n", argsFile)
	if err := os.WriteFile(filepath.Join(dir, "bazelisk"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bazel"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	realPrek := findPrekBinary(t)
	src, err := os.Open(realPrek)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(dir, "prek"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if gofmt := findGofmtBinary(t); gofmt != "" {
		if gSrc, err := os.Open(gofmt); err == nil {
			defer gSrc.Close()
			if gDst, err := os.OpenFile(filepath.Join(dir, "gofmt"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755); err == nil {
				defer gDst.Close()
				_, _ = io.Copy(gDst, gSrc)
			}
		}
	}
	return dir
}

func findRunfileBinary(envVar, defaultName string) string {
	rel := os.Getenv(envVar)
	if rel == "" {
		p, _ := exec.LookPath(defaultName)
		return p
	}
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append([]string{filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel)}, candidates...)
	}
	for _, c := range candidates {
		if p, err := filepath.Abs(c); err == nil {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p
			}
		}
	}
	p, _ := exec.LookPath(defaultName)
	return p
}

func findGofmtBinary(t *testing.T) string {
	t.Helper()
	return findRunfileBinary("GOFMT", "gofmt")
}

func findPrekBinary(t *testing.T) string {
	t.Helper()
	p := findRunfileBinary("PREK", "prek")
	if p == "" {
		t.Fatal("prek binary not found; ensure @multitool//tools/prek is in data or prek in PATH")
	}
	return p
}

func readRunfile(t *testing.T, rel string) []byte {
	t.Helper()
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append([]string{filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel)}, candidates...)
	}
	for _, c := range candidates {
		if b, err := os.ReadFile(c); err == nil {
			return b
		}
	}
	t.Fatalf("%s not found in runfiles (tried %v)", rel, candidates)
	return nil
}

// admit is intake.Admit for the fixture request.
// intakeAdmit runs intake.Admit for issue as the fixture requester, with
// id as the new item's ID.
func (w *world) intakeAdmit(issue int64, id string) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	cfg := intake.DefaultConfig()
	cfg.OptInLabel = optIn
	cfg.AllowedModelKeys = []string{parentKey}
	cfg.SpecPath = w.specPath
	cfg.TargetAllowlist, cfg.TargetEvidence = w.ctrl.Config.TargetAllowlist, w
	req := &factoryv1.IntakeRequest{
		Repository: repository, IssueNumber: issue, Label: optIn, Requester: "fixture:e2e",
		ModelKey: &factoryv1.SecretReference{Secret: parentKey},
		Limits:   &factoryv1.SpendLimits{TotalMicros: 10_000_000, PerAttemptMicros: 1_000_000, ModelCreditMicros: 500_000},
	}
	return intake.Admit(w.ctx, req, cfg, intake.Deps{
		Reader: w.reader, Store: w.state, Now: w.clock.Now, NewItemID: func() string { return id }, SpecBytes: w.specText,
		TenantDecided: publisher.DirPolicies{Dir: w.tenantsDir()}.Decided,
	})
}

func (w *world) admit() {
	w.t.Helper()
	decision, item, err := w.intakeAdmit(issueNo, itemID)
	if err != nil {
		w.t.Fatalf("admit: %v", err)
	}
	if item == nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || len(decision.GetReasons()) != 0 {
		w.t.Fatalf("not admitted: %v", decision)
	}
	// The admitted issue body (the bytes issue_body_sha256 hashes), which
	// intake writes create-only at admission; written here when this
	// intake does not, and checked when it does.
	name := credentials.IssueObject(item.GetName())
	stored, _, err := w.state.Get(w.ctx, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if _, err := w.state.Put(w.ctx, name, []byte(issueBody), 0); err != nil {
			w.t.Fatalf("issue body: %v", err)
		}
	case err != nil || string(stored) != issueBody:
		w.t.Fatalf("admitted issue body %q: %v", stored, err)
	}
	w.note("intake")
}

func (w *world) CheckAncestry(_ context.Context, _, ancestor, descendant string) (bool, error) {
	ancestorHash := plumbing.NewHash(ancestor)
	descHash := plumbing.NewHash(descendant)
	ancestorCommit, err := object.GetCommit(w.objects, ancestorHash)
	if err != nil {
		return false, err
	}
	descCommit, err := object.GetCommit(w.objects, descHash)
	if err != nil {
		return false, err
	}
	return ancestorCommit.IsAncestor(descCommit)
}

func (w *world) GetConfigHash(_ context.Context, _, commit string) (string, error) {
	cHash := plumbing.NewHash(commit)
	c, err := object.GetCommit(w.objects, cHash)
	if err != nil {
		return "", err
	}
	tree, err := c.Tree()
	if err != nil {
		return "", err
	}
	f, err := tree.File(".pre-commit-config.yaml")
	if err != nil {
		return "", err
	}
	content, err := f.Contents()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:]), nil
}

// publisher builds one publisher pass with a fresh pass ID.
func (w *world) publisher() *publisher.Publisher {
	w.passes++
	return &publisher.Publisher{
		State: w.state, Artifacts: w.art, GitHub: w.gh, Issues: publisher.IssueSource{Reader: w.reader},
		Policies: publisher.FakePolicies{owner: w.policy}, Now: w.clock.Now,
		PassID: fmt.Sprintf("publisher-%d", w.passes), Config: w.pubCfg,
	}
}

// step is one tick of the deployed schedule: a controller pass
// (controller.Pass: observe, then claim unless the observe settled an
// attempt), the created job run by the real launcher, a publisher pass,
// then CI concluding on a newly published head.
func (w *world) step(n int) {
	w.t.Helper()
	obs, claim, err := w.ctrl.Pass(w.ctx, itemName)
	if err != nil {
		w.t.Fatalf("step %d controller pass: %v", n, err)
	}
	if obs != nil {
		w.t.Logf("step %02d controller observe: epoch %d %s %q settled %d -> %s", n, obs.Epoch, obs.Outcome, obs.Reason, obs.SettledMicros, obs.State)
		w.assertCleanedUp(obs.Epoch)
	}
	w.note("controller.observe")
	w.trackLive()
	if claim != nil && !claim.Parked {
		w.t.Logf("step %02d controller claim: epoch %d %s job %s", n, claim.Epoch, claim.Kind, claim.JobID)
		w.note("controller.claim")
		w.runJob(n, claim.JobID)
		w.trackLive()
	}
	report, err := w.publisher().Pass(w.publisherCtx())
	if err != nil {
		w.t.Fatalf("step %d publisher: %v", n, err)
	}
	if len(report.Actions) > 0 {
		w.t.Logf("step %02d publisher: %s", n, strings.Join(report.Actions, "; "))
	}
	w.note("publisher")
	w.concludeCI(n)
	w.clock.advance(time.Minute)
}

// runJob plays Batch: the job runs the test launcher binary with the
// job's environment and ends SUCCEEDED or FAILED by its exit code.
func (w *world) runJob(n int, jobID string) {
	w.t.Helper()
	spec, ok := w.jobs.Spec(jobID)
	if !ok {
		w.t.Fatalf("job %s not created", jobID)
	}
	w.jobSpecs[jobID] = spec
	w.jobs.SetState(jobID, batch.StateRunning, "")
	w.clock.advance(2 * time.Minute)
	home := w.t.TempDir()
	cmd := exec.CommandContext(w.ctx, w.launcher)
	cmd.Dir = home
	cmd.Env = []string{
		"PATH=" + w.bin + ":" + os.Getenv("PATH"),
		"HOME=" + home,
		"PREK=" + filepath.Join(w.bin, "prek"),
	}
	for k, v := range spec.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if w.telemetryConfig != "" {
		cmd.Env = append(cmd.Env, "FACTORY_TELEMETRY_CONFIG="+w.telemetryConfig, "FACTORY_RELEASE=e2e-v1")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = os.Remove(filepath.Join(w.bin, "bazelisk.args"))
	err := cmd.Run()
	w.launcherLogs = append(w.launcherLogs, stderr.String())
	w.t.Logf("FULL STDERR:\n%s", stderr.String())
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		w.t.Fatalf("launcher %s: %v", jobID, err)
	}
	args, _ := os.ReadFile(filepath.Join(w.bin, "bazelisk.args"))
	w.t.Logf("step %02d batch job %s: launcher exit %d, bazelisk %q, %s", n, jobID, code, strings.TrimSpace(string(args)), lastLine(stderr.String()))
	if strings.TrimSpace(string(args)) != "run //tools/hooks:install" {
		w.t.Fatalf("job %s: hooks install not run as `bazelisk run //tools/hooks:install`: %q\n%s", jobID, args, stderr.String())
	}
	if code == 0 {
		w.jobs.SetState(jobID, batch.StateSucceeded, "")
		return
	}
	w.t.Logf("launcher stderr:\n%s", stderr.String())
	w.jobs.SetState(jobID, batch.StateFailed, fmt.Sprintf("exit %d", code))
}

func (w *world) publisherCtx() context.Context {
	if w.publisherContext != nil {
		return w.publisherContext
	}
	return w.ctx
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// concludeCI concludes the protected `ci` check run as success on every
// newly published head, as the target repository's CI would.
func (w *world) concludeCI(n int) {
	w.t.Helper()
	head := w.head()
	if head == "" || w.ciHeads[head] {
		return
	}
	w.ciHeads[head] = true
	w.checkRuns++
	w.gh.AddCheckRun(owner, repo, head, github.CheckRunRecord{ID: w.checkRuns, Name: w.policy.CICheckName, AppID: w.policy.CIAppID, Conclusion: factoryv1.CiResult_CONCLUSION_SUCCESS})
	w.t.Logf("step %02d ci: check run %d `%s` success on %s", n, w.checkRuns, w.policy.CICheckName, short(head))
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func (w *world) trackLive() {
	if live := len(w.jobs.Live()); live > w.maxLive {
		w.maxLive = live
	}
	if live := w.jobs.Live(); len(live) > 1 {
		w.t.Fatalf("A5: %d live jobs: %v", len(live), live)
	}
}

// note appends the item's state to the sequence when it changed.
func (w *world) note(actor string) {
	item := w.item()
	s := strings.TrimPrefix(item.GetState().String(), "STATE_")
	if item.GetState() == factoryv1.Item_STATE_PARKED {
		s += "(" + strings.TrimPrefix(item.GetParkedReason().String(), "PARKED_REASON_") + ")"
	}
	s = fmt.Sprintf("%s@%d", s, item.GetEpoch())
	if item.GetState() == factoryv1.Item_STATE_READY {
		w.readySeen = append(w.readySeen, fmt.Sprintf("ready_sha=%s head=%s", item.GetReadySha(), w.head()))
	}
	if s != w.last {
		w.states = append(w.states, actor+" -> "+s)
		w.last = s
	}
}

// --- durable-state readers ----------------------------------------------------

func (w *world) item() *factoryv1.Item {
	w.t.Helper()
	item := &factoryv1.Item{}
	w.read(w.state, itemName, item)
	return item
}

func (w *world) pilot() *factoryv1.PilotState {
	w.t.Helper()
	p := &factoryv1.PilotState{}
	w.read(w.state, controller.PilotStateName, p)
	return p
}

func (w *world) read(s store.Store, name string, m proto.Message) {
	w.t.Helper()
	data, _, err := s.Get(w.ctx, name)
	if err != nil {
		w.t.Fatalf("read %s: %v", name, err)
	}
	if err := proto.Unmarshal(data, m); err != nil {
		w.t.Fatalf("decode %s: %v", name, err)
	}
}

func (w *world) head() string {
	sha, _, err := w.gh.BranchHead(w.ctx, owner, repo, branch)
	if err != nil {
		w.t.Fatal(err)
	}
	return sha
}

func (w *world) intents() []*factoryv1.PublishIntent {
	w.t.Helper()
	names, err := w.state.List(w.ctx, itemName+"/intents/")
	if err != nil {
		w.t.Fatal(err)
	}
	var out []*factoryv1.PublishIntent
	for _, name := range names {
		in := &factoryv1.PublishIntent{}
		w.read(w.state, name, in)
		out = append(out, in)
	}
	return out
}

func (w *world) feedbackRecords() map[string]*factoryv1.FeedbackItem {
	w.t.Helper()
	names, err := w.state.List(w.ctx, feedback.Name(itemName, ""))
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]*factoryv1.FeedbackItem{}
	for _, name := range names {
		rec := &factoryv1.FeedbackItem{}
		w.read(w.state, name, rec)
		out[rec.GetId()] = rec
	}
	return out
}

// assertCleanedUp checks the controller withdrew an observed attempt's
// capability objects: only manifest.json and the logs remain.
func (w *world) assertCleanedUp(epoch int64) {
	w.t.Helper()
	for _, name := range []string{
		credentials.RequestObject(itemID, epoch), credentials.CredentialsObject(itemID, epoch), credentials.BundleObject(itemID, epoch),
		credentials.TaskObject(itemID, epoch, credentials.TaskSpec), credentials.TaskObject(itemID, epoch, credentials.TaskIssue),
		credentials.TaskObject(itemID, epoch, credentials.TaskRubric),
	} {
		if _, _, err := w.art.Get(w.ctx, name); !errors.Is(err, store.ErrNotFound) {
			w.t.Fatalf("credentials not cleaned up after epoch %d: %s (%v)", epoch, name, err)
		}
	}
}

// probeExpired replays the first issued PUT URL of epoch's manifest after
// its expiry: the signed-URL server must refuse it (403) and leave the
// stored manifest unchanged (F12, logic only: expired upload URLs are dead).
func (w *world) probeExpired(epoch int64) {
	w.t.Helper()
	object := credentials.ManifestObject(itemID, epoch)
	var uri string
	var expiry time.Time
	w.signer.mu.Lock()
	for k, u := range w.signer.issued {
		if u.object == object && u.method == http.MethodPut {
			uri, expiry = k, u.expiry
		}
	}
	w.signer.mu.Unlock()
	if uri == "" {
		w.t.Fatalf("no PUT URL was issued for %s", object)
	}
	before, _, err := w.art.Get(w.ctx, object)
	if err != nil {
		w.t.Fatal(err)
	}
	w.clock.advance(expiry.Sub(w.clock.Now()) + time.Second)
	req, err := http.NewRequestWithContext(w.ctx, http.MethodPut, w.signer.srv.URL+uri, strings.NewReader(`{"epoch":1,"outcome":"succeeded"}`))
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set(contentLengthRangeHeader, contentLengthRange)
	resp, err := w.signer.srv.Client().Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	_ = resp.Body.Close()
	after, _, err := w.art.Get(w.ctx, object)
	if err != nil {
		w.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden || !bytes.Equal(before, after) {
		w.t.Fatalf("expired upload URL for %s: status %d, manifest changed %v", object, resp.StatusCode, !bytes.Equal(before, after))
	}
	w.t.Logf("expired upload URL for %s refused: %d", object, resp.StatusCode)
}
