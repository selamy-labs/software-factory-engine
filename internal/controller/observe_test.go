package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestSol61PreflightRefusalMustNotReclaim(t *testing.T) {
	f := newFixture(t)
	f.admit("item-a")
	first := f.claim()
	if first == nil {
		t.Fatal("no initial claim")
	}
	f.jobs.SetState("item-a-1", batch.StateRunning, "")
	f.clock.advance(6 * time.Minute)
	f.manifest("item-a", 1, controller.ManifestOutcomeSemanticFailure, "terminal-refusal: preflight-blocked: missing hook_runner_runnable", `{}`)
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")
	obs := f.observe("item-a")
	t.Logf("refusal observation=%+v", obs)
	second := f.claim()
	t.Logf("second claim=%+v all_jobs=%v", second, f.jobs.All())
	if obs.State == factoryv1.Item_STATE_ADMITTED || second != nil {
		t.Fatal("terminal preflight refusal re-admitted and reclaimed another job")
	}
}

func TestPreflightBlocked_ParksOnFirstAttempt(t *testing.T) {
	cfg := controller.DefaultCapConfig()
	if cfg.SemanticCap != 2 {
		t.Fatalf("expected DefaultCapConfig SemanticCap == 2, got %d", cfg.SemanticCap)
	}
	f := newFixture(t)
	f.cfg.SemanticCap = 2
	f.admit("item-preflight-blocked")
	claim := f.claim()
	if claim == nil {
		t.Fatal("expected claim for admitted item")
	}
	f.jobs.SetState("item-preflight-blocked-1", batch.StateRunning, "")
	f.clock.advance(5 * time.Minute)
	f.manifest("item-preflight-blocked", 1, controller.ManifestOutcomeSemanticFailure, "terminal-refusal: preflight-blocked: missing hook_runner_runnable", `{}`)
	f.jobs.SetState("item-preflight-blocked-1", batch.StateSucceeded, "")

	obs := f.observe("item-preflight-blocked")
	if obs.State != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected State == STATE_PARKED on first preflight block, got %v", obs.State)
	}

	item := f.item("item-preflight-blocked")
	if len(item.GetAttempts()) != 1 {
		t.Fatalf("expected exactly 1 attempt recorded, got %d", len(item.GetAttempts()))
	}
	if item.GetAttempts()[0].GetOutcome() != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE {
		t.Fatalf("expected outcome OUTCOME_SEMANTIC_FAILURE, got %v", item.GetAttempts()[0].GetOutcome())
	}
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item State == STATE_PARKED, got %v", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT {
		t.Fatalf("expected item ParkedReason == PARKED_REASON_INVALID_INPUT, got %v", item.GetParkedReason())
	}

	secondClaim := f.claim()
	if secondClaim != nil {
		t.Fatalf("expected no claim after item parked, got %+v", secondClaim)
	}
}

func TestObserveClassifiesMissingGateReportAsSemanticFailure(t *testing.T) {
	f := newFixture(t)
	f.admit("item-gate-missing")
	claim := f.claim()
	if claim == nil {
		t.Fatal("expected claim")
	}
	f.jobs.SetState("item-gate-missing-1", batch.StateRunning, "")
	f.clock.advance(5 * time.Minute)

	m := controller.Manifest{
		Epoch:      1,
		Outcome:    controller.ManifestOutcomeSucceeded,
		GateReport: nil,
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	name := credentials.ManifestObject("item-gate-missing", 1)
	if _, err := f.artifacts.Put(context.Background(), name, data, 0); err != nil {
		t.Fatal(err)
	}
	f.jobs.SetState("item-gate-missing-1", batch.StateSucceeded, "")

	obs := f.observe("item-gate-missing")
	if obs == nil {
		t.Fatal("expected non-nil observation")
	}
	if obs.Outcome != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE {
		t.Fatalf("expected semantic failure for missing gate report, got %v", obs.Outcome)
	}
	if obs.Reason != "gate-report-missing" {
		t.Fatalf("expected reason gate-report-missing, got %q", obs.Reason)
	}
}

func TestObserveClassifiesNonAdvisoryGateReportAsSemanticFailure(t *testing.T) {
	f := newFixture(t)
	f.admit("item-gate-not-advisory")
	f.claim()
	f.jobs.SetState("item-gate-not-advisory-1", batch.StateRunning, "")
	f.clock.advance(5 * time.Minute)

	m := controller.Manifest{
		Epoch:   1,
		Outcome: controller.ManifestOutcomeSucceeded,
		GateReport: &runner.GateExecutionReport{
			Advisory:  false,
			Passed:    true,
			CommitSha: "c0ffee",
		},
		Artifact: &controller.ManifestArtifact{CommitSHA: "c0ffee"},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	name := credentials.ManifestObject("item-gate-not-advisory", 1)
	if _, err := f.artifacts.Put(context.Background(), name, data, 0); err != nil {
		t.Fatal(err)
	}
	f.jobs.SetState("item-gate-not-advisory-1", batch.StateSucceeded, "")

	obs := f.observe("item-gate-not-advisory")
	if obs == nil {
		t.Fatal("expected non-nil observation")
	}
	if obs.Outcome != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE {
		t.Fatalf("expected semantic failure for non-advisory gate report, got %v", obs.Outcome)
	}
	if obs.Reason != "gate-report-not-advisory" {
		t.Fatalf("expected reason gate-report-not-advisory, got %q", obs.Reason)
	}
}

func TestObserveSucceedsEvenIfAdvisoryGatesFailed(t *testing.T) {
	f := newFixture(t)
	f.admit("item-gate-failed")
	f.claim()
	f.jobs.SetState("item-gate-failed-1", batch.StateRunning, "")
	f.clock.advance(5 * time.Minute)

	m := controller.Manifest{
		Epoch:   1,
		Outcome: controller.ManifestOutcomeSucceeded,
		GateReport: &runner.GateExecutionReport{
			Advisory:  true,
			Passed:    false,
			CommitSha: "c0ffee",
			Results:   []runner.GateExecutionResult{{Gate: runner.GateFormatting, Passed: false, ExitCode: 1}},
		},
		Artifact: &controller.ManifestArtifact{CommitSHA: "c0ffee"},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	name := credentials.ManifestObject("item-gate-failed", 1)
	if _, err := f.artifacts.Put(context.Background(), name, data, 0); err != nil {
		t.Fatal(err)
	}
	f.jobs.SetState("item-gate-failed-1", batch.StateSucceeded, "")

	obs := f.observe("item-gate-failed")
	if obs == nil {
		t.Fatal("expected non-nil observation")
	}
	if obs.Outcome != factoryv1.Attempt_OUTCOME_SUCCEEDED {
		t.Fatalf("expected success when advisory gates fail, got %v (%s)", obs.Outcome, obs.Reason)
	}
}

func TestObserveClassifiesNilArtifactAsSemanticFailure(t *testing.T) {
	f := newFixture(t)
	f.admit("item-nil-artifact")
	f.claim()
	f.jobs.SetState("item-nil-artifact-1", batch.StateRunning, "")
	f.clock.advance(5 * time.Minute)

	m := controller.Manifest{
		Epoch:   1,
		Outcome: controller.ManifestOutcomeSucceeded,
		GateReport: &runner.GateExecutionReport{
			Advisory:  true,
			Passed:    true,
			CommitSha: "c0ffee",
			Results:   []runner.GateExecutionResult{{Gate: runner.GateFormatting, Passed: true}},
		},
		Artifact: nil,
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	name := credentials.ManifestObject("item-nil-artifact", 1)
	if _, err := f.artifacts.Put(context.Background(), name, data, 0); err != nil {
		t.Fatal(err)
	}
	f.jobs.SetState("item-nil-artifact-1", batch.StateSucceeded, "")

	obs := f.observe("item-nil-artifact")
	if obs == nil {
		t.Fatal("expected non-nil observation")
	}
	if obs.Outcome != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE {
		t.Fatalf("expected semantic failure for nil artifact, got %v", obs.Outcome)
	}
	if obs.Reason != "no-artifact" {
		t.Fatalf("expected reason no-artifact, got %q", obs.Reason)
	}
}

func TestObserveClassifiesEmptyCommitShaAsSemanticFailure(t *testing.T) {
	f := newFixture(t)
	f.admit("item-empty-commit")
	f.claim()
	f.jobs.SetState("item-empty-commit-1", batch.StateRunning, "")
	f.clock.advance(5 * time.Minute)

	m := controller.Manifest{
		Epoch:   1,
		Outcome: controller.ManifestOutcomeSucceeded,
		GateReport: &runner.GateExecutionReport{
			Advisory:  true,
			Passed:    true,
			CommitSha: "c0ffee",
			Results:   []runner.GateExecutionResult{{Gate: runner.GateFormatting, Passed: true}},
		},
		Artifact: &controller.ManifestArtifact{CommitSHA: ""},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	name := credentials.ManifestObject("item-empty-commit", 1)
	if _, err := f.artifacts.Put(context.Background(), name, data, 0); err != nil {
		t.Fatal(err)
	}
	f.jobs.SetState("item-empty-commit-1", batch.StateSucceeded, "")

	obs := f.observe("item-empty-commit")
	if obs == nil {
		t.Fatal("expected non-nil observation")
	}
	if obs.Outcome != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE {
		t.Fatalf("expected semantic failure for empty commit, got %v", obs.Outcome)
	}
	if obs.Reason != "no-artifact" {
		t.Fatalf("expected reason no-artifact, got %q", obs.Reason)
	}
}

func TestObserveClassifiesCommitMismatchAsSemanticFailure(t *testing.T) {
	f := newFixture(t)
	f.admit("item-commit-mismatch")
	f.claim()
	f.jobs.SetState("item-commit-mismatch-1", batch.StateRunning, "")
	f.clock.advance(5 * time.Minute)

	m := controller.Manifest{
		Epoch:   1,
		Outcome: controller.ManifestOutcomeSucceeded,
		GateReport: &runner.GateExecutionReport{
			Advisory:  true,
			Passed:    true,
			CommitSha: "c0ffee",
			Results:   []runner.GateExecutionResult{{Gate: runner.GateFormatting, Passed: true}},
		},
		Artifact: &controller.ManifestArtifact{CommitSHA: "decaff"},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	name := credentials.ManifestObject("item-commit-mismatch", 1)
	if _, err := f.artifacts.Put(context.Background(), name, data, 0); err != nil {
		t.Fatal(err)
	}
	f.jobs.SetState("item-commit-mismatch-1", batch.StateSucceeded, "")

	obs := f.observe("item-commit-mismatch")
	if obs == nil {
		t.Fatal("expected non-nil observation")
	}
	if obs.Outcome != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE {
		t.Fatalf("expected semantic failure for commit mismatch, got %v", obs.Outcome)
	}
	if obs.Reason != "gate-commit-mismatch" {
		t.Fatalf("expected reason gate-commit-mismatch, got %q", obs.Reason)
	}
}

func TestObserve_QueueBoundExceededWhenJobStartedAfterQueueDeadline(t *testing.T) {
	// Arrange: The job waited in the queue longer than the allowed queue bound before starting.
	f := newFixture(t)
	f.admit("item-a")
	claim := f.claim()
	if claim == nil {
		t.Fatal("expected claim")
	}
	f.clock.advance(35 * time.Minute)
	f.jobs.SetState("item-a-1", batch.StateRunning, "")

	// Act
	obs := f.observe("item-a")

	// Assert
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_TIMEOUT || obs.Reason != "timeout: queue-bound" {
		t.Fatalf("expected timeout: queue-bound observation, got %+v", obs)
	}
	f.assertGlobals()
}

func settledDiagnosticTimeout(t *testing.T) (*fixture, *controller.Observation, *factoryv1.Attempt) {
	t.Helper()
	f := newFixture(t)
	f.admit("item-a")
	if f.claim() == nil {
		t.Fatal("expected claim")
	}
	f.jobs.SetState("item-a-1", batch.StateRunning, "")
	f.clock.advance(time.Hour)
	f.jobs.SetState("item-a-1", batch.StateFailed, "worker exceeded its time limit; diagnostic persistence failed")
	obs := f.observe("item-a")
	if obs == nil || !obs.JobDeleted {
		t.Fatal("expected worker deletion during settlement")
	}
	return f, obs, f.item("item-a").GetAttempts()[0]
}

func TestTimeoutWithDiagnosticFailureRetainsOutcomeAfterDeletion(t *testing.T) {
	_, obs, attempt := settledDiagnosticTimeout(t)
	if obs.Outcome != factoryv1.Attempt_OUTCOME_TIMEOUT || attempt.GetOutcome() != factoryv1.Attempt_OUTCOME_TIMEOUT {
		t.Fatalf("observation=%+v attempt=%+v", obs, attempt)
	}
}

func TestTimeoutWithDiagnosticFailureRetainsReasonAfterDeletion(t *testing.T) {
	_, obs, attempt := settledDiagnosticTimeout(t)
	want := "timeout: run-bound; diagnostic persistence failed"
	if obs.Reason != want || attempt.GetReason() != want {
		t.Fatalf("observation=%q attempt=%q", obs.Reason, attempt.GetReason())
	}
}

func TestTimeoutWithDiagnosticFailureRemovesWorker(t *testing.T) {
	f, _, _ := settledDiagnosticTimeout(t)
	_, err := f.jobs.Get(context.Background(), "item-a-1")
	if !errors.Is(err, batch.ErrNotFound) {
		t.Fatalf("worker error=%v", err)
	}
}

func TestFailureDiagnosticMarkerIsNotDuplicated(t *testing.T) {
	f := newFixture(t)
	f.admit("item-a")
	if f.claim() == nil {
		t.Fatal("expected claim")
	}
	f.jobs.SetState("item-a-1", batch.StateFailed, "container failed; diagnostic persistence failed")
	obs := f.observe("item-a")
	if obs == nil || strings.Count(obs.Reason, "diagnostic persistence failed") != 1 {
		t.Fatalf("observation=%+v", obs)
	}
}
