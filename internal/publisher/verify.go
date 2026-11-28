package publisher

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Reason is why an artifact was rejected at P1 or P2 (F18). It is the
// attempt's `reason` prefix; the closed classification is the outcome
// SEMANTIC_FAILURE.
type Reason string

// The rejection reasons, in the order the checks run.
const (
	ReasonManifestInvalid Reason = "manifest invalid"
	// ReasonManifestUnbound: the succeeded attempt records no manifest
	// reference, so there is no generation to read by (P1); nothing is
	// published on a latest read.
	ReasonManifestUnbound Reason = "attempt records no manifest generation"
	// ReasonManifestReplaced: the generation the controller classified is
	// no longer the live object, or its bytes differ from the recorded
	// digest. The replacement is never read.
	ReasonManifestReplaced Reason = "manifest replaced since classification"
	ReasonEpochMismatch    Reason = "epoch is not the item's"
	ReasonDigestMismatch   Reason = "artifact digest differs from the manifest"
	ReasonPackInvalid      Reason = "pack unreadable"
	ReasonPackThin         Reason = "pack references objects outside the artifact (thin pack)"
	ReasonCommitMissing    Reason = "commit is not in the pack"
	ReasonParent           Reason = "commit parent is not the branch head"
	ReasonCommitIdentity   Reason = "commit author or committer differs from tenant policy"
	ReasonTrailer          Reason = "required trailer missing or wrong"
	ReasonObjectMissing    Reason = "changed object is not in the pack"
	ReasonSymlink          Reason = "symlink in the change"
	ReasonGitlink          Reason = "gitlink in the change"
	ReasonModeChange       Reason = "mode change in the change"
	ReasonOutOfScope       Reason = "path outside the issue's scope"
	ReasonSecret           Reason = "secret-shaped content in the change"
)

// Rejection is a P1/P2 failure: the reason and the offending detail.
type Rejection struct {
	Reason Reason
	Detail string
}

func (r *Rejection) Error() string {
	if r.Detail == "" {
		return string(r.Reason)
	}
	return string(r.Reason) + ": " + r.Detail
}

// Trailer keys every factory commit carries (contracts/publication.md P2).
const (
	TrailerItem       = "Factory-Item"
	TrailerAttempt    = "Factory-Attempt"
	TrailerCoAuthored = "Co-Authored-By"
)

// VerifyInput is everything Verify needs; it does no I/O.
type VerifyInput struct {
	Item           *factoryv1.Item
	Epoch          int64
	Artifact       *Artifact
	Pack           []byte
	ExpectedParent string
	ParentTree     []github.TreeEntry
	Scope          []string
	Policy         TenantPolicy
}

// Verify is P2 (FR-010, F18): the commit's parent is the expected one,
// author and committer match the tenant identity, the trailers are the required ones with the item's name, the item's epoch
// and the tenant's Co-Authored-By text, every changed path is inside the
// scope, no symlink, gitlink or mode change is introduced, and no changed
// blob holds secret-shaped content. nil means publishable.
func Verify(in VerifyInput) *Rejection {
	s := memory.NewStorage()
	if err := packfile.UpdateObjectStorage(s, bytes.NewReader(in.Pack)); err != nil {
		if errors.Is(err, packfile.ErrReferenceDeltaNotFound) || errors.Is(err, plumbing.ErrObjectNotFound) {
			return &Rejection{ReasonPackThin, err.Error()}
		}
		return &Rejection{ReasonPackInvalid, err.Error()}
	}
	commit, err := object.GetCommit(s, plumbing.NewHash(in.Artifact.CommitSHA))
	if err != nil {
		return &Rejection{ReasonCommitMissing, in.Artifact.CommitSHA}
	}
	if rej := checkParent(commit, in.ExpectedParent); rej != nil {
		return rej
	}
	if rej := checkCommitIdentity(commit, in.Policy.CommitAuthor); rej != nil {
		return rej
	}
	if rej := checkTrailers(commit.Message, in); rej != nil {
		return rej
	}
	tree, err := commit.Tree()
	if err != nil {
		return &Rejection{ReasonObjectMissing, "root tree " + commit.TreeHash.String()}
	}
	d := &differ{s: s, parent: indexTree(in.ParentTree), scope: in.Scope, seen: map[string]bool{}}
	if rej := d.walk(tree, ""); rej != nil {
		return rej
	}
	return d.deletions()
}

// checkCommitIdentity checks the supplied commit without rewriting the
// manifest-bound artifact. Signature timestamps are not identity fields.
func checkCommitIdentity(c *object.Commit, want CommitIdentity) *Rejection {
	if !want.Valid() {
		return &Rejection{ReasonCommitIdentity, "tenant commit_author is undecided"}
	}
	for _, signature := range []struct {
		role  string
		value object.Signature
	}{{"author", c.Author}, {"committer", c.Committer}} {
		if signature.value.Name != want.Name || signature.value.Email != want.Email {
			return &Rejection{ReasonCommitIdentity, signature.role}
		}
	}
	return nil
}

func checkParent(c *object.Commit, expected string) *Rejection {
	if len(c.ParentHashes) != 1 || c.ParentHashes[0].String() != expected {
		return &Rejection{ReasonParent, fmt.Sprintf("parents %v, expected %s", c.ParentHashes, expected)}
	}
	return nil
}

// Trailers returns the `Key: value` lines of the message's last paragraph,
// as git interprets trailers. A key present more than once keeps every
// value.
func Trailers(message string) map[string][]string {
	paragraphs := strings.Split(strings.TrimRight(message, "\n"), "\n\n")
	last := paragraphs[len(paragraphs)-1]
	out := map[string][]string{}
	for _, line := range strings.Split(last, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || key == "" || strings.ContainsAny(key, " \t") {
			continue
		}
		out[key] = append(out[key], strings.TrimSpace(value))
	}
	return out
}

func checkTrailers(message string, in VerifyInput) *Rejection {
	trailers := Trailers(message)
	required := map[string]string{
		TrailerItem:       in.Item.GetName(),
		TrailerAttempt:    strconv.FormatInt(in.Epoch, 10),
		TrailerCoAuthored: in.Policy.CoAuthoredBy,
	}
	for _, key := range in.Policy.CommitTrailers {
		want, known := required[key]
		got := trailers[key]
		switch {
		case len(got) == 0:
			return &Rejection{ReasonTrailer, key + " missing"}
		case known && (len(got) != 1 || got[0] != want):
			return &Rejection{ReasonTrailer, fmt.Sprintf("%s is %q, expected %q", key, got, want)}
		}
	}
	return nil
}

// differ compares the new tree against the parent's listing.
type differ struct {
	s      *memory.Storage
	parent map[string]github.TreeEntry
	scope  []string
	// seen are the paths present in the new tree; unchanged are the
	// subtrees identical to the parent's, whose contents were not walked.
	seen      map[string]bool
	unchanged []string
}

func indexTree(entries []github.TreeEntry) map[string]github.TreeEntry {
	out := make(map[string]github.TreeEntry, len(entries))
	for _, e := range entries {
		out[e.Path] = e
	}
	return out
}

func (d *differ) walk(tree *object.Tree, prefix string) *Rejection {
	for _, e := range tree.Entries {
		path := prefix + e.Name
		d.seen[path] = true
		mode := github.ModeString(e.Mode)
		pe, existed := d.parent[path]
		if existed && pe.SHA == e.Hash.String() && pe.Mode == mode {
			if e.Mode == filemode.Dir {
				d.unchanged = append(d.unchanged, path+"/")
			}
			continue
		}
		if rej := d.entry(e, path, mode, pe, existed); rej != nil {
			return rej
		}
	}
	return nil
}

func (d *differ) entry(e object.TreeEntry, path, mode string, pe github.TreeEntry, existed bool) *Rejection {
	switch {
	case e.Mode == filemode.Symlink:
		return &Rejection{ReasonSymlink, path}
	case e.Mode == filemode.Submodule:
		return &Rejection{ReasonGitlink, path}
	case existed && pe.Mode != mode:
		return &Rejection{ReasonModeChange, fmt.Sprintf("%s %s -> %s", path, pe.Mode, mode)}
	case e.Mode == filemode.Dir:
		sub, err := object.GetTree(d.s, e.Hash)
		if err != nil {
			return &Rejection{ReasonObjectMissing, path + "/"}
		}
		return d.walk(sub, path+"/")
	case !InScope(path, d.scope):
		return &Rejection{ReasonOutOfScope, path}
	}
	return d.blob(e.Hash, path)
}

func (d *differ) blob(hash plumbing.Hash, path string) *Rejection {
	blob, err := object.GetBlob(d.s, hash)
	if err != nil {
		return &Rejection{ReasonObjectMissing, path}
	}
	r, err := blob.Reader()
	if err != nil {
		return &Rejection{ReasonObjectMissing, path}
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return &Rejection{ReasonObjectMissing, path}
	}
	if name := SecretShaped(data); name != "" {
		return &Rejection{ReasonSecret, path + " (" + name + ")"}
	}
	return nil
}

// deletions checks every parent blob that the new tree no longer has.
func (d *differ) deletions() *Rejection {
	for path, pe := range d.parent {
		if pe.Type != github.TreeTypeBlob || d.seen[path] || d.underUnchanged(path) {
			continue
		}
		if !InScope(path, d.scope) {
			return &Rejection{ReasonOutOfScope, path + " (deleted)"}
		}
	}
	return nil
}

func (d *differ) underUnchanged(path string) bool {
	for _, prefix := range d.unchanged {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// InScope reports whether path is under one of the prefixes: equal to it,
// inside the directory it names, or matching a glob pattern. No prefixes allows nothing.
func InScope(path string, prefixes []string) bool {
	return fixture.InScope(path, prefixes)
}

// secretPatterns are the key shapes the built-in scan refuses in a changed
// blob: the OpenRouter shape internal/intake redacts (sk-or-...), GitHub,
// AWS, Google, Slack and OpenAI key prefixes, and PEM private keys. The
// contract names gitleaks; this scan is the publisher's own, runs with no
// binary on the Cloud Run image, and is deliberately narrower than
// intake's second pattern (any 32+ run of base64 characters), which would
// reject every lockfile digest.
var secretPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"openrouter-key", regexp.MustCompile(`sk-or-[A-Za-z0-9_-]{16,}`)},
	{"github-token", regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}\b|\bgithub_pat_[A-Za-z0-9_]{22,}\b`)},
	{"aws-access-key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"google-api-key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{"slack-token", regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`)},
	{"openai-key", regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9]{32,}\b`)},
	{"private-key", regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?PRIVATE KEY-----`)},
}

// SecretShaped returns the name of the first secret pattern data matches,
// or an empty string.
func SecretShaped(data []byte) string {
	for _, p := range secretPatterns {
		if p.re.Match(data) {
			return p.name
		}
	}
	return ""
}
