// Package review is the executable form of
// specs/002-single-worker-batch-pilot/contracts/review.md (FR-013 to
// FR-015): manifest validation, fingerprinting, the triage table and its
// precedence, the create-once ReviewReceipt, the I13 apply guard and the
// deferral ledger.
//
// Every function here is pure except Record and Load, which touch the
// store. The controller owns the sequencing (validate, triage, re-read the
// PR, record, apply); this package owns each decision.
package review

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Reason names why a manifest was rejected. Every reason maps to the
// contract's `INFRA_FAILURE` outcome: the controller writes no receipt.
type Reason string

// Rejection reasons, in the order ValidateManifest checks them.
const (
	ReasonItemMissing      Reason = "item missing"
	ReasonItemMismatch     Reason = "item differs from the job request"
	ReasonEpochMismatch    Reason = "epoch differs from the job request"
	ReasonRoundInvalid     Reason = "round is below 1"
	ReasonRoundMismatch    Reason = "round differs from the job request's review_round"
	ReasonRubricPattern    Reason = "rubric_sha256 is not lower-case hex SHA-256"
	ReasonVerdictInvalid   Reason = "verdict is not SHIP or REVISE"
	ReasonFindingInvalid   Reason = "finding fails its schema"
	ReasonFindingRound     Reason = "finding ID is not scoped to the manifest's round"
	ReasonFindingDuplicate Reason = "finding ID appears twice in the manifest"
	ReasonFindingReused    Reason = "finding ID is carried by an earlier receipt of the item"
	ReasonReviewedSHA      Reason = "reviewed_sha differs from the job request"
	ReasonBaseSHA          Reason = "base_sha differs from the job request"
	ReasonRubricDigest     Reason = "rubric_sha256 differs from the pinned rubric"
	ReasonVerdictBlockers  Reason = "verdict disagrees with the BLOCKER count"
	ReasonCriterionUnknown Reason = "finding names a criterion the rubric does not have"
)

// ErrRejected is wrapped by every *RejectError, so errors.Is works on the
// family and errors.As yields the reason.
var ErrRejected = errors.New("review: manifest rejected")

// RejectError is the typed rejection ValidateManifest returns. Detail names
// the offending finding or value when there is one.
type RejectError struct {
	Reason Reason
	Detail string
}

func (e *RejectError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("%v: %s", ErrRejected, e.Reason)
	}
	return fmt.Sprintf("%v: %s (%s)", ErrRejected, e.Reason, e.Detail)
}

// Unwrap makes errors.Is(err, ErrRejected) true.
func (e *RejectError) Unwrap() error { return ErrRejected }

// ErrInvalidRequest is returned when the controller's own pin is malformed:
// an empty item or commit, a rubric whose bytes do not hash to
// RubricSHA256, or a rubric with no criteria. It is not a verdict on the
// manifest and is never an INFRA_FAILURE of the critic.
var ErrInvalidRequest = errors.New("review: invalid manifest request")

// ManifestRequest is what the controller pinned in the review job request
// (contracts/review.md, *Critic protocol* 2). Rubric is the pinned file's
// bytes; its SHA-256 must equal RubricSHA256. Round is the request's
// review_round. EarlierIDs are the finding IDs every earlier receipt of
// the item carries (FindingIDs); a manifest may reuse none of them, so a
// finding ID names exactly one finding of the item.
type ManifestRequest struct {
	Item         string
	Epoch        int64
	Round        int32
	ReviewedSHA  string
	BaseSHA      string
	RubricSHA256 string
	Rubric       []byte
	EarlierIDs   map[string]bool
}

// Patterns from review.proto's validate rules.
var (
	findingIDPattern = regexp.MustCompile(`^R[0-9]+-[0-9]{2}$`)
	criterionPattern = regexp.MustCompile(`^C[0-9]{2}$`)
	sha256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// SHA256Hex is the lower-case hex SHA-256 of data, the digest form every
// pinned file and fingerprint in this package uses.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// validateRequest checks the controller's pin before any manifest check.
func validateRequest(req ManifestRequest) (Rubric, error) {
	switch {
	case req.Item == "":
		return Rubric{}, fmt.Errorf("%w: item is empty", ErrInvalidRequest)
	case req.Epoch < 1:
		return Rubric{}, fmt.Errorf("%w: epoch %d is below 1", ErrInvalidRequest, req.Epoch)
	case req.Round < 1:
		return Rubric{}, fmt.Errorf("%w: round %d is below 1", ErrInvalidRequest, req.Round)
	case req.ReviewedSHA == "" || req.BaseSHA == "":
		return Rubric{}, fmt.Errorf("%w: reviewed_sha and base_sha are required", ErrInvalidRequest)
	case SHA256Hex(req.Rubric) != req.RubricSHA256:
		return Rubric{}, fmt.Errorf("%w: rubric bytes do not hash to %q", ErrInvalidRequest, req.RubricSHA256)
	}
	rubric, err := ParseRubric(req.Rubric)
	if err != nil {
		return Rubric{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return rubric, nil
}

// check is one row of the validation table. A check returns nil when the
// manifest passes it.
type check func(m *factoryv1.ReviewManifest, req ManifestRequest, rubric Rubric) *RejectError

// checks is the contract's *Manifest validation* list in order: schema
// first, then the pin, then the verdict, then the criteria.
var checks = []check{
	checkItem,
	checkEpoch,
	checkRound,
	checkRubricPattern,
	checkVerdictDefined,
	checkFindingSchemas,
	checkFindingIDs,
	checkReviewedSHA,
	checkBaseSHA,
	checkRubricDigest,
	checkVerdictBlockers,
	checkCriteria,
}

// ValidateManifest runs every contract check against m and returns the
// first failure as a *RejectError (errors.Is ErrRejected). A malformed req
// is ErrInvalidRequest instead. A nil manifest is rejected as a schema
// failure.
func ValidateManifest(m *factoryv1.ReviewManifest, req ManifestRequest) error {
	rubric, err := validateRequest(req)
	if err != nil {
		return err
	}
	if m == nil {
		return &RejectError{Reason: ReasonItemMissing, Detail: "manifest is nil"}
	}
	for _, c := range checks {
		if rej := c(m, req, rubric); rej != nil {
			return rej
		}
	}
	return nil
}

func checkItem(m *factoryv1.ReviewManifest, req ManifestRequest, _ Rubric) *RejectError {
	if m.GetItem() == "" {
		return &RejectError{Reason: ReasonItemMissing}
	}
	if m.GetItem() != req.Item {
		return &RejectError{Reason: ReasonItemMismatch, Detail: m.GetItem()}
	}
	return nil
}

func checkEpoch(m *factoryv1.ReviewManifest, req ManifestRequest, _ Rubric) *RejectError {
	if m.GetEpoch() != req.Epoch {
		return &RejectError{Reason: ReasonEpochMismatch, Detail: fmt.Sprintf("%d is not %d", m.GetEpoch(), req.Epoch)}
	}
	return nil
}

func checkRound(m *factoryv1.ReviewManifest, req ManifestRequest, _ Rubric) *RejectError {
	if m.GetRound() < 1 {
		return &RejectError{Reason: ReasonRoundInvalid, Detail: fmt.Sprint(m.GetRound())}
	}
	if m.GetRound() != req.Round {
		return &RejectError{Reason: ReasonRoundMismatch, Detail: fmt.Sprintf("%d is not %d", m.GetRound(), req.Round)}
	}
	return nil
}

func checkRubricPattern(m *factoryv1.ReviewManifest, _ ManifestRequest, _ Rubric) *RejectError {
	if !sha256Pattern.MatchString(m.GetRubricSha256()) {
		return &RejectError{Reason: ReasonRubricPattern, Detail: m.GetRubricSha256()}
	}
	return nil
}

func checkVerdictDefined(m *factoryv1.ReviewManifest, _ ManifestRequest, _ Rubric) *RejectError {
	switch m.GetVerdict() {
	case factoryv1.Verdict_VERDICT_SHIP, factoryv1.Verdict_VERDICT_REVISE:
		return nil
	default:
		return &RejectError{Reason: ReasonVerdictInvalid, Detail: m.GetVerdict().String()}
	}
}

// findingProblems lists the schema rules of one Finding; the first that
// fails names the rejection detail.
var findingProblems = []struct {
	name string
	bad  func(f *factoryv1.Finding) bool
}{
	{"id", func(f *factoryv1.Finding) bool { return !findingIDPattern.MatchString(f.GetId()) }},
	{"criterion", func(f *factoryv1.Finding) bool { return !criterionPattern.MatchString(f.GetCriterion()) }},
	{"severity", func(f *factoryv1.Finding) bool { return !severityDefined(f.GetSeverity()) }},
	{"finding_class", func(f *factoryv1.Finding) bool { return !classDefined(f.GetFindingClass()) }},
	{"path", func(f *factoryv1.Finding) bool { return f.GetPath() == "" }},
	{"line", func(f *factoryv1.Finding) bool { return f.GetLine() < 0 }},
	{"summary", func(f *factoryv1.Finding) bool { return f.GetSummary() == "" }},
}

func severityDefined(s factoryv1.Severity) bool {
	_, known := factoryv1.Severity_name[int32(s)]
	return known && s != factoryv1.Severity_SEVERITY_UNSPECIFIED
}

func classDefined(c factoryv1.FindingClass) bool {
	_, known := factoryv1.FindingClass_name[int32(c)]
	return known && c != factoryv1.FindingClass_FINDING_CLASS_UNSPECIFIED
}

func checkFindingSchemas(m *factoryv1.ReviewManifest, _ ManifestRequest, _ Rubric) *RejectError {
	for i, f := range m.GetFindings() {
		for _, p := range findingProblems {
			if p.bad(f) {
				return &RejectError{Reason: ReasonFindingInvalid, Detail: fmt.Sprintf("findings[%d].%s", i, p.name)}
			}
		}
	}
	return nil
}

// checkFindingIDs makes finding IDs unique per item (contracts/review.md,
// *Triage*): each is `R{round}-nn` for the request's round, appears once in
// the manifest and is not carried by any earlier receipt of the item. An ID
// keyed decline (`id:` + finding ID) therefore matches exactly one finding.
func checkFindingIDs(m *factoryv1.ReviewManifest, req ManifestRequest, _ Rubric) *RejectError {
	prefix := FindingIDPrefix(req.Round)
	seen := make(map[string]bool, len(m.GetFindings()))
	for i, f := range m.GetFindings() {
		id := f.GetId()
		detail := fmt.Sprintf("findings[%d].id %s", i, id)
		switch {
		case !strings.HasPrefix(id, prefix):
			return &RejectError{Reason: ReasonFindingRound, Detail: detail + " lacks " + prefix}
		case seen[id]:
			return &RejectError{Reason: ReasonFindingDuplicate, Detail: detail}
		case req.EarlierIDs[id]:
			return &RejectError{Reason: ReasonFindingReused, Detail: detail}
		}
		seen[id] = true
	}
	return nil
}

func checkReviewedSHA(m *factoryv1.ReviewManifest, req ManifestRequest, _ Rubric) *RejectError {
	if m.GetReviewedSha() != req.ReviewedSHA {
		return &RejectError{Reason: ReasonReviewedSHA, Detail: m.GetReviewedSha()}
	}
	return nil
}

func checkBaseSHA(m *factoryv1.ReviewManifest, req ManifestRequest, _ Rubric) *RejectError {
	if m.GetBaseSha() != req.BaseSHA {
		return &RejectError{Reason: ReasonBaseSHA, Detail: m.GetBaseSha()}
	}
	return nil
}

func checkRubricDigest(m *factoryv1.ReviewManifest, req ManifestRequest, _ Rubric) *RejectError {
	if m.GetRubricSha256() != req.RubricSHA256 {
		return &RejectError{Reason: ReasonRubricDigest, Detail: m.GetRubricSha256()}
	}
	return nil
}

// BlockerCount is the number of findings with severity BLOCKER.
func BlockerCount(findings []*factoryv1.Finding) int {
	n := 0
	for _, f := range findings {
		if f.GetSeverity() == factoryv1.Severity_SEVERITY_BLOCKER {
			n++
		}
	}
	return n
}

// verdictFor is the only verdict consistent with a blocker count: SHIP iff
// zero blockers, REVISE iff at least one.
func verdictFor(blockers int) factoryv1.Verdict {
	if blockers == 0 {
		return factoryv1.Verdict_VERDICT_SHIP
	}
	return factoryv1.Verdict_VERDICT_REVISE
}

func checkVerdictBlockers(m *factoryv1.ReviewManifest, _ ManifestRequest, _ Rubric) *RejectError {
	blockers := BlockerCount(m.GetFindings())
	if m.GetVerdict() != verdictFor(blockers) {
		return &RejectError{Reason: ReasonVerdictBlockers, Detail: fmt.Sprintf("%s with %d blockers", m.GetVerdict(), blockers)}
	}
	return nil
}

func checkCriteria(m *factoryv1.ReviewManifest, _ ManifestRequest, rubric Rubric) *RejectError {
	for _, f := range m.GetFindings() {
		if _, ok := rubric.Criteria[f.GetCriterion()]; !ok {
			return &RejectError{Reason: ReasonCriterionUnknown, Detail: f.GetId() + " names " + f.GetCriterion()}
		}
	}
	return nil
}
