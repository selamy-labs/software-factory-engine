package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// DefaultTenantsDir is where the controller image bakes the tenant
// policies (//infra/image:controller_image).
const DefaultTenantsDir = "/infra/profiles/tenants"

// TenantDir reads `{owner}.json` tenant policies from a directory with the
// publisher's parser (unknown fields and a file naming another owner are
// refused), so the trailers the controller renders are the ones the
// publisher verifies.
type TenantDir string

// Trailers implements credentials.Tenants.
func (d TenantDir) Trailers(owner string) (credentials.TenantTrailers, error) {
	// DirPolicies reads a local file and ignores its context.
	policy, err := publisher.DirPolicies{Dir: string(d)}.Policy(context.Background(), owner)
	if err != nil {
		return credentials.TenantTrailers{}, err
	}
	return credentials.TenantTrailers{Keys: policy.CommitTrailers, CoAuthoredBy: policy.CoAuthoredBy, CommitAuthorName: policy.CommitAuthor.Name, CommitAuthorEmail: policy.CommitAuthor.Email}, nil
}

// task is the Preparer's task source, refused when incomplete: every
// attempt receives its inputs and policy from it (contracts/intake.md, the
// issue reaches the worker as the task description).
func (c *Controller) task() (*credentials.Task, error) {
	if c.Preparer == nil {
		return nil, fmt.Errorf("%w: Preparer is nil", ErrInvalidDeps)
	}
	if err := c.Preparer.Task.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDeps, err)
	}
	return c.Preparer.Task, nil
}

// taskPins are the request's task-input pins: the spec and issue as
// admitted and, for a review, the controller's rubric, each delivered as
// its attempt object.
func (c *Controller) taskPins(req *factoryv1.JobRequest, item *factoryv1.Item) {
	id, epoch := credentials.ItemID(item.GetName()), req.GetEpoch()
	req.Spec = &factoryv1.PinnedFile{
		Path: item.GetSpecPath(), Sha256: item.GetSpecSha256(),
		Object: credentials.TaskObject(id, epoch, credentials.TaskSpec),
	}
	req.Issue = &factoryv1.PinnedFile{
		Path: credentials.IssueObject(id), Sha256: item.GetIssueBodySha256(),
		Object: credentials.TaskObject(id, epoch, credentials.TaskIssue),
	}
	if req.GetKind() == factoryv1.Attempt_KIND_REVIEW {
		req.Rubric = &factoryv1.PinnedFile{
			Path: c.Config.Rubric.GetPath(), Sha256: c.Config.Rubric.GetSha256(),
			Object: credentials.TaskObject(id, epoch, credentials.TaskRubric),
		}
	}
}

// attemptPolicy renders the trailers the tenant requires, with the values
// the publisher verifies, and the agent model for a model-routed attempt.
// A tenant policy that is missing or unreadable, or a tenant key with no
// renderable value (an undecided `co_authored_by`, a key the factory does
// not know), refuses the render with ErrInvalidConfig: the attempt's commit
// could never be published. That is the release's fault (intake refuses
// such a tenant at admission), so Claim fails the pass without parking the
// item, and a corrected release claims it.
func attemptPolicy(task *credentials.Task, item *factoryv1.Item, epoch int64, route string) (*factoryv1.AttemptPolicy, error) {
	owner, _, _ := strings.Cut(item.GetRequest().GetRepository(), "/")
	tenant, err := task.Tenants.Trailers(owner)
	if err != nil {
		return nil, fmt.Errorf("%w: tenant policy of %q: %v", ErrInvalidConfig, owner, err)
	}
	if len(tenant.Keys) == 0 {
		return nil, fmt.Errorf("%w: tenant %q requires no commit trailers", ErrInvalidConfig, owner)
	}
	values := map[string]string{
		publisher.TrailerItem:       item.GetName(),
		publisher.TrailerAttempt:    strconv.FormatInt(epoch, 10),
		publisher.TrailerCoAuthored: tenant.CoAuthoredBy,
	}
	identity := publisher.CommitIdentity{Name: tenant.CommitAuthorName, Email: tenant.CommitAuthorEmail}
	if !identity.Valid() {
		return nil, fmt.Errorf("%w: tenant %q commit author is undecided", ErrInvalidConfig, owner)
	}
	policy := &factoryv1.AttemptPolicy{CommitAuthor: &factoryv1.CommitIdentity{DisplayName: identity.Name, Email: identity.Email}}
	for _, key := range tenant.Keys {
		value := values[key]
		if value == "" {
			return nil, fmt.Errorf("%w: tenant %q requires trailer %q, which has no value to render", ErrInvalidConfig, owner, key)
		}
		policy.CommitTrailers = append(policy.CommitTrailers, &factoryv1.CommitTrailer{Key: key, Value: value})
	}
	if route == ModelRouteOpenRouter {
		if task.AgentModel == "" {
			// The release, not the item, lacks it: no park.
			return nil, fmt.Errorf("%w: no agent model for model_route %s", ErrInvalidDeps, route)
		}
		policy.AgentModel = task.AgentModel
	}
	return policy, nil
}
