package fixture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// EvidencePath is the one file the fixture worker touches, relative to the
// clone; it is the fixture item's whole Scope.
const EvidencePath = "specs/002-single-worker-batch-pilot/evidence/fixture.md"

// ErrInvalidWork is returned for a malformed WorkInput.
var ErrInvalidWork = errors.New("fixture: invalid work input")

// WorkInput is what the fixture worker needs.
type WorkInput struct {
	// AuthorName and AuthorEmail are the controller-rendered tenant identity.
	AuthorName  string
	AuthorEmail string
	// Dir is the clone, checked out at the parent commit.
	Dir string
	// Item is the item resource name (`items/{item}`), copied verbatim into
	// `Factory-Item`.
	Item string
	// Epoch is the attempt epoch, named in the subject and the evidence.
	Epoch int64
	// Trailers are the commit's trailer block, written exactly and in
	// order: the request's `policy.commit_trailers`, rendered by the
	// controller from the tenant policy (contracts/publication.md, *Tenant
	// policy*). The worker never invents one.
	Trailers []*factoryv1.CommitTrailer
	// Env is appended to the git environment, allowing tool caches and paths
	// to be forwarded to installed hooks.
	Env []string
}

func (in WorkInput) validate() error {
	switch {
	case in.Dir == "":
		return fmt.Errorf("%w: dir is empty", ErrInvalidWork)
	case in.Item == "":
		return fmt.Errorf("%w: item is empty", ErrInvalidWork)
	case in.Epoch <= 0:
		return fmt.Errorf("%w: epoch %d", ErrInvalidWork, in.Epoch)
	}
	if err := ValidateIdentity(in.AuthorName, in.AuthorEmail); err != nil {
		return err
	}
	return ValidateTrailers(in.Trailers)
}

// ValidateTrailers refuses an empty trailer block and any trailer that
// would not parse back as itself (a key outside `[A-Za-z][A-Za-z0-9-]*`,
// an empty value, a line break, surrounding space).
func ValidateTrailers(trailers []*factoryv1.CommitTrailer) error {
	if len(trailers) == 0 {
		return fmt.Errorf("%w: no commit trailers", ErrInvalidWork)
	}
	for _, t := range trailers {
		m := trailerPattern.FindStringSubmatch(TrailerLine(t))
		if m == nil || m[1] != t.GetKey() || m[2] != t.GetValue() || t.GetValue() != strings.TrimSpace(t.GetValue()) || strings.ContainsRune(t.GetValue(), '\r') {
			return fmt.Errorf("%w: trailer %q: %q", ErrInvalidWork, t.GetKey(), t.GetValue())
		}
	}
	return nil
}

// TrailerLine renders one trailer as `Key: value`.
func TrailerLine(t *factoryv1.CommitTrailer) string { return t.GetKey() + ": " + t.GetValue() }

// WorkResult describes the commit the worker made.
type WorkResult struct {
	ParentSHA string
	CommitSHA string
	Message   CommitMessage
}

// Message renders the deterministic commit message for in: subject, body
// and exactly in.Trailers.
func Message(in WorkInput) string {
	lines := []string{
		fmt.Sprintf("test(fixture): record attempt %d of %s", in.Epoch, in.Item),
		"",
		"Deterministic fixture edit by the factory worker (model_route none): one line",
		"appended to " + EvidencePath + ".",
		"",
	}
	for _, t := range in.Trailers {
		lines = append(lines, TrailerLine(t))
	}
	return strings.Join(lines, "\n") + "\n"
}

// Work appends one line naming the item and epoch to EvidencePath (created
// when absent), stages it and commits with the factory identity and the
// requested trailers. Hooks installed in the clone run as they would for any
// commit; a hook failure fails the attempt.
func Work(ctx context.Context, in WorkInput) (WorkResult, error) {
	if err := in.validate(); err != nil {
		return WorkResult{}, err
	}
	gitEnv := append(IdentityEnv(in.AuthorName, in.AuthorEmail), in.Env...)
	g := Git{Dir: in.Dir, Env: gitEnv, AllowHooks: true}
	parent, err := g.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return WorkResult{}, err
	}
	target := filepath.Join(in.Dir, filepath.FromSlash(EvidencePath))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return WorkResult{}, fmt.Errorf("fixture: %w", err)
	}
	if err := appendLine(target, fmt.Sprintf("- %s attempt %d\n", in.Item, in.Epoch)); err != nil {
		return WorkResult{}, err
	}
	if _, err := g.Run(ctx, "add", "--", EvidencePath); err != nil {
		return WorkResult{}, err
	}
	message := Message(in)
	if _, err := g.RunRaw(ctx, []byte(message), "-c", "commit.gpgsign=false", "commit", "--quiet", "--file", "-", "--cleanup=verbatim"); err != nil {
		return WorkResult{}, err
	}
	sha, err := g.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return WorkResult{}, err
	}
	return WorkResult{ParentSHA: parent, CommitSHA: sha, Message: ParseCommitMessage(message)}, nil
}

func appendLine(target, line string) error {
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("fixture: %w", err)
	}
	if _, err := f.WriteString(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("fixture: %w", err)
	}
	return f.Close()
}

// Pack returns a self-contained packfile of every object reachable from
// commit and not from parent: what the publisher imports (it rejects a thin
// pack, so `git bundle` is not used). The bytes start with "PACK".
func Pack(ctx context.Context, dir, parent, commit string) ([]byte, error) {
	return Git{Dir: dir}.RunRaw(ctx, []byte(commit+"\n^"+parent+"\n"), "pack-objects", "--revs", "--stdout", "--delta-base-offset")
}
