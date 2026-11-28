package controller_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/controller"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestRenderedIdentityComesFromTenantPolicy(t *testing.T) {
	dir := t.TempDir()
	body := `{"owner":"example-partner","commit_trailers":["Factory-Item","Factory-Attempt","Co-Authored-By"],"co_authored_by":"Example Partner Assistant","commit_author":{"name":"Approved Test Bot","email":"approved@example.invalid"}}`
	if err := os.WriteFile(filepath.Join(dir, "example-partner.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.c.Preparer.Task.Tenants = controller.TenantDir(dir)
	item := f.admit("item-a")
	for _, kind := range []factoryv1.Attempt_Kind{factoryv1.Attempt_KIND_WORK, factoryv1.Attempt_KIND_REVIEW} {
		req, err := f.c.Render(item, 1, kind, baseSHA, perAttempt)
		if err != nil {
			t.Fatal(err)
		}
		id := req.GetPolicy().GetCommitAuthor()
		if id.GetDisplayName() != "Approved Test Bot" || id.GetEmail() != "approved@example.invalid" {
			t.Fatalf("identity not bound: %v", req.GetPolicy())
		}
	}
}

func TestRenderRefusesUndecidedIdentity(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	body := `{"owner":"example-partner","commit_trailers":["Co-Authored-By"],"co_authored_by":"Example Partner Assistant"}`
	if err := os.WriteFile(filepath.Join(dir, "example-partner.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	f.c.Preparer.Task.Tenants = controller.TenantDir(dir)
	_, err := f.c.Render(f.admit("item-a"), 1, factoryv1.Attempt_KIND_WORK, baseSHA, perAttempt)
	if !errors.Is(err, controller.ErrInvalidConfig) {
		t.Fatalf("undecided identity rendered: %v", err)
	}
}
