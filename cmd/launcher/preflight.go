package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

type cloneEvidence struct {
	dir string
}

func (e cloneEvidence) CheckAncestry(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	if ancestor == descendant {
		return true, nil
	}
	if err := trustedrepo.VerifyAncestry(ctx, e.dir, ancestor, descendant); err != nil {
		return false, err
	}
	return true, nil
}

func (e cloneEvidence) GetConfigHash(ctx context.Context, repo, commit string) (string, error) {
	candidates := []string{".pre-commit-config.yaml", ".pre-commit-config.yml", "prek.toml"}
	var foundContent []byte
	var foundName string
	for _, name := range candidates {
		data, err := trustedrepo.ShowFile(ctx, e.dir, commit, name)
		if err != nil {
			continue
		}
		if foundName != "" {
			return "", fmt.Errorf("multiple gate config files found: %s and %s", foundName, name)
		}
		foundContent = data
		foundName = name
	}
	if foundName == "" {
		return "", fmt.Errorf("read gate config: no config found (.pre-commit-config.yaml or prek.toml)")
	}
	h := sha256.Sum256(foundContent)
	return hex.EncodeToString(h[:]), nil
}

func (a *attempt) checkTargetPolicyAdmission(repo, baseSHA string) (runner.TargetRepoPolicy, error) {
	if !runner.IsValidRepoFormat(repo) {
		a.log.Printf("admission refused: invalid repository %q", repo)
		return runner.TargetRepoPolicy{}, semantic(fmt.Sprintf("terminal-refusal: preflight-blocked: target repository %q is invalid", repo))
	}
	allowlist := a.d.CustomAllowlist
	targetDir := a.storeDir
	if targetDir == "" {
		targetDir = a.clone
	}
	ev := cloneEvidence{dir: targetDir}
	policy, err := runner.AdmitTargetRepo(repo, baseSHA, allowlist, ev)
	if err != nil {
		a.log.Printf("admission refused: %v", err)
		return runner.TargetRepoPolicy{}, semantic(fmt.Sprintf("terminal-refusal: preflight-blocked: %v", err))
	}
	return policy, nil
}

func (a *attempt) verifyCloneHeadAndPins(ctx context.Context, parentSHA string, policy runner.TargetRepoPolicy) error {
	targetDir := a.storeDir
	if targetDir == "" {
		targetDir = a.clone
	}
	head, err := trustedrepo.RevParseHead(ctx, targetDir)
	if err != nil {
		return infra("clone-unreadable")
	}
	if err := verifyCommitPins(a.req.GetKind(), a.req.GetEpoch(), parentSHA, head, policy.PinnedCommit, policy.AllowDescendant); err != nil {
		a.log.Printf("admission refused: %v", err)
		return semantic(fmt.Sprintf("terminal-refusal: preflight-blocked: %v", err))
	}
	if parentSHA != policy.PinnedCommit {
		if err := a.verifyParentDescendsFromPin(ctx, policy.PinnedCommit, parentSHA); err != nil {
			a.log.Printf("admission refused: %v", err)
			return semantic(fmt.Sprintf("terminal-refusal: preflight-blocked: %v", err))
		}
	}
	return nil
}

// verifyAdmissionAndPreflight executes fail-closed admission and table-stakes preflight
// checks on the cloned repository BEFORE any target-repo code (hooks/Bazel) is run.
func (a *attempt) verifyAdmissionAndPreflight(ctx context.Context) error {
	info, err := os.Stat(a.clone)
	if err != nil || !info.IsDir() {
		return infra("clone-unreadable")
	}

	repo := a.req.GetRepository()
	baseSHA := a.req.GetBaseSha()
	parentSHA := a.req.GetParentSha()

	policy, err := a.checkTargetPolicyAdmission(repo, baseSHA)
	if err != nil {
		return err
	}

	if err := a.verifyCloneHeadAndPins(ctx, parentSHA, policy); err != nil {
		return err
	}

	targetDir := a.storeDir
	if targetDir == "" {
		targetDir = a.clone
	}
	trustedPath := resolveTrustedRunnerPath(a.root, a.clone, a.d.Getenv)
	opts := runner.PreflightOptions{
		HookRunnerCmd:     "prek",
		TrustedRunnerPath: trustedPath,
		TargetRepository:  repo,
		BaseSHA:           baseSHA,
		CustomAllowlist:   a.d.CustomAllowlist,
		TargetEvidence:    cloneEvidence{dir: targetDir},
	}

	report, err := runner.VerifyTargetRepoPreflightContext(ctx, a.clone, opts)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return semantic("run-bound")
	}
	if report != nil {
		a.runnerVersion = report.RunnerVersion
		a.preflightReport = report
	}
	if err != nil {
		a.log.Printf("table-stakes preflight blocked: %s", report.Error())
		return semantic(fmt.Sprintf("terminal-refusal: preflight-blocked: %s", report.Error()))
	}
	a.log.Printf("table-stakes preflight passed: status=%s runner=%s detected=%v", report.Status, report.RunnerVersion, report.DetectedGates)
	return nil
}

func verifyCommitPins(kind factoryv1.Attempt_Kind, epoch int64, parentSHA, head, pinnedCommit string, allowDescendant bool) error {
	if !runner.IsHex40(parentSHA) {
		return fmt.Errorf("parent_sha %q must be a 40-character lowercase hex string", parentSHA)
	}
	if head != parentSHA {
		return fmt.Errorf("clone HEAD %q does not match parent_sha %q", head, parentSHA)
	}
	if kind == factoryv1.Attempt_KIND_WORK && epoch <= 1 {
		if parentSHA != pinnedCommit && !allowDescendant {
			return fmt.Errorf("parent_sha %q does not match factory-pinned commit %q", parentSHA, pinnedCommit)
		}
	}
	return nil
}

func getPrekEnv(getenv func(credentials.Key) string) string {
	if getenv != nil {
		return getenv(credentials.KeyPrek)
	}
	return ""
}

func resolvePrekCandidate(path, workDir, cloneDir string) string {
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	eval, err := filepath.EvalSymlinks(path)
	if err != nil || isInsideDir(eval, cloneDir) || isInsideDir(eval, workDir) {
		return ""
	}
	if isTrustedExecutable(eval) {
		return eval
	}
	return ""
}

func resolveTrustedRunnerPath(workDir, cloneDir string, getenv func(credentials.Key) string) string {
	if p := resolvePrekCandidate("/usr/local/bin/prek", workDir, cloneDir); p != "" {
		return p
	}
	return resolvePrekCandidate(getPrekEnv(getenv), workDir, cloneDir)
}

func isTrustedExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && (info.Mode()&0o111 != 0)
}

func isInsideDir(path, dir string) bool {
	cleanPath := filepath.Clean(path)
	cleanDir := filepath.Clean(dir)
	if cleanPath == cleanDir {
		return true
	}
	return strings.HasPrefix(cleanPath, cleanDir+string(filepath.Separator))
}

func isDefinitionPath(file string, defPaths []string) bool {
	cleanFile := filepath.Clean(file)
	for _, p := range defPaths {
		cleanP := filepath.Clean(p)
		if cleanFile == cleanP {
			return true
		}
		if strings.HasPrefix(cleanFile, cleanP+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (a *attempt) verifyParentDescendsFromPin(ctx context.Context, pin, parent string) error {
	if a.storeDir == "" {
		return semantic("terminal-refusal: missing-trusted-store-dir")
	}
	targetDir := a.storeDir
	if err := trustedrepo.VerifyAncestry(ctx, targetDir, pin, parent); err != nil {
		a.log.Printf("parent_sha %s is not descended from pinned commit %s: %v", parent, pin, err)
		return semantic("terminal-refusal: parent-not-descended-from-pin")
	}
	return nil
}

func checkGateDefinitionsUntouched(ctx context.Context, storeDir, baseSHA, head string, defPaths []string) error {
	if err := trustedrepo.CheckDefinitionsUntouched(ctx, storeDir, baseSHA, head, defPaths, runner.IsProtectedToolchainPath); err != nil {
		return semantic("terminal-refusal: " + err.Error())
	}
	return nil
}

func shouldSkipWorktreeDir(base string, allowOpencode bool) bool {
	if base == ".git" || strings.HasPrefix(base, "bazel-") {
		return true
	}
	return allowOpencode && strings.HasPrefix(base, ".opencode")
}

func checkNoSymlinkInPath(clean string) error {
	curr := "/"
	parts := strings.Split(clean, string(filepath.Separator))
	for i, part := range parts {
		if part == "" {
			continue
		}
		curr = filepath.Join(curr, part)
		fi, err := os.Lstat(curr)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink rejected: %s", curr)
		}
		if i < len(parts)-1 && !fi.IsDir() {
			return fmt.Errorf("intermediate component not a directory: %s", curr)
		}
	}
	return nil
}

// DefaultHashTimeout bounds single-file hashing when no caller deadline is passed.
const DefaultHashTimeout = 30 * time.Second

var hashClock = time.Now

func checkDeadline(deadline time.Time) error {
	if !deadline.IsZero() && hashClock().After(deadline) {
		return errors.New("worktree-check: deadline expired")
	}
	return nil
}

type deadlineReader struct {
	r        io.Reader
	deadline time.Time
}

func (d deadlineReader) Read(p []byte) (int, error) {
	if err := checkDeadline(d.deadline); err != nil {
		return 0, err
	}
	return d.r.Read(p)
}

func fileSHA256UnderRoot(rootFd int, relPath string, deadline time.Time) (string, error) {
	if err := checkDeadline(deadline); err != nil {
		return "", err
	}

	fd, err := trustedrepo.Openat2Beneath(rootFd, relPath)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(fd), relPath)
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("non-regular file rejected")
	}

	h := sha256.New()
	dr := deadlineReader{r: io.LimitReader(f, fi.Size()), deadline: deadline}
	n, err := io.Copy(h, dr)
	if err != nil {
		return "", err
	}
	if n != fi.Size() {
		return "", io.ErrUnexpectedEOF
	}
	if err := checkDeadline(deadline); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func fileSHA256(path string) (string, error) {
	return fileSHA256WithDeadline(path, time.Now().Add(DefaultHashTimeout))
}

func fileSHA256WithDeadline(path string, deadline time.Time) (string, error) {
	if !deadline.IsZero() && time.Now().After(deadline) {
		return "", errors.New("worktree-check: deadline expired")
	}
	clean := filepath.Clean(path)
	if err := checkNoSymlinkInPath(clean); err != nil {
		return "", err
	}
	dir := filepath.Dir(clean)
	base := filepath.Base(clean)
	dirFd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open directory %s (symlink rejected): %w", dir, err)
	}
	defer syscall.Close(dirFd)

	return fileSHA256UnderRoot(dirFd, base, deadline)
}

func compareFileContentsUnderRoots(sourceRootFd, targetRootFd int, rel string, deadline time.Time) error {
	h1, err := fileSHA256UnderRoot(sourceRootFd, rel, deadline)
	if err != nil {
		return err
	}
	h2, err := fileSHA256UnderRoot(targetRootFd, rel, deadline)
	if err != nil {
		return err
	}
	if h1 != h2 {
		return errors.New("dirty-worktree: content mismatch")
	}
	return nil
}

func openDirNoFollow(dir string) (int, error) {
	return syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
}

func checkFileUnderRoots(sourceRootFd, targetRootFd int, targetDir, rel string, info os.FileInfo, deadline time.Time) error {
	if !info.Mode().IsRegular() {
		return errors.New("dirty-worktree: non-regular file")
	}
	targetFile := filepath.Join(targetDir, rel)
	targetInfo, err := os.Lstat(targetFile)
	if err != nil {
		return errors.New("dirty-worktree: missing target file")
	}
	if !targetInfo.Mode().IsRegular() || targetInfo.Size() != info.Size() {
		return errors.New("dirty-worktree: size or mode mismatch")
	}
	if info.Size() == 0 {
		return nil
	}
	return compareFileContentsUnderRoots(sourceRootFd, targetRootFd, rel, deadline)
}

type worktreeWalker struct {
	sourceDir     string
	targetDir     string
	sourceRootFd  int
	targetRootFd  int
	allowOpencode bool
	deadline      time.Time
	diffErr       error
}

func (w *worktreeWalker) walk(path string, info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	if dErr := checkDeadline(w.deadline); dErr != nil {
		w.diffErr = dErr
		return filepath.SkipAll
	}
	rel, err := filepath.Rel(w.sourceDir, path)
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	if info.IsDir() {
		if shouldSkipWorktreeDir(filepath.Base(path), w.allowOpencode) {
			return filepath.SkipDir
		}
		return nil
	}
	if err := checkFileUnderRoots(w.sourceRootFd, w.targetRootFd, w.targetDir, rel, info, w.deadline); err != nil {
		w.diffErr = err
		return filepath.SkipAll
	}
	return nil
}

func checkWorktreeFiles(sourceDir, targetDir string, allowOpencode bool, deadline time.Time) error {
	if err := checkDeadline(deadline); err != nil {
		return err
	}

	sourceRootFd, err := openDirNoFollow(sourceDir)
	if err != nil {
		return infra(fmt.Sprintf("clean-check-failed: open source dir %s: %v", sourceDir, err))
	}
	defer syscall.Close(sourceRootFd)

	targetRootFd, err := openDirNoFollow(targetDir)
	if err != nil {
		return infra(fmt.Sprintf("clean-check-failed: open target dir %s: %v", targetDir, err))
	}
	defer syscall.Close(targetRootFd)

	walker := &worktreeWalker{
		sourceDir:     sourceDir,
		targetDir:     targetDir,
		sourceRootFd:  sourceRootFd,
		targetRootFd:  targetRootFd,
		allowOpencode: allowOpencode,
		deadline:      deadline,
	}
	if err := filepath.Walk(sourceDir, walker.walk); err != nil {
		return infra(fmt.Sprintf("clean-check-failed: %v", err))
	}
	if walker.diffErr != nil {
		if strings.Contains(walker.diffErr.Error(), "deadline") {
			return walker.diffErr
		}
		return semantic("terminal-refusal: dirty-worktree")
	}
	if err := checkDeadline(deadline); err != nil {
		return err
	}
	return nil
}

func checkWorktreeCleanAgainstGating(ctx context.Context, cloneDir, gatingDir string) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(5 * time.Minute)
	}
	if err := trustedrepo.CheckCleanWorktree(ctx, gatingDir); err != nil {
		return semantic(fmt.Sprintf("terminal-refusal: %v", err))
	}
	if err := checkWorktreeFiles(cloneDir, gatingDir, true, deadline); err != nil {
		return err
	}
	return checkWorktreeFiles(gatingDir, cloneDir, false, deadline)
}

func jobLocalGateEnv(root string) []string {
	cacheDir := filepath.Join(root, "cache")
	return []string{
		"HOME=" + filepath.Join(root, "home"),
		"XDG_CACHE_HOME=" + cacheDir,
		"GOCACHE=" + filepath.Join(cacheDir, "go-build"),
		"GOMODCACHE=" + filepath.Join(cacheDir, "go-mod"),
		"BAZELISK_SKIP_WRAPPER=1",
	}
}

func overlayBaseDefinitions(ctx context.Context, storeDir, baseSHA, gatingDir string, defPaths []string) error {
	return trustedrepo.OverlayBaseDefinitions(ctx, storeDir, baseSHA, gatingDir, defPaths)
}

func (a *attempt) setupGatingWorkspace(ctx context.Context, baseCommit, head string) (string, string, error) {
	gatingDir := filepath.Join(a.root, "gating-work")
	_ = os.RemoveAll(gatingDir)
	if err := os.MkdirAll(gatingDir, 0o755); err != nil {
		return "", "", fmt.Errorf("create gating dir: %w", err)
	}
	if a.storeDir == "" {
		return "", "", semantic("terminal-refusal: missing-trusted-store-dir")
	}
	sourceDir := a.storeDir
	tree, err := trustedrepo.SetupGatingWorkspace(ctx, sourceDir, baseCommit, head, gatingDir)
	if err != nil {
		return "", "", err
	}
	if err := trustedrepo.CheckCleanWorktree(ctx, gatingDir); err != nil {
		return "", "", fmt.Errorf("gating worktree not clean: %w", err)
	}
	if err := checkWorktreeCleanAgainstGating(ctx, a.clone, gatingDir); err != nil {
		return "", "", err
	}
	return gatingDir, tree, nil
}

func verifyGatingDefinitions(ctx context.Context, baseCommit, head, gatingDir string, policy runner.TargetRepoPolicy) (string, error) {
	defPaths, err := trustedrepo.DeriveGateDefinitionPaths(ctx, gatingDir, baseCommit)
	if err != nil {
		return "", semantic(fmt.Sprintf("terminal-refusal: derive-gate-definitions-failed: %v", err))
	}
	if err := checkGateDefinitionsUntouched(ctx, gatingDir, baseCommit, head, defPaths); err != nil {
		return "", err
	}
	if err := overlayBaseDefinitions(ctx, gatingDir, baseCommit, gatingDir, defPaths); err != nil {
		return "", fmt.Errorf("overlay base definitions: %w", err)
	}
	if policy.ConfigSHA256 != "" {
		if err := runner.VerifyConfigHash(gatingDir, policy.ConfigSHA256); err != nil {
			return "", semantic(fmt.Sprintf("terminal-refusal: gate-definition-modified: %v", err))
		}
	}
	return runner.ComputeDefinitionDigest(gatingDir, defPaths)
}

func (a *attempt) recordAndValidateGateReport(report *runner.GateExecutionReport, err error) error {
	if report != nil {
		report.RunnerVersion = a.runnerVersion
		a.gateReport = report
	}
	if err != nil {
		a.log.Printf("declared gates error: %v", err)
		return semantic(fmt.Sprintf("terminal-refusal: declared-gates-error: %v", err))
	}
	if report != nil && !report.Passed {
		for _, r := range report.Results {
			if !r.Passed {
				a.log.Printf("advisory gate %s (%s) failed with exit %d: stdout=%q stderr=%q", r.Gate, r.Command, r.ExitCode, r.Stdout, r.Stderr)
			}
		}
		a.log.Printf("advisory declared gates failed (recorded in report): commit=%s tree=%s digest=%s", report.CommitSha, report.TreeSha, report.ArtifactDigest)
		return nil
	}
	a.log.Printf("declared gates passed: commit=%s tree=%s digest=%s", report.CommitSha, report.TreeSha, report.ArtifactDigest)
	return nil
}

func (a *attempt) readAgentCommitSHA() (string, error) {
	sha, err := trustedrepo.ReadAgentCommitSHA(a.clone)
	if err != nil {
		return "", infra("clone-unreadable")
	}
	return sha, nil
}

func (a *attempt) attachAgentObjects(ctx context.Context) error {
	targetDir := a.storeDir
	if targetDir == "" {
		targetDir = a.clone
	}
	if err := trustedrepo.AttachAgentObjects(targetDir, a.clone); err != nil {
		return infra(fmt.Sprintf("attach-objects-failed: %v", err))
	}
	return nil
}

func resolveBaseCommit(policy runner.TargetRepoPolicy, baseSha string) string {
	if policy.AllowDescendant && baseSha != "" {
		return baseSha
	}
	return policy.PinnedCommit
}

type gatingWorkspace struct {
	dir        string
	tree       string
	defDigest  string
	parentSHA  string
	baseCommit string
	policy     runner.TargetRepoPolicy
}

func (a *attempt) verifyMandatoryPostAgentChecks(ctx context.Context, head string) (*gatingWorkspace, error) {
	mandCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	policy, err := a.checkTargetPolicyAdmission(a.req.GetRepository(), a.req.GetBaseSha())
	if err != nil {
		return nil, semantic(fmt.Sprintf("terminal-refusal: admission-failed: %v", err))
	}
	if len(policy.DeclaredGates) == 0 {
		return nil, semantic("terminal-refusal: declared-gates-empty")
	}

	baseCommit := resolveBaseCommit(policy, a.req.GetBaseSha())
	if err := a.attachAgentObjects(mandCtx); err != nil {
		return nil, err
	}
	parentSHA := a.req.GetParentSha()
	if parentSHA == "" {
		parentSHA = head
	}
	if err := a.verifyParentDescendsFromPin(mandCtx, policy.PinnedCommit, parentSHA); err != nil {
		return nil, err
	}

	gatingDir, tree, err := a.setupGatingWorkspace(mandCtx, baseCommit, head)
	if err != nil {
		return nil, err
	}

	defDigest, err := verifyGatingDefinitions(mandCtx, baseCommit, head, gatingDir, policy)
	if err != nil {
		return nil, err
	}

	return &gatingWorkspace{
		dir:        gatingDir,
		tree:       tree,
		defDigest:  defDigest,
		parentSHA:  parentSHA,
		baseCommit: baseCommit,
		policy:     policy,
	}, nil
}

func (a *attempt) runAdvisoryDeclaredGates(ctx context.Context, gw *gatingWorkspace, head string) error {
	trustedPath := resolveTrustedRunnerPath(a.root, gw.dir, a.d.Getenv)
	extraEnv := jobLocalGateEnv(a.root)

	gateCtx, cancel := a.boundedGateContext(ctx)
	defer cancel()

	report, err := runner.ExecuteDeclaredGates(gateCtx, gw.dir, gw.policy.DeclaredGates, trustedPath, head, gw.parentSHA, gw.tree, gw.baseCommit, gw.defDigest, extraEnv...)
	return a.recordAndValidateGateReport(report, err)
}

// executeDeclaredGates runs mandatory checks under a bounded context and then executes advisory gates.
func (a *attempt) executeDeclaredGates(ctx context.Context) error {
	if _, err := a.checkTargetPolicyAdmission(a.req.GetRepository(), a.req.GetBaseSha()); err != nil {
		return semantic(fmt.Sprintf("terminal-refusal: admission-failed: %v", err))
	}
	head, err := a.readAgentCommitSHA()
	if err != nil {
		return infra("clone-unreadable")
	}
	gw, err := a.verifyMandatoryPostAgentChecks(ctx, head)
	if err != nil {
		return err
	}
	return a.runAdvisoryDeclaredGates(ctx, gw, head)
}
