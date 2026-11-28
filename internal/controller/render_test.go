package controller_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// The task-input pins and the attempt policy (contracts/intake.md: the
// issue reaches the worker as the task description; contracts/
// publication.md, *Tenant policy*: the trailers the publisher verifies).

func TestRenderPinsTheTaskInputsToAttemptObjects(t *testing.T) {
	// Arrange
	f := newFixture(t)
	item := f.admit("item-a")
	// Act
	work, workErr := f.c.Render(item, 4, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt)
	item.State = factoryv1.Item_STATE_REVIEWING
	review, reviewErr := f.c.Render(item, 5, factoryv1.Attempt_KIND_REVIEW, headSHA, perAttempt)
	// Assert
	if workErr != nil || reviewErr != nil {
		t.Fatalf("render: %v %v", workErr, reviewErr)
	}
	want := map[string]*factoryv1.PinnedFile{
		"work spec":     {Path: item.GetSpecPath(), Sha256: specSHA, Object: "attempts/item-a/4/task/spec.md"},
		"work issue":    {Path: "items/item-a/issue.md", Sha256: issueSHA, Object: "attempts/item-a/4/task/issue.md"},
		"review spec":   {Path: item.GetSpecPath(), Sha256: specSHA, Object: "attempts/item-a/5/task/spec.md"},
		"review issue":  {Path: "items/item-a/issue.md", Sha256: issueSHA, Object: "attempts/item-a/5/task/issue.md"},
		"review rubric": {Path: f.cfg.Rubric.GetPath(), Sha256: rubricSHA, Object: "attempts/item-a/5/task/rubric.md"},
	}
	got := map[string]*factoryv1.PinnedFile{
		"work spec": work.GetSpec(), "work issue": work.GetIssue(),
		"review spec": review.GetSpec(), "review issue": review.GetIssue(), "review rubric": review.GetRubric(),
	}
	for name, w := range want {
		g := got[name]
		if g.GetPath() != w.GetPath() || g.GetSha256() != w.GetSha256() || g.GetObject() != w.GetObject() {
			t.Fatalf("%s pinned %v, want %v", name, g, w)
		}
	}
	if work.GetRubric() != nil {
		t.Fatalf("work attempt pins a rubric: %v", work.GetRubric())
	}
}

func TestRenderWritesTheTenantTrailersAndModel(t *testing.T) {
	// Arrange
	f := newFixture(t)
	fixtureItem := f.admit("item-a")
	modelItem := f.admit("item-b", withRequester("user:x"))
	// Act
	none, noneErr := f.c.Render(fixtureItem, 3, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt)
	routed, routedErr := f.c.Render(modelItem, 3, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt)
	// Assert
	if noneErr != nil || routedErr != nil {
		t.Fatalf("render: %v %v", noneErr, routedErr)
	}
	want := [][2]string{{"Factory-Item", "items/item-a"}, {"Factory-Attempt", "3"}, {"Co-Authored-By", coAuthor}}
	trailers := none.GetPolicy().GetCommitTrailers()
	if len(trailers) != len(want) {
		t.Fatalf("trailers %v", trailers)
	}
	for i, w := range want {
		if trailers[i].GetKey() != w[0] || trailers[i].GetValue() != w[1] {
			t.Fatalf("trailer %d %v, want %v", i, trailers[i], w)
		}
	}
	if none.GetPolicy().GetAgentModel() != "" || routed.GetPolicy().GetAgentModel() != "openrouter/test-model" {
		t.Fatalf("agent model: none %q routed %q", none.GetPolicy().GetAgentModel(), routed.GetPolicy().GetAgentModel())
	}
}

func TestRenderRefusesAnUnrenderablePolicyOrTaskSource(t *testing.T) {
	cases := map[string]struct {
		arm       func(c *controller.Controller)
		requester string
		want      error
	}{
		"no tenant file": {func(c *controller.Controller) { c.Preparer.Task.Tenants = credentials.FakeTenants{} }, "fixture:t", controller.ErrInvalidConfig},
		"tenant requires nothing": {func(c *controller.Controller) {
			c.Preparer.Task.Tenants = credentials.FakeTenants{"example-partner": {CommitAuthorName: "Software Factory", CommitAuthorEmail: "factory@example.invalid", CoAuthoredBy: coAuthor}}
		}, "fixture:t", controller.ErrInvalidConfig},
		"co-author undecided": {func(c *controller.Controller) {
			c.Preparer.Task.Tenants = credentials.FakeTenants{"example-partner": {CommitAuthorName: "Software Factory", CommitAuthorEmail: "factory@example.invalid", Keys: []string{"Co-Authored-By"}}}
		}, "fixture:t", controller.ErrInvalidConfig},
		"unknown trailer key": {func(c *controller.Controller) {
			c.Preparer.Task.Tenants = credentials.FakeTenants{"example-partner": {CommitAuthorName: "Software Factory", CommitAuthorEmail: "factory@example.invalid", Keys: []string{"Signed-Off-By"}, CoAuthoredBy: coAuthor}}
		}, "fixture:t", controller.ErrInvalidConfig},
		"model route without model": {func(c *controller.Controller) { c.Preparer.Task.AgentModel = "" }, "user:x", controller.ErrInvalidDeps},
		"no task source":            {func(c *controller.Controller) { c.Preparer.Task = nil }, "fixture:t", controller.ErrInvalidDeps},
		"no preparer":               {func(c *controller.Controller) { c.Preparer = nil }, "fixture:t", controller.ErrInvalidDeps},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			item := f.admit("item-a", withRequester(tc.requester))
			tc.arm(f.c)
			// Act
			_, err := f.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt)
			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestValidateRequestRefusesUndeliveredInputs(t *testing.T) {
	// Arrange
	f := newFixture(t)
	item := f.admit("item-a", withRequester("user:x"))
	mutations := map[string]func(*factoryv1.JobRequest){
		"no issue":             func(r *factoryv1.JobRequest) { r.Issue = nil },
		"spec not an object":   func(r *factoryv1.JobRequest) { r.Spec.Object = "" },
		"issue without digest": func(r *factoryv1.JobRequest) { r.Issue.Sha256 = "" },
		"no trailers":          func(r *factoryv1.JobRequest) { r.Policy = nil },
		"no agent model":       func(r *factoryv1.JobRequest) { r.Policy.AgentModel = "" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			req, err := f.c.Render(item, 1, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt)
			if err != nil {
				t.Fatal(err)
			}
			mutate(req)
			// Act / Assert
			if err := controller.ValidateRequest(req); !errors.Is(err, controller.ErrInvalidConfig) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestTenantDirReadsThePublisherPolicy(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	write := func(owner, body string) {
		if err := os.WriteFile(filepath.Join(dir, owner+".json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("example-partner", `{"owner":"example-partner","commit_trailers":["Factory-Item","Co-Authored-By"],"co_authored_by":"`+coAuthor+`"}`)
	write("liar", `{"owner":"someone-else"}`)
	write("extra", `{"owner":"extra","unknown_field":true}`)
	tenants := controller.TenantDir(dir)
	// Act
	got, err := tenants.Trailers("example-partner")
	_, liarErr := tenants.Trailers("liar")
	_, extraErr := tenants.Trailers("extra")
	_, missingErr := tenants.Trailers("absent")
	// Assert
	if err != nil || len(got.Keys) != 2 || got.Keys[1] != "Co-Authored-By" || got.CoAuthoredBy != coAuthor {
		t.Fatalf("policy %+v %v", got, err)
	}
	for name, e := range map[string]error{"liar": liarErr, "extra": extraErr, "missing": missingErr} {
		if e == nil {
			t.Fatalf("%s: no error", name)
		}
	}
	if controller.DefaultTenantsDir != "/infra/profiles/tenants" {
		t.Fatalf("tenants dir %q", controller.DefaultTenantsDir)
	}
}
