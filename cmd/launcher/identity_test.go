package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/fixture"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestWorkerRoutesRenderTenantIdentity(t *testing.T) {
	for _, route := range []string{routeNone, routeOpenRouter} {
		t.Run(route, func(t *testing.T) { assertWorkerIdentity(t, route) })
	}
}

func assertWorkerIdentity(t *testing.T, route string) {
	t.Helper()
	h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, route)
	h.req.Policy.CommitAuthor = &factoryv1.CommitIdentity{DisplayName: "Example Partner Test Factory", Email: "approved@example.invalid"}
	h.render()
	if route == routeOpenRouter {
		h.deps.OpenCode = opencodeWork(t, filepath.Join(t.TempDir(), "environment"), 0)
	}
	var got string
	h.deps.OnBeforeCleanup = func(root string) {
		clone := filepath.Join(root, "work")
		got = git(t, clone, "show", "-s", "--format=%an%n%ae%n%cn%n%ce", "HEAD")
	}
	if code := h.run(); code != ExitOK {
		t.Fatalf("exit %d: %s", code, h.err.String())
	}
	m := h.s.manifest(t)
	if m.Outcome != OutcomeSucceeded || m.Artifact == nil {
		t.Fatalf("manifest %+v", m)
	}
	want := "Example Partner Test Factory\napproved@example.invalid\nExample Partner Test Factory\napproved@example.invalid"
	if got != want {
		t.Fatalf("serialized identity %q, want %q", got, want)
	}
}

func TestLauncherRefusesMissingOrMalformedTenantIdentity(t *testing.T) {
	cases := map[string]*factoryv1.CommitIdentity{
		"absent":     nil,
		"empty name": {DisplayName: "", Email: fixture.IdentityEmail},
		"padded":     {DisplayName: " padded", Email: fixture.IdentityEmail},
		"line break": {DisplayName: "line\nbreak", Email: fixture.IdentityEmail},
		"angle":      {DisplayName: "bad<name", Email: fixture.IdentityEmail},
		"no email":   {DisplayName: fixture.IdentityName, Email: ""},
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, newRepo(t, true), factoryv1.Attempt_KIND_WORK, routeNone)
			h.req.Policy.CommitAuthor = bad
			h.render()
			if h.run() == ExitOK || !strings.Contains(h.err.String(), "request-invalid: commit_author") {
				t.Fatalf("accepted identity: %s", h.err.String())
			}
			if len(h.putPaths()) != 0 {
				t.Fatal("invalid request caused uploads")
			}
		})
	}
}

func TestIdentityRejectsPartialAndAmbiguousEmail(t *testing.T) {
	for _, email := range []string{"", "a b", "a\tb", "a\x00b", "a>b"} {
		if err := fixture.ValidateIdentity("Approved", email); err == nil {
			t.Fatalf("accepted email %q", email)
		}
	}
}
