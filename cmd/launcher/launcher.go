package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"

	"github.com/selamy-labs/software-factory-engine/internal/telemetry"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Exit codes.
const (
	ExitOK         = 0
	ExitUnexpected = 1
	ExitRefused    = 70
)

// Environment of the Batch job (contracts/job.md, *Rendering*: exactly
// these three, all capabilities). Everything else the attempt needs (the
// commit trailers, the agent model, the task inputs) is in the signed
// request or behind a URL in credentials.json.
const (
	EnvRequestURL     = "FACTORY_REQUEST_URL"
	EnvRequestSHA256  = "FACTORY_REQUEST_SHA256"
	EnvCredentialsURL = "FACTORY_CREDENTIALS_URL"
)

// UploadReserve is kept back from run_bound for the manifest and log
// uploads: the worker or critic must stop by task start + run_bound −
// UploadReserve so the manifest is written before Batch's maxRunDuration
// (= run_bound) kills the task. A run_bound under twice this keeps half.
const UploadReserve = 3 * time.Minute

// Manifest outcomes (internal/controller observe.go reads these).
const (
	OutcomeSucceeded       = "succeeded"
	OutcomeSemanticFailure = "semantic_failure"
	OutcomeInfraFailure    = "infra_failure"
)

// Model routes (job.proto `model_route`).
const (
	routeNone       = "none"
	routeOpenRouter = "openrouter"
)

// LogObject is the one log the launcher uploads, as credentials.json keys it.
const LogObject = "logs/launcher.log"

const localPatchObject = "patch.diff"
const localTestResultObject = "test-result.json"
const maxLocalPatchBytes = protocol.MaxArtifactBytes

// Deps are the launcher's ports: the environment, the HTTP client for the
// signed URLs, the attempt directory, the two tool binaries, stderr and
// the clock. main wires the real ones; tests wire fakes.
type Deps struct {
	Getenv          func(credentials.Key) string
	Client          httpDoer
	Workdir         string
	Bazelisk        string
	OpenCode        string
	Stderr          io.Writer
	Now             func() time.Time
	CustomAllowlist map[string]runner.TargetRepoPolicy
	OnBeforeCleanup func(root string)
}

// CleanupReceipt records post-task storage cleanup evidence.
type CleanupReceipt struct {
	CleanedPath    string `json:"cleaned_path"`
	BytesUsed      int64  `json:"bytes_used"`
	BytesRemoved   int64  `json:"bytes_removed,omitempty"`
	Outcome        string `json:"outcome"`
	ArtifactDigest string `json:"artifact_digest,omitempty"`
	EstimatedCost  string `json:"estimated_cost,omitempty"`
}

// Manifest is `manifest.json`: the controller reads epoch, outcome, reason
// and metrics (internal/controller.Manifest); the publisher reads artifact;
// the review receipt step reads review. The epoch stamps every upload (I2).
type Manifest struct {
	Epoch   int64           `json:"epoch"`
	Outcome string          `json:"outcome"`
	Reason  string          `json:"reason,omitempty"`
	Metrics json.RawMessage `json:"metrics,omitempty"`
	// Artifact is set by a WORK attempt that produced a commit.
	Artifact *Artifact `json:"artifact,omitempty"`
	// Review is the protojson ReviewManifest of a REVIEW attempt.
	Review             json.RawMessage                `json:"review,omitempty"`
	RunnerVersion      string                         `json:"runner_version,omitempty"`
	Preflight          *runner.PreflightBlockerReport `json:"preflight,omitempty"`
	AdvisoryGateReport *runner.GateExecutionReport    `json:"advisory_gate_report,omitempty"`
	GateReport         *runner.GateExecutionReport    `json:"gate_report,omitempty"`
	CleanupReceipt     *CleanupReceipt                `json:"cleanup_receipt,omitempty"`
}

// Artifact is the WORK result: a self-contained packfile of the new commit
// (base64; sha256 over the raw bytes) and what the publisher re-verifies
// from the commit object itself.
type Artifact struct {
	CommitSHA    string            `json:"commit_sha"`
	ParentSHA    string            `json:"parent_sha"`
	BundleBase64 string            `json:"bundle_base64"`
	SHA256       string            `json:"sha256"`
	Subject      string            `json:"subject,omitempty"`
	Trailers     map[string]string `json:"trailers,omitempty"`
}

// bundle is credentials.json as the controller writes it
// (credentials.Bundle). Its optional `feedback` member carries the
// attempt's `feedback.json` (quoted feedback only); absent means none.
type bundle struct {
	credentials.Bundle
}

// failure is how an attempt step ends other than by success: an outcome
// and a reason for the manifest.
type failure struct {
	outcome, reason string
}

func (f *failure) Error() string { return f.outcome + ": " + f.reason }

func infra(reason string) error    { return &failure{OutcomeInfraFailure, reason} }
func semantic(reason string) error { return &failure{OutcomeSemanticFailure, reason} }

// toFailure classifies a step error: a failure as it is, anything else as
// an infra failure named by its text.
func toFailure(err error) *failure {
	var f *failure
	if errors.As(err, &f) {
		return f
	}
	return &failure{OutcomeInfraFailure, "launcher: " + err.Error()}
}

// attempt is the state of one run after the refusal checks passed.
type attempt struct {
	d        Deps
	log      *logger
	req      *factoryv1.JobRequest
	creds    bundle
	root     string
	clone    string
	storeDir string
	// start is when the launcher started, i.e. the task start Batch
	// measures maxRunDuration from.
	start time.Time
	// task holds the fetched and digest-checked task inputs.
	task    taskInputs
	metrics *factoryv1.AttemptMetrics
	// packReserve is the reserved budget for artifact packing after gates; defaults to 30s.
	packReserve time.Duration
	// result is filled by the dispatched worker or critic.
	artifact        *Artifact
	localPatch      []byte
	localTestResult []byte
	review          json.RawMessage
	runnerVersion   string
	preflightReport *runner.PreflightBlockerReport
	gateReport      *runner.GateExecutionReport
	cleanupReceipt  *CleanupReceipt
	cleaned         bool
}

// Run is main without the process: it returns the exit code.
func Run(ctx context.Context, d Deps) int {
	ctx, shutdownTelemetry := telemetry.Boot(ctx, d.Getenv, "launcher", d.Getenv(credentials.KeyFactoryRelease))
	defer shutdownTelemetry()
	start := d.Now()
	log := newLogger(d.Stderr)
	a, err := prepare(ctx, d, log)
	if err != nil {
		log.Printf("refuse: %v", err)
		return ExitRefused
	}
	defer a.cleanup()
	a.start = start
	manifest := a.execute(ctx)
	uploadCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		uploadCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
	}
	if err := a.upload(uploadCtx, manifest); err != nil {
		log.Printf("upload failed: %v", err)
		return ExitUnexpected
	}
	log.Printf("done: outcome %s reason %q", manifest.Outcome, manifest.Reason)
	return ExitOK
}

func run(ctx context.Context, d Deps) int {
	return Run(ctx, d)
}

func loadTargetPolicy(d *Deps) error {
	if d.CustomAllowlist != nil {
		return nil
	}
	policy, err := runner.ParseTargetPolicy(d.Getenv(credentials.KeyFactoryTargetPolicy))
	if err != nil {
		return errors.New("target-policy-invalid")
	}
	d.CustomAllowlist = map[string]runner.TargetRepoPolicy{policy.Repository: policy}
	return nil
}

// prepare reads the environment, fetches and verifies the request, refuses
// a present cache (FR-021), and fetches credentials.json once.
func prepare(ctx context.Context, d Deps, log *logger) (result *attempt, err error) {
	requestURL, digest, credentialsURL := d.Getenv(credentials.KeyFactoryRequestURL), d.Getenv(credentials.KeyFactoryRequestSHA256), d.Getenv(credentials.KeyFactoryCredentialsURL)
	if requestURL == "" || digest == "" || credentialsURL == "" {
		return nil, errors.New("env-missing")
	}
	if err := loadTargetPolicy(&d); err != nil {
		return nil, err
	}
	req, err := fetchRequest(ctx, d.Client, requestURL, digest)
	if err != nil {
		return nil, err
	}
	ctx, operation := telemetry.Start(ctx, "prepare", req.GetTraceParent())
	defer func() { operation.End(err) }()
	log.Correlation(ctx)
	log.Printf("request: item %s epoch %d kind %s route %s", req.GetItem(), req.GetEpoch(), req.GetKind(), req.GetModelRoute())
	if req.GetCache() != nil {
		return nil, errors.New("cache-configured")
	}
	creds, err := fetchCredentials(ctx, d.Client, credentialsURL, req.GetEpoch())
	if err != nil {
		return nil, err
	}
	root := filepath.Join(d.Workdir, fmt.Sprintf("%s-%d", credentials.ItemID(req.GetItem()), req.GetEpoch()))
	for _, sub := range []string{
		"work",
		"home",
		"cache",
		filepath.Join("cache", "go-build"),
		filepath.Join("cache", "go-mod"),
		filepath.Join("cache", "bazel_user_root"),
		filepath.Join("cache", "bazel_disk_cache"),
	} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			return nil, fmt.Errorf("workdir: %w", err)
		}
	}
	return &attempt{d: d, log: log, req: req, creds: creds, root: root, clone: filepath.Join(root, "work"), storeDir: filepath.Join(root, "trusted-store"), metrics: &factoryv1.AttemptMetrics{}}, nil
}

// fetchRequest downloads request.binpb, verifies its SHA-256 against the
// plain digest in the environment and decodes it.
func fetchRequest(ctx context.Context, client httpDoer, url, digest string) (*factoryv1.JobRequest, error) {
	data, err := fetch(ctx, client, url)
	if err != nil {
		return nil, reasonOf("request-fetch-failed", err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != digest {
		return nil, errors.New("request-digest-mismatch")
	}
	req := &factoryv1.JobRequest{}
	if err := proto.Unmarshal(data, req); err != nil {
		return nil, fmt.Errorf("request-invalid: %w", err)
	}
	if err := validateRequest(req); err != nil {
		return nil, err
	}
	if err := fixture.ValidateIdentity(req.GetPolicy().GetCommitAuthor().GetDisplayName(), req.GetPolicy().GetCommitAuthor().GetEmail()); err != nil {
		return nil, errors.New("request-invalid: commit_author")
	}
	return req, nil
}

// Match the Item.name contract before deriving filesystem or object paths.
var itemNamePattern = regexp.MustCompile(`^items/[a-z0-9-]{1,63}$`)

// validateRequest checks the fields the launcher dispatches on.
func validateRequest(req *factoryv1.JobRequest) error {
	for _, check := range []func(*factoryv1.JobRequest) error{
		validateRequestIdentity, validateRequestInputs, validateRequestExecution,
	} {
		if err := check(req); err != nil {
			return err
		}
	}
	return nil
}

// validateRequestIdentity checks routing before any input-derived path is used.
func validateRequestIdentity(req *factoryv1.JobRequest) error {
	switch {
	case req.GetItem() == "" || req.GetEpoch() <= 0 || req.GetParentSha() == "" || req.GetBaseSha() == "":
		return errors.New("request-invalid: item, epoch, parent_sha and base_sha are required")
	case !itemNamePattern.MatchString(req.GetItem()):
		return errors.New("request-invalid: item name")
	case req.GetKind() != factoryv1.Attempt_KIND_WORK && req.GetKind() != factoryv1.Attempt_KIND_REVIEW:
		return errors.New("request-invalid: kind")
	case req.GetModelRoute() != routeNone && req.GetModelRoute() != routeOpenRouter:
		return errors.New("request-invalid: model_route")
	}
	return nil
}

// validateRequestInputs preserves the task-pin and review-field error order.
func validateRequestInputs(req *factoryv1.JobRequest) error {
	review := req.GetKind() == factoryv1.Attempt_KIND_REVIEW
	switch {
	case !pinnedTo(req, req.GetSpec(), credentials.TaskSpec):
		return errors.New("request-invalid: spec pin")
	case !pinnedTo(req, req.GetIssue(), credentials.TaskIssue):
		return errors.New("request-invalid: issue pin")
	case review && !pinnedTo(req, req.GetRubric(), credentials.TaskRubric):
		return errors.New("request-invalid: rubric pin")
	case review && req.GetReviewRound() < 1:
		return errors.New("request-invalid: review_round")
	}
	return nil
}

// validateRequestExecution checks execution bounds and output policy last.
func validateRequestExecution(req *factoryv1.JobRequest) error {
	switch {
	case req.GetRunBound().AsDuration() <= 0:
		return errors.New("request-invalid: run_bound")
	case fixture.ValidateTrailers(req.GetPolicy().GetCommitTrailers()) != nil:
		return errors.New("request-invalid: commit_trailers")
	case req.GetModelRoute() == routeOpenRouter && req.GetPolicy().GetAgentModel() == "":
		return errors.New("request-invalid: agent_model")
	}
	return nil
}

// pinnedTo reports whether pin carries a digest and names this attempt's
// own object for the task input name: the launcher fetches nothing else.
func pinnedTo(req *factoryv1.JobRequest, pin *factoryv1.PinnedFile, name string) bool {
	return pin.GetSha256() != "" && pin.GetObject() == credentials.TaskObject(credentials.ItemID(req.GetItem()), req.GetEpoch(), name)
}

// fetchCredentials downloads credentials.json once and checks its epoch
// against the signed request (I2).
func fetchCredentials(ctx context.Context, client httpDoer, url string, epoch int64) (bundle, error) {
	data, err := fetch(ctx, client, url)
	if err != nil {
		return bundle{}, reasonOf("credentials-fetch-failed", err)
	}
	var b bundle
	if err := json.Unmarshal(data, &b); err != nil {
		return bundle{}, errors.New("credentials-invalid")
	}
	if b.Epoch != epoch || b.SourceBundleURL == "" || b.ManifestUploadURL == "" {
		return bundle{}, errors.New("credentials-invalid: epoch or urls")
	}
	return b, nil
}

// execute runs the attempt steps and renders the manifest; it never
// returns an error, because every ending must be uploaded.
func (a *attempt) execute(ctx context.Context) Manifest {
	ctx, operation := telemetry.Start(ctx, attemptStage(a.req), a.req.GetTraceParent())
	a.log.Correlation(ctx)
	manifest := a.executeSteps(ctx)
	operation.EndOK(manifest.Outcome == OutcomeSucceeded)
	return manifest
}

func attemptStage(req *factoryv1.JobRequest) string {
	if req.GetKind() == factoryv1.Attempt_KIND_REVIEW {
		return "review"
	}
	return "run"
}

func (a *attempt) executeSteps(ctx context.Context) Manifest {
	runBound := a.req.GetRunBound().AsDuration()
	if runBound > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, runBound)
		defer cancel()
	}
	m := Manifest{Epoch: a.req.GetEpoch(), Outcome: OutcomeSucceeded}
	if err := a.steps(ctx); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			m.Outcome, m.Reason = OutcomeSemanticFailure, "run-bound"
		} else {
			f := toFailure(err)
			m.Outcome, m.Reason = f.outcome, f.reason
		}
		a.log.Printf("attempt ended: outcome=%s reason=%s", m.Outcome, m.Reason)
	}
	if err := a.prepareLocalEvidence(ctx, m); err != nil {
		m.Outcome, m.Reason = OutcomeInfraFailure, "local-evidence: "+err.Error()
	}
	m.Artifact, m.Review = a.artifact, a.review
	m.RunnerVersion = a.runnerVersion
	m.Preflight = a.preflightReport
	m.AdvisoryGateReport = a.gateReport
	m.GateReport = a.gateReport
	a.measure(ctx)
	if metrics, err := protojson.Marshal(a.metrics); err == nil {
		m.Metrics = metrics
	}
	a.prepareCleanupReceipt(m.Outcome)
	m.CleanupReceipt = a.cleanupReceipt
	return m
}

// prepareLocalEvidence captures the patch before the workspace is cleaned.
// The URLs are only issued by an explicitly configured local service.
func (a *attempt) prepareLocalEvidence(ctx context.Context, manifest Manifest) error {
	if _, ok := a.creds.LogUploadURLs[localPatchObject]; ok && a.artifact != nil {
		dir := a.storeDir
		if dir == "" {
			dir = a.clone
		}
		patch, err := trustedrepo.Patch(ctx, dir, a.artifact.ParentSHA, a.artifact.CommitSHA, maxLocalPatchBytes)
		if err != nil {
			return err
		}
		a.localPatch = patch
	}
	if _, ok := a.creds.LogUploadURLs[localTestResultObject]; ok {
		data, err := json.Marshal(struct {
			Outcome    string                      `json:"outcome"`
			Reason     string                      `json:"reason,omitempty"`
			GateReport *runner.GateExecutionReport `json:"gate_report,omitempty"`
		}{Outcome: manifest.Outcome, Reason: manifest.Reason, GateReport: a.gateReport})
		if err != nil {
			return err
		}
		a.localTestResult = data
	}
	return nil
}

// steps is the attempt in order: task inputs, bundle, clone, admission, hooks, work.
func (a *attempt) steps(ctx context.Context) error {
	for _, step := range []func(context.Context) error{
		a.fetchTask,
		a.fetchBundle,
		a.cloneBundle,
		a.verifyAdmissionAndPreflight,
		a.installHooks,
		a.dispatch,
	} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

func computeBytesUsed(root string) int64 {
	var total int64
	_ = filepath.Walk(root, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi != nil && !fi.IsDir() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func machineTypeRate(machineType string) float64 {
	switch machineType {
	case "e2-standard-2":
		return 0.067
	case "e2-standard-8":
		return 0.268
	case "e2-standard-16":
		return 0.536
	default:
		// Default to e2-standard-4 rate ($0.134/hr).
		return 0.134
	}
}

func (a *attempt) prepareCleanupReceipt(outcome string) {
	if a == nil || a.root == "" {
		return
	}
	bytesUsed := computeBytesUsed(a.root)
	var artDigest string
	if a.artifact != nil {
		artDigest = a.artifact.SHA256
	}
	var duration time.Duration
	if a.d.Now != nil && !a.start.IsZero() {
		duration = a.d.Now().Sub(a.start)
	}
	mt := ""
	if a.d.Getenv != nil {
		mt = a.d.Getenv(credentials.KeyBatchMachineType)
	} else {
		mt = credentials.Getenv(credentials.KeyBatchMachineType)
	}
	rate := machineTypeRate(mt)
	estCost := duration.Hours() * rate
	costStr := fmt.Sprintf("$%.4f (estimated)", estCost)

	cleanupOutcome := "cleaned"
	err := a.cleanup()
	if err != nil {
		cleanupOutcome = fmt.Sprintf("cleanup-failed: %v", err)
	}

	remaining := computeBytesUsed(a.root)
	bytesRemoved := bytesUsed - remaining
	if bytesRemoved < 0 {
		bytesRemoved = 0
	}

	a.cleanupReceipt = &CleanupReceipt{
		CleanedPath:    a.root,
		BytesUsed:      bytesUsed,
		BytesRemoved:   bytesRemoved,
		Outcome:        cleanupOutcome,
		ArtifactDigest: artDigest,
		EstimatedCost:  costStr,
	}
}

func (a *attempt) cleanup() error {
	if a == nil || a.root == "" || a.cleaned {
		return nil
	}
	a.cleaned = true
	if a.d.OnBeforeCleanup != nil {
		a.d.OnBeforeCleanup(a.root)
		a.d.OnBeforeCleanup = nil
	}
	shutErr := a.shutdownBazelWorkspaces()
	chmodDirsWritable(a.root)
	remErr := os.RemoveAll(a.root)
	return errors.Join(shutErr, remErr)
}

func isBazelWorkspace(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	for _, marker := range []string{"MODULE.bazel", "WORKSPACE", "WORKSPACE.bazel", "REPO.bazel"} {
		if fi, err := os.Stat(filepath.Join(dir, marker)); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func (a *attempt) bazelProgram() (string, error) {
	name := "bazel"
	if a != nil && a.d.Bazelisk != "" {
		name = a.d.Bazelisk
	}
	path, err := procrun.LookPath(name)
	if err == nil {
		return path, nil
	}
	fallback := "bazel"
	if name == "bazel" {
		fallback = "bazelisk"
	}
	if path, err := procrun.LookPath(fallback); err == nil {
		return path, nil
	}
	return "", err
}

func (a *attempt) shutdownBazelWorkspaces() error {
	var targets []string
	for _, dir := range []string{filepath.Join(a.root, "gating-work"), a.clone} {
		if isBazelWorkspace(dir) {
			targets = append(targets, dir)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	bzl, err := a.bazelProgram()
	if err != nil {
		return nil
	}
	var errs []error
	for _, dir := range targets {
		if err := a.shutdownSingleWorkspace(bzl, dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *attempt) shutdownSingleWorkspace(bzl, dir string) error {
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	opt := procrun.Options{
		Dir: dir,
		Env: a.toolEnv([]string{"BAZELISK_SKIP_WRAPPER=1"}),
	}
	if _, err := procrun.Run(shutCtx, opt, procrun.NewBazelProgram(bzl), "shutdown"); err != nil {
		return fmt.Errorf("bazel shutdown %s: %w", dir, err)
	}
	return nil
}

func chmodDirsWritable(root string) {
	_ = filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err == nil && fi.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
}

// upload PUTs the manifest, then the log, to the signed URLs from
// credentials.json and nowhere else. A log upload failure is reported on
// stderr but does not change the exit code: the manifest is the record.
func (a *attempt) upload(ctx context.Context, m Manifest) error {
	for _, evidence := range []struct {
		name        string
		contentType string
		data        []byte
	}{
		{localPatchObject, "text/plain", a.localPatch},
		{localTestResultObject, "application/json", a.localTestResult},
	} {
		url, ok := a.creds.LogUploadURLs[evidence.name]
		if !ok || evidence.data == nil {
			continue
		}
		if err := put(ctx, a.d.Client, url, evidence.contentType, evidence.data); err != nil {
			return reasonOf("local-evidence-upload-failed", err)
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	if err := put(ctx, a.d.Client, a.creds.ManifestUploadURL, "application/json", data); err != nil {
		return reasonOf("manifest-upload-failed", err)
	}
	a.log.Printf("manifest uploaded: outcome %s", m.Outcome)
	url, ok := a.creds.LogUploadURLs[LogObject]
	if !ok {
		return nil
	}
	if err := put(ctx, a.d.Client, url, "text/plain", a.log.Bytes()); err != nil {
		fmt.Fprintf(a.d.Stderr, "launcher: log upload failed: %v\n", reasonOf("log-upload-failed", err))
	}
	return nil
}

// reasonOf maps an HTTP failure onto a manifest reason: 403 is an expired
// capability (contracts/job.md step 3), anything else keeps the step name.
func reasonOf(step string, err error) error {
	var s *statusError
	if errors.As(err, &s) && s.code == 403 {
		return errors.New("credential-expired")
	}
	return fmt.Errorf("%s: %w", step, err)
}
