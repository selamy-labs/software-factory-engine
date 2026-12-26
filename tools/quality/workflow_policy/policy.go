package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Rule names one CI efficiency rule. Baseline entries and violations use it.
type Rule string

// The rules, in report order.
const (
	// RuleTimeout: every runner-executed job states its own time budget.
	RuleTimeout Rule = "timeout"
	// RuleConcurrency: a pull_request workflow cancels superseded PR runs
	// through a workflow-and-PR scoped group and never cancels other events.
	RuleConcurrency Rule = "concurrency"
	// RuleFailFast: collecting a full matrix needs an adjacent reason.
	RuleFailFast Rule = "fail-fast"
)

var knownRules = map[Rule]bool{RuleTimeout: true, RuleConcurrency: true, RuleFailFast: true}

// fullMatrixReason justifies `fail-fast: false` as a comment on or above
// its line: `# ci-policy: full-matrix <reason>`.
var fullMatrixReason = regexp.MustCompile(`ci-policy:[ \t]*full-matrix[ \t]+\S`)

// ErrWorkflow marks a workflow the policy cannot check; it fails closed.
var ErrWorkflow = errors.New("workflow policy")

// Violation is one rule broken by one workflow job ("*" for the workflow).
type Violation struct {
	File    string
	Job     string
	Events  []string
	Rule    Rule
	Problem string
	Fix     string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s: job %s: on [%s]: %s: %s; fix: %s",
		v.File, v.Job, strings.Join(v.Events, ","), v.Rule, v.Problem, v.Fix)
}

// workflow is one parsed file and the facts every rule needs.
type workflow struct {
	file   string
	root   *yaml.Node
	events []string
	// disposable: a pull_request trigger with an opened/synchronize/reopened
	// run, which a newer push to the same pull request supersedes.
	disposable bool
	// mixedClosed: a pull_request trigger has both disposable types and the
	// `closed` cleanup run.
	mixedClosed bool
	jobIDs      []string
	jobKeys     []*yaml.Node
	jobs        []*yaml.Node
}

func (w workflow) violation(job string, rule Rule, problem, fix string) Violation {
	return Violation{File: w.file, Job: job, Events: w.events, Rule: rule, Problem: problem, Fix: fix}
}

// CheckWorkflow applies every rule to one workflow file's content. A file it
// cannot read unambiguously is an ErrWorkflow error, never a silent pass:
// invalid YAML, more than one document, a duplicate key in any mapping
// (case-insensitive, including keys an alias supplies), a key that is not a
// plain untagged string (quote `"3.11":`, `"2024-01-01":`, `".inf":`), a merge
// key, a recursive alias, a non-mapping root, no triggers or no jobs.
func CheckWorkflow(file string, src []byte) ([]Violation, error) {
	w, err := parseWorkflow(file, src)
	if err != nil {
		return nil, err
	}
	out := checkWorkflowConcurrency(w)
	for i, id := range w.jobIDs {
		out = append(out, checkJob(w, id, w.jobs[i])...)
	}
	return out, nil
}

func parseWorkflow(file string, src []byte) (workflow, error) {
	fail := func(format string, args ...any) (workflow, error) {
		return workflow{}, fmt.Errorf("%w: %s: "+format, append([]any{ErrWorkflow, file}, args...)...)
	}
	doc, err := singleDocument(src)
	if err != nil {
		return fail("%v", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fail("a workflow is a non-empty mapping")
	}
	w := workflow{file: file, root: doc.Content[0]}
	on := lookup(w.root, "on")
	if on == nil {
		return fail("no `on:` triggers")
	}
	readTriggers(&w, on)
	jobs := lookup(w.root, "jobs")
	if jobs == nil || jobs.Kind != yaml.MappingNode || len(jobs.Content) == 0 {
		return fail("no `jobs:` mapping")
	}
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		if jobs.Content[i+1].Kind != yaml.MappingNode {
			return fail("job %s is not a mapping", jobs.Content[i].Value)
		}
		w.jobIDs = append(w.jobIDs, jobs.Content[i].Value)
		w.jobKeys = append(w.jobKeys, jobs.Content[i])
		w.jobs = append(w.jobs, jobs.Content[i+1])
	}
	return w, nil
}

// singleDocument decodes src as exactly one YAML document (an empty file is
// an empty document), resolves its aliases and rejects duplicate keys.
func singleDocument(src []byte) (*yaml.Node, error) {
	docs, err := decodeAll(src)
	if err != nil {
		return nil, err
	}
	if len(docs) > 1 {
		// GitHub reads one document; which one is not the checker's guess.
		return nil, fmt.Errorf("a workflow is one YAML document, found %d", len(docs))
	}
	doc := &yaml.Node{}
	if len(docs) > 0 {
		doc = &docs[0]
	}
	if err := resolveAliases(doc, map[*yaml.Node]int{}); err != nil {
		return nil, err
	}
	return doc, rejectDuplicateKeys(doc)
}

// decodeAll reads every document in the stream, so a second document after
// `---` cannot hide behind a compliant first one.
func decodeAll(src []byte) ([]yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var docs []yaml.Node
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
}

// rejectDuplicateKeys fails on a key repeated in any mapping, at any depth.
// lookup sees the first occurrence, and GitHub's parser need not agree, so
// the checker and the runner could read different values. Keys compare
// case-insensitively, as GitHub's template reader does (OrdinalIgnoreCase),
// so `timeout-minutes` and `Timeout-Minutes` are duplicates. Every key must
// be a plain string: a bool, number, date, null, tagged or collection key
// could equal another key under some parser's resolution (True/true, 1/0x1,
// null/~) while its text differs, so such keys must be quoted. The
// non-specific tag `!` is the exception: yaml.v3 drops it, and the key it
// marks is the same plain string. It runs after resolveAliases, so an alias
// that supplies a key or a mapping is checked as what it resolves to.
func rejectDuplicateKeys(n *yaml.Node) error {
	w := keyWalk{seen: map[*yaml.Node]bool{}}
	return w.walk(n)
}

// keyWalk visits each node once: a node shared through aliases is checked
// the first time, so a chain of aliases costs linear, not exponential, time.
// visits counts the nodes checked.
type keyWalk struct {
	seen   map[*yaml.Node]bool
	visits int
}

func (w *keyWalk) walk(n *yaml.Node) error {
	if w.seen[n] {
		return nil
	}
	w.seen[n] = true
	w.visits++
	if err := checkMappingKeys(n); err != nil {
		return err
	}
	for _, c := range n.Content {
		if err := w.walk(c); err != nil {
			return err
		}
	}
	return nil
}

func checkMappingKeys(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	first := map[string]int{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if k.ShortTag() != "!!str" || k.Style&yaml.TaggedStyle != 0 {
			return fmt.Errorf("key %q at line %d is not a plain string (%s); quote it", k.Value, k.Line, k.ShortTag())
		}
		folded := strings.ToUpper(k.Value)
		if line, dup := first[folded]; dup {
			return fmt.Errorf("duplicate key %q at line %d (first at line %d, keys ignore case)", k.Value, k.Line, line)
		}
		first[folded] = k.Line
	}
	return nil
}

// resolveAliases replaces every alias with its anchored node, so rules see
// what GitHub sees. Merge keys (`<<:`), which GitHub does not support, and
// recursive aliases are rejected.
func resolveAliases(n *yaml.Node, state map[*yaml.Node]int) error {
	const visiting, done = 1, 2
	switch state[n] {
	case visiting:
		return errors.New("recursive YAML alias")
	case done:
		return nil
	}
	state[n] = visiting
	for i, c := range n.Content {
		if c.Tag == "!!merge" {
			return fmt.Errorf("YAML merge key at line %d is not supported by GitHub Actions", c.Line)
		}
		for c.Kind == yaml.AliasNode {
			c = c.Alias
		}
		if err := resolveAliases(c, state); err != nil {
			return err
		}
		n.Content[i] = c
	}
	state[n] = done
	return nil
}

// readTriggers reads `on:` (a string, list or mapping): the sorted event
// names and whether a pull_request run is disposable.
func readTriggers(w *workflow, on *yaml.Node) {
	if on.Kind != yaml.MappingNode {
		for _, name := range listValues(on) {
			w.addTrigger(name, nil)
		}
	}
	for i := 0; on.Kind == yaml.MappingNode && i+1 < len(on.Content); i += 2 {
		w.addTrigger(on.Content[i].Value, listValues(lookup(on.Content[i+1], "types")))
	}
	sort.Strings(w.events)
}

func (w *workflow) addTrigger(name string, types []string) {
	w.events = append(w.events, name)
	if name != "pull_request" {
		return
	}
	closed, others := false, false
	for _, t := range types {
		if t == "closed" {
			closed = true
			continue
		}
		others = true
	}
	w.disposable = w.disposable || len(types) == 0 || others
	w.mixedClosed = w.mixedClosed || (closed && others)
}

// --- timeout ----------------------------------------------------------------

func checkTimeout(w workflow, id string, job *yaml.Node) []Violation {
	// A reusable-workflow call (`uses:`) runs no runner of its own and may
	// not set timeout-minutes; the called workflow's jobs carry the budget.
	if lookup(job, "uses") != nil {
		return nil
	}
	_, v := lookupPair(job, "timeout-minutes")
	if v == nil {
		return []Violation{w.violation(id, RuleTimeout,
			"runner job has no timeout-minutes (GitHub's default is 360)",
			"set timeout-minutes from the job's measured cold/warm runtime with headroom")}
	}
	if validTimeout(v) {
		return nil
	}
	return []Violation{w.violation(id, RuleTimeout,
		"timeout-minutes "+strconv.Quote(v.Value)+" is not a positive number or an expression",
		"set timeout-minutes to a positive number of minutes from the job's measured runtime")}
}

func validTimeout(v *yaml.Node) bool {
	if v.Kind != yaml.ScalarNode {
		return false
	}
	if inner, ok := wholeExpr(strings.TrimSpace(v.Value)); ok {
		// An expression passes unless it is a constant that is not a
		// positive number (`${{ 0 }}`).
		f, err := strconv.ParseFloat(strings.TrimSpace(inner), 64)
		return err != nil || f > 0
	}
	if v.Tag != "!!int" && v.Tag != "!!float" {
		return false
	}
	f, err := strconv.ParseFloat(v.Value, 64)
	return err == nil && f > 0
}

// --- concurrency ------------------------------------------------------------
//
// Concurrency is checked against a reviewed allowlist of exact strings,
// compared byte for byte (see exact). No expression is interpreted or
// normalised: a form is safe because it was reviewed, and anything else
// needs a baseline entry with a reason.

// groupForm is one reviewed concurrency group, its paired cancel-in-progress
// expression, and the triggers it is safe for.
type groupForm struct {
	text   string
	cancel string
	// safeFor reports whether the form is safe for a workflow's sorted
	// trigger names.
	safeFor func(events []string) bool
	why     string
}

const (
	// prOnlyCancel is the reviewed cancel-in-progress form for
	// pull_request-only workflows.
	prOnlyCancel = "${{ github.event_name == 'pull_request' }}"
	// prFirstCancel is the reviewed cancel-in-progress form for rerun-safe
	// workflows: only pull_request first attempts cancel superseded runs.
	prFirstCancel = "${{ github.event_name == 'pull_request' && github.run_attempt == '1' }}"
)

var allowedGroups = []groupForm{
	{
		text:    "${{ github.workflow }}-${{ github.event.pull_request.number || github.ref }}",
		cancel:  prOnlyCancel,
		safeFor: func(e []string) bool { return len(e) == 1 && e[0] == "pull_request" },
		// On push or merge_group the github.ref fallback would put every run
		// of a branch in one group, where a newer pending run replaces an
		// older one even without cancel-in-progress, dropping main or
		// merge-queue evidence. Hence pull_request-only.
		why: "pull_request-only workflows: one group per workflow and pull request",
	},
	{
		// The repository's ci.yml form. A pull_request first attempt's group
		// is the workflow, the event name and pr-first-<number>, shared by
		// superseded first attempts for the PR while isolated from reruns of
		// earlier commits. Reruns (run_attempt != '1') and push, merge_group,
		// workflow_dispatch and schedule runs fall back to sha, run_id and
		// run_attempt: a group unique to the attempt, never cancelled or
		// replaced while pending. Only those events are reviewed. Others are
		// not: pull_request_target and pull_request_review payloads carry a
		// PR number (their runs would share a group per PR), and a
		// workflow_call run sees its caller's github context, so its group
		// would equal the caller's (a deadlock) or another call's.
		text:   "${{ github.workflow }}-${{ github.event_name }}-${{ (github.event_name == 'pull_request' && github.run_attempt == '1') && format('pr-first-{0}', github.event.pull_request.number) || format('{0}-{1}-{2}', github.sha, github.run_id, github.run_attempt) }}",
		cancel: prFirstCancel,
		safeFor: func(e []string) bool {
			return subset(e, "pull_request", "push", "merge_group", "workflow_dispatch", "schedule")
		},
		why: "pull_request plus protected events: pr-first-<number> for pull_request attempt 1, attempt-unique for reruns and everything else",
	},
}

// prSafeReusable marks one reusable-workflow call as safe to cancel with a
// superseded pull request run. It must be a YAML comment on (or above) the
// job key or its `uses:` line, never text elsewhere in the file.
var prSafeReusable = regexp.MustCompile(`#[ \t]*ci-policy:[ \t]*pr-safe-reusable[ \t]+\S`)

// excludingGuards are the reviewed `if:` strings that are false in every
// pull_request run (github.event_name is then 'pull_request'), so a job
// guarded by one is never part of a cancellable run.
var excludingGuards = []string{
	"github.event_name == 'push' && github.ref == 'refs/heads/main'",
	"github.event_name == 'push'",
}

// exact is the only comparison: an untagged plain or quoted scalar whose
// value is want, byte for byte. Nothing is trimmed (a padded form, ASCII or
// Unicode whitespace, escaped or raw, is another string GitHub would
// interpolate), case is not folded, an explicit tag (`!!str`, `!foo`) is
// not a reviewed form, and a block scalar (`|` or `>`, any chomping) never
// matches: only flow forms were reviewed, and folding and chomping rewrite
// the text. The non-specific tag `!` is not detected: yaml.v3 drops it
// without a trace, and `! <form>` is the same string as the plain form.
func exact(n *yaml.Node, want string) bool {
	return n != nil && n.Style&(yaml.LiteralStyle|yaml.FoldedStyle|yaml.TaggedStyle) == 0 && n.Value == want
}

func matchGroup(group *yaml.Node, events []string) (groupForm, bool) {
	for _, f := range allowedGroups {
		if exact(group, f.text) && f.safeFor(events) {
			return f, true
		}
	}
	return groupForm{}, false
}

func cancelMatchesAny(cancel *yaml.Node) bool {
	for _, f := range allowedGroups {
		if exact(cancel, f.cancel) {
			return true
		}
	}
	return false
}

func allowedForms() string {
	var out []string
	for _, f := range allowedGroups {
		out = append(out, "'"+f.text+"' with cancel-in-progress: '"+f.cancel+"' ("+f.why+")")
	}
	return strings.Join(out, " or ")
}

func checkWorkflowConcurrency(w workflow) []Violation {
	c := lookup(w.root, "concurrency")
	if !w.disposable {
		return checkProtectedConcurrency(w, c)
	}
	if w.mixedClosed {
		return []Violation{w.violation("*", RuleConcurrency,
			"pull_request mixes disposable types with the closed cleanup run, which must never be cancelled",
			"move the closed cleanup into its own workflow")}
	}
	if c == nil {
		return []Violation{w.violation("*", RuleConcurrency,
			"pull_request workflow has no concurrency group, so superseded PR runs keep running",
			"use concurrency group "+allowedForms())}
	}
	var out []Violation
	matched, ok := matchGroup(groupOf(c), w.events)
	if !ok {
		out = append(out, w.violation("*", RuleConcurrency,
			"concurrency group "+strconv.Quote(scalar(groupOf(c)))+" is not a reviewed form for these triggers",
			"use "+allowedForms()+", or baseline it with a reason"))
	}
	if v := checkCancel(w, lookup(c, "cancel-in-progress"), matched, ok); v != nil {
		out = append(out, *v)
	}
	return append(out, checkCancellableJobs(w)...)
}

func checkCancel(w workflow, cancel *yaml.Node, matched groupForm, groupOK bool) *Violation {
	if groupOK && exact(cancel, matched.cancel) {
		return nil
	}
	if !groupOK && cancelMatchesAny(cancel) {
		return nil
	}
	want := prFirstCancel
	if groupOK {
		want = matched.cancel
	}
	v := w.violation("*", RuleConcurrency,
		"cancel-in-progress "+strconv.Quote(scalar(cancel))+" is not the reviewed pull_request-only form",
		"cancel-in-progress: "+want)
	return &v
}

// checkProtectedConcurrency: a workflow with no disposable run never cancels,
// and its group, if any, must be a reviewed form, so pending protected runs
// are not replaced by newer ones.
func checkProtectedConcurrency(w workflow, c *yaml.Node) []Violation {
	if c == nil {
		return nil
	}
	var out []Violation
	if v := lookup(c, "cancel-in-progress"); v != nil && !(v.Tag == "!!bool" && strings.EqualFold(v.Value, "false")) {
		out = append(out, w.violation("*", RuleConcurrency,
			"cancel-in-progress "+strconv.Quote(v.Value)+" in a workflow without disposable pull_request runs cancels protected runs",
			"remove cancel-in-progress"))
	}
	if _, ok := matchGroup(groupOf(c), w.events); !ok {
		out = append(out, w.violation("*", RuleConcurrency,
			"concurrency group "+strconv.Quote(scalar(groupOf(c)))+" can make a newer protected run replace a pending one",
			"remove the concurrency block, use "+allowedForms()+", or baseline it with a reason"))
	}
	return out
}

func groupOf(c *yaml.Node) *yaml.Node {
	if c.Kind == yaml.ScalarNode {
		return c
	}
	return lookup(c, "group")
}

// checkCancellableJobs: in a workflow that cancels superseded pull_request
// runs, a deployment/stateful job (environment) or a reusable-workflow call
// (whose jobs may deploy) must be guarded out of pull_request runs. A
// reusable call may instead be marked `# ci-policy: pr-safe-reusable <reason>`.
func checkCancellableJobs(w workflow) []Violation {
	var out []Violation
	for i, job := range w.jobs {
		usesKey, usesVal := lookupPair(job, "uses")
		reusable := usesVal != nil
		if lookup(job, "environment") == nil && !reusable {
			continue
		}
		marked := reusable && prSafeReusable.MatchString(comments(w.jobKeys[i], job)+"\n"+comments(usesKey, usesVal))
		if reviewedGuard(lookup(job, "if")) || marked {
			continue
		}
		kind, fix := "deployment/stateful job (environment)", "guard it with exactly `if: github.event_name == 'push' && github.ref == 'refs/heads/main'` (or `if: github.event_name == 'push'`) or move it to a workflow that does not cancel"
		if reusable {
			kind = "reusable-workflow call"
			fix += ", or mark the call `# ci-policy: pr-safe-reusable <reason>`"
		}
		out = append(out, w.violation(w.jobIDs[i], RuleConcurrency,
			kind+" can run in a cancellable pull_request run", fix))
	}
	return out
}

// reviewedGuard: the `if:` is exactly one reviewed guard.
func reviewedGuard(cond *yaml.Node) bool {
	for _, g := range excludingGuards {
		if exact(cond, g) {
			return true
		}
	}
	return false
}

func wholeExpr(s string) (string, bool) {
	if strings.HasPrefix(s, "${{") && strings.HasSuffix(s, "}}") && strings.Count(s, "${{") == 1 {
		return s[3 : len(s)-2], true
	}
	return "", false
}

// subset reports whether every event is one of allowed.
func subset(events []string, allowed ...string) bool {
	for _, e := range events {
		ok := false
		for _, a := range allowed {
			ok = ok || e == a
		}
		if !ok {
			return false
		}
	}
	return true
}

// checkJobConcurrency: job-level concurrency is not reviewed at all. A
// job-level group can collide with the workflow group (a deadlock), with
// another job's or a matrix sibling's group (a newer pending job replaces an
// older one), and job-level cancel-in-progress cancels runs whatever the
// event. Use workflow-level concurrency, or baseline it with a reason.
func checkJobConcurrency(w workflow, id string, job *yaml.Node) []Violation {
	if lookup(job, "concurrency") == nil {
		return nil
	}
	return []Violation{w.violation(id, RuleConcurrency,
		"job-level concurrency is not allowed: its group can collide with the workflow, another job or a matrix sibling",
		"remove it and use the workflow-level concurrency, or baseline it with a reason")}
}

// --- jobs -------------------------------------------------------------------

func checkJob(w workflow, id string, job *yaml.Node) []Violation {
	out := checkTimeout(w, id, job)
	out = append(out, checkJobConcurrency(w, id, job)...)
	return append(out, checkFailFast(w, id, job)...)
}

func checkFailFast(w workflow, id string, job *yaml.Node) []Violation {
	key, val := lookupPair(lookup(job, "strategy"), "fail-fast")
	if val == nil || (val.Tag == "!!bool" && strings.EqualFold(val.Value, "true")) {
		return nil
	}
	if fullMatrixReason.MatchString(comments(key, val)) {
		return nil
	}
	return []Violation{w.violation(id, RuleFailFast,
		"fail-fast: "+val.Value+" collects a full matrix without a reason (GitHub's default true is compliant)",
		"remove fail-fast, or add `# ci-policy: full-matrix <reason>` on or above the fail-fast line")}
}

// --- baseline ---------------------------------------------------------------

// BaselineEntry exempts one (file, job, rule) with a reviewed reason. File
// is repository-relative, the same form violations report.
type BaselineEntry struct {
	File, Job string
	Rule      Rule
	Reason    string
	Line      int
}

// ErrBaseline marks a malformed or stale baseline.
var ErrBaseline = errors.New("workflow policy baseline")

// ParseBaseline reads `<file> <job|*> <rule> <reason...>` lines; `#` starts
// a comment line. Every entry needs a reason and a repository-relative file.
func ParseBaseline(r io.Reader) ([]BaselineEntry, error) {
	var out []BaselineEntry
	sc := bufio.NewScanner(r)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		e, err := parseEntry(line, n)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

func parseEntry(line string, n int) (BaselineEntry, error) {
	f := strings.Fields(line)
	switch {
	case len(f) < 4:
		return BaselineEntry{}, fmt.Errorf("%w: line %d: want <file> <job> <rule> <reason>", ErrBaseline, n)
	case !knownRules[Rule(f[2])]:
		return BaselineEntry{}, fmt.Errorf("%w: line %d: unknown rule %q", ErrBaseline, n, f[2])
	case path.IsAbs(f[0]) || path.Clean(f[0]) != f[0] || strings.HasPrefix(f[0], "../"):
		return BaselineEntry{}, fmt.Errorf("%w: line %d: file %q is not repository-relative", ErrBaseline, n, f[0])
	}
	return BaselineEntry{File: f[0], Job: f[1], Rule: Rule(f[2]), Reason: strings.Join(f[3:], " "), Line: n}, nil
}

// ApplyBaseline drops baselined violations and reports every entry that no
// longer matches anything, so the baseline can only shrink honestly.
func ApplyBaseline(vs []Violation, base []BaselineEntry) ([]Violation, []BaselineEntry) {
	used := make([]bool, len(base))
	var kept []Violation
	for _, v := range vs {
		matched := markBaselineMatches(v, base, used)
		if !matched {
			kept = append(kept, v)
		}
	}
	var stale []BaselineEntry
	for i, b := range base {
		if !used[i] {
			stale = append(stale, b)
		}
	}
	return kept, stale
}

func markBaselineMatches(v Violation, base []BaselineEntry, used []bool) bool {
	matched := false
	for i, b := range base {
		if b.File == v.File && b.Job == v.Job && b.Rule == v.Rule {
			used[i], matched = true, true
		}
	}
	return matched
}

// CheckDir checks every *.yml / *.yaml workflow directly in root/rel and
// reports files as rel/<name>, the repository-relative path.
func CheckDir(root, rel string) ([]Violation, error) {
	entries, err := os.ReadDir(filepath.Join(root, rel))
	if err != nil {
		return nil, err
	}
	var out []Violation
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, rel, name))
		if err != nil {
			return nil, err
		}
		vs, err := CheckWorkflow(path.Join(filepath.ToSlash(rel), name), src)
		if err != nil {
			return nil, err
		}
		out = append(out, vs...)
	}
	return out, nil
}

// --- YAML helpers -----------------------------------------------------------

func lookupPair(m *yaml.Node, key string) (*yaml.Node, *yaml.Node) {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i], m.Content[i+1]
		}
	}
	return nil, nil
}

func lookup(m *yaml.Node, key string) *yaml.Node {
	_, v := lookupPair(m, key)
	return v
}

func scalar(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

func comments(key, val *yaml.Node) string {
	return key.HeadComment + "\n" + key.LineComment + "\n" + val.LineComment
}

func listValues(n *yaml.Node) []string {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		return []string{n.Value}
	}
	var out []string
	for _, c := range n.Content {
		if c.Kind == yaml.ScalarNode {
			out = append(out, c.Value)
		}
	}
	return out
}
