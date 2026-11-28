package review_test

import (
	"errors"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/review"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const (
	item        = "items/it-001"
	epoch       = int64(4)
	reviewedSHA = "0123456789abcdef0123456789abcdef01234567"
	baseSHA     = "fedcba9876543210fedcba9876543210fedcba98"
)

// rubricBytes mirrors the rows of specs/002-single-worker-batch-pilot/
// rubric.md; the prose around the table is there to prove it is ignored.
var rubricBytes = []byte(`# Review rubric

Prose that mentions C00 is not a row.

| ID | Criterion | Default class |
| --- | --- | --- |
| C01 | Every path in the diff is inside the issue's declared Scope | ` + "`ACCEPTANCE`" + ` |
| C02 | Every item of the checklist is satisfied by the diff | ` + "`ACCEPTANCE`" + ` |
| C03 | No behaviour is changed without a test | ` + "`CORRECTNESS`" + ` |
| C04 | No suppression was added | ` + "`SECURITY`" + ` |
| C05 | No placeholder | ` + "`MAINTAINABILITY`" + ` |
| C06 | No premature abstraction | ` + "`MAINTAINABILITY`" + ` |
| C07 | No secret in the diff | ` + "`SECURITY`" + ` |
| C08 | No input reaches a shell unvalidated | ` + "`SECURITY`" + ` |
| C09 | Errors are handled or returned | ` + "`CRASH`" + ` |
| C10 | Data written is read back by a test | ` + "`DATA_CORRUPTION`" + ` |
| C11 | Commit carries the trailers | ` + "`STYLE`" + ` |
| C12 | Documentation is updated in the same diff | ` + "`MAINTAINABILITY`" + ` |
`)

var rubricSHA = review.SHA256Hex(rubricBytes)

func request() review.ManifestRequest {
	return review.ManifestRequest{
		Item: item, Epoch: epoch, Round: 1, ReviewedSHA: reviewedSHA, BaseSHA: baseSHA,
		RubricSHA256: rubricSHA, Rubric: rubricBytes,
	}
}

func finding(id, criterion string, sev factoryv1.Severity, class factoryv1.FindingClass, path string) *factoryv1.Finding {
	return &factoryv1.Finding{
		Id: id, Criterion: criterion, Severity: sev, FindingClass: class,
		Path: path, Line: 1, Summary: "summary of " + id,
	}
}

func blocker(id, criterion string, class factoryv1.FindingClass, path string) *factoryv1.Finding {
	return finding(id, criterion, factoryv1.Severity_SEVERITY_BLOCKER, class, path)
}

// manifest builds a manifest whose verdict agrees with its findings.
func manifest(findings ...*factoryv1.Finding) *factoryv1.ReviewManifest {
	verdict := factoryv1.Verdict_VERDICT_SHIP
	if review.BlockerCount(findings) > 0 {
		verdict = factoryv1.Verdict_VERDICT_REVISE
	}
	return &factoryv1.ReviewManifest{
		Item: item, Epoch: epoch, ReviewedSha: reviewedSHA, BaseSha: baseSHA,
		Round: 1, RubricSha256: rubricSHA, Verdict: verdict, Findings: findings,
	}
}

func TestValidateManifestAcceptsConsistentManifests(t *testing.T) {
	// Arrange
	cases := map[string]*factoryv1.ReviewManifest{
		"ship with no findings": manifest(),
		"ship with deferrable findings": manifest(
			finding("R1-01", "C11", factoryv1.Severity_SEVERITY_NIT, factoryv1.FindingClass_FINDING_CLASS_STYLE, "a.go"),
		),
		"revise with one blocker": manifest(
			blocker("R1-01", "C04", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go"),
		),
	}
	for name, m := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			err := review.ValidateManifest(m, request())
			// Assert
			if err != nil {
				t.Fatalf("ValidateManifest: %v", err)
			}
		})
	}
}

// F25: each manifest variant is rejected with its reason and no receipt is
// ever built from it.
func TestValidateManifestRejectsF25Variants(t *testing.T) {
	// Arrange
	badDigest := review.SHA256Hex([]byte("other rubric"))
	cases := []struct {
		name   string
		mutate func(m *factoryv1.ReviewManifest)
		want   review.Reason
	}{
		{"missing item", func(m *factoryv1.ReviewManifest) { m.Item = "" }, review.ReasonItemMissing},
		{"other item", func(m *factoryv1.ReviewManifest) { m.Item = "items/other" }, review.ReasonItemMismatch},
		{"older epoch", func(m *factoryv1.ReviewManifest) { m.Epoch = epoch - 1 }, review.ReasonEpochMismatch},
		{"round zero", func(m *factoryv1.ReviewManifest) { m.Round = 0 }, review.ReasonRoundInvalid},
		{"round differs from the request", func(m *factoryv1.ReviewManifest) { m.Round = 2 }, review.ReasonRoundMismatch},
		{"finding id of another round", func(m *factoryv1.ReviewManifest) { m.Findings[0].Id = "R2-01" }, review.ReasonFindingRound},
		{"finding id of round 10", func(m *factoryv1.ReviewManifest) { m.Findings[0].Id = "R10-01" }, review.ReasonFindingRound},
		{"duplicate finding id", func(m *factoryv1.ReviewManifest) {
			m.Findings = append(m.Findings, blocker("R1-01", "C09", factoryv1.FindingClass_FINDING_CLASS_CRASH, "b.go"))
		}, review.ReasonFindingDuplicate},
		{"rubric digest upper-case", func(m *factoryv1.ReviewManifest) { m.RubricSha256 = "ABC" }, review.ReasonRubricPattern},
		{"verdict unspecified", func(m *factoryv1.ReviewManifest) { m.Verdict = factoryv1.Verdict_VERDICT_UNSPECIFIED }, review.ReasonVerdictInvalid},
		{"verdict out of range", func(m *factoryv1.ReviewManifest) { m.Verdict = factoryv1.Verdict(9) }, review.ReasonVerdictInvalid},
		{"finding id pattern", func(m *factoryv1.ReviewManifest) { m.Findings[0].Id = "R1-1" }, review.ReasonFindingInvalid},
		{"finding criterion pattern", func(m *factoryv1.ReviewManifest) { m.Findings[0].Criterion = "C1" }, review.ReasonFindingInvalid},
		{"finding severity unspecified", func(m *factoryv1.ReviewManifest) { m.Findings[0].Severity = 0 }, review.ReasonFindingInvalid},
		{"finding severity out of range", func(m *factoryv1.ReviewManifest) { m.Findings[0].Severity = 9 }, review.ReasonFindingInvalid},
		{"finding class unspecified", func(m *factoryv1.ReviewManifest) { m.Findings[0].FindingClass = 0 }, review.ReasonFindingInvalid},
		{"finding class out of range", func(m *factoryv1.ReviewManifest) { m.Findings[0].FindingClass = 99 }, review.ReasonFindingInvalid},
		{"finding path empty", func(m *factoryv1.ReviewManifest) { m.Findings[0].Path = "" }, review.ReasonFindingInvalid},
		{"finding line negative", func(m *factoryv1.ReviewManifest) { m.Findings[0].Line = -1 }, review.ReasonFindingInvalid},
		{"finding summary empty", func(m *factoryv1.ReviewManifest) { m.Findings[0].Summary = "" }, review.ReasonFindingInvalid},
		{"wrong reviewed_sha", func(m *factoryv1.ReviewManifest) { m.ReviewedSha = baseSHA }, review.ReasonReviewedSHA},
		{"wrong base_sha", func(m *factoryv1.ReviewManifest) { m.BaseSha = reviewedSHA }, review.ReasonBaseSHA},
		{"wrong rubric digest", func(m *factoryv1.ReviewManifest) { m.RubricSha256 = badDigest }, review.ReasonRubricDigest},
		{"ship with a blocker", func(m *factoryv1.ReviewManifest) { m.Verdict = factoryv1.Verdict_VERDICT_SHIP }, review.ReasonVerdictBlockers},
		{"revise with no blocker", func(m *factoryv1.ReviewManifest) {
			m.Findings[0].Severity = factoryv1.Severity_SEVERITY_NIT
		}, review.ReasonVerdictBlockers},
		{"unknown criterion", func(m *factoryv1.ReviewManifest) { m.Findings[0].Criterion = "C99" }, review.ReasonCriterionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := manifest(blocker("R1-01", "C04", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go"))
			tc.mutate(m)
			// Act
			err := review.ValidateManifest(m, request())
			// Assert
			var rej *review.RejectError
			if !errors.As(err, &rej) {
				t.Fatalf("want *RejectError, got %v", err)
			}
			if rej.Reason != tc.want {
				t.Fatalf("reason = %q, want %q (%v)", rej.Reason, tc.want, err)
			}
			if !errors.Is(err, review.ErrRejected) {
				t.Fatalf("errors.Is(ErrRejected) false for %v", err)
			}
		})
	}
}

// TestScenarioAEarlierDeclineNeverClosesALaterCriticalFinding: round 1's
// R1-01 (SECURITY) is declined by ID; in round 2 the critic reports a
// genuine CRASH. Under round 1's ID the manifest is rejected (wrong round,
// or reuse when the round is reviewed again), so `id:R1-01` cannot reach
// it; under its own round-2 ID it is ACCEPT despite the decline.
func TestScenarioAEarlierDeclineNeverClosesALaterCriticalFinding(t *testing.T) {
	// Arrange
	security := blocker("R1-01", "C04", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go")
	round1 := &factoryv1.ReviewReceipt{Epoch: 2, Round: 1, Findings: []*factoryv1.TriagedFinding{
		{Finding: security, Fingerprint: review.Fingerprint(security), Disposition: factoryv1.Disposition_DISPOSITION_ACCEPT},
	}}
	declined := map[string]bool{review.DeclineKeyID("R1-01"): true}
	earlier := review.FindingIDs([]*factoryv1.ReviewReceipt{round1})
	crash := func(id string) *factoryv1.Finding {
		return blocker(id, "C09", factoryv1.FindingClass_FINDING_CLASS_CRASH, "b.go")
	}
	cases := []struct {
		name  string
		round int32
		id    string
		want  review.Reason
	}{
		{"round 2 under round 1's ID", 2, "R1-01", review.ReasonFindingRound},
		{"round 1 reviewed again reusing the ID", 1, "R1-01", review.ReasonFindingReused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := manifest(crash(tc.id))
			m.Round = tc.round
			req := request()
			req.Round, req.EarlierIDs = tc.round, earlier
			// Act
			err := review.ValidateManifest(m, req)
			// Assert
			var rej *review.RejectError
			if !errors.As(err, &rej) || rej.Reason != tc.want {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}

	// Act: the same CRASH under its round-2 ID.
	m := manifest(crash("R2-01"))
	m.Round = 2
	req := request()
	req.Round, req.EarlierIDs = 2, earlier
	err := review.ValidateManifest(m, req)
	triaged := review.Triage(m.GetFindings(), round1, declined, 1, 2)

	// Assert
	if err != nil {
		t.Fatalf("round-2 manifest rejected: %v", err)
	}
	if triaged[0].GetDisposition() != factoryv1.Disposition_DISPOSITION_ACCEPT {
		t.Fatalf("round-2 CRASH is %s after a decline of R1-01", triaged[0].GetDisposition())
	}
}

func TestValidateManifestRejectsNilManifest(t *testing.T) {
	// Arrange
	req := request()
	// Act
	err := review.ValidateManifest(nil, req)
	// Assert
	if !errors.Is(err, review.ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
}

func TestRejectErrorMessagesNameTheReason(t *testing.T) {
	// Arrange
	bare := &review.RejectError{Reason: review.ReasonRoundInvalid}
	detailed := &review.RejectError{Reason: review.ReasonReviewedSHA, Detail: "abc"}
	// Act
	bareMsg, detailedMsg := bare.Error(), detailed.Error()
	// Assert
	if bareMsg != "review: manifest rejected: round is below 1" {
		t.Fatalf("bare = %q", bareMsg)
	}
	if detailedMsg != "review: manifest rejected: reviewed_sha differs from the job request (abc)" {
		t.Fatalf("detailed = %q", detailedMsg)
	}
}

func TestValidateManifestRefusesMalformedRequests(t *testing.T) {
	// Arrange
	cases := map[string]func(r *review.ManifestRequest){
		"empty item":          func(r *review.ManifestRequest) { r.Item = "" },
		"epoch zero":          func(r *review.ManifestRequest) { r.Epoch = 0 },
		"round zero":          func(r *review.ManifestRequest) { r.Round = 0 },
		"empty reviewed sha":  func(r *review.ManifestRequest) { r.ReviewedSHA = "" },
		"empty base sha":      func(r *review.ManifestRequest) { r.BaseSHA = "" },
		"rubric digest drift": func(r *review.ManifestRequest) { r.Rubric = append([]byte("x"), r.Rubric...) },
		"rubric without rows": func(r *review.ManifestRequest) {
			r.Rubric = []byte("# empty\n")
			r.RubricSHA256 = review.SHA256Hex(r.Rubric)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := request()
			mutate(&req)
			// Act
			err := review.ValidateManifest(manifest(), req)
			// Assert
			if !errors.Is(err, review.ErrInvalidRequest) {
				t.Fatalf("want ErrInvalidRequest, got %v", err)
			}
			if errors.Is(err, review.ErrRejected) {
				t.Fatalf("a malformed request must not read as a critic rejection: %v", err)
			}
		})
	}
}

func TestParseRubricReadsTheTable(t *testing.T) {
	// Arrange
	data := rubricBytes
	// Act
	r, err := review.ParseRubric(data)
	// Assert
	if err != nil {
		t.Fatalf("ParseRubric: %v", err)
	}
	if len(r.Order) != 12 || r.Order[0] != "C01" || r.Order[11] != "C12" {
		t.Fatalf("order = %v", r.Order)
	}
	if got := r.Criteria["C09"].DefaultClass; got != factoryv1.FindingClass_FINDING_CLASS_CRASH {
		t.Fatalf("C09 default class = %v", got)
	}
	if got := r.Criteria["C01"].Text; got != "Every path in the diff is inside the issue's declared Scope" {
		t.Fatalf("C01 text = %q", got)
	}
	if _, ok := r.Criteria["C00"]; ok {
		t.Fatal("prose line parsed as a criterion")
	}
}

func TestParseRubricRejectsEmptyAndDuplicateTables(t *testing.T) {
	// Arrange
	cases := map[string]struct {
		data []byte
		want error
	}{
		"no rows":     {[]byte("| ID | Criterion |\n| --- | --- |\n"), review.ErrRubricEmpty},
		"two-cell ok": {[]byte("| C01 | text |\n| C01 | again |\n"), review.ErrRubricDuplicate},
		"one cell":    {[]byte("| C01 |\n"), review.ErrRubricEmpty},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			_, err := review.ParseRubric(tc.data)
			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
}

func TestParseRubricUnknownDefaultClassIsUnspecified(t *testing.T) {
	// Arrange
	data := []byte("| C01 | text | `WHATEVER` |\n| C02 | text |\n")
	// Act
	r, err := review.ParseRubric(data)
	// Assert
	if err != nil {
		t.Fatalf("ParseRubric: %v", err)
	}
	for _, id := range []string{"C01", "C02"} {
		if got := r.Criteria[id].DefaultClass; got != factoryv1.FindingClass_FINDING_CLASS_UNSPECIFIED {
			t.Fatalf("%s default class = %v", id, got)
		}
	}
}

// genFinding draws a schema-valid finding whose criterion is in the rubric.
func genFinding(rt *rapid.T, round int, index int) *factoryv1.Finding {
	criteria := []string{"C01", "C02", "C03", "C04", "C05", "C06", "C07", "C08", "C09", "C10", "C11", "C12"}
	return &factoryv1.Finding{
		Id:           rapid.Just(fmtID(round, index)).Draw(rt, "id"),
		Criterion:    rapid.SampledFrom(criteria).Draw(rt, "criterion"),
		Severity:     factoryv1.Severity(rapid.Int32Range(1, 3).Draw(rt, "severity")),
		FindingClass: factoryv1.FindingClass(rapid.Int32Range(1, 7).Draw(rt, "class")),
		Path:         rapid.SampledFrom([]string{"a.go", "b.go", "docs/README.md", "deep/dir/c.go"}).Draw(rt, "path"),
		Line:         rapid.Int32Range(0, 500).Draw(rt, "line"),
		Summary:      rapid.StringMatching(`[a-zA-Z |]{1,40}`).Draw(rt, "summary"),
		MinimalFix:   rapid.String().Draw(rt, "fix"),
	}
}

func fmtID(round, index int) string { return fmt.Sprintf("R%d-%02d", round, index) }

func genFindings(rt *rapid.T, round int) []*factoryv1.Finding {
	n := rapid.IntRange(0, 8).Draw(rt, "n")
	out := make([]*factoryv1.Finding, 0, n)
	for i := range n {
		out = append(out, genFinding(rt, round, i+1))
	}
	return out
}

// Property: a manifest whose verdict matches its blocker count and whose
// findings are schema-valid is accepted, whatever its findings; flipping the
// verdict rejects it.
func TestPropertyConsistentManifestsValidate(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		m := manifest(genFindings(rt, 1)...)
		flipped := proto.Clone(m).(*factoryv1.ReviewManifest)
		flipped.Verdict = factoryv1.Verdict(3 - int32(m.GetVerdict()))
		// Act
		errOK := review.ValidateManifest(m, request())
		errFlipped := review.ValidateManifest(flipped, request())
		// Assert
		if errOK != nil {
			t.Fatalf("consistent manifest rejected: %v", errOK)
		}
		var rej *review.RejectError
		if !errors.As(errFlipped, &rej) || rej.Reason != review.ReasonVerdictBlockers {
			t.Fatalf("flipped verdict: got %v", errFlipped)
		}
	})
}
