package gcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const goodSHA = "0123456789abcdef0123456789abcdef01234567"

// The bundler is tested end to end against the host's `git http-backend`
// (smart HTTP, the protocol GitHub serves) and the bundle it produces is
// read back by the host's `git bundle list-heads` and `git clone`, the two
// commands the launcher runs on it. Host git runs with no global or system
// configuration so the result does not depend on the machine.

// hostGit is the git executable the tests use as the reference
// implementation; its absence fails the test, it never skips.
func hostGit(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("host git is required by the bundle round-trip tests: %v", err)
	}
	return path
}

// gitEnv is a configuration-free environment for host git.
func gitEnv() []string {
	return []string{
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "HOME=/nonexistent",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_AUTHOR_DATE=2026-10-28T00:00:00Z",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_COMMITTER_DATE=2026-10-28T00:00:00Z",
		"PATH=" + os.Getenv("PATH"),
	}
}

// gitRun runs host git in dir and returns trimmed stdout.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(hostGit(t), args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// sourceRepo is a served repository: its root (GIT_PROJECT_ROOT), the
// wanted commit (with a parent and a later commit on top, so it is
// neither a root nor a tip) and the tip.
type sourceRepo struct {
	root, dir, wanted, tip string
}

func newSourceRepo(t *testing.T) sourceRepo {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "o", "r.git")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "init", "--quiet", "--initial-branch=main")
	gitRun(t, dir, "config", "uploadpack.allowReachableSHA1InWant", "true")
	commit := func(name, content string) string {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, dir, "add", name)
		gitRun(t, dir, "commit", "--quiet", "-m", name)
		return gitRun(t, dir, "rev-parse", "HEAD")
	}
	commit("a.txt", "first\n")
	wanted := commit("b.txt", "second\n")
	tip := commit("c.txt", "third\n")
	return sourceRepo{root: root, dir: dir, wanted: wanted, tip: tip}
}

// serveGit serves root through `git http-backend`, refusing any request
// without the installation token as `x-access-token` basic auth (401).
func serveGit(t *testing.T, root, token string) (*httptest.Server, *[]string) {
	t.Helper()
	backend := &cgi.Handler{
		Path: hostGit(t), Args: []string{"http-backend"},
		Env: append(gitEnv(), "GIT_PROJECT_ROOT="+root, "GIT_HTTP_EXPORT_ALL=1"),
	}
	var urls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		urls = append(urls, r.URL.String())
		user, password, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || password != token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &urls
}

func TestBundleRoundTripsThroughGitClone(t *testing.T) {
	// Arrange
	src := newSourceRepo(t)
	srv, urls := serveGit(t, src.root, "ghs_installation")
	staging := t.TempDir()
	b := &SourceBundler{Tokens: tokens{value: "ghs_installation"}, Base: srv.URL, TempDir: staging}

	// Act
	stream, err := b.Bundle(context.Background(), "o/r", src.wanted)

	// Assert: the pack stays staged until the stream is closed; the
	// launcher's two commands accept the bundle and the checkout is the
	// wanted commit with its history.
	if err != nil {
		t.Fatal(err)
	}
	if staged, _ := os.ReadDir(staging); len(staged) != 1 {
		t.Fatalf("staged %v, want the one pack behind the open stream", staged)
	}
	data := readBundle(t, stream)
	work := t.TempDir()
	path := filepath.Join(work, "source.bundle")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	heads := gitRun(t, work, "bundle", "list-heads", path)
	if heads != src.wanted+" "+bundleRef {
		t.Fatalf("heads %q", heads)
	}
	if left, _ := os.ReadDir(staging); len(left) != 0 {
		t.Fatalf("staged pack left behind: %v", left)
	}
	gitRun(t, work, "clone", "--quiet", path, "clone")
	clone := filepath.Join(work, "clone")
	gitRun(t, clone, "checkout", "--quiet", "--detach", src.wanted)
	switch {
	case gitRun(t, clone, "rev-parse", "HEAD") != src.wanted:
		t.Fatal("checkout is not the wanted commit")
	case gitRun(t, clone, "rev-list", "--count", "HEAD") != "2":
		t.Fatal("history is not complete")
	}
	for _, u := range *urls {
		if strings.Contains(u, "ghs_installation") {
			t.Fatalf("token in a URL: %s", u)
		}
	}
}

func TestBundleCarriesNoLaterCommit(t *testing.T) {
	// Arrange
	src := newSourceRepo(t)
	srv, _ := serveGit(t, src.root, "t")
	b := &SourceBundler{Tokens: tokens{value: "t"}, Base: srv.URL}

	// Act
	stream, err := b.Bundle(context.Background(), "o/r", src.wanted)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	data := readBundle(t, stream)
	if err := checkPack(bytes.NewReader(data[bytes.Index(data, []byte("\n\n"))+2:]), src.tip); !errors.Is(err, ErrRemote) {
		t.Fatalf("the tip after the wanted commit is in the bundle: %v", err)
	}
}

func TestBundleMapsFailures(t *testing.T) {
	src := newSourceRepo(t)
	srv, _ := serveGit(t, src.root, "good")
	cases := map[string]struct {
		bundler func() *SourceBundler
		repo    string
		sha     string
		want    error
	}{
		"nil":            {func() *SourceBundler { return nil }, "o/r", goodSHA, ErrInvalidDeps},
		"no tokens":      {func() *SourceBundler { return &SourceBundler{} }, "o/r", goodSHA, ErrInvalidDeps},
		"bad repository": {func() *SourceBundler { return &SourceBundler{Tokens: tokens{}} }, "o", goodSHA, ErrInvalidSource},
		"short sha":      {func() *SourceBundler { return &SourceBundler{Tokens: tokens{}} }, "o/r", "abc", ErrInvalidSource},
		"token failure":  {func() *SourceBundler { return &SourceBundler{Tokens: tokens{err: errBoom}} }, "o/r", goodSHA, errBoom},
		"wrong token": {func() *SourceBundler {
			return &SourceBundler{Tokens: tokens{value: "bad"}, Base: srv.URL}
		}, "o/r", src.wanted, ErrUnauthorized},
		"no repository": {func() *SourceBundler {
			return &SourceBundler{Tokens: tokens{value: "good"}, Base: srv.URL}
		}, "o/missing", src.wanted, ErrNotFound},
		"unknown commit": {func() *SourceBundler {
			return &SourceBundler{Tokens: tokens{value: "good"}, Base: srv.URL}
		}, "o/r", goodSHA, ErrRemote},
		"over the bound": {func() *SourceBundler {
			return &SourceBundler{Tokens: tokens{value: "good"}, Base: srv.URL, MaxBytes: 16}
		}, "o/r", src.wanted, ErrRemote},
		"bad endpoint": {func() *SourceBundler {
			return &SourceBundler{Tokens: tokens{value: "good"}, Base: "http://[::1"}
		}, "o/r", src.wanted, ErrInvalidDeps},
		"unreachable": {func() *SourceBundler {
			return &SourceBundler{Tokens: tokens{value: "good"}, Base: "http://127.0.0.1:1"}
		}, "o/r", src.wanted, ErrRemote},
		"no staging directory": {func() *SourceBundler {
			return &SourceBundler{Tokens: tokens{value: "good"}, Base: srv.URL, TempDir: filepath.Join(t.TempDir(), "missing")}
		}, "o/r", src.wanted, ErrRemote},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			stream, err := tc.bundler().Bundle(context.Background(), tc.repo, tc.sha)

			// Assert
			if !errors.Is(err, tc.want) || stream != nil {
				t.Fatalf("want %v, got %v (stream %v)", tc.want, err, stream)
			}
		})
	}
}

// answer serves every upload-pack request with NAK followed by body.
func answer(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		_, _ = w.Write(append([]byte("0008NAK\n"), body...))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBundleRefusesAPackItCannotUse(t *testing.T) {
	src := newSourceRepo(t)
	wantedPack := packOf(t, src.dir, src.wanted+"\n")
	cases := map[string][]byte{
		"garbage":                  []byte("PACK not really"),
		"pack without the commit":  packOf(t, src.dir, src.tip+"\n^"+src.wanted+"\n"),
		"truncated pack of commit": wantedPack[:len(wantedPack)/2],
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			staging := t.TempDir()
			b := &SourceBundler{Tokens: tokens{value: "t"}, Base: answer(t, body).URL, TempDir: staging}

			// Act
			stream, err := b.Bundle(context.Background(), "o/r", src.wanted)

			// Assert
			if !errors.Is(err, ErrRemote) || stream != nil {
				t.Fatalf("want ErrRemote, got %v", err)
			}
			if left, _ := os.ReadDir(staging); len(left) != 0 {
				t.Fatalf("staged pack left behind: %v", left)
			}
		})
	}
}

// packOf is `git pack-objects --revs --stdout` of the revisions on stdin,
// as raw bytes.
func packOf(t *testing.T, dir, revs string) []byte {
	t.Helper()
	cmd := exec.Command(hostGit(t), "pack-objects", "--revs", "--stdout")
	cmd.Dir = dir
	cmd.Env = gitEnv()
	cmd.Stdin = strings.NewReader(revs)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The default bound is 512 MiB and a pack one byte over the configured
// bound is refused without staging it whole.
func TestStageBoundsThePack(t *testing.T) {
	// Arrange
	staging := t.TempDir()
	b := &SourceBundler{MaxBytes: 4, TempDir: staging}

	// Act
	f, err := b.stage(strings.NewReader("12345"))
	ok, okErr := b.stage(strings.NewReader("1234"))

	// Assert
	if !errors.Is(err, ErrRemote) || f != nil {
		t.Fatalf("over the bound: %v %v", f, err)
	}
	if okErr != nil {
		t.Fatalf("at the bound: %v", okErr)
	}
	if info, statErr := ok.Stat(); statErr != nil || info.Size() != 4 {
		t.Fatalf("at the bound: staged %v (%v), want 4 bytes", info, statErr)
	}
	discard(ok)
	if left, _ := os.ReadDir(staging); len(left) != 0 {
		t.Fatalf("staged pack left behind: %v", left)
	}
	if DefaultMaxBundleBytes != 512<<20 {
		t.Fatalf("default bound %d", DefaultMaxBundleBytes)
	}
}

// A staged pack that can no longer be read is an ErrRemote, not a short
// bundle.
func TestAssembleRefusesAClosedPack(t *testing.T) {
	// Arrange
	f, err := os.CreateTemp(t.TempDir(), "pack")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	// Act
	stream, err := assemble(f, goodSHA)

	// Assert
	if !errors.Is(err, ErrRemote) || stream != nil {
		t.Fatalf("want ErrRemote, got %v", err)
	}
}

// readBundle reads a bundle stream whole and closes it; closing must
// discard the staged pack.
func readBundle(t *testing.T, stream io.ReadCloser) []byte {
	t.Helper()
	data, err := io.ReadAll(stream)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	return data
}
