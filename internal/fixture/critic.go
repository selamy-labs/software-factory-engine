package fixture

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/review"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Criteria the scripted critic can establish mechanically (rubric.md).
const (
	CriterionScope    = "C01"
	CriterionTrailers = "C11"
)

// ErrInvalidReview is returned for a malformed ReviewInput.
var ErrInvalidReview = errors.New("fixture: invalid review input")

// ErrRubricCriterion is returned when the pinned rubric lacks a criterion
// the scripted critic reports against; the manifest would be rejected.
var ErrRubricCriterion = errors.New("fixture: rubric lacks a criterion the scripted critic needs")

// ReviewInput is what the scripted critic needs: the controller's pinned
// facts and the two pinned files' bytes, read from the clone by the launcher
// after verifying their digests.
type ReviewInput struct {
	// Dir is the clone (read-only for the critic).
	Dir   string
	Item  string
	Epoch int64
	Round int32
	// FirstNumber is the number of the first finding ID, `R{Round}-nn`:
	// one past the round's earlier findings (review.NextFindingNumber).
	FirstNumber int
	BaseSHA     string
	ReviewedSHA string
	// Rubric is the pinned rubric, verbatim; its SHA-256 is stamped.
	Rubric []byte
	// Spec is the pinned task description; its `### Scope` section bounds
	// the diff (C01).
	Spec []byte
}

func (in ReviewInput) validate() error {
	switch {
	case in.Dir == "" || in.Item == "":
		return fmt.Errorf("%w: dir and item are required", ErrInvalidReview)
	case in.Epoch <= 0 || in.Round <= 0 || in.FirstNumber <= 0:
		return fmt.Errorf("%w: epoch %d round %d first number %d", ErrInvalidReview, in.Epoch, in.Round, in.FirstNumber)
	case in.BaseSHA == "" || in.ReviewedSHA == "":
		return fmt.Errorf("%w: base_sha and reviewed_sha are required", ErrInvalidReview)
	}
	return nil
}

// Review computes `git diff base_sha..reviewed_sha` in the clone, checks C01
// (every changed path inside the spec's Scope) and C11 (the three trailers
// and a `type(scope): subject` subject on the reviewed commit) and returns
// the manifest: SHIP with no findings, or REVISE with one BLOCKER per
// violated criterion (C01 ACCEPTANCE, C11 STYLE).
func Review(ctx context.Context, in ReviewInput) (*factoryv1.ReviewManifest, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	if err := rubricHas(in.Rubric, CriterionScope, CriterionTrailers); err != nil {
		return nil, err
	}
	g := Git{Dir: in.Dir}
	changed, err := g.Run(ctx, "diff", "--name-only", in.BaseSHA, in.ReviewedSHA)
	if err != nil {
		return nil, err
	}
	message, err := g.Run(ctx, "log", "-1", "--format=%B", in.ReviewedSHA)
	if err != nil {
		return nil, err
	}
	findings := scopeFindings(splitLines(changed), ScopePrefixes(string(in.Spec)))
	findings = append(findings, trailerFindings(ParseCommitMessage(message))...)
	for i, f := range findings {
		f.Id = review.FindingID(in.Round, in.FirstNumber+i)
	}
	verdict := factoryv1.Verdict_VERDICT_SHIP
	if len(findings) > 0 {
		verdict = factoryv1.Verdict_VERDICT_REVISE
	}
	return &factoryv1.ReviewManifest{
		Item: in.Item, Epoch: in.Epoch, ReviewedSha: in.ReviewedSHA, BaseSha: in.BaseSHA,
		Round: in.Round, RubricSha256: review.SHA256Hex(in.Rubric), Verdict: verdict, Findings: findings,
	}, nil
}

func rubricHas(rubric []byte, ids ...string) error {
	parsed, err := review.ParseRubric(rubric)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRubricCriterion, err)
	}
	for _, id := range ids {
		if _, ok := parsed.Criteria[id]; !ok {
			return fmt.Errorf("%w: %s", ErrRubricCriterion, id)
		}
	}
	return nil
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// scopeFindings is the C01 finding: at most one, naming every path outside
// the Scope.
func scopeFindings(paths, prefixes []string) []*factoryv1.Finding {
	var outside []string
	for _, p := range paths {
		if !InScope(p, prefixes) {
			outside = append(outside, p)
		}
	}
	if len(outside) == 0 {
		return nil
	}
	return []*factoryv1.Finding{{
		Criterion:    CriterionScope,
		Severity:     factoryv1.Severity_SEVERITY_BLOCKER,
		FindingClass: factoryv1.FindingClass_FINDING_CLASS_ACCEPTANCE,
		Path:         outside[0],
		Summary:      "Paths outside the declared Scope: " + strings.Join(outside, ", "),
		MinimalFix:   "Change only paths under the Scope prefixes: " + strings.Join(prefixes, ", "),
	}}
}

// trailerFindings is the C11 finding: at most one, naming the missing
// trailers and a malformed subject.
func trailerFindings(c CommitMessage) []*factoryv1.Finding {
	var problems []string
	if missing := c.MissingTrailers(); len(missing) > 0 {
		problems = append(problems, "missing trailers "+strings.Join(missing, ", "))
	}
	if !SubjectOK(c.Subject) {
		problems = append(problems, fmt.Sprintf("subject %q is not `type(scope): subject`", c.Subject))
	}
	if len(problems) == 0 {
		return nil
	}
	return []*factoryv1.Finding{{
		Criterion:    CriterionTrailers,
		Severity:     factoryv1.Severity_SEVERITY_BLOCKER,
		FindingClass: factoryv1.FindingClass_FINDING_CLASS_STYLE,
		Path:         ".git/COMMIT_EDITMSG",
		Summary:      "Commit message: " + strings.Join(problems, "; "),
		MinimalFix:   "Amend the commit with the three trailers and a `type(scope): subject` subject",
	}}
}
