package publisher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// ErrIssueChanged is returned by IssueSource when the issue body the item
// was admitted with cannot be established (FR-005a): no admitted copy
// exists and the live body no longer hashes to the digest pinned at
// admission, or the admitted copy itself does not hash to it.
var ErrIssueChanged = errors.New("publisher: issue body changed since admission")

// IssueBodyName returns the object holding the issue body as admitted,
// `items/{item}/issue.md`, written by intake at admission. Its bytes hash
// to `Item.issue_body_sha256`.
func IssueBodyName(item string) string { return item + "/issue.md" }

// IssueSource is the IssueFacts over the read-only GitHub port and the
// state bucket.
type IssueSource struct {
	Reader github.Reader
	// State holds the admitted issue body (IssueBodyName). Nil reads the
	// live issue only.
	State store.Store
}

// IssueFacts implements IssueFacts: the title of the item's issue and the
// Scope prefixes of the body as admitted. The scope comes from the admitted
// copy at IssueBodyName when it exists, so editing the issue later (ticking
// an acceptance checkbox, say) changes nothing; without that copy the live
// body is used only when it still hashes to `Item.issue_body_sha256`, and
// otherwise ErrIssueChanged. The title is read from the live issue; when
// the admitted copy exists and the issue is gone, the title is
// `{repository}#{number}`.
func (s IssueSource) IssueFacts(ctx context.Context, item *factoryv1.Item) (string, []string, error) {
	owner, repo, err := SplitRepository(item.GetRequest().GetRepository())
	if err != nil {
		return "", nil, err
	}
	admitted, found, err := s.admittedBody(ctx, item)
	if err != nil {
		return "", nil, err
	}
	issue, err := s.Reader.Issue(ctx, owner, repo, item.GetRequest().GetIssueNumber())
	switch {
	case found && errors.Is(err, github.ErrIssueNotFound):
		return fmt.Sprintf("%s#%d", item.GetRequest().GetRepository(), item.GetRequest().GetIssueNumber()), ScopePrefixes(admitted), nil
	case err != nil:
		return "", nil, err
	case found:
		return issue.Title, ScopePrefixes(admitted), nil
	case digest(issue.Body) != item.GetIssueBodySha256():
		return "", nil, fmt.Errorf("%w: %s#%d", ErrIssueChanged, item.GetRequest().GetRepository(), issue.Number)
	}
	return issue.Title, ScopePrefixes(issue.Body), nil
}

// admittedBody reads the admitted copy; found is false when there is none.
// A copy that does not hash to the pinned digest is ErrIssueChanged.
func (s IssueSource) admittedBody(ctx context.Context, item *factoryv1.Item) (string, bool, error) {
	if s.State == nil {
		return "", false, nil
	}
	name := IssueBodyName(item.GetName())
	data, _, err := s.State.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("publisher: read %s: %w", name, err)
	}
	if digest(string(data)) != item.GetIssueBodySha256() {
		return "", false, fmt.Errorf("%w: %s does not hash to the admitted digest", ErrIssueChanged, name)
	}
	return string(data), true, nil
}

func digest(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// unestablished reports whether err means the issue facts cannot be
// established on any later pass either: the admitted body is gone or
// changed, or the issue no longer exists.
func unestablished(err error) bool {
	return errors.Is(err, ErrIssueChanged) || errors.Is(err, github.ErrIssueNotFound)
}

// parkUnestablished parks an item awaiting publication whose issue facts
// cannot be established, instead of failing every pass: the reason is
// recorded on the work attempt and the item parks with
// PARKED_REASON_OPERATOR, the operator's to resolve (re-admit or close).
func (t *tick) parkUnestablished(ctx context.Context, cause error) error {
	attempt := lastAttempt(t.item)
	attempt.Reason = "issue-facts: " + cause.Error()
	t.report.act("%s: issue facts cannot be established: %v", t.item.GetName(), cause)
	return t.transition(ctx, protocol.EventCapReached, factoryv1.ParkedReason_PARKED_REASON_OPERATOR)
}

// FakeIssueFacts is the in-memory IssueFacts.
type FakeIssueFacts struct {
	Title string
	Scope []string
	Err   error
}

// IssueFacts implements IssueFacts.
func (f FakeIssueFacts) IssueFacts(context.Context, *factoryv1.Item) (string, []string, error) {
	return f.Title, append([]string(nil), f.Scope...), f.Err
}

// ScopePrefixes returns the allowed path prefixes declared in the issue form's
// `### Scope` section, cleaned and without trailing slashes.
// A body without the section or without valid prefixes returns nil.
func ScopePrefixes(body string) []string {
	sections, err := intake.FormSections(body)
	if err != nil {
		return nil
	}
	scopeSection, ok := sections["scope"]
	if !ok {
		return nil
	}
	trimmed := strings.TrimSpace(scopeSection)
	if trimmed == "" || trimmed == "_No response_" {
		return nil
	}
	prefixes, err := fixture.ParseAllowedScopePrefixes("### Scope\n" + scopeSection)
	if err != nil {
		return nil
	}
	fullPrefixes, err := fixture.ParseAllowedScopePrefixes(body)
	if err != nil || !slices.Equal(fullPrefixes, prefixes) {
		return nil
	}
	return prefixes
}
