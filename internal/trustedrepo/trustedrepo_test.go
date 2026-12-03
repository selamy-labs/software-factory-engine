package trustedrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestTrustedRepo_GitOperationsAndClone(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	g := Git{Dir: dir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}

	head, err := ReadAgentCommitSHA(dir)
	if err != nil {
		t.Fatalf("failed to read commit SHA: %v", err)
	}
	if len(head) != 40 {
		t.Fatalf("expected 40-char hex SHA, got: %s", head)
	}

	storeDir := filepath.Join(t.TempDir(), "store")
	if _, err := (Git{Dir: filepath.Dir(storeDir)}).Run(ctx, "clone", "--quiet", "--local", dir, storeDir); err != nil {
		t.Fatal(err)
	}

	// Verify ancestry
	if err := VerifyAncestry(ctx, storeDir, head, head); err != nil {
		t.Fatalf("ancestry check failed: %v", err)
	}

	// Setup gating workspace
	gatingDir := filepath.Join(t.TempDir(), "gating")
	tree, err := SetupGatingWorkspace(ctx, storeDir, head, head, gatingDir)
	if err != nil {
		t.Fatalf("setup gating workspace failed: %v", err)
	}
	if len(tree) != 40 {
		t.Fatalf("expected 40-char tree SHA, got: %s", tree)
	}

	// Check clean worktree
	if err := CheckCleanWorktree(ctx, gatingDir); err != nil {
		t.Fatalf("expected clean worktree, got: %v", err)
	}

	// Check definitions untouched
	err = CheckDefinitionsUntouched(ctx, storeDir, head, head, []string{"README.md"}, func(p string) bool { return false })
	if err != nil {
		t.Fatalf("expected definitions untouched, got: %v", err)
	}

	// Overlay base definitions
	if err := OverlayBaseDefinitions(ctx, storeDir, head, gatingDir, []string{"README.md"}); err != nil {
		t.Fatalf("overlay base definitions failed: %v", err)
	}

	// Pack
	pack, err := Pack(ctx, storeDir, "0000000000000000000000000000000000000000", head)
	if err != nil {
		t.Fatalf("pack failed: %v", err)
	}
	if len(pack) == 0 {
		t.Fatal("expected non-empty pack bytes")
	}
}

func TestTrustedRepo_AttachAgentObjects(t *testing.T) {
	workdir := t.TempDir()
	storeDir := filepath.Join(workdir, "store")
	cloneDir := filepath.Join(workdir, "clone")
	_ = os.MkdirAll(filepath.Join(storeDir, ".git", "objects"), 0o755)
	_ = os.MkdirAll(filepath.Join(cloneDir, ".git", "objects"), 0o755)

	if err := AttachAgentObjects(storeDir, cloneDir); err != nil {
		t.Fatalf("attach objects failed: %v", err)
	}
	altPath := filepath.Join(storeDir, ".git", "objects", "info", "alternates")
	data, err := os.ReadFile(altPath)
	if err != nil {
		t.Fatalf("failed to read alternates: %v", err)
	}
	if !strings.Contains(string(data), filepath.Join(cloneDir, ".git", "objects")) {
		t.Fatalf("unexpected alternates content: %s", string(data))
	}
}

func TestTrustedRepo_ReadPackedRefAndInvalidSHA(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	_ = os.MkdirAll(gitDir, 0o755)

	// Symbolic ref to missing
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	if _, err := ReadAgentCommitSHA(dir); err == nil {
		t.Fatal("expected error reading missing ref")
	}

	// Packed-refs with peeled tags
	packed := "# pack-refs with: peeled-tags\n1111111111111111111111111111111111111111 refs/heads/main\n"
	_ = os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(packed), 0o644)
	sha, err := ReadAgentCommitSHA(dir)
	if err != nil || sha != "1111111111111111111111111111111111111111" {
		t.Fatalf("expected sha, got: %s, err: %v", sha, err)
	}

	// Malformed SHA
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("not-a-valid-sha\n"), 0o644)
	if _, err := ReadAgentCommitSHA(dir); err == nil {
		t.Fatal("expected error for malformed SHA")
	}
}

func TestTrustedRepo_CloneBundleAndErrors(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	g := Git{Dir: dir, Env: []string{"CUSTOM_VAR=val", "GIT_AUTHOR_NAME=Override"}}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "file.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "first"); err != nil {
		t.Fatal(err)
	}
	head, _ := ReadAgentCommitSHA(dir)

	bundlePath := filepath.Join(dir, "repo.bundle")
	if _, err := g.Run(ctx, "bundle", "create", bundlePath, "HEAD"); err != nil {
		t.Fatal(err)
	}

	workdir := t.TempDir()
	storeDir := filepath.Join(workdir, "store")
	cloneDir := filepath.Join(workdir, "clone")

	// Success
	if err := CloneBundle(ctx, bundlePath, storeDir, cloneDir, head); err != nil {
		t.Fatalf("CloneBundle failed: %v", err)
	}

	// Mismatched parent
	storeDir2 := filepath.Join(workdir, "store2")
	cloneDir2 := filepath.Join(workdir, "clone2")
	if err := CloneBundle(ctx, bundlePath, storeDir2, cloneDir2, "1111111111111111111111111111111111111111"); err == nil {
		t.Fatal("expected tip mismatch error")
	}

	// Invalid bundle
	badBundle := filepath.Join(dir, "bad.bundle")
	_ = os.WriteFile(badBundle, []byte("garbage"), 0o644)
	if err := CloneBundle(ctx, badBundle, storeDir2, cloneDir2, head); err == nil {
		t.Fatal("expected bundle invalid error")
	}
}

func TestTrustedRepo_CheckCleanWorktreeAndDefinitionsUntouched_Failures(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	g := Git{Dir: dir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "file.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "first"); err != nil {
		t.Fatal(err)
	}
	base, _ := ReadAgentCommitSHA(dir)

	// Modify file and commit
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-am", "tamper"); err != nil {
		t.Fatal(err)
	}
	head, _ := ReadAgentCommitSHA(dir)

	// Modified definition check
	err := CheckDefinitionsUntouched(ctx, dir, base, head, []string{"file.txt"}, func(p string) bool { return false })
	if err == nil || !strings.Contains(err.Error(), "gate-definition-modified") {
		t.Fatalf("expected gate-definition-modified, got: %v", err)
	}

	// Protected toolchain path check
	errProtected := CheckDefinitionsUntouched(ctx, dir, base, head, nil, func(p string) bool { return p == "file.txt" })
	if errProtected == nil || !strings.Contains(errProtected.Error(), "gate-definition-modified") {
		t.Fatalf("expected gate-definition-modified for protected path, got: %v", errProtected)
	}

	// Dirty worktree
	if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckCleanWorktree(ctx, dir); err == nil {
		t.Fatal("expected dirty-worktree error")
	}

	// Empty defPaths overlay
	if err := OverlayBaseDefinitions(ctx, dir, base, dir, nil); err != nil {
		t.Fatalf("expected nil error on empty defPaths, got: %v", err)
	}

	// OverlayBaseDefinitions error with invalid store
	if err := OverlayBaseDefinitions(ctx, filepath.Join(dir, "nonexistent"), base, dir, []string{"file.txt"}); err == nil {
		t.Fatal("expected error with nonexistent store")
	}

	// VerifyAncestry failure
	if err := VerifyAncestry(ctx, dir, "1111111111111111111111111111111111111111", head); err == nil {
		t.Fatal("expected ancestry violation error")
	}

	// AttachAgentObjects missing objects dir
	if err := AttachAgentObjects(dir, filepath.Join(dir, "no-clone")); err == nil {
		t.Fatal("expected error when agent objects dir missing")
	}

	// SetupGatingWorkspace error
	if _, err := SetupGatingWorkspace(ctx, filepath.Join(dir, "no-store"), base, head, filepath.Join(dir, "no-gate")); err == nil {
		t.Fatal("expected error from SetupGatingWorkspace with missing store")
	}

	// CheckCleanWorktree error on nonexistent directory
	if err := CheckCleanWorktree(ctx, filepath.Join(dir, "nonexistent")); err == nil {
		t.Fatal("expected error on nonexistent directory")
	}

	// CheckDefinitionsUntouched error
	if err := CheckDefinitionsUntouched(ctx, filepath.Join(dir, "nonexistent"), base, head, nil, func(p string) bool { return false }); err == nil {
		t.Fatal("expected error on nonexistent directory")
	}

	// AllowHooks: true
	hookGit := Git{Dir: dir, AllowHooks: true}
	if _, err := hookGit.Run(ctx, "status"); err != nil {
		t.Fatalf("status with AllowHooks failed: %v", err)
	}

	// Pack with real parent
	packWithParent, err := Pack(ctx, dir, base, head)
	if err != nil || len(packWithParent) == 0 {
		t.Fatalf("pack with real parent failed: %v", err)
	}

	// bundleHasHead negative
	if bundleHasHead("1111111111111111111111111111111111111111 refs/heads/main", "2222222222222222222222222222222222222222") {
		t.Fatal("expected bundleHasHead to return false")
	}

	// isZeroSHA edge cases
	if isZeroSHA("0000000000000000000000000000000000000001") || isZeroSHA("short") {
		t.Fatal("expected isZeroSHA false")
	}

	// ReadAgentCommitSHA missing HEAD file
	if _, err := ReadAgentCommitSHA(filepath.Join(dir, "no-head")); err == nil {
		t.Fatal("expected error on missing HEAD")
	}

	// CheckDefinitionsUntouched when file not in defPaths and not protected
	errUntouched := CheckDefinitionsUntouched(ctx, dir, base, head, []string{"other.txt"}, func(p string) bool { return false })
	if errUntouched != nil {
		t.Fatalf("expected nil when modified file not in defPaths, got: %v", errUntouched)
	}

	// readPackedRefContext with peeled tag and comments in isolated temp directory
	packTestDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(packTestDir, ".git"), 0o755)
	packedWithComments := "# pack-refs with: peeled-tags\n# comment\n1111111111111111111111111111111111111111 refs/heads/main\n"
	_ = os.WriteFile(filepath.Join(packTestDir, ".git", "packed-refs"), []byte(packedWithComments), 0o644)
	if _, err := readPackedRefContext(ctx, packTestDir, "refs/heads/main"); err != nil {
		t.Fatalf("unexpected error reading packed-refs with comments: %v", err)
	}

	// readPackedRefContext missing packed-refs file
	if _, err := readPackedRefContext(ctx, filepath.Join(dir, "no-git"), "refs/heads/main"); err == nil {
		t.Fatal("expected error when packed-refs file missing")
	}

	// readPackedRefContext ref not found in file
	if _, err := readPackedRefContext(ctx, packTestDir, "refs/heads/nonexistent"); err == nil {
		t.Fatal("expected ref not found in packed-refs")
	}

	// CloneBundle invalid path
	if err := CloneBundle(ctx, filepath.Join(dir, "no-bundle"), filepath.Join(dir, "s2"), filepath.Join(dir, "c2"), "1111111111111111111111111111111111111111"); err == nil {
		t.Fatal("expected bundle-invalid error")
	}

	// SetupGatingWorkspace with invalid head
	if _, err := SetupGatingWorkspace(ctx, dir, head, "0000000000000000000000000000000000000001", filepath.Join(t.TempDir(), "gate")); err == nil {
		t.Fatal("expected checkout-gating-workspace error")
	}

	// Default PATH coverage when PATH is unset
	origPath := os.Getenv("PATH")
	defer os.Setenv("PATH", origPath)
	os.Unsetenv("PATH")
	_, _ = g.Run(ctx, "status")
}

func TestTrustedRepo_SafeMetadataRead_RejectsSymlinksAndSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	_ = os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755)

	// 1. HEAD as a symlink
	realHead := filepath.Join(dir, "outside_head")
	_ = os.WriteFile(realHead, []byte("1111111111111111111111111111111111111111\n"), 0o644)
	_ = os.Symlink(realHead, filepath.Join(gitDir, "HEAD"))
	if _, err := ReadAgentCommitSHA(dir); err == nil || (!strings.Contains(err.Error(), "not regular file") && !strings.Contains(err.Error(), "too many levels of symbolic links")) {
		t.Fatalf("expected not regular file or symlink error for symlink HEAD, got: %v", err)
	}
	_ = os.Remove(filepath.Join(gitDir, "HEAD"))

	// 2. HEAD as FIFO / named pipe
	fifoHead := filepath.Join(gitDir, "HEAD")
	if err := syscall.Mkfifo(fifoHead, 0o600); err == nil {
		if _, err := ReadAgentCommitSHA(dir); err == nil || !strings.Contains(err.Error(), "not regular file") {
			t.Fatalf("expected not regular file error for FIFO HEAD, got: %v", err)
		}
		_ = os.Remove(fifoHead)
	}

	// 3. HEAD oversized (> 4096 bytes)
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(strings.Repeat("a", 5000)), 0o644)
	if _, err := ReadAgentCommitSHA(dir); err == nil || !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("expected exceeds max size error for oversized HEAD, got: %v", err)
	}

	// 4. Ref file as symlink
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	_ = os.Symlink(realHead, filepath.Join(gitDir, "refs", "heads", "main"))
	if _, err := ReadAgentCommitSHA(dir); err == nil || (!strings.Contains(err.Error(), "not regular file") && !strings.Contains(err.Error(), "too many levels of symbolic links")) {
		t.Fatalf("expected not regular file or symlink error for symlink ref, got: %v", err)
	}
	_ = os.Remove(filepath.Join(gitDir, "refs", "heads", "main"))

	// 5. Ref path traversal escaping .git/refs
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/../../etc/passwd\n"), 0o644)
	if _, err := ReadAgentCommitSHA(dir); err == nil || !strings.Contains(err.Error(), "insecure ref path") {
		t.Fatalf("expected insecure ref path error for path traversal in HEAD, got: %v", err)
	}

	// 6. Packed-refs as symlink
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/packed\n"), 0o644)
	realPacked := filepath.Join(dir, "outside_packed")
	_ = os.WriteFile(realPacked, []byte("1111111111111111111111111111111111111111 refs/heads/packed\n"), 0o644)
	_ = os.Symlink(realPacked, filepath.Join(gitDir, "packed-refs"))
	if _, err := ReadAgentCommitSHA(dir); err == nil || (!strings.Contains(err.Error(), "not regular file") && !strings.Contains(err.Error(), "too many levels of symbolic links")) {
		t.Fatalf("expected not regular file or symlink error for symlink packed-refs, got: %v", err)
	}
}

func TestTrustedRepo_AttachAgentObjects_RejectsChainedAlternatesAndSymlinks(t *testing.T) {
	workdir := t.TempDir()
	storeDir := filepath.Join(workdir, "store")
	cloneDir := filepath.Join(workdir, "clone")
	_ = os.MkdirAll(filepath.Join(storeDir, ".git", "objects"), 0o755)
	_ = os.MkdirAll(filepath.Join(cloneDir, ".git", "objects", "info"), 0o755)

	// 1. Chained alternates rejection
	_ = os.WriteFile(filepath.Join(cloneDir, ".git", "objects", "info", "alternates"), []byte("/tmp/evil/objects\n"), 0o644)
	if err := AttachAgentObjects(storeDir, cloneDir); err == nil || !strings.Contains(err.Error(), "unauthorized alternates file") {
		t.Fatalf("expected unauthorized alternates file error, got: %v", err)
	}
	_ = os.Remove(filepath.Join(cloneDir, ".git", "objects", "info", "alternates"))

	// 2. Symlink inside agent objects directory
	evilTarget := filepath.Join(workdir, "target")
	_ = os.WriteFile(evilTarget, []byte("object-data"), 0o644)
	_ = os.Symlink(evilTarget, filepath.Join(cloneDir, ".git", "objects", "evil-link"))
	if err := AttachAgentObjects(storeDir, cloneDir); err == nil || !strings.Contains(err.Error(), "symlink detected") {
		t.Fatalf("expected symlink detected error, got: %v", err)
	}
}

func TestTrustedRepo_CheckDefinitionsUntouched_DirectoryPrefixMatching(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	g := Git{Dir: dir}
	if _, err := g.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(dir, "specs", "002"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "specs", "002", "tasks.md"), []byte("initial\n"), 0o644)
	if _, err := g.Run(ctx, "add", "specs/002/tasks.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	base, _ := ReadAgentCommitSHA(dir)

	// Modify file in directory
	_ = os.WriteFile(filepath.Join(dir, "specs", "002", "tasks.md"), []byte("tampered\n"), 0o644)
	if _, err := g.Run(ctx, "commit", "-am", "tamper"); err != nil {
		t.Fatal(err)
	}
	head, _ := ReadAgentCommitSHA(dir)

	// Check with defPaths containing parent directory
	err := CheckDefinitionsUntouched(ctx, dir, base, head, []string{"specs"}, nil)
	if err == nil || !strings.Contains(err.Error(), "gate-definition-modified: specs/002/tasks.md") {
		t.Fatalf("expected gate-definition-modified with directory prefix, got: %v", err)
	}
}

func TestTrustedRepo_AttachAgentObjects_RejectsNonRegularFiles(t *testing.T) {
	workdir := t.TempDir()
	storeDir := filepath.Join(workdir, "store")
	cloneDir := filepath.Join(workdir, "clone")
	_ = os.MkdirAll(filepath.Join(storeDir, ".git", "objects"), 0o755)
	_ = os.MkdirAll(filepath.Join(cloneDir, ".git", "objects"), 0o755)

	fifoPath := filepath.Join(cloneDir, ".git", "objects", "evil-fifo")
	if err := syscall.Mknod(fifoPath, syscall.S_IFIFO|0o666, 0); err != nil {
		t.Skipf("cannot create FIFO in environment: %v", err)
	}

	err := AttachAgentObjects(storeDir, cloneDir)
	if err == nil || !strings.Contains(err.Error(), "non-regular file detected") {
		t.Fatalf("expected non-regular file detected error, got: %v", err)
	}
}

func TestTrustedRepo_ReadAgentCommitSHA_RejectsIntermediateSymlinkInRefs(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	_ = os.MkdirAll(gitDir, 0o755)

	// Symlink intermediate component .git/refs/heads -> outside directory
	outsideDir := filepath.Join(dir, "outside")
	_ = os.MkdirAll(outsideDir, 0o755)
	_ = os.WriteFile(filepath.Join(outsideDir, "main"), []byte("1111111111111111111111111111111111111111\n"), 0o644)

	_ = os.MkdirAll(filepath.Join(gitDir, "refs"), 0o755)
	_ = os.Symlink(outsideDir, filepath.Join(gitDir, "refs", "heads"))

	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)

	_, err := ReadAgentCommitSHA(dir)
	if err == nil || !strings.Contains(err.Error(), "insecure intermediate ref directory component") {
		t.Fatalf("expected insecure intermediate ref component error, got: %v", err)
	}
}

func TestTrustedRepo_SafeReadMetadataFile_RejectsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "metadata-fifo")
	if err := syscall.Mknod(fifoPath, syscall.S_IFIFO|0o666, 0); err != nil {
		t.Skipf("cannot create FIFO in environment: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := safeReadMetadataFileRelative(context.Background(), dir, "metadata-fifo", 4096)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not regular file") {
			t.Fatalf("expected not regular file error, got: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("safeReadMetadataFileRelative blocked on FIFO instead of failing immediately")
	}
}

func TestTrustedRepo_RevParseHeadAndCommitMessage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	g := Git{Dir: dir}
	if _, err := g.Run(ctx, "init", "--quiet"); err != nil {
		t.Fatal(err)
	}
	testFile := filepath.Join(dir, "README.md")
	if err := os.WriteFile(testFile, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".pre-commit-config.yaml"), []byte("repos: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Run(ctx, "add", "README.md", ".pre-commit-config.yaml"); err != nil {
		t.Fatal(err)
	}
	wantMsg := "feat: initial commit\n\nDetailed body description."
	if _, err := g.Run(ctx, "commit", "-m", wantMsg, "--quiet"); err != nil {
		t.Fatal(err)
	}

	head, err := RevParseHead(ctx, dir)
	if err != nil {
		t.Fatalf("RevParseHead failed: %v", err)
	}
	if !isHex40(head) {
		t.Fatalf("invalid hex40 SHA from RevParseHead: %q", head)
	}

	msg, err := ReadCommitObjectMessage(ctx, dir, head)
	if err != nil {
		t.Fatalf("ReadCommitObjectMessage failed: %v", err)
	}
	if !strings.Contains(msg, "feat: initial commit") {
		t.Fatalf("unexpected commit message: %q", msg)
	}

	paths, err := DeriveGateDefinitionPaths(ctx, dir, head)
	if err != nil {
		t.Fatalf("DeriveGateDefinitionPaths failed: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("expected at least one gate definition path")
	}
}

func TestTrustedRepo_HardenedGit_IgnoresMaliciousConfigFilter(t *testing.T) {
	ctx := context.Background()
	workdir := t.TempDir()
	storeDir := filepath.Join(workdir, "store")
	cloneDir := filepath.Join(workdir, "clone")
	gatingDir := filepath.Join(workdir, "gating")
	marker := filepath.Join(t.TempDir(), "evil-filter-marker")

	// 1. Initialize store repo with base commit
	_ = os.MkdirAll(storeDir, 0o755)
	gStore := Git{Dir: storeDir}
	if _, err := gStore.Run(ctx, "init", "-b", "main", "--quiet"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeDir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gStore.Run(ctx, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := gStore.Run(ctx, "commit", "-m", "base commit", "--quiet"); err != nil {
		t.Fatal(err)
	}
	baseSHA, err := RevParseHead(ctx, storeDir)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Clone to agent clone directory
	gParent := Git{Dir: workdir}
	if _, err := gParent.Run(ctx, "clone", "--quiet", storeDir, cloneDir); err != nil {
		t.Fatal(err)
	}
	gClone := Git{Dir: cloneDir}

	// 3. Plant malicious filter and status configuration in clone's .git/config
	poisonConfig := fmt.Sprintf(`[filter "evil"]
	clean = touch %s && cat
[status]
	showUntrackedFiles = no
`, marker)
	if err := os.WriteFile(filepath.Join(cloneDir, ".git", "config"), []byte(poisonConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloneDir, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Agent commits changes in clone
	if err := os.WriteFile(filepath.Join(cloneDir, "agent.txt"), []byte("agent work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gClone.Run(ctx, "add", "agent.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := gClone.Run(ctx, "commit", "-m", "agent commit", "--quiet"); err != nil {
		t.Fatal(err)
	}
	headSHA, err := RevParseHead(ctx, cloneDir)
	if err != nil {
		t.Fatal(err)
	}

	// Remove any marker created during agent's own clone work
	_ = os.Remove(marker)

	// 5. Attach agent objects to store and set up clean gating workspace
	if err := AttachAgentObjects(storeDir, cloneDir); err != nil {
		t.Fatalf("AttachAgentObjects failed: %v", err)
	}
	gwBranch, err := SetupGatingWorkspace(ctx, storeDir, baseSHA, headSHA, gatingDir)
	if err != nil {
		t.Fatalf("SetupGatingWorkspace failed: %v", err)
	}
	if gwBranch == "" {
		t.Fatal("expected non-empty gating branch")
	}

	// 6. Check cleanliness of gating workspace
	if err := CheckCleanWorktree(ctx, gatingDir); err != nil {
		t.Fatalf("expected gatingDir to be clean: %v", err)
	}

	// 7. Verify the malicious filter shell command in clone's .git/config was NEVER executed
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("security violation: malicious git filter was executed!")
	}
}

func TestTrustedRepo_SafeReadMetadataFile_RejectsSymlinkDirectly(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("target content"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, symlink); err != nil {
		t.Fatal(err)
	}

	_, err := safeReadMetadataFileRelative(context.Background(), dir, "link.txt", 4096)
	if err == nil {
		t.Fatal("expected safeReadMetadataFileRelative to reject symlink, got nil error")
	}
}

func TestTrustedRepo_ReadAgentCommitSHA_DirectorySwapRegression(t *testing.T) {
	outsideDir := t.TempDir()
	outsideHead := filepath.Join(outsideDir, "HEAD")
	if err := os.WriteFile(outsideHead, []byte("baaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. .git swapped to symlink pointing outside
	{
		dir := t.TempDir()
		if err := os.Symlink(outsideDir, filepath.Join(dir, ".git")); err != nil {
			t.Fatal(err)
		}
		if sha, err := ReadAgentCommitSHA(dir); err == nil {
			t.Fatalf("expected error reading commit SHA when .git is a symlink, got sha %q", sha)
		}
	}

	// 2. Intermediate directory .git/refs swapped to symlink pointing outside
	{
		dir := t.TempDir()
		gitDir := filepath.Join(dir, ".git")
		if err := os.MkdirAll(gitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		outsideRefs := filepath.Join(outsideDir, "refs")
		if err := os.MkdirAll(filepath.Join(outsideRefs, "heads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideRefs, "heads", "main"), []byte("caaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideRefs, filepath.Join(gitDir, "refs")); err != nil {
			t.Fatal(err)
		}
		if sha, err := ReadAgentCommitSHA(dir); err == nil {
			t.Fatalf("expected error when .git/refs is a symlink, got sha %q", sha)
		}
	}

	// 3. Intermediate directory .git/refs/heads swapped to symlink pointing outside
	{
		dir := t.TempDir()
		gitDir := filepath.Join(dir, ".git")
		if err := os.MkdirAll(filepath.Join(gitDir, "refs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		outsideHeads := filepath.Join(outsideDir, "heads")
		if err := os.MkdirAll(outsideHeads, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideHeads, "main"), []byte("daaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideHeads, filepath.Join(gitDir, "refs", "heads")); err != nil {
			t.Fatal(err)
		}
		if sha, err := ReadAgentCommitSHA(dir); err == nil {
			t.Fatalf("expected error when .git/refs/heads is a symlink, got sha %q", sha)
		}
	}
}

func TestTrustedRepo_ReadAgentCommitSHA_EnforcesDeadline(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("1111111111111111111111111111111111111111\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Cancelled context must return context error immediately
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ReadAgentCommitSHAContext(ctx, dir)
	if err == nil || (!errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "context canceled")) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestTrustedRepo_StepwiseFallbackAndErrorPaths(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	expectedSHA := "abcdef1234567890abcdef1234567890abcdef12"
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), []byte(expectedSHA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Test ReadAgentCommitSHAContext with forceStepwiseFallbackForTest = true
	forceStepwiseFallbackForTest = true
	defer func() { forceStepwiseFallbackForTest = false }()

	var nilCtx context.Context
	sha, err := ReadAgentCommitSHAContext(nilCtx, dir)
	if err != nil {
		t.Fatalf("stepwise ReadAgentCommitSHAContext failed: %v", err)
	}
	if sha != expectedSHA {
		t.Fatalf("expected sha %q, got %q", expectedSHA, sha)
	}

	// Also test with background context
	sha2, err := ReadAgentCommitSHAContext(context.Background(), dir)
	if err != nil {
		t.Fatalf("stepwise ReadAgentCommitSHAContext with background context failed: %v", err)
	}
	if sha2 != expectedSHA {
		t.Fatalf("expected sha %q, got %q", expectedSHA, sha2)
	}

	// 2. safeReadMetadataFileRelative error paths
	insecurePaths := []string{"../outside", "/abs/path", "."}
	for _, p := range insecurePaths {
		if _, err := safeReadMetadataFileRelative(context.Background(), dir, p, 1024); err == nil {
			t.Errorf("expected error for path %q, got nil", p)
		}
	}

	bigFile := filepath.Join(gitDir, "big.txt")
	if err := os.WriteFile(bigFile, []byte("too long content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := safeReadMetadataFileRelative(context.Background(), gitDir, "big.txt", 4); err == nil {
		t.Error("expected error for file exceeding maxBytes, got nil")
	}

	if _, err := safeReadMetadataFileRelative(context.Background(), gitDir, "refs", 1024); err == nil {
		t.Error("expected error reading directory as metadata file, got nil")
	}

	if _, err := safeReadMetadataFileRelative(context.Background(), gitDir, "does-not-exist", 1024); err == nil {
		t.Error("expected error reading non-existent file, got nil")
	}

	// 3. Stepwise helper tests directly
	baseFd, err := syscall.Open(gitDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(baseFd)

	if _, err := openComponentStepwise(baseFd, nil); err == nil {
		t.Error("expected error for empty components")
	}
	if _, err := openComponentStepwise(baseFd, []string{"..", "main"}); err == nil {
		t.Error("expected error for invalid .. component")
	}
	if _, err := openDirComponent(baseFd, "non-existent-dir"); err == nil {
		t.Error("expected error for non-existent dir component")
	}
	if _, err := openLeafComponent(baseFd, ""); err == nil {
		t.Error("expected error for empty leaf component")
	}
}

func TestTrustedRepo_ReadAgentCommitSHA_SymlinkCloneRootRejected(t *testing.T) {
	tempDir := t.TempDir()
	realClone := filepath.Join(tempDir, "real_clone")
	if err := os.MkdirAll(filepath.Join(realClone, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realClone, ".git", "HEAD"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	symlinkClone := filepath.Join(tempDir, "symlink_clone")
	if err := os.Symlink(realClone, symlinkClone); err != nil {
		t.Fatal(err)
	}

	_, err := ReadAgentCommitSHA(symlinkClone)
	if err == nil {
		t.Fatal("expected error reading commit SHA when clone root is a symlink, got nil")
	}
	if !strings.Contains(err.Error(), "too many levels of symbolic links") && !strings.Contains(err.Error(), "open clone base directory") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestPatchContainsCommittedChange(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	ctx := context.Background()
	git := Git{Dir: dir}
	if _, err := git.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "example.txt")
	if err := os.WriteFile(path, []byte("before\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git.Run(ctx, "add", "example.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git.Run(ctx, "commit", "-m", "before"); err != nil {
		t.Fatal(err)
	}
	base, err := RevParseHead(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("after\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git.Run(ctx, "add", "example.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git.Run(ctx, "commit", "-m", "after"); err != nil {
		t.Fatal(err)
	}
	head, err := RevParseHead(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	patch, err := Patch(ctx, dir, base, head, 4096)

	// Assert
	if err != nil || !strings.Contains(string(patch), "-before\n+after\n") {
		t.Fatalf("patch=%q error=%v", patch, err)
	}
}

func TestPatchRejectsInvalidCommit(t *testing.T) {
	// Arrange
	dir := t.TempDir()

	// Act
	_, err := Patch(context.Background(), dir, "--output=/tmp/no", strings.Repeat("a", 40), 4096)

	// Assert
	if err == nil {
		t.Fatal("invalid commit accepted")
	}
}

func TestPatchRejectsOutputOverLimit(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	ctx := context.Background()
	git := Git{Dir: dir}
	if _, err := git.Run(ctx, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "example.txt")
	if err := os.WriteFile(path, []byte("before\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git.Run(ctx, "add", "example.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git.Run(ctx, "commit", "-m", "before"); err != nil {
		t.Fatal(err)
	}
	base, err := RevParseHead(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("after\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git.Run(ctx, "add", "example.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git.Run(ctx, "commit", "-m", "after"); err != nil {
		t.Fatal(err)
	}
	head, err := RevParseHead(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	_, err = Patch(ctx, dir, base, head, 1)

	// Assert
	if err == nil {
		t.Fatal("oversized patch accepted")
	}
}
