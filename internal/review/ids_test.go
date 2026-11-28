package review_test

import (
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/review"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func triaged(f *factoryv1.Finding, d factoryv1.Disposition) *factoryv1.TriagedFinding {
	return &factoryv1.TriagedFinding{Finding: f, Fingerprint: review.Fingerprint(f), Disposition: d}
}

func TestEarlierFindingsListEachFindingOnceWhereItWasReported(t *testing.T) {
	// Arrange: round 1 reported R1-01 and R1-02; round 2 (listed first)
	// reported R2-01 and carries R1-01 as RESOLVED.
	r1a := blocker("R1-01", "C03", factoryv1.FindingClass_FINDING_CLASS_CORRECTNESS, "a.go")
	r1a.MinimalFix = "test it"
	r1b := finding("R1-02", "C11", factoryv1.Severity_SEVERITY_NIT, factoryv1.FindingClass_FINDING_CLASS_STYLE, "b.go")
	r2a := blocker("R2-01", "C09", factoryv1.FindingClass_FINDING_CLASS_CRASH, "c.go")
	round1 := &factoryv1.ReviewReceipt{Epoch: 2, Round: 1, Findings: []*factoryv1.TriagedFinding{
		triaged(r1a, factoryv1.Disposition_DISPOSITION_ACCEPT), triaged(r1b, factoryv1.Disposition_DISPOSITION_DEFER),
	}}
	round2 := &factoryv1.ReviewReceipt{Epoch: 4, Round: 2, Findings: []*factoryv1.TriagedFinding{
		triaged(r2a, factoryv1.Disposition_DISPOSITION_ACCEPT), triaged(r1a, factoryv1.Disposition_DISPOSITION_RESOLVED),
	}}

	// Act
	got := review.EarlierFindings([]*factoryv1.ReviewReceipt{round2, round1})
	ids := review.FindingIDs([]*factoryv1.ReviewReceipt{round2, round1})

	// Assert
	if len(got) != 3 || got[0].ID != "R1-01" || got[1].ID != "R1-02" || got[2].ID != "R2-01" {
		t.Fatalf("earlier findings %+v", got)
	}
	want := review.EarlierFinding{
		ID: "R1-01", Round: 1, Fingerprint: review.Fingerprint(r1a), Criterion: "C03",
		Severity: "SEVERITY_BLOCKER", FindingClass: "FINDING_CLASS_CORRECTNESS",
		Path: "a.go", Line: 1, Summary: "summary of R1-01", MinimalFix: "test it",
	}
	if got[0] != want || got[2].Round != 2 {
		t.Fatalf("first %+v, want %+v; third %+v", got[0], want, got[2])
	}
	if len(ids) != 3 || !ids["R1-01"] || !ids["R1-02"] || !ids["R2-01"] {
		t.Fatalf("ids %v", ids)
	}
}

func TestEarlierFindingsRoundTripAndCarryNoDisposition(t *testing.T) {
	// Arrange
	f := blocker("R1-01", "C04", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go")
	f.Summary = `quote "<this>" & that`
	receipt := &factoryv1.ReviewReceipt{Epoch: 2, Round: 1, Findings: []*factoryv1.TriagedFinding{
		triaged(f, factoryv1.Disposition_DISPOSITION_CLOSED_DECLINED),
	}}

	// Act
	data, err := review.RenderEarlierFindings(review.EarlierFindings([]*factoryv1.ReviewReceipt{receipt}))
	if err != nil {
		t.Fatal(err)
	}
	back, err := review.ParseEarlierFindings(data)

	// Assert
	if err != nil || len(back) != 1 || back[0].Summary != f.Summary {
		t.Fatalf("round trip %s: %+v %v", data, back, err)
	}
	if strings.Contains(string(data), "DISPOSITION") || !strings.Contains(string(data), "<this>") {
		t.Fatalf("rendered %s", data)
	}
}

func TestEarlierFindingsEdgeCases(t *testing.T) {
	// Arrange / Act
	empty, err := review.RenderEarlierFindings(nil)
	none, noneErr := review.ParseEarlierFindings(nil)
	_, badErr := review.ParseEarlierFindings([]byte("{"))

	// Assert
	if err != nil || strings.TrimSpace(string(empty)) != "[]" {
		t.Fatalf("empty render %q %v", empty, err)
	}
	if noneErr != nil || none != nil {
		t.Fatalf("empty parse %v %v", none, noneErr)
	}
	if badErr == nil {
		t.Fatal("malformed earlier findings parsed")
	}
}

func TestNextFindingNumberContinuesTheRound(t *testing.T) {
	// Arrange
	earlier := []review.EarlierFinding{{ID: "R1-01"}, {ID: "R1-07"}, {ID: "R2-03"}, {ID: "R10-09"}, {ID: "R2-xx"}}
	cases := map[int32]int{1: 8, 2: 4, 3: 1, 10: 10}
	for round, want := range cases {
		// Act
		got := review.NextFindingNumber(round, earlier)
		// Assert
		if got != want {
			t.Fatalf("round %d: next %d, want %d", round, got, want)
		}
	}
	if id := review.FindingID(2, 4); id != "R2-04" {
		t.Fatalf("FindingID = %q", id)
	}
}
