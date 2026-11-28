package publisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
)

// ErrInvalidPolicy is returned for a tenant policy file that cannot be
// parsed, carries an unknown field, or names a different owner.
var ErrInvalidPolicy = errors.New("publisher: invalid tenant policy")

// CommitIdentity is the exact author AND committer required on an artifact.
// An absent or blank identity is undecided; there is no global fallback.
type CommitIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Valid reports whether both identity fields can be rendered without ambiguity.
func (i CommitIdentity) Valid() bool {
	return identityPart(i.Name, "\r\n\x00<>") &&
		identityPart(i.Email, " \t\r\n\x00<>")
}

func identityPart(value, forbidden string) bool {
	return value != "" && strings.TrimSpace(value) == value &&
		!strings.ContainsAny(value, forbidden)
}

// TenantPolicy is one `infra/profiles/tenants/{owner}.json`
// (contracts/publication.md, *Tenant policy*). The feedback trust fields
// are the embedded feedback.Policy; the rest are the publisher's own.
// Unknown fields are rejected (tenants/README.md).
type TenantPolicy struct {
	feedback.Policy
	// Owner is the organisation or user the file governs.
	Owner string `json:"owner"`
	// PublisherApp is the App whose installation token pushes and opens
	// the pull request.
	PublisherApp string `json:"publisher_app"`
	// BillingSecret is the model parent key's SecretReference.
	BillingSecret struct {
		Secret string `json:"secret"`
	} `json:"billing_secret"`
	// CommitAuthor binds both Git signatures; it is independent of trailers.
	CommitAuthor CommitIdentity `json:"commit_author"`
	// CommitTrailers are the trailer keys every factory commit must carry.
	CommitTrailers []string `json:"commit_trailers"`
	// CoAuthoredBy is the exact `Co-Authored-By` trailer text.
	CoAuthoredBy string `json:"co_authored_by"`
	// CriticCommentIdentity is the identity the critic's comments post as.
	CriticCommentIdentity string `json:"critic_comment_identity"`
}

// Undecided reports whether any identity or trust field is unset. An
// undecided policy is never published for.
func (t TenantPolicy) Undecided() bool {
	return t.Policy.Undecided() || t.Owner == "" || t.PublisherApp == "" ||
		t.BillingSecret.Secret == "" || len(t.CommitTrailers) == 0 ||
		t.CoAuthoredBy == "" || t.CriticCommentIdentity == "" || !t.CommitAuthor.Valid()
}

// ParsePolicy reads a TenantPolicy from JSON, rejecting unknown fields.
func ParsePolicy(data []byte) (TenantPolicy, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var t TenantPolicy
	if err := dec.Decode(&t); err != nil {
		return TenantPolicy{}, fmt.Errorf("%w: %v", ErrInvalidPolicy, err)
	}
	return t, nil
}

// Policies yields the tenant policy for a repository owner.
type Policies interface {
	Policy(ctx context.Context, owner string) (TenantPolicy, error)
}

var ownerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)

// DirPolicies reads `{owner}.json` from Dir.
type DirPolicies struct {
	Dir string
}

// Policy implements Policies. A file naming another owner is
// ErrInvalidPolicy; a missing or unreadable file is ErrInvalidPolicy
// wrapping the os error (fs.ErrNotExist for a missing one).
func (d DirPolicies) Policy(_ context.Context, owner string) (TenantPolicy, error) {
	if !ownerPattern.MatchString(owner) {
		return TenantPolicy{}, fmt.Errorf("%w: owner %q", ErrInvalidPolicy, owner)
	}
	data, err := os.ReadFile(filepath.Join(d.Dir, owner+".json"))
	if err != nil {
		return TenantPolicy{}, fmt.Errorf("%w: %w", ErrInvalidPolicy, err)
	}
	t, err := ParsePolicy(data)
	if err != nil {
		return TenantPolicy{}, err
	}
	if t.Owner != owner {
		return TenantPolicy{}, fmt.Errorf("%w: file for %s names owner %q", ErrInvalidPolicy, owner, t.Owner)
	}
	return t, nil
}

// Decided reports whether an item for owner may be admitted
// (contracts/intake.md, TENANT_POLICY_UNDECIDED): `{owner}.json` exists,
// is decided (Undecided is false) and requires only commit trailers the
// factory renders (Renderable). A missing file in a readable directory is
// undecided, not an error; a missing or unreadable directory (a wrong path
// is a configuration error, not an undecided tenant), or a file that
// cannot be read or parsed, is an error.
func (d DirPolicies) Decided(ctx context.Context, owner string) (bool, error) {
	t, err := d.Policy(ctx, owner)
	if errors.Is(err, fs.ErrNotExist) {
		if _, dirErr := os.ReadDir(d.Dir); dirErr != nil {
			return false, fmt.Errorf("%w: tenant policy directory: %w", ErrInvalidPolicy, dirErr)
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !t.Undecided() && t.Renderable(), nil
}

// renderedTrailers are the commit trailer keys the controller renders a
// value for (controller attemptPolicy).
var renderedTrailers = map[string]bool{TrailerItem: true, TrailerAttempt: true, TrailerCoAuthored: true}

// Renderable reports whether every commit trailer the policy requires is
// one the factory renders a value for.
func (t TenantPolicy) Renderable() bool {
	for _, key := range t.CommitTrailers {
		if !renderedTrailers[key] {
			return false
		}
	}
	return true
}

// FakePolicies is the in-memory Policies.
type FakePolicies map[string]TenantPolicy

// Policy implements Policies; an absent owner is an undecided policy.
func (f FakePolicies) Policy(_ context.Context, owner string) (TenantPolicy, error) {
	return f[owner], nil
}
