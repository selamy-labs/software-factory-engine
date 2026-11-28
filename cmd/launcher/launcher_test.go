package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const (
	itemName   = "items/fixture-one"
	specPath   = "specs/002-single-worker-batch-pilot/fixture-task.md"
	rubricPath = "specs/002-single-worker-batch-pilot/rubric.md"
	specText   = "### Summary\n\nFixture.\n\n### Acceptance Criteria\n\n- [ ] one line\n\n### Scope\n\n- `specs/002-single-worker-batch-pilot/evidence/`\n"
	rubricText = "| ID | Criterion | Default class |\n| --- | --- | --- |\n" +
		"| C01 | Every path in the diff is inside the issue's declared Scope | `ACCEPTANCE` |\n" +
		"| C11 | Commit carries trailers; subject follows `type(scope): subject` | `STYLE` |\n"
	issueText = "### Summary\n\nRecord one fixture attempt.\n\n### Scope\n\n- `specs/002-single-worker-batch-pilot/evidence/`\n"
	// coAuthor is the tenant's `Co-Authored-By`, not the fixture identity:
	// the trailers must come from the request's policy.
	coAuthor   = "Tenant Bot <tenant-bot@example.dev>"
	agentModel = "openrouter/test-model"
)

// policy is the AttemptPolicy the controller renders for itemName at
// epoch.
func policy(epoch int64) *factoryv1.AttemptPolicy {
	return &factoryv1.AttemptPolicy{
		CommitAuthor: &factoryv1.CommitIdentity{DisplayName: fixture.IdentityName, Email: fixture.IdentityEmail},
		CommitTrailers: []*factoryv1.CommitTrailer{
			{Key: fixture.TrailerItem, Value: itemName},
			{Key: fixture.TrailerAttempt, Value: strconv.FormatInt(epoch, 10)},
			{Key: fixture.TrailerCoAuthor, Value: coAuthor},
		},
		AgentModel: agentModel,
	}
}

// pin pins text to the attempt object of name at epoch 2.
func pin(origin, name, text string) *factoryv1.PinnedFile {
	return &factoryv1.PinnedFile{Path: origin, Sha256: sha256Hex([]byte(text)), Object: credentials.TaskObject("fixture-one", 2, name)}
}

// childKey is key-shaped (so redaction must catch it) but is assembled here
// so no literal in the tree looks like a credential to the secrets gate.
var childKey = "sk-or-v1-" + strings.Repeat("0123456789abcdef", 3)

// repo is a temporary source repository and its bundle.
type repo struct {
	dir, head, base, configSHA string
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := (fixture.Git{Dir: dir}).Run(context.Background(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// newRepo seeds a repository and, when hooks is true, the hooks target;
// base and head are its one commit. It carries neither the spec nor the
// rubric: the launcher fetches those from their attempt objects.
func newRepo(t *testing.T, hooks bool) repo {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	git(t, dir, "init", "--quiet", "-b", "main")
	git(t, dir, "config", "commit.gpgsign", "false")
	writeFile(t, dir, "README.md", "seed\n")
	content := `#!/bin/sh
case "$1" in
  gate)
    case "$2" in
      go-format) exec gofmt -l . ;;
      shell-lint) exec shellcheck . ;;
      complexity) exec complexipy . --max-complexity-allowed 15 ;;
      *) exec /bin/true ;;
    esac
    ;;
  affected-tests) exec bazel test //... ;;
  *) exec "$@" ;;
esac
`
	writeFile(t, dir, "tools/hooks/run.sh", content)
	os.Chmod(filepath.Join(dir, "tools/hooks/run.sh"), 0o755)
	writeFile(t, dir, ".pre-commit-config.yaml", `repos:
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
      - id: complexity
        name: complexity
        entry: tools/hooks/run.sh gate complexity
        language: system
`)
	writeFile(t, dir, "tools/quality/package_coverage_floors.json", `{"internal/runner": 90.0}`)
	writeFile(t, dir, "tools/quality/check.sh", "#!/bin/sh\nexit 0\n")
	os.Chmod(filepath.Join(dir, "tools/quality/check.sh"), 0o755)
	if hooks {
		writeFile(t, dir, "tools/hooks/BUILD.bazel", "# hooks\n")
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "--quiet", "-m", "chore(repo): seed")
	head := git(t, dir, "rev-parse", "HEAD")
	data, _ := os.ReadFile(filepath.Join(dir, ".pre-commit-config.yaml"))
	return repo{dir: dir, head: head, base: head, configSHA: sha256Hex(data)}
}

// bundleOf renders the repository as a git bundle (what the controller's
// SourceBundler writes).
func bundleOf(t *testing.T, r repo) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "source.bundle")
	git(t, r.dir, "bundle", "create", out, "HEAD", "--all")
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// fakeTool writes an executable script and returns its path.
func fakeTool(t *testing.T, name, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nset -e\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// bazeliskScript records its arguments and working directory.
func bazeliskScript(t *testing.T) (path, record string) {
	t.Helper()
	record = filepath.Join(t.TempDir(), "bazelisk.log")
	return fakeTool(t, "bazelisk", "echo \"$PWD $*\" >> "+record+"\n"), record
}

// server serves the attempt's signed URLs and records every PUT; any
// request to another path is an error the test sees (P08: only the
// provided URLs are ever addressed).
type server struct {
	*httptest.Server
	mu      sync.Mutex
	puts    map[string][]byte
	other   []string
	expired map[string]bool
	putCode int
	request []byte
	creds   []byte
	bundle  []byte
	// task maps /spec, /issue and /rubric to their bytes.
	task map[string][]byte
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{puts: map[string][]byte{}, expired: map[string]bool{}, putCode: http.StatusOK, task: map[string][]byte{
		"/spec": []byte(specText), "/issue": []byte(issueText), "/rubric": []byte(rubricText),
	}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.Close)
	return s
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expired[r.URL.Path] {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	gets := map[string][]byte{"/request": s.request, "/credentials": s.creds, "/bundle": s.bundle}
	for path, data := range s.task {
		gets[path] = data
	}
	switch {
	case r.Method == http.MethodGet && gets[r.URL.Path] != nil:
		_, _ = w.Write(gets[r.URL.Path])
	case r.Method == http.MethodPut && r.Header.Get("x-goog-content-length-range") != "0,67108864":
		// The signed PUT binds this header; Cloud Storage refuses without it.
		s.other = append(s.other, "PUT without content-length-range "+r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodPut && (r.URL.Path == "/manifest" || r.URL.Path == "/log" || r.URL.Path == "/patch" || r.URL.Path == "/result"):
		body, _ := io.ReadAll(r.Body)
		s.puts[r.URL.Path] = body
		w.WriteHeader(s.putCode)
	default:
		s.other = append(s.other, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *server) manifest(t *testing.T) Manifest {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var m Manifest
	if err := json.Unmarshal(s.puts["/manifest"], &m); err != nil {
		t.Fatalf("manifest: %v (%q)", err, s.puts["/manifest"])
	}
	return m
}

// harness wires a request, credentials and Deps against the server.
type harness struct {
	t    *testing.T
	s    *server
	req  *factoryv1.JobRequest
	env  map[string]string
	deps Deps
	err  *bytes.Buffer
	bzl  string
}

func newHarness(t *testing.T, r repo, kind factoryv1.Attempt_Kind, route string) *harness {
	t.Helper()
	s := newServer(t)
	s.bundle = bundleOf(t, r)
	req := &factoryv1.JobRequest{
		Item: itemName, Epoch: 2, Kind: kind, Repository: "o/r", ParentSha: r.head, BaseSha: r.base,
		Spec:       pin(specPath, credentials.TaskSpec, specText),
		Rubric:     pin(rubricPath, credentials.TaskRubric, rubricText),
		Issue:      pin(credentials.IssueObject(itemName), credentials.TaskIssue, issueText),
		Policy:     policy(2),
		ModelRoute: route, ProfileDigest: "sha256:" + strings.Repeat("0", 64), ImageDigest: "sha256:" + strings.Repeat("0", 64),
		QueueBound: durationpb.New(10 * time.Minute), RunBound: durationpb.New(10 * time.Minute),
	}
	if kind == factoryv1.Attempt_KIND_REVIEW {
		req.ReviewRound = 1
	}
	bzl, record := bazeliskScript(t)
	prekTool := fakeTool(t, "prek", "echo \"prek 0.5.7\"\n")
	h := &harness{t: t, s: s, req: req, err: &bytes.Buffer{}, bzl: record}
	h.env = map[string]string{
		EnvRequestURL:     s.URL + "/request",
		EnvCredentialsURL: s.URL + "/credentials",
		"PREK":            prekTool,
	}
	pinned := r.base
	if kind == factoryv1.Attempt_KIND_WORK {
		pinned = r.head
		req.BaseSha = r.head
	}
	h.deps = Deps{
		Getenv:   func(k credentials.Key) string { return h.env[k.String()] },
		Client:   s.Client(),
		Workdir:  filepath.Join(t.TempDir(), "attempt"),
		Bazelisk: bzl,
		OpenCode: filepath.Join(t.TempDir(), "absent-opencode"),
		Stderr:   h.err,
		Now:      time.Now,
		CustomAllowlist: map[string]runner.TargetRepoPolicy{
			"o/r": {
				Repository:   "o/r",
				PinnedCommit: pinned,
				ConfigSHA256: r.configSHA,
				DeclaredGates: []runner.GateDefinition{
					{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
					{Gate: runner.GateLinter, Command: "prek run --all-files shell-lint"},
					{Gate: runner.GateTestRunner, Command: "prek run --all-files affected-tests"},
					{Gate: runner.GateComplexityGate, Command: "prek run --all-files complexity"},
				},
			},
		},
	}
	h.setCredentials(h.credentials(), nil)
	h.render()
	return h
}

// credentials is the attempt's credentials.json against the server.
func (h *harness) credentials() credentials.Bundle {
	u := h.s.URL
	return credentials.Bundle{
		Epoch: 2, SourceBundleURL: u + "/bundle", ModelKey: childKey,
		ManifestUploadURL: u + "/manifest", LogUploadURLs: map[string]string{LogObject: u + "/log"},
		TaskURLs: map[string]string{credentials.TaskSpec: u + "/spec", credentials.TaskIssue: u + "/issue", credentials.TaskRubric: u + "/rubric"},
	}
}

func (h *harness) render() {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(h.req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.s.request = data
	h.env[EnvRequestSHA256] = sha256Hex(data)
}

func (h *harness) setCredentials(b credentials.Bundle, feedback json.RawMessage) {
	b.Feedback = feedback
	data, err := json.Marshal(bundle{Bundle: b})
	if err != nil {
		h.t.Fatal(err)
	}
	h.s.creds = data
}

func (h *harness) run() int {
	h.t.Helper()
	code := run(context.Background(), h.deps)
	if len(h.s.other) != 0 {
		h.t.Fatalf("requests outside the provided URLs: %v", h.s.other)
	}
	return code
}

func (h *harness) putPaths() []string {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	var out []string
	for p := range h.s.puts {
		out = append(out, p)
	}
	return out
}

func TestRefusalsBeforeWork(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(h *harness)
		reason string
	}{
		{"env missing", func(h *harness) { delete(h.env, EnvCredentialsURL) }, "env-missing"},
		{"digest mismatch", func(h *harness) { h.env[EnvRequestSHA256] = strings.Repeat("0", 64) }, "request-digest-mismatch"},
		{"request not proto", func(h *harness) { h.s.request = []byte{0xff, 0xff}; h.env[EnvRequestSHA256] = sha256Hex(h.s.request) }, "request-invalid"},
		{"cache present", func(h *harness) {
			h.req.Cache = &factoryv1.CacheConfig{Mode: factoryv1.CacheConfig_MODE_READ_ONLY}
			h.render()
		}, "cache-configured"},
		{"unknown route", func(h *harness) { h.req.ModelRoute = "other"; h.render() }, "request-invalid: model_route"},
		{"review without rubric", func(h *harness) {
			h.req.Kind, h.req.ReviewRound, h.req.Rubric = factoryv1.Attempt_KIND_REVIEW, 1, nil
			h.render()
		}, "request-invalid: rubric"},
		{"review round 0", func(h *harness) { h.req.Kind = factoryv1.Attempt_KIND_REVIEW; h.render() }, "request-invalid: review_round"},
		{"issue not pinned", func(h *harness) { h.req.Issue = nil; h.render() }, "request-invalid: issue pin"},
		{"spec pinned to another attempt", func(h *harness) {
			h.req.Spec.Object = credentials.TaskObject("fixture-one", 3, credentials.TaskSpec)
			h.render()
		}, "request-invalid: spec pin"},
		{"no trailers", func(h *harness) { h.req.Policy = nil; h.render() }, "request-invalid: commit_trailers"},
		{"model without agent model", func(h *harness) {
			h.req.ModelRoute, h.req.Policy.AgentModel = routeOpenRouter, ""
			h.render()
		}, "request-invalid: agent_model"},
		{"request url expired", func(h *harness) { h.s.expired["/request"] = true }, "credential-expired"},
		{"credentials expired", func(h *harness) { h.s.expired["/credentials"] = true }, "credential-expired"},
		{"credentials not json", func(h *harness) { h.s.creds = []byte("{") }, "credentials-invalid"},
		{"credentials epoch mismatch", func(h *harness) {
			h.setCredentials(credentials.Bundle{Epoch: 1, SourceBundleURL: "x", ManifestUploadURL: "y"}, nil)
		}, "credentials-invalid"},
		{"request missing", func(h *harness) { h.env[EnvRequestURL] = h.s.URL + "/nowhere" }, "request-fetch-failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
			tc.mutate(h)
			h.s.other = nil

			// Act
			code := run(context.Background(), h.deps)

			// Assert
			if code != ExitRefused || !strings.Contains(h.err.String(), "refuse: "+tc.reason) {
				t.Fatalf("code %d stderr %q", code, h.err.String())
			}
			if len(h.putPaths()) != 0 {
				t.Fatalf("a refusal uploaded %v", h.putPaths())
			}
		})
	}
}

func TestInfraFailuresUploadAManifest(t *testing.T) {
	cases := []struct {
		name   string
		hooks  bool
		mutate func(h *harness)
		reason string
	}{
		{"hooks missing", false, func(*harness) {}, "hooks-missing"},
		{"bundle expired", true, func(h *harness) { h.s.expired["/bundle"] = true }, "credential-expired"},
		{"bundle not a bundle", true, func(h *harness) { h.s.bundle = []byte("nope") }, "bundle-invalid"},
		{"bundle tip mismatch", true, func(h *harness) { h.req.ParentSha = strings.Repeat("a", 40); h.render() }, "bundle-tip-mismatch"},
		{"spec digest mismatch", true, func(h *harness) { h.req.Spec.Sha256 = strings.Repeat("0", 64); h.render() }, "spec-digest-mismatch"},
		{"issue digest mismatch", true, func(h *harness) { h.s.task["/issue"] = []byte("edited after admission") }, "issue-digest-mismatch"},
		{"task url missing", true, func(h *harness) {
			b := h.credentials()
			delete(b.TaskURLs, credentials.TaskIssue)
			h.setCredentials(b, nil)
		}, "task-url-missing: task/issue.md"},
		{"task url expired", true, func(h *harness) { h.s.expired["/spec"] = true }, "credential-expired"},
		{"hooks install fails", true, func(h *harness) { h.deps.Bazelisk = fakeTool(t, "bazelisk", "exit 3\n") }, "hooks-install-failed"},
		{"unknown kind", true, func(h *harness) {
			h.req.Kind, h.req.ReviewRound = factoryv1.Attempt_KIND_REVIEW, 1
			h.req.Rubric.Sha256 = strings.Repeat("1", 64)
			h.render()
		}, "rubric-digest-mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			h := newHarness(t, newRepo(t, tc.hooks), factoryv1.Attempt_KIND_WORK, routeNone)
			tc.mutate(h)

			// Act
			code := h.run()

			// Assert
			m := h.s.manifest(t)
			if code != ExitOK || m.Outcome != OutcomeInfraFailure || m.Reason != tc.reason || m.Epoch != 2 {
				t.Fatalf("code %d manifest %+v stderr %s", code, m, h.err.String())
			}
			if m.Artifact != nil || len(h.s.puts["/log"]) == 0 {
				t.Fatalf("artifact %v log %q", m.Artifact, h.s.puts["/log"])
			}
		})
	}
}

func assertWorkArtifact(t *testing.T, a *Artifact, head string) {
	t.Helper()
	pack, err := base64.StdEncoding.DecodeString(a.BundleBase64)
	if err != nil || !bytes.HasPrefix(pack, []byte("PACK")) || sha256Hex(pack) != a.SHA256 {
		t.Fatalf("pack %v sha %s", err, a.SHA256)
	}
	if a.ParentSHA != head || a.CommitSHA == head || !fixture.SubjectOK(a.Subject) {
		t.Fatalf("artifact %+v", a)
	}
	if a.Trailers[fixture.TrailerItem] != itemName || a.Trailers[fixture.TrailerAttempt] != "2" || a.Trailers[fixture.TrailerCoAuthor] != coAuthor || len(a.Trailers) != 3 {
		t.Fatalf("trailers %v", a.Trailers)
	}
}

func assertWorkMetrics(t *testing.T, metricsRaw []byte) {
	t.Helper()
	metrics := &factoryv1.AttemptMetrics{}
	if err := protojson.Unmarshal(metricsRaw, metrics); err != nil {
		t.Fatal(err)
	}
	if metrics.GetCloneDuration() == nil || metrics.GetHookLatency()[stageInstall] == nil || metrics.GetHookLatency()[stagePreCommit] == nil {
		t.Fatalf("metrics %v", metrics)
	}
	if metrics.GetPeakMemoryBytes() <= 0 || metrics.GetPeakDiskBytes() <= 0 || metrics.GetPeakInodes() <= 0 {
		t.Fatalf("peaks %v", metrics)
	}
}

func TestFixtureWorkHappyPath(t *testing.T) {
	// Arrange
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeNone)

	// Act
	code := h.run()

	// Assert
	m := h.s.manifest(t)
	if code != ExitOK || m.Outcome != OutcomeSucceeded || m.Reason != "" || m.Artifact == nil {
		t.Fatalf("code %d manifest %+v stderr %s", code, m, h.err.String())
	}
	assertWorkArtifact(t, m.Artifact, r.head)
	assertWorkMetrics(t, m.Metrics)
	record, _ := os.ReadFile(h.bzl)
	clone := filepath.Join(h.deps.Workdir, "fixture-one-2", "work")
	if !strings.Contains(string(record), clone+" run //tools/hooks:install") {
		t.Fatalf("bazelisk record %q", record)
	}
	if paths := h.putPaths(); len(paths) != 2 {
		t.Fatalf("puts %v", paths)
	}
	if log := string(h.s.puts["/log"]); strings.Contains(log, childKey) || strings.Contains(log, h.s.URL+"/manifest") {
		t.Fatalf("log leaks: %s", log)
	}
}

// reviewRepo makes the fixture commit (or a bad one) on top of the seed so
// the review attempt has a reviewed_sha above base_sha.
func reviewRepo(t *testing.T, bad bool) repo {
	t.Helper()
	r := newRepo(t, true)
	if bad {
		writeFile(t, r.dir, "README.md", "changed\n")
		git(t, r.dir, "add", "-A")
		git(t, r.dir, "commit", "--quiet", "-m", "wip")
	} else {
		if _, err := fixture.Work(context.Background(), fixture.WorkInput{AuthorName: fixture.IdentityName, AuthorEmail: fixture.IdentityEmail, Dir: r.dir, Item: itemName, Epoch: 1, Trailers: policy(1).GetCommitTrailers()}); err != nil {
			t.Fatal(err)
		}
	}
	r.head = git(t, r.dir, "rev-parse", "HEAD")
	return r
}

func runScriptedCriticSubtest(t *testing.T, bad bool, verdict factoryv1.Verdict, findings int) {
	t.Helper()
	r := reviewRepo(t, bad)
	h := newHarness(t, r, factoryv1.Attempt_KIND_REVIEW, routeNone)
	b := h.credentials()
	b.CriticFindings = json.RawMessage(`[{"id":"R1-01","round":1,"fingerprint":"f","summary":"s"}]`)
	h.setCredentials(b, nil)

	code := h.run()

	m := h.s.manifest(t)
	if code != ExitOK || m.Outcome != OutcomeSucceeded || m.Artifact != nil {
		t.Fatalf("code %d manifest %+v stderr %s", code, m, h.err.String())
	}
	rm := &factoryv1.ReviewManifest{}
	if err := protojson.Unmarshal(m.Review, rm); err != nil {
		t.Fatal(err)
	}
	req := review.ManifestRequest{
		Item: itemName, Epoch: 2, Round: 1, ReviewedSHA: r.head, BaseSHA: r.base,
		RubricSHA256: sha256Hex([]byte(rubricText)), Rubric: []byte(rubricText), EarlierIDs: map[string]bool{"R1-01": true},
	}
	if err := review.ValidateManifest(rm, req); err != nil {
		t.Fatal(err)
	}
	if rm.GetVerdict() != verdict || len(rm.GetFindings()) != findings || rm.GetRound() != 1 {
		t.Fatalf("review %v", rm)
	}
	if findings > 0 && rm.GetFindings()[0].GetId() != "R1-02" {
		t.Fatalf("first finding %s, want R1-02", rm.GetFindings()[0].GetId())
	}
}

func TestScriptedCritic(t *testing.T) {
	cases := []struct {
		name     string
		bad      bool
		verdict  factoryv1.Verdict
		findings int
	}{
		{"ship", false, factoryv1.Verdict_VERDICT_SHIP, 0},
		{"revise", true, factoryv1.Verdict_VERDICT_REVISE, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runScriptedCriticSubtest(t, tc.bad, tc.verdict, tc.findings)
		})
	}
}

// opencodeWork is a fake agent that commits in --dir with the trailers;
// it also records its environment for the isolation assertions.
func opencodeWork(t *testing.T, envRecord string, exit int) string {
	t.Helper()
	return fakeTool(t, "opencode", `env > `+envRecord+`
echo "$@" > `+envRecord+`.args
while [ $# -gt 0 ]; do case "$1" in --dir) dir="$2"; shift;; --file) test -f "$2"; shift;; esac; shift; done
export GIT_CONFIG_GLOBAL=/dev/null
cd "$dir"
mkdir -p specs/002-single-worker-batch-pilot/evidence
echo agent >> specs/002-single-worker-batch-pilot/evidence/fixture.md
git add -A
git -c user.name=A -c user.email=a@b -c commit.gpgsign=false commit --quiet -m "feat(fixture): agent edit

Factory-Item: `+itemName+`
Factory-Attempt: 2
Co-Authored-By: A <a@b>"
exit `+string(rune('0'+exit))+"\n")
}

func TestAgentWork(t *testing.T) {
	// Arrange
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeOpenRouter)
	envRecord := filepath.Join(t.TempDir(), "env")
	h.deps.OpenCode = opencodeWork(t, envRecord, 0)
	h.setCredentials(h.credentials(), json.RawMessage(`[{"id":"f1","body":"quoted"}]`))

	// Act
	var feedback, task []byte
	h.deps.OnBeforeCleanup = func(root string) {
		feedback, _ = os.ReadFile(filepath.Join(root, agentFeedbackFile))
		task, _ = os.ReadFile(filepath.Join(root, agentTaskFile))
	}
	code := h.run()

	// Assert
	m := h.s.manifest(t)
	if code != ExitOK || m.Outcome != OutcomeSucceeded || m.Artifact == nil || m.Artifact.Subject != "feat(fixture): agent edit" {
		t.Fatalf("code %d manifest %+v stderr %s", code, m, h.err.String())
	}
	env, _ := os.ReadFile(envRecord)
	if !strings.Contains(string(env), agentKeyVariable+"="+childKey) || strings.Contains(string(env), "FACTORY_") {
		t.Fatalf("agent environment: %s", env)
	}
	if !strings.Contains(string(feedback), "quoted") || !strings.Contains(string(task), "Factory-Attempt: 2") || !strings.Contains(string(task), "### Scope") {
		t.Fatalf("feedback %q task %q", feedback, task)
	}
	if !strings.Contains(string(task), issueText) || !strings.Contains(string(task), "Co-Authored-By: "+coAuthor) || !strings.Contains(string(task), specText) {
		t.Fatalf("task.md lacks the issue, the tenant trailer or the spec: %q", task)
	}
	args, _ := os.ReadFile(envRecord + ".args")
	if !strings.Contains(string(args), "--model "+agentModel) {
		t.Fatalf("agent args %q, want the request's agent model", args)
	}
	if log := string(h.s.puts["/log"]); strings.Contains(log, childKey) {
		t.Fatal("log leaks the child key")
	}
}

func TestAgentWorkDisablesFileWatcher(t *testing.T) {
	// Arrange
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeOpenRouter)
	envRecord := filepath.Join(t.TempDir(), "env")
	h.deps.OpenCode = opencodeWork(t, envRecord, 0)

	// Act
	h.run()
	env, err := os.ReadFile(envRecord)
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if !strings.Contains(string(env), "OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER=1\n") {
		t.Fatalf("agent environment missing file watcher setting: %s", env)
	}
}

func TestAgentWorkFailures(t *testing.T) {
	cases := []struct {
		name    string
		tool    func(t *testing.T) string
		outcome string
		reason  string
	}{
		{"agent exits non-zero", func(t *testing.T) string { return opencodeWork(t, filepath.Join(t.TempDir(), "e"), 3) }, OutcomeSemanticFailure, "agent-exit-3"},
		{"agent makes no commit", func(t *testing.T) string { return fakeTool(t, "opencode", "exit 0\n") }, OutcomeSemanticFailure, "no-commit"},
		{"cli missing", func(t *testing.T) string { return filepath.Join(t.TempDir(), "opencode") }, OutcomeInfraFailure, "agent-cli-missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeOpenRouter)
			h.deps.OpenCode = tc.tool(t)

			// Act
			code := h.run()

			// Assert
			m := h.s.manifest(t)
			if code != ExitOK || m.Outcome != tc.outcome || m.Reason != tc.reason {
				t.Fatalf("code %d manifest %+v", code, m)
			}
		})
	}
}

func runAgentCriticSubtest(t *testing.T, script, outcome, reason string) {
	t.Helper()
	r := reviewRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_REVIEW, routeOpenRouter)
	h.req.ReviewRound = 3
	h.render()
	want := filepath.Join(t.TempDir(), "rubric.md")
	writeFile(t, filepath.Dir(want), "rubric.md", rubricText)
	h.deps.OpenCode = fakeTool(t, "opencode", "for f in \"$@\"; do case \"$f\" in */rubric.md) cmp -s \"$f\" "+want+";; esac; done\n"+script)

	code := h.run()

	m := h.s.manifest(t)
	if code != ExitOK || m.Outcome != outcome || m.Reason != reason {
		t.Fatalf("code %d manifest %+v stderr %s", code, m, h.err.String())
	}
	if outcome != OutcomeSucceeded {
		return
	}
	rm := &factoryv1.ReviewManifest{}
	if err := protojson.Unmarshal(m.Review, rm); err != nil {
		t.Fatal(err)
	}
	req := review.ManifestRequest{Item: itemName, Epoch: 2, Round: 3, ReviewedSHA: r.head, BaseSHA: r.base, RubricSHA256: sha256Hex([]byte(rubricText)), Rubric: []byte(rubricText)}
	if err := review.ValidateManifest(rm, req); err != nil {
		t.Fatalf("stamped manifest rejected: %v (%v)", err, rm)
	}
	if rm.GetRound() != 3 {
		t.Fatalf("round %d, want the request's review_round 3", rm.GetRound())
	}
}

func TestAgentCritic(t *testing.T) {
	written := `{"verdict":"VERDICT_REVISE","findings":[{"id":"R3-01","criterion":"C01","severity":"SEVERITY_BLOCKER","finding_class":"FINDING_CLASS_ACCEPTANCE","path":"README.md","summary":"out of scope"}],"item":"wrong","epoch":9}`
	cases := []struct {
		name    string
		script  string
		outcome string
		reason  string
	}{
		{"manifest written", "mkdir -p review\nprintf '%s' '" + written + "' > review/manifest.json\n", OutcomeSucceeded, ""},
		{"no manifest", "exit 0\n", OutcomeInfraFailure, "critic-no-manifest"},
		{"invalid manifest", "mkdir -p review\necho '{' > review/manifest.json\n", OutcomeInfraFailure, "critic-manifest-invalid"},
		{"agent exits non-zero", "exit 4\n", OutcomeInfraFailure, "agent-exit-4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runAgentCriticSubtest(t, tc.script, tc.outcome, tc.reason)
		})
	}
}

// TestAgentCriticReceivesItsEarlierFindings: the critic is attached its
// own earlier findings (findings.json, from credentials.json's
// critic_findings), told to number `R{review_round}-nn` after the round's
// earlier IDs, and given a review task.md without the work attempt's
// trailers or feedback.
func TestAgentCriticReceivesItsEarlierFindings(t *testing.T) {
	// Arrange: round 2 already holds R2-01 and R2-02 (the round is
	// reviewed again); round 1 holds R1-01.
	r := reviewRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_REVIEW, routeOpenRouter)
	h.req.ReviewRound = 2
	h.render()
	b := h.credentials()
	b.CriticFindings = json.RawMessage(`[{"id":"R1-01","round":1,"fingerprint":"f1","summary":"earlier one"},` +
		`{"id":"R2-01","round":2,"fingerprint":"f2","summary":"x"},{"id":"R2-02","round":2,"fingerprint":"f3","summary":"y"}]`)
	h.setCredentials(b, nil)
	record := filepath.Join(t.TempDir(), "args")
	h.deps.OpenCode = fakeTool(t, "opencode", "printf '%s\\n' \"$@\" > "+record+"\nmkdir -p review\n"+
		"printf '%s' '{\"verdict\":\"VERDICT_SHIP\"}' > review/manifest.json\n")

	// Act
	var findings, task []byte
	h.deps.OnBeforeCleanup = func(root string) {
		findings, _ = os.ReadFile(filepath.Join(root, agentFindingsFile))
		task, _ = os.ReadFile(filepath.Join(root, agentTaskFile))
	}
	code := h.run()

	// Assert
	m := h.s.manifest(t)
	if code != ExitOK || m.Outcome != OutcomeSucceeded {
		t.Fatalf("code %d manifest %+v stderr %s", code, m, h.err.String())
	}
	args, _ := os.ReadFile(record)
	if !strings.Contains(string(args), "review round 2: number the findings R2-03, R2-04") || !strings.Contains(string(args), agentFindingsFile) {
		t.Fatalf("critic args %s", args)
	}
	if !strings.Contains(string(findings), "earlier one") || !strings.Contains(string(findings), `"R2-02"`) {
		t.Fatalf("findings.json %s", findings)
	}
	if strings.Contains(string(task), "Required commit trailers") || strings.Contains(string(task), "feedback.json") ||
		!strings.Contains(string(task), "review round 2") || !strings.Contains(string(task), issueText) {
		t.Fatalf("review task.md %q", task)
	}

	// Arrange: critic_findings that do not parse.
	h2 := newHarness(t, r, factoryv1.Attempt_KIND_REVIEW, routeNone)
	b2 := h2.credentials()
	b2.CriticFindings = json.RawMessage(`{"id":1}`)
	h2.setCredentials(b2, nil)

	// Act
	code = h2.run()

	// Assert
	if m := h2.s.manifest(t); code != ExitOK || m.Outcome != OutcomeInfraFailure || m.Reason != "critic-findings-invalid" {
		t.Fatalf("code %d manifest %+v", code, m)
	}
}

// TestAgentCriticFindingIDsAreRenumbered: whatever IDs the model wrote
// (an earlier round's R1-01 for a persisting problem, a duplicate, a
// gap), the launcher renumbers the findings `R{review_round}-nn` from the
// round's first free number in the order written, so the manifest passes
// the publisher's ID checks instead of failing the attempt.
func TestAgentCriticFindingIDsAreRenumbered(t *testing.T) {
	// Arrange: round 2 already holds R2-01; round 1 holds R1-01, which the
	// model reuses, together with a duplicate and an out-of-round ID.
	r := reviewRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_REVIEW, routeOpenRouter)
	h.req.ReviewRound = 2
	h.render()
	b := h.credentials()
	b.CriticFindings = json.RawMessage(`[{"id":"R1-01","round":1,"fingerprint":"f1","summary":"earlier"},` +
		`{"id":"R2-01","round":2,"fingerprint":"f2","summary":"x"}]`)
	h.setCredentials(b, nil)
	finding := func(id, path string) string {
		return `{"id":"` + id + `","criterion":"C01","severity":"SEVERITY_BLOCKER","finding_class":"FINDING_CLASS_CORRECTNESS",` +
			`"path":"` + path + `","line":1,"summary":"wrong","minimal_fix":"fix"}`
	}
	written := `{"verdict":"VERDICT_REVISE","findings":[` + finding("R1-01", "a.go") + "," + finding("R1-01", "b.go") + "," +
		finding("X-9", "c.go") + `]}`
	h.deps.OpenCode = fakeTool(t, "opencode", "mkdir -p review\nprintf '%s' '"+written+"' > review/manifest.json\n")

	// Act
	code := h.run()

	// Assert
	m := h.s.manifest(t)
	if code != ExitOK || m.Outcome != OutcomeSucceeded {
		t.Fatalf("code %d manifest %+v stderr %s", code, m, h.err.String())
	}
	rm := &factoryv1.ReviewManifest{}
	if err := protojson.Unmarshal(m.Review, rm); err != nil {
		t.Fatal(err)
	}
	var ids, paths []string
	for _, f := range rm.GetFindings() {
		ids, paths = append(ids, f.GetId()), append(paths, f.GetPath())
	}
	if strings.Join(ids, ",") != "R2-02,R2-03,R2-04" || strings.Join(paths, ",") != "a.go,b.go,c.go" {
		t.Fatalf("ids %v paths %v", ids, paths)
	}
	req := review.ManifestRequest{
		Item: itemName, Epoch: 2, Round: 2, ReviewedSHA: r.head, BaseSHA: r.base,
		RubricSHA256: sha256Hex([]byte(rubricText)), Rubric: []byte(rubricText),
		EarlierIDs: map[string]bool{"R1-01": true, "R2-01": true},
	}
	if err := review.ValidateManifest(rm, req); err != nil {
		t.Fatalf("renumbered manifest refused: %v", err)
	}
}

func TestUploadFailures(t *testing.T) {
	// Arrange: the manifest PUT fails.
	h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	h.s.putCode = http.StatusInternalServerError

	// Act
	code := h.run()

	// Assert
	if code != ExitUnexpected || !strings.Contains(h.err.String(), "manifest-upload-failed") {
		t.Fatalf("code %d stderr %s", code, h.err.String())
	}

	// Arrange: no log URL was provided; the manifest alone is enough.
	h2 := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	h2.setCredentials(credentials.Bundle{Epoch: 2, SourceBundleURL: h2.s.URL + "/bundle", ManifestUploadURL: h2.s.URL + "/manifest"}, nil)

	// Act
	code = h2.run()

	// Assert
	if code != ExitOK || len(h2.putPaths()) != 1 {
		t.Fatalf("code %d puts %v", code, h2.putPaths())
	}

	// Arrange: the manifest PUT expired.
	h3 := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	h3.s.expired["/manifest"] = true

	// Act
	code = h3.run()

	// Assert
	if code != ExitUnexpected || !strings.Contains(h3.err.String(), "credential-expired") {
		t.Fatalf("code %d stderr %s", code, h3.err.String())
	}
}

func TestSecondAttemptURLsAreNeverAddressed(t *testing.T) {
	// Arrange: epoch 3's objects exist on the server but are not in this
	// attempt's credentials.json (P08, F12).
	h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	h.s.expired["/attempts/3/manifest"] = true

	// Act
	code := h.run()

	// Assert
	paths := h.putPaths()
	if code != ExitOK || len(paths) != 2 || len(h.s.other) != 0 {
		t.Fatalf("code %d puts %v other %v", code, paths, h.s.other)
	}
}

func TestRedactionProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// Arrange
		prefix := rapid.StringMatching(`[a-z ]{0,10}`).Draw(t, "prefix")
		key := rapid.OneOf(
			rapid.StringMatching(`sk-or-[A-Za-z0-9_-]{16,40}`),
			rapid.StringMatching(`[A-Za-z0-9+/=_-]{32,80}`),
		).Draw(t, "key")
		l := newLogger(nil)

		// Act
		l.Printf("%s %s", prefix, key)

		// Assert
		if out := string(l.Bytes()); strings.Contains(out, key) || !strings.Contains(out, Redacted) || keyPattern.MatchString(out) {
			t.Fatalf("log %q keeps %q", out, key)
		}
	})
}

func TestRedactKeepsShortTokens(t *testing.T) {
	// Arrange
	in := "item items/x epoch 2 outcome succeeded"

	// Act / Assert
	if Redact(in) != in {
		t.Fatalf("redacted %q", Redact(in))
	}
}

func TestMetricsHelpers(t *testing.T) {
	// Arrange
	status := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(status, []byte("Name:\tx\nVmHWM:\t    1234 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Act / Assert
	if vmHWM(status) != 1234*1024 || vmHWM(filepath.Join(t.TempDir(), "opencode")) != 0 {
		t.Fatalf("vmHWM %d", vmHWM(status))
	}
	if usedInodes(t.TempDir()) <= 0 || usedInodes("/nonexistent/path") != 0 {
		t.Fatal("inodes")
	}
	if diskBytes(context.Background(), filepath.Dir(status)) <= 0 || diskBytes(context.Background(), "/nonexistent/path") != 0 {
		t.Fatal("disk")
	}
	if peakMemoryBytes() <= 0 {
		t.Fatal("memory")
	}
}

func TestStatusErrorAndRealDeps(t *testing.T) {
	// Arrange
	e := &statusError{"PUT", 403}
	m := regexp.MustCompile(`^PUT: http 403$`)

	// Act
	d := realDeps(runner.TargetRepoPolicy{Repository: "example-org/software-factory"})

	// Assert
	if !m.MatchString(e.Error()) || d.Workdir == "" || d.Client == nil || d.Getenv == nil || d.Now == nil || d.Bazelisk != "bazelisk" || d.OpenCode != "opencode" {
		t.Fatalf("%q %+v", e.Error(), d)
	}
}

func TestRun_CleanupOnSuccess(t *testing.T) {
	h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	code := run(context.Background(), h.deps)
	if code != ExitOK {
		t.Fatalf("expected ExitOK, got %d", code)
	}
	m := h.s.manifest(t)
	if m.CleanupReceipt == nil || m.CleanupReceipt.Outcome != "cleaned" {
		t.Fatalf("expected cleanup outcome 'cleaned', got %+v", m.CleanupReceipt)
	}
	entries, _ := os.ReadDir(h.deps.Workdir)
	if len(entries) > 0 {
		t.Fatalf("expected workdir to be empty after cleanup, found %v", entries)
	}
}

func TestRun_CleanupOnFailure(t *testing.T) {
	h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	creds := h.credentials()
	creds.SourceBundleURL = h.s.URL + "/nonexistent-bundle"
	h.setCredentials(creds, nil)
	h.render()
	_ = run(context.Background(), h.deps)
	m := h.s.manifest(t)
	if m.CleanupReceipt == nil || m.CleanupReceipt.Outcome != "cleaned" {
		t.Fatalf("expected cleanup outcome 'cleaned' on failure, got %+v", m.CleanupReceipt)
	}
	entries, _ := os.ReadDir(h.deps.Workdir)
	if len(entries) > 0 {
		t.Fatalf("expected workdir to be empty after failure cleanup, found %v", entries)
	}
}

type cancelOnClient struct {
	client httpDoer
	cancel context.CancelFunc
	count  int
}

func (c *cancelOnClient) Do(req *http.Request) (*http.Response, error) {
	c.count++
	if c.count >= 3 {
		c.cancel()
	}
	return c.client.Do(req)
}

func TestRun_CleanupOnCancellation(t *testing.T) {
	h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	ctx, cancel := context.WithCancel(context.Background())
	h.deps.Client = &cancelOnClient{client: h.deps.Client, cancel: cancel}
	_ = run(ctx, h.deps)
	m := h.s.manifest(t)
	if m.CleanupReceipt == nil || m.CleanupReceipt.Outcome != "cleaned" {
		t.Fatalf("expected cleanup outcome 'cleaned' on cancellation, got %+v", m.CleanupReceipt)
	}
	entries, _ := os.ReadDir(h.deps.Workdir)
	if len(entries) > 0 {
		t.Fatalf("expected workdir to be empty after cancellation cleanup, found %v", entries)
	}
}

func TestLocalEvidenceContainsWorkerPatchAndGateReport(t *testing.T) {
	// Arrange
	r := newRepo(t, true)
	h := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeNone)
	credentials := h.credentials()
	credentials.LogUploadURLs[localPatchObject] = h.s.URL + "/patch"
	credentials.LogUploadURLs[localTestResultObject] = h.s.URL + "/result"
	h.setCredentials(credentials, nil)

	// Act
	code := h.run()

	// Assert
	if code != ExitOK || !strings.Contains(string(h.s.puts["/patch"]), "+") || !strings.Contains(string(h.s.puts["/result"]), "gate_report") {
		t.Fatalf("code=%d patch=%q result=%q stderr=%s", code, h.s.puts["/patch"], h.s.puts["/result"], h.err.String())
	}
}
