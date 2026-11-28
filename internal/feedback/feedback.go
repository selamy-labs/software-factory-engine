// Package feedback is the executable form of the *Feedback*, *Settled set*
// and *Readiness and merge* rules in
// specs/002-single-worker-batch-pilot/contracts/publication.md (FR-017) and
// of the operator decline in contracts/review.md (I10).
//
// Feedback is untrusted by construction. Classify decides, from the tenant
// policy alone, whether a GitHub event comes from a trusted source; Ingest
// records trusted feedback keyed to the branch head with a stable ID so a
// redelivered event collapses onto one record (F05); CarryForward re-keys
// operator conversation comments to a new head and marks everything else
// STALE (F27); Claimable and Claim hand each open item to exactly one
// attempt (I3), never a critic item a decline closed (I10); RenderDelivery writes
// feedback.json with every body as a JSON string, so the worker receives
// quoted data and never instructions (F26, A8); Settled is the claim gate
// after a publication; Decline is the operator's only way to close a critic
// finding.
//
// Every function is pure given its arguments except Ingest, Claim and
// Decline, which write through the store port by compare-and-swap.
package feedback

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Errors a caller mistake or a durable fence produces. None of them is a
// dependency failure; those are wrapped as they come.
var (
	// ErrInvalidPolicy is returned when the tenant policy cannot be parsed.
	ErrInvalidPolicy = errors.New("feedback: invalid tenant policy")
	// ErrInvalidEvent is returned by Ingest for an event without an ID or
	// of an unknown kind.
	ErrInvalidEvent = errors.New("feedback: invalid event")
	// ErrInvalidItem is returned when the item has no name.
	ErrInvalidItem = errors.New("feedback: invalid item")
	// ErrStaleEpoch is returned by Claim when the epoch is older than the
	// item's (the constitution's fencing rule).
	ErrStaleEpoch = errors.New("feedback: epoch older than the item's")
	// ErrAlreadyConsumed is returned by Claim when another epoch already
	// consumed one of the IDs (I3).
	ErrAlreadyConsumed = errors.New("feedback: feedback consumed by another epoch")
	// ErrNotClaimable is returned by Claim for an ID whose record is not
	// OPEN at the time of the claim (STALE, declined or absent), and by
	// RenderDelivery for an item that must never reach a worker (A8).
	ErrNotClaimable = errors.New("feedback: feedback is not claimable")
	// ErrNotOperator is returned by Decline when the declining account is
	// not a configured operator.
	ErrNotOperator = errors.New("feedback: decline by a non-operator account")
	// ErrInvalidDecline is returned by Decline for an empty finding ID,
	// fingerprint or reason.
	ErrInvalidDecline = errors.New("feedback: invalid decline")
)

// Policy is the part of the tenant policy
// (infra/profiles/tenants/{owner}.json) feedback trust depends on. Other
// fields of that file belong to the publisher's own parser and are
// ignored here.
type Policy struct {
	// OperatorAccounts are the GitHub logins whose comments and approvals
	// are the operator's. Empty means undecided.
	OperatorAccounts []string `json:"operator_accounts"`
	// CICheckName is the name of the protected check whose conclusions are
	// SOURCE_CI. Empty means undecided.
	CICheckName string `json:"ci_check_name"`
	// CIAppID is the GitHub App ID that owns that check. Zero means
	// undecided.
	CIAppID int64 `json:"ci_app_id"`
}

// ParsePolicy reads a Policy from tenant policy JSON. Fields the policy does
// not use are tolerated: the file is shared with the publisher.
func ParsePolicy(data []byte) (Policy, error) {
	var p Policy
	if err := json.Unmarshal(data, &p); err != nil {
		return Policy{}, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	return p, nil
}

// LoadPolicy reads and parses the tenant policy file at path.
func LoadPolicy(path string) (Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Policy{}, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	return ParsePolicy(data)
}

// Undecided reports whether any trust field is unset. An undecided policy
// trusts nothing: Classify returns SOURCE_IGNORED for every event and the
// publisher must refuse to publish for the tenant (tenants/README.md).
func (p Policy) Undecided() bool {
	return len(p.OperatorAccounts) == 0 || p.CICheckName == "" || p.CIAppID == 0
}

// IsOperator reports whether login is a configured operator account.
// GitHub logins are case-insensitive, so the comparison is too.
func (p Policy) IsOperator(login string) bool {
	if login == "" {
		return false
	}
	for _, a := range p.OperatorAccounts {
		if strings.EqualFold(a, login) {
			return true
		}
	}
	return false
}

// isCI reports whether the check run named is the configured CI check.
func (p Policy) isCI(name string, appID int64) bool {
	return !p.Undecided() && name == p.CICheckName && appID == p.CIAppID
}

// Kind says which GitHub event an Event carries.
type Kind int

// The event kinds the publisher ingests on every pass.
const (
	// KindUnspecified is not a kind; Classify ignores it.
	KindUnspecified Kind = iota
	// KindConversationComment is an issue comment on the pull request.
	KindConversationComment
	// KindReviewComment is a review comment anchored to a path and line of
	// a commit.
	KindReviewComment
	// KindReview is a pull-request review (state APPROVED,
	// CHANGES_REQUESTED or COMMENTED) anchored to a commit.
	KindReview
	// KindCheckRun is a check-run conclusion.
	KindCheckRun
)

// ReviewStateApproved is the review state Approval accepts.
const ReviewStateApproved = "APPROVED"

// Event is one GitHub event about an item's pull request, as the publisher
// reads it. Every string field is untrusted data.
type Event struct {
	// Kind of event.
	Kind Kind
	// ID is GitHub's ID for the comment, review or check run. Together
	// with Kind it names the feedback record, so a redelivery collapses.
	ID int64
	// Author is the login of the comment or review author; empty for a
	// check run.
	Author string
	// Body is the comment or review text; for a check run, its conclusion
	// (`success`, `failure`, ...).
	Body string
	// Path and Line anchor a review comment; empty and 0 otherwise.
	Path string
	Line int32
	// CommitID is the commit a review comment or review refers to.
	CommitID string
	// ReviewState is the review's state (ReviewStateApproved, ...).
	ReviewState string
	// CheckName, AppID and HeadSHA describe a check run.
	CheckName string
	AppID     int64
	HeadSHA   string
}

// isComment reports whether the event carries an author's text.
func (ev Event) isComment() bool {
	switch ev.Kind {
	case KindConversationComment, KindReviewComment, KindReview:
		return true
	}
	return false
}

// idPrefixes name the record for each kind; GitHub's ID spaces for
// comments, review comments, reviews and check runs are distinct objects,
// so the prefix keeps them apart.
var idPrefixes = map[Kind]string{
	KindConversationComment: "comment",
	KindReviewComment:       "review-comment",
	KindReview:              "review",
	KindCheckRun:            "check-run",
}

// EventID returns the stable feedback ID of an event, `{kind}:{id}`, or
// an empty string for an event without a positive ID or of an unknown
// kind.
func EventID(ev Event) string {
	prefix, ok := idPrefixes[ev.Kind]
	if !ok || ev.ID <= 0 {
		return ""
	}
	return fmt.Sprintf("%s:%d", prefix, ev.ID)
}

// CriticID returns the ID of the critic feedback item for a finding
// fingerprint raised by the receipt of epoch receiptEpoch,
// `critic:{receipt_epoch}:{fingerprint}`. The ID is round-scoped: a finding
// the critic raises again in a later round has the same fingerprint but a
// new record, so every remediation attempt receives the remaining findings
// of the receipt that sent the item to REMEDIATING (FR-014). The
// fingerprint is the last segment; Decline recognises critic
// items by it.
func CriticID(receiptEpoch int64, fingerprint string) string {
	return fmt.Sprintf("%s%d:%s", criticPrefix, receiptEpoch, fingerprint)
}

// criticPrefix starts every critic item ID.
const criticPrefix = "critic:"

// DeclineID returns the ID of the record of an operator decline,
// `decline:{findingID}`.
func DeclineID(findingID string) string { return "decline:" + findingID }

// criticFingerprint returns the fingerprint a critic item ID names (its
// last segment), and whether the ID is one.
func criticFingerprint(id string) (string, bool) {
	rest, ok := strings.CutPrefix(id, criticPrefix)
	if !ok {
		return "", false
	}
	return rest[strings.LastIndexByte(rest, ':')+1:], true
}

// Name returns the object name of a feedback record,
// `items/{item}/feedback/{id}`.
func Name(item, id string) string { return item + "/feedback/" + id }

// Classify applies the trust table: a comment or review by a configured
// operator account is SOURCE_OPERATOR; a check run with the configured
// name and App ID is SOURCE_CI; everything else, and everything under an
// undecided policy, is SOURCE_IGNORED. It is total: no event panics or
// returns SOURCE_UNSPECIFIED. SOURCE_CRITIC is never produced here; the
// controller writes those items from accepted findings.
func Classify(ev Event, pol Policy) factoryv1.FeedbackItem_Source {
	switch {
	case pol.Undecided():
		return factoryv1.FeedbackItem_SOURCE_IGNORED
	case ev.isComment() && pol.IsOperator(ev.Author):
		return factoryv1.FeedbackItem_SOURCE_OPERATOR
	case ev.Kind == KindCheckRun && pol.isCI(ev.CheckName, ev.AppID):
		return factoryv1.FeedbackItem_SOURCE_CI
	}
	return factoryv1.FeedbackItem_SOURCE_IGNORED
}

// Approval reports whether ev is the approval that lets the publisher
// merge (D20): a review in state APPROVED by a configured operator account
// whose commit equals readySHA. An approval at any other commit, by any
// other account, under an undecided policy or while the PR is not ready
// (readySHA empty) is false and does nothing.
func Approval(ev Event, pol Policy, readySHA string) bool {
	return ev.Kind == KindReview &&
		ev.ReviewState == ReviewStateApproved &&
		Classify(ev, pol) == factoryv1.FeedbackItem_SOURCE_OPERATOR &&
		readySHA != "" &&
		ev.CommitID == readySHA
}
