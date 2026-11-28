// Package intake admits one GitHub issue into the factory or refuses it with
// machine-readable reasons.
//
// It is the executable form of specs/002-single-worker-batch-pilot/
// contracts/intake.md (FR-001 to FR-005a). Decide is pure given its
// dependencies: it reads through the GitHub port and the store and never
// writes, so every rejection path is a table test. Admit is Decide followed
// by the durable writes, in the order documented on Admit.
package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Defaults from the intake contract and D10 (USD 25 / 5 / 3).
const (
	DefaultFleetOwnerLabel   = "fleet-owner:pilot"
	DefaultFleetBranchPrefix = "fleet-pilot/"
	DefaultFormMarker        = "<!-- factory-issue-form: v1 -->"
	DefaultMaxReadyPRs       = 1
	DefaultTotalMicros       = 25_000_000
	DefaultPerAttemptMicros  = 5_000_000
	DefaultModelCreditMicros = 3_000_000
)

// PilotStateName is the object holding the PilotState record.
const PilotStateName = "pilot/state"

// Errors returned for a caller mistake rather than a rejection: a malformed
// request, config or dependency set is a bug in the caller, not a decision.
var (
	ErrInvalidRequest = errors.New("intake: invalid request")
	ErrInvalidConfig  = errors.New("intake: invalid config")
	ErrInvalidDeps    = errors.New("intake: invalid deps")
)

// PilotLimits are the pilot-wide spend ceilings (D10) a request's limits
// must stay within; they are also the defaults for absent limit fields.
type PilotLimits struct {
	TotalMicros       int64
	PerAttemptMicros  int64
	ModelCreditMicros int64
}

// Config is the controller's intake policy.
type Config struct {
	// OptInLabel, when set, is the only label a request may name; the
	// issue must carry it. Empty accepts whatever label the request names.
	OptInLabel string
	// FleetOwnerLabel marks an issue owned by the software-fleet watcher
	// (FR-004, X-02).
	FleetOwnerLabel string
	// FleetBranchPrefix is the watcher's branch prefix; a branch
	// `{prefix}{issue}` means the watcher owns the issue.
	FleetBranchPrefix string
	// AllowedModelKeys are the SecretReference resource names a request may
	// name as `model_key.secret` (FR-003).
	AllowedModelKeys []string
	// Limits are the pilot ceilings and defaults (FR-004).
	Limits PilotLimits
	// MaxReadyPRs is K: no admission while this many PRs are marked ready
	// (items in READY with a ready_sha, counted from the records).
	MaxReadyPRs int32
	// FormMarker is the hidden comment the factory issue form writes.
	FormMarker string
	// SpecPath is the repository path of the pinned specification every
	// admitted item works from (FR-005a).
	SpecPath string
	// TargetAllowlist, when set, is the factory-owned allowlist of target repositories (must not be nil or empty).
	TargetAllowlist map[string]runner.TargetRepoPolicy
	// TargetEvidence provides ancestry and configuration evidence when admitting descendant commits.
	TargetEvidence runner.TargetRepoEvidence
}

// DefaultConfig returns the contract's defaults. OptInLabel,
// AllowedModelKeys and SpecPath have no default: the caller sets them.
func DefaultConfig() Config {
	return Config{
		FleetOwnerLabel:   DefaultFleetOwnerLabel,
		FleetBranchPrefix: DefaultFleetBranchPrefix,
		Limits: PilotLimits{
			TotalMicros:       DefaultTotalMicros,
			PerAttemptMicros:  DefaultPerAttemptMicros,
			ModelCreditMicros: DefaultModelCreditMicros,
		},
		MaxReadyPRs: DefaultMaxReadyPRs,
		FormMarker:  DefaultFormMarker,
	}
}

// Validate reports the first thing wrong with the config.
func (c Config) Validate() error {
	switch {
	case c.FleetOwnerLabel == "":
		return fmt.Errorf("%w: FleetOwnerLabel is empty", ErrInvalidConfig)
	case c.FleetBranchPrefix == "":
		return fmt.Errorf("%w: FleetBranchPrefix is empty", ErrInvalidConfig)
	case c.MaxReadyPRs < 1:
		return fmt.Errorf("%w: MaxReadyPRs must be at least 1", ErrInvalidConfig)
	case c.FormMarker == "":
		return fmt.Errorf("%w: FormMarker is empty", ErrInvalidConfig)
	case c.SpecPath == "":
		return fmt.Errorf("%w: SpecPath is empty", ErrInvalidConfig)
	case !ordered(c.Limits.ModelCreditMicros, c.Limits.PerAttemptMicros, c.Limits.TotalMicros):
		return fmt.Errorf("%w: Limits must satisfy 0 < model_credit <= per_attempt <= total", ErrInvalidConfig)
	}
	return nil
}

// Deps are the injected dependencies. Now and NewItemID make Admit
// deterministic under test; SpecBytes are the bytes of Config.SpecPath at
// the controller's revision, hashed into every item (FR-005a).
type Deps struct {
	Reader    github.Reader
	Store     store.Store
	Now       func() time.Time
	NewItemID func() string
	SpecBytes []byte
	// TenantDecided reports whether the repository owner's tenant policy
	// is present and decided (publisher.DirPolicies.Decided over the
	// tenant policies the release bakes). false rejects the request with
	// TENANT_POLICY_UNDECIDED; an error is a dependency failure.
	TenantDecided func(ctx context.Context, owner string) (bool, error)
}

func (d Deps) validate() error {
	switch {
	case d.Reader == nil:
		return fmt.Errorf("%w: Reader is nil", ErrInvalidDeps)
	case d.Store == nil:
		return fmt.Errorf("%w: Store is nil", ErrInvalidDeps)
	case d.Now == nil:
		return fmt.Errorf("%w: Now is nil", ErrInvalidDeps)
	case d.NewItemID == nil:
		return fmt.Errorf("%w: NewItemID is nil", ErrInvalidDeps)
	case d.TenantDecided == nil:
		return fmt.Errorf("%w: TenantDecided is nil", ErrInvalidDeps)
	}
	return nil
}

// Object names, from data-model.md (*Records*) and the intake contract.

// ItemName is the item record's object name, `items/{item}`.
func ItemName(id string) string { return "items/" + id }

// DecisionName is the intake decision's object name, `decisions/{item}`.
func DecisionName(id string) string { return "decisions/" + id }

// BranchName is the branch the publisher owns for the item, `factory/{item}`.
func BranchName(id string) string { return "factory/" + id }

// IssueName is the admitted issue body, `items/{item}/issue.md` in the
// state bucket (create-only): exactly the bytes Item.issue_body_sha256
// hashes. The publisher reads it as publisher.IssueBodyName(item) and the
// controller delivers it to the worker as the task description.
func IssueName(item string) string { return item + "/issue.md" }

// SpecName is the admitted specification, `items/{item}/spec.md` in the
// state bucket (create-only): exactly the bytes Item.spec_sha256 hashes,
// read from the operator's checkout at admission. The controller delivers
// this copy to every attempt, so a controller released from another
// revision still hands the worker the spec the item was admitted under.
func SpecName(item string) string { return item + "/spec.md" }

// IndexName is the create-only object that makes (repository, issue)
// unique, `index/items/{owner}/{repo}/{issue}`.
func IndexName(owner, repo string, issue int64) string {
	return "index/items/" + owner + "/" + repo + "/" + strconv.FormatInt(issue, 10)
}

var itemIDPattern = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// Decide evaluates the request against the contract, in the contract's
// order, and returns the decision it would record. It writes nothing. Every
// applicable reason is collected so the caller learns everything that is
// wrong at once, except that APP_NOT_INSTALLED stops the evaluation: without
// the App nothing else can be read.
func Decide(ctx context.Context, req *factoryv1.IntakeRequest, cfg Config, deps Deps) (*factoryv1.IntakeDecision, error) {
	v, err := evaluate(ctx, req, cfg, deps)
	if err != nil {
		return nil, err
	}
	return v.decision(deps.Now()), nil
}

// Admit is Decide followed by the durable writes. On rejection it records
// `decisions/{id}` and nothing else. On admission it writes, in this order:
//
//  1. `items/{id}` (create-only): the Item in state ADMITTED, epoch 0, with
//     the redacted request, base_sha, branch, issue body hash and the
//     pinned spec hash. It exists before any job can be created (FR-005a).
//  2. `items/{id}/issue.md` (create-only): the issue body as admitted,
//     the bytes `issue_body_sha256` hashes (IssueName).
//  3. `items/{id}/spec.md` (create-only): the pinned specification as
//     admitted, the bytes `spec_sha256` hashes (SpecName).
//  4. `index/items/{owner}/{repo}/{issue}` (create-only): the uniqueness
//     fence. If it already exists the objects written in steps 1 to 3
//     are deleted and the request is rejected with DUPLICATE. Writing the
//     item first is safe for the single controller: an index entry always
//     names an item that exists, and a crash between the two leaves an item without an
//     index entry, which the next pass finds by prefix and reconciles
//     (F36); the reverse order could leave an index entry naming nothing,
//     which would refuse every later request for the issue forever.
//  5. `pilot/state` by compare-and-swap, setting active_item (create-only
//     when absent), which replaces a finished (MERGED or PARKED) or missing
//     active item. Capacity is re-checked against the generation read, so
//     a concurrent admission loses the CAS; the loser rolls back steps 1
//     to 4 and is rejected with CAPACITY.
//  6. `decisions/{id}` (create-only).
//
// The returned Item is the record written in step 1.
func checkSpecScope(specPath string, specBytes []byte) error {
	if path.Clean(specPath) == "specs/002-single-worker-batch-pilot/spec.md" {
		return nil
	}
	prefixes, err := fixture.ParseAllowedScopePrefixes(string(specBytes))
	if err != nil {
		return fmt.Errorf("intake: spec %s: %w", specPath, err)
	}
	if len(prefixes) == 0 {
		return fmt.Errorf("intake: spec %s: spec lacks a non-empty Scope section", specPath)
	}
	return nil
}

func writeOrReject(ctx context.Context, store store.Store, cfg Config, item *factoryv1.Item, v *verdict, specBytes []byte, id string, now time.Time) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	if err := write(ctx, store, cfg, item, v, specBytes); err != nil {
		if reason, ok := writeRejection(err); ok {
			v.reasons = append(v.reasons, reason)
			return v.record(ctx, store, id, now)
		}
		return nil, nil, err
	}
	v.item = item.GetName()
	return v.record(ctx, store, id, now)
}

func Admit(ctx context.Context, req *factoryv1.IntakeRequest, cfg Config, deps Deps) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	if len(deps.SpecBytes) == 0 {
		return nil, nil, fmt.Errorf("%w: SpecBytes is empty (FR-005a)", ErrInvalidDeps)
	}
	v, err := evaluate(ctx, req, cfg, deps)
	if err != nil {
		return nil, nil, err
	}
	if err := checkSpecScope(cfg.SpecPath, deps.SpecBytes); err != nil {
		return nil, nil, err
	}
	id := deps.NewItemID()
	if !itemIDPattern.MatchString(id) {
		return nil, nil, fmt.Errorf("%w: NewItemID returned %q, want %s", ErrInvalidDeps, id, itemIDPattern)
	}
	now := deps.Now()
	if len(v.reasons) > 0 {
		return v.record(ctx, deps.Store, id, now)
	}
	item, err := v.buildItem(ctx, cfg, deps, id, now)
	if err != nil {
		if len(v.reasons) > 0 {
			return v.record(ctx, deps.Store, id, now)
		}
		return nil, nil, err
	}
	return writeOrReject(ctx, deps.Store, cfg, item, v, deps.SpecBytes, id, now)
}

// verdict is what evaluate learns about a request.
type verdict struct {
	owner, repo string
	request     *factoryv1.IntakeRequest // redacted; limits filled
	issue       github.Issue
	issueFound  bool
	reasons     []factoryv1.RejectionReason
	reason      string
	item        string
}

func (v *verdict) add(reason factoryv1.RejectionReason) {
	if !slices.Contains(v.reasons, reason) {
		v.reasons = append(v.reasons, reason)
	}
}

func (v *verdict) decision(now time.Time) *factoryv1.IntakeDecision {
	d := &factoryv1.IntakeDecision{
		Outcome:    factoryv1.IntakeDecision_OUTCOME_ADMITTED,
		Item:       v.item,
		DecideTime: timestamppb.New(now),
	}
	if len(v.reasons) > 0 {
		d.Outcome = factoryv1.IntakeDecision_OUTCOME_REJECTED
		d.Reasons = v.reasons
		d.Reason = v.reason
	}
	return d
}

// record writes the decision (create-only) and returns it with the item,
// if any, so Admit has one exit.
func (v *verdict) record(ctx context.Context, s store.Store, id string, now time.Time) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	d := v.decision(now)
	data, err := proto.Marshal(d)
	if err != nil {
		return nil, nil, fmt.Errorf("intake: marshal decision: %w", err)
	}
	if _, err := s.Put(ctx, DecisionName(id), data, 0); err != nil {
		return nil, nil, fmt.Errorf("intake: record decision: %w", err)
	}
	var item *factoryv1.Item
	if v.item != "" {
		item, err = readItem(ctx, s, v.item)
		if err != nil {
			return nil, nil, err
		}
	}
	return d, item, nil
}

func readItem(ctx context.Context, s store.Store, name string) (*factoryv1.Item, error) {
	data, _, err := s.Get(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("intake: read item: %w", err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		return nil, fmt.Errorf("intake: decode item: %w", err)
	}
	return item, nil
}

func (v *verdict) buildItem(ctx context.Context, cfg Config, deps Deps, id string, now time.Time) (*factoryv1.Item, error) {
	head, err := deps.Reader.DefaultBranchHead(ctx, v.owner, v.repo)
	if err != nil {
		return nil, fmt.Errorf("intake: default branch head: %w", err)
	}
	repo := v.request.GetRepository()
	allowlist := cfg.TargetAllowlist
	if len(allowlist) == 0 {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE)
		if v.reason == "" {
			v.reason = "target admission failed: target allowlist is nil or empty"
		}
		return nil, errors.New("intake: target allowlist is nil or empty")
	}
	ev := cfg.TargetEvidence
	if ev == nil {
		if rEv, ok := deps.Reader.(runner.TargetRepoEvidence); ok {
			ev = rEv
		}
	}
	if _, err := runner.AdmitTargetRepo(repo, head, allowlist, ev); err != nil {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE)
		if v.reason == "" {
			v.reason = fmt.Sprintf("target admission failed: %v", err)
		}
		return nil, fmt.Errorf("intake: target admission failed: %w", err)
	}
	ts := timestamppb.New(now)
	return &factoryv1.Item{
		Name:            ItemName(id),
		Request:         v.request,
		State:           factoryv1.Item_STATE_ADMITTED,
		Owner:           factoryv1.Item_OWNER_FACTORY,
		Epoch:           0,
		BaseSha:         head,
		Branch:          BranchName(id),
		CreateTime:      ts,
		UpdateTime:      ts,
		IssueBodySha256: sha256Hex([]byte(v.issue.Body)),
		SpecPath:        cfg.SpecPath,
		SpecSha256:      sha256Hex(deps.SpecBytes),
	}, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// evaluate runs the checks in the contract's order.
func evaluate(ctx context.Context, req *factoryv1.IntakeRequest, cfg Config, deps Deps) (*verdict, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := deps.validate(); err != nil {
		return nil, err
	}
	owner, repo, err := splitRepository(req)
	if err != nil {
		return nil, err
	}
	v := &verdict{owner: owner, repo: repo, request: normalize(req, cfg)}
	if _, err := deps.Reader.InstallationForRepository(ctx, owner, repo); err != nil {
		if errors.Is(err, github.ErrNotInstalled) {
			v.add(factoryv1.RejectionReason_REJECTION_REASON_APP_NOT_INSTALLED)
			return v, nil
		}
		return nil, fmt.Errorf("intake: installation: %w", err)
	}
	for _, check := range checks {
		if err := check(ctx, v, cfg, deps); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func splitRepository(req *factoryv1.IntakeRequest) (owner, repo string, err error) {
	if req == nil {
		return "", "", fmt.Errorf("%w: nil request", ErrInvalidRequest)
	}
	owner, repo, ok := strings.Cut(req.GetRepository(), "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", fmt.Errorf("%w: repository %q is not owner/name", ErrInvalidRequest, req.GetRepository())
	}
	if req.GetIssueNumber() <= 0 {
		return "", "", fmt.Errorf("%w: issue_number %d is not positive", ErrInvalidRequest, req.GetIssueNumber())
	}
	return owner, repo, nil
}

// normalize is the recorded form of the request: a copy with any key-shaped
// value in `requester` redacted and absent limit fields filled from the
// pilot defaults, so the stored request states the limits the controller
// will actually reserve against.
func normalize(req *factoryv1.IntakeRequest, cfg Config) *factoryv1.IntakeRequest {
	out := proto.Clone(req).(*factoryv1.IntakeRequest)
	out.Requester = redact(out.GetRequester())
	limits := out.GetLimits()
	if limits == nil {
		limits = &factoryv1.SpendLimits{}
		out.Limits = limits
	}
	if limits.TotalMicros == 0 {
		limits.TotalMicros = cfg.Limits.TotalMicros
	}
	if limits.PerAttemptMicros == 0 {
		limits.PerAttemptMicros = cfg.Limits.PerAttemptMicros
	}
	if limits.ModelCreditMicros == 0 {
		limits.ModelCreditMicros = cfg.Limits.ModelCreditMicros
	}
	return out
}

// check is one step of the contract. It appends reasons to the verdict and
// returns an error only when a dependency failed.
type check func(ctx context.Context, v *verdict, cfg Config, deps Deps) error

// checks, in the contract's order (intake.md, *The contract, in order of
// checking*). APP_NOT_INSTALLED precedes them in evaluate.
var checks = []check{
	checkIssueOpen,
	checkIssueForm,
	checkOptInLabel,
	checkModelKey,
	checkTenantPolicy,
	checkLimits,
	checkCapacity,
	checkDuplicate,
	checkOwnership,
	checkTargetAdmission,
}

func checkIssueOpen(ctx context.Context, v *verdict, _ Config, deps Deps) error {
	issue, err := deps.Reader.Issue(ctx, v.owner, v.repo, v.request.GetIssueNumber())
	if errors.Is(err, github.ErrIssueNotFound) {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_ISSUE_NOT_OPEN)
		return nil
	}
	if err != nil {
		return fmt.Errorf("intake: issue: %w", err)
	}
	v.issue, v.issueFound = issue, true
	if issue.State != github.IssueStateOpen || issue.IsPullRequest {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_ISSUE_NOT_OPEN)
	}
	return nil
}

func checkIssueForm(_ context.Context, v *verdict, cfg Config, _ Deps) error {
	if v.issueFound {
		if err := ValidateForm(v.issue.Body, cfg.FormMarker); err != nil {
			v.add(factoryv1.RejectionReason_REJECTION_REASON_ISSUE_FORM_MISSING)
			if v.reason == "" {
				v.reason = err.Error()
			}
		}
	}
	return nil
}

func checkOptInLabel(_ context.Context, v *verdict, cfg Config, _ Deps) error {
	label := v.request.GetLabel()
	wrongLabel := label == "" || (cfg.OptInLabel != "" && label != cfg.OptInLabel)
	if wrongLabel || (v.issueFound && !slices.Contains(v.issue.Labels, label)) {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_OPT_IN_LABEL_MISSING)
	}
	return nil
}

func checkModelKey(_ context.Context, v *verdict, cfg Config, _ Deps) error {
	secret := v.request.GetModelKey().GetSecret()
	if secret == "" || !slices.Contains(cfg.AllowedModelKeys, secret) {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_MODEL_KEY_NOT_ALLOWED)
	}
	return nil
}

// checkTenantPolicy refuses an issue whose owner has no decided tenant
// policy: no attempt for it could be rendered or published, and refusing
// it here keeps the controller from parking an admitted item for a fault
// of the release (contracts/intake.md).
func checkTenantPolicy(ctx context.Context, v *verdict, _ Config, deps Deps) error {
	decided, err := deps.TenantDecided(ctx, v.owner)
	if err != nil {
		return fmt.Errorf("intake: tenant policy of %s: %w", v.owner, err)
	}
	if !decided {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_TENANT_POLICY_UNDECIDED)
	}
	return nil
}

func checkLimits(_ context.Context, v *verdict, cfg Config, _ Deps) error {
	l := v.request.GetLimits()
	within := l.GetTotalMicros() <= cfg.Limits.TotalMicros &&
		l.GetPerAttemptMicros() <= cfg.Limits.PerAttemptMicros &&
		l.GetModelCreditMicros() <= cfg.Limits.ModelCreditMicros
	if !ordered(l.GetModelCreditMicros(), l.GetPerAttemptMicros(), l.GetTotalMicros()) || !within {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_LIMITS_INVALID)
	}
	return nil
}

// ordered reports 0 < credit <= perAttempt <= total.
func ordered(credit, perAttempt, total int64) bool {
	return credit > 0 && credit <= perAttempt && perAttempt <= total
}

func checkCapacity(ctx context.Context, v *verdict, cfg Config, deps Deps) error {
	state, _, err := readPilotState(ctx, deps.Store)
	if err != nil {
		return err
	}
	ok, err := hasCapacity(ctx, deps.Store, state, cfg)
	if err != nil {
		return err
	}
	if !ok {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_CAPACITY)
	}
	return nil
}

// finished are the item states that no longer occupy the pilot: an
// active_item in one of them is free capacity (B3). PARKED waits for an
// operator, who resumes it through the operator path, not through intake.
var finished = map[factoryv1.Item_State]bool{
	factoryv1.Item_STATE_MERGED: true,
	factoryv1.Item_STATE_PARKED: true,
}

// hasCapacity is the capacity check of the contract, computed from the
// item records rather than from counters that can drift: the active item
// must be absent, missing, or finished (MERGED or PARKED) and not holding
// the worker slot, and K, the number of items in READY with a ready_sha,
// must be below MaxReadyPRs. There is no counter to drift.
func hasCapacity(ctx context.Context, s store.Store, state *factoryv1.PilotState, cfg Config) (bool, error) {
	items, err := readItems(ctx, s)
	if err != nil {
		return false, err
	}
	return activeFree(state, items) && readyPRs(items) < cfg.MaxReadyPRs, nil
}

// activeFree reports whether PilotState.active_item may be replaced.
func activeFree(state *factoryv1.PilotState, items map[string]*factoryv1.Item) bool {
	active := state.GetActiveItem()
	if active == "" {
		return true
	}
	if state.GetSlot().GetItem() == active {
		return false
	}
	item, ok := items[active]
	return !ok || finished[item.GetState()]
}

// readyPRs is K: the items whose PR is marked ready, READY with a
// non-empty ready_sha.
func readyPRs(items map[string]*factoryv1.Item) int32 {
	var k int32
	for _, item := range items {
		if item.GetState() == factoryv1.Item_STATE_READY && item.GetReadySha() != "" {
			k++
		}
	}
	return k
}

// readItems reads every item record (`items/{id}`; nested records such as
// `items/{id}/jobs/{epoch}` are skipped) keyed by name.
func readItems(ctx context.Context, s store.Store) (map[string]*factoryv1.Item, error) {
	names, err := s.List(ctx, "items/")
	if err != nil {
		return nil, fmt.Errorf("intake: list items: %w", err)
	}
	items := map[string]*factoryv1.Item{}
	for _, name := range names {
		if !itemIDPattern.MatchString(strings.TrimPrefix(name, "items/")) {
			continue
		}
		item, err := readItem(ctx, s, name)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		items[name] = item
	}
	return items, nil
}

func readPilotState(ctx context.Context, s store.Store) (*factoryv1.PilotState, int64, error) {
	state := &factoryv1.PilotState{}
	data, gen, err := s.Get(ctx, PilotStateName)
	if errors.Is(err, store.ErrNotFound) {
		return state, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("intake: read pilot state: %w", err)
	}
	if err := proto.Unmarshal(data, state); err != nil {
		return nil, 0, fmt.Errorf("intake: decode pilot state: %w", err)
	}
	return state, gen, nil
}

func checkDuplicate(ctx context.Context, v *verdict, _ Config, deps Deps) error {
	_, _, err := deps.Store.Get(ctx, IndexName(v.owner, v.repo, v.request.GetIssueNumber()))
	switch {
	case err == nil:
		v.add(factoryv1.RejectionReason_REJECTION_REASON_DUPLICATE)
	case !errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("intake: read index: %w", err)
	}
	return nil
}

func checkOwnership(ctx context.Context, v *verdict, cfg Config, deps Deps) error {
	if v.issueFound && slices.Contains(v.issue.Labels, cfg.FleetOwnerLabel) {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE)
	}
	branch := cfg.FleetBranchPrefix + strconv.FormatInt(v.request.GetIssueNumber(), 10)
	exists, err := deps.Reader.BranchExists(ctx, v.owner, v.repo, branch)
	if err != nil {
		return fmt.Errorf("intake: branch %s: %w", branch, err)
	}
	if exists {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE)
	}
	return nil
}

func checkTargetAdmission(ctx context.Context, v *verdict, cfg Config, deps Deps) error {
	head, err := deps.Reader.DefaultBranchHead(ctx, v.owner, v.repo)
	if err != nil {
		return fmt.Errorf("intake: default branch head: %w", err)
	}
	repo := v.request.GetRepository()
	allowlist := cfg.TargetAllowlist
	if len(allowlist) == 0 {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE)
		if v.reason == "" {
			v.reason = "target admission failed: target allowlist is nil or empty"
		}
		return nil
	}
	ev := cfg.TargetEvidence
	if ev == nil {
		if rEv, ok := deps.Reader.(runner.TargetRepoEvidence); ok {
			ev = rEv
		}
	}
	if _, err := runner.AdmitTargetRepo(repo, head, allowlist, ev); err != nil {
		v.add(factoryv1.RejectionReason_REJECTION_REASON_OWNED_ELSEWHERE)
		if v.reason == "" {
			v.reason = fmt.Sprintf("target admission failed: %v", err)
		}
	}
	return nil
}
