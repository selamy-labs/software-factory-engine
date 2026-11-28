// Package trustedrepo provides the single trusted choke point for all git repository
// operations and agent clone access across the software factory.
//
// Invariant C1 (I1): Only trustedrepo may execute the git binary or inspect files
// inside the agent clone. All agent commits are inspected exclusively through the
// trusted object store via alternates or fresh clones, never directly from untrusted
// working trees.
package trustedrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
)

// Identity settings for factory commits.
const (
	IdentityName  = "Software Factory"
	IdentityEmail = "factory@example.invalid"
)

// ErrGit indicates a git execution failure.
var ErrGit = errors.New("trustedrepo: git failed")

// Git runs git commands in a directory with strict security defaults.
type Git struct {
	Dir        string
	Env        []string
	AllowHooks bool
}

// Run executes git with args and returns trimmed stdout.
func (g Git) Run(ctx context.Context, args ...string) (string, error) {
	out, err := g.run(ctx, nil, args...)
	return strings.TrimSpace(string(out)), err
}

// RunRaw executes git with stdin and returns untrimmed stdout bytes.
func (g Git) RunRaw(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	return g.run(ctx, stdin, args...)
}

// ShowFile reads a file from a commit via git show commit:path in the trusted repository.
func ShowFile(ctx context.Context, dir, commit, path string) ([]byte, error) {
	return Git{Dir: dir}.RunRaw(ctx, nil, "show", commit+":"+path)
}

func (g Git) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	var out bytes.Buffer
	if err := g.runTo(ctx, stdin, &out, args...); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (g Git) runTo(ctx context.Context, stdin []byte, output io.Writer, args ...string) error {
	safeArgs := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.commitGraph=false",
		"-c", "core.multiPackIndex=false",
		"-c", "pack.useBitmaps=false",
		"-c", "include.path=/dev/null",
		"-c", "credential.helper=",
		"-c", "core.sshCommand=/bin/false",
		"-c", "core.askPass=",
		"-c", "status.showUntrackedFiles=all",
		"--no-replace-objects",
	}
	if !g.AllowHooks {
		safeArgs = append(safeArgs, "-c", "core.hooksPath=/dev/null")
	}
	safeArgs = append(safeArgs, args...)

	pathVal := credentials.Getenv(credentials.KeyPath)
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	defaults := []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=" + IdentityName,
		"GIT_AUTHOR_EMAIL=" + IdentityEmail,
		"GIT_COMMITTER_NAME=" + IdentityName,
		"GIT_COMMITTER_EMAIL=" + IdentityEmail,
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"PATH=" + pathVal,
		"HOME=/dev/null",
	}

	opt := procrun.Options{
		Dir:     g.Dir,
		Env:     mergeEnv(defaults, g.Env),
		Timeout: 30 * time.Second,
	}
	if stdin != nil {
		opt.Stdin = bytes.NewReader(stdin)
	}

	opt.Stdout = output
	if _, err := procrun.Run(ctx, opt, procrun.NewGitProgram(), safeArgs...); err != nil {
		return fmt.Errorf("%w %s: %w", ErrGit, strings.Join(args, " "), err)
	}
	return nil
}

func mergeEnv(defaults, overrides []string) []string {
	keys := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		if idx := strings.IndexByte(kv, '='); idx != -1 {
			keys[kv[:idx]] = true
		}
	}
	var res []string
	for _, kv := range defaults {
		if idx := strings.IndexByte(kv, '='); idx != -1 && keys[kv[:idx]] {
			continue
		}
		res = append(res, kv)
	}
	return append(res, overrides...)
}

// CloneBundle initializes the trusted store and working clone from a verified source bundle.
func CloneBundle(ctx context.Context, bundlePath, storeDir, cloneDir, parentSha string) error {
	rootGit := Git{Dir: filepath.Dir(storeDir)}
	heads, err := rootGit.Run(ctx, "bundle", "list-heads", bundlePath)
	if err != nil {
		return fmt.Errorf("bundle-invalid: %w", err)
	}
	if !bundleHasHead(heads, parentSha) {
		return errors.New("bundle-tip-mismatch")
	}

	if _, err := rootGit.Run(ctx, "clone", "--quiet", bundlePath, storeDir); err != nil {
		return fmt.Errorf("clone-failed: %w", err)
	}
	if _, err := (Git{Dir: storeDir}).Run(ctx, "checkout", "--quiet", "--detach", parentSha); err != nil {
		return fmt.Errorf("checkout-failed: %w", err)
	}
	if _, err := rootGit.Run(ctx, "clone", "--quiet", "--local", storeDir, cloneDir); err != nil {
		return fmt.Errorf("clone-failed: %w", err)
	}
	if _, err := (Git{Dir: cloneDir}).Run(ctx, "checkout", "--quiet", "--detach", parentSha); err != nil {
		return fmt.Errorf("checkout-failed: %w", err)
	}
	return nil
}

func bundleHasHead(heads, sha string) bool {
	for _, line := range strings.Split(heads, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == sha {
			return true
		}
	}
	return false
}

const (
	sysOpenat2        = 437 // Linux x86_64 and arm64 SYS_OPENAT2
	resolveNoSymlinks = 0x04
	resolveBeneath    = 0x08
)

type openHow struct {
	Flags   uint64
	Mode    uint64
	Resolve uint64
}

func openDirComponent(curFd int, comp string) (int, error) {
	if comp == "" || comp == "." || comp == ".." {
		return -1, fmt.Errorf("invalid path component %q", comp)
	}
	nextFd, err := syscall.Openat(curFd, comp, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("insecure intermediate ref directory component %q: %w", comp, err)
	}
	return nextFd, nil
}

func openLeafComponent(curFd int, comp string) (int, error) {
	if comp == "" || comp == "." || comp == ".." {
		return -1, fmt.Errorf("invalid path component %q", comp)
	}
	leafFd, err := syscall.Openat(curFd, comp, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open leaf file %q: %w", comp, err)
	}
	return leafFd, nil
}

func openComponentStepwise(baseFd int, components []string) (int, error) {
	if len(components) == 0 {
		return -1, fmt.Errorf("empty path components")
	}
	curFd, err := syscall.Dup(baseFd)
	if err != nil {
		return -1, fmt.Errorf("dup base directory: %w", err)
	}
	defer func() {
		if curFd >= 0 {
			_ = syscall.Close(curFd)
		}
	}()

	for _, comp := range components[:len(components)-1] {
		nextFd, err := openDirComponent(curFd, comp)
		if err != nil {
			return -1, err
		}
		_ = syscall.Close(curFd)
		curFd = nextFd
	}

	return openLeafComponent(curFd, components[len(components)-1])
}

func tryOpenat2(baseFd int, cleanRel string) (int, bool, error) {
	how := openHow{
		Flags:   uint64(syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC),
		Resolve: resolveNoSymlinks | resolveBeneath,
	}
	pathBytes, err := syscall.BytePtrFromString(cleanRel)
	if err != nil {
		return -1, false, fmt.Errorf("invalid path string: %w", err)
	}
	r1, _, errno := syscall.Syscall6(
		sysOpenat2,
		uintptr(baseFd),
		uintptr(unsafe.Pointer(pathBytes)),
		uintptr(unsafe.Pointer(&how)),
		unsafe.Sizeof(how),
		0,
		0,
	)
	if errno == 0 {
		return int(r1), true, nil
	}
	if errno == syscall.ENOSYS || errno == syscall.EPERM || errno == syscall.EOPNOTSUPP {
		return -1, false, nil
	}
	if errno == syscall.ELOOP {
		return -1, false, fmt.Errorf("insecure intermediate ref directory component %s: %w", cleanRel, errno)
	}
	return -1, false, fmt.Errorf("open metadata path %s: %w", cleanRel, errno)
}

var forceStepwiseFallbackForTest = false

// Openat2Beneath opens cleanRel relative to baseFd using openat2 with
// RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS, falling back to stepwise component
// traversal with Openat and O_NOFOLLOW if the kernel does not support openat2.
func Openat2Beneath(baseFd int, cleanRel string) (int, error) {
	if cleanRel == "" || cleanRel == "." {
		return -1, errors.New("invalid empty or dot relative path")
	}
	cleanRel = filepath.Clean(cleanRel)
	if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") {
		return -1, fmt.Errorf("insecure path escapes root: %s", cleanRel)
	}
	if !forceStepwiseFallbackForTest {
		fd, ok, err := tryOpenat2(baseFd, cleanRel)
		if ok {
			return fd, nil
		}
		if err != nil {
			return -1, err
		}
	}
	components := strings.Split(cleanRel, string(filepath.Separator))
	return openComponentStepwise(baseFd, components)
}

func openRelativeFd(cloneDir, cleanRel string) (int, error) {
	baseFd, err := syscall.Open(cloneDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open clone base directory %s: %w", cloneDir, err)
	}
	defer func() {
		_ = syscall.Close(baseFd)
	}()

	return Openat2Beneath(baseFd, cleanRel)
}

func readAndValidateFile(fileFd int, cleanRel string, maxBytes int64) ([]byte, error) {
	f := os.NewFile(uintptr(fileFd), cleanRel)
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat metadata file %s: %w", cleanRel, err)
	}
	if !stat.Mode().IsRegular() {
		return nil, fmt.Errorf("insecure metadata file %s: fd mode is %v (not regular file)", cleanRel, stat.Mode())
	}
	if stat.Size() > maxBytes {
		return nil, fmt.Errorf("metadata file %s exceeds max size %d bytes (size: %d)", cleanRel, maxBytes, stat.Size())
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("metadata file %s read exceeded max size %d bytes", cleanRel, maxBytes)
	}
	return data, nil
}

func safeReadMetadataFileRelative(ctx context.Context, cloneDir, relPath string, maxBytes int64) ([]byte, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cleanRel := filepath.Clean(filepath.FromSlash(relPath))
	if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") || cleanRel == "." {
		return nil, fmt.Errorf("insecure metadata relative path: %q", relPath)
	}

	fileFd, err := openRelativeFd(cloneDir, cleanRel)
	if err != nil {
		return nil, err
	}
	return readAndValidateFile(fileFd, cleanRel, maxBytes)
}

func safeReadMetadataFile(path string, maxBytes int64) ([]byte, error) {
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	base := filepath.Base(cleanPath)
	return safeReadMetadataFileRelative(context.Background(), dir, base, maxBytes)
}

// ReadAgentCommitSHAContext is the ONLY function permitted to read the agent clone's .git metadata.
// It parses .git/HEAD and resolves packed or symbolic references to a 40-character hex commit SHA
// under an enforced bounded deadline.
func ReadAgentCommitSHAContext(ctx context.Context, cloneDir string) (string, error) {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	type result struct {
		sha string
		err error
	}
	done := make(chan result, 1)
	go func() {
		sha, err := readAgentCommitSHAInternal(ctx, cloneDir)
		done <- result{sha: sha, err: err}
	}()

	select {
	case res := <-done:
		return res.sha, res.err
	case <-ctx.Done():
		return "", fmt.Errorf("read-head timed out: %w", ctx.Err())
	}
}

// ReadAgentCommitSHA parses .git/HEAD under an enforced 5-second deadline.
func ReadAgentCommitSHA(cloneDir string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return ReadAgentCommitSHAContext(ctx, cloneDir)
}

func readAgentCommitSHAInternal(ctx context.Context, cloneDir string) (string, error) {
	data, err := safeReadMetadataFileRelative(ctx, cloneDir, filepath.Join(".git", "HEAD"), 4096)
	if err != nil {
		return "", fmt.Errorf("read-head: %w", err)
	}
	content := strings.TrimSpace(string(data))
	sha, err := parseRefContent(ctx, cloneDir, content)
	if err != nil {
		return "", err
	}
	if !isHex40(sha) {
		return "", fmt.Errorf("malformed-commit-sha: %q", sha)
	}
	return sha, nil
}

func validateRefRel(refRel, cloneDir string) (string, error) {
	if !strings.HasPrefix(refRel, "refs/") || strings.Contains(refRel, "..") {
		return "", fmt.Errorf("insecure ref path in HEAD: %q", refRel)
	}
	cleanRef := filepath.Clean(filepath.FromSlash(refRel))
	refPath := filepath.Join(cloneDir, ".git", cleanRef)
	expectedPrefix := filepath.Join(cloneDir, ".git", "refs") + string(filepath.Separator)
	if !strings.HasPrefix(refPath, expectedPrefix) && refPath != filepath.Join(cloneDir, ".git", "refs") {
		return "", fmt.Errorf("ref path escapes .git/refs: %q", refPath)
	}
	return cleanRef, nil
}

func parseRefContent(ctx context.Context, cloneDir, content string) (string, error) {
	if !strings.HasPrefix(content, "ref: ") {
		return content, nil
	}
	refRel := strings.TrimSpace(strings.TrimPrefix(content, "ref: "))
	cleanRef, err := validateRefRel(refRel, cloneDir)
	if err != nil {
		return "", err
	}

	refPath := filepath.Join(".git", cleanRef)
	refData, err := safeReadMetadataFileRelative(ctx, cloneDir, refPath, 4096)
	if err == nil {
		return strings.TrimSpace(string(refData)), nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOENT) && !strings.Contains(err.Error(), "no such file") {
		return "", err
	}
	return readPackedRefContext(ctx, cloneDir, refRel)
}

func readPackedRef(cloneDir, refRel string) (string, error) {
	return readPackedRefContext(context.Background(), cloneDir, refRel)
}

func readPackedRefContext(ctx context.Context, cloneDir, refRel string) (string, error) {
	data, err := safeReadMetadataFileRelative(ctx, cloneDir, filepath.Join(".git", "packed-refs"), 256*1024)
	if err != nil {
		return "", fmt.Errorf("read-packed-refs: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "^") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 2 && fields[1] == refRel {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("ref %q not found in packed-refs", refRel)
}

func isHex40(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validateAgentObjectsDir(objectsDir string) error {
	info, err := os.Lstat(objectsDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("insecure agent objects directory: %v", err)
	}
	agentAlt := filepath.Join(objectsDir, "info", "alternates")
	if _, err := os.Lstat(agentAlt); err == nil {
		return fmt.Errorf("agent clone contains unauthorized alternates file %s", agentAlt)
	}
	return nil
}

func validateAgentObjectEntry(path string, fi os.FileInfo) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("symlink detected in agent objects: %s", path)
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return fmt.Errorf("non-regular file detected in agent objects: %s", path)
	}
	return nil
}

// AttachAgentObjects writes the agent clone's object directory to the trusted store's alternates.
func AttachAgentObjects(storeDir, cloneDir string) error {
	objectsDir := filepath.Join(cloneDir, ".git", "objects")
	if err := validateAgentObjectsDir(objectsDir); err != nil {
		return err
	}

	// Reject symlinks and non-regular files inside agent objects directory
	err := filepath.Walk(objectsDir, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return validateAgentObjectEntry(path, fi)
	})
	if err != nil {
		return fmt.Errorf("agent objects validation failed: %w", err)
	}

	altDir := filepath.Join(storeDir, ".git", "objects", "info")
	if err := os.MkdirAll(altDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(altDir, "alternates"), []byte(objectsDir+"\n"), 0o644)
}

// VerifyAncestry checks that head descends from base in storeDir.
func VerifyAncestry(ctx context.Context, storeDir, base, head string) error {
	g := Git{Dir: storeDir}
	if _, err := g.Run(ctx, "merge-base", "--is-ancestor", base, head); err != nil {
		return fmt.Errorf("ancestry-violation: commit %s is not an ancestor of %s: %w", base, head, err)
	}
	return nil
}

// SetupGatingWorkspace clones from the trusted store into gatingDir detached at head.
func SetupGatingWorkspace(ctx context.Context, storeDir, baseCommit, head, gatingDir string) (string, error) {
	g := Git{Dir: storeDir}
	if _, err := g.Run(ctx, "clone", "--quiet", "--local", storeDir, gatingDir); err != nil {
		return "", fmt.Errorf("clone-gating-workspace: %w", err)
	}
	gateGit := Git{Dir: gatingDir}
	if _, err := gateGit.Run(ctx, "checkout", "--quiet", "--detach", head); err != nil {
		return "", fmt.Errorf("checkout-gating-workspace: %w", err)
	}
	tree, err := gateGit.Run(ctx, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", fmt.Errorf("rev-parse-tree: %w", err)
	}
	remotesDir := filepath.Join(gatingDir, ".git", "refs", "remotes", "origin")
	_ = os.MkdirAll(remotesDir, 0o755)
	if _, err := gateGit.Run(ctx, "update-ref", "refs/remotes/origin/main", baseCommit); err != nil {
		return "", fmt.Errorf("update-ref origin/main: %w", err)
	}
	return tree, nil
}

// RevParseHead returns the commit SHA of HEAD in dir.
func RevParseHead(ctx context.Context, dir string) (string, error) {
	return (Git{Dir: dir}).Run(ctx, "rev-parse", "HEAD")
}

// ReadCommitObjectMessage verifies the object at head in storeDir is a commit and returns its commit message.
func ReadCommitObjectMessage(ctx context.Context, storeDir, head string) (string, error) {
	g := Git{Dir: storeDir}
	objType, err := g.Run(ctx, "cat-file", "-t", head)
	if err != nil || objType != "commit" {
		return "", fmt.Errorf("invalid commit object: %w", err)
	}
	return g.Run(ctx, "log", "-1", "--format=%B", head)
}

// CheckCleanWorktree verifies git status in dir is clean.
func CheckCleanWorktree(ctx context.Context, dir string) error {
	status, err := (Git{Dir: dir}).Run(ctx, "status", "--porcelain", "--ignored")
	if err != nil {
		return fmt.Errorf("status-failed: %w", err)
	}
	if strings.TrimSpace(status) != "" {
		return errors.New("dirty-worktree")
	}
	return nil
}

func isDefinitionPath(f string, defPaths []string) bool {
	cleanF := filepath.Clean(f)
	for _, p := range defPaths {
		cleanP := filepath.Clean(p)
		if cleanF == cleanP || strings.HasPrefix(cleanF, cleanP+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// CheckDefinitionsUntouched ensures no protected file was touched between base and head.
func CheckDefinitionsUntouched(ctx context.Context, storeDir, base, head string, defPaths []string, isProtected func(string) bool) error {
	g := Git{Dir: storeDir}
	out, err := g.Run(ctx, "diff-tree", "-r", "--name-only", "--no-commit-id", base, head)
	if err != nil {
		return fmt.Errorf("diff-tree-failed: %w", err)
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.TrimSpace(line)
		if f == "" {
			continue
		}
		if (isProtected != nil && isProtected(f)) || isDefinitionPath(f, defPaths) {
			return fmt.Errorf("gate-definition-modified: %s", f)
		}
	}
	return nil
}

// OverlayBaseDefinitions overlays baseCommit definitions onto gatingDir using git archive piped to tar.
func OverlayBaseDefinitions(ctx context.Context, storeDir, baseCommit, gatingDir string, defPaths []string) error {
	if len(defPaths) == 0 {
		return nil
	}
	archiveArgs := append([]string{"archive", baseCommit, "--"}, defPaths...)
	archiveData, err := (Git{Dir: storeDir}).RunRaw(ctx, nil, archiveArgs...)
	if err != nil {
		return fmt.Errorf("git archive: %w", err)
	}

	tarOpt := procrun.Options{
		Dir:   gatingDir,
		Stdin: bytes.NewReader(archiveData),
	}
	if _, err := procrun.Run(ctx, tarOpt, procrun.NewTarProgram(), "-x", "-C", gatingDir); err != nil {
		return fmt.Errorf("tar extract: %w", err)
	}
	return nil
}

func isZeroSHA(sha string) bool {
	for i := 0; i < len(sha); i++ {
		if sha[i] != '0' {
			return false
		}
	}
	return len(sha) == 40
}

// DeriveGateDefinitionPaths discovers all gate definition files from baseCommit using trusted Git operations.
func DeriveGateDefinitionPaths(ctx context.Context, dir, baseCommit string) ([]string, error) {
	return runner.DeriveGateDefinitionPaths(ctx, Git{Dir: dir}, baseCommit)
}

// Pack renders the commit range parentSha..commit as packfile bytes.
func Pack(ctx context.Context, dir, parentSha, commit string) ([]byte, error) {
	var revs []byte
	if parentSha != "" && !isZeroSHA(parentSha) {
		revs = []byte(fmt.Sprintf("%s\n^%s\n", commit, parentSha))
	} else {
		revs = []byte(commit + "\n")
	}
	return (Git{Dir: dir}).RunRaw(ctx, revs, "pack-objects", "--revs", "--stdout", "--delta-base-offset")
}

// Patch returns the binary-safe diff of two exact commits, bounded by maxBytes.
func Patch(ctx context.Context, dir, base, head string, maxBytes int64) ([]byte, error) {
	if !isHex40(base) || !isHex40(head) || maxBytes <= 0 {
		return nil, errors.New("trustedrepo: invalid patch inputs")
	}
	writer := &patchWriter{remaining: maxBytes}
	if err := (Git{Dir: dir}).runTo(ctx, nil, writer, "diff", "--binary", "--no-ext-diff", "--no-textconv", base, head, "--"); err != nil {
		return nil, err
	}
	return writer.buffer.Bytes(), nil
}

type patchWriter struct {
	buffer    bytes.Buffer
	remaining int64
}

func (w *patchWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.remaining {
		return 0, errors.New("trustedrepo: patch exceeds limit")
	}
	n, err := w.buffer.Write(data)
	w.remaining -= int64(n)
	return n, err
}
