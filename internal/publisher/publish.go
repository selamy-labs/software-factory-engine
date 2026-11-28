package publisher

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Manifest is the part of `attempts/{item}/{epoch}/manifest.json` the
// publisher reads (contracts/job.md, *Launcher* step 6). The launcher
// embeds the artifact inline: the worker's only upload credentials are the
// signed PUTs for the manifest and the logs.
type Manifest struct {
	Epoch    int64     `json:"epoch"`
	Outcome  string    `json:"outcome"`
	Artifact *Artifact `json:"artifact"`
}

// Artifact is the work attempt's commit as a self-contained packfile.
type Artifact struct {
	// CommitSHA is the commit to publish.
	CommitSHA string `json:"commit_sha"`
	// ParentSHA is the commit the worker built on; it must equal the
	// branch head (or base_sha on the first publication).
	ParentSHA string `json:"parent_sha"`
	// PackBase64 is the packfile, base64; every object reachable from the
	// commit and not from its parent, non-thin.
	PackBase64 string `json:"bundle_base64"`
	// SHA256 is the lower-case hex digest of the raw pack bytes.
	SHA256 string `json:"sha256"`
}

// Object names under the state bucket.
const (
	intentsSegment = "/intents/"
	mergePrefix    = "merge/"
)

// IntentName returns the object name of an item's intent for epoch.
func IntentName(item string, epoch int64) string {
	return item + intentsSegment + strconv.FormatInt(epoch, 10)
}

// MergeName returns the object holding the merge commit of an item once
// merged (no proto field exists for it; the object body is the SHA).
func MergeName(item string) string { return mergePrefix + credentials.ItemID(item) }

var intentPattern = regexp.MustCompile(`^items/[a-z0-9-]+/intents/[0-9]+$`)

// publication is everything a push needs, loaded once per pass.
type publication struct {
	owner, repo string
	attempt     *factoryv1.Attempt
	manifest    *Manifest
	pack        []byte
	// verified is pass-local only; load never restores it across a restart.
	verified bool
}

// publish is the AWAITING_PUBLISH step: P1 fetch and digest, P2 verify,
// P3 intent, P4 push, P5 complete.
func (t *tick) publish(ctx context.Context) error {
	pub, reject, err := t.load(ctx)
	if err != nil {
		return err
	}
	if reject == nil {
		reject, err = t.verify(ctx, pub)
	}
	if unestablished(err) {
		return t.parkUnestablished(ctx, err)
	}
	if err != nil {
		return err
	}
	if reject != nil {
		return t.failSemantic(ctx, lastAttempt(t.item), reject.Error())
	}
	pub.verified = true
	if err := t.revokeIfReady(ctx); err != nil {
		return err
	}
	// The item CAS to PUBLISHING is the fence against a stale pass (F15):
	// it precedes the intent, so a pass holding an old item version writes
	// nothing.
	if err := t.transition(ctx, protocol.EventIntentWritten, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED); err != nil {
		return err
	}
	return t.resume(ctx, pub, nil)
}

// load is P1: the attempt, the manifest and the pack, digest-checked. A
// reason the artifact cannot be published is a *Rejection; any other
// error is a dependency failure.
func (t *tick) load(ctx context.Context) (*publication, *Rejection, error) {
	owner, repo, err := SplitRepository(t.item.GetRequest().GetRepository())
	if err != nil {
		return nil, nil, err
	}
	attempt := lastAttempt(t.item)
	if attempt == nil || attempt.GetKind() != factoryv1.Attempt_KIND_WORK || attempt.GetOutcome() != factoryv1.Attempt_OUTCOME_SUCCEEDED {
		return nil, nil, fmt.Errorf("%w: %s awaits publication without a succeeded work attempt", ErrProtocol, t.item.GetName())
	}
	pub := &publication{owner: owner, repo: repo, attempt: attempt}
	name := credentials.ManifestObject(credentials.ItemID(t.item.GetName()), attempt.GetEpoch())
	data, reject, err := readBound(ctx, t.p.Artifacts, name, attempt.GetManifest())
	if reject != nil || err != nil {
		return pub, reject, err
	}
	m := &Manifest{}
	if err := json.Unmarshal(data, m); err != nil || m.Artifact == nil {
		return pub, &Rejection{ReasonManifestInvalid, name}, nil
	}
	pub.manifest = m
	if m.Epoch != t.item.GetEpoch() || attempt.GetEpoch() != t.item.GetEpoch() {
		return pub, &Rejection{ReasonEpochMismatch, fmt.Sprintf("manifest %d, item %d", m.Epoch, t.item.GetEpoch())}, nil
	}
	pub.pack, err = base64.StdEncoding.DecodeString(m.Artifact.PackBase64)
	if err != nil {
		return pub, &Rejection{ReasonManifestInvalid, "bundle_base64: " + err.Error()}, nil
	}
	if sum := sha256.Sum256(pub.pack); hex.EncodeToString(sum[:]) != m.Artifact.SHA256 {
		return pub, &Rejection{ReasonDigestMismatch, m.Artifact.SHA256}, nil
	}
	return pub, nil, nil
}

// readBound is P1's read: the manifest by the exact generation the
// controller classified (ref), checked against the digest it recorded. A
// missing reference, a generation that is no longer live, or different
// bytes is a *Rejection; the live object is never read in its place.
func readBound(ctx context.Context, artifacts store.Store, name string, ref *factoryv1.ObjectRef) ([]byte, *Rejection, error) {
	if ref == nil || ref.GetObject() != name || ref.GetGeneration() <= 0 {
		return nil, &Rejection{ReasonManifestUnbound, name}, nil
	}
	data, err := artifacts.GetGeneration(ctx, name, ref.GetGeneration())
	if errors.Is(err, store.ErrNotFound) {
		return nil, &Rejection{ReasonManifestReplaced, fmt.Sprintf("%s generation %d", name, ref.GetGeneration())}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("publisher: read %s: %w", name, err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != ref.GetSha256() {
		return nil, &Rejection{ReasonManifestReplaced, fmt.Sprintf("%s generation %d digest", name, ref.GetGeneration())}, nil
	}
	return data, nil, nil
}

// verify is P2 over the loaded publication.
func (t *tick) verify(ctx context.Context, pub *publication) (*Rejection, error) {
	head, exists, err := t.p.GitHub.BranchHead(ctx, pub.owner, pub.repo, t.item.GetBranch())
	if err != nil {
		return nil, err
	}
	expectedParent := t.item.GetBaseSha()
	if exists {
		expectedParent = head
	}
	_, scope, err := t.p.Issues.IssueFacts(ctx, t.item)
	if err != nil {
		return nil, err
	}
	parentTree, err := t.p.GitHub.Tree(ctx, pub.owner, pub.repo, expectedParent)
	if err != nil {
		return nil, err
	}
	return Verify(VerifyInput{
		Item: t.item, Epoch: t.item.GetEpoch(), Artifact: pub.manifest.Artifact, Pack: pub.pack,
		ExpectedParent: expectedParent, ParentTree: parentTree, Scope: scope, Policy: t.pol,
	}), nil
}

// revokeIfReady turns the pull request back into a draft before a new
// publication (FR-015, F24).
func (t *tick) revokeIfReady(ctx context.Context) error {
	if t.item.GetPullRequest() == 0 {
		return nil
	}
	owner, repo, err := SplitRepository(t.item.GetRequest().GetRepository())
	if err != nil {
		return err
	}
	pr, err := t.p.GitHub.PRState(ctx, owner, repo, t.item.GetPullRequest())
	if err != nil {
		return err
	}
	if pr.Draft || !pr.Open {
		return nil
	}
	t.report.act("%s: readiness revoked before publication", t.item.GetName())
	return t.p.GitHub.SetReady(ctx, owner, repo, t.item.GetPullRequest(), false)
}

// resume runs P3 to P5 for an item in PUBLISHING: write the intent if it
// is absent, push if the head is still old_sha, complete if the head is
// new_sha, supersede otherwise. It is the one path a crashed publication
// is finished by (F02, I12). reject is set when the artifact can no
// longer be loaded under a pending intent; nothing is pushed then.
func (t *tick) resume(ctx context.Context, pub *publication, reject *Rejection) error {
	intent, gen, err := t.resumeIntent(ctx, pub, reject)
	if err != nil {
		return err
	}
	switch intent.GetState() {
	case factoryv1.PublishIntent_STATE_COMPLETED:
		return t.complete(ctx, pub, intent, gen)
	case factoryv1.PublishIntent_STATE_SUPERSEDED:
		return t.transition(ctx, protocol.EventIntentSuperseded, factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT)
	}
	head, exists, err := t.p.GitHub.BranchHead(ctx, pub.owner, pub.repo, t.item.GetBranch())
	if err != nil {
		return err
	}
	switch {
	case exists && head == intent.GetNewSha():
		return t.complete(ctx, pub, intent, gen)
	case head != intent.GetOldSha() || exists != (intent.GetOldSha() != ""):
		return t.supersede(ctx, intent, gen, head)
	case reject != nil:
		return t.supersede(ctx, intent, gen, "artifact unavailable: "+reject.Error())
	}
	return t.push(ctx, pub, intent, gen)
}

// resumeIntent preserves existing intents, but a missing intent must pass the
// current policy before acquiring the publication linearization point.
func (t *tick) resumeIntent(ctx context.Context, pub *publication, reject *Rejection) (*factoryv1.PublishIntent, int64, error) {
	intent, gen, err := t.readIntent(ctx)
	if err != nil || intent != nil {
		return intent, gen, err
	}
	if reject != nil {
		return nil, 0, fmt.Errorf("%w: %s is PUBLISHING without artifact or intent (%v)", ErrProtocol, t.item.GetName(), reject)
	}
	if err := t.verifyBeforeNewIntent(ctx, pub); err != nil {
		return nil, 0, err
	}
	return t.writeIntent(ctx, pub)
}

// verifyBeforeNewIntent re-establishes P2 after the item CAS, including crash
// recovery under a changed tenant policy. A refusal retains PUBLISHING custody:
// no intent exists yet, so there is nothing to supersede or complete.
func (t *tick) verifyBeforeNewIntent(ctx context.Context, pub *publication) error {
	if pub.verified {
		return nil
	}
	reject, err := t.verify(ctx, pub)
	if err != nil {
		return err
	}
	if reject != nil {
		return fmt.Errorf("%w: pre-intent verification: %w", ErrProtocol, reject)
	}
	return nil
}

// writeIntent is P3: the create-only `PublishIntent{epoch, old_sha,
// new_sha, PENDING}`, the linearisation point.
func (t *tick) writeIntent(ctx context.Context, pub *publication) (*factoryv1.PublishIntent, int64, error) {
	head, exists, err := t.p.GitHub.BranchHead(ctx, pub.owner, pub.repo, t.item.GetBranch())
	if err != nil {
		return nil, 0, err
	}
	old := ""
	if exists {
		old = head
	}
	intent := &factoryv1.PublishIntent{
		Epoch: t.item.GetEpoch(), OldSha: old, NewSha: pub.manifest.Artifact.CommitSHA,
		State: factoryv1.PublishIntent_STATE_PENDING,
	}
	data, err := proto.Marshal(intent)
	if err != nil {
		return nil, 0, fmt.Errorf("publisher: marshal intent: %w", err)
	}
	name := IntentName(t.item.GetName(), t.item.GetEpoch())
	gen, err := t.p.State.Put(ctx, name, data, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("publisher: write %s: %w", name, err)
	}
	t.report.act("%s: intent %s -> %s", t.item.GetName(), old, intent.GetNewSha())
	return intent, gen, nil
}

func (t *tick) readIntent(ctx context.Context) (*factoryv1.PublishIntent, int64, error) {
	name := IntentName(t.item.GetName(), t.item.GetEpoch())
	data, gen, err := t.p.State.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("publisher: read %s: %w", name, err)
	}
	intent := &factoryv1.PublishIntent{}
	if err := proto.Unmarshal(data, intent); err != nil {
		return nil, 0, fmt.Errorf("publisher: decode %s: %w", name, err)
	}
	return intent, gen, nil
}

func (t *tick) writeIntentState(ctx context.Context, intent *factoryv1.PublishIntent, gen int64, state factoryv1.PublishIntent_State) error {
	intent.State = state
	data, err := proto.Marshal(intent)
	if err != nil {
		return fmt.Errorf("publisher: marshal intent: %w", err)
	}
	name := IntentName(t.item.GetName(), intent.GetEpoch())
	if _, err := t.p.State.Put(ctx, name, data, gen); err != nil {
		return fmt.Errorf("publisher: write %s: %w", name, err)
	}
	return nil
}

// push is P4: the plain fast-forward push, then P5 through resume's head
// re-read. A head the server reports moved supersedes the intent (F08),
// unless the observed head is the intent's new_sha: an overlapping pass
// already pushed this very commit, so the intent completes instead.
func (t *tick) push(ctx context.Context, pub *publication, intent *factoryv1.PublishIntent, gen int64) error {
	if err := t.p.renewLease(ctx); err != nil {
		return err
	}
	err := t.p.GitHub.PushFastForward(ctx, pub.owner, pub.repo, t.item.GetBranch(), intent.GetOldSha(), intent.GetNewSha(), pub.pack)
	if observed, moved := github.ObservedHead(err); moved {
		if observed == intent.GetNewSha() {
			t.report.act("%s: push refused, head already %s", t.item.GetName(), observed)
			return t.complete(ctx, pub, intent, gen)
		}
		return t.supersede(ctx, intent, gen, observed)
	}
	if errors.Is(err, github.ErrNotFastForward) {
		return t.supersede(ctx, intent, gen, intent.GetOldSha())
	}
	if err != nil {
		return err
	}
	t.report.act("%s: pushed %s", t.item.GetName(), intent.GetNewSha())
	head, exists, err := t.p.GitHub.BranchHead(ctx, pub.owner, pub.repo, t.item.GetBranch())
	if err != nil {
		return err
	}
	if !exists || head != intent.GetNewSha() {
		return t.supersede(ctx, intent, gen, head)
	}
	return t.complete(ctx, pub, intent, gen)
}

// supersede marks the intent SUPERSEDED and parks the item
// (EXTERNAL_BRANCH_MOVEMENT).
func (t *tick) supersede(ctx context.Context, intent *factoryv1.PublishIntent, gen int64, observed string) error {
	if err := t.writeIntentState(ctx, intent, gen, factoryv1.PublishIntent_STATE_SUPERSEDED); err != nil {
		return err
	}
	t.report.act("%s: intent superseded, head %q", t.item.GetName(), observed)
	return t.transition(ctx, protocol.EventIntentSuperseded, factoryv1.ParkedReason_PARKED_REASON_EXTERNAL_BRANCH_MOVEMENT)
}

// complete is P5: the head equals new_sha. The intent is completed, the
// claimed feedback consumed and open feedback re-keyed (I3, F27), the
// draft pull request found or created, and the item moved to PUBLISHED
// in one CAS.
func (t *tick) complete(ctx context.Context, pub *publication, intent *factoryv1.PublishIntent, gen int64) error {
	if intent.GetState() != factoryv1.PublishIntent_STATE_COMPLETED {
		if err := t.writeIntentState(ctx, intent, gen, factoryv1.PublishIntent_STATE_COMPLETED); err != nil {
			return err
		}
	}
	if err := feedback.Claim(ctx, t.p.State, t.item, pub.attempt.GetClaimedFeedbackIds(), pub.attempt.GetEpoch()); err != nil {
		return err
	}
	if err := t.carryForward(ctx, intent.GetNewSha()); err != nil {
		return err
	}
	if t.item.GetPullRequest() == 0 {
		number, err := t.ensurePullRequest(ctx, pub)
		if err != nil {
			return err
		}
		t.item.PullRequest = number
	}
	t.report.act("%s: intent completed at %s", t.item.GetName(), intent.GetNewSha())
	return t.transition(ctx, protocol.EventIntentCompleted, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED)
}

// LedgerMarker is the marker of the consolidated deferral-ledger comment.
const LedgerMarker = "<!-- factory:deferral-ledger -->"

// ensurePullRequest finds the item's draft pull request by head branch or
// creates it (first publication), so a pass that crashed between the
// creation and its record opens no second one.
func (t *tick) ensurePullRequest(ctx context.Context, pub *publication) (int64, error) {
	number, found, err := t.p.GitHub.FindPullRequest(ctx, pub.owner, pub.repo, t.item.GetBranch())
	if err != nil || found {
		return number, err
	}
	title, _, err := t.p.Issues.IssueFacts(ctx, t.item)
	if unestablished(err) {
		// The commit is already published; only the title is missing.
		title, err = fmt.Sprintf("%s#%d", t.item.GetRequest().GetRepository(), t.item.GetRequest().GetIssueNumber()), nil
	}
	if err != nil {
		return 0, err
	}
	body := fmt.Sprintf("Factory item `%s`, epoch %d, for %s#%d.\n\nDrafted by the factory publisher; it is marked ready only after the critic's receipt and CI on the exact head.\n\n%s\n",
		t.item.GetName(), t.item.GetEpoch(), t.item.GetRequest().GetRepository(), t.item.GetRequest().GetIssueNumber(), LedgerMarker)
	number, err = t.p.GitHub.CreateDraftPR(ctx, pub.owner, pub.repo, t.item.GetBranch(), t.p.Config.BaseBranch, title, body)
	if err != nil {
		return 0, err
	}
	t.report.act("%s: draft PR #%d", t.item.GetName(), number)
	return number, nil
}

// carryForward re-keys every open feedback record to newHead
// (feedback.CarryForward) by compare-and-swap on each record.
func (t *tick) carryForward(ctx context.Context, newHead string) error {
	records, gens, err := t.feedbackRecords(ctx)
	if err != nil {
		return err
	}
	for i, updated := range feedback.CarryForward(records, newHead) {
		if proto.Equal(updated, records[i]) {
			continue
		}
		data, err := proto.Marshal(updated)
		if err != nil {
			return fmt.Errorf("publisher: marshal feedback: %w", err)
		}
		name := feedback.Name(t.item.GetName(), updated.GetId())
		if _, err := t.p.State.Put(ctx, name, data, gens[i]); err != nil {
			return fmt.Errorf("publisher: write %s: %w", name, err)
		}
	}
	return nil
}

// feedbackRecords reads every feedback record of the item with its
// generation.
func (t *tick) feedbackRecords(ctx context.Context) ([]*factoryv1.FeedbackItem, []int64, error) {
	prefix := feedback.Name(t.item.GetName(), "")
	names, err := t.p.State.List(ctx, prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("publisher: list feedback: %w", err)
	}
	var records []*factoryv1.FeedbackItem
	var gens []int64
	for _, name := range names {
		data, gen, err := t.p.State.Get(ctx, name)
		if err != nil {
			return nil, nil, fmt.Errorf("publisher: read %s: %w", name, err)
		}
		rec := &factoryv1.FeedbackItem{}
		if err := proto.Unmarshal(data, rec); err != nil {
			return nil, nil, fmt.Errorf("publisher: decode %s: %w", name, err)
		}
		records = append(records, rec)
		gens = append(gens, gen)
	}
	return records, gens, nil
}

// reconcile is RECONCILE: every item in PUBLISHING is resumed before any
// other step (I12). It runs under the lease, so at most one pass pushes.
func (p *Publisher) reconcile(ctx context.Context, report *Report) error {
	names, err := p.State.List(ctx, "items/")
	if err != nil {
		return fmt.Errorf("publisher: list items: %w", err)
	}
	for _, name := range names {
		if !itemPattern.MatchString(name) {
			continue
		}
		if err := p.reconcileItem(ctx, name, report); err != nil {
			return err
		}
	}
	return nil
}

var itemPattern = regexp.MustCompile(`^items/[a-z0-9-]{1,63}$`)

func (p *Publisher) reconcileItem(ctx context.Context, name string, report *Report) error {
	item, gen, err := p.readItem(ctx, name)
	if err != nil {
		return err
	}
	if item.GetState() != factoryv1.Item_STATE_PUBLISHING {
		return nil
	}
	pol, err := p.policyFor(ctx, item)
	if err != nil {
		return err
	}
	t := &tick{p: p, item: item, gen: gen, pol: pol, report: report}
	pub, reject, err := t.load(ctx)
	if err != nil {
		return err
	}
	return t.resume(ctx, pub, reject)
}
