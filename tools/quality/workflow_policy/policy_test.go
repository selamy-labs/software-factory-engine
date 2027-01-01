package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"pgregory.net/rapid"
)

// Every test is Arrange / Act / Assert with exactly one assertion; tables
// run each row as its own subtest.

// fataler is what both *testing.T and *rapid.T provide.
type fataler interface {
	Helper()
	Fatalf(format string, args ...any)
}

// check runs the rules on one inline fixture.
func check(t fataler, src string) []Violation {
	t.Helper()
	vs, err := CheckWorkflow("w.yml", []byte(src))
	if err != nil {
		t.Fatalf("fixture does not parse: %v", err)
	}
	return vs
}

// count is the number of violations of rule ("" counts every rule).
func count(vs []Violation, rule Rule) int {
	n := 0
	for _, v := range vs {
		if rule == "" || v.Rule == rule {
			n++
		}
	}
	return n
}

type ruleCase struct {
	name string
	src  string
	want int
}

func runRuleTable(t *testing.T, rule Rule, cases []ruleCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			src := tc.src

			// Act
			got := count(check(t, src), rule)

			// Assert
			if got != tc.want {
				t.Fatalf("want %d %q violations, got %d: %v", tc.want, rule, got, check(t, src))
			}
		})
	}
}

const step = "    steps: [{run: \"true\"}]\n"

// job is a compliant runner job with extra keys.
func job(id, extra string) string {
	return "  " + id + ":\n    runs-on: x\n    timeout-minutes: 5\n" + extra + step
}

// factoryConcurrency is the repository's ci.yml concurrency block.
const factoryConcurrency = `concurrency:
  group: ${{ github.workflow }}-${{ github.event_name }}-${{ (github.event_name == 'pull_request' && github.run_attempt == '1') && format('pr-first-{0}', github.event.pull_request.number) || format('{0}-{1}-{2}', github.sha, github.run_id, github.run_attempt) }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' && github.run_attempt == '1' }}
`

const prPushMerge = "on:\n  pull_request:\n  push:\n    branches: [main]\n  merge_group:\n"

// prOK is a compliant pull_request + push + merge_group workflow.
const prOK = prPushMerge + factoryConcurrency + "jobs:\n" +
	"  gates:\n    runs-on: x\n    timeout-minutes: 30\n" + step

func concurrency(on, group, cancel string) string {
	out := on + "concurrency:\n  group: " + group + "\n"
	if cancel != "" {
		out += "  cancel-in-progress: " + cancel + "\n"
	}
	return out + "jobs:\n" + job("a", "")
}

const (
	prCancel = "${{ github.event_name == 'pull_request' }}"
	allOn    = "on: [pull_request, push, merge_group]\n"
)

// --- timeout ----------------------------------------------------------------

func timeoutJob(value string) string {
	return "on: push\njobs:\n  a:\n    runs-on: x\n    timeout-minutes:" + value + "\n" + step
}

func TestTimeoutRule(t *testing.T) {
	runRuleTable(t, RuleTimeout, []ruleCase{
		{"positive integer", timeoutJob(" 30"), 0},
		{"positive float", timeoutJob(" 7.5"), 0},
		{"expression", timeoutJob(" ${{ inputs.minutes }}"), 0},
		{"missing", "on: push\njobs:\n  a:\n    runs-on: x\n" + step, 1},
		{"null", timeoutJob(""), 1},
		{"tilde null", timeoutJob(" ~"), 1},
		{"zero", timeoutJob(" 0"), 1},
		{"negative", timeoutJob(" -5"), 1},
		{"quoted string", timeoutJob(" '30'"), 1},
		{"mapping", timeoutJob(" {a: 1}"), 1},
		{"reusable workflow caller is exempt", "on: push\njobs:\n  call:\n    uses: ./.github/workflows/r.yml\n", 0},
		{"reusable workflow job definition is checked", "on:\n  workflow_call:\njobs:\n  inner:\n    runs-on: x\n" + step, 1},
		{"constant zero expression", timeoutJob(" ${{ 0 }}"), 1},
		{"non-numeric expression is not interpreted", timeoutJob(" ${{ ( }}"), 0},
		// dependency outcomes: these jobs run after a failed, skipped or
		// cancelled dependency (or a cancelled run), so they need a budget too
		{"always() aggregate without a budget", "on: push\njobs:\n" + job("a", "") + "  ci:\n    needs: [a]\n    if: always()\n    runs-on: x\n" + step, 1},
		{"failure() cleanup without a budget", "on: push\njobs:\n" + job("a", "") + "  clean:\n    needs: a\n    if: failure()\n    runs-on: x\n" + step, 1},
		{"cancelled() cleanup without a budget", "on: push\njobs:\n" + job("a", "") + "  clean:\n    needs: a\n    if: cancelled()\n    runs-on: x\n" + step, 1},
		{"always() aggregate with a budget", "on: push\njobs:\n" + job("a", "") + "  ci:\n    needs: [a]\n    if: always()\n    runs-on: x\n    timeout-minutes: 10\n" + step, 0},
		{"aliased timeout resolves", "on: push\njobs:\n  a:\n    runs-on: x\n    timeout-minutes: &t 30\n" + step + "  b:\n    runs-on: x\n    timeout-minutes: *t\n" + step, 0},
		{"aliased job without timeout is checked", "on: push\njobs:\n  a: &j\n    runs-on: x\n" + step + "  b: *j\n", 2},
	})
}

// Any explicit positive budget (number or expression) satisfies the rule.
func TestPropertyAnyPositiveTimeoutIsCompliant(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		value := rapid.OneOf(
			rapid.Map(rapid.IntRange(1, 4320), strconv.Itoa),
			rapid.Just("${{ inputs.timeout }}"),
		).Draw(rt, "timeout")

		// Act
		vs := check(rt, timeoutJob(" "+value))

		// Assert
		if len(vs) != 0 {
			rt.Fatalf("timeout %s: want compliant, got %v", value, vs)
		}
	})
}

// Every runner job without a budget is reported, one violation per job.
func TestPropertyEveryJobWithoutTimeoutIsReported(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		n := rapid.IntRange(1, 6).Draw(rt, "jobs")
		var b strings.Builder
		b.WriteString("on: push\njobs:\n")
		for i := 0; i < n; i++ {
			b.WriteString("  j" + strconv.Itoa(i) + ":\n    runs-on: x\n" + step)
		}

		// Act
		got := count(check(rt, b.String()), RuleTimeout)

		// Assert
		if got != n {
			rt.Fatalf("want %d timeout violations, got %d", n, got)
		}
	})
}

// --- concurrency ------------------------------------------------------------

const (
	deploy     = "  deploy:\n    runs-on: x\n    timeout-minutes: 15\n    environment: production\n"
	reusable   = "  release:\n    uses: ./.github/workflows/deploy.yml\n"
	prOnlyForm = "${{ github.workflow }}-${{ github.event.pull_request.number || github.ref }}"
	marker     = "# ci-policy: pr-safe-reusable the called workflow only runs read-only checks\n"
)

func TestConcurrencyRule(t *testing.T) {
	runRuleTable(t, RuleConcurrency, []ruleCase{
		// positive controls: the reviewed forms
		{"repository ci.yml form", prOK, 0},
		{"pull_request-only form", concurrency("on: pull_request\n", prOnlyForm, prCancel), 0},
		{"round 5: reviewed form with other inner whitespace", concurrency("on: pull_request\n", "${{github.workflow}}-${{ github.event.pull_request.number  ||  github.ref }}", prCancel), 1},
		{"merge queue only, no concurrency", "on: merge_group\njobs:\n" + job("a", ""), 0},
		{"protected-only workflow with the run-unique ci.yml form", concurrency("on: [push]\n", scopedForm, ""), 0},
		{"closed-only cleanup is not forced to cancel", "on:\n  pull_request:\n    types: [closed]\njobs:\n" + job("a", ""), 0},
		{"pull_request_target only, no concurrency", "on: pull_request_target\njobs:\n" + job("a", ""), 0},
		{"round 5: job-level reviewed group", "on: push\njobs:\n" + job("a", "    concurrency: "+scopedForm+"\n"), 1},
		{"job-level reviewed group, cancel false", "on: push\njobs:\n" + job("a", "    concurrency:\n      group: "+scopedForm+"\n      cancel-in-progress: false\n"), 1},
		{"workflow_call only, no concurrency", "on: workflow_call\njobs:\n" + job("a", ""), 0},
		{"schedule and dispatch with the ci.yml form", concurrency("on: [schedule, workflow_dispatch]\n", scopedForm, ""), 0},
		{"deploy guarded to push", prOK + deploy + "    if: github.event_name == 'push'\n" + step, 0},
		{"ref-only guard is not reviewed", prOK + deploy + "    if: ${{ github.ref == 'refs/heads/main' }}\n" + step, 1},
		{"event exclusion guard is not reviewed", prOK + deploy + "    if: github.event_name != 'pull_request'\n" + step, 1},
		{"conjunction with a reviewed guard is not itself reviewed", prOK + deploy + "    if: (success() || failure()) && github.event_name == 'push'\n" + step, 1},
		{"string conjunction is not reviewed", prOK + deploy + "    if: contains('a || b', 'c') && github.event_name == 'push'\n" + step, 1},
		{"quoted conjunction is not reviewed", prOK + deploy + "    if: \"'a || b' != 'c' && github.event_name == 'push'\"\n" + step, 1},
		{"typed disposable trigger", concurrency("on:\n  pull_request:\n    types: [opened, synchronize]\n", prOnlyForm, prCancel), 0},
		{"typed disposable trigger without concurrency", "on:\n  pull_request:\n    types: [opened, synchronize]\njobs:\n" + job("a", ""), 1},
		{"deploy guarded to push on main", prOK + deploy + "    if: github.event_name == 'push' && github.ref == 'refs/heads/main'\n" + step, 0},
		{"padded guard is not reviewed", prOK + deploy + "    if: '  github.event_name == ''push''  '\n" + step, 1},
		{"padded group is not reviewed", concurrency("on: pull_request\n", "'  "+prOnlyForm+"  '", prCancel), 1},
		{"str-tagged group is not reviewed", concurrency("on: pull_request\n", "!!str "+prOnlyForm, prCancel), 1},
		{"custom-tagged cancel is not reviewed", concurrency("on: pull_request\n", prOnlyForm, "!foo "+prCancel), 1},
		{"case-swapped guard is not reviewed", prOK + deploy + "    if: GITHUB.event_name == 'push'\n" + step, 1},
		{"binary-tagged guard is not reviewed", prOK + deploy + "    if: !!binary github.event_name == 'push'\n" + step, 1},
		{"round 5: dollar and braces split by a space", concurrency("on: pull_request\n", "$ {{ github.workflow }}-${{ github.event.pull_request.number || github.ref }}", prCancel), 1},
		{"round 5: trailing space inside the cancel literal", concurrency("on: pull_request\n", prOnlyForm, "${{ github.event_name == 'pull_request ' }}"), 1},
		{"round 5: reviewed guard with a true suffix", prOK + deploy + "    if: github.event_name == 'push' && ${{ true }}\n" + step, 1},
		{"reviewed guard wrapped in an expression", prOK + deploy + "    if: ${{ github.event_name == 'push' }}\n" + step, 1},
		{"guard with doubled inner space", prOK + deploy + "    if: github.event_name  == 'push'\n" + step, 1},
		{"block-scalar guard is not reviewed", prOK + deploy + "    if: >-\n      github.event_name == 'push'\n" + step, 1},
		{"round 5: matrix job-level group", "on: push\njobs:\n" + job("m", "    strategy:\n      matrix:\n        os: [a, b]\n    concurrency: m-${{ matrix.os }}\n"), 1},
		{"reusable call guarded to push", prOK + reusable + "    if: github.event_name == 'push'\n", 0},
		{"reusable call marked on its job line", prOK + "  release: " + marker + "    uses: ./.github/workflows/deploy.yml\n", 0},
		{"reusable call marked on its uses line", prOK + "  release:\n    uses: ./.github/workflows/deploy.yml " + marker, 0},
		{"reusable call marked above its job", prOK + "  " + marker + reusable, 0},
		// negative controls
		{"pull_request without concurrency", "on: pull_request\njobs:\n" + job("a", ""), 1},
		{"bare group string", "on: pull_request\nconcurrency: " + prOnlyForm + "\njobs:\n" + job("a", ""), 1},
		{"pull_request-only form beside push", concurrency(allOn, prOnlyForm, prCancel), 1},
		{"ci.yml form beside pull_request_target", "on: [pull_request, pull_request_target]\n" + factoryConcurrency + "jobs:\n" + job("a", ""), 1},
		{"unreviewed but plausible group", concurrency(allOn, "${{ github.workflow }}-${{ github.event.pull_request.number || github.run_id }}", prCancel), 1},
		{"round 3: unknown || fallback fakes PR scope", concurrency("on: pull_request\n", "${{ github.workflow }}-${{ vars.SHARED || github.event.pull_request.number }}", prCancel), 1},
		{"round 3: always-set || fallback fakes PR scope", concurrency("on: pull_request\n", "${{ github.workflow }}-${{ github.event.pull_request.head.repo.full_name || github.event.pull_request.number }}", prCancel), 1},
		{"round 3: join hides the scope", concurrency("on: pull_request\n", "${{ join(fromJSON('[\"c\"]'), format('{0}-{1}', github.workflow, github.event.pull_request.number)) }}", prCancel), 1},
		{"round 3: event.after makes every push unique", concurrency("on: pull_request\n", "${{ github.workflow }}-${{ github.head_ref }}-${{ github.event.after }}", prCancel), 1},
		{"round 3: protected-only shared group", concurrency("on: [push, merge_group]\n", "shared", "false"), 1},
		{"protected-only ref group replaces pending main runs", concurrency("on: push\n", "${{ github.workflow }}-${{ github.ref }}", ""), 1},
		{"protected-only workflow that cancels", concurrency("on: [push]\n", scopedForm, "true"), 1},
		{"closed-only cleanup that cancels", "on:\n  pull_request:\n    types: [closed]\n" + factoryConcurrency + "jobs:\n" + job("a", ""), 1},
		{"closed run mixed into a disposable trigger", "on:\n  pull_request:\n    types: [opened, synchronize, closed]\n" + factoryConcurrency + "jobs:\n" + job("a", ""), 1},
		{"cancel absent", concurrency(allOn, scopedForm, ""), 1},
		{"cancel false", concurrency(allOn, scopedForm, "false"), 1},
		{"cancel true", concurrency("on: pull_request\n", prOnlyForm, "true"), 1},
		{"cancel widened to push", concurrency(allOn, scopedForm, "${{ github.event_name == 'pull_request' || github.event_name == 'push' }}"), 1},
		{"cancel by exclusion", concurrency(allOn, scopedForm, "${{ github.event_name != 'push' }}"), 1},
		{"old non-rerun-safe ci.yml group rejected", concurrency(allOn, "${{ github.workflow }}-${{ github.event_name }}-${{ github.event.pull_request.number || format('{0}-{1}-{2}', github.sha, github.run_id, github.run_attempt) }}", prCancel), 1},
		{"rerun-safe group with pull_request-only cancel rejected", concurrency(allOn, scopedForm, prCancel), 1},
		{"pull_request-only group with rerun-safe cancel rejected", concurrency("on: pull_request\n", prOnlyForm, prFirstCancel), 1},
		{"unreviewed group and unreviewed cancel reports both", concurrency(allOn, "${{ github.workflow }}-${{ github.run_id }}", "true"), 2},
		{"job-level cancel true", "on: push\njobs:\n" + job("a", "    concurrency:\n      group: "+scopedForm+"\n      cancel-in-progress: true\n"), 1},
		{"job-level cancel limited to pull_request", "on: push\njobs:\n" + job("a", "    concurrency:\n      group: "+scopedForm+"\n      cancel-in-progress: "+prCancel+"\n"), 1},
		{"job-level constant group replaces pending jobs", "on: push\njobs:\n" + job("a", "    concurrency: deploy\n"), 1},
		{"job-level ref group without cancel", "on: push\njobs:\n" + job("a", "    concurrency:\n      group: ${{ github.workflow }}-${{ github.ref }}\n"), 1},
		{"job-level group equal to the workflow group deadlocks", prOK + job("b", "    concurrency: "+scopedForm+"\n"), 1},
		{"round 4: workflow_call beside pull_request with the ci.yml form", "on: [pull_request, workflow_call]\n" + factoryConcurrency + "jobs:\n" + job("a", ""), 1},
		{"round 4: workflow_call only with the ci.yml form", concurrency("on: workflow_call\n", scopedForm, ""), 1},
		{"pull_request_review with the ci.yml form", concurrency("on: pull_request_review\n", scopedForm, ""), 1},
		{"unguarded deploy", prOK + deploy + step, 1},
		{"deploy guard under a top-level or", prOK + deploy + "    if: github.event_name == 'push' || always()\n" + step, 1},
		{"deploy guard negated", prOK + deploy + "    if: \"!(always() && github.event_name == 'push')\"\n" + step, 1},
		{"deploy guard compared away", prOK + deploy + "    if: (always() && github.event_name == 'push') == false\n" + step, 1},
		{"deploy guard inside a string", prOK + deploy + "    if: contains('a && github.event_name == ''push'' && b', 'a')\n" + step, 1},
		{"or before an and-guard binds looser", prOK + deploy + "    if: always() || success() && github.event_name == 'push'\n" + step, 1},
		{"unbalanced guard", prOK + deploy + "    if: github.event_name == 'push' && (always()\n" + step, 1},
		{"marker does not exempt an environment job", prOK + "  " + marker + deploy + step, 1},
		{"round 4: file-level marker does not exempt a call", marker + prOK + reusable, 1},
		{"round 4: marker inside a run string does not exempt", prOK + "  b:\n    runs-on: x\n    timeout-minutes: 5\n    steps:\n      - run: \"echo '" + strings.TrimSuffix(marker, "\n") + "'\"\n" + reusable, 1},
		{"marker on another job does not exempt", prOK + "  other: " + marker + "    uses: ./.github/workflows/other.yml\n    if: github.event_name == 'push'\n" + reusable, 1},
		{"unreviewed deploy guard", prOK + deploy + "    if: github.ref_name == 'main'\n" + step, 1},
		{"round 3: reusable call can deploy from a PR run", prOK + reusable, 1},
		{"reusable marker without a reason", prOK + "  release: # ci-policy: pr-safe-reusable\n    uses: ./.github/workflows/deploy.yml\n", 1},
		{"aliased group is checked", "on: pull_request\nenv:\n  G: &g ${{ github.workflow }}\nconcurrency:\n  group: *g\n  cancel-in-progress: " + prCancel + "\njobs:\n" + job("a", ""), 1},
		// dependency outcomes: a job after a failed, skipped or cancelled
		// dependency still runs in, or stays out of, a cancellable run
		{"deploy after gates with success() and the push guard is not reviewed", prOK + deploy + "    needs: [gates]\n    if: success() && github.event_name == 'push'\n" + step, 1},
		{"deploy after gates with !cancelled() and the main guard is not reviewed", prOK + deploy + "    needs: [gates]\n    if: ${{ !cancelled() && github.ref == 'refs/heads/main' }}\n" + step, 1},
		{"deploy after gates with always() runs in a cancelled PR run", prOK + deploy + "    needs: [gates]\n    if: always()\n" + step, 1},
		{"deploy after a failed dependency", prOK + deploy + "    needs: [gates]\n    if: failure()\n" + step, 1},
	})
}

const scopedForm = "${{ github.workflow }}-${{ github.event_name }}-${{ (github.event_name == 'pull_request' && github.run_attempt == '1') && format('pr-first-{0}', github.event.pull_request.number) || format('{0}-{1}-{2}', github.sha, github.run_id, github.run_attempt) }}"

// Any group that is not a reviewed form, however plausible, is rejected.
func TestPropertyUnreviewedGroupIsRejected(t *testing.T) {
	parts := []string{"${{ github.workflow }}", "-", "${{ github.event.pull_request.number", " || github.ref }}",
		" || github.run_id }}", "${{ github.head_ref }}", "${{ github.event_name }}", "${{ github.event.after }}", "x"}
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		group := strings.Join(rapid.SliceOfN(rapid.SampledFrom(parts), 1, 6).Filter(func(p []string) bool {
			return strings.Join(p, "") != prOnlyForm
		}).Draw(rt, "parts"), "")

		// Act
		got := count(check(rt, concurrency("on: pull_request\n", "'"+group+"'", prCancel)), RuleConcurrency)

		// Assert
		if got != 1 {
			rt.Fatalf("group %q: want one violation, got %d", group, got)
		}
	})
}

// Any whitespace inserted inside a reviewed group, anywhere, is rejected:
// forms are compared exactly.
func TestPropertyInnerWhitespaceMutationIsRejected(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		f := rapid.SampledFrom(allowedGroups).Draw(rt, "form")
		at := rapid.IntRange(1, len(f.text)-1).Draw(rt, "at")
		blank := rapid.SampledFrom([]string{" ", "\t", "  "}).Draw(rt, "blank")
		group := f.text[:at] + blank + f.text[at:]

		// Act
		got := count(check(rt, concurrency("on: pull_request\n", "\""+group+"\"", f.cancel)), RuleConcurrency)

		// Assert
		if got != 1 {
			rt.Fatalf("group %q: want one violation, got %d", group, got)
		}
	})
}

// Any whitespace inserted inside a reviewed guard is rejected.
func TestPropertyInnerWhitespaceMutationOfGuardIsRejected(t *testing.T) {
	guard := "github.event_name == 'push' && github.ref == 'refs/heads/main'"
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		at := rapid.IntRange(1, len(guard)-1).Draw(rt, "at")
		mutated := guard[:at] + " " + guard[at:]

		// Act
		got := count(check(rt, prOK+deploy+"    if: \""+mutated+"\"\n"+step), RuleConcurrency)

		// Assert
		if got != 1 {
			rt.Fatalf("guard %q: want one violation, got %d", mutated, got)
		}
	})
}

// Every cancel-in-progress other than the reviewed form is rejected.
func TestPropertyUnreviewedCancelIsRejected(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		cancel := rapid.SampledFrom([]string{"true", "false", "${{ true }}", "${{ github.event_name != 'push' }}",
			"${{ github.event_name == 'pull_request' || github.event_name == 'push' }}",
			"${{ startsWith(github.event_name, 'pull_request') }}", "${{ github.event_name == 'pull_request_target' }}",
			"${{ github.event_name == 'pull_request ' }}", "${{github.event_name == 'pull_request'}}",
			prCancel,
			"${{ github.event_name == 'pull_request' && github.run_attempt == 1 }}",
			"${{ github.event_name == 'pull_request' || github.run_attempt == '1' }}",
			"${{ github.event_name == 'pull_request' && github.run_attempt == '1 ' }}"}).Draw(rt, "cancel")

		// Act
		got := count(check(rt, concurrency(allOn, scopedForm, cancel)), RuleConcurrency)

		// Assert
		if got != 1 {
			rt.Fatalf("%s: want one violation, got %d", cancel, got)
		}
	})
}

var statusChecks = []string{"always()", "success()", "failure()", "cancelled()", "!cancelled()"}

// A status check combined with a reviewed guard, by && or ||, is not
// itself a reviewed guard, whatever the dependencies concluded.
func TestPropertyStatusCheckWithGuardIsNotReviewed(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		status := rapid.SampledFrom(statusChecks).Draw(rt, "status")
		op := rapid.SampledFrom([]string{"&&", "||"}).Draw(rt, "op")
		src := prOK + deploy + "    needs: [gates]\n    if: ${{ " + status + " " + op + " github.event_name == 'push' }}\n" + step

		// Act
		got := count(check(rt, src), RuleConcurrency)

		// Assert
		if got != 1 {
			rt.Fatalf("%s %s: want one violation, got %d", status, op, got)
		}
	})
}

// --- fail-fast --------------------------------------------------------------

func matrix(failFast, extra string) string {
	return "on: push\njobs:\n  m:\n    runs-on: x\n    timeout-minutes: 5\n    strategy:\n" + failFast +
		"      matrix:\n        os: [a, b]\n" + extra + step
}

func TestFailFastRule(t *testing.T) {
	include := "        include: [{os: c}]\n        exclude: [{os: a}]\n"
	runRuleTable(t, RuleFailFast, []ruleCase{
		{"default", matrix("", ""), 0},
		{"explicit true", matrix("      fail-fast: true\n", ""), 0},
		{"include and exclude with default", matrix("", include), 0},
		{"false with line reason", matrix("      fail-fast: false # ci-policy: full-matrix every OS result is required portability evidence\n", ""), 0},
		{"false with reason above", matrix("      # ci-policy: full-matrix compatibility lanes are independent outputs\n      fail-fast: false\n", ""), 0},
		{"include and exclude, false with reason", matrix("      fail-fast: false # ci-policy: full-matrix each include lane is a release target\n", include), 0},
		{"false without reason", matrix("      fail-fast: false\n", ""), 1},
		{"false with empty reason", matrix("      fail-fast: false # ci-policy: full-matrix\n", ""), 1},
		{"false with an unrelated comment", matrix("      fail-fast: false # see docs\n", ""), 1},
		{"round 4: bare marker above, then another comment line", matrix("      # ci-policy: full-matrix\n      # matrix below\n      fail-fast: false\n", ""), 1},
		{"round 4: bare marker above, inline comment on the line", matrix("      # ci-policy: full-matrix\n      fail-fast: false # TODO\n", ""), 1},
		{"expression without reason", matrix("      fail-fast: ${{ inputs.ff }}\n", ""), 1},
		{"quoted true string", matrix("      fail-fast: 'true'\n", ""), 1},
		{"include and exclude, false without reason", matrix("      fail-fast: false\n", include), 1},
	})
}

// --- fail closed ------------------------------------------------------------

func TestUncheckableWorkflowFailsClosed(t *testing.T) {
	cases := map[string]string{
		"invalid YAML":    "on: [push\n",
		"empty file":      "",
		"not a mapping":   "- a\n",
		"no triggers":     "jobs:\n" + job("a", ""),
		"no jobs":         "on: push\nname: x\n",
		"empty jobs":      "on: push\njobs: {}\n",
		"job not mapping": "on: push\njobs:\n  a: [x]\n",
		"merge key":       "on: push\nx: &base {runs-on: x}\njobs:\n  a:\n    <<: *base\n" + step,
		"recursive alias": "on: push\njobs: &j\n  a: *j\n",
		// one document, no duplicate keys: anything else could show the
		// checker one workflow and the runner another
		"second document":                  "on: push\njobs:\n" + job("a", "") + "---\non: push\njobs:\n  b:\n    runs-on: x\n" + step,
		"empty second mapping":             "on: push\njobs:\n" + job("a", "") + "---\n{}\n",
		"duplicate top-level key":          "on: push\non: pull_request\njobs:\n" + job("a", ""),
		"duplicate trigger":                "on:\n  push:\n  push:\n    branches: [main]\njobs:\n" + job("a", ""),
		"duplicate job":                    "on: push\njobs:\n" + job("a", "") + job("a", ""),
		"duplicate timeout-minutes":        "on: push\njobs:\n" + job("a", "    timeout-minutes: 0\n"),
		"duplicate concurrency":            "on: pull_request\nconcurrency:\n  group: " + prOnlyForm + "\n  cancel-in-progress: " + prCancel + "\n  cancel-in-progress: true\njobs:\n" + job("a", ""),
		"duplicate key in a step":          "on: push\njobs:\n  a:\n    runs-on: x\n    timeout-minutes: 5\n    steps: [{run: \"true\", run: \"false\"}]\n",
		"duplicate key in an anchored map": "on: push\nx: &e {A: 1, A: 2}\njobs:\n" + job("a", "    env: *e\n"),
		"duplicate quoted and plain key":   "on: push\njobs:\n" + job("a", "    'timeout-minutes': 0\n"),
		"duplicate concurrency mapping":    "on: pull_request\nconcurrency:\n  group: " + prOnlyForm + "\n  cancel-in-progress: " + prCancel + "\nconcurrency: shared\njobs:\n" + job("a", ""),
		// a document that does not parse, after a compliant one
		"invalid second document": prOK + "---\n[a\n",
		// the duplicate exists only once aliases are resolved
		"duplicate key supplied by an alias":     "&k on: push\njobs:\n" + job("a", "") + "*k : pull_request\n",
		"duplicate job key supplied by an alias": "on: push\nx: &k timeout-minutes\njobs:\n" + job("a", "    *k : 0\n"),
		// every way a second document can start
		"empty second document":             prOK + "---\n",
		"bare trailing marker":              prOK + "---",
		"comment-only second document":      prOK + "---\n# only a comment\n",
		"marker with a comment":             prOK + "--- # c\n",
		"marker with a tab":                 prOK + "---\t\n",
		"CRLF second document":              strings.ReplaceAll(prOK+"---\nx\n", "\n", "\r\n"),
		"BOM then a second document":        "\ufeff" + prOK + "---\nx\n",
		"end marker then a second document": prOK + "...\n---\nx\n",
		"end marker then an empty document": prOK + "...\n---\n",
		// keys equal under some YAML resolution though spelled differently,
		// and any key that is not a plain string
		"bool keys True and true":     "on: push\njobs:\n" + job("a", "    env: {True: a, true: b}\n"),
		"int keys 1 and 0x1":          "on: push\njobs:\n" + job("a", "    env: {1: a, 0x1: b}\n"),
		"null keys null and ~":        "on: push\njobs:\n" + job("a", "    env: {null: a, ~: b}\n"),
		"single bool key":             "on: push\njobs:\n" + job("a", "    env: {true: a}\n"),
		"collection key":              "on: push\njobs:\n" + job("a", "    env:\n      ? [a]\n      : b\n"),
		"custom-tagged key":           "on: push\njobs:\n" + job("a", "    env: {!foo A: b}\n"),
		"unquoted numeric matrix key": "on: push\njobs:\n" + job("a", "    strategy:\n      matrix:\n        3.11: [a, b]\n"),
		"unquoted date key":           "on: push\njobs:\n" + job("a", "    env: {2024-01-01: a}\n"),
		"unquoted .inf key":           "on: push\njobs:\n" + job("a", "    env: {.inf: a}\n"),
		// GitHub's template reader compares keys ignoring case
		"case-variant timeout-minutes": "on: push\njobs:\n" + job("a", "    Timeout-Minutes: 0\n"),
		"case-variant env keys":        "on: push\njobs:\n" + job("a", "    env: {FOO: a, foo: b}\n"),
		"case-variant jobs":            "on: push\njobs:\n" + job("build", "") + job("Build", ""),
		"str-tagged key":               "on: push\njobs:\n" + job("a", "    env: {!!str A: b}\n"),
		"duplicate jobs mapping":       "on: push\njobs:\n" + job("a", "") + "jobs:\n" + job("b", ""),
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			in := []byte(src)

			// Act
			_, err := CheckWorkflow("w.yml", in)

			// Assert
			if !errors.Is(err, ErrWorkflow) {
				t.Fatalf("want ErrWorkflow, got %v", err)
			}
		})
	}
}

// aliasChain is n anchored lists, each holding the previous one twice:
// 2^n paths to the first, so a walk that does not visit a shared node once
// never finishes.
func aliasChain(n int) string {
	var b strings.Builder
	b.WriteString("x0: &a0 [y, y]\n")
	for i := 1; i < n; i++ {
		b.WriteString("x" + strconv.Itoa(i) + ": &a" + strconv.Itoa(i) + " [*a" + strconv.Itoa(i-1) + ", *a" + strconv.Itoa(i-1) + "]\n")
	}
	return b.String()
}

// The duplicate-key walk checks a node shared through aliases once: a
// 24-level chain has 2^24 paths but about 50 distinct nodes.
func TestDuplicateKeyWalkVisitsSharedNodesOnce(t *testing.T) {
	// Arrange
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(aliasChain(24)), &doc); err != nil {
		t.Fatalf("fixture does not parse: %v", err)
	}
	if err := resolveAliases(&doc, map[*yaml.Node]int{}); err != nil {
		t.Fatalf("fixture aliases do not resolve: %v", err)
	}
	w := keyWalk{seen: map[*yaml.Node]bool{}}

	// Act
	_ = w.walk(&doc)

	// Assert
	if w.visits > 4*24 {
		t.Fatalf("want at most %d visits (one per distinct node), got %d", 4*24, w.visits)
	}
}

// Well-formed single documents stay compliant: document markers, CRLF, a
// BOM, string keys another YAML version would read as bools, numbers or
// null, and a deep alias chain.
func TestWellFormedWorkflowIsAccepted(t *testing.T) {
	cases := map[string]string{
		"explicit start marker":       "---\n" + prOK,
		"start and end markers":       "---\n" + prOK + "...\n",
		"trailing end marker":         prOK + "...\n",
		"CRLF line endings":           strings.ReplaceAll(prOK, "\n", "\r\n"),
		"BOM before the document":     "\ufeff" + prOK,
		"string keys that look alike": "on: push\njobs:\n" + job("a", "    env: {y: a, yes: b, 'true': c, '1': e, '01': f, 'null': g, '~': h}\n"),
		"quoted numeric matrix key":   "on: push\njobs:\n" + job("a", "    strategy:\n      matrix:\n        \"3.11\": [a, b]\n"),
		"deep alias chain":            "on: push\n" + aliasChain(24) + "jobs:\n" + job("a", ""),
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			in := []byte(src)

			// Act
			vs, err := CheckWorkflow("w.yml", in)

			// Assert
			if rejected(vs, err) {
				t.Fatalf("want compliant, got %v, %v", vs, err)
			}
		})
	}
}

// rejected: the policy reports a violation or refuses the file.
func rejected(vs []Violation, err error) bool { return err != nil || len(vs) > 0 }

// compliantHeads are trigger and concurrency shapes the policy accepts.
var compliantHeads = []string{
	"on: push\n",
	"on: [push, merge_group]\n",
	"on:\n  pull_request:\n    types: [closed]\n",
	"on: pull_request\nconcurrency:\n  group: " + prOnlyForm + "\n  cancel-in-progress: " + prCancel + "\n",
	prPushMerge + factoryConcurrency,
}

// compliantWorkflow draws a workflow with no violation: a reviewed head and
// one to four runner jobs, each with a budget from 1 to 4320 minutes and
// optionally a matrix (so there are nested mappings to tamper with).
func compliantWorkflow() *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		var b strings.Builder
		b.WriteString(rapid.SampledFrom(compliantHeads).Draw(t, "head") + "jobs:\n")
		for i := range rapid.IntRange(1, 4).Draw(t, "jobs") {
			b.WriteString("  j" + strconv.Itoa(i) + ":\n    runs-on: x\n    timeout-minutes: " +
				strconv.Itoa(rapid.IntRange(1, 4320).Draw(t, "minutes")) + "\n")
			if rapid.Bool().Draw(t, "matrix") {
				b.WriteString("    strategy:\n      matrix:\n        os: [a, b]\n")
			}
			b.WriteString(step)
		}
		return b.String()
	})
}

// Positive control for the generator: every drawn workflow, as written and
// re-encoded through yaml.v3, is compliant, so P1 and P2 rejections come
// from the tampering alone.
func TestPropertyGeneratedWorkflowIsCompliant(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		src := compliantWorkflow().Draw(rt, "workflow")
		if rapid.Bool().Draw(rt, "re-encode") {
			src = reencode(rt, src, nil)
		}

		// Act
		vs, err := CheckWorkflow("w.yml", []byte(src))

		// Assert
		if rejected(vs, err) {
			rt.Fatalf("generated workflow rejected: %v, %v\n%s", vs, err, src)
		}
	})
}

// secondDocument draws what follows a `---`: nothing, whitespace, a
// comment, an end marker, a BOM or CRLF, boundaries (a one-letter scalar,
// null, empty collections), a non-compliant workflow, a compliant one, and
// arbitrary small mappings.
func secondDocument() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"", "\n", " ", "\t", "# c", "...", "...\n", "\ufeffx", "x\r\n",
			"x", "~", "{}", "[]", "- a", "jobs: {}",
			"on: push\njobs:\n  a:\n    runs-on: x\n" + step,
			"on: pull_request\njobs:\n" + job("a", "")}),
		compliantWorkflow(),
		rapid.StringMatching(`[a-z]{1,8}: [a-z0-9]{1,8}`),
	)
}

// P1: a compliant workflow followed by `---` and any second document, even
// an empty one, is rejected.
func TestPropertySecondDocumentIsRejected(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		src := compliantWorkflow().Draw(rt, "workflow") + "\n---\n" + secondDocument().Draw(rt, "second")

		// Act
		vs, err := CheckWorkflow("w.yml", []byte(src))

		// Assert
		if !rejected(vs, err) {
			rt.Fatalf("multi-document workflow accepted:\n%s", src)
		}
	})
}

// mappings lists every mapping node under n, depth first.
func mappings(n *yaml.Node) []*yaml.Node {
	var out []*yaml.Node
	if n.Kind == yaml.MappingNode {
		out = append(out, n)
	}
	for _, c := range n.Content {
		out = append(out, mappings(c)...)
	}
	return out
}

// reencode parses src and writes it back with yaml.v3; tamper, if set,
// edits the tree first.
func reencode(t *rapid.T, src string, tamper func(*yaml.Node)) string {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatalf("fixture does not parse: %v", err)
	}
	if tamper != nil {
		tamper(&doc)
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		t.Fatalf("fixture does not encode: %v", err)
	}
	return string(out)
}

// duplicateValue draws the repeated key's value: the original value itself
// (the boundary: a duplicate that agrees), a number including 0 and
// negatives, null, or a short string.
func duplicateValue(original *yaml.Node) *rapid.Generator[*yaml.Node] {
	plain := func(tag string) func(string) *yaml.Node {
		return func(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: v} }
	}
	return rapid.OneOf(
		rapid.Just(original),
		rapid.Map(rapid.Map(rapid.IntRange(-1, 4320), strconv.Itoa), plain("!!int")),
		rapid.Just(plain("!!null")("~")),
		rapid.Map(rapid.StringMatching(`[a-z]{0,6}`), plain("!!str")),
	)
}

// P2: in a compliant workflow, repeating any key of any mapping (top level,
// on, jobs, a job, concurrency, strategy, a step...) with any value, before
// or after the original, is rejected.
func TestPropertyDuplicateKeyIsRejected(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		src := reencode(rt, compliantWorkflow().Draw(rt, "workflow"), func(doc *yaml.Node) {
			ms := mappings(doc)
			m := ms[rapid.IntRange(0, len(ms)-1).Draw(rt, "mapping")]
			k := rapid.IntRange(0, len(m.Content)/2-1).Draw(rt, "key")
			key := *m.Content[2*k]
			key.HeadComment, key.LineComment, key.FootComment = "", "", ""
			value := duplicateValue(m.Content[2*k+1]).Draw(rt, "value")
			at := 2 * rapid.IntRange(0, len(m.Content)/2).Draw(rt, "at")
			m.Content = append(m.Content[:at], append([]*yaml.Node{&key, value}, m.Content[at:]...)...)
		})

		// Act
		vs, err := CheckWorkflow("w.yml", []byte(src))

		// Assert
		if !rejected(vs, err) {
			rt.Fatalf("duplicate key accepted:\n%s", src)
		}
	})
}

// target is one exact-match allowlist field: its reviewed forms (read from
// the policy itself), the indent of a block scalar's content under it, and
// the fixture that writes a value there with everything else compliant.
type target struct {
	name     string
	forms    []string
	indent   string
	workflow func(value string) string
}

func prWorkflow(group, cancel string) string {
	return "on: pull_request\nconcurrency:\n  group: " + group + "\n  cancel-in-progress: " + cancel + "\njobs:\n" + job("a", "")
}

func policyTargets() []target {
	out := make([]target, 0, 2*len(allowedGroups)+1)
	for _, f := range allowedGroups {
		f := f
		out = append(out,
			target{"group", []string{f.text}, "    ", func(v string) string { return prWorkflow(v, f.cancel) }},
			target{"cancel-in-progress", []string{f.cancel}, "    ", func(v string) string { return prWorkflow(f.text, v) }},
		)
	}
	return append(out, target{"if", excludingGuards, "      ", func(v string) string { return prOK + deploy + "    if: " + v + "\n" + step }})
}

var targets = policyTargets()

// reviewedTarget draws a field and one of its reviewed forms.
func reviewedTarget(rt *rapid.T) (target, string) {
	tg := targets[rapid.IntRange(0, len(targets)-1).Draw(rt, "target")]
	return tg, rapid.SampledFrom(tg.forms).Draw(rt, "form")
}

// Positive control: every reviewed form, written plainly, is accepted, so
// each rejection below comes from the tampering alone.
func TestPropertyReviewedFormIsAccepted(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		tg, form := reviewedTarget(rt)

		// Act
		got := count(check(rt, tg.workflow(form)), RuleConcurrency)

		// Assert
		if got != 0 {
			rt.Fatalf("%s %q: want no violation, got %d", tg.name, form, got)
		}
	})
}

// P3: a block scalar (literal or folded, any chomping) never matches the
// exact allowlist, even when its text is the reviewed form.
func TestPropertyBlockScalarReviewedFormIsRejected(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		tg, form := reviewedTarget(rt)
		indicator := rapid.SampledFrom([]string{"|", ">", "|-", ">-", "|+", ">+"}).Draw(rt, "indicator")

		// Act
		got := count(check(rt, tg.workflow(indicator+"\n"+tg.indent+form)), RuleConcurrency)

		// Assert
		if got != 1 {
			rt.Fatalf("%s %s %q: want one violation, got %d", tg.name, indicator, form, got)
		}
	})
}

// pad is whitespace a reviewer may not see: ASCII and Unicode, with its
// YAML double-quoted escape and whether it may appear raw in a quoted or
// plain scalar without YAML itself folding or stripping it.
type pad struct {
	text, escape        string
	rawQuoted, rawPlain bool
}

var pads = []pad{
	{" ", " ", true, false},
	{"\t", `\t`, true, false},
	{"\n", `\n`, false, false},
	{"\r\n", `\r\n`, false, false},
	{"\u00a0", `\_`, true, true},
	{"\u3000", `\u3000`, true, true},
	{"\u0085", `\N`, false, false},
	{"\u2028", `\L`, false, false},
	{"\u2029", `\P`, false, false},
	{"\ufeff", `\ufeff`, false, false},
}

// padded writes form with p before, after or around it as a YAML scalar:
// double-quoted with p escaped, single-quoted with p raw, or plain with p
// raw, falling back to the escape where YAML would fold or strip p.
func padded(rt *rapid.T, form string, p pad) string {
	side := rapid.SampledFrom([]string{"leading", "trailing", "both"}).Draw(rt, "side")
	wrap := func(s, by string) string {
		switch side {
		case "leading":
			return by + s
		case "trailing":
			return s + by
		}
		return by + s + by
	}
	switch enc := rapid.SampledFrom([]string{"escaped", "single-quoted", "plain"}).Draw(rt, "encoding"); {
	case enc == "single-quoted" && p.rawQuoted:
		return "'" + wrap(strings.ReplaceAll(form, "'", "''"), p.text) + "'"
	case enc == "plain" && p.rawPlain:
		return wrap(form, p.text)
	}
	return "\"" + wrap(form, p.escape) + "\""
}

// A reviewed form with any added leading or trailing whitespace, ASCII or
// Unicode, raw or produced by an escape, is another string: rejected for
// the group, cancel-in-progress and the if: guards alike.
func TestPropertyPaddedReviewedFormIsRejected(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		tg, form := reviewedTarget(rt)
		value := padded(rt, form, rapid.SampledFrom(pads).Draw(rt, "pad"))

		// Act
		got := count(check(rt, tg.workflow(value)), RuleConcurrency)

		// Assert
		if got != 1 {
			rt.Fatalf("%s %s: want one violation, got %d", tg.name, value, got)
		}
	})
}

// lookalikes are runes that render like (or as nothing beside) the ASCII
// in the reviewed forms: fullwidth braces and dollar, Cyrillic е а о с,
// Greek ο, a zero-width space and a no-break space.
var lookalikes = []rune{'｛', '｝', '＄', 'е', 'а', 'о', 'с', 'ο', '\u200b', '\u00a0'}

// P4: replacing any one rune of a reviewed form (the first and last always
// among the draws) with a lookalike is rejected, for every field.
func TestPropertyLookalikeSubstitutionIsRejected(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		tg, form := reviewedTarget(rt)
		runes := []rune(form)
		at := rapid.OneOf(rapid.Just(0), rapid.Just(len(runes)-1), rapid.IntRange(0, len(runes)-1)).Draw(rt, "at")
		runes[at] = rapid.SampledFrom(lookalikes).Draw(rt, "lookalike")
		mutated := string(runes)

		// Act
		got := count(check(rt, tg.workflow("\""+mutated+"\"")), RuleConcurrency)

		// Assert
		if got != 1 {
			rt.Fatalf("%s %q: want one violation, got %d", tg.name, mutated, got)
		}
	})
}

// --- report and baseline ----------------------------------------------------

func TestViolationNamesFileJobEventAndFix(t *testing.T) {
	// Arrange
	v := check(t, "on: push\njobs:\n  build:\n    runs-on: x\n"+step)[0]

	// Act
	s := v.String()

	// Assert
	if s != "w.yml: job build: on [push]: timeout: runner job has no timeout-minutes (GitHub's default is 360); fix: set timeout-minutes from the job's measured cold/warm runtime with headroom" {
		t.Fatalf("unexpected report %q", s)
	}
}

func baseline(t *testing.T, text string) []BaselineEntry {
	t.Helper()
	b, err := ParseBaseline(strings.NewReader(text))
	if err != nil {
		t.Fatalf("baseline does not parse: %v", err)
	}
	return b
}

// A legitimate compatibility exception is exempt only through a reasoned,
// scoped baseline entry.
func TestBaselineExemptsScopedCompatibilityException(t *testing.T) {
	// Arrange
	vs := check(t, matrix("      fail-fast: false\n", ""))
	base := baseline(t, "w.yml m fail-fast every OS lane is required compatibility evidence\n")

	// Act
	kept, _ := ApplyBaseline(vs, base)

	// Assert
	if len(kept) != 0 {
		t.Fatalf("want the exception absorbed, got %v", kept)
	}
}

func TestUsedBaselineEntryIsNotStale(t *testing.T) {
	// Arrange
	vs := check(t, matrix("      fail-fast: false\n", ""))
	base := baseline(t, "w.yml m fail-fast every OS lane is required compatibility evidence\n")

	// Act
	_, stale := ApplyBaseline(vs, base)

	// Assert
	if len(stale) != 0 {
		t.Fatalf("want no stale entry, got %v", stale)
	}
}

func TestBaselineForOtherJobDoesNotExempt(t *testing.T) {
	// Arrange
	vs := check(t, matrix("      fail-fast: false\n", ""))
	base := baseline(t, "w.yml other fail-fast reason\n")

	// Act
	kept, _ := ApplyBaseline(vs, base)

	// Assert
	if len(kept) != 1 {
		t.Fatalf("want the violation kept, got %v", kept)
	}
}

func TestStaleBaselineEntryIsReportedWithItsLine(t *testing.T) {
	// Arrange
	base := baseline(t, "# header\n\nw.yml m timeout old reason\n")

	// Act
	_, stale := ApplyBaseline(nil, base)

	// Assert
	if got := staleLines(stale); got != "3" {
		t.Fatalf("want one stale entry at line 3, got lines %q", got)
	}
}

func staleLines(stale []BaselineEntry) string {
	var out []string
	for _, b := range stale {
		out = append(out, strconv.Itoa(b.Line))
	}
	return strings.Join(out, ",")
}

func TestMalformedBaselineIsRejected(t *testing.T) {
	cases := map[string]string{
		"no reason":     "w.yml m fail-fast\n",
		"unknown rule":  "w.yml m speed because\n",
		"absolute path": "/repo/.github/workflows/ci.yml ci timeout reason\n",
		"parent path":   "../ci.yml ci timeout reason\n",
		"unclean path":  "./.github/workflows/ci.yml ci timeout reason\n",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			in := strings.NewReader(text)

			// Act
			_, err := ParseBaseline(in)

			// Assert
			if !errors.Is(err, ErrBaseline) {
				t.Fatalf("want ErrBaseline, got %v", err)
			}
		})
	}
}

// --- command ----------------------------------------------------------------

// repo is a fixture repository with .github/workflows files and an
// optional baseline at b.txt.
func repo(t *testing.T, workflows map[string]string, base string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".github", "workflows")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range workflows {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// repoRoot is the real repository: its runfiles under Bazel (//:workflows
// and the baseline are data), the source tree under plain `go test`.
func repoRoot() string {
	if src := os.Getenv("TEST_SRCDIR"); src != "" {
		return filepath.Join(src, os.Getenv("TEST_WORKSPACE"))
	}
	return filepath.Join("..", "..", "..")
}

const realBaseline = "tools/quality/workflow_policy_baseline.txt"

func TestCurrentRepositoryWorkflowsPass(t *testing.T) {
	// Arrange
	root := repoRoot()

	// Act
	code := realMain([]string{"--root", root, "--baseline", filepath.Join(root, realBaseline)}, io.Discard)

	// Assert
	if code != 0 {
		t.Fatalf("want 0 on the real workflows, got %d", code)
	}
}

func TestCommandExitCodes(t *testing.T) {
	bad := "on: pull_request\njobs:\n  a:\n    runs-on: x\n" + step
	cases := []struct {
		name      string
		workflows map[string]string
		base      string
		args      []string
		want      int
	}{
		{"compliant", map[string]string{"ok.yaml": prOK, "notes.txt": "x"}, "", nil, 0},
		{"baselined violation", map[string]string{"bad.yml": bad}, ".github/workflows/bad.yml * concurrency PR cleanup only\n.github/workflows/bad.yml a timeout measured elsewhere\n", []string{"--baseline", "b.txt"}, 0},
		{"violation", map[string]string{"bad.yml": bad}, "", nil, 1},
		{"stale baseline", map[string]string{"ok.yml": prOK}, ".github/workflows/x.yml a timeout reason\n", []string{"--baseline", "b.txt"}, 1},
		{"unknown flag", nil, "", []string{"--nope"}, 2},
		{"missing workflow directory", nil, "", []string{"--workflows", "missing"}, 2},
		{"missing baseline", nil, "", []string{"--baseline", "missing.txt"}, 2},
		{"malformed baseline", nil, "w.yml\n", []string{"--baseline", "b.txt"}, 2},
		{"uncheckable workflow", map[string]string{"bad.yml": "on: [push\n"}, "", nil, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			root := repo(t, tc.workflows, tc.base)
			args := []string{"--root", root}
			for _, a := range tc.args {
				if strings.HasSuffix(a, ".txt") {
					a = filepath.Join(root, a)
				}
				args = append(args, a)
			}

			// Act
			code := realMain(args, io.Discard)

			// Assert
			if code != tc.want {
				t.Fatalf("want exit %d, got %d", tc.want, code)
			}
		})
	}
}
