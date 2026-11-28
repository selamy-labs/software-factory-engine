package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
	"github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// hooksBuildFile is the target the clone must carry (FR-009, H6).
const hooksBuildFile = "tools/hooks/BUILD.bazel"

// hooksInstallTimeout bounds the hooks install (it downloads the pinned
// Bazel and prek on a cold worker).
const hooksInstallTimeout = 20 * time.Minute

// defaultPackReserve is the minimum budget reserved for object attachment and packing
// so advisory in-job gate execution cannot starve artifact generation.
const defaultPackReserve = 30 * time.Second

// fetchBundle downloads source.bundle through its signed URL.
func (a *attempt) fetchBundle(ctx context.Context) error {
	data, err := fetch(ctx, a.d.Client, a.creds.SourceBundleURL)
	if err != nil {
		return asInfra(reasonOf("bundle-fetch-failed", err))
	}
	if err := os.WriteFile(a.bundlePath(), data, 0o600); err != nil {
		return infra("bundle-write-failed")
	}
	a.log.Printf("bundle fetched: %d bytes", len(data))
	return nil
}

func (a *attempt) bundlePath() string { return filepath.Join(a.root, "source.bundle") }

// asInfra turns a reason error into an infra failure, keeping a failure.
func asInfra(err error) error {
	var f *failure
	if errors.As(err, &f) {
		return err
	}
	return infra(err.Error())
}

func classifyCloneError(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "bundle-invalid"):
		return infra("bundle-invalid")
	case strings.Contains(msg, "bundle-tip-mismatch"):
		return infra("bundle-tip-mismatch")
	case strings.Contains(msg, "checkout-failed"):
		return infra("checkout-failed")
	default:
		return infra("clone-failed")
	}
}

// cloneBundle verifies the bundle's tip equals parent_sha, clones it and
// checks parent_sha out (clone_duration).
func (a *attempt) cloneBundle(ctx context.Context) error {
	if a.storeDir == "" {
		a.storeDir = filepath.Join(a.root, "trusted-store")
	}
	parent := a.req.GetParentSha()
	return a.timed(func(d *durationpb.Duration) { a.metrics.CloneDuration = d }, func() error {
		if err := trustedrepo.CloneBundle(ctx, a.bundlePath(), a.storeDir, a.clone, parent); err != nil {
			return classifyCloneError(err)
		}
		a.log.Printf("cloned at %s", parent)
		return nil
	})
}

// installHooks runs `bazelisk run //tools/hooks:install` in the clone when
// the target exists and aborts the attempt otherwise (FR-009, H6).
func (a *attempt) installHooks(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(a.clone, filepath.FromSlash(hooksBuildFile))); err != nil {
		return infra("hooks-missing")
	}
	return a.timed(a.setHookLatency(stageInstall), func() error {
		ctx, cancel := context.WithTimeout(ctx, hooksInstallTimeout)
		defer cancel()
		opt := procrun.Options{
			Dir: a.clone,
			Env: a.toolEnv(nil),
		}
		out, err := procrun.CombinedOutput(ctx, opt, procrun.NewBazelProgram(a.d.Bazelisk), "run", "//tools/hooks:install")
		a.log.Printf("hooks install: %s", strings.TrimSpace(string(out)))
		if err != nil {
			return infra("hooks-install-failed")
		}
		return nil
	})
}

// toolEnv is the minimal environment of every child process: no FACTORY_*
// variable (they carry signed URLs), with HOME, tool caches, and Bazel directories
// pointed to job-local subdirectories under a.root so they are purged on cleanup.
func (a *attempt) toolEnv(extra []string) []string {
	homeDir := filepath.Join(a.root, "home")
	cacheDir := filepath.Join(a.root, "cache")
	pathVal := ""
	if a.d.Getenv != nil {
		pathVal = a.d.Getenv(credentials.KeyPath)
	}
	if pathVal == "" {
		pathVal = credentials.Getenv(credentials.KeyPath)
	}
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{
		"PATH=" + pathVal,
		"HOME=" + homeDir,
		"XDG_CACHE_HOME=" + cacheDir,
		"GOCACHE=" + filepath.Join(cacheDir, "go-build"),
		"GOMODCACHE=" + filepath.Join(cacheDir, "go-mod"),
		"LC_ALL=C",
		"GIT_TERMINAL_PROMPT=0",
	}
	if a.req != nil && a.req.GetPolicy() != nil {
		id := a.req.GetPolicy().GetCommitAuthor()
		env = append(env, fixture.IdentityEnv(id.GetDisplayName(), id.GetEmail())...)
	}
	return append(env, extra...)
}

// taskInputs are the attempt's task inputs, fetched from their attempt
// objects and digest-checked against the signed request. Nothing is read
// from the clone of the target repository, which carries neither the
// factory's spec and rubric nor the issue.
type taskInputs struct {
	spec, issue, rubric []byte
}

// taskFetch is one task input to fetch: its name relative to the attempt
// prefix, the reason a digest mismatch reports, its pin and its slot.
type taskFetch struct {
	name, reason string
	pin          *factoryv1.PinnedFile
	into         *[]byte
}

// fetchTask fetches the spec, the issue and, for a review, the rubric.
func (a *attempt) fetchTask(ctx context.Context) error {
	inputs := []taskFetch{
		{credentials.TaskSpec, "spec-digest-mismatch", a.req.GetSpec(), &a.task.spec},
		{credentials.TaskIssue, "issue-digest-mismatch", a.req.GetIssue(), &a.task.issue},
	}
	if a.req.GetKind() == factoryv1.Attempt_KIND_REVIEW {
		inputs = append(inputs, taskFetch{credentials.TaskRubric, "rubric-digest-mismatch", a.req.GetRubric(), &a.task.rubric})
	}
	for _, in := range inputs {
		data, err := a.fetchPinned(ctx, in.name, in.pin, in.reason)
		if err != nil {
			return err
		}
		*in.into = data
	}
	a.log.Printf("task inputs fetched: spec %d, issue %d, rubric %d bytes", len(a.task.spec), len(a.task.issue), len(a.task.rubric))
	return nil
}

// fetchPinned GETs one task input through its signed URL in
// credentials.json and verifies its digest.
func (a *attempt) fetchPinned(ctx context.Context, name string, pin *factoryv1.PinnedFile, reason string) ([]byte, error) {
	url := a.creds.TaskURLs[name]
	if url == "" {
		return nil, infra("task-url-missing: " + name)
	}
	data, err := fetch(ctx, a.d.Client, url)
	if err != nil {
		return nil, asInfra(reasonOf("task-fetch-failed", err))
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != pin.GetSha256() {
		return nil, infra(reason)
	}
	return data, nil
}

// routeKey selects the worker or critic.
type routeKey struct {
	kind  factoryv1.Attempt_Kind
	route string
}

// routes is the dispatch table (contracts/job.md step 5).
var routes = map[routeKey]func(*attempt, context.Context, taskInputs) error{
	{factoryv1.Attempt_KIND_WORK, routeNone}:         (*attempt).fixtureWork,
	{factoryv1.Attempt_KIND_REVIEW, routeNone}:       (*attempt).scriptedCritic,
	{factoryv1.Attempt_KIND_WORK, routeOpenRouter}:   (*attempt).agentWork,
	{factoryv1.Attempt_KIND_REVIEW, routeOpenRouter}: (*attempt).agentCritic,
}

// dispatch runs the worker or critic until its deadline. A failed review
// attempt is an infra failure whatever ended it (contracts/review.md: a
// crash, a timeout or a rejected manifest counts as infra), so a critic
// failure never consumes the item's semantic budget.
func (a *attempt) dispatch(ctx context.Context) error {
	step, ok := routes[routeKey{a.req.GetKind(), a.req.GetModelRoute()}]
	if !ok {
		return infra("unsupported: " + a.req.GetKind().String() + "/" + a.req.GetModelRoute())
	}
	ctx, cancel := context.WithTimeout(ctx, a.workBudget())
	defer cancel()
	err := step(a, ctx, a.task)
	if a.req.GetKind() == factoryv1.Attempt_KIND_REVIEW {
		return reviewFailure(err)
	}
	return err
}

// workBudget is the time left until task start + run_bound − the upload
// reserve (min(UploadReserve, run_bound/2)), measured on the launcher's
// clock from startReference: the worker stops early enough for the
// manifest upload to finish inside Batch's maxRunDuration.
func (a *attempt) workBudget() time.Duration {
	bound := a.req.GetRunBound().AsDuration()
	return a.startReference().Add(bound - min(UploadReserve, bound/2)).Sub(a.d.Now())
}

// batchTaskIndexEnv is set by Cloud Batch in every runnable's environment;
// it says the launcher runs on a VM Batch provisioned for this job alone.
const batchTaskIndexEnv = "BATCH_TASK_INDEX"

// uptimeFile is the kernel's uptime in seconds; a container shares the
// VM's kernel, so inside the worker it is the VM's uptime.
var uptimeFile = "/proc/uptime"

// startReference is when Batch began counting maxRunDuration (the task's
// start, which is also the job's RUNNING event the controller's run bound
// counts from), as near as the launcher can tell without any Batch
// credential (contracts/job.md, *Launcher*, run budget). The launcher
// itself starts later, by the worker image pull and the container start,
// so its own start would overstate the budget by that much and eat the
// upload reserve. On a Batch VM, which is created for the job, the VM's
// boot time is used instead: it is no later than the task start, so the
// budget can only err short (by the VM's boot-to-task time), never long.
// Off Batch, or when the uptime is unreadable or implausible (a boot
// before start − run_bound/2, i.e. not a VM booted for this task), the
// launcher's start is the reference.
func (a *attempt) startReference() time.Time {
	if a.d.Getenv(credentials.KeyBatchTaskIndex) == "" {
		return a.start
	}
	data, err := os.ReadFile(uptimeFile)
	if err != nil {
		return a.start
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return a.start
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || seconds < 0 {
		return a.start
	}
	boot := a.d.Now().Add(-time.Duration(seconds * float64(time.Second)))
	if boot.After(a.start) || a.start.Sub(boot) > a.req.GetRunBound().AsDuration()/2 {
		return a.start
	}
	a.log.Printf("run budget measured from VM boot, %s before the launcher started", a.start.Sub(boot).Round(time.Second))
	return boot
}

// reviewFailure reclassifies a semantic failure as infra, keeping its
// reason.
func reviewFailure(err error) error {
	var f *failure
	if errors.As(err, &f) && f.outcome == OutcomeSemanticFailure {
		return infra(f.reason)
	}
	return err
}

func (a *attempt) getPackReserve() time.Duration {
	if a != nil && a.packReserve > 0 {
		return a.packReserve
	}
	return defaultPackReserve
}

func (a *attempt) boundedGateContext(ctx context.Context) (context.Context, context.CancelFunc) {
	dl, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	reserve := a.getPackReserve()
	if time.Until(dl) > reserve {
		return context.WithDeadline(ctx, dl.Add(-reserve))
	}
	gateCtx, cancel := context.WithCancel(ctx)
	cancel()
	return gateCtx, func() {}
}

func boundedGateContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return (*attempt)(nil).boundedGateContext(ctx)
}

// fixtureWork is WORK + none: the deterministic commit, with exactly the
// request's trailers, and its pack. The commit's wall-clock is the
// pre-commit hook latency.
func (a *attempt) fixtureWork(ctx context.Context, _ taskInputs) error {
	var res fixture.WorkResult
	err := a.timed(a.setHookLatency(stagePreCommit), func() (err error) {
		res, err = fixture.Work(ctx, fixture.WorkInput{
			Dir: a.clone, Item: a.req.GetItem(), Epoch: a.req.GetEpoch(), Trailers: a.req.GetPolicy().GetCommitTrailers(),
			AuthorName: a.req.GetPolicy().GetCommitAuthor().GetDisplayName(), AuthorEmail: a.req.GetPolicy().GetCommitAuthor().GetEmail(),
			Env: a.toolEnv(nil),
		})
		return err
	})
	if err != nil {
		return semantic("fixture-commit-failed: " + err.Error())
	}
	gw, err := a.verifyMandatoryPostAgentChecks(ctx, res.CommitSHA)
	if err != nil {
		return err
	}
	if err := a.runAdvisoryDeclaredGates(ctx, gw, res.CommitSHA); err != nil {
		return err
	}
	return a.packArtifact(ctx, res.CommitSHA, res.Message)
}

// packArtifact renders the commit range parent_sha..commit as the
// manifest's artifact.
func (a *attempt) packArtifact(ctx context.Context, commit string, message fixture.CommitMessage) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	packCtx, cancel := context.WithTimeout(ctx, a.getPackReserve())
	defer cancel()

	if err := a.attachAgentObjects(packCtx); err != nil {
		return err
	}
	targetDir := a.storeDir
	if targetDir == "" {
		targetDir = a.clone
	}
	pack, err := trustedrepo.Pack(packCtx, targetDir, a.req.GetParentSha(), commit)
	if err != nil {
		if packCtx.Err() != nil {
			return packCtx.Err()
		}
		return infra("pack-failed")
	}
	sum := sha256.Sum256(pack)
	a.artifact = &Artifact{
		CommitSHA: commit, ParentSHA: a.req.GetParentSha(),
		BundleBase64: base64.StdEncoding.EncodeToString(pack), SHA256: hex.EncodeToString(sum[:]),
		Subject: message.Subject, Trailers: message.Trailers,
	}
	a.log.Printf("artifact: commit %s, %d pack bytes", commit, len(pack))
	return nil
}

// scriptedCritic is REVIEW + none; its finding IDs continue after the
// round's earlier findings.
func (a *attempt) scriptedCritic(ctx context.Context, in taskInputs) error {
	_, first, err := a.earlierFindings()
	if err != nil {
		return err
	}
	m, err := fixture.Review(ctx, fixture.ReviewInput{
		Dir: a.clone, Item: a.req.GetItem(), Epoch: a.req.GetEpoch(), Round: a.req.GetReviewRound(), FirstNumber: first,
		BaseSHA: a.req.GetBaseSha(), ReviewedSHA: a.req.GetParentSha(), Rubric: in.rubric, Spec: in.spec,
	})
	if err != nil {
		return infra("critic-failed: " + err.Error())
	}
	return a.setReview(m)
}

func (a *attempt) setReview(m *factoryv1.ReviewManifest) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return infra("review-marshal-failed")
	}
	a.review = data
	a.log.Printf("review: verdict %s, %d findings", m.GetVerdict(), len(m.GetFindings()))
	return nil
}

// headAfter returns the clone's HEAD and its message once an agent ran; a
// HEAD still at parent_sha is a semantic failure (no commit). It reads the
// commit SHA without running Git inside the untrusted clone, and validates
// the object through the trusted store.
func (a *attempt) headAfter(ctx context.Context) (string, fixture.CommitMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	head, err := a.readAgentCommitSHA()
	if err != nil {
		return "", fixture.CommitMessage{}, err
	}
	if head == a.req.GetParentSha() {
		return "", fixture.CommitMessage{}, semantic("no-commit")
	}
	if err := a.attachAgentObjects(ctx); err != nil {
		return "", fixture.CommitMessage{}, err
	}
	targetDir := a.storeDir
	if targetDir == "" {
		targetDir = a.clone
	}
	message, err := trustedrepo.ReadCommitObjectMessage(ctx, targetDir, head)
	if err != nil {
		return "", fixture.CommitMessage{}, infra("clone-unreadable")
	}
	return head, fixture.ParseCommitMessage(message), nil
}

// writeAttemptFile writes one input file for the agent under the attempt
// root and returns its path.
func (a *attempt) writeAttemptFile(name string, data []byte) (string, error) {
	p := filepath.Join(a.root, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return "", fmt.Errorf("write %s: %w", name, err)
	}
	return p, nil
}
