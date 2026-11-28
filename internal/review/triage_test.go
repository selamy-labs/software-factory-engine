package review_test

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const roundCap = int32(2)

var (
	accept   = factoryv1.Disposition_DISPOSITION_ACCEPT
	deferred = factoryv1.Disposition_DISPOSITION_DEFER
	closed   = factoryv1.Disposition_DISPOSITION_CLOSED_DECLINED
	resolved = factoryv1.Disposition_DISPOSITION_RESOLVED
)

func dispositions(triaged []*factoryv1.TriagedFinding) map[string]factoryv1.Disposition {
	out := map[string]factoryv1.Disposition{}
	for _, t := range triaged {
		out[t.GetFinding().GetId()] = t.GetDisposition()
	}
	return out
}

func receiptOf(triaged ...*factoryv1.TriagedFinding) *factoryv1.ReviewReceipt {
	return &factoryv1.ReviewReceipt{Name: review.ReceiptName(item, epoch), Findings: triaged}
}

func TestFingerprintIgnoresWordingAndLine(t *testing.T) {
	// Arrange
	a := finding("R1-01", "C04", factoryv1.Severity_SEVERITY_BLOCKER, factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go")
	b := finding("R2-07", "C04", factoryv1.Severity_SEVERITY_NIT, factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go")
	b.Line, b.Summary, b.MinimalFix = 99, "worded differently", "do the thing"
	// Act
	fa, fb := review.Fingerprint(a), review.Fingerprint(b)
	// Assert
	if fa != fb {
		t.Fatalf("fingerprints differ: %s vs %s", fa, fb)
	}
	want := review.SHA256Hex([]byte("C04\x00FINDING_CLASS_SECURITY\x00a.go"))
	if fa != want {
		t.Fatalf("fingerprint = %s, want %s", fa, want)
	}
}

// F28, rounds 1 and 2: blockers are accepted before the cap; nits and
// should-fixes are deferred.
func TestTriageBeforeCapAcceptsBlockersAndDefersTheRest(t *testing.T) {
	// Arrange
	findings := []*factoryv1.Finding{
		blocker("R1-01", "C03", factoryv1.FindingClass_FINDING_CLASS_CORRECTNESS, "a.go"),
		blocker("R1-02", "C11", factoryv1.FindingClass_FINDING_CLASS_STYLE, "b.go"),
		finding("R1-03", "C12", factoryv1.Severity_SEVERITY_SHOULD_FIX, factoryv1.FindingClass_FINDING_CLASS_MAINTAINABILITY, "c.go"),
		finding("R1-04", "C11", factoryv1.Severity_SEVERITY_NIT, factoryv1.FindingClass_FINDING_CLASS_STYLE, "d.go"),
	}
	for _, rounds := range []int32{0, 1} {
		// Act
		got := dispositions(review.Triage(findings, nil, nil, rounds, roundCap))
		// Assert
		want := map[string]factoryv1.Disposition{"R1-01": accept, "R1-02": accept, "R1-03": deferred, "R1-04": deferred}
		for id, d := range want {
			if got[id] != d {
				t.Fatalf("rounds=%d %s = %v, want %v", rounds, id, got[id], d)
			}
		}
	}
}

// F28, at the cap: a STYLE blocker is deferred and a SECURITY blocker is
// still accepted.
func TestTriageAtCapDefersNonCriticalBlockersOnly(t *testing.T) {
	// Arrange
	findings := []*factoryv1.Finding{
		blocker("R3-01", "C11", factoryv1.FindingClass_FINDING_CLASS_STYLE, "a.go"),
		blocker("R3-02", "C07", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "b.go"),
		blocker("R3-03", "C09", factoryv1.FindingClass_FINDING_CLASS_CRASH, "c.go"),
		blocker("R3-04", "C10", factoryv1.FindingClass_FINDING_CLASS_DATA_CORRUPTION, "d.go"),
		blocker("R3-05", "C01", factoryv1.FindingClass_FINDING_CLASS_ACCEPTANCE, "e.go"),
		blocker("R3-06", "C03", factoryv1.FindingClass_FINDING_CLASS_CORRECTNESS, "f.go"),
	}
	// Act
	got := dispositions(review.Triage(findings, nil, nil, roundCap, roundCap))
	// Assert
	want := map[string]factoryv1.Disposition{
		"R3-01": deferred, "R3-02": accept, "R3-03": accept, "R3-04": accept, "R3-05": accept, "R3-06": deferred,
	}
	for id, d := range want {
		if got[id] != d {
			t.Fatalf("%s = %v, want %v", id, got[id], d)
		}
	}
}

// F28: a declined fingerprint closes a re-raised non-critical finding; a
// critical finding on the same fingerprint is not auto-closed and needs
// its own ID decline.
func TestTriageDeclinesCloseNonCriticalFingerprintsOnly(t *testing.T) {
	// Arrange
	style := blocker("R2-01", "C11", factoryv1.FindingClass_FINDING_CLASS_STYLE, "a.go")
	security := blocker("R2-02", "C07", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go")
	securityByID := blocker("R2-03", "C07", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "b.go")
	declined := map[string]bool{
		review.Fingerprint(style):                 true,
		review.Fingerprint(security):              true,
		review.DeclineKeyID(securityByID.GetId()): true,
	}
	// Act
	got := dispositions(review.Triage([]*factoryv1.Finding{style, security, securityByID}, nil, declined, 1, roundCap))
	// Assert
	if got["R2-01"] != closed {
		t.Fatalf("declined STYLE = %v, want CLOSED_DECLINED", got["R2-01"])
	}
	if got["R2-02"] != accept {
		t.Fatalf("SECURITY on a declined fingerprint = %v, want ACCEPT", got["R2-02"])
	}
	if got["R2-03"] != closed {
		t.Fatalf("SECURITY declined by ID = %v, want CLOSED_DECLINED", got["R2-03"])
	}
}

func TestTriageResolvesPreviousAcceptFindingsNoLongerReported(t *testing.T) {
	// Arrange
	fixed := blocker("R1-01", "C03", factoryv1.FindingClass_FINDING_CLASS_CORRECTNESS, "a.go")
	still := blocker("R1-02", "C09", factoryv1.FindingClass_FINDING_CLASS_CRASH, "b.go")
	wasDeferred := finding("R1-03", "C11", factoryv1.Severity_SEVERITY_NIT, factoryv1.FindingClass_FINDING_CLASS_STYLE, "c.go")
	fixedThenDeclined := blocker("R1-04", "C12", factoryv1.FindingClass_FINDING_CLASS_MAINTAINABILITY, "d.go")
	prev := receiptOf(review.Triage([]*factoryv1.Finding{fixed, still, wasDeferred, fixedThenDeclined}, nil, nil, 0, roundCap)...)
	reRaised := blocker("R2-01", "C09", factoryv1.FindingClass_FINDING_CLASS_CRASH, "b.go")
	reRaised.Line = 40
	declined := map[string]bool{review.Fingerprint(fixedThenDeclined): true}
	// Act
	triaged := review.Triage([]*factoryv1.Finding{reRaised}, prev, declined, 1, roundCap)
	got := dispositions(triaged)
	// Assert
	if len(triaged) != 3 {
		t.Fatalf("len = %d, want 3 (one current, two from the previous receipt)", len(triaged))
	}
	if got["R2-01"] != accept || got["R1-01"] != resolved || got["R1-04"] != closed {
		t.Fatalf("dispositions = %v", got)
	}
	if _, present := got["R1-03"]; present {
		t.Fatal("a previously deferred finding must not be resolved")
	}
	if _, present := got["R1-02"]; present {
		t.Fatal("a still-reported finding must not appear twice")
	}
	if !proto.Equal(triaged[1].GetFinding(), fixed) {
		t.Fatalf("resolved entry must copy the previous finding, got %v", triaged[1].GetFinding())
	}
}

// F28: declining every remaining accept finding leaves zero, which is a
// clean receipt (REMEDIATING → READY without a work attempt).
func TestRemainingAcceptAndOutcome(t *testing.T) {
	// Arrange
	style := blocker("R1-01", "C11", factoryv1.FindingClass_FINDING_CLASS_STYLE, "a.go")
	security := blocker("R1-02", "C07", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "b.go")
	nit := finding("R1-03", "C11", factoryv1.Severity_SEVERITY_NIT, factoryv1.FindingClass_FINDING_CLASS_STYLE, "c.go")
	receipt := receiptOf(review.Triage([]*factoryv1.Finding{style, security, nit}, nil, nil, 0, roundCap)...)
	cases := []struct {
		name     string
		declined map[string]bool
		wantIDs  int
		want     protocol.Event
	}{
		{"nothing declined", nil, 2, protocol.EventReceiptAccept},
		{"style by fingerprint", map[string]bool{review.Fingerprint(style): true}, 1, protocol.EventReceiptAccept},
		{"security by fingerprint only", map[string]bool{review.Fingerprint(style): true, review.Fingerprint(security): true}, 1, protocol.EventReceiptAccept},
		{"security by id", map[string]bool{review.Fingerprint(style): true, review.DeclineKeyID("R1-02"): true}, 0, protocol.EventReceiptClean},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			remaining := review.RemainingAccept(receipt, tc.declined)
			event := review.Outcome(len(remaining), false)
			// Assert
			if len(remaining) != tc.wantIDs {
				t.Fatalf("remaining = %d, want %d", len(remaining), tc.wantIDs)
			}
			if event != tc.want {
				t.Fatalf("outcome = %v, want %v", event, tc.want)
			}
		})
	}
}

func TestOutcomeCapsExhausted(t *testing.T) {
	// Arrange
	cases := []struct {
		remaining int
		exhausted bool
		want      protocol.Event
	}{
		{0, true, protocol.EventReceiptClean},
		{1, true, protocol.EventCapReached},
		{1, false, protocol.EventReceiptAccept},
	}
	for _, tc := range cases {
		// Act
		got := review.Outcome(tc.remaining, tc.exhausted)
		// Assert
		if got != tc.want {
			t.Fatalf("Outcome(%d, %v) = %v, want %v", tc.remaining, tc.exhausted, got, tc.want)
		}
	}
}

func TestCriticalClasses(t *testing.T) {
	// Arrange
	want := map[factoryv1.FindingClass]bool{
		factoryv1.FindingClass_FINDING_CLASS_CRASH:           true,
		factoryv1.FindingClass_FINDING_CLASS_SECURITY:        true,
		factoryv1.FindingClass_FINDING_CLASS_DATA_CORRUPTION: true,
		factoryv1.FindingClass_FINDING_CLASS_ACCEPTANCE:      true,
		factoryv1.FindingClass_FINDING_CLASS_CORRECTNESS:     false,
		factoryv1.FindingClass_FINDING_CLASS_MAINTAINABILITY: false,
		factoryv1.FindingClass_FINDING_CLASS_STYLE:           false,
		factoryv1.FindingClass_FINDING_CLASS_UNSPECIFIED:     false,
	}
	for class, critical := range want {
		// Act
		got := review.Critical(class)
		// Assert
		if got != critical {
			t.Fatalf("Critical(%v) = %v, want %v", class, got, critical)
		}
	}
}

// Property: the fingerprint depends on exactly (criterion, class, path).
// Changing any of them changes it; changing anything else never does.
func TestPropertyFingerprintIsInjectiveOverCriterionClassPath(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		a := genFinding(rt, 1, 1)
		reworded := proto.Clone(a).(*factoryv1.Finding)
		reworded.Id = fmtID(2, rapid.IntRange(1, 99).Draw(rt, "idx"))
		reworded.Summary = rapid.String().Draw(rt, "summary2")
		reworded.Line = rapid.Int32Range(0, 500).Draw(rt, "line2")
		reworded.Severity = factoryv1.Severity(rapid.Int32Range(1, 3).Draw(rt, "severity2"))
		reworded.MinimalFix = rapid.String().Draw(rt, "fix2")
		b := genFinding(rt, 1, 2)
		sameKey := a.GetCriterion() == b.GetCriterion() && a.GetFindingClass() == b.GetFindingClass() && a.GetPath() == b.GetPath()
		// Act
		fa, fr, fb := review.Fingerprint(a), review.Fingerprint(reworded), review.Fingerprint(b)
		// Assert
		if fa != fr {
			t.Fatalf("wording changed the fingerprint: %s vs %s", fa, fr)
		}
		if (fa == fb) != sameKey {
			t.Fatalf("fingerprint equality %v but key equality %v", fa == fb, sameKey)
		}
	})
}

// Property: triage is deterministic and total. Every finding gets exactly
// one disposition, the same on a second run, and the only dispositions are
// the four the proto defines.
func TestPropertyTriageIsDeterministicAndTotal(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		prevFindings := genFindings(rt, 1)
		prev := receiptOf(review.Triage(prevFindings, nil, nil, 0, roundCap)...)
		if rapid.Bool().Draw(rt, "round1") {
			prev = nil
		}
		findings := genFindings(rt, 2)
		declined := map[string]bool{}
		for _, f := range append(append([]*factoryv1.Finding{}, prevFindings...), findings...) {
			if rapid.Bool().Draw(rt, "declineFP") {
				declined[review.Fingerprint(f)] = true
			}
			if rapid.Bool().Draw(rt, "declineID") {
				declined[review.DeclineKeyID(f.GetId())] = true
			}
		}
		rounds := rapid.Int32Range(0, 4).Draw(rt, "rounds")
		// Act
		first := review.Triage(findings, prev, declined, rounds, roundCap)
		second := review.Triage(findings, prev, declined, rounds, roundCap)
		// Assert
		if len(first) < len(findings) {
			t.Fatalf("%d findings but %d triaged", len(findings), len(first))
		}
		for i, tf := range first {
			if tf.GetDisposition() == factoryv1.Disposition_DISPOSITION_UNSPECIFIED {
				t.Fatalf("entry %d has no disposition", i)
			}
			if !proto.Equal(tf, second[i]) {
				t.Fatalf("entry %d differs between runs", i)
			}
			if i < len(findings) && tf.GetFinding() != findings[i] {
				t.Fatalf("entry %d is not findings[%d]", i, i)
			}
		}
		for _, tf := range first[len(findings):] {
			if d := tf.GetDisposition(); d != resolved && d != closed {
				t.Fatalf("appended entry %s has disposition %v", tf.GetFinding().GetId(), d)
			}
		}
	})
}
