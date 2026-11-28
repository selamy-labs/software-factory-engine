package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// The error branches run() cannot reach through the HTTP harness: each
// attempt step is called directly on a hand-built attempt.

func TestValidateRequestTable(t *testing.T) {
	ok := func() *factoryv1.JobRequest {
		return &factoryv1.JobRequest{
			Item: itemName, Epoch: 2, Kind: factoryv1.Attempt_KIND_WORK, ParentSha: "a", BaseSha: "b",
			Spec:   pin(specPath, credentials.TaskSpec, specText),
			Issue:  pin(credentials.IssueObject(itemName), credentials.TaskIssue, issueText),
			Policy: policy(2), ModelRoute: routeNone,
			RunBound: durationpb.New(time.Minute),
		}
	}
	withItem := func(name string) func(*factoryv1.JobRequest) {
		return func(r *factoryv1.JobRequest) {
			r.Item = name
			r.Spec.Object = credentials.TaskObject(credentials.ItemID(name), r.Epoch, credentials.TaskSpec)
			r.Issue.Object = credentials.TaskObject(credentials.ItemID(name), r.Epoch, credentials.TaskIssue)
		}
	}
	cases := []struct {
		name   string
		mutate func(r *factoryv1.JobRequest)
		want   string
	}{
		{"valid", func(*factoryv1.JobRequest) {}, ""},
		{"no item", func(r *factoryv1.JobRequest) { r.Item = "" }, "item, epoch"},
		{"item minimum", withItem("items/a"), ""},
		{"item maximum", withItem("items/" + strings.Repeat("a", 63)), ""},
		{"item traversal", withItem("items/../../escaped"), "item name"},
		{"item embedded separator", withItem("items/a/b"), "item name"},
		{"item absolute", withItem("/outside"), "item name"},
		{"item backslash", withItem(`items/a\b`), "item name"},
		{"item empty id", withItem("items/"), "item name"},
		{"item missing prefix", withItem("item-a"), "item name"},
		{"item uppercase", withItem("items/A"), "item name"},
		{"item newline", withItem("items/a\n"), "item name"},
		{"item too long", withItem("items/" + strings.Repeat("a", 64)), "item name"},
		{"kind unspecified", func(r *factoryv1.JobRequest) { r.Kind = factoryv1.Attempt_KIND_UNSPECIFIED }, "kind"},
		{"route", func(r *factoryv1.JobRequest) { r.ModelRoute = "" }, "model_route"},
		{"spec pin", func(r *factoryv1.JobRequest) { r.Spec = nil }, "spec pin"},
		{"spec without object", func(r *factoryv1.JobRequest) { r.Spec.Object = "" }, "spec pin"},
		{"issue without digest", func(r *factoryv1.JobRequest) { r.Issue.Sha256 = "" }, "issue pin"},
		{"rubric pin", func(r *factoryv1.JobRequest) { r.Kind, r.ReviewRound = factoryv1.Attempt_KIND_REVIEW, 1 }, "rubric pin"},
		{"rubric under the spec's object", func(r *factoryv1.JobRequest) {
			r.Kind, r.ReviewRound = factoryv1.Attempt_KIND_REVIEW, 1
			r.Rubric = pin(rubricPath, credentials.TaskSpec, rubricText)
		}, "rubric pin"},
		{"review round", func(r *factoryv1.JobRequest) {
			r.Kind, r.Rubric = factoryv1.Attempt_KIND_REVIEW, pin(rubricPath, credentials.TaskRubric, rubricText)
		}, "review_round"},
		{"run bound", func(r *factoryv1.JobRequest) { r.RunBound = nil }, "run_bound"},
		{"trailer with a line break", func(r *factoryv1.JobRequest) {
			r.Policy.CommitTrailers[2].Value = "A <a@b>\nFactory-Item: other"
		}, "commit_trailers"},
		{"openrouter without model", func(r *factoryv1.JobRequest) { r.ModelRoute, r.Policy.AgentModel = routeOpenRouter, "" }, "agent_model"},
		{"openrouter with model", func(r *factoryv1.JobRequest) { r.ModelRoute = routeOpenRouter }, ""},
		{"identity precedes pins and execution", func(r *factoryv1.JobRequest) {
			r.Item, r.Spec, r.RunBound = "items/../escape", nil, nil
		}, "item name"},
		{"pins precede execution", func(r *factoryv1.JobRequest) {
			r.Spec, r.RunBound = nil, nil
		}, "spec pin"},
		{"review round precedes execution", func(r *factoryv1.JobRequest) {
			r.Kind, r.Rubric = factoryv1.Attempt_KIND_REVIEW, pin(rubricPath, credentials.TaskRubric, rubricText)
			r.RunBound = nil
		}, "review_round"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			r := ok()
			tc.mutate(r)

			// Act
			err := validateRequest(r)

			// Assert
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
}

func TestToFailureAndAsInfra(t *testing.T) {
	// Arrange
	plain := errors.New("disk full")

	// Act
	f := toFailure(plain)
	kept := toFailure(semantic("x"))
	wrapped := asInfra(plain)
	same := asInfra(semantic("y"))

	// Assert
	if f.outcome != OutcomeInfraFailure || f.reason != "launcher: disk full" || kept.reason != "x" {
		t.Fatalf("%v %v", f, kept)
	}
	if toFailure(wrapped).reason != "disk full" || toFailure(same).outcome != OutcomeSemanticFailure {
		t.Fatalf("%v %v", wrapped, same)
	}
}

func TestHTTPHelpersRejectBadURLsAndTransportErrors(t *testing.T) {
	// Arrange
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	ctx := context.Background()

	// Act
	_, badGet := fetch(ctx, http.DefaultClient, "::bad")
	badPut := put(ctx, http.DefaultClient, "::bad", "text/plain", nil)
	_, downGet := fetch(ctx, http.DefaultClient, closed.URL)
	downPut := put(ctx, http.DefaultClient, closed.URL, "text/plain", []byte("x"))

	// Assert
	for name, err := range map[string]error{"get url": badGet, "put url": badPut, "get down": downGet, "put down": downPut} {
		if err == nil || strings.Contains(err.Error(), closed.URL) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestPutRefusesABodyOverTheUploadBound(t *testing.T) {
	// Arrange: a server that would accept anything; the bound is local.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)

	// Act
	err := put(context.Background(), srv.Client(), srv.URL, "application/json", make([]byte, maxUploadBytes+1))

	// Assert
	if err == nil || !strings.Contains(err.Error(), "upload bound") {
		t.Fatalf("err %v", err)
	}
}

func TestWorkdirUnwritableIsARefusal(t *testing.T) {
	// Arrange
	h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	h.deps.Workdir = filepath.Join(os.DevNull, "attempt")

	// Act
	code := run(context.Background(), h.deps)

	// Assert
	if code != ExitRefused || !strings.Contains(h.err.String(), "refuse: workdir") {
		t.Fatalf("code %d stderr %s", code, h.err.String())
	}
}

func TestLogUploadFailureKeepsExitZero(t *testing.T) {
	// Arrange
	h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
	h.s.expired["/log"] = true

	// Act
	code := h.run()

	// Assert
	if code != ExitOK || !strings.Contains(h.err.String(), "log upload failed: credential-expired") || h.s.manifest(t).Outcome != OutcomeSucceeded {
		t.Fatalf("code %d stderr %s", code, h.err.String())
	}
}

// bareAttempt is an attempt whose root and clone the test controls.
func bareAttempt(t *testing.T, root, clone string, req *factoryv1.JobRequest) *attempt {
	t.Helper()
	storeDir := filepath.Join(root, "trusted-store")
	if _, err := os.Stat(filepath.Join(clone, ".git")); err == nil {
		if _, err := os.Stat(storeDir); os.IsNotExist(err) {
			storeDir = clone
		}
	}
	return &attempt{
		start:    time.Now(),
		d:        Deps{Getenv: func(credentials.Key) string { return "" }, Now: time.Now, OpenCode: "opencode", Bazelisk: "bazelisk", Stderr: os.Stderr},
		log:      newLogger(nil),
		req:      req,
		root:     root,
		clone:    clone,
		storeDir: storeDir,
		metrics:  &factoryv1.AttemptMetrics{},
	}
}

func TestStepsOnUnwritableRoot(t *testing.T) {
	// Arrange: the root is a file, so nothing can be written under it.
	root := filepath.Join(t.TempDir(), "root")
	if err := os.WriteFile(root, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := newServer(t)
	s.bundle = []byte("x")
	a := bareAttempt(t, root, filepath.Join(root, "work"), &factoryv1.JobRequest{Item: itemName, Epoch: 1, Spec: &factoryv1.PinnedFile{Path: specPath}})
	a.d.Client = s.Client()
	a.creds.SourceBundleURL = s.URL + "/bundle"
	a.creds.TaskURLs = map[string]string{credentials.TaskSpec: s.URL + "/spec"}
	ctx := context.Background()

	// Act
	bundleErr := a.fetchBundle(ctx)
	_, writeErr := a.writeAttemptFile("x", nil)
	workErr := a.agentWork(ctx, taskInputs{})
	criticErr := a.agentCritic(ctx, taskInputs{})
	_, pinErr := a.fetchPinned(ctx, credentials.TaskSpec, a.req.GetSpec(), "spec-digest-mismatch")
	_, _, headErr := a.headAfter(ctx)

	// Assert
	for name, err := range map[string]error{"bundle": bundleErr, "work": workErr, "critic": criticErr, "pin": pinErr, "head": headErr} {
		if err == nil || toFailure(err).outcome != OutcomeInfraFailure {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if writeErr == nil || toFailure(bundleErr).reason != "bundle-write-failed" || toFailure(pinErr).reason != "spec-digest-mismatch" || toFailure(headErr).reason != "clone-unreadable" {
		t.Fatalf("%v %v %v %v", writeErr, bundleErr, pinErr, headErr)
	}
}

func TestCloneAndDispatchErrors(t *testing.T) {
	// Arrange: a valid bundle but a clone target that is already a file.
	r := newRepo(t, true)
	root := t.TempDir()
	clone := filepath.Join(root, "work")
	if err := os.WriteFile(clone, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "source.bundle"), bundleOf(t, r), 0o600); err != nil {
		t.Fatal(err)
	}
	req := &factoryv1.JobRequest{
		Item: itemName, Epoch: 1, Kind: factoryv1.Attempt_KIND_WORK, ParentSha: r.head, BaseSha: r.base, ModelRoute: "other",
		RunBound: durationpb.New(time.Minute),
	}
	a := bareAttempt(t, root, clone, req)
	ctx := context.Background()

	// Act
	cloneErr := a.cloneBundle(ctx)
	a.clone = r.dir
	dispatchErr := a.dispatch(ctx)

	// Assert
	if toFailure(cloneErr).reason != "clone-failed" || !strings.HasPrefix(toFailure(dispatchErr).reason, "unsupported: KIND_WORK/other") {
		t.Fatalf("%v %v", cloneErr, dispatchErr)
	}
}

func TestFixtureWorkAndCriticFailures(t *testing.T) {
	// Arrange: the evidence path is a directory, so the fixture edit cannot
	// be written; the rubric has no C11, so the scripted critic cannot
	// report against it.
	r := newRepo(t, true)
	writeFile(t, r.dir, "specs/002-single-worker-batch-pilot/evidence/fixture.md/blocker", "x\n")
	git(t, r.dir, "add", "-A")
	git(t, r.dir, "commit", "--quiet", "-m", "chore(repo): break")
	r.head = git(t, r.dir, "rev-parse", "HEAD")
	rubric := "| ID | Criterion | Default class |\n| --- | --- | --- |\n| C01 | scope | `ACCEPTANCE` |\n"
	work := newHarness(t, r, factoryv1.Attempt_KIND_WORK, routeNone)
	critic := newHarness(t, r, factoryv1.Attempt_KIND_REVIEW, routeNone)
	critic.s.task["/rubric"] = []byte(rubric)
	critic.req.Rubric.Sha256 = sha256Hex([]byte(rubric))
	critic.render()

	// Act
	workCode := work.run()
	criticCode := critic.run()

	// Assert
	wm, cm := work.s.manifest(t), critic.s.manifest(t)
	if workCode != ExitOK || wm.Outcome != OutcomeSemanticFailure || !strings.HasPrefix(wm.Reason, "fixture-commit-failed") {
		t.Fatalf("work %d %+v", workCode, wm)
	}
	if criticCode != ExitOK || cm.Outcome != OutcomeInfraFailure || !strings.HasPrefix(cm.Reason, "critic-failed") {
		t.Fatalf("critic %d %+v", criticCode, cm)
	}
}

func TestAgentRunBoundAndStartFailure(t *testing.T) {
	// Arrange: a run bound of one nanosecond, then a CLI that is not
	// executable.
	bounded := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeOpenRouter)
	bounded.req.RunBound = durationpb.New(time.Nanosecond)
	bounded.render()
	bounded.deps.OpenCode = fakeTool(t, "opencode", "sleep 5\n")
	unstartable := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeOpenRouter)
	noExec := filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(noExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	unstartable.deps.OpenCode = noExec

	// Act
	boundedCode := bounded.run()
	unstartableCode := unstartable.run()

	// Assert
	bm, um := bounded.s.manifest(t), unstartable.s.manifest(t)
	if boundedCode != ExitOK || bm.Outcome != OutcomeSemanticFailure || bm.Reason != "run-bound" {
		t.Fatalf("bounded %d %+v", boundedCode, bm)
	}
	if unstartableCode != ExitOK || um.Outcome != OutcomeInfraFailure || um.Reason != "agent-start-failed" {
		t.Fatalf("unstartable %d %+v", unstartableCode, um)
	}
}

func TestWorkBudgetKeepsTheUploadReserve(t *testing.T) {
	// Arrange: the task started 10 minutes ago on the launcher's clock.
	now := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		bound time.Duration
		want  time.Duration
	}{
		{"production bound", time.Hour, time.Hour - UploadReserve - 10*time.Minute},
		{"short bound keeps half", 4 * time.Minute, 2*time.Minute - 10*time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := bareAttempt(t, t.TempDir(), t.TempDir(), &factoryv1.JobRequest{RunBound: durationpb.New(tc.bound)})
			a.start, a.d.Now = now.Add(-10*time.Minute), func() time.Time { return now }

			// Act
			got := a.workBudget()

			// Assert
			if got != tc.want {
				t.Fatalf("budget %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReviewFailuresAreInfra(t *testing.T) {
	// Arrange
	plain := errors.New("boom")

	// Act / Assert: a semantic failure becomes infra with its reason; an
	// infra failure, a plain error and success are unchanged.
	if f := toFailure(reviewFailure(semantic("run-bound"))); f.outcome != OutcomeInfraFailure || f.reason != "run-bound" {
		t.Fatalf("semantic: %v", f)
	}
	if f := toFailure(reviewFailure(infra("x"))); f.outcome != OutcomeInfraFailure || f.reason != "x" {
		t.Fatalf("infra: %v", f)
	}
	if !errors.Is(reviewFailure(plain), plain) || reviewFailure(nil) != nil {
		t.Fatal("plain error or nil changed")
	}
}

func TestLocalStartBarrierRejectsClosedPipe(t *testing.T) {
	// Arrange
	input := strings.NewReader("")

	// Act
	err := awaitLocalStart("1", input)

	// Assert
	if err == nil {
		t.Fatal("closed local start barrier accepted")
	}
}

func TestLocalStartBarrierAcceptsAuthorization(t *testing.T) {
	// Arrange
	input := strings.NewReader("\x01")

	// Act
	err := awaitLocalStart("1", input)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
}
