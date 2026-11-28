package e2e_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// The run half of the D-F dry run (F45): a checked-in tenant policy with
// only commit_author set, and a checked-in spec where the path uses one,
// through the real controller, launcher, scripted critic and publisher to a
// final state. Evidence class `simulated`: the route is `model_route: none`,
// so no model, Batch, GitHub or target CI runs. T032's model worker, model
// critic and the target's own checks are not exercised here.

const (
	factoryTenant = "infra/profiles/tenants/example-org.json"
	partnerTenant = "infra/profiles/tenants/example-partner.json"
	defaultSpec   = "specs/002-single-worker-batch-pilot/spec.md"
)

// dryRunAuthor stands in for D-F's value, which is the human's to decide.
var dryRunAuthor = publisher.CommitIdentity{Name: "Dry Run Bot", Email: "dry-run@example.invalid"}

// useCheckedInPolicy makes the world's tenant the checked-in file with only
// commit_author set. Owner stays the world's, the one field that names the
// simulated target rather than a tenant's decision.
func (w *world) useCheckedInPolicy(file string, author publisher.CommitIdentity) {
	w.t.Helper()
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(readRunfile(w.t, file), &fields); err != nil {
		w.t.Fatal(err)
	}
	encoded, err := json.Marshal(author)
	if err != nil {
		w.t.Fatal(err)
	}
	fields["commit_author"] = encoded
	data, err := json.Marshal(fields)
	if err != nil {
		w.t.Fatal(err)
	}
	policy, err := publisher.ParsePolicy(data)
	if err != nil {
		w.t.Fatal(err)
	}
	policy.Owner = owner
	w.policy = policy
	w.ctrl.Preparer.Task.Tenants = controller.TenantDir(w.tenantsDir())
}

// settle admits the issue and steps until the item is READY or PARKED.
func (w *world) settle() *factoryv1.Item {
	w.t.Helper()
	w.admit()
	for n := 1; n <= maxSteps; n++ {
		w.step(n)
		if st := w.item().GetState(); st == factoryv1.Item_STATE_READY || st == factoryv1.Item_STATE_PARKED {
			break
		}
	}
	return w.item()
}

// assertPublished: READY at the branch head, whose commit carries the
// tenant's identity on both signatures and its exact co-author trailer.
func (w *world) assertPublished(item *factoryv1.Item) {
	w.t.Helper()
	if item.GetState() != factoryv1.Item_STATE_READY {
		w.t.Fatalf("not ready: %s\n%s", item.GetState(), strings.Join(w.states, "\n"))
	}
	commit, err := object.GetCommit(w.objects, plumbing.NewHash(w.head()))
	if err != nil {
		w.t.Fatal(err)
	}
	for _, s := range []object.Signature{commit.Author, commit.Committer} {
		if s.Name != w.policy.CommitAuthor.Name || s.Email != w.policy.CommitAuthor.Email {
			w.t.Fatalf("signature %+v; want %+v", s, w.policy.CommitAuthor)
		}
	}
	if !strings.Contains(commit.Message, "\nCo-Authored-By: "+w.policy.CoAuthoredBy+"\n") {
		w.t.Fatalf("no co-author trailer %q in:\n%s", w.policy.CoAuthoredBy, commit.Message)
	}
	w.assertA7(w.head())
}

// F45: T031 as the runbook gives it. The checked-in fixture task's Scope
// covers the one file the fixture worker writes, so the scripted critic
// ships it on the example-org policy.
func TestDryRunFixtureTaskReachesReady(t *testing.T) {
	// Arrange
	w := newWorld(t, evidence)
	w.specText = readRunfile(t, specPath)
	w.useCheckedInPolicy(factoryTenant, dryRunAuthor)
	if !fixture.InScope(fixture.EvidencePath, fixture.ScopePrefixes(string(w.specText))) {
		t.Fatalf("%s: the Scope does not cover %s", specPath, fixture.EvidencePath)
	}

	// Act
	item := w.settle()

	// Assert
	w.assertPublished(item)
}

// F45's negative twin: admitting an item without a Scope section (below the
// factoryctl guard). The scripted critic reads C01 from the pinned spec, so
// every round is REVISE and the item parks, spending Batch time on a run that
// cannot succeed. This is why the runbook pins the fixture task and why
// factoryctl refuses specs lacking Scope before admission.
func TestDryRunFixtureItemOnTheDefaultSpecNeverShips(t *testing.T) {
	// Arrange
	w := newWorld(t, evidence)
	w.specPath = defaultSpec
	w.specText = readRunfile(t, defaultSpec)
	w.useCheckedInPolicy(factoryTenant, dryRunAuthor)
	if got := fixture.ScopePrefixes(string(w.specText)); len(got) != 0 {
		t.Fatalf("default spec declares a Scope %v: this twin is obsolete", got)
	}

	// Act
	item := w.settle()

	// Assert
	if item.GetState() != factoryv1.Item_STATE_PARKED || len(w.readySeen) != 0 {
		t.Fatalf("state %s, ready at %v; want parked and never ready", item.GetState(), w.readySeen)
	}
	reviewed := 0
	for _, a := range item.GetAttempts() {
		if a.GetKind() != factoryv1.Attempt_KIND_REVIEW {
			continue
		}
		receipt, err := review.Load(w.ctx, w.state, itemName, a.GetEpoch())
		if err != nil {
			continue
		}
		reviewed++
		criteria := []string{}
		for _, f := range receipt.GetFindings() {
			criteria = append(criteria, f.GetFinding().GetCriterion())
		}
		if receipt.GetVerdict() != factoryv1.Verdict_VERDICT_REVISE || !slices.Equal(criteria, []string{fixture.CriterionScope}) {
			t.Fatalf("receipt %d: verdict %s criteria %v", a.GetEpoch(), receipt.GetVerdict(), criteria)
		}
	}
	if reviewed == 0 {
		t.Fatal("no review receipt: the critic never ran")
	}
}

// F45: the partner policy values work together end to end: the
// exact check name, a co-author without an email, the operator and
// critic accounts, and the identity the target's CI requires, a value D-F may
// choose, not one this test decides.
func TestDryRunPartnerPolicyReachesReady(t *testing.T) {
	// Arrange
	w := newWorld(t, evidence)
	w.useCheckedInPolicy(partnerTenant, publisher.CommitIdentity{Name: "Example Partner Bot", Email: "partner-bot@example.invalid"})
	if w.policy.CICheckName != "example-partner-ci" {
		t.Fatalf("check %q: the case this test exists for has gone", w.policy.CICheckName)
	}

	// Act
	item := w.settle()

	// Assert
	w.assertPublished(item)
}

func setupDryRunRepo(t *testing.T, ctx context.Context, runSh, prekConfig string, extraFiles map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	g := fixture.Git{Dir: dir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.name", "Test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "config", "user.email", "test@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tools", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tools", "hooks", "run.sh"), []byte(runSh), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".pre-commit-config.yaml"), []byte(prekConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	for path, content := range extraFiles {
		full := filepath.Join(dir, path)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.Run(ctx, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "update-ref", "refs/remotes/origin/main", "HEAD"); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestRealGatesDryRun_PassAndNegativeControls proves real gates execute real prek
// and real checks, passing on clean repo and failing on unformatted Go and forbidden suppression.
func TestRealGatesDryRun_PassAndNegativeControls(t *testing.T) {
	ctx := context.Background()
	prek := findPrekBinary(t)
	gofmt := findGofmtBinary(t)

	runSh := `#!/bin/sh
case "$1" in
  gate)
    case "$2" in
      go-format)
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
	gates := fixtureDeclaredGates()
	var extraEnv []string
	if gofmt != "" {
		extraEnv = append(extraEnv, "PATH="+filepath.Dir(gofmt)+":"+filepath.Dir(prek)+":"+os.Getenv("PATH"))
	}

	testRunScript := `#!/bin/sh
if [ -f tests/assertion.txt ]; then
  grep -q '^pass$' tests/assertion.txt || { echo "test failed: assertion mismatch" >&2; exit 1; }
fi
exit 0
`

	t.Run("CleanRepoPassesAllDeclaredGates", func(t *testing.T) {
		repoDir := setupDryRunRepo(t, ctx, runSh, prekConfig, map[string]string{
			"main.go":             "package main\n\nfunc main() {}\n",
			"tests/run_test.sh":   testRunScript,
			"tests/assertion.txt": "pass\n",
		})
		rep, err := runner.ExecuteDeclaredGates(ctx, repoDir, gates, prek, "c1", "p1", "t1", "b1", "d1", extraEnv...)
		if err != nil {
			t.Fatalf("gates execution error: %v", err)
		}
		if !rep.Passed {
			for _, r := range rep.Results {
				t.Logf("gate %s exit=%d stdout=%s stderr=%s", r.Gate, r.ExitCode, r.Stdout, r.Stderr)
			}
			t.Fatalf("expected all gates to pass, got failed")
		}
		if !rep.Advisory {
			t.Errorf("expected Advisory: true, got false")
		}
		if len(rep.Results) != 4 {
			t.Fatalf("expected 4 results, got %d", len(rep.Results))
		}
		for _, r := range rep.Results {
			if !r.Passed || r.ExitCode != 0 {
				t.Errorf("gate %s failed: exit=%d stdout=%s stderr=%s", r.Gate, r.ExitCode, r.Stdout, r.Stderr)
			}
		}
	})

	t.Run("NegativeControl_UnformattedGoFailsFormattingGate", func(t *testing.T) {
		if gofmt == "" {
			t.Skip("gofmt not found")
		}
		repoDir := setupDryRunRepo(t, ctx, runSh, prekConfig, map[string]string{
			"unformatted.go": "package   main\n\nfunc   foo(  )   {  }\n",
		})
		rep, err := runner.ExecuteDeclaredGates(ctx, repoDir, gates, prek, "c1", "p1", "t1", "b1", "d1", extraEnv...)
		if err != nil {
			t.Fatalf("gates execution error: %v", err)
		}
		if rep.Passed {
			t.Fatalf("expected gates to fail on unformatted Go code")
		}
		var fmtResult *runner.GateExecutionResult
		for i := range rep.Results {
			if rep.Results[i].Gate == runner.GateFormatting {
				fmtResult = &rep.Results[i]
				break
			}
		}
		if fmtResult == nil || fmtResult.Passed || fmtResult.ExitCode == 0 {
			t.Fatalf("expected formatting gate to fail: %+v", fmtResult)
		}
	})

	t.Run("NegativeControl_SuppressionFailsSuppressionsGate", func(t *testing.T) {
		repoDir := setupDryRunRepo(t, ctx, runSh, prekConfig, map[string]string{
			"bad.go": "package main\n\n// NOLINT: testing negative control\n",
		})
		rep, err := runner.ExecuteDeclaredGates(ctx, repoDir, gates, prek, "c1", "p1", "t1", "b1", "d1", extraEnv...)
		if err != nil {
			t.Fatalf("gates execution error: %v", err)
		}
		if rep.Passed {
			t.Fatalf("expected gates to fail on lint suppression")
		}
		var supResult *runner.GateExecutionResult
		for i := range rep.Results {
			if rep.Results[i].Gate == runner.GateSuppressions {
				supResult = &rep.Results[i]
				break
			}
		}
		if supResult == nil || supResult.Passed || supResult.ExitCode == 0 {
			t.Fatalf("expected suppressions gate to fail: %+v", supResult)
		}
	})

	t.Run("NegativeControl_FailedTestFailsTestRunnerGate", func(t *testing.T) {
		repoDir := setupDryRunRepo(t, ctx, runSh, prekConfig, map[string]string{
			"main.go":             "package main\n\nfunc main() {}\n",
			"tests/run_test.sh":   testRunScript,
			"tests/assertion.txt": "fail\n",
		})
		rep, err := runner.ExecuteDeclaredGates(ctx, repoDir, gates, prek, "c1", "p1", "t1", "b1", "d1", extraEnv...)
		if err != nil {
			t.Fatalf("gates execution error: %v", err)
		}
		if rep.Passed {
			t.Fatalf("expected gates to fail on test assertion mismatch")
		}
		var testResult *runner.GateExecutionResult
		for i := range rep.Results {
			if rep.Results[i].Gate == runner.GateTestRunner {
				testResult = &rep.Results[i]
				break
			}
		}
		if testResult == nil || testResult.Passed || testResult.ExitCode == 0 {
			t.Fatalf("expected test runner gate to fail: %+v", testResult)
		}
	})
}

func commitWithFiles(t *testing.T, w *world, parent plumbing.Hash, overrides map[string]github.File, msg string) plumbing.Hash {
	t.Helper()
	c, err := object.GetCommit(w.objects, parent)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := c.Tree()
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string]github.File)
	err = tree.Files().ForEach(func(f *object.File) error {
		content, err := f.Contents()
		if err != nil {
			return err
		}
		files[f.Name] = github.File{Mode: f.Mode, Content: content}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range overrides {
		files[k] = v
	}
	hash, err := github.Commit(w.objects, parent, files, msg)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

// TestLauncherDryRun_LifecycleHooksAndAdvisoryManifest satisfies SOL-03:
// Launcher dry run executes real lifecycle hook installation (prek install --install-hooks -t pre-commit -t commit-msg -t pre-push),
// exercising clean and negative controls through the launcher path:
// 1. Clean run: real prek hooks installed, clean commit succeeds, declared gates pass, manifest has GateReport.Passed == true and Advisory == true.
// 2. Failed automated assertion: assertion fails, declared gates fail affected-tests, manifest records GateReport.Passed == false and Advisory == true, WORK attempt does not fail.
// 3. Hook rejection: pre-commit hook rejects git commit, fixture.Work fails, attempt fails with semantic failure.
func TestLauncherDryRun_LifecycleHooksAndAdvisoryManifest(t *testing.T) {
	t.Run("CleanRun_PassesAllGatesAndRecordsAdvisoryReport", func(t *testing.T) {
		w := newWorld(t, evidence)
		w.specText = readRunfile(t, specPath)
		w.useCheckedInPolicy(factoryTenant, dryRunAuthor)
		w.admit()

		// Step 1: controller claims item, creates batch job, launcher executes
		w.step(1)

		manifestKey := "attempts/" + credentials.ItemID(w.item().GetName()) + "/1/manifest.json"
		data, _, err := w.art.Get(context.Background(), manifestKey)
		if err != nil {
			t.Fatalf("failed to read uploaded manifest %s: %v", manifestKey, err)
		}
		var m controller.Manifest
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("failed to unmarshal manifest: %v", err)
		}

		if m.Outcome != controller.ManifestOutcomeSucceeded {
			t.Fatalf("expected outcome succeeded, got %q (reason: %q)", m.Outcome, m.Reason)
		}
		gateReport := m.GetGateReport()
		if gateReport == nil {
			t.Fatal("expected non-nil GateReport in manifest")
		}
		if !gateReport.Advisory {
			t.Fatalf("expected GateReport.Advisory == true, got false")
		}
		if !gateReport.Passed {
			t.Fatalf("expected GateReport.Passed == true for clean run, got false")
		}
		if gateReport.CommitSha == "" {
			t.Fatal("expected non-empty CommitSha")
		}
		if len(gateReport.Results) != 4 {
			t.Fatalf("expected 4 gate results, got %d", len(gateReport.Results))
		}
		for _, r := range gateReport.Results {
			if !r.Passed || r.ExitCode != 0 {
				t.Errorf("gate %s failed: exit=%d stdout=%s stderr=%s", r.Gate, r.ExitCode, r.Stdout, r.Stderr)
			}
		}
	})

	t.Run("NegativeControl_FailedAssertionRecordsAdvisoryFailureWithoutWorkFailing", func(t *testing.T) {
		w := newWorld(t, evidence)
		w.specText = readRunfile(t, specPath)
		w.useCheckedInPolicy(factoryTenant, dryRunAuthor)

		badBase := commitWithFiles(t, w, w.base, map[string]github.File{
			"tests/assertion.txt": {Content: "fail\n"},
		}, "test: failing test assertion\n")
		w.gh.SetBranch(owner, repo, "main", badBase.String())
		w.reader.Heads[github.RepositoryKey(owner, repo)] = badBase.String()
		w.admit()

		// Step 1: controller claims item, creates batch job, launcher executes
		w.step(1)

		manifestKey := "attempts/" + credentials.ItemID(w.item().GetName()) + "/1/manifest.json"
		data, _, err := w.art.Get(context.Background(), manifestKey)
		if err != nil {
			t.Fatalf("failed to read uploaded manifest %s: %v", manifestKey, err)
		}
		var m controller.Manifest
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("failed to unmarshal manifest: %v", err)
		}

		if m.Outcome != controller.ManifestOutcomeSucceeded {
			t.Fatalf("expected WORK attempt outcome succeeded, got %q (reason: %q)", m.Outcome, m.Reason)
		}
		gateReport := m.GetGateReport()
		if gateReport == nil {
			t.Fatal("expected non-nil GateReport in manifest")
		}
		if !gateReport.Advisory {
			t.Fatalf("expected GateReport.Advisory == true, got false")
		}
		if gateReport.Passed {
			t.Fatalf("expected GateReport.Passed == false on failed test assertion, got true")
		}
		var testGateResult *runner.GateExecutionResult
		for i := range gateReport.Results {
			if gateReport.Results[i].Gate == runner.GateTestRunner {
				testGateResult = &gateReport.Results[i]
				break
			}
		}
		if testGateResult == nil {
			t.Fatal("expected GateTestRunner in gate results")
		}
		if testGateResult.Passed || testGateResult.ExitCode == 0 {
			t.Fatalf("expected GateTestRunner to fail: %+v", testGateResult)
		}
	})

	t.Run("NegativeControl_PreCommitHookRejectionFailsAttempt", func(t *testing.T) {
		w := newWorld(t, evidence)
		w.specText = readRunfile(t, specPath)
		w.useCheckedInPolicy(factoryTenant, dryRunAuthor)

		rejectBase := commitWithFiles(t, w, w.base, map[string]github.File{
			".reject-hook": {Content: "reject\n"},
		}, "test: trigger hook rejection\n")
		w.gh.SetBranch(owner, repo, "main", rejectBase.String())
		w.reader.Heads[github.RepositoryKey(owner, repo)] = rejectBase.String()
		w.admit()

		// Step 1: controller claims item, creates batch job, launcher executes
		w.step(1)

		manifestKey := "attempts/" + credentials.ItemID(w.item().GetName()) + "/1/manifest.json"
		data, _, err := w.art.Get(context.Background(), manifestKey)
		if err != nil {
			t.Fatalf("failed to read uploaded manifest %s: %v", manifestKey, err)
		}
		var m controller.Manifest
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("failed to unmarshal manifest: %v", err)
		}

		if m.Outcome != controller.ManifestOutcomeSemanticFailure {
			t.Fatalf("expected outcome semantic_failure, got %q (reason: %q)", m.Outcome, m.Reason)
		}
		if !strings.Contains(m.Reason, "fixture-commit-failed") {
			t.Fatalf("expected reason to contain 'fixture-commit-failed', got %q", m.Reason)
		}
	})
}
