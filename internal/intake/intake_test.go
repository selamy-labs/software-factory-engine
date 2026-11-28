package intake_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const (
	owner      = "example-partner"
	repo       = "platform"
	issueNo    = int64(42)
	optIn      = "factory"
	allowedKey = "projects/example-factory/secrets/example-model-parent"
	otherKey   = "projects/factory-pilot/secrets/openrouter-other"
	headSHA    = "0123456789abcdef0123456789abcdef01234567"
	specPath   = "specs/002-single-worker-batch-pilot/spec.md"
)

var (
	specBytes = []byte("# pinned spec\n")
	fixedNow  = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	errBoom   = errors.New("boom")
)

const goodBody = "<!-- factory-issue-form: v1 -->\n" +
	"### Summary\n\nAdd a thing.\n\n" +
	"### Acceptance Criteria\n\n- [ ] it works\n- [x] it is tested\n\n" +
	"### Scope\n\n- internal/thing/\n\n" +
	"### Technical approach\n\n_No response_\n"

// hookedStore wraps the Memory fake to inject failures per object name and
// to run a hook before a Put, which is how the tests stage a concurrent
// writer between a read and the CAS that follows it.
type hookedStore struct {
	store.Store
	getErr    map[string]error
	putErr    map[string]error
	deleteErr map[string]error
	listErr   error
	beforePut func(name string)
	afterPut  func(name string) error
}

func (h *hookedStore) List(ctx context.Context, prefix string) ([]string, error) {
	if h.listErr != nil {
		return nil, h.listErr
	}
	return h.Store.List(ctx, prefix)
}

func newHookedStore() *hookedStore {
	return &hookedStore{
		Store:     store.NewMemory(),
		getErr:    map[string]error{},
		putErr:    map[string]error{},
		deleteErr: map[string]error{},
	}
}

func (h *hookedStore) Get(ctx context.Context, name string) ([]byte, int64, error) {
	if err := h.getErr[name]; err != nil {
		return nil, 0, err
	}
	return h.Store.Get(ctx, name)
}

func (h *hookedStore) Put(ctx context.Context, name string, data []byte, ifGeneration int64) (int64, error) {
	if h.beforePut != nil {
		h.beforePut(name)
	}
	if err := h.putErr[name]; err != nil {
		return 0, err
	}
	gen, err := h.Store.Put(ctx, name, data, ifGeneration)
	if err == nil && h.afterPut != nil {
		if injected := h.afterPut(name); injected != nil {
			return gen, injected
		}
	}
	return gen, err
}

func (h *hookedStore) Delete(ctx context.Context, name string, ifGeneration int64) error {
	if err := h.deleteErr[name]; err != nil {
		return err
	}
	return h.Store.Delete(ctx, name, ifGeneration)
}

type fixture struct {
	cfg    intake.Config
	reader *github.FakeReader
	store  *hookedStore
	deps   intake.Deps
	req    *factoryv1.IntakeRequest
}

func newFixture() *fixture {
	cfg := intake.DefaultConfig()
	cfg.OptInLabel = optIn
	cfg.AllowedModelKeys = []string{allowedKey}
	cfg.SpecPath = specPath
	cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:   owner + "/" + repo,
			PinnedCommit: headSHA,
			ConfigSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	reader := github.NewFakeReader()
	reader.Installations[github.RepositoryKey(owner, repo)] = 1001
	reader.Issues[github.IssueKey(owner, repo, issueNo)] = github.Issue{
		Number: issueNo, State: github.IssueStateOpen, Body: goodBody, Labels: []string{"bug", optIn},
	}
	reader.Heads[github.RepositoryKey(owner, repo)] = headSHA
	s := newHookedStore()
	ids := 0
	return &fixture{
		cfg:    cfg,
		reader: reader,
		store:  s,
		deps: intake.Deps{
			Reader: reader,
			Store:  s,
			Now:    func() time.Time { return fixedNow },
			NewItemID: func() string {
				ids++
				return fmt.Sprintf("item-%d", ids)
			},
			SpecBytes:     specBytes,
			TenantDecided: func(context.Context, string) (bool, error) { return true, nil },
		},
		req: &factoryv1.IntakeRequest{
			Repository:  owner + "/" + repo,
			IssueNumber: issueNo,
			Label:       optIn,
			ModelKey:    &factoryv1.SecretReference{Secret: allowedKey, Version: "latest"},
			Requester:   "operator@jumpbox",
		},
	}
}

func TestAdmitWithKeyReturnsSameItemOnRetry(t *testing.T) {
	// Arrange
	f := newFixture()
	ctx := context.Background()
	_, first, err := intake.AdmitWithKey(ctx, "request-1", f.req, f.cfg, f.deps)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	_, retry, err := intake.AdmitWithKey(ctx, "request-1", f.req, f.cfg, f.deps)
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if first.GetName() != retry.GetName() {
		t.Fatalf("retry returned %q, want %q", retry.GetName(), first.GetName())
	}
}

func TestAdmitWithKeyRejectsInvalidInputsWithoutWriting(t *testing.T) {
	cases := []struct {
		name   string
		key    string
		change func(*fixture)
	}{
		{"empty key", "", func(*fixture) {}},
		{"oversized key", strings.Repeat("x", 257), func(*fixture) {}},
		{"missing request", "key", func(f *fixture) { f.req = nil }},
		{"invalid config", "key", func(f *fixture) { f.cfg.SpecPath = "" }},
		{"missing reader", "key", func(f *fixture) { f.deps.Reader = nil }},
		{"missing spec", "key", func(f *fixture) { f.deps.SpecBytes = nil }},
		{"invalid id", "key", func(f *fixture) { f.deps.NewItemID = func() string { return "INVALID" } }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			f := newFixture()
			tc.change(f)
			// Act
			_, _, err := intake.AdmitWithKey(context.Background(), tc.key, f.req, f.cfg, f.deps)
			// Assert
			if err == nil || len(f.names(t, "")) != 0 {
				t.Fatalf("err=%v objects=%v", err, f.names(t, ""))
			}
		})
	}
}

func TestAdmitWithKeyRefusesCorruptedReservation(t *testing.T) {
	// Arrange
	f := newFixture()
	name := "index/intake_requests/" + sha256Hex([]byte("request-1"))
	if _, err := f.store.Put(context.Background(), name, []byte{0xff}, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	_, _, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
	// Assert
	if err == nil || !strings.Contains(err.Error(), "decode reservation") {
		t.Fatalf("error=%v", err)
	}
}

func TestAdmitWithKeyRejectsMissingSpecScope(t *testing.T) {
	// Arrange
	f := newFixture()
	f.cfg.SpecPath = "specs/test-task.md"
	f.deps.SpecBytes = []byte("# No scope\n")
	// Act
	_, _, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
	// Assert
	if err == nil || len(f.names(t, "")) != 0 {
		t.Fatalf("error=%v objects=%v", err, f.names(t, ""))
	}
}

func TestAdmitWithKeyPropagatesStorageFailures(t *testing.T) {
	for _, name := range []string{"items/item-1/issue.md", "items/item-1/spec.md", "items/item-1", "decisions/item-1"} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture()
			f.store.putErr[name] = errBoom
			// Act
			_, _, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
			// Assert
			if !errors.Is(err, errBoom) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func TestAdmitWithKeyRejectsChangedRequest(t *testing.T) {
	// Arrange
	f := newFixture()
	ctx := context.Background()
	if _, _, err := intake.AdmitWithKey(ctx, "request-1", f.req, f.cfg, f.deps); err != nil {
		t.Fatal(err)
	}
	changed := proto.Clone(f.req).(*factoryv1.IntakeRequest)
	changed.Requester = "another requester"

	// Act
	_, _, err := intake.AdmitWithKey(ctx, "request-1", changed, f.cfg, f.deps)

	// Assert
	if !errors.Is(err, intake.ErrRequestKeyConflict) {
		t.Fatalf("changed request returned %v, want request key conflict", err)
	}
}

func TestAdmitWithKeyRetainsRejectionOnRetry(t *testing.T) {
	// Arrange
	f := newFixture()
	f.req.Label = "wrong"
	ctx := context.Background()
	first, _, err := intake.AdmitWithKey(ctx, "request-1", f.req, f.cfg, f.deps)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	retry, _, err := intake.AdmitWithKey(ctx, "request-1", f.req, f.cfg, f.deps)
	if err != nil {
		t.Fatal(err)
	}

	// Assert
	if !proto.Equal(first, retry) || retry.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED {
		t.Fatalf("rejection changed on retry: first=%v retry=%v", first, retry)
	}
}

func TestAdmitWithKeyConcurrentRetriesShareItem(t *testing.T) {
	// Arrange
	f := newFixture()
	var ids atomic.Int64
	f.deps.NewItemID = func() string { return fmt.Sprintf("item-%d", ids.Add(1)) }
	type result struct {
		item *factoryv1.Item
		err  error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			_, item, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
			results <- result{item: item, err: err}
		}()
	}

	// Act
	close(start)
	a, b := <-results, <-results

	// Assert
	if a.err != nil || b.err != nil || a.item.GetName() == "" || a.item.GetName() != b.item.GetName() {
		t.Fatalf("concurrent results: %+v and %+v", a, b)
	}
}

func TestAdmitWithKeyRecordsDuplicateAfterInterruptedReservation(t *testing.T) {
	// Arrange
	f := newFixture()
	f.store.afterPut = func(name string) error {
		if strings.HasPrefix(name, "index/intake_requests/") {
			return errBoom
		}
		return nil
	}
	_, _, _ = intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
	f.store.afterPut = nil
	if _, _, err := intake.Admit(context.Background(), f.req, f.cfg, f.deps); err != nil {
		t.Fatal(err)
	}

	// Act
	decision, _, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)

	// Assert
	if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED {
		t.Fatalf("duplicate was not recorded as rejection: decision=%v err=%v", decision, err)
	}
}

func TestAdmitWithKeyRetainsDuplicateDecisionAfterCleanup(t *testing.T) {
	// Arrange
	f := newFixture()
	f.store.afterPut = func(name string) error {
		if strings.HasPrefix(name, "index/intake_requests/") {
			return errBoom
		}
		return nil
	}
	_, _, _ = intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
	f.store.afterPut = nil
	if _, _, err := intake.Admit(context.Background(), f.req, f.cfg, f.deps); err != nil {
		t.Fatal(err)
	}
	first, _, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	retry, _, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)

	// Assert
	if err != nil || !proto.Equal(first, retry) || retry.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED {
		t.Fatalf("duplicate decision changed: first=%v retry=%v err=%v", first, retry, err)
	}
}

func TestAdmitWithKeyRecoversAfterDurableWrite(t *testing.T) {
	for step := 1; step <= 7; step++ {
		t.Run(fmt.Sprintf("write_%d", step), func(t *testing.T) {
			// Arrange
			f := newFixture()
			writes := 0
			f.store.afterPut = func(string) error {
				writes++
				if writes == step {
					return errBoom
				}
				return nil
			}
			_, _, _ = intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
			f.store.afterPut = nil

			// Act
			decision, item, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)

			// Assert
			if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item.GetName() == "" {
				t.Fatalf("recovery: decision=%v item=%v error=%v", decision, item, err)
			}
		})
	}
}

func TestAdmitWithKeyRecoversAfterInterruptedWrite(t *testing.T) {
	for step := 1; step <= 7; step++ {
		t.Run(fmt.Sprintf("write_%d", step), func(t *testing.T) {
			// Arrange
			f := newFixture()
			writes := 0
			f.store.afterPut = func(string) error {
				writes++
				if writes == step {
					panic(errBoom)
				}
				return nil
			}
			interrupted := func() (caught any) {
				defer func() { caught = recover() }()
				_, _, _ = intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)
				return nil
			}()
			if interrupted != errBoom {
				t.Fatalf("write %d did not interrupt: %v", step, interrupted)
			}
			f.store.afterPut = nil

			// Act
			decision, item, err := intake.AdmitWithKey(context.Background(), "request-1", f.req, f.cfg, f.deps)

			// Assert
			if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item.GetName() == "" {
				t.Fatalf("recovery: decision=%v item=%v error=%v", decision, item, err)
			}
		})
	}
}

func (f *fixture) issue() github.Issue {
	return f.reader.Issues[github.IssueKey(owner, repo, issueNo)]
}

func (f *fixture) setIssue(issue github.Issue) {
	f.reader.Issues[github.IssueKey(owner, repo, issueNo)] = issue
}

func (f *fixture) setBody(body string) {
	issue := f.issue()
	issue.Body = body
	f.setIssue(issue)
}

func (f *fixture) putPilotState(t *testing.T, state *factoryv1.PilotState) {
	t.Helper()
	data, err := proto.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Store.Put(context.Background(), intake.PilotStateName, data, 0); err != nil {
		t.Fatal(err)
	}
}

// putItem writes an item record in state, with readySHA as its ready_sha.
func (f *fixture) putItem(t *testing.T, name string, state factoryv1.Item_State, readySHA string) {
	t.Helper()
	data, err := proto.Marshal(&factoryv1.Item{Name: name, State: state, ReadySha: readySHA})
	if err != nil {
		t.Fatal(err)
	}
	_, gen, _ := f.store.Store.Get(context.Background(), name)
	if _, err := f.store.Store.Put(context.Background(), name, data, gen); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) names(t *testing.T, prefix string) []string {
	t.Helper()
	names, err := f.store.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func (f *fixture) admit(t *testing.T) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	t.Helper()
	return intake.Admit(context.Background(), f.req, f.cfg, f.deps)
}

func decodeDecision(t *testing.T, s store.Store, name string) *factoryv1.IntakeDecision {
	t.Helper()
	data, _, err := s.Get(context.Background(), name)
	if err != nil {
		t.Fatalf("decision %s: %v", name, err)
	}
	d := &factoryv1.IntakeDecision{}
	if err := proto.Unmarshal(data, d); err != nil {
		t.Fatal(err)
	}
	return d
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func reasonsEqual(got, want []factoryv1.RejectionReason) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

const (
	rAppNotInstalled = factoryv1.RejectionReason_REJECTION_REASON_APP_NOT_INSTALLED
	rIssueNotOpen    = factoryv1.RejectionReason_REJECTION_REASON_ISSUE_NOT_OPEN
	rFormMissing     = factoryv1.RejectionReason_REJECTION_REASON_ISSUE_FORM_MISSING
	rLabelMissing    = factoryv1.RejectionReason_REJECTION_REASON_OPT_IN_LABEL_MISSING
	rModelKey        = factoryv1.RejectionReason_REJECTION_REASON_MODEL_KEY_NOT_ALLOWED
	rLimits          = factoryv1.RejectionReason_REJECTION_REASON_LIMITS_INVALID
	rCapacity        = factoryv1.RejectionReason_REJECTION_REASON_CAPACITY
	rDuplicate       = factoryv1.RejectionReason_REJECTION_REASON_DUPLICATE
	rOwnedElsewhere  = factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE
	rTenantPolicy    = factoryv1.RejectionReason_REJECTION_REASON_TENANT_POLICY_UNDECIDED
)

// F30, F31, F32, F33, F35, F14, F16: every rejection reason, one fault at a
// time, plus a request with every fault to prove reasons accumulate in the
// contract's order and APP_NOT_INSTALLED short-circuits.
func TestAdmitRejects(t *testing.T) {
	cases := []struct {
		name  string
		fault func(f *fixture, t *testing.T)
		want  []factoryv1.RejectionReason
	}{
		{"F30 app not installed", func(f *fixture, _ *testing.T) {
			delete(f.reader.Installations, github.RepositoryKey(owner, repo))
			delete(f.reader.Issues, github.IssueKey(owner, repo, issueNo)) // would add ISSUE_NOT_OPEN
		}, []factoryv1.RejectionReason{rAppNotInstalled}},
		{"F31 issue closed", func(f *fixture, _ *testing.T) {
			i := f.issue()
			i.State = github.IssueStateClosed
			f.setIssue(i)
		}, []factoryv1.RejectionReason{rIssueNotOpen}},
		{"F31 issue is a pull request", func(f *fixture, _ *testing.T) {
			i := f.issue()
			i.IsPullRequest = true
			f.setIssue(i)
		}, []factoryv1.RejectionReason{rIssueNotOpen}},
		{"F31 issue does not exist", func(f *fixture, _ *testing.T) {
			delete(f.reader.Issues, github.IssueKey(owner, repo, issueNo))
		}, []factoryv1.RejectionReason{rIssueNotOpen}},
		{"F31 marker absent", func(f *fixture, _ *testing.T) {
			f.setBody(strings.ReplaceAll(goodBody, intake.DefaultFormMarker, ""))
		}, []factoryv1.RejectionReason{rFormMissing}},
		{"F31 summary empty", func(f *fixture, _ *testing.T) {
			f.setBody(strings.ReplaceAll(goodBody, "Add a thing.", ""))
		}, []factoryv1.RejectionReason{rFormMissing}},
		{"F31 acceptance criteria without a checklist", func(f *fixture, _ *testing.T) {
			f.setBody(strings.ReplaceAll(strings.ReplaceAll(goodBody, "- [ ] it works", "it works"), "- [x] it is tested", "- [ ]   "))
		}, []factoryv1.RejectionReason{rFormMissing}},
		{"F31 scope is the form's empty marker", func(f *fixture, _ *testing.T) {
			f.setBody(strings.ReplaceAll(goodBody, "- internal/thing/", "_No response_"))
		}, []factoryv1.RejectionReason{rFormMissing}},
		{"F31 label missing on the issue", func(f *fixture, _ *testing.T) {
			i := f.issue()
			i.Labels = []string{"bug"}
			f.setIssue(i)
		}, []factoryv1.RejectionReason{rLabelMissing}},
		{"F31 request names a label other than the opt-in label", func(f *fixture, _ *testing.T) {
			f.req.Label = "bug"
		}, []factoryv1.RejectionReason{rLabelMissing}},
		{"F31 request names no label", func(f *fixture, _ *testing.T) {
			f.cfg.OptInLabel = ""
			f.req.Label = ""
		}, []factoryv1.RejectionReason{rLabelMissing}},
		{"F32 model key not in the allowlist", func(f *fixture, _ *testing.T) {
			f.req.ModelKey.Secret = otherKey
		}, []factoryv1.RejectionReason{rModelKey}},
		{"F32 model key absent", func(f *fixture, _ *testing.T) {
			f.req.ModelKey = nil
		}, []factoryv1.RejectionReason{rModelKey}},
		{"round 3 S2: tenant policy missing or undecided", func(f *fixture, _ *testing.T) {
			f.deps.TenantDecided = func(context.Context, string) (bool, error) { return false, nil }
		}, []factoryv1.RejectionReason{rTenantPolicy}},
		{"F33 model_credit above per_attempt", func(f *fixture, _ *testing.T) {
			f.req.Limits = &factoryv1.SpendLimits{TotalMicros: 10_000_000, PerAttemptMicros: 2_000_000, ModelCreditMicros: 3_000_000}
		}, []factoryv1.RejectionReason{rLimits}},
		{"F33 total above the pilot limit", func(f *fixture, _ *testing.T) {
			f.req.Limits = &factoryv1.SpendLimits{TotalMicros: 26_000_000, PerAttemptMicros: 5_000_000, ModelCreditMicros: 3_000_000}
		}, []factoryv1.RejectionReason{rLimits}},
		{"F33 per_attempt above total", func(f *fixture, _ *testing.T) {
			f.req.Limits = &factoryv1.SpendLimits{TotalMicros: 1_000_000}
		}, []factoryv1.RejectionReason{rLimits}},
		{"F33 negative model_credit", func(f *fixture, _ *testing.T) {
			f.req.Limits = &factoryv1.SpendLimits{ModelCreditMicros: -1}
		}, []factoryv1.RejectionReason{rLimits}},
		{"F14 active item is still in flight", func(f *fixture, t *testing.T) {
			f.putItem(t, "items/other", factoryv1.Item_STATE_PUBLISHED, "")
			f.putPilotState(t, &factoryv1.PilotState{ActiveItem: "items/other"})
		}, []factoryv1.RejectionReason{rCapacity}},
		{"F14 finished active item still holds the slot", func(f *fixture, t *testing.T) {
			f.putItem(t, "items/other", factoryv1.Item_STATE_PARKED, "")
			f.putPilotState(t, &factoryv1.PilotState{ActiveItem: "items/other", Slot: &factoryv1.PilotState_Slot{Item: "items/other", Epoch: 1}})
		}, []factoryv1.RejectionReason{rCapacity}},
		{"F16 K = 1 PR already ready", func(f *fixture, t *testing.T) {
			f.putItem(t, "items/ready", factoryv1.Item_STATE_READY, headSHA)
		}, []factoryv1.RejectionReason{rCapacity}},
		{"F33 duplicate (repository, issue)", func(f *fixture, t *testing.T) {
			if _, err := f.store.Store.Put(context.Background(), intake.IndexName(owner, repo, issueNo), []byte("items/earlier"), 0); err != nil {
				t.Fatal(err)
			}
		}, []factoryv1.RejectionReason{rDuplicate}},
		{"F35 watcher ownership label", func(f *fixture, _ *testing.T) {
			i := f.issue()
			i.Labels = append(i.Labels, intake.DefaultFleetOwnerLabel)
			f.setIssue(i)
		}, []factoryv1.RejectionReason{rOwnedElsewhere}},
		{"F35 watcher branch exists", func(f *fixture, _ *testing.T) {
			f.reader.Branches[github.BranchKey(owner, repo, "fleet-pilot/42")] = true
		}, []factoryv1.RejectionReason{rOwnedElsewhere}},
		{"every fault at once, each reason once, in contract order", func(f *fixture, t *testing.T) {
			i := f.issue()
			i.State = github.IssueStateClosed
			i.Body = "no form"
			i.Labels = []string{intake.DefaultFleetOwnerLabel}
			f.setIssue(i)
			f.req.ModelKey = nil
			f.deps.TenantDecided = func(context.Context, string) (bool, error) { return false, nil }
			f.req.Limits = &factoryv1.SpendLimits{TotalMicros: 1}
			f.putItem(t, "items/other", factoryv1.Item_STATE_READY, headSHA)
			f.putPilotState(t, &factoryv1.PilotState{ActiveItem: "items/other"})
			if _, err := f.store.Store.Put(context.Background(), intake.IndexName(owner, repo, issueNo), []byte("items/earlier"), 0); err != nil {
				t.Fatal(err)
			}
			f.reader.Branches[github.BranchKey(owner, repo, "fleet-pilot/42")] = true
		}, []factoryv1.RejectionReason{rIssueNotOpen, rFormMissing, rLabelMissing, rModelKey, rTenantPolicy, rLimits, rCapacity, rDuplicate, rOwnedElsewhere}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			f := newFixture()
			tc.fault(f, t)
			before := f.names(t, "")

			// Act
			decision, item, err := f.admit(t)

			// Assert
			if err != nil {
				t.Fatalf("Admit: %v", err)
			}
			if item != nil {
				t.Fatalf("item = %v, want nil", item)
			}
			if decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED {
				t.Fatalf("outcome = %v, want REJECTED", decision.GetOutcome())
			}
			if !reasonsEqual(decision.GetReasons(), tc.want) {
				t.Fatalf("reasons = %v, want %v", decision.GetReasons(), tc.want)
			}
			if !decision.GetDecideTime().AsTime().Equal(fixedNow) {
				t.Fatalf("decide_time = %v, want %v", decision.GetDecideTime().AsTime(), fixedNow)
			}
			after := f.names(t, "")
			if len(after) != len(before)+1 {
				t.Fatalf("objects after rejection = %v, want only a decision added to %v", after, before)
			}
			if !proto.Equal(decodeDecision(t, f.store, intake.DecisionName("item-1")), decision) {
				t.Fatalf("recorded decision differs from the returned one")
			}
			if _, _, err := f.store.Get(context.Background(), "items/item-1"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("an item was written on rejection: %v", err)
			}
		})
	}
}

// The admission path (FR-005a): the Item exists, with the facts the
// contract names, before anything that could create a job.
func TestAdmitWritesItemIndexStateAndDecision(t *testing.T) {
	// Arrange
	f := newFixture()

	// Act
	decision, item, err := f.admit(t)

	// Assert
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || decision.GetItem() != "items/item-1" || len(decision.GetReasons()) != 0 {
		t.Fatalf("decision = %v", decision)
	}
	want := &factoryv1.Item{
		Name:  "items/item-1",
		State: factoryv1.Item_STATE_ADMITTED,
		Owner: factoryv1.Item_OWNER_FACTORY,
		Epoch: 0,
		Request: &factoryv1.IntakeRequest{
			Repository:  owner + "/" + repo,
			IssueNumber: issueNo,
			Label:       optIn,
			ModelKey:    &factoryv1.SecretReference{Secret: allowedKey, Version: "latest"},
			Requester:   "operator@jumpbox",
			Limits: &factoryv1.SpendLimits{
				TotalMicros: intake.DefaultTotalMicros, PerAttemptMicros: intake.DefaultPerAttemptMicros, ModelCreditMicros: intake.DefaultModelCreditMicros,
			},
		},
		BaseSha:         headSHA,
		Branch:          "factory/item-1",
		CreateTime:      decision.GetDecideTime(),
		UpdateTime:      decision.GetDecideTime(),
		IssueBodySha256: sha256Hex([]byte(goodBody)),
		SpecPath:        specPath,
		SpecSha256:      sha256Hex(specBytes),
	}
	if !proto.Equal(item, want) {
		t.Fatalf("item =\n%v\nwant\n%v", item, want)
	}
	stored, _, err := f.store.Get(context.Background(), "items/item-1")
	if err != nil {
		t.Fatalf("stored item: %v", err)
	}
	storedItem := &factoryv1.Item{}
	if err := proto.Unmarshal(stored, storedItem); err != nil || !proto.Equal(storedItem, item) {
		t.Fatalf("stored item differs: %v %v", err, storedItem)
	}
	index, _, err := f.store.Get(context.Background(), intake.IndexName(owner, repo, issueNo))
	if err != nil || string(index) != "items/item-1" {
		t.Fatalf("index = %q, %v", index, err)
	}
	stateData, _, err := f.store.Get(context.Background(), intake.PilotStateName)
	if err != nil {
		t.Fatalf("pilot state: %v", err)
	}
	state := &factoryv1.PilotState{}
	if err := proto.Unmarshal(stateData, state); err != nil || state.GetActiveItem() != "items/item-1" {
		t.Fatalf("pilot state = %v, %v", state, err)
	}
	if !proto.Equal(decodeDecision(t, f.store, "decisions/item-1"), decision) {
		t.Fatalf("recorded decision differs from the returned one")
	}
	if f.req.Limits != nil {
		t.Fatalf("the caller's request was mutated")
	}
}

func TestAdmitPreservesExplicitLimitsAndFillsAbsentFields(t *testing.T) {
	// Arrange
	f := newFixture()
	f.req.Limits = &factoryv1.SpendLimits{TotalMicros: 10_000_000, ModelCreditMicros: 1_000_000}
	f.putPilotState(t, &factoryv1.PilotState{ReservedMicros: 7})

	// Act
	_, item, err := f.admit(t)

	// Assert
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	got := item.GetRequest().GetLimits()
	if got.GetTotalMicros() != 10_000_000 || got.GetPerAttemptMicros() != intake.DefaultPerAttemptMicros || got.GetModelCreditMicros() != 1_000_000 {
		t.Fatalf("limits = %v", got)
	}
	stateData, _, _ := f.store.Get(context.Background(), intake.PilotStateName)
	state := &factoryv1.PilotState{}
	if err := proto.Unmarshal(stateData, state); err != nil || state.GetReservedMicros() != 7 || state.GetActiveItem() != "items/item-1" {
		t.Fatalf("pilot state lost fields: %v %v", state, err)
	}
}

// F32: a literal key in `requester` is redacted from the recorded request.
func TestAdmitRedactsKeyShapedRequester(t *testing.T) {
	// Arrange
	openrouter := "sk-or-" + strings.Repeat("a1", 10)
	hexToken := strings.Repeat("0123456789abcdef", 2)
	cases := []struct{ name, requester, want string }{
		{"openrouter key", "router " + openrouter + " end", "router " + intake.Redacted + " end"},
		{"32 hex characters", "token: " + hexToken, "token: " + intake.Redacted},
		{"padding joins the run", "token=" + hexToken, intake.Redacted},
		{"two keys", openrouter + " " + hexToken, intake.Redacted + " " + intake.Redacted},
		{"plain identifier", "operator@jumpbox", "operator@jumpbox"},
		{"short token", "sk-or-short", "sk-or-short"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture()
			f.req.Requester = tc.requester

			// Act
			_, item, err := f.admit(t)

			// Assert
			if err != nil {
				t.Fatalf("Admit: %v", err)
			}
			if got := item.GetRequest().GetRequester(); got != tc.want {
				t.Fatalf("requester = %q, want %q", got, tc.want)
			}
			if f.req.GetRequester() != tc.requester {
				t.Fatalf("the caller's request was mutated")
			}
		})
	}
}

func TestDecideWritesNothing(t *testing.T) {
	// Arrange
	f := newFixture()

	// Act
	decision, err := intake.Decide(context.Background(), f.req, f.cfg, f.deps)
	_, decideErr := intake.Decide(context.Background(), nil, f.cfg, f.deps)

	// Assert
	if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || decision.GetItem() != "" {
		t.Fatalf("decision = %v, %v", decision, err)
	}
	if names := f.names(t, ""); len(names) != 0 {
		t.Fatalf("Decide wrote %v", names)
	}
	if !errors.Is(decideErr, intake.ErrInvalidRequest) {
		t.Fatalf("nil request err = %v", decideErr)
	}
}

// Two fences between evaluation and the writes: the index (a second
// admission of the same issue) and the pilot state CAS.
func TestAdmitFencesAfterEvaluation(t *testing.T) {
	cases := []struct {
		name   string
		race   func(f *fixture) func(name string)
		want   []factoryv1.RejectionReason
		errHas string
	}{
		{"index created concurrently", func(f *fixture) func(string) {
			return func(name string) {
				if name == intake.IndexName(owner, repo, issueNo) {
					_, _ = f.store.Store.Put(context.Background(), name, []byte("items/other"), 0)
				}
			}
		}, []factoryv1.RejectionReason{rDuplicate}, ""},
		{"slot taken concurrently", func(f *fixture) func(string) {
			return func(name string) {
				if name == intake.PilotStateName {
					other, _ := proto.Marshal(&factoryv1.Item{Name: "items/other", State: factoryv1.Item_STATE_ADMITTED})
					_, _ = f.store.Store.Put(context.Background(), "items/other", other, 0)
					data, _ := proto.Marshal(&factoryv1.PilotState{ActiveItem: "items/other"})
					_, _ = f.store.Store.Put(context.Background(), name, data, 0)
				}
			}
		}, []factoryv1.RejectionReason{rCapacity}, ""},
		{"pilot state generation moves once", func(f *fixture) func(string) {
			bumped := false
			return func(name string) {
				if name == intake.PilotStateName && !bumped {
					bumped = true
					_, _ = f.store.Store.Put(context.Background(), name, nil, 0)
				}
			}
		}, nil, ""},
		{"pilot state generation moves every time", func(f *fixture) func(string) {
			return func(name string) {
				if name == intake.PilotStateName {
					_, gen, _ := f.store.Store.Get(context.Background(), name)
					_, _ = f.store.Store.Put(context.Background(), name, nil, gen)
				}
			}
		}, nil, "changed under every CAS attempt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			f := newFixture()
			f.store.beforePut = tc.race(f)

			// Act
			decision, item, err := f.admit(t)

			// Assert
			switch {
			case tc.errHas != "":
				if err == nil || !strings.Contains(err.Error(), tc.errHas) {
					t.Fatalf("err = %v, want containing %q", err, tc.errHas)
				}
				if names := f.names(t, "items/"); len(names) != 0 {
					t.Fatalf("items left behind: %v", names)
				}
				if names := f.names(t, "index/"); len(names) != 0 {
					t.Fatalf("index left behind: %v", names)
				}
			case tc.want != nil:
				if err != nil || item != nil || !reasonsEqual(decision.GetReasons(), tc.want) {
					t.Fatalf("decision=%v item=%v err=%v, want reasons %v", decision, item, err, tc.want)
				}
				if _, _, err := f.store.Get(context.Background(), "items/item-1"); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("item left behind after rejection: %v", err)
				}
			default:
				if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item == nil {
					t.Fatalf("decision=%v item=%v err=%v, want admitted", decision, item, err)
				}
			}
		})
	}
}

func TestAdmitReturnsDependencyErrors(t *testing.T) {
	index := intake.IndexName(owner, repo, issueNo)
	cases := []struct {
		name  string
		fault func(f *fixture)
	}{
		{"installation lookup fails", func(f *fixture) { f.reader.Errors[github.MethodInstallationForRepository] = errBoom }},
		{"issue lookup fails", func(f *fixture) { f.reader.Errors[github.MethodIssue] = errBoom }},
		{"branch lookup fails", func(f *fixture) { f.reader.Errors[github.MethodBranchExists] = errBoom }},
		{"default branch head fails", func(f *fixture) { f.reader.Errors[github.MethodDefaultBranchHead] = errBoom }},
		{"default branch head unknown", func(f *fixture) { delete(f.reader.Heads, github.RepositoryKey(owner, repo)) }},
		{"pilot state read fails", func(f *fixture) { f.store.getErr[intake.PilotStateName] = errBoom }},
		{"pilot state undecodable", func(f *fixture) {
			_, _ = f.store.Store.Put(context.Background(), intake.PilotStateName, []byte{0xff, 0xff, 0xff}, 0)
		}},
		{"index read fails", func(f *fixture) { f.store.getErr[index] = errBoom }},
		{"tenant policy unreadable", func(f *fixture) {
			f.deps.TenantDecided = func(context.Context, string) (bool, error) { return false, errBoom }
		}},
		{"item listing fails", func(f *fixture) { f.store.listErr = errBoom }},
		{"an item record is unreadable", func(f *fixture) {
			_, _ = f.store.Store.Put(context.Background(), "items/other", nil, 0)
			f.store.getErr["items/other"] = errBoom
		}},
		{"an item record is undecodable", func(f *fixture) {
			_, _ = f.store.Store.Put(context.Background(), "items/other", []byte{0xff, 0xff, 0xff}, 0)
		}},
		{"item write fails", func(f *fixture) { f.store.putErr["items/item-1"] = errBoom }},
		{"item id already taken", func(f *fixture) {
			_, _ = f.store.Store.Put(context.Background(), "items/item-1", nil, 0)
		}},
		{"index write fails", func(f *fixture) { f.store.putErr[index] = errBoom }},
		{"pilot state write fails", func(f *fixture) { f.store.putErr[intake.PilotStateName] = errBoom }},
		{"decision write fails", func(f *fixture) { f.store.putErr["decisions/item-1"] = errBoom }},
		{"decision id already taken", func(f *fixture) {
			_, _ = f.store.Store.Put(context.Background(), "decisions/item-1", nil, 0)
		}},
		{"issue body write fails", func(f *fixture) { f.store.putErr["items/item-1/issue.md"] = errBoom }},
		{"spec write fails", func(f *fixture) { f.store.putErr["items/item-1/spec.md"] = errBoom }},
		{"spec rollback fails", func(f *fixture) {
			f.store.putErr[index] = errBoom
			f.store.deleteErr["items/item-1/spec.md"] = errBoom
		}},
		{"issue body rollback fails", func(f *fixture) {
			f.store.putErr[index] = errBoom
			f.store.deleteErr["items/item-1/issue.md"] = errBoom
		}},
		{"item rollback fails", func(f *fixture) {
			f.store.putErr[index] = errBoom
			f.store.deleteErr["items/item-1"] = errBoom
		}},
		{"index rollback fails", func(f *fixture) {
			f.store.putErr[intake.PilotStateName] = errBoom
			f.store.deleteErr[index] = errBoom
		}},
		{"item read back fails", func(f *fixture) {
			f.store.beforePut = func(name string) {
				if name == "decisions/item-1" {
					f.store.getErr["items/item-1"] = errBoom
				}
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			f := newFixture()
			tc.fault(f)

			// Act
			decision, item, err := f.admit(t)

			// Assert
			if err == nil {
				t.Fatalf("Admit returned decision=%v item=%v, want an error", decision, item)
			}
			if decision != nil || item != nil {
				t.Fatalf("Admit returned decision=%v item=%v alongside %v", decision, item, err)
			}
		})
	}
}

func TestAdmitRejectsCallerMistakes(t *testing.T) {
	cases := []struct {
		name  string
		fault func(f *fixture)
		want  error
	}{
		{"nil request", func(f *fixture) { f.req = nil }, intake.ErrInvalidRequest},
		{"repository without owner", func(f *fixture) { f.req.Repository = "platform" }, intake.ErrInvalidRequest},
		{"repository with empty owner", func(f *fixture) { f.req.Repository = "/platform" }, intake.ErrInvalidRequest},
		{"repository with empty name", func(f *fixture) { f.req.Repository = "example-partner/" }, intake.ErrInvalidRequest},
		{"repository with three parts", func(f *fixture) { f.req.Repository = "a/b/c" }, intake.ErrInvalidRequest},
		{"issue number zero", func(f *fixture) { f.req.IssueNumber = 0 }, intake.ErrInvalidRequest},
		{"config without owner label", func(f *fixture) { f.cfg.FleetOwnerLabel = "" }, intake.ErrInvalidConfig},
		{"config without branch prefix", func(f *fixture) { f.cfg.FleetBranchPrefix = "" }, intake.ErrInvalidConfig},
		{"config with K = 0", func(f *fixture) { f.cfg.MaxReadyPRs = 0 }, intake.ErrInvalidConfig},
		{"config without marker", func(f *fixture) { f.cfg.FormMarker = "" }, intake.ErrInvalidConfig},
		{"config without spec path", func(f *fixture) { f.cfg.SpecPath = "" }, intake.ErrInvalidConfig},
		{"config with unordered limits", func(f *fixture) { f.cfg.Limits.ModelCreditMicros = f.cfg.Limits.TotalMicros + 1 }, intake.ErrInvalidConfig},
		{"deps without reader", func(f *fixture) { f.deps.Reader = nil }, intake.ErrInvalidDeps},
		{"deps without store", func(f *fixture) { f.deps.Store = nil }, intake.ErrInvalidDeps},
		{"deps without clock", func(f *fixture) { f.deps.Now = nil }, intake.ErrInvalidDeps},
		{"deps without id source", func(f *fixture) { f.deps.NewItemID = nil }, intake.ErrInvalidDeps},
		{"deps without spec bytes", func(f *fixture) { f.deps.SpecBytes = nil }, intake.ErrInvalidDeps},
		{"deps without tenant policy check", func(f *fixture) { f.deps.TenantDecided = nil }, intake.ErrInvalidDeps},
		{"id outside the resource pattern", func(f *fixture) { f.deps.NewItemID = func() string { return "Item_1" } }, intake.ErrInvalidDeps},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			f := newFixture()
			tc.fault(f)

			// Act
			_, _, err := f.admit(t)

			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if names := f.names(t, ""); len(names) != 0 {
				t.Fatalf("a caller mistake wrote %v", names)
			}
		})
	}
}

func TestDefaultConfigIsValidOnceCompleted(t *testing.T) {
	// Arrange
	cfg := intake.DefaultConfig()

	// Act
	incompleteErr := cfg.Validate()
	cfg.SpecPath = specPath
	completeErr := cfg.Validate()

	// Assert
	if !errors.Is(incompleteErr, intake.ErrInvalidConfig) {
		t.Fatalf("incomplete config err = %v", incompleteErr)
	}
	if completeErr != nil {
		t.Fatalf("complete config err = %v", completeErr)
	}
	if cfg.Limits.TotalMicros != 25_000_000 || cfg.Limits.PerAttemptMicros != 5_000_000 || cfg.Limits.ModelCreditMicros != 3_000_000 {
		t.Fatalf("D10 limits = %+v", cfg.Limits)
	}
}

// Property: for every valid request the written Item round-trips through
// the store and its recorded limits satisfy model_credit ≤ per_attempt ≤
// total within the pilot limits, whether the request named limits or not.
func TestAdmitRoundTripsValidRequests(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// Arrange
		f := newFixture()
		name := rapid.StringMatching(`^[a-z][a-z0-9-]{0,11}$`)
		o, r := name.Draw(t, "owner"), name.Draw(t, "repo")
		n := rapid.Int64Range(1, 1_000_000).Draw(t, "issue")
		label := rapid.StringMatching(`^[a-z]{1,10}$`).Draw(t, "label")
		f.cfg.OptInLabel = ""
		f.cfg.AllowedModelKeys = []string{allowedKey, otherKey}
		f.reader.Installations[github.RepositoryKey(o, r)] = 1
		head := rapid.StringMatching(`^[0-9a-f]{40}$`).Draw(t, "head")
		f.reader.Heads[github.RepositoryKey(o, r)] = head
		f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
			o + "/" + r: {
				Repository:   o + "/" + r,
				PinnedCommit: head,
				ConfigSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
				DeclaredGates: []runner.GateDefinition{
					{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
				},
			},
		}
		f.reader.Issues[github.IssueKey(o, r, n)] = github.Issue{Number: n, State: github.IssueStateOpen, Body: goodBody, Labels: []string{label}}
		f.req = &factoryv1.IntakeRequest{
			Repository:  o + "/" + r,
			IssueNumber: n,
			Label:       label,
			ModelKey:    &factoryv1.SecretReference{Secret: rapid.SampledFrom(f.cfg.AllowedModelKeys).Draw(t, "key")},
			Requester:   rapid.String().Draw(t, "requester"),
		}
		if rapid.Bool().Draw(t, "limits") {
			total := rapid.Int64Range(1, f.cfg.Limits.TotalMicros).Draw(t, "total")
			per := rapid.Int64Range(1, min(total, f.cfg.Limits.PerAttemptMicros)).Draw(t, "per")
			credit := rapid.Int64Range(1, min(per, f.cfg.Limits.ModelCreditMicros)).Draw(t, "credit")
			f.req.Limits = &factoryv1.SpendLimits{TotalMicros: total, PerAttemptMicros: per, ModelCreditMicros: credit}
		}

		// Act
		decision, item, err := intake.Admit(context.Background(), f.req, f.cfg, f.deps)

		// Assert
		if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED {
			t.Fatalf("decision=%v err=%v", decision, err)
		}
		data, _, err := f.store.Get(context.Background(), item.GetName())
		if err != nil {
			t.Fatalf("stored item: %v", err)
		}
		stored := &factoryv1.Item{}
		if err := proto.Unmarshal(data, stored); err != nil || !proto.Equal(stored, item) {
			t.Fatalf("round trip: %v\n%v\n%v", err, stored, item)
		}
		l := stored.GetRequest().GetLimits()
		if !(0 < l.GetModelCreditMicros() && l.GetModelCreditMicros() <= l.GetPerAttemptMicros() && l.GetPerAttemptMicros() <= l.GetTotalMicros() && l.GetTotalMicros() <= f.cfg.Limits.TotalMicros) {
			t.Fatalf("stored limits unordered: %v", l)
		}
		if stored.GetBranch() != "factory/item-1" || stored.GetBaseSha() != f.reader.Heads[github.RepositoryKey(o, r)] || stored.GetEpoch() != 0 {
			t.Fatalf("stored item facts: %v", stored)
		}
	})
}

// B3: capacity is computed from the item records. A finished (MERGED or
// PARKED) or missing active item is free and replaced in the admitting CAS;
// K counts only items in READY with a ready_sha.
func TestAdmitFreesCapacityFromItemRecords(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fixture, t *testing.T)
	}{
		{"active item merged", func(f *fixture, t *testing.T) {
			f.putItem(t, "items/done", factoryv1.Item_STATE_MERGED, "")
			f.putPilotState(t, &factoryv1.PilotState{ActiveItem: "items/done"})
		}},
		{"active item parked", func(f *fixture, t *testing.T) {
			f.putItem(t, "items/done", factoryv1.Item_STATE_PARKED, "")
			f.putPilotState(t, &factoryv1.PilotState{ActiveItem: "items/done"})
		}},
		{"active item record missing", func(f *fixture, t *testing.T) {
			f.putPilotState(t, &factoryv1.PilotState{ActiveItem: "items/ghost"})
		}},
		{"READY without ready_sha and other states do not count toward K", func(f *fixture, t *testing.T) {
			f.putItem(t, "items/a", factoryv1.Item_STATE_READY, "")
			f.putItem(t, "items/b", factoryv1.Item_STATE_MERGED, headSHA)
			f.putItem(t, "items/c", factoryv1.Item_STATE_PARKED, headSHA)
			if _, err := f.store.Store.Put(context.Background(), "items/a/jobs/1", []byte("not an item"), 0); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			f := newFixture()
			tc.setup(f, t)

			// Act
			decision, item, err := f.admit(t)

			// Assert
			if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item == nil {
				t.Fatalf("decision=%v item=%v err=%v, want admitted", decision, item, err)
			}
			data, _, err := f.store.Get(context.Background(), intake.PilotStateName)
			state := &factoryv1.PilotState{}
			if err != nil || proto.Unmarshal(data, state) != nil || state.GetActiveItem() != item.GetName() {
				t.Fatalf("active_item %q, want %q (err %v)", state.GetActiveItem(), item.GetName(), err)
			}
		})
	}
}

// B3 end to end at intake: once the first admitted item reaches MERGED a
// second issue is admitted, and its admission replaces active_item.
func TestSecondItemAdmittedAfterTheFirstMerges(t *testing.T) {
	// Arrange
	f := newFixture()
	_, first, err := f.admit(t)
	if err != nil || first == nil {
		t.Fatalf("first admission: %v", err)
	}
	f.req.IssueNumber = issueNo + 1
	second := f.issue()
	second.Number = issueNo + 1
	f.reader.Issues[github.IssueKey(owner, repo, issueNo+1)] = second
	if d, _, _ := f.admit(t); d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED {
		t.Fatalf("second admission while the first is in flight: %v", d)
	}
	f.putItem(t, first.GetName(), factoryv1.Item_STATE_MERGED, "")

	// Act
	decision, item, err := f.admit(t)

	// Assert
	if err != nil || decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item.GetName() == first.GetName() {
		t.Fatalf("decision=%v item=%v err=%v", decision, item, err)
	}
}

// The admitted issue body is written to the state bucket, create-only, as
// exactly the bytes issue_body_sha256 hashes; a refused admission rolls it
// back with the item.
func TestAdmitRecordsTheIssueBody(t *testing.T) {
	// Arrange
	f := newFixture()

	// Act
	_, item, err := f.admit(t)

	// Assert
	if err != nil || item == nil {
		t.Fatalf("admit: %v", err)
	}
	body, _, err := f.store.Get(context.Background(), intake.IssueName(item.GetName()))
	if err != nil || string(body) != goodBody || sha256Hex(body) != item.GetIssueBodySha256() {
		t.Fatalf("issue body %q (%v), want the admitted bytes hashing to %s", body, err, item.GetIssueBodySha256())
	}
	g := newFixture()
	g.store.putErr[intake.PilotStateName] = errBoom
	if _, _, err := g.admit(t); err == nil {
		t.Fatal("want the pilot state failure")
	}
	if _, _, err := g.store.Get(context.Background(), intake.IssueName("items/item-1")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("issue body left after rollback: %v", err)
	}
}

// The admitted spec is written to the state bucket, create-only, as
// exactly the bytes spec_sha256 hashes (Blocker 3): the controller delivers
// this copy, never the one in its own image. A refused admission rolls it
// back with the item.
func TestAdmitRecordsTheSpec(t *testing.T) {
	// Arrange
	f := newFixture()

	// Act
	_, item, err := f.admit(t)

	// Assert
	if err != nil || item == nil {
		t.Fatalf("admit: %v", err)
	}
	spec, _, err := f.store.Get(context.Background(), intake.SpecName(item.GetName()))
	if err != nil || sha256Hex(spec) != item.GetSpecSha256() {
		t.Fatalf("spec %q (%v), want the admitted bytes hashing to %s", spec, err, item.GetSpecSha256())
	}
	g := newFixture()
	g.store.putErr[intake.PilotStateName] = errBoom
	if _, _, err := g.admit(t); err == nil {
		t.Fatal("want the pilot state failure")
	}
	if _, _, err := g.store.Get(context.Background(), intake.SpecName("items/item-1")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("spec left after rollback: %v", err)
	}
}

func testR2MissingTaskSpecScope(t *testing.T) {
	f := newFixture()
	f.cfg.SpecPath = "specs/test-task.md"
	f.deps.SpecBytes = []byte("# No scope\n")

	d, item, err := intake.Admit(context.Background(), f.req, f.cfg, f.deps)
	if err == nil {
		t.Fatalf("want error for missing-task-spec-scope; got d=%v item=%v", d, item)
	}
	if item != nil {
		t.Fatalf("returned item %v; want nil", item)
	}
	items, listErr := f.store.List(context.Background(), "items/")
	if listErr != nil {
		t.Fatalf("store.List: %v", listErr)
	}
	if len(items) != 0 {
		t.Fatalf("durable item written (%v); want 0 item records", items)
	}
}

func testR2InvalidIssueScope(t *testing.T) {
	f := newFixture()
	issue := f.issue()
	issue.Body = strings.ReplaceAll(issue.Body, "- internal/thing/", "- ../outside/")
	f.setIssue(issue)

	d, item, err := intake.Admit(context.Background(), f.req, f.cfg, f.deps)
	if err != nil {
		t.Fatalf("unexpected err for invalid-issue-scope: %v", err)
	}
	if d.GetOutcome() == factoryv1.IntakeDecision_OUTCOME_ADMITTED {
		t.Fatalf("invalid input admitted: %v", d)
	}
	if item != nil {
		t.Fatalf("returned item %v; want nil", item)
	}
	items, listErr := f.store.List(context.Background(), "items/")
	if listErr != nil {
		t.Fatalf("store.List: %v", listErr)
	}
	if len(items) != 0 {
		t.Fatalf("durable item written (%v); want 0 item records", items)
	}
}

// TestR2AdmissionBoundaryNegativeControls verifies that intake.Admit fails closed
// and writes 0 item records when a custom task spec lacks Scope,
// or when an issue's Scope is invalid (e.g. ../outside/).
func TestR2AdmissionBoundaryNegativeControls(t *testing.T) {
	t.Run("missing-task-spec-scope", testR2MissingTaskSpecScope)
	t.Run("invalid-issue-scope", testR2InvalidIssueScope)
}

func testR5IntakeOrderedListFence(t *testing.T) {
	f := newFixture()
	issue := f.issue()
	issue.Body = "<!-- factory-issue-form: v1 -->\n" +
		"### Summary\nSome summary.\n\n" +
		"### Acceptance Criteria\n- [ ] done\n\n" +
		"1. ```\n   ### Scope\n   - secrets/\n   ```\n"
	f.setIssue(issue)
	d, item, err := f.admit(t)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected rejection for ordered-list code fence scope, got %v", d)
	}
	if !slices.Contains(d.GetReasons(), rFormMissing) {
		t.Fatalf("reasons = %v, want %v", d.GetReasons(), rFormMissing)
	}
}

func testR5IntakeGenericHTMLBlock(t *testing.T) {
	f := newFixture()
	issue := f.issue()
	issue.Body = "<!-- factory-issue-form: v1 -->\n" +
		"### Summary\nSome summary.\n\n" +
		"### Acceptance Criteria\n- [ ] done\n\n" +
		"<div>\n### Scope\n- secrets/\n## Next\n</div>\n"
	f.setIssue(issue)
	d, item, err := f.admit(t)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected rejection for generic HTML block scope, got %v", d)
	}
	if !slices.Contains(d.GetReasons(), rFormMissing) {
		t.Fatalf("reasons = %v, want %v", d.GetReasons(), rFormMissing)
	}
}

func testR5IntakeFencesFirst(t *testing.T) {
	f := newFixture()
	issue := f.issue()
	issue.Body = "<!-- factory-issue-form: v1 -->\n" +
		"### Summary\nExample:\n```\n<!--\n```\n\n" +
		"### Acceptance Criteria\n- [ ] done\n\n" +
		"### Scope\n- internal/thing/\n"
	f.setIssue(issue)
	d, item, err := f.admit(t)
	if err != nil || d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item == nil {
		t.Fatalf("expected admission for fenced comment, got d=%v err=%v", d, err)
	}

	f2 := newFixture()
	issue2 := f2.issue()
	issue2.Body = "<!-- factory-issue-form: v1 -->\n" +
		"### Summary\nExample:\n```\n<pre>\n```\n\n" +
		"### Acceptance Criteria\n- [ ] done\n\n" +
		"### Scope\n- internal/thing/\n"
	f2.setIssue(issue2)
	d2, item2, err2 := f2.admit(t)
	if err2 != nil || d2.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item2 == nil {
		t.Fatalf("expected admission for fenced <pre>, got d=%v err=%v", d2, err2)
	}
}

func testR5IntakeHTMLInProseAndCodeSpans(t *testing.T) {
	// Raw HTML tags in prose are refused under conservative refusal
	rejectedCases := []string{
		"A <preview> pane in summary",
		"We should add <script> support",
	}
	for _, summary := range rejectedCases {
		f := newFixture()
		issue := f.issue()
		issue.Body = "<!-- factory-issue-form: v1 -->\n" +
			"### Summary\n" + summary + "\n\n" +
			"### Acceptance Criteria\n- [ ] done\n\n" +
			"### Scope\n- internal/thing/\n"
		f.setIssue(issue)
		d, item, err := f.admit(t)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
			t.Fatalf("expected rejection for raw tag in prose %q, got d=%v", summary, d)
		}
	}

	// Code spans and fenced blocks enclosing HTML are admitted
	acceptedCases := []string{
		"Summary mentioning `<pre>` in a code span",
		"```html\n<script src=x></script>\n```",
		"A `<!--` comment in a code span",
	}
	for _, summary := range acceptedCases {
		f := newFixture()
		issue := f.issue()
		issue.Body = "<!-- factory-issue-form: v1 -->\n" +
			"### Summary\n" + summary + "\n\n" +
			"### Acceptance Criteria\n- [ ] done\n\n" +
			"### Scope\n- internal/thing/\n"
		f.setIssue(issue)
		d, item, err := f.admit(t)
		if err != nil || d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item == nil {
			t.Fatalf("expected admission for code-enclosed HTML %q, got d=%v err=%v", summary, d, err)
		}
	}
}

func testR5IntakeSummaryScopeHeading(t *testing.T) {
	// Summary contains ## Scope but form's ### Scope field is _No response_ -> rejected
	f := newFixture()
	issue := f.issue()
	issue.Body = "<!-- factory-issue-form: v1 -->\n" +
		"### Summary\nSome summary text.\n## Scope\n- secrets/\n\n" +
		"### Acceptance Criteria\n- [ ] done\n\n" +
		"### Scope\n_No response_\n"
	f.setIssue(issue)
	d, item, err := f.admit(t)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected rejection when ### Scope is _No response_, got %v", d)
	}
	if !slices.Contains(d.GetReasons(), rFormMissing) {
		t.Fatalf("reasons = %v, want %v", d.GetReasons(), rFormMissing)
	}

	// Having duplicate Scope sections (## Scope and ### Scope) is rejected
	f2 := newFixture()
	issue2 := f2.issue()
	issue2.Body = "<!-- factory-issue-form: v1 -->\n" +
		"### Summary\nSome summary text.\n## Scope\n- other/\n\n" +
		"### Acceptance Criteria\n- [ ] done\n\n" +
		"### Scope\n- internal/thing/\n"
	f2.setIssue(issue2)
	d2, item2, err2 := f2.admit(t)
	if err2 != nil {
		t.Fatalf("unexpected err: %v", err2)
	}
	if d2.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item2 != nil {
		t.Fatalf("expected rejection for duplicate Scope heading in form, got %v", d2)
	}

	// Clean form with unique Scope section is admitted
	f3 := newFixture()
	issue3 := f3.issue()
	issue3.Body = "<!-- factory-issue-form: v1 -->\n" +
		"### Summary\nSome summary text.\n\n" +
		"### Acceptance Criteria\n- [ ] done\n\n" +
		"### Scope\n- internal/thing/\n"
	f3.setIssue(issue3)
	d3, item3, err3 := f3.admit(t)
	if err3 != nil || d3.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item3 == nil {
		t.Fatalf("expected admission for clean form, got d=%v err=%v", d3, err3)
	}
}

func testR5IntakeSurfaceParserErrors(t *testing.T) {
	cases := []struct {
		name        string
		scopeEntry  string
		errFragment string
	}{
		{"traversal", "- ../outside/", "directory traversal not allowed"},
		{"globstar", "- docs/**/x.md", "recursive globstar ** not supported"},
		{"wildcard first segment", "- */*/*", "first path segment cannot contain wildcards"},
	}
	for _, tc := range cases {
		f := newFixture()
		issue := f.issue()
		issue.Body = "<!-- factory-issue-form: v1 -->\n" +
			"### Summary\nSome summary text.\n\n" +
			"### Acceptance Criteria\n- [ ] done\n\n" +
			"### Scope\n" + tc.scopeEntry + "\n"
		f.setIssue(issue)
		d, item, err := f.admit(t)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
			t.Fatalf("expected rejection for %s, got d=%v", tc.name, d)
		}
		if !slices.Contains(d.GetReasons(), rFormMissing) {
			t.Fatalf("reasons = %v, want %v", d.GetReasons(), rFormMissing)
		}
		if !strings.Contains(d.GetReason(), tc.errFragment) {
			t.Fatalf("decision.Reason = %q, want fragment %q", d.GetReason(), tc.errFragment)
		}
	}
}

func TestR5IntakeScopeFindings(t *testing.T) {
	t.Run("SF-BR4-SOL61-01 ordered list fence hides scope", testR5IntakeOrderedListFence)
	t.Run("SF-BR4-SOL61-02 generic html block hides scope", testR5IntakeGenericHTMLBlock)
	t.Run("SF-BR4-SOL61-03 fences first preserves valid scope", testR5IntakeFencesFirst)
	t.Run("SF-BR4-01 html in prose and code spans", testR5IntakeHTMLInProseAndCodeSpans)
	t.Run("SF-BR4-02 summary heading cannot satisfy empty scope field", testR5IntakeSummaryScopeHeading)
	t.Run("SF-BR4-04 surface parser error in decision reason", testR5IntakeSurfaceParserErrors)
}

func TestIntakeAdmit_RoutesThroughAdmitTargetRepo(t *testing.T) {
	// Case 1: Target repository not in allowlist
	f := newFixture()
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		"other/repo": {
			Repository:   "other/repo",
			PinnedCommit: headSHA,
			ConfigSHA256: strings.Repeat("a", 64),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	d, item, err := f.admit(t)
	if err != nil {
		t.Fatalf("expected structured rejection rather than runtime error, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected OUTCOME_REJECTED with nil item, got decision=%+v item=%+v", d, item)
	}
	if !strings.Contains(d.GetReason(), "target admission failed") {
		t.Fatalf("expected reason to contain 'target admission failed', got: %q", d.GetReason())
	}
	if !reasonsEqual(d.GetReasons(), []factoryv1.RejectionReason{factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE}) {
		t.Fatalf("expected REJECTION_REASON_OWNED_ELSEWHERE, got: %v", d.GetReasons())
	}

	// Case 2: Target repository pin mismatch
	f = newFixture()
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:   owner + "/" + repo,
			PinnedCommit: "1111111111111111111111111111111111111111",
			ConfigSHA256: strings.Repeat("a", 64),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	d, item, err = f.admit(t)
	if err != nil {
		t.Fatalf("expected structured rejection rather than runtime error, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected OUTCOME_REJECTED with nil item, got decision=%+v item=%+v", d, item)
	}
	if !strings.Contains(d.GetReason(), "target admission failed") {
		t.Fatalf("expected reason to contain 'target admission failed', got: %q", d.GetReason())
	}

	// Case 3: Target repository admitted
	f = newFixture()
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:   owner + "/" + repo,
			PinnedCommit: headSHA,
			ConfigSHA256: strings.Repeat("a", 64),
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	d, item, err = f.admit(t)
	if err != nil {
		t.Fatalf("expected admission to succeed, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item == nil {
		t.Fatalf("expected admitted item, got: decision=%+v item=%+v", d, item)
	}

	// Case 4: TargetAllowlist is nil -> fails closed with OUTCOME_REJECTED even for a well-formed target
	f = newFixture()
	f.req.Repository = "example-org/software-factory"
	f.reader.Installations[github.RepositoryKey("example-org", "software-factory")] = 1001
	f.reader.Issues[github.IssueKey("example-org", "software-factory", issueNo)] = github.Issue{
		Number: issueNo, State: github.IssueStateOpen, Body: goodBody, Labels: []string{"bug", optIn},
	}
	f.reader.Heads[github.RepositoryKey("example-org", "software-factory")] = strings.Repeat("b", 40)
	f.cfg.TargetAllowlist = nil
	d, item, err = f.admit(t)
	if err != nil {
		t.Fatalf("expected structured rejection rather than runtime error, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected OUTCOME_REJECTED with nil item, got decision=%+v item=%+v", d, item)
	}
	if !strings.Contains(d.GetReason(), "target admission failed") {
		t.Fatalf("expected reason to contain 'target admission failed', got: %q", d.GetReason())
	}
	if !reasonsEqual(d.GetReasons(), []factoryv1.RejectionReason{factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE}) {
		t.Fatalf("expected REJECTION_REASON_OWNED_ELSEWHERE, got: %v", d.GetReasons())
	}

	// Case 5: Descendant commit with orphan history (not an ancestor) is rejected
	f = newFixture()
	descendantSHA := "3333333333333333333333333333333333333333"
	f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:      owner + "/" + repo,
			PinnedCommit:    headSHA,
			ConfigSHA256:    strings.Repeat("a", 64),
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	f.cfg.TargetEvidence = fakeTargetEvidence{isAncestor: false, configHash: strings.Repeat("a", 64)}
	d, item, err = f.admit(t)
	if err != nil {
		t.Fatalf("expected structured rejection rather than runtime error, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected OUTCOME_REJECTED with nil item, got decision=%+v item=%+v", d, item)
	}
	if !strings.Contains(d.GetReason(), "orphan-history") {
		t.Fatalf("expected orphan-history in reason, got: %q", d.GetReason())
	}

	// Case 6: Descendant commit with changed config is rejected
	f = newFixture()
	f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:      owner + "/" + repo,
			PinnedCommit:    headSHA,
			ConfigSHA256:    strings.Repeat("a", 64),
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	f.cfg.TargetEvidence = fakeTargetEvidence{isAncestor: true, configHash: strings.Repeat("b", 64)}
	d, item, err = f.admit(t)
	if err != nil {
		t.Fatalf("expected structured rejection rather than runtime error, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected OUTCOME_REJECTED with nil item, got decision=%+v item=%+v", d, item)
	}
	if !strings.Contains(d.GetReason(), "changed-config") {
		t.Fatalf("expected changed-config in reason, got: %q", d.GetReason())
	}

	// Case 7: Valid descendant admitted through Reader's TargetRepoEvidence implementation
	f = newFixture()
	f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:      owner + "/" + repo,
			PinnedCommit:    headSHA,
			ConfigSHA256:    strings.Repeat("a", 64),
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	f.reader.Ancestry[owner+"/"+repo+":"+headSHA+":"+descendantSHA] = true
	f.reader.ConfigHashes[owner+"/"+repo+":"+descendantSHA] = strings.Repeat("a", 64)
	d, item, err = f.admit(t)
	if err != nil {
		t.Fatalf("expected valid descendant admission to succeed, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item == nil {
		t.Fatalf("expected admitted descendant, got decision=%+v item=%+v", d, item)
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

func TestIntakeAdmit_ValidDescendantWithEvidence(t *testing.T) {
	f := newFixture()
	descendantSHA := "3333333333333333333333333333333333333333"
	f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:      owner + "/" + repo,
			PinnedCommit:    headSHA,
			ConfigSHA256:    strings.Repeat("a", 64),
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	f.reader.Ancestry[owner+"/"+repo+":"+headSHA+":"+descendantSHA] = true
	f.reader.ConfigHashes[owner+"/"+repo+":"+descendantSHA] = strings.Repeat("a", 64)
	d, item, err := f.admit(t)
	if err != nil {
		t.Fatalf("expected admission to succeed, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || item == nil {
		t.Fatalf("expected admitted descendant, got decision=%+v item=%+v", d, item)
	}
}

func TestIntakeAdmit_RejectsDescendantOrphanHistory(t *testing.T) {
	f := newFixture()
	descendantSHA := "3333333333333333333333333333333333333333"
	f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:      owner + "/" + repo,
			PinnedCommit:    headSHA,
			ConfigSHA256:    strings.Repeat("a", 64),
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	f.cfg.TargetEvidence = fakeTargetEvidence{isAncestor: false, configHash: strings.Repeat("a", 64)}
	d, item, err := f.admit(t)
	if err != nil {
		t.Fatalf("expected structured rejection rather than runtime error, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected OUTCOME_REJECTED with nil item, got decision=%+v item=%+v", d, item)
	}
	if !strings.Contains(d.GetReason(), "orphan-history") {
		t.Fatalf("expected orphan-history in reason, got: %q", d.GetReason())
	}
}

func TestIntakeAdmit_RejectsDescendantChangedConfig(t *testing.T) {
	f := newFixture()
	descendantSHA := "3333333333333333333333333333333333333333"
	f.reader.Heads[github.RepositoryKey(owner, repo)] = descendantSHA
	f.cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		owner + "/" + repo: {
			Repository:      owner + "/" + repo,
			PinnedCommit:    headSHA,
			ConfigSHA256:    strings.Repeat("a", 64),
			AllowDescendant: true,
			DeclaredGates: []runner.GateDefinition{
				{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"},
			},
		},
	}
	f.cfg.TargetEvidence = fakeTargetEvidence{isAncestor: true, configHash: strings.Repeat("b", 64)}
	d, item, err := f.admit(t)
	if err != nil {
		t.Fatalf("expected structured rejection rather than runtime error, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected OUTCOME_REJECTED with nil item, got decision=%+v item=%+v", d, item)
	}
	if !strings.Contains(d.GetReason(), "changed-config") {
		t.Fatalf("expected changed-config in reason, got: %q", d.GetReason())
	}
}

func TestIntakeAdmit_NilTargetAllowlistRefusesAllowedRepo(t *testing.T) {
	f := newFixture()
	f.req.Repository = "example-org/software-factory"
	f.reader.Installations[github.RepositoryKey("example-org", "software-factory")] = 1001
	f.reader.Issues[github.IssueKey("example-org", "software-factory", issueNo)] = github.Issue{
		Number: issueNo, State: github.IssueStateOpen, Body: goodBody, Labels: []string{"bug", optIn},
	}
	f.reader.Heads[github.RepositoryKey("example-org", "software-factory")] = strings.Repeat("b", 40)
	f.cfg.TargetAllowlist = nil
	d, item, err := f.admit(t)
	if err != nil {
		t.Fatalf("expected structured rejection rather than runtime error, got: %v", err)
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED || item != nil {
		t.Fatalf("expected OUTCOME_REJECTED with nil item, got decision=%+v item=%+v", d, item)
	}
}
