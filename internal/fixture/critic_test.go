package fixture_test

import (
	"context"
	"errors"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// commitRaw makes a commit with an arbitrary message and paths, as a
// misbehaving worker would.
func commitRaw(t *testing.T, dir, message string, files map[string]string) string {
	t.Helper()
	ctx := context.Background()
	g := fixture.Git{Dir: dir}
	for rel, content := range files {
		writeFile(t, dir, rel, content)
	}
	if _, err := g.Run(ctx, "add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.RunRaw(ctx, []byte(message), "commit", "--quiet", "--file", "-", "--cleanup=verbatim"); err != nil {
		t.Fatal(err)
	}
	sha, err := g.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func reviewInput(dir, base, reviewed string) fixture.ReviewInput {
	return fixture.ReviewInput{
		Dir: dir, Item: item, Epoch: 2, Round: 1, FirstNumber: 1, BaseSHA: base, ReviewedSHA: reviewed,
		Rubric: []byte(rubric), Spec: []byte(spec),
	}
}

// validate runs the controller's own manifest gate over m, a round-1
// manifest of an item with no earlier receipt.
func validate(t *testing.T, m *factoryv1.ReviewManifest, base, reviewed string) {
	t.Helper()
	validateWith(t, m, base, reviewed, 1, nil)
}

func validateWith(t *testing.T, m *factoryv1.ReviewManifest, base, reviewed string, round int32, earlier map[string]bool) {
	t.Helper()
	req := review.ManifestRequest{
		Item: item, Epoch: 2, Round: round, ReviewedSHA: reviewed, BaseSHA: base,
		RubricSHA256: review.SHA256Hex([]byte(rubric)), Rubric: []byte(rubric), EarlierIDs: earlier,
	}
	if err := review.ValidateManifest(m, req); err != nil {
		t.Fatalf("controller rejects the manifest: %v", err)
	}
}

func TestReviewShipsTheFixtureCommit(t *testing.T) {
	// Arrange
	dir, base := initRepo(t)
	ctx := context.Background()
	res, err := fixture.Work(ctx, work(dir, 1))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	m, err := fixture.Review(ctx, reviewInput(dir, base, res.CommitSHA))

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	validate(t, m, base, res.CommitSHA)
	if m.GetVerdict() != factoryv1.Verdict_VERDICT_SHIP || len(m.GetFindings()) != 0 {
		t.Fatalf("verdict %v findings %v", m.GetVerdict(), m.GetFindings())
	}
	if m.GetRubricSha256() != review.SHA256Hex([]byte(rubric)) || m.GetRound() != 1 || m.GetEpoch() != 2 {
		t.Fatalf("manifest %v", m)
	}
}

func TestReviewRevisesViolations(t *testing.T) {
	good := fixture.Message(work("", 1))
	cases := []struct {
		name    string
		message string
		files   map[string]string
		want    []string
		classes []factoryv1.FindingClass
	}{
		{
			"out of scope path", good,
			map[string]string{fixture.EvidencePath: "x\n", "README.md": "changed\n"},
			[]string{fixture.CriterionScope},
			[]factoryv1.FindingClass{factoryv1.FindingClass_FINDING_CLASS_ACCEPTANCE},
		},
		{
			"missing trailers", "test(fixture): no trailers\n\nbody\n",
			map[string]string{fixture.EvidencePath: "x\n"},
			[]string{fixture.CriterionTrailers},
			[]factoryv1.FindingClass{factoryv1.FindingClass_FINDING_CLASS_STYLE},
		},
		{
			"bad subject", "no conventional subject\n\nFactory-Item: " + item + "\nFactory-Attempt: 1\nCo-Authored-By: a <b@c>\n",
			map[string]string{fixture.EvidencePath: "x\n"},
			[]string{fixture.CriterionTrailers},
			[]factoryv1.FindingClass{factoryv1.FindingClass_FINDING_CLASS_STYLE},
		},
		{
			"both", "wip\n",
			map[string]string{"cmd/x.go": "package x\n"},
			[]string{fixture.CriterionScope, fixture.CriterionTrailers},
			[]factoryv1.FindingClass{factoryv1.FindingClass_FINDING_CLASS_ACCEPTANCE, factoryv1.FindingClass_FINDING_CLASS_STYLE},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			dir, base := initRepo(t)
			ctx := context.Background()
			reviewed := commitRaw(t, dir, tc.message, tc.files)

			// Act
			m, err := fixture.Review(ctx, reviewInput(dir, base, reviewed))

			// Assert
			if err != nil {
				t.Fatal(err)
			}
			validate(t, m, base, reviewed)
			if m.GetVerdict() != factoryv1.Verdict_VERDICT_REVISE || len(m.GetFindings()) != len(tc.want) {
				t.Fatalf("verdict %v findings %v", m.GetVerdict(), m.GetFindings())
			}
			for i, f := range m.GetFindings() {
				if f.GetCriterion() != tc.want[i] || f.GetFindingClass() != tc.classes[i] || f.GetSeverity() != factoryv1.Severity_SEVERITY_BLOCKER {
					t.Fatalf("finding %d: %v", i, f)
				}
				if f.GetId() != "R1-0"+string(rune('1'+i)) || f.GetPath() == "" || f.GetSummary() == "" {
					t.Fatalf("finding %d id %q path %q", i, f.GetId(), f.GetPath())
				}
			}
		})
	}
}

// TestReviewNumbersAfterTheRoundsEarlierFindings: a round reviewed again
// continues the round's numbering, so its IDs pass the publisher's
// uniqueness check against the earlier receipts.
func TestReviewNumbersAfterTheRoundsEarlierFindings(t *testing.T) {
	// Arrange: round 2 already holds R2-01 and R2-02.
	dir, base := initRepo(t)
	ctx := context.Background()
	reviewed := commitRaw(t, dir, "wip\n", map[string]string{"cmd/x.go": "package x\n"})
	in := reviewInput(dir, base, reviewed)
	in.Round, in.FirstNumber = 2, 3

	// Act
	m, err := fixture.Review(ctx, in)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetFindings()) != 2 || m.GetFindings()[0].GetId() != "R2-03" || m.GetFindings()[1].GetId() != "R2-04" || m.GetRound() != 2 {
		t.Fatalf("round %d findings %v", m.GetRound(), m.GetFindings())
	}
	validateWith(t, m, base, reviewed, 2, map[string]bool{"R1-01": true, "R2-01": true, "R2-02": true})
}

func TestReviewRejectsBadInputs(t *testing.T) {
	// Arrange
	dir, base := initRepo(t)
	ctx := context.Background()
	res, err := fixture.Work(ctx, work(dir, 1))
	if err != nil {
		t.Fatal(err)
	}
	ok := reviewInput(dir, base, res.CommitSHA)
	noRubric := ok
	noRubric.Rubric = []byte("| C01 | only scope | `ACCEPTANCE` |\n")
	noRound := ok
	noRound.Round = 0
	noNumber := ok
	noNumber.FirstNumber = 0
	noItem := ok
	noItem.Item = ""
	noSHA := ok
	noSHA.BaseSHA = ""
	unknownSHA := ok
	unknownSHA.ReviewedSHA = "0000000000000000000000000000000000000000"
	cases := []struct {
		name string
		in   fixture.ReviewInput
		want error
	}{
		{"rubric without C11", noRubric, fixture.ErrRubricCriterion},
		{"round 0", noRound, fixture.ErrInvalidReview},
		{"first number 0", noNumber, fixture.ErrInvalidReview},
		{"no item", noItem, fixture.ErrInvalidReview},
		{"no base", noSHA, fixture.ErrInvalidReview},
		{"unknown reviewed sha", unknownSHA, fixture.ErrGit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			_, err := fixture.Review(ctx, tc.in)

			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
		})
	}
}

func TestCriticEdgeCoverage(t *testing.T) {
	dir, base := initRepo(t)
	ctx := context.Background()

	badInput := reviewInput(dir, base, base)
	badInput.Rubric = []byte("not valid json")
	if _, err := fixture.Review(ctx, badInput); err == nil {
		t.Fatal("expected error for invalid rubric")
	}

	sameInput := reviewInput(dir, base, base)
	if m, err := fixture.Review(ctx, sameInput); err != nil || m == nil {
		t.Fatalf("unexpected err for same base/reviewed: %v", err)
	}
}
