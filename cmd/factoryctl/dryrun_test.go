package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// The admission half of the D-F dry run (F45): `factoryctl admit` over the
// exact bytes the operator's checkout holds, the tenant policies,
// model-keys.json, the issue form and the specs, with only GitHub and the
// state bucket faked. The other tests in this package build these files
// from strings, so they cannot see a refusal the real files cause. The
// paths are the operator's: T031 is the fixture on `example-org`, T032 the
// real issue on `example-partner` (M1).

// fixtureTask is the spec T031 pins, whose Scope the scripted critic reads.
const fixtureTask = "specs/002-single-worker-batch-pilot/fixture-task.md"

// dryRunIssue is a made-up number: D-D has selected no issue, and nothing
// here reads or writes a real one.
const dryRunIssue = int64(9001)

// dryRun is one operator path.
type dryRun struct {
	name, owner, repo, tenant, spec, requester string
	// scope is the issue's Scope. T032's is the leaf proposed under D-D.
	scope string
}

var dryRuns = []dryRun{
	{
		name: "T031 fixture", owner: "example-org", repo: "software-factory", tenant: "example-org.json",
		spec: fixtureTask, requester: "fixture:t031", scope: "specs/002-single-worker-batch-pilot/evidence/fixture.md",
	},
	{
		name: "T032 real issue", owner: "example-partner", repo: "demo-platform", tenant: "example-partner.json",
		spec: DefaultSpecPath, requester: DefaultRequester, scope: "specs/001-hermetic-toolchain/tasks.md",
	},
}

// Two candidate commit_author values. Neither is a decision: D-F is the
// human's. The second is what the target's CI requires (m1-readiness.md,
// D-F), so a value the human may choose is shown to be representable.
var candidates = map[string]commitAuthor{
	"synthetic":               {"Dry Run Bot", "dry-run@example.invalid"},
	"target CI's requirement": {"Example Partner Bot", "partner-bot@example.invalid"},
}

type commitAuthor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func readRunfile(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), rel))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// submittedForm renders the checked-in form as GitHub submits it: one
// heading per field label, in form order, and `_No response_` for a field
// left empty. The labels come from the template, so a renamed field fails
// here rather than at T032.
func submittedForm(t *testing.T, scope string) string {
	t.Helper()
	fields := regexp.MustCompile(`(?m)^    id: (\S+)\n    attributes:\n      label: (.+)$`).
		FindAllStringSubmatch(string(readRunfile(t, ".github/ISSUE_TEMPLATE/factory-task.yml")), -1)
	answers := map[string]string{
		"summary":    intake.DefaultFormMarker + "\nRepair the ledger entry.",
		"acceptance": "- [ ] the ledger has one entry",
		"scope":      scope,
	}
	var body strings.Builder
	for _, f := range fields {
		answer, ok := answers[f[1]]
		if !ok {
			answer = "_No response_"
		}
		body.WriteString("### " + f[2] + "\n\n" + answer + "\n\n")
	}
	return body.String()
}

// checkout is a checkout holding the real files at their default paths,
// with the tenant file as the given bytes, and a reader with one admissible
// issue. The file is what a D-F change would commit.
func (d dryRun) checkout(t *testing.T, tenant []byte) *fixture {
	t.Helper()
	root := t.TempDir()
	reader := github.NewFakeReader()
	reader.Installations[github.RepositoryKey(d.owner, d.repo)] = 1001
	reader.Heads[github.RepositoryKey(d.owner, d.repo)] = headSHA
	reader.Issues[github.IssueKey(d.owner, d.repo, dryRunIssue)] = github.Issue{
		Number: dryRunIssue, State: github.IssueStateOpen, Body: submittedForm(t, d.scope), Labels: []string{DefaultLabel},
	}
	return &fixture{
		t: t, newItemID: "item-dry-run", store: store.NewMemory(), reader: reader, checkout: root,
		keys:    writeAt(t, root, DefaultModelKeysPath, string(readRunfile(t, DefaultModelKeysPath))),
		spec:    writeAt(t, root, d.spec, string(readRunfile(t, d.spec))),
		tenants: filepath.Dir(writeAt(t, root, DefaultTenantsPath+"/"+d.tenant, string(tenant))),
	}
}

func (d dryRun) args(f *fixture) []string {
	return []string{"admit", "--repository", d.owner + "/" + d.repo, "--issue", strconv.FormatInt(dryRunIssue, 10),
		"--model-key", parentKey, "--requester", d.requester, "--checkout", f.checkout, "--model-keys", f.keys,
		"--spec", f.spec, "--tenants", f.tenants, "--state-bucket", "state", "--reader-app-id", "101",
		"--reader-app-key-file", "/operator/reader.pem"}
}

// checkedIn is the tenant file's exact bytes.
func (d dryRun) checkedIn(t *testing.T) []byte {
	t.Helper()
	return readRunfile(t, DefaultTenantsPath+"/"+d.tenant)
}

// withAuthor is the checked-in tenant file with commit_author set and every
// other field as committed, so nothing but D-F's own value differs.
func (d dryRun) withAuthor(t *testing.T, author commitAuthor) []byte {
	t.Helper()
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(d.checkedIn(t), &fields); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(author)
	if err != nil {
		t.Fatal(err)
	}
	fields["commit_author"] = encoded
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// assertUndecided: exit 2, exactly one reason, and no item written. One
// reason is the point: any other refusal the real files cause would show.
func assertUndecided(t *testing.T, f *fixture, code int, out string) {
	t.Helper()
	want := []factoryv1.RejectionReason{factoryv1.RejectionReason_REJECTION_REASON_TENANT_POLICY_UNDECIDED}
	d := decisionOf(t, out)
	if code != exitRejected || !slices.Equal(d.GetReasons(), want) {
		t.Fatalf("code %d decision %v; want only TENANT_POLICY_UNDECIDED", code, d)
	}
	if _, _, err := f.store.Get(context.Background(), intake.ItemName(f.newItemID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("item written for an undecided tenant: %v", err)
	}
}

// F45: a blank commit_author is the only thing refusing either path. For
// example-org, D1 decided the commit author, so its checked-in tenant admits,
// while blanking commit_author refuses. For example-partner, commit_author remains
// pending D-F, so its checked-in tenant is refused.
func TestDryRunCommitAuthorIsTheOnlyRefusal(t *testing.T) {
	for _, d := range dryRuns {
		t.Run(d.name, func(t *testing.T) {
			if d.owner == "example-org" {
				// Checked-in policy is decided following D1; it admits.
				f := d.checkout(t, d.checkedIn(t))
				var out bytes.Buffer
				code := run(d.args(f), noEnv, &out, io.Discard, f.deps())
				if code != exitAdmitted {
					t.Fatalf("code %d want %d", code, exitAdmitted)
				}
				assertAdmittedItem(t, f, d)

				// A blank commit_author fails validation and refuses.
				fBlank := d.checkout(t, d.withAuthor(t, commitAuthor{}))
				var outBlank bytes.Buffer
				codeBlank := run(d.args(fBlank), noEnv, &outBlank, io.Discard, fBlank.deps())
				assertUndecided(t, fBlank, codeBlank, outBlank.String())
				return
			}

			// Arrange
			f := d.checkout(t, d.checkedIn(t))
			var out bytes.Buffer

			// Act
			code := run(d.args(f), noEnv, &out, io.Discard, f.deps())

			// Assert
			assertUndecided(t, f, code, out.String())
		})
	}
}

func assertDryRunAdmits(t *testing.T, d dryRun, author commitAuthor) {
	f := d.checkout(t, d.withAuthor(t, author))
	var out, errOut bytes.Buffer
	code := run(d.args(f), noEnv, &out, &errOut, f.deps())
	if code != exitAdmitted {
		t.Fatalf("code %d stdout %s stderr %s", code, out.String(), errOut.String())
	}
	assertAdmittedItem(t, f, d)
}

func assertAdmittedItem(t *testing.T, f *fixture, d dryRun) {
	data, _, err := f.store.Get(context.Background(), intake.ItemName(f.newItemID))
	if err != nil {
		t.Fatal(err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		t.Fatal(err)
	}
	request, limits := item.GetRequest(), item.GetRequest().GetLimits()
	if request.GetRepository() != d.owner+"/"+d.repo || request.GetRequester() != d.requester {
		t.Fatalf("request %v", request)
	}
	if item.GetSpecPath() != d.spec || item.GetSpecSha256() != review.SHA256Hex(readRunfile(t, d.spec)) {
		t.Fatalf("spec pin %q %q", item.GetSpecPath(), item.GetSpecSha256())
	}
	if limits.GetTotalMicros() != intake.DefaultTotalMicros || limits.GetPerAttemptMicros() != intake.DefaultPerAttemptMicros ||
		limits.GetModelCreditMicros() != intake.DefaultModelCreditMicros {
		t.Fatalf("limits %v", limits)
	}
}

// F45: setting commit_author alone admits either path, with the pilot's
// default limits and the spec the operator's checkout holds.
func TestDryRunAdmitsOnceCommitAuthorIsDecided(t *testing.T) {
	for _, d := range dryRuns {
		for name, author := range candidates {
			t.Run(d.name+"/"+name, func(t *testing.T) {
				assertDryRunAdmits(t, d, author)
			})
		}
	}
}

// F45's negative twin: an identity Git could not render unambiguously leaves
// the tenant undecided, so a bad D-F value fails closed at admission.
func TestDryRunRefusesAnAmbiguousCommitAuthor(t *testing.T) {
	for name, author := range map[string]commitAuthor{
		"blank name":       {"", "bot@example.invalid"},
		"blank email":      {"Bot", ""},
		"padded name":      {" Bot", "bot@example.invalid"},
		"space in email":   {"Bot", "bot @example.invalid"},
		"angle in name":    {"Bot <x>", "bot@example.invalid"},
		"newline in email": {"Bot", "bot@example.invalid\nX: y"},
	} {
		for _, d := range dryRuns {
			t.Run(d.name+"/"+name, func(t *testing.T) {
				// Arrange
				f := d.checkout(t, d.withAuthor(t, author))
				var out bytes.Buffer

				// Act
				code := run(d.args(f), noEnv, &out, io.Discard, f.deps())

				// Assert
				assertUndecided(t, f, code, out.String())
			})
		}
	}
}

func replaceSpecArg(args []string, newSpec string) []string {
	res := make([]string, len(args))
	copy(res, args)
	for i, arg := range res {
		if arg == "--spec" && i+1 < len(res) {
			res[i+1] = newSpec
		}
	}
	return res
}

func runSpecWithoutScope(t *testing.T, d dryRun) {
	f := d.checkout(t, d.withAuthor(t, candidates["synthetic"]))
	noScopeSpec := writeAt(t, f.checkout, "specs/test-no-scope.md", "# Spec\n\nNo Scope section here\n")
	args := replaceSpecArg(d.args(f), noScopeSpec)
	var out, errOut bytes.Buffer

	code := run(args, noEnv, &out, &errOut, f.deps())
	if code != exitError {
		t.Fatalf("code %d; want exitError (%d) stdout: %s stderr: %s", code, exitError, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "spec lacks a non-empty Scope section") {
		t.Fatalf("stderr %q does not contain expected error", errOut.String())
	}
	if _, _, err := f.store.Get(context.Background(), intake.ItemName(f.newItemID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("item written despite missing scope: %v", err)
	}
}

// T031-default-spec guard: factoryctl refuses a spec lacking a non-empty Scope
// section at admission, preventing wasted Cloud Batch runs (3 rounds / 6 jobs).
func TestDryRunRefusesSpecWithoutScope(t *testing.T) {
	for _, d := range dryRuns {
		t.Run(d.name, func(t *testing.T) {
			runSpecWithoutScope(t, d)
		})
	}
}

func runSpecWithEmptyScopeContent(t *testing.T, d dryRun, content string) {
	f := d.checkout(t, d.withAuthor(t, candidates["synthetic"]))
	badSpec := writeAt(t, f.checkout, "specs/test-bad-spec.md", content)
	args := replaceSpecArg(d.args(f), badSpec)
	var out, errOut bytes.Buffer

	code := run(args, noEnv, &out, &errOut, f.deps())
	if code != exitError {
		t.Fatalf("code %d; want exitError (%d) stdout: %s stderr: %s", code, exitError, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "spec lacks a non-empty Scope section") {
		t.Fatalf("stderr %q does not contain expected error", errOut.String())
	}
	if _, _, err := f.store.Get(context.Background(), intake.ItemName(f.newItemID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("item written despite invalid scope: %v", err)
	}
}

func TestDryRunRefusesSpecWithEmptyScope(t *testing.T) {
	cases := map[string]string{
		"missing header":  "# spec\nNo scope header here\n",
		"empty scope":     "# spec\n## Scope\n",
		"only whitespace": "# spec\n### Scope\n   \n\n## Next\n",
		"no response":     "# spec\n## Scope\n_No response_\n",
	}
	d := dryRuns[0]
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			runSpecWithEmptyScopeContent(t, d, content)
		})
	}
}

func TestDryRunAcceptsSpecWithLevel2OrLevel3Scope(t *testing.T) {
	cases := map[string]string{
		"level 2 scope": "# Spec\n\n## Scope\n- `specs/002-single-worker-batch-pilot/evidence/fixture.md`\n",
		"level 3 scope": "# Spec\n\n### Scope\n- `specs/002-single-worker-batch-pilot/evidence/fixture.md`\n",
	}
	d := dryRuns[0]
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			f := d.checkout(t, d.withAuthor(t, candidates["synthetic"]))
			goodSpec := writeAt(t, f.checkout, "specs/test-good-spec.md", content)
			args := d.args(f)
			for i, arg := range args {
				if arg == "--spec" && i+1 < len(args) {
					args[i+1] = goodSpec
				}
			}
			var out, errOut bytes.Buffer

			code := run(args, noEnv, &out, &errOut, f.deps())
			if code != exitAdmitted {
				t.Fatalf("code %d; want exitAdmitted (%d) stdout: %s stderr: %s", code, exitAdmitted, out.String(), errOut.String())
			}
		})
	}
}

// T031-default-spec guard: factoryctl refuses admitting a fixture item on
// DefaultSpecPath (spec.md, which has no Scope), preventing wasted Cloud Batch runs.
func TestDryRunRefusesFixtureOnDefaultSpecWithoutScope(t *testing.T) {
	d := dryRuns[0] // T031 fixture
	f := d.checkout(t, d.withAuthor(t, candidates["synthetic"]))
	specFile := writeAt(t, f.checkout, DefaultSpecPath, string(readRunfile(t, DefaultSpecPath)))
	args := d.args(f)
	for i, arg := range args {
		if arg == "--spec" && i+1 < len(args) {
			args[i+1] = specFile
		}
	}
	var out, errOut bytes.Buffer
	code := run(args, noEnv, &out, &errOut, f.deps())
	if code != exitError {
		t.Fatalf("code %d; want exitError (%d) stdout: %s stderr: %s", code, exitError, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "spec lacks a non-empty Scope section") {
		t.Fatalf("stderr %q does not contain expected error", errOut.String())
	}
	if _, _, err := f.store.Get(context.Background(), intake.ItemName(f.newItemID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("item written despite missing scope: %v", err)
	}
}

// Fixture scope guard: factoryctl refuses a fixture spec whose Scope omits
// specs/002-single-worker-batch-pilot/evidence/fixture.md at admission.
func TestDryRunRefusesFixtureSpecOmitsEvidencePath(t *testing.T) {
	d := dryRuns[0] // T031 fixture
	f := d.checkout(t, d.withAuthor(t, candidates["synthetic"]))
	badSpec := writeAt(t, f.checkout, "specs/test-bad-scope.md", "## Scope\n- cmd/x/\n")
	args := d.args(f)
	for i, arg := range args {
		if arg == "--spec" && i+1 < len(args) {
			args[i+1] = badSpec
		}
	}
	var out, errOut bytes.Buffer
	code := run(args, noEnv, &out, &errOut, f.deps())
	if code != exitError {
		t.Fatalf("code %d; want exitError (%d) stdout: %s stderr: %s", code, exitError, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "not within spec Scope") {
		t.Fatalf("stderr %q does not contain expected error", errOut.String())
	}
	if _, _, err := f.store.Get(context.Background(), intake.ItemName(f.newItemID)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("item written despite missing scope: %v", err)
	}
}

// Negative controls: Markdown formatting variants (fences, comments, subheadings, placeholders)
// must be refused at admission before any item record is created.
func TestR2ScopeMarkdownNegativeControls(t *testing.T) {
	cases := map[string]string{
		"four-backtick-fence-short-close":    "````markdown\n```\n## Scope\n- specs/002-single-worker-batch-pilot/\n````\n",
		"fence-close-with-info":              "~~~markdown\n~~~still-code\n## Scope\n- specs/002-single-worker-batch-pilot/\n~~~\n",
		"comment-prefixed-heading":           "<!-- comment -->## Scope\n- specs/002-single-worker-batch-pilot/\n",
		"multiline-comment-prefixed-heading": "<!-- comment\n-->## Scope\n- specs/002-single-worker-batch-pilot/\n",
		"excluded-subheading":                "## Scope\n### Excluded\n- specs/002-single-worker-batch-pilot/evidence/fixture.md\n",
		"placeholder-tbd":                    "## Scope\n- TBD.\n",
		"placeholder-none":                   "## Scope\n- None.\n",
		"placeholder-everything":             "## Scope\n- Everything\n",
		"placeholder-dashes":                 "## Scope\n- ---\n",
	}
	d := dryRuns[0]
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			f := d.checkout(t, d.withAuthor(t, candidates["synthetic"]))
			spec := writeAt(t, f.checkout, "specs/r2-control.md", content)
			args := d.args(f)
			for i, arg := range args {
				if arg == "--spec" && i+1 < len(args) {
					args[i+1] = spec
				}
			}
			var out, errOut bytes.Buffer
			code := run(args, noEnv, &out, &errOut, f.deps())
			if code != exitError {
				t.Fatalf("invalid markdown spec admitted: code=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
			}
			if _, _, err := f.store.Get(context.Background(), intake.ItemName(f.newItemID)); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("item written despite invalid scope: %v", err)
			}
		})
	}
}
