package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Model routes (job.proto, `model_route`).
const (
	ModelRouteNone       = credentials.ModelRouteNone
	ModelRouteOpenRouter = "openrouter"
)

// FixtureRequesterPrefix marks a fixture item: its request's `requester`
// starts with it, and the attempt runs the deterministic fixture worker or
// scripted critic (`model_route: none`), which spends nothing on a model.
const FixtureRequesterPrefix = "fixture:"

// JobRequestName is the durable record `items/{item}/jobs/{epoch}`.
func JobRequestName(item string, epoch int64) string {
	return fmt.Sprintf("%s%d", JobRequestPrefix(item), epoch)
}

// JobRequestPrefix is `items/{item}/jobs/`, under which every epoch ever
// rendered for the item has its record.
func JobRequestPrefix(item string) string {
	return fmt.Sprintf("items/%s/jobs/", credentials.ItemID(item))
}

// JobID is the deterministic Batch job ID `{item}-{epoch}` (FR-005).
func JobID(item string, epoch int64) string {
	return fmt.Sprintf("%s-%d", credentials.ItemID(item), epoch)
}

var intentPattern = regexp.MustCompile(`^items/[a-z0-9-]+/intents/[0-9]+$`)

// head returns the commit a new attempt starts from or reviews: the
// `new_sha` of the item's latest COMPLETED publish intent, or `base_sha`
// before any publication (contracts/publication.md, F19). published is
// true when such an intent exists, i.e. the branch exists.
func (c *Controller) head(ctx context.Context, item *factoryv1.Item) (head string, published bool, err error) {
	names, err := c.State.List(ctx, item.GetName()+"/intents/")
	if err != nil {
		return "", false, fmt.Errorf("controller: list intents: %w", err)
	}
	head, headEpoch := item.GetBaseSha(), int64(0)
	for _, name := range names {
		if !intentPattern.MatchString(name) {
			continue
		}
		intent, err := c.readIntent(ctx, name)
		if err != nil {
			return "", false, err
		}
		if intent.GetState() == factoryv1.PublishIntent_STATE_COMPLETED && intent.GetEpoch() > headEpoch {
			head, headEpoch, published = intent.GetNewSha(), intent.GetEpoch(), true
		}
	}
	return head, published, nil
}

func (c *Controller) readIntent(ctx context.Context, name string) (*factoryv1.PublishIntent, error) {
	data, _, err := c.State.Get(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("controller: read %s: %w", name, err)
	}
	intent := &factoryv1.PublishIntent{}
	if err := proto.Unmarshal(data, intent); err != nil {
		return nil, fmt.Errorf("controller: decode %s: %w", name, err)
	}
	return intent, nil
}

// kindFor is the attempt kind a claim from state starts (REVIEWING claims
// a critic; the others a worker).
func kindFor(state factoryv1.Item_State) factoryv1.Attempt_Kind {
	if state == factoryv1.Item_STATE_REVIEWING {
		return factoryv1.Attempt_KIND_REVIEW
	}
	return factoryv1.Attempt_KIND_WORK
}

// modelRoute selects the fixture worker for fixture items.
func modelRoute(item *factoryv1.Item) string {
	if strings.HasPrefix(item.GetRequest().GetRequester(), FixtureRequesterPrefix) {
		return ModelRouteNone
	}
	return ModelRouteOpenRouter
}

// Render builds the JobRequest for an attempt of kind at epoch from the
// item, the profile, the release binding and the Preparer's task source,
// then validates it. The task inputs are pinned to attempt objects (spec
// and issue as admitted, the rubric for a review) that Prepare writes; the
// commit trailers come from the tenant policy. It never sets `cache`: the
// pilot renders none (FR-021), and ValidateRequest refuses any request
// that carries one.
func (c *Controller) Render(item *factoryv1.Item, epoch int64, kind factoryv1.Attempt_Kind, parentSHA string, reservedMicros int64) (*factoryv1.JobRequest, error) {
	task, err := c.task()
	if err != nil {
		return nil, err
	}
	queue, err := time.ParseDuration(c.Config.Profile.QueueBound)
	if err != nil {
		return nil, fmt.Errorf("controller: profile queue bound: %w", err)
	}
	run, err := time.ParseDuration(c.Config.Profile.RunBound)
	if err != nil {
		return nil, fmt.Errorf("controller: profile run bound: %w", err)
	}
	route := modelRoute(item)
	req := &factoryv1.JobRequest{
		Item:           item.GetName(),
		Epoch:          epoch,
		Kind:           kind,
		Repository:     item.GetRequest().GetRepository(),
		ParentSha:      parentSHA,
		BaseSha:        item.GetBaseSha(),
		ModelRoute:     route,
		ProfileDigest:  c.Config.ProfileDigest(),
		ImageDigest:    c.Config.WorkerImageDigest,
		QueueBound:     durationpb.New(queue),
		RunBound:       durationpb.New(run),
		ReservedMicros: reservedMicros,
	}
	c.taskPins(req, item)
	if kind == factoryv1.Attempt_KIND_REVIEW {
		req.ReviewRound = item.GetRemediationRounds() + 1
	}
	if req.Policy, err = attemptPolicy(task, item, epoch, route); err != nil {
		return nil, err
	}
	if route != ModelRouteNone {
		req.ModelKey = proto.Clone(item.GetRequest().GetModelKey()).(*factoryv1.SecretReference)
	}
	if err := ValidateRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

// requestChecks are the fields the launcher relies on, each with the
// message its absence produces.
var requestChecks = []struct {
	bad func(*factoryv1.JobRequest) bool
	msg string
}{
	{func(r *factoryv1.JobRequest) bool { return credentials.ItemID(r.GetItem()) == "" || r.GetEpoch() <= 0 }, "item and a positive epoch are required"},
	{func(r *factoryv1.JobRequest) bool { return r.GetKind() == factoryv1.Attempt_KIND_UNSPECIFIED }, "kind unspecified"},
	{func(r *factoryv1.JobRequest) bool {
		return r.GetRepository() == "" || r.GetParentSha() == "" || r.GetBaseSha() == ""
	}, "repository, parent_sha and base_sha are required"},
	{func(r *factoryv1.JobRequest) bool { return !delivered(r.GetSpec()) }, "spec is not pinned"},
	{func(r *factoryv1.JobRequest) bool { return !delivered(r.GetIssue()) }, "issue is not pinned"},
	{func(r *factoryv1.JobRequest) bool {
		return r.GetKind() == factoryv1.Attempt_KIND_REVIEW && !delivered(r.GetRubric())
	}, "review without a pinned rubric"},
	{func(r *factoryv1.JobRequest) bool { return len(r.GetPolicy().GetCommitTrailers()) == 0 }, "no commit trailers"},
	{func(r *factoryv1.JobRequest) bool {
		return r.GetModelRoute() == ModelRouteOpenRouter && r.GetPolicy().GetAgentModel() == ""
	}, "openrouter route without agent_model"},
	{func(r *factoryv1.JobRequest) bool {
		return r.GetReviewRound() < 0 || (r.GetKind() == factoryv1.Attempt_KIND_REVIEW) != (r.GetReviewRound() > 0)
	}, "review_round must be 0 for work and positive for review"},
	{func(r *factoryv1.JobRequest) bool {
		return r.GetModelRoute() != ModelRouteNone && r.GetModelRoute() != ModelRouteOpenRouter
	}, "unknown model_route"},
	{func(r *factoryv1.JobRequest) bool {
		return r.GetModelRoute() == ModelRouteOpenRouter && r.GetModelKey().GetSecret() == ""
	}, "openrouter route without model_key"},
	{func(r *factoryv1.JobRequest) bool {
		return !digestPattern.MatchString(r.GetProfileDigest()) || !digestPattern.MatchString(r.GetImageDigest())
	}, "profile and image digests must be sha256"},
	{func(r *factoryv1.JobRequest) bool { return r.GetReservedMicros() <= 0 }, "reserved_micros must be positive"},
}

// delivered reports whether pin names its content by origin, digest and
// attempt object.
func delivered(pin *factoryv1.PinnedFile) bool {
	return pin.GetPath() != "" && pin.GetSha256() != "" && pin.GetObject() != ""
}

// ValidateRequest is the render-time refusal table of contracts/job.md
// (*Rendering*, "Refusals at render time"): a present `cache` is refused
// outright in the pilot (I11; spec 003 owns the backend rules), and the
// fields the launcher relies on must be set.
func ValidateRequest(req *factoryv1.JobRequest) error {
	if req.GetCache() != nil {
		return ErrCacheConfigured
	}
	for _, check := range requestChecks {
		if check.bad(req) {
			return fmt.Errorf("%w: %s", ErrInvalidConfig, check.msg)
		}
	}
	return nil
}

// jobSpec is the Batch spec for a rendered request and its environment.
func (c *Controller) jobSpec(req *factoryv1.JobRequest, env credentials.Env, policyJSON []byte) batch.JobSpec {
	jobEnv := env.Map()
	jobEnv[batch.EnvTargetPolicy] = string(policyJSON)
	p := c.Config.Profile
	return batch.JobSpec{
		JobID:          JobID(req.GetItem(), req.GetEpoch()),
		Item:           credentials.ItemID(req.GetItem()),
		Epoch:          req.GetEpoch(),
		Kind:           req.GetKind(),
		MachineType:    p.MachineType,
		BootDiskGB:     p.BootDiskGB,
		RunBound:       req.GetRunBound().AsDuration(),
		MaxRetryCount:  p.MaxRetryCount,
		Image:          c.Config.WorkerImage + "@" + c.Config.WorkerImageDigest,
		Network:        p.Network,
		Subnet:         p.Subnet,
		ServiceAccount: c.Config.WorkerServiceAccount,
		Env:            jobEnv,
	}
}
