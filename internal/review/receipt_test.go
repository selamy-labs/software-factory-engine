package review_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

var (
	fixedNow = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	errBoom  = errors.New("boom")
)

// failingStore refuses every Put with an error that is not a precondition
// failure, which Record must surface as an error, not as ErrReceiptExists.
type failingStore struct{ store.Store }

func (failingStore) Put(context.Context, string, []byte, int64) (int64, error) { return 0, errBoom }

func sampleReceipt() *factoryv1.ReviewReceipt {
	m := manifest(
		blocker("R1-02", "C07", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go"),
		finding("R1-01", "C11", factoryv1.Severity_SEVERITY_NIT, factoryv1.FindingClass_FINDING_CLASS_STYLE, "z.go"),
		finding("R1-03", "C12", factoryv1.Severity_SEVERITY_SHOULD_FIX, factoryv1.FindingClass_FINDING_CLASS_MAINTAINABILITY, "docs/README.md"),
	)
	m.Findings[1].Line = 0
	m.Findings[2].Summary = "a | pipe\nand a newline"
	triaged := review.Triage(m.GetFindings(), nil, nil, 0, roundCap)
	ci := &factoryv1.CiResult{CheckRunId: 7, HeadSha: reviewedSHA, Conclusion: factoryv1.CiResult_CONCLUSION_SUCCESS}
	ref := &factoryv1.ObjectRef{Object: "items/it-001/attempts/4/manifest.json", Generation: 3, Sha256: rubricSHA}
	return review.BuildReceipt(m, triaged, ci, ref, "none", fixedNow)
}

func TestBuildReceiptCopiesTheManifestAndNamesTheRecord(t *testing.T) {
	// Arrange
	m := manifest(blocker("R1-01", "C07", factoryv1.FindingClass_FINDING_CLASS_SECURITY, "a.go"))
	triaged := review.Triage(m.GetFindings(), nil, nil, 0, roundCap)
	ci := &factoryv1.CiResult{CheckRunId: 7, HeadSha: reviewedSHA, Conclusion: factoryv1.CiResult_CONCLUSION_SUCCESS}
	ref := &factoryv1.ObjectRef{Object: "o", Generation: 3, Sha256: rubricSHA}
	// Act
	r := review.BuildReceipt(m, triaged, ci, ref, "openrouter", fixedNow)
	// Assert
	if r.GetName() != "items/it-001/reviewReceipts/4" {
		t.Fatalf("name = %q", r.GetName())
	}
	if r.GetEpoch() != epoch || r.GetReviewedSha() != reviewedSHA || r.GetBaseSha() != baseSHA || r.GetRound() != 1 {
		t.Fatalf("pin fields not copied: %v", r)
	}
	if r.GetVerdict() != factoryv1.Verdict_VERDICT_REVISE || r.GetRubricSha256() != rubricSHA || r.GetCriticRoute() != "openrouter" {
		t.Fatalf("verdict/rubric/route not copied: %v", r)
	}
	if len(r.GetFindings()) != 1 || !proto.Equal(r.GetCiResult(), ci) || !proto.Equal(r.GetManifest(), ref) {
		t.Fatalf("findings/ci/manifest not copied: %v", r)
	}
	if !r.GetCreateTime().AsTime().Equal(fixedNow) {
		t.Fatalf("create_time = %v", r.GetCreateTime().AsTime())
	}
}

func TestRecordIsCreateOnce(t *testing.T) {
	// Arrange
	ctx := context.Background()
	s := store.NewMemory()
	first := sampleReceipt()
	second := proto.Clone(first).(*factoryv1.ReviewReceipt)
	second.Verdict = factoryv1.Verdict_VERDICT_SHIP
	// Act
	errFirst := review.Record(ctx, s, first)
	errSecond := review.Record(ctx, s, second)
	loaded, errLoad := review.Load(ctx, s, item, epoch)
	// Assert
	if errFirst != nil {
		t.Fatalf("first Record: %v", errFirst)
	}
	if !errors.Is(errSecond, review.ErrReceiptExists) {
		t.Fatalf("second Record: want ErrReceiptExists, got %v", errSecond)
	}
	if errLoad != nil {
		t.Fatalf("Load: %v", errLoad)
	}
	if !proto.Equal(loaded, first) {
		t.Fatalf("stored receipt is not the first write: %v", loaded)
	}
}

func TestRecordSurfacesStoreErrorsAndMissingNames(t *testing.T) {
	// Arrange
	ctx := context.Background()
	unnamed := sampleReceipt()
	unnamed.Name = ""
	// Act
	errStore := review.Record(ctx, failingStore{store.NewMemory()}, sampleReceipt())
	errUnnamed := review.Record(ctx, store.NewMemory(), unnamed)
	// Assert
	if !errors.Is(errStore, errBoom) || errors.Is(errStore, review.ErrReceiptExists) {
		t.Fatalf("store error: got %v", errStore)
	}
	if errUnnamed == nil {
		t.Fatal("an unnamed receipt was recorded")
	}
}

func TestLoadAbsentAndCorrupt(t *testing.T) {
	// Arrange
	ctx := context.Background()
	s := store.NewMemory()
	if _, err := s.Put(ctx, review.ReceiptName(item, 9), []byte{0xff, 0xff, 0xff}, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	_, errAbsent := review.Load(ctx, s, item, epoch)
	_, errCorrupt := review.Load(ctx, s, item, 9)
	// Assert
	if !errors.Is(errAbsent, store.ErrNotFound) {
		t.Fatalf("absent: want ErrNotFound, got %v", errAbsent)
	}
	if errCorrupt == nil {
		t.Fatal("corrupt bytes decoded without error")
	}
}

// F24 / I13: a verdict changes the item only when the PR is open at
// reviewed_sha; a moved head or a closed PR records the receipt without a
// transition.
func TestApplyGuard(t *testing.T) {
	// Arrange
	cases := []struct {
		name string
		pr   review.PRState
		want bool
	}{
		{"open at reviewed head", review.PRState{Open: true, HeadSHA: reviewedSHA}, true},
		{"head moved", review.PRState{Open: true, HeadSHA: baseSHA}, false},
		{"closed at reviewed head", review.PRState{Open: false, HeadSHA: reviewedSHA}, false},
		{"empty head", review.PRState{Open: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			got := review.ApplyGuard(tc.pr, reviewedSHA)
			// Assert
			if got != tc.want {
				t.Fatalf("ApplyGuard = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestApplyGuardNeverMatchesAnEmptyReviewedSHA(t *testing.T) {
	// Arrange
	pr := review.PRState{Open: true, HeadSHA: ""}
	// Act
	got := review.ApplyGuard(pr, "")
	// Assert
	if got {
		t.Fatal("an empty reviewed_sha must not pass the guard")
	}
}

func TestDeferralLedgerRendersDeferredFindingsByID(t *testing.T) {
	// Arrange
	receipt := sampleReceipt()
	// Act
	got := review.DeferralLedger(receipt)
	// Assert
	want := "## Deferral ledger: `" + reviewedSHA + "` (round 1)\n\n" +
		"Findings the critic reported that no attempt addresses. Receipt `items/it-001/reviewReceipts/4`.\n\n" +
		"| ID | Criterion | Severity | Class | Location | Summary |\n" +
		"| --- | --- | --- | --- | --- | --- |\n" +
		"| R1-01 | C11 | NIT | STYLE | `z.go` | summary of R1-01 |\n" +
		"| R1-03 | C12 | SHOULD_FIX | MAINTAINABILITY | `docs/README.md:1` | a \\| pipe and a newline |\n"
	if got != want {
		t.Fatalf("ledger =\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(got, "R1-02") {
		t.Fatal("an accepted finding appeared in the ledger")
	}
}

func TestDeferralLedgerWithNothingDeferred(t *testing.T) {
	// Arrange
	receipt := review.BuildReceipt(manifest(), nil, nil, nil, "none", fixedNow)
	// Act
	got := review.DeferralLedger(receipt)
	// Assert
	want := "## Deferral ledger: `" + reviewedSHA + "` (round 1)\n\nNo findings were deferred.\n"
	if got != want {
		t.Fatalf("ledger = %q", got)
	}
}
