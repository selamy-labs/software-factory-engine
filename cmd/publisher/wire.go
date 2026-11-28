package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"

	"github.com/selamy-labs/software-factory-engine/internal/gcp"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/store"
)

// Endpoints the pass talks to; a test points them at local stand-ins.
var (
	metadataBase      = gcp.DefaultMetadataBase
	secretManagerBase = gcp.DefaultSecretManagerBase
	githubAPIBase     = github.DefaultAPIBase
	gitBase           = github.DefaultGitBase
)

// wireGCP builds the pass over the real adapters: the two buckets, GitHub
// as the publisher App (its key read from Secret Manager by reference
// with the job's own metadata token; installation resolved per
// repository by the client), the tenant policies and the rubric from the
// image. storageOpts let a test point the client at a local server;
// production passes nil and uses Application Default Credentials.
func wireGCP(ctx context.Context, s settings, passID string, log *slog.Logger, storageOpts []option.ClientOption) (*publisher.Publisher, error) {
	cfg, err := loadConfig(s)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(s.TenantsDir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("publisher: tenants dir %s is not a directory (%v)", s.TenantsDir, err)
	}
	gcs, err := storage.NewClient(ctx, storageOpts...)
	if err != nil {
		return nil, fmt.Errorf("publisher: storage client: %w", err)
	}
	secrets := &gcp.SecretManager{Tokens: &gcp.Metadata{Base: metadataBase}, Base: secretManagerBase}
	client := &github.Client{
		App:     &github.App{ID: s.PublisherAppID, KeySecret: s.PublisherAppKeySecret, Secrets: secrets, APIBase: githubAPIBase},
		APIBase: githubAPIBase,
		GitBase: gitBase,
	}
	state := store.NewGCS(gcs, s.StateBucket)
	return &publisher.Publisher{
		State:     state,
		Artifacts: store.NewGCS(gcs, s.Artifacts),
		GitHub:    client,
		Issues:    publisher.IssueSource{Reader: client, State: state},
		Policies:  publisher.DirPolicies{Dir: s.TenantsDir},
		Now:       time.Now,
		PassID:    passID,
		Config:    cfg,
		Log: func(format string, args ...any) {
			log.Info(fmt.Sprintf(format, args...))
		},
	}, nil
}

// loadConfig is the release binding: the pilot defaults plus the rubric
// from the image, pinned by its SHA-256 under RubricRepositoryPath, the
// same pin the controller renders into review requests. A missing or
// empty rubric is refused here (Config.Validate), so no pass runs
// without it.
func loadConfig(s settings) (publisher.Config, error) {
	cfg := publisher.DefaultConfig()
	rubric, err := publisher.LoadRubric(s.RubricPath, RubricRepositoryPath)
	if err != nil {
		return cfg, err
	}
	cfg.Rubric = rubric
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}
