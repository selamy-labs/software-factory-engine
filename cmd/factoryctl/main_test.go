package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const (
	owner, repo = "example-org", "fixture"
	issueNo     = int64(42)
	headSHA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	parentKey   = "projects/example-factory/secrets/example-model-parent"
	readerKey   = "projects/example-factory/secrets/example-reader-key"
	goodBody    = "<!-- factory-issue-form: v1 -->\n" +
		"### Summary\n\nAdd a thing.\n\n" +
		"### Acceptance Criteria\n\n- [ ] it works\n- [x] it is tested\n\n" +
		"### Scope\n\n- internal/thing/\n\n" +
		"### Technical approach\n\n_No response_\n"
)

func writeFile(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fixture is a store, a reader with one admissible issue, and a checkout
// holding the files the CLI reads at their default paths.
type fixture struct {
	t         *testing.T
	store     *store.Memory
	reader    *github.FakeReader
	checkout  string
	keys      string
	spec      string
	tenants   string
	newItemID string
}

// writeAt writes body at rel under root, creating its directories, and
// returns the absolute path.
func writeAt(t *testing.T, root, rel, body string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// decidedPolicy is a tenant policy with every field set.
const decidedPolicy = `{"owner":"example-org","publisher_app":"factory-publisher",` +
	`"billing_secret":{"secret":"` + parentKey + `"},` +
	`"commit_trailers":["Factory-Item","Factory-Attempt","Co-Authored-By"],` +
	`"commit_author": {"name": "Software Factory", "email": "factory@example.invalid"}, "co_authored_by":"Factory <factory@example.com>","critic_comment_identity":"factory-critic",` +
	`"operator_accounts":["operator"],"ci_check_name":"ci","ci_app_id":1}`

// tenantsDir is a directory holding policy as `{owner}.json`; an empty
// policy leaves the directory empty.
func tenantsDir(t *testing.T, policy string) string {
	t.Helper()
	dir := t.TempDir()
	if policy != "" {
		if err := os.WriteFile(filepath.Join(dir, owner+".json"), []byte(policy), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	reader := github.NewFakeReader()
	reader.Installations[github.RepositoryKey(owner, repo)] = 1001
	reader.Heads[github.RepositoryKey(owner, repo)] = headSHA
	reader.Issues[github.IssueKey(owner, repo, issueNo)] = github.Issue{Number: issueNo, State: github.IssueStateOpen, Body: goodBody, Labels: []string{DefaultLabel}}
	root := t.TempDir()
	return &fixture{
		t:         t,
		newItemID: "item-000000000001",
		store:     store.NewMemory(),
		reader:    reader,
		checkout:  root,
		keys:      writeAt(t, root, DefaultModelKeysPath, `{"allowed":[{"secret":"`+parentKey+`","tenant":"example-org"}]}`),
		spec:      writeAt(t, root, DefaultSpecPath, "# spec\n\n## Scope\n- `cmd/factoryctl/`\n- `specs/002-single-worker-batch-pilot/evidence/fixture.md`\n"),
		tenants:   filepath.Dir(writeAt(t, root, DefaultTenantsPath+"/"+owner+".json", decidedPolicy)),
	}
}

func testTargetPolicy(repository string) runner.TargetRepoPolicy {
	return runner.TargetRepoPolicy{
		Repository:      repository,
		PinnedCommit:    headSHA,
		ConfigSHA256:    strings.Repeat("a", 64),
		AllowDescendant: true,
		DeclaredGates: []runner.GateDefinition{
			{Gate: runner.GateFormatting, Description: "Formatting", Command: "prek run --all-files go-format"},
		},
	}
}

func (f *fixture) deps() deps {
	allowlist := map[string]runner.TargetRepoPolicy{owner + "/" + repo: testTargetPolicy(owner + "/" + repo)}
	for _, d := range dryRuns {
		repository := d.owner + "/" + d.repo
		allowlist[repository] = testTargetPolicy(repository)
	}
	return deps{
		newStore:        func(context.Context, string) (store.Store, error) { return f.store, nil },
		newReader:       func(context.Context, admitSettings) (github.Reader, error) { return f.reader, nil },
		now:             func() time.Time { return time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC) },
		newItemID:       func() string { return f.newItemID },
		targetAllowlist: allowlist,
	}
}

func (f *fixture) args(extra ...string) []string {
	return append([]string{"admit", "--repository", owner + "/" + repo, "--issue", "42", "--model-key", parentKey,
		"--checkout", f.checkout, "--model-keys", f.keys, "--spec", f.spec, "--tenants", f.tenants, "--state-bucket", "state",
		"--reader-app-id", "101", "--reader-app-key-file", "/operator/reader.pem"}, extra...)
}

func noEnv(credentials.Key) string { return "" }

func decisionOf(t *testing.T, out string) *factoryv1.IntakeDecision {
	t.Helper()
	d := &factoryv1.IntakeDecision{}
	if err := protojson.Unmarshal([]byte(out), d); err != nil {
		t.Fatalf("output is not an IntakeDecision: %v\n%s", err, out)
	}
	return d
}

func TestAdmitPrintsTheAdmittedDecisionAndWritesTheItem(t *testing.T) {
	// Arrange
	f := newFixture(t)
	var out, errOut bytes.Buffer

	// Act
	code := run(f.args("--requester", "fixture:smoke", "--total-usd", "10", "--per-attempt-usd", "2.5", "--model-credit-usd", "1"), noEnv, &out, &errOut, f.deps())

	// Assert
	d := decisionOf(t, out.String())
	if code != exitAdmitted || d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || d.GetItem() != "items/item-000000000001" || errOut.Len() != 0 {
		t.Fatalf("code %d decision %v err %q", code, d, errOut.String())
	}
	data, _, err := f.store.Get(context.Background(), intake.ItemName("item-000000000001"))
	if err != nil {
		t.Fatal(err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		t.Fatal(err)
	}
	limits := item.GetRequest().GetLimits()
	if item.GetRequest().GetRequester() != "fixture:smoke" || limits.GetTotalMicros() != 10_000_000 || limits.GetPerAttemptMicros() != 2_500_000 || limits.GetModelCreditMicros() != 1_000_000 {
		t.Fatalf("item request %v", item.GetRequest())
	}
}

func TestAdmitRejectionPrintsReasonsAndExitsTwo(t *testing.T) {
	// Arrange
	f := newFixture(t)
	var out bytes.Buffer

	// Act
	code := run(f.args("--model-key", "projects/example-factory/secrets/other"), noEnv, &out, io.Discard, f.deps())

	// Assert
	d := decisionOf(t, out.String())
	if code != exitRejected || d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || len(d.GetReasons()) == 0 {
		t.Fatalf("code %d decision %v", code, d)
	}
}

// Round-3 S2: an issue whose owner has no tenant policy, or an undecided
// one (here a policy with an empty co_authored_by),
// is refused at admission with TENANT_POLICY_UNDECIDED and no item is
// written; a policy file that cannot be parsed is an error.
func TestAdmitRefusesAnUndecidedTenant(t *testing.T) {
	undecided := strings.Replace(decidedPolicy, `"Factory <factory@example.com>"`, `""`, 1)
	for name, policy := range map[string]string{"missing": "", "undecided co_authored_by": undecided} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.tenants = tenantsDir(t, policy)
			var out bytes.Buffer

			// Act
			code := run(f.args(), noEnv, &out, io.Discard, f.deps())

			// Assert
			d := decisionOf(t, out.String())
			reasons := d.GetReasons()
			if code != exitRejected || len(reasons) != 1 || reasons[0] != factoryv1.RejectionReason_REJECTION_REASON_TENANT_POLICY_UNDECIDED {
				t.Fatalf("code %d decision %v", code, d)
			}
			if _, _, err := f.store.Get(context.Background(), intake.ItemName("item-000000000001")); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("item written for an undecided tenant: %v", err)
			}
		})
	}
	t.Run("unparsable", func(t *testing.T) {
		// Arrange
		f := newFixture(t)
		f.tenants = tenantsDir(t, `{"owner":`)
		var errOut bytes.Buffer

		// Act
		code := run(f.args(), noEnv, io.Discard, &errOut, f.deps())

		// Assert
		if code != exitError || !strings.Contains(errOut.String(), "tenant policy") {
			t.Fatalf("code %d stderr %q", code, errOut.String())
		}
	})
}

// Round-4 blocker: under `bazelisk run` the process runs in the runfiles
// tree, never in the checkout. Defaults resolve against the checkout root
// (BUILD_WORKSPACE_DIRECTORY or --checkout), relative flags against the
// directory the command was typed in (BUILD_WORKING_DIRECTORY), and the
// item pins the spec by its path relative to the checkout however --spec
// was given.
func TestAdmitResolvesPathsAwayFromTheProcessDirectory(t *testing.T) {
	specDir := filepath.Dir(filepath.FromSlash(DefaultSpecPath))
	cases := map[string]struct {
		env   func(root string) map[string]string
		flags func(f *fixture) []string
	}{
		"bazel run from a subdirectory, defaults": {
			func(root string) map[string]string {
				return map[string]string{envWorkspaceDirectory: root, envWorkingDirectory: filepath.Join(root, "specs")}
			},
			func(*fixture) []string { return nil },
		},
		"relative spec and model keys from the working directory": {
			func(root string) map[string]string {
				return map[string]string{envWorkspaceDirectory: root, envWorkingDirectory: filepath.Join(root, specDir)}
			},
			func(*fixture) []string {
				return []string{"--spec", "spec.md", "--model-keys", "../../infra/profiles/model-keys.json"}
			},
		},
		"relative checkout, no workspace variable": {
			func(root string) map[string]string {
				return map[string]string{envWorkingDirectory: filepath.Join(root, "infra")}
			},
			func(*fixture) []string { return []string{"--checkout", "..", "--tenants", "profiles/tenants"} },
		},
		"no checkout, working directory variable only": {
			func(root string) map[string]string { return map[string]string{envWorkingDirectory: root} },
			func(*fixture) []string { return nil },
		},
		"absolute spec inside the checkout": {
			func(string) map[string]string { return nil },
			func(f *fixture) []string { return []string{"--checkout", f.checkout, "--spec", f.spec} },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			env := tc.env(f.checkout)
			getenv := func(k credentials.Key) string { return env[k.String()] }
			args := append([]string{"admit", "--repository", owner + "/" + repo, "--issue", "42", "--model-key", parentKey,
				"--state-bucket", "state", "--reader-app-id", "101", "--reader-app-key-file", "/operator/reader.pem"}, tc.flags(f)...)
			if wd, err := os.Getwd(); err != nil || wd == f.checkout {
				t.Fatalf("the test must run outside the checkout: %q %v", wd, err)
			}
			var out, errOut bytes.Buffer

			// Act
			code := run(args, getenv, &out, &errOut, f.deps())

			// Assert
			if code != exitAdmitted {
				t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
			}
			data, _, err := f.store.Get(context.Background(), intake.ItemName("item-000000000001"))
			if err != nil {
				t.Fatal(err)
			}
			item := &factoryv1.Item{}
			if err := proto.Unmarshal(data, item); err != nil {
				t.Fatal(err)
			}
			if item.GetSpecPath() != DefaultSpecPath || item.GetSpecSha256() == "" {
				t.Fatalf("spec pinned as %q (%q), want %q", item.GetSpecPath(), item.GetSpecSha256(), DefaultSpecPath)
			}
		})
	}
}

// Round-5 review, S2: a built binary run from the checkout root with no
// --checkout and neither BUILD_ variable takes the working directory as
// the checkout root (made absolute), so the default spec is inside it.
func TestAdmitWithoutCheckoutOrEnvironmentUsesTheWorkingDirectory(t *testing.T) {
	// Arrange
	f := newFixture(t)
	t.Chdir(f.checkout)
	args := []string{"admit", "--repository", owner + "/" + repo, "--issue", "42", "--model-key", parentKey,
		"--state-bucket", "state", "--reader-app-id", "101", "--reader-app-key-file", "/operator/reader.pem"}
	var out, errOut bytes.Buffer

	// Act
	code := run(args, noEnv, &out, &errOut, f.deps())

	// Assert
	if code != exitAdmitted {
		t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
	}
	data, _, err := f.store.Get(context.Background(), intake.ItemName("item-000000000001"))
	if err != nil {
		t.Fatal(err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		t.Fatal(err)
	}
	if item.GetSpecPath() != DefaultSpecPath {
		t.Fatalf("spec pinned as %q, want %q", item.GetSpecPath(), DefaultSpecPath)
	}
}

// Round-4 blocker: a tenants directory that does not exist is a wrong
// path, not an undecided tenant: the command fails before reading GitHub
// and records no decision.
func TestAdmitRefusesAMissingTenantsDirectory(t *testing.T) {
	// Arrange
	f := newFixture(t)
	if err := os.RemoveAll(f.tenants); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{envWorkspaceDirectory: f.checkout, envWorkingDirectory: f.checkout}
	args := []string{"admit", "--repository", owner + "/" + repo, "--issue", "42", "--model-key", parentKey,
		"--state-bucket", "state", "--reader-app-id", "101", "--reader-app-key-file", "/operator/reader.pem"}
	var out, errOut bytes.Buffer

	// Act
	code := run(args, func(k credentials.Key) string { return env[k.String()] }, &out, &errOut, f.deps())

	// Assert
	if code != exitError || out.Len() != 0 || !strings.Contains(errOut.String(), "tenants") {
		t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
	}
	if names, _ := f.store.List(context.Background(), ""); len(names) != 0 {
		t.Fatalf("nothing should be written, got %v", names)
	}
}

func TestAdmitDefaultLimitsStayAbsent(t *testing.T) {
	// Arrange
	s := admitSettings{Repository: "o/r", Issue: 1, Label: "l", ModelKey: parentKey}

	// Act
	req := request(s)

	// Assert
	if req.GetLimits() != nil {
		t.Fatalf("limits should be absent, got %v", req.GetLimits())
	}
}

func TestMicrosRoundsHalfUp(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		cents := rapid.Int64Range(0, 100_000_00).Draw(rt, "cents")

		// Act
		got := micros(float64(cents) / 100)

		// Assert
		if got != cents*10_000 {
			rt.Fatalf("%d cents: got %d micros", cents, got)
		}
	})
}

func TestUsageErrors(t *testing.T) {
	f := newFixture(t)
	cases := map[string][]string{
		"no subcommand":   {},
		"unknown command": {"observe"},
		"unknown flag":    f.args("--bogus"),
		"positional":      f.args("extra"),
		"no repository":   {"admit", "--issue", "1", "--model-key", parentKey, "--state-bucket", "b"},
		"no issue":        {"admit", "--repository", "o/r", "--model-key", parentKey, "--state-bucket", "b"},
		"no model key":    {"admit", "--repository", "o/r", "--issue", "1", "--state-bucket", "b"},
		"no bucket":       {"admit", "--repository", "o/r", "--issue", "1", "--model-key", parentKey},
		"negative limit":  f.args("--total-usd", "-1"),
		"no reader app": {"admit", "--repository", "o/r", "--issue", "1", "--model-key", parentKey, "--state-bucket", "b",
			"--reader-app-key-file", "k.pem"},
		"reader app not a number": f.args("--reader-app-id", "x"),
		"no reader key": {"admit", "--repository", "o/r", "--issue", "1", "--model-key", parentKey, "--state-bucket", "b",
			"--reader-app-id", "1"},
		"two reader keys": f.args("--reader-app-key-secret", readerKey),
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			var out, errOut bytes.Buffer

			// Act
			code := run(args, noEnv, &out, &errOut, f.deps())

			// Assert
			if code != exitError || out.Len() != 0 || errOut.Len() == 0 {
				t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
			}
		})
	}
}

func TestStateBucketComesFromTheEnvironment(t *testing.T) {
	// Arrange
	env := map[string]string{
		"FACTORY_STATE_BUCKET": "from-env", "FACTORY_READER_APP_ID": "101", "FACTORY_READER_APP_KEY_SECRET": readerKey,
	}
	getenv := func(k credentials.Key) string { return env[k.String()] }
	args := []string{"--repository", "o/r", "--issue", "1", "--model-key", parentKey}

	// Act
	s, err := parseAdmit(args, getenv, io.Discard)
	withFile, fileErr := parseAdmit(append(args, "--reader-app-key-file", "k.pem"), getenv, io.Discard)

	// Assert
	if err != nil || s.StateBucket != "from-env" || s.Label != DefaultLabel || s.Requester != DefaultRequester ||
		s.ReaderAppID != 101 || s.ReaderKeySecret != readerKey || s.ReaderKeyFile != "" {
		t.Fatalf("settings %+v err %v", s, err)
	}
	// A key file on the command line replaces the environment's secret.
	if fileErr != nil || withFile.ReaderKeySecret != "" || !filepath.IsAbs(withFile.ReaderKeyFile) || filepath.Base(withFile.ReaderKeyFile) != "k.pem" {
		t.Fatalf("settings %+v err %v", withFile, fileErr)
	}
}

func TestAdmitReportsDependencyFailures(t *testing.T) {
	f := newFixture(t)
	cases := map[string]struct {
		edit func(*fixture, *deps) []string
		want string
	}{
		"model keys missing": {func(f *fixture, _ *deps) []string { return f.args("--model-keys", filepath.Join(t.TempDir(), "nope")) }, "model keys"},
		"model keys malformed": {func(f *fixture, _ *deps) []string {
			return f.args("--model-keys", writeFile(t, "bad.json", "{"))
		}, "model keys"},
		"model keys empty": {func(f *fixture, _ *deps) []string {
			return f.args("--model-keys", writeFile(t, "empty.json", `{"allowed":[]}`))
		}, "allows nothing"},
		"spec missing":   {func(f *fixture, _ *deps) []string { return f.args("--spec", filepath.Join(f.checkout, "nope")) }, "spec"},
		"spec outside":   {func(f *fixture, _ *deps) []string { return f.args("--spec", writeFile(t, "spec.md", "# spec\n")) }, "not inside the checkout"},
		"spec is root":   {func(f *fixture, _ *deps) []string { return f.args("--spec", f.checkout) }, "not inside the checkout"},
		"no checkout":    {func(f *fixture, _ *deps) []string { return f.args("--checkout", filepath.Join(f.checkout, "nope")) }, "checkout"},
		"spec empty":     {func(f *fixture, _ *deps) []string { return f.args("--spec", "") }, "SpecPath"},
		"bad repository": {func(f *fixture, _ *deps) []string { return f.args("--repository", "no-slash") }, "invalid request"},
		"store failure": {func(f *fixture, d *deps) []string {
			d.newStore = func(context.Context, string) (store.Store, error) { return nil, errors.New("no bucket") }
			return f.args()
		}, "no bucket"},
		"reader failure": {func(f *fixture, d *deps) []string {
			f.reader.Errors[github.MethodInstallationForRepository] = errors.New("github down")
			return f.args()
		}, "github down"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			d := f.deps()
			args := tc.edit(f, &d)
			var out, errOut bytes.Buffer

			// Act
			code := run(args, noEnv, &out, &errOut, d)

			// Assert
			if code != exitError || out.Len() != 0 || !strings.Contains(errOut.String(), tc.want) {
				t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
			}
		})
	}
	_ = f
}

func TestGCSStoreOpensTheBucketAndReportsClientFailures(t *testing.T) {
	// Arrange
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	t.Cleanup(srv.Close)

	// Act
	st, err := gcsStore(context.Background(), "state", option.WithoutAuthentication(), option.WithEndpoint(srv.URL))
	_, clientErr := gcsStore(context.Background(), "state", option.WithoutAuthentication(), option.WithAPIKey("k"))

	// Assert
	if err != nil || st == nil {
		t.Fatalf("store %v err %v", st, err)
	}
	if _, _, err := st.Get(context.Background(), "pilot/state"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound through the local endpoint, got %v", err)
	}
	if clientErr == nil || !strings.Contains(clientErr.Error(), "storage client") {
		t.Fatalf("client failure not reported: %v", clientErr)
	}
}

func TestNewItemIDsMatchTheItemPattern(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		n := rapid.IntRange(1, 8).Draw(rt, "n")

		// Act / Assert
		seen := map[string]bool{}
		for range n {
			id := newItemID()
			if !strings.HasPrefix(id, "item-") || len(id) != len("item-")+12 || strings.Trim(strings.TrimPrefix(id, "item-"), "0123456789abcdef") != "" {
				rt.Fatalf("id %q", id)
			}
			seen[id] = true
		}
		if len(seen) != n {
			rt.Fatal("collision")
		}
	})
}

func TestAdmit_DescendantAdmissionThroughProductionWiring(t *testing.T) {
	descendantSHA := "506bd3774db39d98c37e0ae4b7c2312a1579b4ab"

	// Subtest 1: Valid descendant with ancestry and matching config evidence
	t.Run("valid descendant admitted", func(t *testing.T) {
		f := newFixture(t)
		f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
		f.reader.Ancestry[owner+"/"+repo+":"+headSHA+":"+descendantSHA] = true
		f.reader.ConfigHashes[owner+"/"+repo+":"+descendantSHA] = strings.Repeat("a", 64)

		var out, errOut bytes.Buffer
		code := run(f.args(), noEnv, &out, &errOut, f.deps())
		if code != exitAdmitted {
			t.Fatalf("expected exitAdmitted (0), got: %d, err: %s", code, errOut.String())
		}
		d := decisionOf(t, out.String())
		if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED {
			t.Fatalf("expected OUTCOME_ADMITTED, got: %s (reason: %s)", d.GetOutcome(), d.GetReason())
		}
	})

	// Subtest 2: Orphan history (not an ancestor) is rejected
	t.Run("orphan history rejected", func(t *testing.T) {
		f := newFixture(t)
		f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
		f.reader.Ancestry[owner+"/"+repo+":"+headSHA+":"+descendantSHA] = false
		f.reader.ConfigHashes[owner+"/"+repo+":"+descendantSHA] = strings.Repeat("a", 64)

		var out, errOut bytes.Buffer
		code := run(f.args(), noEnv, &out, &errOut, f.deps())
		if code != exitRejected {
			t.Fatalf("expected exitRejected (1), got: %d, err: %s", code, errOut.String())
		}
		d := decisionOf(t, out.String())
		if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED {
			t.Fatalf("expected OUTCOME_REJECTED, got: %s", d.GetOutcome())
		}
		if !strings.Contains(d.GetReason(), "orphan-history") {
			t.Fatalf("expected orphan-history in reason, got: %q", d.GetReason())
		}
	})

	// Subtest 3: Changed config hash is rejected
	t.Run("changed config hash rejected", func(t *testing.T) {
		f := newFixture(t)
		f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
		f.reader.Ancestry[owner+"/"+repo+":"+headSHA+":"+descendantSHA] = true
		f.reader.ConfigHashes[owner+"/"+repo+":"+descendantSHA] = strings.Repeat("b", 64)

		var out, errOut bytes.Buffer
		code := run(f.args(), noEnv, &out, &errOut, f.deps())
		if code != exitRejected {
			t.Fatalf("expected exitRejected (1), got: %d, err: %s", code, errOut.String())
		}
		d := decisionOf(t, out.String())
		if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED {
			t.Fatalf("expected OUTCOME_REJECTED, got: %s", d.GetOutcome())
		}
		if !strings.Contains(d.GetReason(), "changed-config") {
			t.Fatalf("expected changed-config in reason, got: %q", d.GetReason())
		}
	})
}

func TestAdmitUsesExplicitTargetPolicy(t *testing.T) {
	f := newFixture(t)
	d := f.deps()
	d.targetAllowlist = nil
	data, err := json.Marshal(map[string][]runner.TargetRepoPolicy{"targets": {testTargetPolicy(owner + "/" + repo)}})
	if err != nil {
		t.Fatal(err)
	}
	policy := writeFile(t, "target-policies.json", string(data))

	var refused, admitted, failure bytes.Buffer
	without := run(f.args(), noEnv, &refused, &failure, d)
	with := run(f.args("--target-allowlist", policy), noEnv, &admitted, io.Discard, d)

	if without != exitError || refused.Len() != 0 || !strings.Contains(failure.String(), "target allowlist path is required") {
		t.Fatalf("missing config exit=%d output=%q error=%q", without, &refused, &failure)
	}
	if with != exitAdmitted || decisionOf(t, admitted.String()).GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED {
		t.Fatalf("configured exit=%d output=%q", with, &admitted)
	}
}
