package gcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

// DefaultGitHubBase is where repositories are fetched from.
const DefaultGitHubBase = "https://github.com"

// DefaultMaxBundleBytes bounds the fetched pack: 512 MiB. It is below the
// launcher's bound on any object it downloads (cmd/launcher, maxBody), so a
// bundle the launcher would refuse is refused here first, and it bounds
// the controller's memory: the staged pack file is the only full copy of
// the pack, and on Cloud Run, whose filesystem is in memory, it counts
// against the instance's memory (contracts/infrastructure.md, layer 10:
// the controller's memory limit covers it).
const DefaultMaxBundleBytes = 512 << 20

// SourceBundler is the credentials.SourceBundler, in process over go-git's
// smart-HTTP transport: it fetches the history of exactly one commit of
// the repository with the reader App's installation token and returns it
// as a `git bundle` (v2) under bundleRef (contracts/infrastructure.md
// *Credential handoff* step 1). No `git` executable is involved, so it
// runs in the distroless controller image.
//
// The fetch is one upload-pack request that wants the commit and has
// nothing, so the server answers with a complete (never thin) pack of the
// commit and its ancestry. A depth-1 fetch is deliberately not used: a v2
// bundle cannot express a shallow boundary (only prerequisites the
// receiver must already hold), so `git clone` refuses a bundle whose
// commit lacks its parents. The pack is streamed to a temporary file (at
// most MaxBytes) and parsed once from it with bounded memory (go-git's
// seekable parser keeps an index and a bounded object cache, never every
// object), which checks its checksum and that the commit is in it. Bundle
// then returns the bundle as a stream: the line `# v2 git bundle`, one ref
// line `<sha> refs/heads/factory-source`, a blank line, then the pack read
// from the file, so no second copy of the pack is ever made. Closing the
// stream removes the file; on an error it is removed before Bundle returns.
//
// The token is the BasicAuth password (`x-access-token`) of that one
// request; it is never logged, returned or written anywhere.
type SourceBundler struct {
	// Tokens yields the reader App installation token for a repository.
	Tokens TokenSource
	// Base is the Git host; empty means DefaultGitHubBase.
	Base string
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
	// MaxBytes bounds the pack; zero means DefaultMaxBundleBytes.
	MaxBytes int64
	// TempDir is where the pack is staged; empty means os.TempDir().
	TempDir string
}

// bundleRef is the ref the fetched commit is bundled under; the launcher
// lists the bundle's heads, clones it and checks out parent_sha by hash.
const bundleRef = "refs/heads/factory-source"

// bundleSignature is the first line of a v2 git bundle.
const bundleSignature = "# v2 git bundle\n"

var (
	repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	shaPattern        = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// ErrInvalidSource is returned when the repository or commit is malformed.
var ErrInvalidSource = fmt.Errorf("%w: source", ErrInvalidDeps)

// Bundle implements credentials.SourceBundler. The caller must Close the
// returned stream.
func (b *SourceBundler) Bundle(ctx context.Context, repository, sha string) (io.ReadCloser, error) {
	switch {
	case b == nil || b.Tokens == nil:
		return nil, fmt.Errorf("%w: bundler: Tokens is nil", ErrInvalidDeps)
	case !repositoryPattern.MatchString(repository):
		return nil, fmt.Errorf("%w: repository %q", ErrInvalidSource, repository)
	case !shaPattern.MatchString(sha):
		return nil, fmt.Errorf("%w: commit %q is not a full sha", ErrInvalidSource, sha)
	}
	owner, repo, _ := strings.Cut(repository, "/")
	token, err := b.Tokens.InstallationToken(ctx, owner, repo)
	if err != nil {
		return nil, fmt.Errorf("gcp: bundle token: %w", err)
	}
	pack, err := b.fetchPack(ctx, repository, sha, token)
	if err != nil {
		return nil, err
	}
	stream, err := assemble(pack, sha)
	if err != nil {
		discard(pack)
		return nil, err
	}
	return stream, nil
}

// assemble checks the staged pack and returns the bundle stream: the
// header, then the pack read from its start. Closing it discards the pack.
func assemble(pack *os.File, sha string) (io.ReadCloser, error) {
	if err := checkPack(pack, sha); err != nil {
		return nil, err
	}
	if _, err := pack.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("%w: bundle: rewind pack: %v", ErrRemote, err)
	}
	header := bundleSignature + sha + " " + bundleRef + "\n\n"
	return &bundleStream{Reader: io.MultiReader(strings.NewReader(header), pack), pack: pack}, nil
}

// bundleStream is the bundle as Bundle returns it; Close discards the
// staged pack behind it.
type bundleStream struct {
	io.Reader
	pack *os.File
}

func (s *bundleStream) Close() error {
	discard(s.pack)
	return nil
}

// discard closes and removes a staged pack.
func discard(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name())
}

// fetchPack is one upload-pack request: want sha, no haves, no depth, no
// side band (the answer after the NAK is the raw pack), no thin pack. The
// pack is streamed into a temporary file of at most the bound.
func (b *SourceBundler) fetchPack(ctx context.Context, repository, sha, token string) (*os.File, error) {
	base := b.Base
	if base == "" {
		base = DefaultGitHubBase
	}
	ep, err := transport.NewEndpoint(base + "/" + repository + ".git")
	if err != nil {
		return nil, fmt.Errorf("%w: bundle endpoint: %v", ErrInvalidDeps, err)
	}
	auth := &githttp.BasicAuth{Username: "x-access-token", Password: token}
	session, err := githttp.NewClient(orDefault(b.HTTP)).NewUploadPackSession(ep, auth)
	if err != nil {
		return nil, fmt.Errorf("%w: bundle: upload-pack session: %v", ErrRemote, err)
	}
	defer session.Close()
	req := packp.NewUploadPackRequest()
	req.Wants = []plumbing.Hash{plumbing.NewHash(sha)}
	req.Capabilities.Set(capability.OFSDelta)
	req.Capabilities.Set(capability.Agent, capability.DefaultAgent())
	resp, err := session.UploadPack(ctx, req)
	if err != nil {
		return nil, fetchError(err)
	}
	defer resp.Close()
	return b.stage(resp)
}

// stage copies at most the bound (plus one byte, to detect excess) of r
// into a new temporary file.
func (b *SourceBundler) stage(r io.Reader) (*os.File, error) {
	limit := b.MaxBytes
	if limit <= 0 {
		limit = DefaultMaxBundleBytes
	}
	f, err := os.CreateTemp(b.TempDir, "factory-pack-*")
	if err != nil {
		return nil, fmt.Errorf("%w: bundle: stage pack: %v", ErrRemote, err)
	}
	n, err := io.Copy(f, io.LimitReader(r, limit+1))
	switch {
	case err != nil:
		discard(f)
		return nil, fmt.Errorf("%w: bundle: read pack: %v", ErrRemote, err)
	case n > limit:
		discard(f)
		return nil, fmt.Errorf("%w: bundle: pack exceeds %d bytes", ErrRemote, limit)
	}
	return f, nil
}

// fetchError maps the transport's refusals onto the package's errors.
func fetchError(err error) error {
	switch {
	case errors.Is(err, transport.ErrAuthenticationRequired), errors.Is(err, transport.ErrAuthorizationFailed):
		return fmt.Errorf("%w: bundle: %v", ErrUnauthorized, err)
	case errors.Is(err, transport.ErrRepositoryNotFound):
		return fmt.Errorf("%w: bundle: %v", ErrNotFound, err)
	}
	return fmt.Errorf("%w: bundle: %v", ErrRemote, err)
}

// checkPack parses the pack from the seekable r with bounded memory (which
// verifies its checksum) and requires sha to be a commit in it.
func checkPack(r io.ReadSeeker, sha string) error {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("%w: bundle: rewind pack: %v", ErrRemote, err)
	}
	want := &commitObserver{want: plumbing.NewHash(sha)}
	parser, err := packfile.NewParser(packfile.NewScanner(r), want)
	if err != nil {
		return fmt.Errorf("%w: bundle: pack parser: %v", ErrRemote, err)
	}
	if _, err := parser.Parse(); err != nil {
		return fmt.Errorf("%w: bundle: unreadable pack: %v", ErrRemote, err)
	}
	if !want.found {
		return fmt.Errorf("%w: bundle: commit %s is not in the pack", ErrRemote, sha)
	}
	return nil
}

// commitObserver records whether the parser resolved the wanted hash as a
// commit. The parser reports each resolved object's header (its real type,
// deltas included) immediately before its content.
type commitObserver struct {
	want  plumbing.Hash
	last  plumbing.ObjectType
	found bool
}

func (o *commitObserver) OnHeader(uint32) error { return nil }

func (o *commitObserver) OnInflatedObjectHeader(t plumbing.ObjectType, _, _ int64) error {
	o.last = t
	return nil
}

func (o *commitObserver) OnInflatedObjectContent(h plumbing.Hash, _ int64, _ uint32, _ []byte) error {
	if h == o.want && o.last == plumbing.CommitObject {
		o.found = true
	}
	return nil
}

func (o *commitObserver) OnFooter(plumbing.Hash) error { return nil }
