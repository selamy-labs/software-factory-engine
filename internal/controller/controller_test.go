package controller_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

const (
	repository   = "example-partner/platform"
	baseSHA      = "0123456789abcdef0123456789abcdef01234567"
	headSHA      = "89abcdef0123456789abcdef0123456789abcdef"
	parentKey    = "projects/example-factory/secrets/example-model-parent"
	workerImage  = "us-central1-docker.pkg.dev/factory/software-factory-workers/worker"
	workerDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	specText     = "# Spec\n"
	rubricText   = "# Rubric\n"
	issueText    = "### Scope\n\ndocs/\n"
	coAuthor     = "Example Partner Bot <bot@example.invalid>"
	perAttempt   = int64(5_000_000)
	total        = int64(25_000_000)
)

var (
	start   = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	errBoom = errors.New("boom")
	// The pins are the digests of the task bytes the fixture's Preparer
	// delivers.
	specSHA   = sha256Hex(specText)
	rubricSHA = sha256Hex(rubricText)
	issueSHA  = sha256Hex(issueText)
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// fixtureReservation is what a fixture item (`model_route: none`) reserves:
// the compute estimate for the profile's one-hour run bound (Should-fix
// 12), below perAttempt.
const fixtureReservation = int64(controller.DefaultComputeHourlyMicros)

// testingT is the slice of testing.TB that *testing.T and *rapid.T share.
type testingT interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func readRunfile(t testingT, rel string) []byte {
	t.Helper()
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append([]string{filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel)}, candidates...)
	}
	for _, c := range candidates {
		if b, err := os.ReadFile(c); err == nil {
			return b
		}
	}
	t.Fatalf("%s not found in runfiles (tried %v)", rel, candidates)
	return nil
}

// fakeClock advances only when the controller sleeps or the test says so.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	onSleep func()
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.advance(d)
	if c.onSleep != nil {
		c.onSleep()
	}
	return nil
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// hookedStore runs a hook before a Put so a test can stage a concurrent
// writer between a read and the CAS that follows it, and injects errors.
type hookedStore struct {
	store.Store
	mu        sync.Mutex
	beforePut func(name string)
	beforeGet func(name string)
	putErr    map[string]error
}

func (h *hookedStore) Get(ctx context.Context, name string) ([]byte, int64, error) {
	h.mu.Lock()
	hook := h.beforeGet
	h.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	return h.Store.Get(ctx, name)
}

func (h *hookedStore) Put(ctx context.Context, name string, data []byte, ifGeneration int64) (int64, error) {
	h.mu.Lock()
	hook, err := h.beforePut, h.putErr[name]
	h.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	if err != nil {
		return 0, err
	}
	return h.Store.Put(ctx, name, data, ifGeneration)
}

type fixture struct {
	t         testingT
	state     *hookedStore
	artifacts *store.Memory
	jobs      *batch.Fake
	keys      *credentials.FakeModelKeys
	bundler   *credentials.FakeBundler
	signer    *credentials.FakeSigner
	clock     *fakeClock
	cfg       controller.Config
	c         *controller.Controller
}

func newFixture(t testingT) *fixture {
	t.Helper()
	profileBytes := readRunfile(t, "infra/profiles/standard-v1.json")
	profile, err := deploy.ParseProfile(profileBytes)
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: start}
	f := &fixture{
		t:         t,
		state:     &hookedStore{Store: store.NewMemory(), putErr: map[string]error{}},
		artifacts: store.NewMemory(),
		jobs:      batch.NewFake(clock.Now),
		keys:      credentials.NewFakeModelKeys(),
		bundler:   credentials.NewFakeBundler(),
		signer:    &credentials.FakeSigner{},
		clock:     clock,
	}
	f.bundler.Bundles[credentials.BundleKey(repository, baseSHA)] = []byte("bundle")
	f.bundler.Bundles[credentials.BundleKey(repository, headSHA)] = []byte("bundle-head")
	f.cfg = controller.DefaultConfig()
	f.cfg.WorkerImage, f.cfg.WorkerImageDigest = workerImage, workerDigest
	f.cfg.WorkerServiceAccount = "worker@factory.iam.gserviceaccount.com"
	f.cfg.Profile, f.cfg.ProfileBytes = profile, profileBytes
	f.cfg.Rubric = &factoryv1.PinnedFile{Path: "specs/002-single-worker-batch-pilot/rubric.md", Sha256: rubricSHA}
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		repository: {
			Repository:   repository,
			PinnedCommit: baseSHA,
			ConfigSHA256: strings.Repeat("a", 64),
			DeclaredGates: []runner.GateDefinition{
				{
					Gate:        runner.GateFormatting,
					Description: "Formatting",
					Command:     "prek run --all-files go-format",
				},
			},
		},
	}
	f.c = f.controller()
	return f
}

// controller builds a Controller over the fixture's ports; a second one
// is a second concurrent pass.
func (f *fixture) controller() *controller.Controller {
	return &controller.Controller{
		State: f.state, Artifacts: f.artifacts, Jobs: f.jobs, Clock: f.clock, Config: f.cfg,
		Preparer: &credentials.Preparer{
			Artifacts: f.artifacts, Signer: f.signer, Bundler: f.bundler, Keys: f.keys, Now: f.clock.Now,
			Task: &credentials.Task{
				Rubric: []byte(rubricText), Admitted: f.state,
				Tenants: credentials.FakeTenants{"example-partner": {CommitAuthorName: "Software Factory", CommitAuthorEmail: "factory@example.invalid",
					Keys: []string{"Factory-Item", "Factory-Attempt", "Co-Authored-By"}, CoAuthoredBy: coAuthor,
				}},
				AgentModel: "openrouter/test-model",
			},
		},
	}
}

type itemOpt func(*factoryv1.Item)

func withState(s factoryv1.Item_State) itemOpt { return func(i *factoryv1.Item) { i.State = s } }
func withOwner(o factoryv1.Item_Owner) itemOpt { return func(i *factoryv1.Item) { i.Owner = o } }
func withRequester(r string) itemOpt           { return func(i *factoryv1.Item) { i.Request.Requester = r } }
func withTotal(micros int64) itemOpt {
	return func(i *factoryv1.Item) { i.Request.Limits.TotalMicros = micros }
}

// admit writes an item as intake would: ADMITTED, OWNER_FACTORY, epoch 0,
// and PilotState.active_item naming it (the first admitted item only).
func (f *fixture) admit(id string, opts ...itemOpt) *factoryv1.Item {
	f.t.Helper()
	item := &factoryv1.Item{
		Name: "items/" + id,
		Request: &factoryv1.IntakeRequest{
			Repository: repository, IssueNumber: 42, Label: "factory", Requester: "fixture:test",
			ModelKey: &factoryv1.SecretReference{Secret: parentKey},
			Limits:   &factoryv1.SpendLimits{TotalMicros: total, PerAttemptMicros: perAttempt, ModelCreditMicros: 3_000_000},
		},
		State: factoryv1.Item_STATE_ADMITTED, Owner: factoryv1.Item_OWNER_FACTORY,
		BaseSha: baseSHA, Branch: "factory/" + id,
		SpecPath: "specs/002-single-worker-batch-pilot/spec.md", SpecSha256: specSHA,
		IssueBodySha256: issueSHA,
	}
	for _, o := range opts {
		o(item)
	}
	f.write(item.GetName(), item)
	for name, text := range map[string]string{
		credentials.IssueObject(item.GetName()): issueText,
		credentials.SpecObject(item.GetName()):  specText,
	} {
		if _, err := f.state.Store.Put(context.Background(), name, []byte(text), 0); err != nil {
			f.t.Fatal(err)
		}
	}
	f.write("decisions/"+id, &factoryv1.IntakeDecision{Outcome: factoryv1.IntakeDecision_OUTCOME_ADMITTED, Item: item.GetName()})
	pilot, gen := f.pilot()
	if pilot.GetActiveItem() == "" {
		pilot.ActiveItem = item.GetName()
		f.put(controller.PilotStateName, pilot, gen)
	}
	return item
}

func (f *fixture) write(name string, m proto.Message) {
	f.t.Helper()
	_, gen, err := f.state.Get(context.Background(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		f.t.Fatal(err)
	}
	f.put(name, m, gen)
}

func (f *fixture) put(name string, m proto.Message, gen int64) {
	f.t.Helper()
	data, err := proto.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.state.Store.Put(context.Background(), name, data, gen); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) item(id string) *factoryv1.Item {
	f.t.Helper()
	data, _, err := f.state.Get(context.Background(), "items/"+id)
	if err != nil {
		f.t.Fatal(err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		f.t.Fatal(err)
	}
	return item
}

func (f *fixture) pilot() (*factoryv1.PilotState, int64) {
	f.t.Helper()
	state := &factoryv1.PilotState{}
	data, gen, err := f.state.Get(context.Background(), controller.PilotStateName)
	if errors.Is(err, store.ErrNotFound) {
		return state, 0
	}
	if err != nil {
		f.t.Fatal(err)
	}
	if err := proto.Unmarshal(data, state); err != nil {
		f.t.Fatal(err)
	}
	return state, gen
}

func (f *fixture) manifest(id string, epoch int64, outcome, reason string, metrics string) {
	f.t.Helper()
	m := controller.Manifest{Epoch: epoch, Outcome: outcome, Reason: reason}
	if outcome == controller.ManifestOutcomeSucceeded {
		m.GateReport = &runner.GateExecutionReport{
			Advisory:  true,
			Passed:    true,
			CommitSha: "c0ffee",
			Results:   []runner.GateExecutionResult{{Gate: runner.GateFormatting, Passed: true}},
		}
		m.Artifact = &controller.ManifestArtifact{CommitSHA: "c0ffee"}
	}
	if metrics != "" {
		m.Metrics = json.RawMessage(metrics)
	}
	data, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	name := credentials.ManifestObject(id, epoch)
	_, gen, _ := f.artifacts.Get(context.Background(), name)
	if _, err := f.artifacts.Put(context.Background(), name, data, gen); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) claim() *controller.Claim {
	f.t.Helper()
	claim, err := f.c.Claim(context.Background())
	if err != nil {
		f.t.Fatalf("claim: %v", err)
	}
	return claim
}

func (f *fixture) observe(id string) *controller.Observation {
	f.t.Helper()
	obs, err := f.c.Observe(context.Background(), "items/"+id)
	if err != nil {
		f.t.Fatalf("observe: %v", err)
	}
	return obs
}

// assertGlobals is A4, A5 and A6 over the fakes.
func (f *fixture) assertGlobals() {
	f.t.Helper()
	if live := f.jobs.Live(); len(live) > 1 {
		f.t.Fatalf("A5: %d live jobs: %v", len(live), live)
	}
	for _, id := range f.jobs.All() {
		spec, _ := f.jobs.Spec(id)
		labels := spec.Labels()
		if labels[batch.LabelItem] == "" || labels[batch.LabelEpoch] == "" {
			f.t.Fatalf("A6: job %s labels %v", id, labels)
		}
	}
	pilot, _ := f.pilot()
	if pilot.GetSettledMicros() > pilot.GetReservedMicros() || pilot.GetReservedMicros() > f.cfg.PilotTotalMicros {
		f.t.Fatalf("A4: pilot reserved %d settled %d", pilot.GetReservedMicros(), pilot.GetSettledMicros())
	}
	names, _ := f.state.List(context.Background(), "items/")
	var reserved, settled int64
	for _, name := range names {
		if len(name) <= len("items/") || containsSlash(name[len("items/"):]) {
			continue
		}
		for _, a := range f.item(name[len("items/"):]).GetAttempts() {
			if a.GetSettledMicros() > a.GetReservedMicros() {
				f.t.Fatalf("A4: attempt %d settled %d > reserved %d", a.GetEpoch(), a.GetSettledMicros(), a.GetReservedMicros())
			}
			reserved += a.GetReservedMicros()
			settled += a.GetSettledMicros()
		}
	}
	if pilot.GetSlot() == nil && (reserved != pilot.GetReservedMicros() || settled != pilot.GetSettledMicros()) {
		f.t.Fatalf("ledger: pilot reserved %d settled %d, attempts %d %d", pilot.GetReservedMicros(), pilot.GetSettledMicros(), reserved, settled)
	}
}

func containsSlash(s string) bool {
	for _, r := range s {
		if r == '/' {
			return true
		}
	}
	return false
}

func TestClaimCreatesTheJob(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	// Act
	claim := f.claim()
	// Assert
	if claim == nil || claim.Epoch != 1 || claim.JobID != "item-a-1" || claim.Adopted || claim.Kind != factoryv1.Attempt_KIND_WORK {
		t.Fatalf("claim %+v", claim)
	}
	item := f.item("item-a")
	attempt := item.GetAttempts()[0]
	switch {
	case item.GetState() != factoryv1.Item_STATE_RUNNING || item.GetEpoch() != 1:
		t.Fatalf("item %v epoch %d", item.GetState(), item.GetEpoch())
	case attempt.GetJobId() != "item-a-1" || attempt.GetReservedMicros() != fixtureReservation || attempt.GetParentSha() != baseSHA:
		t.Fatalf("attempt %+v", attempt)
	case attempt.GetOutcome() != factoryv1.Attempt_OUTCOME_UNSPECIFIED || attempt.GetCreateTime().AsTime() != start:
		t.Fatalf("attempt %+v", attempt)
	}
	pilot, _ := f.pilot()
	if pilot.GetSlot().GetItem() != "items/item-a" || pilot.GetSlot().GetEpoch() != 1 || pilot.GetReservedMicros() != fixtureReservation {
		t.Fatalf("pilot %+v", pilot)
	}
	spec, ok := f.jobs.Spec("item-a-1")
	if !ok || spec.Image != workerImage+"@"+workerDigest || spec.RunBound != time.Hour || spec.MaxRetryCount != 0 {
		t.Fatalf("job spec %+v", spec)
	}
	if spec.Env[batch.EnvRequestURL] == "" || spec.Env[batch.EnvCredentialsURL] == "" || spec.Env[batch.EnvRequestSHA256] == "" {
		t.Fatalf("job env %v", spec.Env)
	}
	data, _, err := f.state.Get(context.Background(), controller.JobRequestName("items/item-a", 1))
	if err != nil {
		t.Fatalf("durable request: %v", err)
	}
	req := &factoryv1.JobRequest{}
	if err := proto.Unmarshal(data, req); err != nil {
		t.Fatal(err)
	}
	policy, err := runner.ParseTargetPolicy(spec.Env[batch.EnvTargetPolicy])
	if err != nil || policy.Repository != req.GetRepository() || policy.PinnedCommit != req.GetBaseSha() {
		t.Fatalf("target policy=%+v request=%+v error=%v", policy, req, err)
	}
	switch {
	case req.GetModelRoute() != controller.ModelRouteNone || req.GetModelKey() != nil || req.GetCache() != nil:
		t.Fatalf("fixture request %+v", req)
	case req.GetProfileDigest() != deploy.Digest(f.cfg.ProfileBytes) || req.GetImageDigest() != workerDigest:
		t.Fatalf("digests %+v", req)
	case req.GetQueueBound().AsDuration() != 30*time.Minute || req.GetRunBound().AsDuration() != time.Hour:
		t.Fatalf("bounds %+v", req)
	case req.GetSpec().GetSha256() != specSHA || req.GetRubric() != nil || req.GetReservedMicros() != fixtureReservation:
		t.Fatalf("pins %+v", req)
	}
	if len(f.keys.Live()) != 0 {
		t.Fatalf("fixture item minted a key")
	}
	f.assertGlobals()
}

func TestClaimRejectsUnallowlistedRepositoryWithoutCreatingJob(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-unallowlisted", func(item *factoryv1.Item) {
		item.Request.Repository = "unallowlisted/repo"
	})

	// Act
	claim := f.claim()

	// Assert
	if claim == nil || !claim.Parked {
		t.Fatalf("expected claim to park unallowlisted repository, got %+v", claim)
	}
	if !strings.Contains(claim.Reason, "not in target allowlist") {
		t.Fatalf("expected reason to contain 'not in target allowlist', got %q", claim.Reason)
	}
	item := f.item("item-unallowlisted")
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item state to be PARKED, got %v", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT {
		t.Fatalf("expected PARKED_REASON_INVALID_INPUT, got %v", item.GetParkedReason())
	}
	pilot, _ := f.pilot()
	if pilot.GetSlot() != nil {
		t.Fatalf("expected slot to remain empty, got %+v", pilot.GetSlot())
	}
	if len(f.jobs.All()) != 0 {
		t.Fatalf("expected 0 jobs created, got %d", len(f.jobs.All()))
	}
}

func TestClaimRejectsMismatchedPinWithoutCreatingJob(t *testing.T) {
	f := newFixture(t)
	f.admit("item-mismatched-pin", func(item *factoryv1.Item) {
		item.BaseSha = "1111111111111111111111111111111111111111"
	})

	claim := f.claim()

	if claim == nil || !claim.Parked {
		t.Fatalf("expected claim to park mismatched pin, got %+v", claim)
	}
	item := f.item("item-mismatched-pin")
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item state to be PARKED, got %v", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT {
		t.Fatalf("expected PARKED_REASON_INVALID_INPUT, got %v", item.GetParkedReason())
	}
	if len(f.jobs.All()) != 0 {
		t.Fatalf("expected 0 jobs created, got %d", len(f.jobs.All()))
	}
}

func TestClaimRejectsInvalidPolicyConfigWithoutCreatingJob(t *testing.T) {
	f := newFixture(t)
	f.cfg.TargetAllowlist[repository] = runner.TargetRepoPolicy{
		Repository:   repository,
		PinnedCommit: baseSHA,
	}
	f.admit("item-invalid-policy")

	claim := f.claim()

	if claim == nil || !claim.Parked {
		t.Fatalf("expected claim to park invalid policy configuration, got %+v", claim)
	}
	item := f.item("item-invalid-policy")
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item state to be PARKED, got %v", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT {
		t.Fatalf("expected PARKED_REASON_INVALID_INPUT, got %v", item.GetParkedReason())
	}
	if len(f.jobs.All()) != 0 {
		t.Fatalf("expected 0 jobs created, got %d", len(f.jobs.All()))
	}
}

type fakeTargetEvidence struct {
	isAncestor bool
	configHash string
}

func (f fakeTargetEvidence) CheckAncestry(_ context.Context, _, _, _ string) (bool, error) {
	return f.isAncestor, nil
}

func (f fakeTargetEvidence) GetConfigHash(_ context.Context, _, _ string) (string, error) {
	return f.configHash, nil
}

func TestClaimRejectsOrphanHistoryWithoutCreatingJob(t *testing.T) {
	f := newFixture(t)
	descendant := "2222222222222222222222222222222222222222"
	cfgSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f.c.Config.TargetAllowlist[repository] = runner.TargetRepoPolicy{
		Repository:      repository,
		PinnedCommit:    baseSHA,
		ConfigSHA256:    cfgSHA,
		AllowDescendant: true,
		DeclaredGates: []runner.GateDefinition{
			{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
		},
	}
	f.c.Config.TargetEvidence = fakeTargetEvidence{isAncestor: false, configHash: cfgSHA}
	f.admit("item-orphan-history", func(item *factoryv1.Item) {
		item.BaseSha = descendant
	})

	claim := f.claim()

	if claim == nil || !claim.Parked {
		t.Fatalf("expected claim to park orphan history, got %+v", claim)
	}
	if !strings.Contains(claim.Reason, "orphan-history") {
		t.Fatalf("expected reason to contain 'orphan-history', got %q", claim.Reason)
	}
	item := f.item("item-orphan-history")
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item state to be PARKED, got %v", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT {
		t.Fatalf("expected PARKED_REASON_INVALID_INPUT, got %v", item.GetParkedReason())
	}
	if len(f.jobs.All()) != 0 {
		t.Fatalf("expected 0 jobs created, got %d", len(f.jobs.All()))
	}
}

func TestClaimRejectsChangedConfigWithoutCreatingJob(t *testing.T) {
	f := newFixture(t)
	descendant := "2222222222222222222222222222222222222222"
	cfgSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f.c.Config.TargetAllowlist[repository] = runner.TargetRepoPolicy{
		Repository:      repository,
		PinnedCommit:    baseSHA,
		ConfigSHA256:    cfgSHA,
		AllowDescendant: true,
		DeclaredGates: []runner.GateDefinition{
			{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
		},
	}
	f.c.Config.TargetEvidence = fakeTargetEvidence{isAncestor: true, configHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	f.admit("item-changed-config", func(item *factoryv1.Item) {
		item.BaseSha = descendant
	})

	claim := f.claim()

	if claim == nil || !claim.Parked {
		t.Fatalf("expected claim to park changed config, got %+v", claim)
	}
	if !strings.Contains(claim.Reason, "changed-config") {
		t.Fatalf("expected reason to contain 'changed-config', got %q", claim.Reason)
	}
	item := f.item("item-changed-config")
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item state to be PARKED, got %v", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT {
		t.Fatalf("expected PARKED_REASON_INVALID_INPUT, got %v", item.GetParkedReason())
	}
	if len(f.jobs.All()) != 0 {
		t.Fatalf("expected 0 jobs created, got %d", len(f.jobs.All()))
	}
}

func TestClaimAdmitsValidDescendantWithEvidence(t *testing.T) {
	f := newFixture(t)
	descendant := "2222222222222222222222222222222222222222"
	cfgSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f.c.Config.TargetAllowlist[repository] = runner.TargetRepoPolicy{
		Repository:      repository,
		PinnedCommit:    baseSHA,
		ConfigSHA256:    cfgSHA,
		AllowDescendant: true,
		DeclaredGates: []runner.GateDefinition{
			{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
		},
	}
	f.c.Config.TargetEvidence = fakeTargetEvidence{isAncestor: true, configHash: cfgSHA}
	f.bundler.Bundles[credentials.BundleKey(repository, descendant)] = []byte("bundle-descendant")
	f.admit("item-valid-descendant", func(item *factoryv1.Item) {
		item.BaseSha = descendant
	})

	claim := f.claim()

	if claim == nil || claim.Parked {
		t.Fatalf("expected claim to succeed without parking, got %+v", claim)
	}
	item := f.item("item-valid-descendant")
	if item.GetState() != factoryv1.Item_STATE_RUNNING {
		t.Fatalf("expected item state to be RUNNING, got %v", item.GetState())
	}
	if len(f.jobs.All()) != 1 {
		t.Fatalf("expected 1 job created, got %d", len(f.jobs.All()))
	}
}

func TestClaimPicked_AdmittedDescendantWithEvidence(t *testing.T) {
	TestClaimAdmitsValidDescendantWithEvidence(t)
}

func TestClaimPicked_RejectsDescendantOrphanHistory(t *testing.T) {
	TestClaimRejectsOrphanHistoryWithoutCreatingJob(t)
}

func TestClaimPicked_RejectsDescendantChangedConfig(t *testing.T) {
	TestClaimRejectsChangedConfigWithoutCreatingJob(t)
}

func TestClaimModelBackedItemMintsAKey(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a", withRequester("user:someone"))
	// Act
	f.claim()
	// Assert
	data, _, _ := f.state.Get(context.Background(), controller.JobRequestName("items/item-a", 1))
	req := &factoryv1.JobRequest{}
	_ = proto.Unmarshal(data, req)
	if req.GetModelRoute() != controller.ModelRouteOpenRouter || req.GetModelKey().GetSecret() != parentKey {
		t.Fatalf("request %+v", req)
	}
	if live := f.keys.Live(); len(live) != 1 {
		t.Fatalf("live keys %v", live)
	}
	if req.GetReservedMicros() != perAttempt {
		t.Fatalf("a model-backed attempt reserves the per-attempt limit, got %d", req.GetReservedMicros())
	}
	minted, _ := f.keys.Key("child-1")
	if minted.CreditMicros != 3_000_000 || minted.TTL != 100*time.Minute {
		t.Fatalf("minted %+v", minted)
	}
}

// Round-4 S2: a pass whose observe settles an attempt claims nothing, so
// the publisher's pass acts on the settled item (e.g. parks it PR_CLOSED)
// before the next claim; the following pass claims again.
func TestPassClaimsNothingInThePassThatSettlesAnAttempt(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	ctx := context.Background()
	_, first, firstErr := f.c.Pass(ctx, "")
	f.jobs.SetState("item-a-1", batch.StateFailed, "crash")

	// Act
	settled, none, settleErr := f.c.Pass(ctx, "items/item-a")
	idle, next, nextErr := f.c.Pass(ctx, "items/item-a")

	// Assert
	switch {
	case firstErr != nil || first == nil || first.Epoch != 1:
		t.Fatalf("first pass: claim %+v err %v", first, firstErr)
	case settleErr != nil || settled == nil || settled.State != factoryv1.Item_STATE_ADMITTED || none != nil:
		t.Fatalf("settling pass: observation %+v claim %+v err %v", settled, none, settleErr)
	case nextErr != nil || idle != nil || next == nil || next.Epoch != 2:
		t.Fatalf("next pass: observation %+v claim %+v err %v", idle, next, nextErr)
	}
}

func TestF01WorkerKilledBeforeArtifact(t *testing.T) {
	// Arrange: F01 and F11 (the job fails, no artifact).
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	f.jobs.SetState("item-a-1", batch.StateRunning, "")
	f.clock.advance(20 * time.Minute)
	f.jobs.SetState("item-a-1", batch.StateFailed, "oom")
	// Act
	obs := f.observe("item-a")
	// Assert
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_INFRA_FAILURE || obs.Reason != "job-failed: oom" {
		t.Fatalf("observation %+v", obs)
	}
	item := f.item("item-a")
	attempt := item.GetAttempts()[0]
	switch {
	case item.GetState() != factoryv1.Item_STATE_ADMITTED:
		t.Fatalf("state %v, want ADMITTED (one infra failure under the cap)", item.GetState())
	case attempt.GetSettledMicros() <= 0 || attempt.GetSettledMicros() > attempt.GetReservedMicros():
		t.Fatalf("settled %d reserved %d", attempt.GetSettledMicros(), attempt.GetReservedMicros())
	case attempt.GetMetrics().GetComputeCostMicros() != attempt.GetSettledMicros():
		t.Fatalf("metrics %+v", attempt.GetMetrics())
	case attempt.GetEndTime() == nil:
		t.Fatalf("end time missing")
	}
	pilot, _ := f.pilot()
	if pilot.GetSlot() != nil || pilot.GetSettledMicros() != attempt.GetSettledMicros() {
		t.Fatalf("pilot %+v", pilot)
	}
	if !obs.JobDeleted || len(f.jobs.All()) != 0 {
		t.Fatalf("job not deleted after terminal observation: %v", f.jobs.All())
	}
	names, _ := f.artifacts.List(context.Background(), credentials.AttemptPrefix("item-a", 1))
	if len(names) != 0 {
		t.Fatalf("credentials left behind: %v", names)
	}
	f.assertGlobals()
}

func TestInfraCapParksTheItem(t *testing.T) {
	// Arrange: two infra failures reach the cap (D10).
	f := newFixture(t)
	f.admit("item-a")
	for epoch := int64(1); epoch <= 2; epoch++ {
		f.claim()
		f.jobs.SetState(fmt.Sprintf("item-a-%d", epoch), batch.StateFailed, "crash")
		// Act
		f.observe("item-a")
	}
	// Assert
	item := f.item("item-a")
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP {
		t.Fatalf("item %v %v", item.GetState(), item.GetParkedReason())
	}
	if c := f.claim(); c != nil {
		t.Fatalf("parked item claimed: %+v", c)
	}
	f.assertGlobals()
}

func TestF03TwoClaimsRace(t *testing.T) {
	// Arrange: a second pass claims between the first pass's read of
	// PilotState and its CAS.
	f := newFixture(t)
	f.admit("item-a")
	second := f.controller()
	var secondClaim *controller.Claim
	var once sync.Once
	f.state.beforePut = func(name string) {
		if name == controller.PilotStateName {
			once.Do(func() {
				f.state.beforePut = nil
				c, err := second.Claim(context.Background())
				if err != nil {
					t.Errorf("second claim: %v", err)
				}
				secondClaim = c
			})
		}
	}
	// Act
	first := f.claim()
	// Assert
	if first != nil || secondClaim == nil || secondClaim.Epoch != 1 {
		t.Fatalf("first %+v second %+v: exactly one claim must win", first, secondClaim)
	}
	item := f.item("item-a")
	if item.GetEpoch() != 1 || len(item.GetAttempts()) != 1 || len(f.jobs.All()) != 1 {
		t.Fatalf("epoch %d attempts %d jobs %v", item.GetEpoch(), len(item.GetAttempts()), f.jobs.All())
	}
	f.assertGlobals()
}

func TestF06CreateTimesOutThenAdopt(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	f.jobs.CreateTimesOut = true
	// Act
	claim := f.claim()
	// Assert
	if claim == nil || !claim.Adopted {
		t.Fatalf("claim %+v, want the job adopted by GET", claim)
	}
	if all := f.jobs.All(); len(all) != 1 || all[0] != "item-a-1" {
		t.Fatalf("jobs %v, want exactly one", all)
	}
	if f.item("item-a").GetState() != factoryv1.Item_STATE_RUNNING {
		t.Fatal("item not RUNNING")
	}
	f.assertGlobals()
}

// leftJob creates the job a crashed pass left for item-a at epoch, with
// the request digest digest.
func (f *fixture) leftJob(epoch int64, digest string) {
	f.t.Helper()
	spec := batch.JobSpec{
		JobID: fmt.Sprintf("item-a-%d", epoch), Item: "item-a", Epoch: epoch, Kind: factoryv1.Attempt_KIND_WORK,
		MachineType: "e2-standard-4", BootDiskGB: 50, RunBound: time.Hour, Image: workerImage + "@" + workerDigest,
		Env: map[string]string{batch.EnvRequestURL: "u", batch.EnvRequestSHA256: digest, batch.EnvCredentialsURL: "c"},
	}
	if _, err := f.jobs.Create(context.Background(), spec); err != nil {
		f.t.Fatal(err)
	}
}

// F06 and Should-fix 1: a pass took the slot, recorded the request and
// created the job, then died before recording the claim. The slot is left
// alone while that pass could still be running (Should-fix 3); after the
// pass timeout the epoch is retired (job cancelled and deleted) and the
// next claim renders a new epoch instead of adopting the old job, which
// Batch may still be deleting.
func TestF06JobLeftByACrashedPassIsRetiredNotAdopted(t *testing.T) {
	// Arrange
	f := newFixture(t)
	item := f.admit("item-a")
	req, err := f.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, fixtureReservation)
	if err != nil {
		t.Fatal(err)
	}
	f.write(controller.JobRequestName(item.GetName(), 1), req)
	pilot, gen := f.pilot()
	pilot.Slot = &factoryv1.PilotState_Slot{Item: item.GetName(), Epoch: 1, TakeTime: timestamppb.New(f.clock.Now())}
	pilot.ReservedMicros = fixtureReservation
	f.put(controller.PilotStateName, pilot, gen)
	f.leftJob(1, "d")

	// Act: one pass inside the pass timeout, one after it.
	early := f.observe("item-a")
	blocked := f.claim()
	live := f.jobs.Live()
	f.clock.advance(controller.DefaultPassTimeout)
	late := f.observe("item-a")
	claim := f.claim()

	// Assert
	switch {
	case early != nil || blocked != nil || len(live) != 1:
		t.Fatalf("inside the pass timeout: obs %+v claim %+v live %v", early, blocked, live)
	case late != nil:
		t.Fatalf("retire observation %+v", late)
	case claim == nil || claim.Epoch != 2 || claim.Adopted:
		t.Fatalf("claim %+v, want a fresh epoch 2", claim)
	}
	if all := f.jobs.All(); len(all) != 1 || all[0] != "item-a-2" {
		t.Fatalf("jobs %v, want only the new epoch's", all)
	}
	f.assertGlobals()
}

// Should-fix 1: a Create that finds a job under the attempt's ID adopts it
// only when it is this claim's own live submission; a job with another
// request digest, or one already terminal (Batch's DELETION_IN_PROGRESS is
// terminal), is refused and the epoch retired.
func TestCreateAdoptsOnlyThisClaimsLiveJob(t *testing.T) {
	cases := map[string]func(f *fixture){
		"other request digest": func(f *fixture) { f.leftJob(1, "other") },
		"deleting job": func(f *fixture) {
			f.leftJob(1, "other")
			f.jobs.SetState("item-a-1", batch.StateDeleting, "")
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.admit("item-a")
			arrange(f)

			// Act
			claim, err := f.c.Claim(context.Background())

			// Assert
			pilot, _ := f.pilot()
			switch {
			case err == nil || claim != nil:
				t.Fatalf("claim %+v err %v, want a refused adoption", claim, err)
			case pilot.GetSlot() != nil || pilot.GetReservedMicros() != 0:
				t.Fatalf("pilot %+v after the refused adoption", pilot)
			case f.item("item-a").GetState() != factoryv1.Item_STATE_ADMITTED:
				t.Fatalf("item %+v moved", f.item("item-a"))
			}
			if next := f.claim(); next == nil || next.Epoch != 2 || next.Adopted {
				t.Fatalf("next claim %+v, want epoch 2", next)
			}
		})
	}
}

func TestF23ArtifactWhileRunningKeepsTheItemRunning(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	f.jobs.SetState("item-a-1", batch.StateRunning, "")
	f.manifest("item-a", 1, controller.ManifestOutcomeSucceeded, "", "")
	f.clock.advance(10 * time.Minute)
	// Act
	obs := f.observe("item-a")
	// Assert
	if obs != nil || f.item("item-a").GetState() != factoryv1.Item_STATE_RUNNING {
		t.Fatalf("item left RUNNING before the terminal observation (I7): %+v", obs)
	}
	pilot, _ := f.pilot()
	if pilot.GetSlot() == nil {
		t.Fatal("slot released while the job runs")
	}
	// Then the job ends: normal publication path.
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")
	obs = f.observe("item-a")
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_SUCCEEDED || obs.State != factoryv1.Item_STATE_AWAITING_PUBLISH {
		t.Fatalf("observation %+v", obs)
	}
	f.assertGlobals()
}

func TestF07FrozenWorkerPastTheRunBound(t *testing.T) {
	// Arrange: the worker freezes; the controller's cancel does not settle.
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	f.jobs.SetState("item-a-1", batch.StateRunning, "")
	f.jobs.CancelSettles = false
	f.clock.advance(61 * time.Minute)
	// Act
	_, err := f.c.Observe(context.Background(), "items/item-a")
	// Assert: stuck; the item stays RUNNING, the slot held; no epoch 2.
	if !errors.Is(err, controller.ErrStuckJob) {
		t.Fatalf("err = %v, want ErrStuckJob", err)
	}
	if f.item("item-a").GetState() != factoryv1.Item_STATE_RUNNING {
		t.Fatal("item left RUNNING while the job is live (I7)")
	}
	if c := f.claim(); c != nil {
		t.Fatalf("epoch 2 claimed while epoch 1 is live: %+v", c)
	}
	if f.clock.Now().Sub(start) < 61*time.Minute+f.cfg.CancelWait {
		t.Fatal("cancel-and-wait did not wait the bound")
	}
	// The cancel lands on the next pass: TIMEOUT, back to ADMITTED.
	f.jobs.CancelSettles = true
	obs := f.observe("item-a")
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_TIMEOUT || obs.State != factoryv1.Item_STATE_ADMITTED {
		t.Fatalf("observation %+v", obs)
	}
	// Epoch 2 is claimed; a late epoch-1 manifest is refused (A2).
	if c := f.claim(); c == nil || c.Epoch != 2 {
		t.Fatalf("claim %+v", c)
	}
	f.manifest("item-a", 1, controller.ManifestOutcomeSucceeded, "late", "")
	f.jobs.SetState("item-a-2", batch.StateSucceeded, "")
	obs = f.observe("item-a")
	if obs == nil || obs.Epoch != 2 || obs.Outcome != factoryv1.Attempt_OUTCOME_INFRA_FAILURE || obs.Reason != "no-artifact" {
		t.Fatalf("late epoch-1 artifact must not count for epoch 2: %+v", obs)
	}
	f.assertGlobals()
}

func TestF10QueueBoundExceeded(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	f.clock.advance(31 * time.Minute)
	// Act
	obs := f.observe("item-a")
	// Assert
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_TIMEOUT || obs.Reason != "timeout: queue-bound" {
		t.Fatalf("observation %+v", obs)
	}
	attempt := f.item("item-a").GetAttempts()[0]
	if attempt.GetSettledMicros() != 0 {
		t.Fatalf("a job that never ran settled %d", attempt.GetSettledMicros())
	}
	f.assertGlobals()
}

func TestF10RunBoundExceededWhenBatchKilledTheJob(t *testing.T) {
	// Arrange: Batch's own maxRunDuration ended the job before the pass.
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	f.jobs.SetState("item-a-1", batch.StateRunning, "")
	f.clock.advance(time.Hour)
	f.jobs.SetState("item-a-1", batch.StateFailed, "max run duration exceeded")
	// Act
	obs := f.observe("item-a")
	// Assert
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_TIMEOUT || obs.Reason != "timeout: run-bound" {
		t.Fatalf("observation %+v", obs)
	}
	attempt := f.item("item-a").GetAttempts()[0]
	if attempt.GetSettledMicros() != f.cfg.ComputeHourlyMicros {
		t.Fatalf("settled %d, want one hour of compute", attempt.GetSettledMicros())
	}
	f.assertGlobals()
}

func TestF09QuotaDenied(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	f.jobs.CreateErr = batch.ErrQuota
	// Act / Assert: three denials reach the quota cap; no job ever exists.
	for epoch := int64(1); epoch <= 3; epoch++ {
		claim := f.claim()
		item := f.item("item-a")
		attempt := item.GetAttempts()[epoch-1]
		switch {
		case claim == nil || claim.Epoch != epoch:
			t.Fatalf("claim %+v", claim)
		case attempt.GetOutcome() != factoryv1.Attempt_OUTCOME_QUOTA || attempt.GetSettledMicros() != 0:
			t.Fatalf("attempt %+v", attempt)
		case item.GetEpoch() != epoch:
			t.Fatalf("epoch %d", item.GetEpoch())
		case epoch < 3 && (item.GetState() != factoryv1.Item_STATE_ADMITTED || claim.Parked):
			t.Fatalf("state %v after %d denials", item.GetState(), epoch)
		case epoch == 3 && (item.GetState() != factoryv1.Item_STATE_PARKED || !claim.Parked):
			t.Fatalf("state %v after the cap", item.GetState())
		}
		pilot, _ := f.pilot()
		if pilot.GetSlot() != nil {
			t.Fatal("slot held after a quota denial")
		}
		if len(f.jobs.All()) != 0 {
			t.Fatalf("jobs %v", f.jobs.All())
		}
		names, _ := f.artifacts.List(context.Background(), credentials.AttemptPrefix("item-a", epoch))
		if len(names) != 0 {
			t.Fatalf("credentials left after a quota denial: %v", names)
		}
		f.assertGlobals()
	}
}

func TestF14BudgetExhausted(t *testing.T) {
	// Arrange: the item can fund exactly one reservation.
	f := newFixture(t)
	f.admit("item-a", withTotal(fixtureReservation))
	f.claim()
	f.jobs.SetState("item-a-1", batch.StateFailed, "crash")
	f.observe("item-a")
	// Act
	claim := f.claim()
	// Assert
	item := f.item("item-a")
	if claim == nil || !claim.Parked || item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_BUDGET {
		t.Fatalf("claim %+v item %v %v", claim, item.GetState(), item.GetParkedReason())
	}
	if len(f.jobs.All()) != 0 || len(item.GetAttempts()) != 1 {
		t.Fatalf("a parked item got a job: %v", f.jobs.All())
	}
	// A crash loop of passes changes nothing.
	for range 3 {
		if c := f.claim(); c != nil {
			t.Fatalf("claim on a parked item: %+v", c)
		}
	}
	f.assertGlobals()
}

func TestPilotBudgetBindsToo(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.cfg.PilotTotalMicros = fixtureReservation - 1
	f.c = f.controller()
	f.admit("item-a")
	// Act
	claim := f.claim()
	// Assert
	if claim == nil || !claim.Parked || f.item("item-a").GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_BUDGET {
		t.Fatalf("claim %+v", claim)
	}
}

func TestF17TwoAdmittedItemsOneClaim(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	f.admit("item-b")
	// Act
	first := f.claim()
	second := f.claim() // F38: the duplicate pass finds the slot held
	// Assert
	if first == nil || first.Item != "items/item-a" || second != nil {
		t.Fatalf("first %+v second %+v", first, second)
	}
	if f.item("item-b").GetState() != factoryv1.Item_STATE_ADMITTED || f.item("item-b").GetEpoch() != 0 {
		t.Fatal("item-b changed")
	}
	f.assertGlobals()
}

func TestClaimPrefersTheActiveItem(t *testing.T) {
	// Arrange: item-b is the active item though item-a sorts first.
	f := newFixture(t)
	f.admit("item-b")
	f.admit("item-a")
	// Act
	claim := f.claim()
	// Assert
	if claim == nil || claim.Item != "items/item-b" {
		t.Fatalf("claim %+v", claim)
	}
}

func TestF22NonFactoryOwnersAreNotClaimable(t *testing.T) {
	for _, owner := range []factoryv1.Item_Owner{factoryv1.Item_OWNER_DRAINING, factoryv1.Item_OWNER_OPERATOR} {
		t.Run(owner.String(), func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.admit("item-a", withOwner(owner))
			// Act
			claim := f.claim()
			// Assert
			if claim != nil || len(f.jobs.All()) != 0 {
				t.Fatalf("claim %+v jobs %v (I8)", claim, f.jobs.All())
			}
		})
	}
}

func TestF36NoItemRecordNoJob(t *testing.T) {
	// Arrange: PilotState names an item that has no record.
	f := newFixture(t)
	f.write(controller.PilotStateName, &factoryv1.PilotState{ActiveItem: "items/ghost"})
	// Act
	claim := f.claim()
	obs := f.observe("ghost")
	// Assert
	if claim != nil || obs != nil || len(f.jobs.All()) != 0 {
		t.Fatalf("claim %+v obs %+v jobs %v", claim, obs, f.jobs.All())
	}
}

func TestClaimDoesNotRunUnactivatedAdmission(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	f.write(controller.PilotStateName, &factoryv1.PilotState{})
	if err := f.state.Delete(context.Background(), "decisions/item-a", 0); err != nil {
		t.Fatal(err)
	}

	// Act
	claim, err := f.c.Claim(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if claim != nil {
		t.Fatalf("claimed an unactivated admission: %+v", claim)
	}
}

func TestClaimDoesNotRunActivatedAdmissionWithoutDecision(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	if err := f.state.Delete(context.Background(), "decisions/item-a", 0); err != nil {
		t.Fatal(err)
	}

	// Act
	claim, err := f.c.Claim(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if claim != nil {
		t.Fatalf("claimed before the admission decision: %+v", claim)
	}
}

func TestNonClaimableStatesAreSkipped(t *testing.T) {
	// Arrange / Act / Assert
	for _, state := range protocol.States() {
		if state == factoryv1.Item_STATE_ADMITTED || state == factoryv1.Item_STATE_REMEDIATING || state == factoryv1.Item_STATE_REVIEWING {
			continue
		}
		f := newFixture(t)
		f.admit("item-a", withState(state))
		if c := f.claim(); c != nil {
			t.Fatalf("%v claimed: %+v", state, c)
		}
	}
}

func TestReviewClaimAndReceiptHandoff(t *testing.T) {
	// Arrange: a published head with a completed intent; REVIEWING.
	f := newFixture(t)
	f.admit("item-a", withState(factoryv1.Item_STATE_REVIEWING))
	f.write("items/item-a/intents/1", &factoryv1.PublishIntent{Epoch: 1, NewSha: headSHA, State: factoryv1.PublishIntent_STATE_COMPLETED})
	f.write("items/item-a/intents/0", &factoryv1.PublishIntent{Epoch: 0, NewSha: "stale", State: factoryv1.PublishIntent_STATE_SUPERSEDED})
	// Act
	claim := f.claim()
	// Assert
	item := f.item("item-a")
	if claim == nil || claim.Kind != factoryv1.Attempt_KIND_REVIEW || item.GetState() != factoryv1.Item_STATE_REVIEW_RUNNING {
		t.Fatalf("claim %+v state %v", claim, item.GetState())
	}
	if item.GetAttempts()[0].GetParentSha() != headSHA {
		t.Fatalf("review parent %q, want the published head", item.GetAttempts()[0].GetParentSha())
	}
	data, _, _ := f.state.Get(context.Background(), controller.JobRequestName("items/item-a", 1))
	req := &factoryv1.JobRequest{}
	_ = proto.Unmarshal(data, req)
	if req.GetRubric().GetSha256() != rubricSHA || req.GetParentSha() != headSHA {
		t.Fatalf("review request %+v", req)
	}
	// A review manifest: outcome SUCCEEDED, the item stays REVIEW_RUNNING
	// for the receipt step, the slot is released.
	f.manifest("item-a", 1, controller.ManifestOutcomeSucceeded, "", "")
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")
	obs := f.observe("item-a")
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_SUCCEEDED || obs.State != factoryv1.Item_STATE_REVIEW_RUNNING {
		t.Fatalf("observation %+v", obs)
	}
	pilot, _ := f.pilot()
	if pilot.GetSlot() != nil {
		t.Fatal("slot held after the review job ended")
	}
	// A second observe of the same item has nothing live and is a no-op.
	if again := f.observe("item-a"); again != nil {
		t.Fatalf("second observe %+v", again)
	}
	f.assertGlobals()
}

func TestReviewFailureReturnsToReviewing(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a", withState(factoryv1.Item_STATE_REVIEWING))
	f.claim()
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")
	// Act: succeeded without a manifest.
	obs := f.observe("item-a")
	// Assert
	if obs == nil || obs.Reason != "no-manifest" || obs.State != factoryv1.Item_STATE_REVIEWING {
		t.Fatalf("observation %+v", obs)
	}
}

func TestRemediationClaimCountsARound(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a", withState(factoryv1.Item_STATE_REMEDIATING))
	// Act
	claim := f.claim()
	// Assert
	item := f.item("item-a")
	if claim == nil || claim.Kind != factoryv1.Attempt_KIND_WORK || item.GetState() != factoryv1.Item_STATE_RUNNING || item.GetRemediationRounds() != 1 {
		t.Fatalf("claim %+v item %v rounds %d", claim, item.GetState(), item.GetRemediationRounds())
	}
}

func TestObserveClassification(t *testing.T) {
	// Arrange: the manifest and terminal-state table.
	metrics := `{"cloneDuration":"5s","modelCostMicros":"1000","peakMemoryBytes":"42"}`
	cases := []struct {
		name     string
		state    batch.State
		manifest string
		reason   string
		outcome  factoryv1.Attempt_Outcome
		itemNext factoryv1.Item_State
	}{
		{"succeeded with artifact", batch.StateSucceeded, controller.ManifestOutcomeSucceeded, "", factoryv1.Attempt_OUTCOME_SUCCEEDED, factoryv1.Item_STATE_AWAITING_PUBLISH},
		{"semantic failure", batch.StateFailed, controller.ManifestOutcomeSemanticFailure, "semantic: tests failed", factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE, factoryv1.Item_STATE_ADMITTED},
		{"semantic failure exit 0", batch.StateSucceeded, controller.ManifestOutcomeSemanticFailure, "semantic: tests failed", factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE, factoryv1.Item_STATE_ADMITTED},
		{"cancelled elsewhere", batch.StateCancelled, "", "cancelled: by operator", factoryv1.Attempt_OUTCOME_CANCELLED, factoryv1.Item_STATE_ADMITTED},
		{"deleting", batch.StateDeleting, "", "job-deleting", factoryv1.Attempt_OUTCOME_INFRA_FAILURE, factoryv1.Item_STATE_ADMITTED},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.admit("item-a")
			f.claim()
			f.jobs.SetState("item-a-1", batch.StateRunning, "")
			f.clock.advance(6 * time.Minute)
			if c.manifest != "" {
				f.manifest("item-a", 1, c.manifest, "tests failed", metrics)
			}
			f.jobs.SetState("item-a-1", c.state, "by operator")
			// Act
			obs := f.observe("item-a")
			// Assert
			if obs == nil || obs.Outcome != c.outcome || obs.Reason != c.reason || obs.State != c.itemNext {
				t.Fatalf("observation %+v, want %v %q %v", obs, c.outcome, c.reason, c.itemNext)
			}
			attempt := f.item("item-a").GetAttempts()[0]
			m := attempt.GetMetrics()
			if m.GetQueueDuration().AsDuration() != 0 || m.GetComputeCostMicros() <= 0 {
				t.Fatalf("metrics %+v: queue time from the job, compute from the run time", m)
			}
			if c.manifest != "" && (m.GetCloneDuration().AsDuration() != 5*time.Second || m.GetPeakMemoryBytes() != 42) {
				t.Fatalf("manifest metrics not copied: %+v", m)
			}
			// B6: the worker-reported model cost is untrusted and ignored;
			// a fixture attempt spends nothing on a model.
			if m.GetModelCostMicros() != 0 || attempt.GetSettledMicros() != m.GetComputeCostMicros() {
				t.Fatalf("settled %d model %d, want compute only", attempt.GetSettledMicros(), m.GetModelCostMicros())
			}
			f.assertGlobals()
		})
	}
}

func TestObserveQueueTimeAndSettlementCap(t *testing.T) {
	// Arrange: a long run whose estimate exceeds the reservation.
	f := newFixture(t)
	f.cfg.ComputeHourlyMicros = perAttempt * 10
	f.c = f.controller()
	f.admit("item-a")
	f.claim()
	f.clock.advance(3 * time.Minute)
	f.jobs.SetState("item-a-1", batch.StateRunning, "")
	f.clock.advance(30 * time.Minute)
	f.manifest("item-a", 1, controller.ManifestOutcomeSucceeded, "", `{"metrics": "not an object"}`)
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")
	// Act
	f.observe("item-a")
	// Assert
	attempt := f.item("item-a").GetAttempts()[0]
	if attempt.GetSettledMicros() != perAttempt {
		t.Fatalf("settled %d, want capped at the reservation %d (I4)", attempt.GetSettledMicros(), perAttempt)
	}
	if attempt.GetMetrics().GetQueueDuration().AsDuration() != 3*time.Minute {
		t.Fatalf("queue time %v", attempt.GetMetrics().GetQueueDuration().AsDuration())
	}
	f.assertGlobals()
}

func TestObserveIgnoresAForeignManifestAndMissingJob(t *testing.T) {
	// Arrange: a manifest that is not JSON, then a job that vanished.
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	if _, err := f.artifacts.Put(context.Background(), credentials.ManifestObject("item-a", 1), []byte("nope"), 0); err != nil {
		t.Fatal(err)
	}
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")
	if err := f.jobs.Delete(context.Background(), "item-a-1"); err != nil {
		t.Fatal(err)
	}
	// Act
	obs := f.observe("item-a")
	// Assert
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_INFRA_FAILURE || obs.Reason != "job-missing" || obs.JobDeleted {
		t.Fatalf("observation %+v", obs)
	}
	f.assertGlobals()
}

func TestObserveDeletesOnlyAJobWithMatchingLabels(t *testing.T) {
	// Arrange: a job whose labels name another epoch (I6).
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	if err := f.jobs.Delete(context.Background(), "item-a-1"); !errors.Is(err, batch.ErrNotTerminal) {
		t.Fatal(err)
	}
	f.jobs.SetState("item-a-1", batch.StateFailed, "crash")
	if err := f.jobs.Delete(context.Background(), "item-a-1"); err != nil {
		t.Fatal(err)
	}
	spec := batch.JobSpec{
		JobID: "item-a-1", Item: "item-a", Epoch: 9, Kind: factoryv1.Attempt_KIND_WORK,
		MachineType: "e2-standard-4", BootDiskGB: 50, RunBound: time.Hour, Image: workerImage + "@" + workerDigest,
		Env: map[string]string{batch.EnvRequestURL: "u", batch.EnvRequestSHA256: "d", batch.EnvCredentialsURL: "c"},
	}
	if _, err := f.jobs.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	f.jobs.SetState("item-a-1", batch.StateFailed, "crash")
	// Act
	obs := f.observe("item-a")
	// Assert
	if obs == nil || obs.JobDeleted || len(f.jobs.All()) != 1 {
		t.Fatalf("a job with foreign labels was deleted: %+v %v", obs, f.jobs.All())
	}
}

func TestObserveReconcilesAnOrphanedSlot(t *testing.T) {
	// Arrange: the outcome was recorded but the pass died before the slot
	// release.
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	item := f.item("item-a")
	item.State = factoryv1.Item_STATE_ADMITTED
	item.Attempts[0].Outcome = factoryv1.Attempt_OUTCOME_INFRA_FAILURE
	f.write(item.GetName(), item)
	// Act
	obs := f.observe("item-a")
	// Assert
	pilot, _ := f.pilot()
	if obs != nil || pilot.GetSlot() != nil {
		t.Fatalf("obs %+v slot %+v", obs, pilot.GetSlot())
	}
	if again := f.observe("item-a"); again != nil {
		t.Fatalf("second reconcile %+v", again)
	}
}

func TestClaimFailureAfterSlotTakenReleasesEverything(t *testing.T) {
	// Arrange: the bundler fails after the slot CAS.
	f := newFixture(t)
	f.admit("item-a")
	f.bundler.Err = errBoom
	// Act
	_, err := f.c.Claim(context.Background())
	// Assert
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v", err)
	}
	pilot, _ := f.pilot()
	item := f.item("item-a")
	switch {
	case pilot.GetSlot() != nil || pilot.GetReservedMicros() != 0:
		t.Fatalf("pilot %+v after a failed claim", pilot)
	case item.GetState() != factoryv1.Item_STATE_ADMITTED || item.GetEpoch() != 0 || len(item.GetAttempts()) != 0:
		t.Fatalf("item %+v changed", item)
	case len(f.jobs.All()) != 0:
		t.Fatalf("jobs %v", f.jobs.All())
	}
	// The next pass claims normally, at a new epoch: the failed one was
	// rendered and is never reused.
	f.bundler.Err = nil
	if c := f.claim(); c == nil || c.Epoch != 2 {
		t.Fatalf("claim after recovery %+v", c)
	}
	f.assertGlobals()
}

func TestClaimLostItemCASCancelsTheJob(t *testing.T) {
	// Arrange: the operator takes the item between the read and the
	// claim CAS.
	f := newFixture(t)
	f.admit("item-a")
	var once sync.Once
	f.state.beforePut = func(name string) {
		if name == "items/item-a" {
			once.Do(func() {
				item := f.item("item-a")
				item.Owner = factoryv1.Item_OWNER_OPERATOR
				f.write(item.GetName(), item)
			})
		}
	}
	// Act
	_, err := f.c.Claim(context.Background())
	// Assert
	if !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("err = %v", err)
	}
	pilot, _ := f.pilot()
	if pilot.GetSlot() != nil || pilot.GetReservedMicros() != 0 {
		t.Fatalf("pilot %+v", pilot)
	}
	// The job was cancelled, waited for until terminal, then deleted, so a
	// later claim at the same epoch cannot adopt it.
	if _, err := f.jobs.Get(context.Background(), "item-a-1"); !errors.Is(err, batch.ErrNotFound) {
		t.Fatalf("unrecorded job left behind: %v", err)
	}
	f.assertGlobals()
}

func TestClaimRenderRefusesACacheConfig(t *testing.T) {
	// Arrange: I11 / FR-021. The controller never sets `cache`; the
	// validator is the fence that refuses one if any caller ever did.
	f := newFixture(t)
	item := f.admit("item-a")
	req, err := f.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt)
	if err != nil {
		t.Fatal(err)
	}
	req.Cache = &factoryv1.CacheConfig{
		Mode:    factoryv1.CacheConfig_MODE_READ_ONLY,
		Backend: &factoryv1.CacheConfig_Buildbuddy{Buildbuddy: &factoryv1.BuildBuddyCache{Profile: "p", ApiKey: &factoryv1.SecretReference{Secret: parentKey}}},
	}
	// Act
	err = controller.ValidateRequest(req)
	// Assert
	if !errors.Is(err, controller.ErrCacheConfigured) {
		t.Fatalf("err = %v, want ErrCacheConfigured", err)
	}
	req.Cache = &factoryv1.CacheConfig{}
	if err := controller.ValidateRequest(req); !errors.Is(err, controller.ErrCacheConfigured) {
		t.Fatalf("empty cache: %v", err)
	}
}

func TestValidateRequestRejections(t *testing.T) {
	// Arrange
	f := newFixture(t)
	item := f.admit("item-a", withRequester("user:x"))
	mutations := map[string]func(*factoryv1.JobRequest){
		"no epoch":       func(r *factoryv1.JobRequest) { r.Epoch = 0 },
		"no kind":        func(r *factoryv1.JobRequest) { r.Kind = factoryv1.Attempt_KIND_UNSPECIFIED },
		"no parent":      func(r *factoryv1.JobRequest) { r.ParentSha = "" },
		"no spec":        func(r *factoryv1.JobRequest) { r.Spec = nil },
		"no rubric":      func(r *factoryv1.JobRequest) { r.Kind = factoryv1.Attempt_KIND_REVIEW; r.Rubric = nil },
		"bad route":      func(r *factoryv1.JobRequest) { r.ModelRoute = "other" },
		"no key":         func(r *factoryv1.JobRequest) { r.ModelKey = nil },
		"bad digest":     func(r *factoryv1.JobRequest) { r.ImageDigest = "latest" },
		"no reservation": func(r *factoryv1.JobRequest) { r.ReservedMicros = 0 },
		"review round 0": func(r *factoryv1.JobRequest) {
			r.Kind = factoryv1.Attempt_KIND_REVIEW
			r.Rubric = &factoryv1.PinnedFile{Sha256: rubricSHA}
		},
		"work round": func(r *factoryv1.JobRequest) { r.ReviewRound = 1 },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			req, err := f.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt)
			if err != nil {
				t.Fatal(err)
			}
			mutate(req)
			// Act
			err = controller.ValidateRequest(req)
			// Assert
			if !errors.Is(err, controller.ErrInvalidConfig) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	t.Run("render with a bad profile bound", func(t *testing.T) {
		g := newFixture(t)
		g.cfg.Profile.RunBound = "soon"
		g.c = g.controller()
		if _, err := g.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt); err == nil {
			t.Fatal("rendered with an unparsable bound")
		}
		g.cfg.Profile.QueueBound = "soon"
		g.c = g.controller()
		if _, err := g.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt); err == nil {
			t.Fatal("rendered with an unparsable bound")
		}
	})
}

func TestConfigAndDependencyValidation(t *testing.T) {
	// Arrange
	good := newFixture(t).cfg
	mutations := map[string]func(*controller.Config){
		"caps":    func(c *controller.Config) { c.InfraCap = 0 },
		"budget":  func(c *controller.Config) { c.PilotTotalMicros = 0 },
		"waits":   func(c *controller.Config) { c.CancelWait = 0 },
		"image":   func(c *controller.Config) { c.WorkerImageDigest = "latest" },
		"sa":      func(c *controller.Config) { c.WorkerServiceAccount = "" },
		"profile": func(c *controller.Config) { c.ProfileBytes = nil },
		"profile shape": func(c *controller.Config) {
			c.ProfileBytes = []byte(`{"name":"x"}`)
		},
		"rubric": func(c *controller.Config) { c.Rubric = nil },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			cfg := good
			mutate(&cfg)
			// Act / Assert
			if err := cfg.Validate(); !errors.Is(err, controller.ErrInvalidConfig) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	t.Run("dependencies", func(t *testing.T) {
		f := newFixture(t)
		for name, strip := range map[string]func(*controller.Controller){
			"store":    func(c *controller.Controller) { c.State = nil },
			"jobs":     func(c *controller.Controller) { c.Jobs = nil },
			"preparer": func(c *controller.Controller) { c.Preparer = nil },
			"clock":    func(c *controller.Controller) { c.Clock = nil },
		} {
			c := f.controller()
			strip(c)
			if _, err := c.Claim(context.Background()); !errors.Is(err, controller.ErrInvalidDeps) {
				t.Fatalf("%s: claim err = %v", name, err)
			}
			if _, err := c.Observe(context.Background(), "items/item-a"); !errors.Is(err, controller.ErrInvalidDeps) {
				t.Fatalf("%s: observe err = %v", name, err)
			}
		}
	})
}

func TestPrintRelease(t *testing.T) {
	// Arrange
	profileDigest := "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	env := map[string]string{"WORKER_IMAGE_DIGEST": workerDigest, "PROFILE_DIGEST": profileDigest}
	getenv := func(k credentials.Key) string { return env[k.String()] }
	// Act
	r, err := controller.PrintRelease(getenv)
	// Assert
	if err != nil || r.WorkerDigest != workerDigest || r.ProfileDigest != profileDigest {
		t.Fatalf("%+v %v", r, err)
	}
	if r.String() != "worker="+workerDigest+" profile="+profileDigest {
		t.Fatalf("String %q", r.String())
	}
	env["PROFILE_DIGEST"] = ""
	if _, err := controller.PrintRelease(getenv); !errors.Is(err, controller.ErrInvalidConfig) {
		t.Fatalf("missing digest: %v", err)
	}
}

func TestRealClockSleepHonoursContext(t *testing.T) {
	// Arrange
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	clock := controller.RealClock{}
	// Act
	err := clock.Sleep(ctx, time.Hour)
	// Assert
	if !errors.Is(err, context.Canceled) || clock.Now().IsZero() {
		t.Fatalf("sleep: %v", err)
	}
	if err := clock.Sleep(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

func TestStoreFailuresSurface(t *testing.T) {
	// Arrange: the item CAS fails with a transport error after the job
	// was created; the pass reports it and rolls back.
	f := newFixture(t)
	f.admit("item-a")
	f.state.putErr["items/item-a"] = errBoom
	// Act
	_, err := f.c.Claim(context.Background())
	// Assert
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v", err)
	}
	pilot, _ := f.pilot()
	if pilot.GetSlot() != nil {
		t.Fatal("slot held after a failed item write")
	}
	// A pilot-state write failure before the slot is taken surfaces too.
	g := newFixture(t)
	g.admit("item-a")
	g.state.putErr[controller.PilotStateName] = errBoom
	if _, err := g.c.Claim(context.Background()); !errors.Is(err, errBoom) {
		t.Fatalf("pilot write err = %v", err)
	}
}

// Property (A4, A5): any interleaving of claim passes, observe passes,
// job transitions, manifests and clock advances never produces two live
// jobs, never lets settled exceed reserved, keeps the pilot ledger equal
// to the attempts' sums whenever the slot is free, and holds the slot
// exactly when an item is in a slot state with a live attempt.
func TestInterleavingsKeepTheInvariants(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		f := newFixture(rt)
		ids := []string{"item-a", "item-b"}
		for _, id := range ids {
			f.admit(id)
		}
		second := f.controller()
		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		// Act
		for range steps {
			switch rapid.IntRange(0, 5).Draw(rt, "op") {
			case 0:
				if _, err := f.c.Claim(context.Background()); err != nil {
					rt.Fatalf("claim: %v", err)
				}
			case 1:
				if _, err := second.Claim(context.Background()); err != nil {
					rt.Fatalf("claim: %v", err)
				}
			case 2:
				id := rapid.SampledFrom(ids).Draw(rt, "observe")
				if _, err := f.c.Observe(context.Background(), "items/"+id); err != nil && !errors.Is(err, controller.ErrStuckJob) {
					rt.Fatalf("observe: %v", err)
				}
			case 3:
				for _, job := range f.jobs.Live() {
					state := rapid.SampledFrom([]batch.State{batch.StateRunning, batch.StateSucceeded, batch.StateFailed, batch.StateCancelled}).Draw(rt, "state")
					f.jobs.SetState(job, state, "scripted")
				}
			case 4:
				id := rapid.SampledFrom(ids).Draw(rt, "manifest")
				epoch := f.item(id).GetEpoch()
				if epoch > 0 {
					outcome := rapid.SampledFrom([]string{controller.ManifestOutcomeSucceeded, controller.ManifestOutcomeSemanticFailure}).Draw(rt, "outcome")
					f.manifest(id, epoch, outcome, "scripted", "")
				}
			case 5:
				f.clock.advance(time.Duration(rapid.IntRange(1, 90).Draw(rt, "minutes")) * time.Minute)
				f.jobs.CancelSettles = rapid.Bool().Draw(rt, "settles")
			}
			// Assert, after every step
			f.assertGlobals()
			pilot, _ := f.pilot()
			for _, id := range ids {
				item := f.item(id)
				live := len(item.GetAttempts()) > 0 && item.GetAttempts()[len(item.GetAttempts())-1].GetOutcome() == factoryv1.Attempt_OUTCOME_UNSPECIFIED
				holds := pilot.GetSlot().GetItem() == item.GetName()
				if live && !holds {
					rt.Fatalf("%s has a live attempt without the slot", id)
				}
				if protocol.HoldsSlot(item.GetState()) != live && item.GetState() != factoryv1.Item_STATE_REVIEW_RUNNING {
					rt.Fatalf("%s state %v with live=%v", id, item.GetState(), live)
				}
			}
		}
	})
}

// faultStore fails the N-th store call with errBoom; 0 never fails.
type faultStore struct {
	store.Store
	calls, failAt int
}

func (s *faultStore) tick() error {
	s.calls++
	if s.calls == s.failAt {
		return errBoom
	}
	return nil
}

func (s *faultStore) Get(ctx context.Context, name string) ([]byte, int64, error) {
	if err := s.tick(); err != nil {
		return nil, 0, err
	}
	return s.Store.Get(ctx, name)
}

func (s *faultStore) Put(ctx context.Context, name string, data []byte, gen int64) (int64, error) {
	if err := s.tick(); err != nil {
		return 0, err
	}
	return s.Store.Put(ctx, name, data, gen)
}

func (s *faultStore) Delete(ctx context.Context, name string, gen int64) error {
	if err := s.tick(); err != nil {
		return err
	}
	return s.Store.Delete(ctx, name, gen)
}

func (s *faultStore) List(ctx context.Context, prefix string) ([]string, error) {
	if err := s.tick(); err != nil {
		return nil, err
	}
	return s.Store.List(ctx, prefix)
}

// flow is one full attempt: claim, run, succeed with a manifest, observe.
// It returns the first error.
func (f *fixture) flow(id string) error {
	if _, err := f.c.Claim(context.Background()); err != nil {
		return err
	}
	for _, job := range f.jobs.Live() {
		f.jobs.SetState(job, batch.StateRunning, "")
	}
	f.clock.advance(5 * time.Minute)
	if epoch := f.item(id).GetEpoch(); epoch > 0 {
		f.manifest(id, epoch, controller.ManifestOutcomeSucceeded, "", "")
	}
	for _, job := range f.jobs.Live() {
		f.jobs.SetState(job, batch.StateSucceeded, "")
	}
	_, err := f.c.Observe(context.Background(), "items/"+id)
	return err
}

// recover drives passes without faults until nothing is live, bounded.
func (f *fixture) recover(id string) {
	f.t.Helper()
	for range 6 {
		if _, err := f.c.Observe(context.Background(), "items/"+id); err != nil {
			f.t.Fatalf("recovery observe: %v", err)
		}
		if _, err := f.c.Claim(context.Background()); err != nil {
			f.t.Fatalf("recovery claim: %v", err)
		}
		for _, job := range f.jobs.Live() {
			f.jobs.SetState(job, batch.StateFailed, "recovery")
		}
	}
	if _, err := f.c.Observe(context.Background(), "items/"+id); err != nil {
		f.t.Fatalf("recovery observe: %v", err)
	}
}

// Every store call of a claim and an observe pass can fail. After each
// failure the durable invariants hold (A4, A5, A6; no live attempt without
// the slot), and fault-free passes recover to a settled item with a free
// slot. Both the state bucket and the artifacts bucket are swept.
func TestStoreFaultSweep(t *testing.T) {
	for _, bucket := range []string{"state", "artifacts"} {
		for failAt := 1; failAt <= 40; failAt++ {
			t.Run(fmt.Sprintf("%s-%d", bucket, failAt), func(t *testing.T) {
				// Arrange
				f := newFixture(t)
				f.admit("item-a")
				var fs *faultStore
				if bucket == "state" {
					fs = &faultStore{Store: f.state, failAt: failAt}
					f.c.State = fs
				} else {
					fs = &faultStore{Store: f.artifacts, failAt: failAt}
					f.c.Artifacts = fs
					f.c.Preparer.Artifacts = fs
				}
				// Act
				err := f.flow("item-a")
				// Assert
				if fs.calls < failAt {
					t.Skip("fewer store calls than the fault position")
				}
				if !errors.Is(err, errBoom) {
					t.Fatalf("fault at call %d did not surface: %v", failAt, err)
				}
				f.assertGlobals()
				pilot, _ := f.pilot()
				item := f.item("item-a")
				if live := len(item.GetAttempts()) > 0 && item.GetAttempts()[len(item.GetAttempts())-1].GetOutcome() == factoryv1.Attempt_OUTCOME_UNSPECIFIED; live && pilot.GetSlot().GetItem() != item.GetName() {
					t.Fatal("live attempt without the slot")
				}
				fs.failAt = 0
				f.recover("item-a")
				pilot, _ = f.pilot()
				item = f.item("item-a")
				if pilot.GetSlot() != nil {
					t.Fatalf("slot held after recovery: %+v", pilot.GetSlot())
				}
				for _, a := range item.GetAttempts() {
					if a.GetOutcome() == factoryv1.Attempt_OUTCOME_UNSPECIFIED {
						t.Fatalf("attempt %d live after recovery", a.GetEpoch())
					}
				}
				if protocol.HoldsSlot(item.GetState()) {
					t.Fatalf("item in %v after recovery", item.GetState())
				}
				f.assertGlobals()
			})
		}
	}
}

func TestJobPortFailuresSurface(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	cases := []struct {
		name string
		arm  func()
	}{
		{"get", func() { f.jobs.GetErr = errBoom }},
		{"cancel at the bound", func() { f.jobs.GetErr = nil; f.jobs.CancelErr = errBoom; f.clock.advance(31 * time.Minute) }},
		{"get while waiting", func() {
			f.jobs.CancelErr = nil
			f.clock.onSleep = func() { f.jobs.GetErr = errBoom }
			f.jobs.CancelSettles = false
		}},
	}
	for _, c := range cases {
		c.arm()
		// Act
		_, err := f.c.Observe(context.Background(), "items/item-a")
		// Assert
		if !errors.Is(err, errBoom) {
			t.Fatalf("%s: err = %v", c.name, err)
		}
		if f.item("item-a").GetState() != factoryv1.Item_STATE_RUNNING {
			t.Fatalf("%s: item left RUNNING", c.name)
		}
	}
	// Delete failures after the terminal observation surface; a job gone
	// between Get and Delete does not.
	f.jobs.GetErr, f.clock.onSleep = nil, nil
	g := newFixture(t)
	g.admit("item-a")
	g.claim()
	g.jobs.SetState("item-a-1", batch.StateFailed, "crash")
	g.jobs.DeleteErr = errBoom
	if _, err := g.c.Observe(context.Background(), "items/item-a"); !errors.Is(err, errBoom) {
		t.Fatalf("delete err = %v", err)
	}
	h := newFixture(t)
	h.admit("item-a")
	h.claim()
	h.jobs.SetState("item-a-1", batch.StateFailed, "crash")
	h.jobs.DeleteErr = batch.ErrNotFound
	if obs := h.observe("item-a"); obs == nil || obs.JobDeleted {
		t.Fatalf("observation %+v", obs)
	}
}

func TestObserveLeavesAJobCancelledElsewhereUntilTerminal(t *testing.T) {
	// Arrange: an operator cancel in flight (Cancelling, within bounds).
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	f.jobs.CancelSettles = false
	if err := f.jobs.Cancel(context.Background(), "item-a-1"); err != nil {
		t.Fatal(err)
	}
	// Act
	obs := f.observe("item-a")
	// Assert
	if obs != nil || f.item("item-a").GetState() != factoryv1.Item_STATE_RUNNING {
		t.Fatalf("observation %+v", obs)
	}
}

func TestClaimSlotTakenBetweenReadAndCAS(t *testing.T) {
	// Arrange: a second pass claims between the first pass's two reads of
	// PilotState (the pre-check and the CAS read).
	f := newFixture(t)
	f.admit("item-a")
	second := f.controller()
	reads := 0
	f.state.beforeGet = func(name string) {
		if name != controller.PilotStateName {
			return
		}
		reads++
		if reads == 2 {
			f.state.beforeGet = nil
			if _, err := second.Claim(context.Background()); err != nil {
				t.Errorf("second claim: %v", err)
			}
		}
	}
	// Act
	first := f.claim()
	// Assert
	if first != nil || f.item("item-a").GetEpoch() != 1 || len(f.jobs.All()) != 1 {
		t.Fatalf("first %+v epoch %d jobs %v", first, f.item("item-a").GetEpoch(), f.jobs.All())
	}
	f.assertGlobals()
}

func TestClaimRetriesTheItemCASAfterAnUnrelatedWrite(t *testing.T) {
	// Arrange: another writer touches an unrelated field between the read
	// and the claim CAS; the claim still records.
	f := newFixture(t)
	f.admit("item-a")
	var once sync.Once
	f.state.beforePut = func(name string) {
		if name == "items/item-a" {
			once.Do(func() {
				item := f.item("item-a")
				item.PullRequest = 7
				f.write(item.GetName(), item)
			})
		}
	}
	// Act
	claim := f.claim()
	// Assert
	item := f.item("item-a")
	if claim == nil || item.GetState() != factoryv1.Item_STATE_RUNNING || item.GetPullRequest() != 7 {
		t.Fatalf("claim %+v item %+v", claim, item)
	}
	f.assertGlobals()
}

func TestClaimWithoutPilotStateOrWithGarbage(t *testing.T) {
	// Arrange: no PilotState at all is an empty pilot.
	f := newFixture(t)
	if c := f.claim(); c != nil {
		t.Fatalf("claim %+v", c)
	}
	// Garbage records are errors, never decisions.
	for _, name := range []string{controller.PilotStateName, "items/item-a"} {
		g := newFixture(t)
		g.admit("item-a")
		if _, err := g.state.Store.Put(context.Background(), name, []byte{0xff, 0xff}, 0); err != nil {
			// item-a exists: replace it.
			_, gen, _ := g.state.Get(context.Background(), name)
			if _, err := g.state.Store.Put(context.Background(), name, []byte{0xff, 0xff}, gen); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := g.c.Claim(context.Background()); err == nil {
			t.Fatalf("%s: garbage decoded", name)
		}
	}
}

func TestHeadSkipsForeignAndGarbageIntents(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a", withState(factoryv1.Item_STATE_REVIEWING))
	if _, err := f.state.Store.Put(context.Background(), "items/item-a/intents/junk", []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	claim := f.claim()
	// Assert: the junk name is skipped and the head is base_sha.
	if claim == nil || f.item("item-a").GetAttempts()[0].GetParentSha() != baseSHA {
		t.Fatalf("claim %+v", claim)
	}
	g := newFixture(t)
	g.admit("item-a")
	if _, err := g.state.Store.Put(context.Background(), "items/item-a/intents/1", []byte{0xff, 0xff}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := g.c.Claim(context.Background()); err == nil {
		t.Fatal("garbage intent decoded")
	}
	pilot, _ := g.pilot()
	if pilot.GetSlot() != nil {
		t.Fatal("slot held after a failed render")
	}
}

func TestSucceededAttemptsDoNotCountTowardCaps(t *testing.T) {
	// Arrange: an item returned to ADMITTED after a success (the publisher
	// rejected the artifact, say) with one earlier infra failure.
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	f.jobs.SetState("item-a-1", batch.StateFailed, "crash")
	f.observe("item-a")
	f.claim()
	f.manifest("item-a", 2, controller.ManifestOutcomeSucceeded, "", "")
	f.jobs.SetState("item-a-2", batch.StateSucceeded, "")
	f.observe("item-a")
	item := f.item("item-a")
	item.State = factoryv1.Item_STATE_ADMITTED
	f.write(item.GetName(), item)
	f.claim()
	f.jobs.SetState("item-a-3", batch.StateFailed, "crash")
	// Act
	obs := f.observe("item-a")
	// Assert: two infra failures reach the cap; the success in between
	// counted for nothing.
	if obs == nil || obs.State != factoryv1.Item_STATE_PARKED {
		t.Fatalf("observation %+v", obs)
	}
}

// fakeUsage is the provider's usage reader. It records whether a key had
// already been revoked when its usage was read (settlement must read
// first).
type fakeUsage struct {
	keys          *credentials.FakeModelKeys
	micros        int64
	err           error
	read          []string
	revokedAtRead bool
}

func (u *fakeUsage) KeyUsage(_ context.Context, id string) (int64, error) {
	u.read = append(u.read, id)
	if k, ok := u.keys.Key(id); ok && k.Revoked {
		u.revokedAtRead = true
	}
	return u.micros, u.err
}

// runModelBacked claims a model-backed item, runs it six minutes and ends
// it succeeded with a manifest claiming a large model cost; between runs
// after the claim.
func runModelBacked(f *fixture, between ...func()) *controller.Observation {
	f.t.Helper()
	f.admit("item-a", withRequester("user:someone"))
	f.claim()
	for _, fn := range between {
		fn()
	}
	f.jobs.SetState("item-a-1", batch.StateRunning, "")
	f.clock.advance(6 * time.Minute)
	f.manifest("item-a", 1, controller.ManifestOutcomeSucceeded, "", `{"modelCostMicros":"999999"}`)
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")
	return f.observe("item-a")
}

// B6: model spend is settled from the provider, read before the key is
// revoked; the worker-reported model cost is ignored.
func TestSettlementReadsModelSpendFromTheProvider(t *testing.T) {
	// Arrange
	f := newFixture(t)
	usage := &fakeUsage{keys: f.keys, micros: 1234}
	f.c.Usage = usage

	// Act
	obs := runModelBacked(f)

	// Assert
	attempt := f.item("item-a").GetAttempts()[0]
	compute := attempt.GetMetrics().GetComputeCostMicros()
	switch {
	case obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_SUCCEEDED || obs.Reason != "" || compute <= 0:
		t.Fatalf("observation %+v", obs)
	case len(usage.read) != 1 || usage.read[0] != "child-1" || usage.revokedAtRead:
		t.Fatalf("usage reads %v (revoked first: %v)", usage.read, usage.revokedAtRead)
	case attempt.GetMetrics().GetModelCostMicros() != 1234 || attempt.GetSettledMicros() != compute+1234:
		t.Fatalf("model %d settled %d compute %d", attempt.GetMetrics().GetModelCostMicros(), attempt.GetSettledMicros(), compute)
	case len(f.keys.Live()) != 0:
		t.Fatalf("key left live: %v", f.keys.Live())
	}
	f.assertGlobals()
}

// B6: when the usage cannot be read the attempt settles at its full model
// credit (worst case, never 0) with reason model-usage-unknown.
func TestSettlementWithUnknownModelSpendChargesTheCredit(t *testing.T) {
	credsObject := credentials.CredentialsObject("item-a", 1)
	cases := map[string]struct {
		setup   func(f *fixture)
		between func(f *fixture)
	}{
		"provider error":  {func(f *fixture) { f.c.Usage = &fakeUsage{keys: f.keys, err: errBoom} }, func(*fixture) {}},
		"negative usage":  {func(f *fixture) { f.c.Usage = &fakeUsage{keys: f.keys, micros: -1} }, func(*fixture) {}},
		"no usage reader": {func(f *fixture) { f.c.Usage = nil }, func(*fixture) {}},
		"no credentials.json": {func(f *fixture) { f.c.Usage = &fakeUsage{keys: f.keys} }, func(f *fixture) {
			_ = f.artifacts.Delete(context.Background(), credsObject, 0)
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			tc.setup(f)

			// Act
			obs := runModelBacked(f, func() { tc.between(f) })

			// Assert
			attempt := f.item("item-a").GetAttempts()[0]
			compute := attempt.GetMetrics().GetComputeCostMicros()
			switch {
			case obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_SUCCEEDED || obs.Reason != "model-usage-unknown":
				t.Fatalf("observation %+v", obs)
			case attempt.GetMetrics().GetModelCostMicros() != 3_000_000 || attempt.GetSettledMicros() != compute+3_000_000:
				t.Fatalf("model %d settled %d", attempt.GetMetrics().GetModelCostMicros(), attempt.GetSettledMicros())
			}
			f.assertGlobals()
		})
	}
}

// setItem rewrites an item record through edit.
func (f *fixture) setItem(id string, edit func(*factoryv1.Item)) {
	f.t.Helper()
	item := f.item(id)
	edit(item)
	f.write(item.GetName(), item)
}

// B3: an active item that reached MERGED (or PARKED), or has no record, is
// free: the next admitted item is claimed and becomes active. An active
// item still in flight blocks every other claim.
func TestClaimAfterTheActiveItemFinishes(t *testing.T) {
	cases := map[string]struct {
		active func(f *fixture)
		claims bool
	}{
		"active merged": {func(f *fixture) {
			f.setItem("item-a", func(i *factoryv1.Item) { i.State = factoryv1.Item_STATE_MERGED })
		}, true},
		"active parked": {func(f *fixture) {
			f.setItem("item-a", func(i *factoryv1.Item) {
				i.State, i.ParkedReason = factoryv1.Item_STATE_PARKED, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP
			})
		}, true},
		"active record gone": {func(f *fixture) {
			_ = f.state.Delete(context.Background(), "items/item-a", 0)
		}, true},
		"active in flight": {func(f *fixture) {
			f.setItem("item-a", func(i *factoryv1.Item) { i.State = factoryv1.Item_STATE_PUBLISHED })
		}, false},
		"active held by the operator": {func(f *fixture) {
			f.setItem("item-a", func(i *factoryv1.Item) { i.Owner = factoryv1.Item_OWNER_OPERATOR })
		}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange: item-a ran to its end; item-b was admitted after it.
			f := newFixture(t)
			f.admit("item-a")
			tc.active(f)
			f.admit("item-b")

			// Act
			claim := f.claim()

			// Assert
			pilot, _ := f.pilot()
			switch {
			case !tc.claims && claim != nil:
				t.Fatalf("claimed %+v while the active item is in flight", claim)
			case !tc.claims:
				return
			case claim == nil || claim.Item != "items/item-b":
				t.Fatalf("claim %+v, want item-b", claim)
			case pilot.GetActiveItem() != "items/item-b":
				t.Fatalf("active_item %q", pilot.GetActiveItem())
			}
		})
	}
}

// Should-fix 12: a fixture attempt reserves the compute estimate for the
// run bound (at least 1 micro), never more than per_attempt.
func TestFixtureReservationIsTheComputeEstimate(t *testing.T) {
	cases := map[string]struct {
		hourly int64
		want   int64
	}{
		"profile price": {controller.DefaultComputeHourlyMicros, fixtureReservation},
		"free compute":  {0, 1},
		"above limit":   {perAttempt * 10, perAttempt},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.cfg.ComputeHourlyMicros = tc.hourly
			f.c = f.controller()
			f.admit("item-a")

			// Act
			f.claim()

			// Assert
			if got := f.item("item-a").GetAttempts()[0].GetReservedMicros(); got != tc.want {
				t.Fatalf("reserved %d, want %d", got, tc.want)
			}
		})
	}
}

// Should-fix 5: a critic reporting a semantic failure is an infra fault.
func TestReviewSemanticFailureIsInfra(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a", withState(factoryv1.Item_STATE_REVIEWING))
	f.claim()
	f.manifest("item-a", 1, controller.ManifestOutcomeSemanticFailure, "rubric unreadable", "")
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")

	// Act
	obs := f.observe("item-a")

	// Assert
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_INFRA_FAILURE || obs.Reason != "review-semantic-failure: rubric unreadable" || obs.State != factoryv1.Item_STATE_REVIEWING {
		t.Fatalf("observation %+v", obs)
	}
}

// Should-fix 1: a pass that crashed between takeSlot and recordClaim left
// the slot, the reservation, a live job and a minted key. Once the pass
// timeout has passed, Observe cancels and waits for the job, revokes the
// key, deletes the job, then frees the slot and returns the reservation
// (the job never started, so it spent nothing); the next claim starts
// clean at a new epoch.
func TestReconcileRetiresAnUnrecordedEpoch(t *testing.T) {
	// Arrange: the abandon of a failed claim cannot cancel (the crash).
	f := newFixture(t)
	f.admit("item-a", withRequester("user:someone"))
	f.state.putErr["items/item-a"] = errBoom
	f.jobs.CancelErr = errBoom
	if _, err := f.c.Claim(context.Background()); !errors.Is(err, errBoom) {
		t.Fatalf("claim: %v", err)
	}
	pilot, _ := f.pilot()
	if pilot.GetSlot().GetEpoch() != 1 || pilot.GetReservedMicros() != perAttempt || len(f.keys.Live()) != 1 || len(f.jobs.Live()) != 1 {
		t.Fatalf("crash state: pilot %+v keys %v jobs %v", pilot, f.keys.Live(), f.jobs.Live())
	}
	if c := f.claim(); c != nil {
		t.Fatalf("claimed %+v with the slot held", c)
	}
	delete(f.state.putErr, "items/item-a")
	f.jobs.CancelErr = nil
	f.clock.advance(controller.DefaultPassTimeout)

	// Act
	obs := f.observe("item-a")

	// Assert
	pilot, _ = f.pilot()
	switch {
	case obs != nil || pilot.GetSlot() != nil || pilot.GetReservedMicros() != 0:
		t.Fatalf("obs %+v pilot %+v", obs, pilot)
	case len(f.keys.Live()) != 0:
		t.Fatalf("minted key left live: %v", f.keys.Live())
	case len(f.jobs.All()) != 0:
		t.Fatalf("unrecorded job left behind: %v", f.jobs.All())
	}
	if c := f.claim(); c == nil || c.Epoch != 2 || c.Adopted {
		t.Fatalf("re-claim %+v", c)
	}
	f.assertGlobals()
}

func retiredDiagnosticFixture(t *testing.T, reason string) (*fixture, *factoryv1.Attempt) {
	t.Helper()
	f := newFixture(t)
	f.admit("item-a")
	var once sync.Once
	f.state.beforePut = func(name string) {
		if name == "items/item-a" {
			once.Do(func() { f.jobs.SetState("item-a-1", batch.StateRunning, "") })
		}
	}
	f.state.putErr["items/item-a"] = errBoom
	f.jobs.CancelErr = errBoom
	if _, err := f.c.Claim(context.Background()); !errors.Is(err, errBoom) {
		t.Fatalf("claim: %v", err)
	}
	delete(f.state.putErr, "items/item-a")
	f.jobs.CancelErr = nil
	f.jobs.SetState("item-a-1", batch.StateFailed, reason)
	f.clock.advance(controller.DefaultPassTimeout)
	f.observe("item-a")
	if _, err := f.jobs.Get(context.Background(), "item-a-1"); !errors.Is(err, batch.ErrNotFound) {
		t.Fatalf("worker not deleted: %v", err)
	}
	item := f.item("item-a")
	if len(item.GetAttempts()) != 1 {
		t.Fatalf("attempts: %v", item.GetAttempts())
	}
	return f, item.GetAttempts()[0]
}

func TestRetiredUnrecordedJobPreservesDiagnosticFailure(t *testing.T) {
	_, attempt := retiredDiagnosticFixture(t, "diagnostic persistence failed; diagnostic persistence failed")
	if attempt.GetReason() != "retired: the claim was never recorded; diagnostic persistence failed" {
		t.Fatalf("reason: %q", attempt.GetReason())
	}
}

func TestRetiredUnrecordedJobPreservesCancelledOutcome(t *testing.T) {
	_, attempt := retiredDiagnosticFixture(t, "diagnostic persistence failed")
	if attempt.GetOutcome() != factoryv1.Attempt_OUTCOME_CANCELLED {
		t.Fatalf("outcome: %v", attempt.GetOutcome())
	}
}

func TestRetiredUnrecordedJobWithoutDiagnosticFailureKeepsReason(t *testing.T) {
	_, attempt := retiredDiagnosticFixture(t, "worker failure")
	if attempt.GetReason() != "retired: the claim was never recorded" {
		t.Fatalf("reason: %q", attempt.GetReason())
	}
}

// Should-fix 2: a retired epoch whose job ran is recorded as a CANCELLED
// attempt settled like any other (the compute over its run time plus the
// provider's usage for its key, read before the key is revoked), so its
// reservation stays in the pilot ledger and the item's budget, and its
// spend is settled.
func TestRetiringARunJobSettlesItsSpend(t *testing.T) {
	// Arrange: the claim's record write fails after the job started; the
	// abandon cannot cancel it.
	f := newFixture(t)
	usage := &fakeUsage{keys: f.keys, micros: 250_000}
	f.c.Usage = usage
	f.admit("item-a", withRequester("user:someone"))
	var once sync.Once
	f.state.beforePut = func(name string) {
		if name == "items/item-a" {
			once.Do(func() {
				f.jobs.SetState("item-a-1", batch.StateRunning, "")
				f.clock.advance(30 * time.Minute)
			})
		}
	}
	f.state.putErr["items/item-a"] = errBoom
	f.jobs.CancelErr = errBoom
	if _, err := f.c.Claim(context.Background()); !errors.Is(err, errBoom) {
		t.Fatalf("claim: %v", err)
	}
	delete(f.state.putErr, "items/item-a")
	f.jobs.CancelErr = nil
	f.clock.advance(controller.DefaultPassTimeout)

	// Act
	obs := f.observe("item-a")

	// Assert
	pilot, _ := f.pilot()
	item := f.item("item-a")
	if obs != nil || pilot.GetSlot() != nil || len(item.GetAttempts()) != 1 {
		t.Fatalf("obs %+v pilot %+v attempts %v", obs, pilot, item.GetAttempts())
	}
	a := item.GetAttempts()[0]
	switch {
	case a.GetEpoch() != 1 || a.GetOutcome() != factoryv1.Attempt_OUTCOME_CANCELLED || !strings.HasPrefix(a.GetReason(), "retired"):
		t.Fatalf("retired attempt %+v", a)
	case a.GetMetrics().GetModelCostMicros() != usage.micros || a.GetMetrics().GetComputeCostMicros() <= 0:
		t.Fatalf("metrics %+v", a.GetMetrics())
	case a.GetSettledMicros() != usage.micros+a.GetMetrics().GetComputeCostMicros() || a.GetReservedMicros() != perAttempt:
		t.Fatalf("settled %d reserved %d", a.GetSettledMicros(), a.GetReservedMicros())
	case len(usage.read) != 1 || usage.revokedAtRead:
		t.Fatalf("usage read %v revoked first %v", usage.read, usage.revokedAtRead)
	case pilot.GetSettledMicros() != a.GetSettledMicros() || pilot.GetReservedMicros() != perAttempt:
		t.Fatalf("pilot %+v", pilot)
	case len(f.keys.Live()) != 0 || len(f.jobs.All()) != 0 || item.GetState() != factoryv1.Item_STATE_ADMITTED:
		t.Fatalf("keys %v jobs %v state %v", f.keys.Live(), f.jobs.All(), item.GetState())
	}
	if c := f.claim(); c == nil || c.Epoch != 2 {
		t.Fatalf("next claim %+v, want epoch 2", c)
	}
	f.assertGlobals()
}

// Round-3 N1: the retired attempt carries the kind of the epoch's recorded
// request, not the kind a claim from the item's current state would start:
// a review claim that crashed, retired after the publisher parked the item
// (its PR closed), is recorded as a REVIEW attempt.
func TestRetiredAttemptKeepsItsRequestsKind(t *testing.T) {
	// Arrange: a review claim's record write fails after the job started;
	// the abandon cannot cancel it; the item is then parked.
	f := newFixture(t)
	f.admit("item-a", withRequester("user:someone"), withState(factoryv1.Item_STATE_REVIEWING))
	var once sync.Once
	f.state.beforePut = func(name string) {
		if name == "items/item-a" {
			once.Do(func() { f.jobs.SetState("item-a-1", batch.StateRunning, "") })
		}
	}
	f.state.putErr["items/item-a"] = errBoom
	f.jobs.CancelErr = errBoom
	if _, err := f.c.Claim(context.Background()); !errors.Is(err, errBoom) {
		t.Fatalf("claim: %v", err)
	}
	delete(f.state.putErr, "items/item-a")
	f.jobs.CancelErr = nil
	f.setItem("item-a", func(i *factoryv1.Item) {
		i.State, i.ParkedReason = factoryv1.Item_STATE_PARKED, factoryv1.ParkedReason_PARKED_REASON_PR_CLOSED
	})
	f.clock.advance(controller.DefaultPassTimeout)

	// Act
	f.observe("item-a")

	// Assert
	item := f.item("item-a")
	if len(item.GetAttempts()) != 1 {
		t.Fatalf("attempts %v", item.GetAttempts())
	}
	if a := item.GetAttempts()[0]; a.GetKind() != factoryv1.Attempt_KIND_REVIEW || a.GetOutcome() != factoryv1.Attempt_OUTCOME_CANCELLED {
		t.Fatalf("retired attempt %+v, want a CANCELLED REVIEW", a)
	}
	if pilot, _ := f.pilot(); pilot.GetSlot() != nil {
		t.Fatalf("slot %+v", pilot.GetSlot())
	}
}

// Should-fix 1 and 2: while the unrecorded epoch's job will not stop the
// slot and the reservation stay held (ErrStuckJob); once it is terminal
// the next observe retires the epoch.
func TestUnrecordedJobKeepsTheSlotUntilTerminal(t *testing.T) {
	// Arrange: the claim CAS is lost after the job was created, and the
	// job does not settle when cancelled.
	f := newFixture(t)
	f.admit("item-a")
	f.jobs.CancelSettles = false
	var once sync.Once
	f.state.beforePut = func(name string) {
		if name == "items/item-a" {
			once.Do(func() {
				f.setItem("item-a", func(i *factoryv1.Item) { i.Owner = factoryv1.Item_OWNER_OPERATOR })
			})
		}
	}

	// Act
	_, claimErr := f.c.Claim(context.Background())
	held, _ := f.pilot()
	f.clock.advance(controller.DefaultPassTimeout)
	_, observeErr := f.c.Observe(context.Background(), "items/item-a")
	f.jobs.SetState("item-a-1", batch.StateCancelled, "")
	obs := f.observe("item-a")

	// Assert
	pilot, _ := f.pilot()
	switch {
	case !errors.Is(claimErr, controller.ErrStuckJob) || !errors.Is(observeErr, controller.ErrStuckJob):
		t.Fatalf("claim %v observe %v, want ErrStuckJob", claimErr, observeErr)
	case held.GetSlot().GetEpoch() != 1 || held.GetReservedMicros() != fixtureReservation:
		t.Fatalf("slot released while the job was live: %+v", held)
	case obs != nil || pilot.GetSlot() != nil || pilot.GetReservedMicros() != 0:
		t.Fatalf("obs %+v pilot %+v", obs, pilot)
	}
	f.assertGlobals()
}

// Should-fix 1: a crash right after takeSlot (no request, no job) is
// retired with the reservation reservationFor computes.
func TestReconcileRetiresASlotTakenBeforeAnythingElse(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	pilot, gen := f.pilot()
	pilot.Slot = &factoryv1.PilotState_Slot{Item: "items/item-a", Epoch: 1}
	pilot.ReservedMicros = fixtureReservation
	f.put(controller.PilotStateName, pilot, gen)

	// Act
	obs := f.observe("item-a")

	// Assert
	pilot, _ = f.pilot()
	if obs != nil || pilot.GetSlot() != nil || pilot.GetReservedMicros() != 0 {
		t.Fatalf("obs %+v pilot %+v", obs, pilot)
	}
	f.assertGlobals()
}

// Should-fix 3: a Cleanup that fails after the slot was released is
// retried by the next claim pass's sweep, which records the cleaned marker;
// until it succeeds no new claim mints credentials.
func TestFailedCleanupIsSweptByTheNextPass(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a", withRequester("user:someone"))
	f.claim()
	f.jobs.SetState("item-a-1", batch.StateFailed, "crash")
	f.keys.RevokeErr = errBoom
	if _, err := f.c.Observe(context.Background(), "items/item-a"); !errors.Is(err, errBoom) {
		t.Fatalf("observe: %v", err)
	}
	if pilot, _ := f.pilot(); pilot.GetSlot() != nil {
		t.Fatalf("slot %+v", pilot.GetSlot())
	}
	if _, err := f.c.Claim(context.Background()); !errors.Is(err, errBoom) {
		t.Fatalf("claim with an unswept key: %v", err)
	}
	if len(f.jobs.All()) != 0 {
		t.Fatalf("a job was created while a key may be live: %v", f.jobs.All())
	}
	f.keys.RevokeErr = nil

	// Act
	claim := f.claim()

	// Assert
	if claim == nil || claim.Epoch != 2 {
		t.Fatalf("claim %+v", claim)
	}
	if _, _, err := f.state.Get(context.Background(), controller.CleanedName("items/item-a", 1)); err != nil {
		t.Fatalf("cleaned marker: %v", err)
	}
	if k, _ := f.keys.Key("child-1"); !k.Revoked {
		t.Fatal("the first attempt's key is still live")
	}
	f.assertGlobals()
}

// The sweep surfaces a marker it cannot write.
func TestSweepSurfacesStoreFailures(t *testing.T) {
	marker := controller.CleanedName("items/item-a", 1)
	cases := map[string]func(f *fixture){
		"marker unwritable": func(f *fixture) { f.state.putErr[marker] = errBoom },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange: an attempt ended and its marker is absent.
			f := newFixture(t)
			f.admit("item-a")
			f.claim()
			f.jobs.SetState("item-a-1", batch.StateFailed, "crash")
			f.observe("item-a")
			_ = f.state.Delete(context.Background(), marker, 0)
			setup(f)

			// Act
			_, err := f.c.Claim(context.Background())

			// Assert
			if !errors.Is(err, errBoom) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

// Blocker 3 and round-3 S2: only a refusal of the item's own pins parks
// it PARKED_REASON_INVALID_INPUT: an admitted spec or issue that no longer
// matches its pin, or is missing, parks once the epoch is retired, before
// any source bundle is fetched. A release fault (an undecided or missing
// tenant policy, a missing agent model) fails the pass without parking or
// taking the slot; the item stays claimable and a corrected release
// claims it.
func TestOnlyTheItemsOwnPinsParkTheItem(t *testing.T) {
	cases := map[string]func(f *fixture){
		"admitted spec edited": func(f *fixture) {
			_, gen, _ := f.state.Get(context.Background(), credentials.SpecObject("item-a"))
			if _, err := f.state.Store.Put(context.Background(), credentials.SpecObject("item-a"), []byte("# Other spec\n"), gen); err != nil {
				f.t.Fatal(err)
			}
		},
		"admitted spec missing": func(f *fixture) {
			if err := f.state.Delete(context.Background(), credentials.SpecObject("item-a"), 0); err != nil {
				f.t.Fatal(err)
			}
		},
		"admitted issue edited": func(f *fixture) {
			_, gen, _ := f.state.Get(context.Background(), credentials.IssueObject("item-a"))
			if _, err := f.state.Store.Put(context.Background(), credentials.IssueObject("item-a"), []byte("edited"), gen); err != nil {
				f.t.Fatal(err)
			}
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.admit("item-a")
			arrange(f)

			// Act
			claim := f.claim()

			// Assert
			item := f.item("item-a")
			pilot, _ := f.pilot()
			switch {
			case claim == nil || !claim.Parked || !strings.HasPrefix(claim.Reason, "PARKED_REASON_INVALID_INPUT: "):
				t.Fatalf("claim %+v, want parked for invalid input", claim)
			case item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_INVALID_INPUT:
				t.Fatalf("item %v / %v", item.GetState(), item.GetParkedReason())
			case pilot.GetSlot() != nil || pilot.GetReservedMicros() != 0 || len(f.jobs.All()) != 0:
				t.Fatalf("pilot %+v jobs %v", pilot, f.jobs.All())
			}
			if _, _, err := f.artifacts.Get(context.Background(), credentials.BundleObject("item-a", 1)); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("source bundle fetched for a refused claim: %v", err)
			}
			if again := f.claim(); again != nil {
				t.Fatalf("a parked item was claimed again: %+v", again)
			}
		})
	}
	releaseFaults := map[string]struct {
		arrange func(f *fixture)
		want    error
	}{
		"undecided co_authored_by": {func(f *fixture) {
			f.c.Preparer.Task.Tenants = credentials.FakeTenants{"example-partner": {Keys: []string{"Co-Authored-By"}}}
		}, controller.ErrInvalidConfig},
		"tenant policy file missing": {func(f *fixture) {
			f.c.Preparer.Task.Tenants = controller.TenantDir(t.TempDir())
		}, controller.ErrInvalidConfig},
		"missing agent model": {func(f *fixture) {
			f.c.Preparer.Task.AgentModel = ""
		}, controller.ErrInvalidDeps},
	}
	for name, tc := range releaseFaults {
		t.Run(name+" is the release's", func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.admit("item-a", withRequester("user:someone"))
			tc.arrange(f)

			// Act
			claim, err := f.c.Claim(context.Background())

			// Assert
			pilot, _ := f.pilot()
			if !errors.Is(err, tc.want) || claim != nil || f.item("item-a").GetState() != factoryv1.Item_STATE_ADMITTED {
				t.Fatalf("claim %+v err %v item %v", claim, err, f.item("item-a").GetState())
			}
			if pilot.GetSlot() != nil || pilot.GetReservedMicros() != 0 || len(f.jobs.All()) != 0 {
				t.Fatalf("pilot %+v jobs %v after a release fault", pilot, f.jobs.All())
			}
		})
	}
}

// Listing the item's rendered epochs is part of every claim; a failure
// there is an error and takes nothing.
func TestClaimFailsWhenTheRenderedEpochsCannotBeListed(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.admit("item-a")
	f.c.State = listFailing{f.state, controller.JobRequestPrefix("items/item-a")}

	// Act
	claim, err := f.c.Claim(context.Background())

	// Assert
	pilot, _ := f.pilot()
	if !errors.Is(err, errBoom) || claim != nil || pilot.GetSlot() != nil {
		t.Fatalf("claim %+v err %v pilot %+v", claim, err, pilot)
	}
}

// listFailing fails List for one prefix.
type listFailing struct {
	store.Store
	prefix string
}

func (l listFailing) List(ctx context.Context, prefix string) ([]string, error) {
	if prefix == l.prefix {
		return nil, errBoom
	}
	return l.Store.List(ctx, prefix)
}

func TestSingleAttempt_RefusesSecondClaimWhenAttemptRecorded(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.cfg.SingleAttempt = true
	f.c = f.controller()
	f.admit("item-a")
	claim := f.claim()
	if claim == nil {
		t.Fatal("expected first claim to succeed")
	}
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "done")
	f.observe("item-a")
	if len(f.item("item-a").GetAttempts()) != 1 {
		t.Fatalf("expected 1 attempt recorded, got %d", len(f.item("item-a").GetAttempts()))
	}

	// Act: second claim attempt must be refused and parked
	claim2 := f.claim()

	// Assert
	if claim2 != nil {
		t.Fatalf("expected second claim to be refused under SingleAttempt, got %+v", claim2)
	}
	item := f.item("item-a")
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item to be PARKED, got %s", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP {
		t.Fatalf("expected PARKED_REASON_ATTEMPT_CAP, got %s", item.GetParkedReason())
	}
	f.assertGlobals()
}

func TestSingleAttempt_RefusesSecondClaimWhenEpochGreaterThanOne(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.cfg.SingleAttempt = true
	f.c = f.controller()
	item := f.admit("item-a")
	req, err := f.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, fixtureReservation)
	if err != nil {
		t.Fatal(err)
	}
	f.write(controller.JobRequestName(item.GetName(), 1), req)

	// Act: claim when epoch > 1 must be refused and parked
	claim := f.claim()

	// Assert
	if claim == nil || !claim.Parked {
		t.Fatalf("expected claim to park item when epoch > 1 under SingleAttempt, got %+v", claim)
	}
	item = f.item("item-a")
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item to be PARKED, got %s", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP {
		t.Fatalf("expected PARKED_REASON_ATTEMPT_CAP, got %s", item.GetParkedReason())
	}
	f.assertGlobals()
}

func TestSingleAttempt_RetiresUnrecordedQueuedJobAndEnforcesSingleJobAuthority(t *testing.T) {
	// Arrange: A pass took a slot and submitted a job to Batch, but crashed before
	// recording the claim. The queued job was never started (status.StartTime is zero).
	f := newFixture(t)
	f.cfg.SingleAttempt = true
	f.c = f.controller()
	item := f.admit("item-a")
	req, err := f.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, fixtureReservation)
	if err != nil {
		t.Fatal(err)
	}
	f.write(controller.JobRequestName(item.GetName(), 1), req)
	pilot, gen := f.pilot()
	pilot.Slot = &factoryv1.PilotState_Slot{Item: item.GetName(), Epoch: 1, TakeTime: timestamppb.New(f.clock.Now())}
	pilot.ReservedMicros = fixtureReservation
	f.put(controller.PilotStateName, pilot, gen)
	f.leftJob(1, "d") // Queued in Batch, StartTime is zero

	// Act: Pass timeout expires, observe retires unrecorded queued job
	f.clock.advance(controller.DefaultPassTimeout)
	_ = f.observe("item-a")

	// Assert: Unrecorded queued job must count against single-job authority
	item = f.item("item-a")
	if len(item.GetAttempts()) != 1 {
		t.Fatalf("expected unrecorded queued job to be recorded as an attempt, got %d attempts", len(item.GetAttempts()))
	}
	a := item.GetAttempts()[0]
	if a.GetOutcome() != factoryv1.Attempt_OUTCOME_CANCELLED {
		t.Fatalf("expected CANCELLED outcome, got %s", a.GetOutcome())
	}
	if item.GetState() != factoryv1.Item_STATE_PARKED {
		t.Fatalf("expected item to be PARKED, got %s", item.GetState())
	}
	if item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP {
		t.Fatalf("expected PARKED_REASON_ATTEMPT_CAP, got %s", item.GetParkedReason())
	}

	// Subsequent claim must not create any second job
	claim := f.claim()
	if claim != nil {
		t.Fatalf("expected no claim after queued job retirement under SingleAttempt, got %+v", claim)
	}
	if len(f.jobs.All()) != 0 {
		t.Fatalf("expected 0 jobs in Batch, got %v", f.jobs.All())
	}
	f.assertGlobals()
}

func TestSingleAttempt_PilotBudgetAllowsOnlyOneReservation(t *testing.T) {
	f := newFixture(t)
	f.cfg.SingleAttempt = true
	f.c = f.controller()

	pilot, gen := f.pilot()
	pilot.ReservedMicros = fixtureReservation
	f.put(controller.PilotStateName, pilot, gen)

	f.admit("second")

	claim := f.claim()
	if !claim.Parked || claim.Reason != factoryv1.ParkedReason_PARKED_REASON_BUDGET.String() {
		t.Fatalf("expected second item to be parked for budget, got claim: %+v", claim)
	}
}

func TestSingleAttempt_RefusesClaimWhenJobAlreadyExistsInBatch(t *testing.T) {
	f := newFixture(t)
	f.cfg.SingleAttempt = true
	f.c = f.controller()

	f.admit("item-a")
	f.leftJob(1, "sha256-test")

	claim := f.claim()
	if !claim.Parked || !strings.HasPrefix(claim.Reason, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP.String()) {
		t.Fatalf("expected item to be parked for attempt cap due to existing batch job, got claim: %+v", claim)
	}
}
