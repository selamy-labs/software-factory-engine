package github_test

import (
	"context"
	"errors"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

func TestInstallationTokenIsTheRepositorysCachedToken(t *testing.T) {
	// Arrange
	g := newFakeGitHub(t)
	c := g.client(t)

	// Act
	first, err := c.InstallationToken(context.Background(), owner, repo)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.InstallationToken(context.Background(), owner, repo)

	// Assert: one mint serves both calls.
	if err != nil || first != "ghs_1" || second != first || g.mints != 1 {
		t.Fatalf("tokens %q %q err %v mints %d", first, second, err, g.mints)
	}
}

func TestInstallationTokenRefusesAnUninstalledRepository(t *testing.T) {
	// Arrange
	g := newFakeGitHub(t)
	g.installation = 0
	c := g.client(t)

	// Act
	token, err := c.InstallationToken(context.Background(), owner, repo)

	// Assert
	if !errors.Is(err, github.ErrNotInstalled) || token != "" {
		t.Fatalf("token %q err %v", token, err)
	}
}
