package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	batchapi "cloud.google.com/go/batch/apiv1"
	"cloud.google.com/go/storage"
	"google.golang.org/api/option"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/gcp"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

// readerApp is the GitHub reader App (contents:read, issues:read) the
// source bundler fetches with: its private key is read from Secret
// Manager by reference with the controller's own token, and installation
// tokens are minted per repository and cached by the client. No token
// leaves the controller process (contracts/infrastructure.md, *Credential
// handoff* step 1).
func readerApp(s settings, secrets gcp.SecretReader) *github.Client {
	return &github.Client{
		App:     &github.App{ID: s.ReaderAppID, KeySecret: s.ReaderAppKeySecret, Secrets: secrets, APIBase: githubAPIBase},
		APIBase: githubAPIBase,
	}
}

// githubAPIBase is the GitHub API the reader App talks to; gitBase the
// smart-HTTP host the bundler fetches from. Tests point both at local
// stand-ins.
var (
	githubAPIBase = github.DefaultAPIBase
	gitBase       = gcp.DefaultGitHubBase
)

// metadataBase is the metadata server and secretManagerBase the Secret
// Manager API; a test points them at local ones.
var (
	metadataBase      = gcp.DefaultMetadataBase
	secretManagerBase = gcp.DefaultSecretManagerBase
)

// wireGCP builds the controller over the real adapters. storageOpts and
// batchOpts let a test point the clients at local servers; production
// passes nil and the clients find Application Default Credentials.
func wireGCP(ctx context.Context, s settings, storageOpts, batchOpts []option.ClientOption) (*controller.Controller, error) {
	cfg, err := loadConfig(s)
	if err != nil {
		return nil, err
	}
	rubric, err := os.ReadFile(s.RubricPath)
	if err != nil {
		return nil, fmt.Errorf("controller: rubric: %w", err)
	}
	gcs, err := storage.NewClient(ctx, storageOpts...)
	if err != nil {
		return nil, fmt.Errorf("controller: storage client: %w", err)
	}
	jobs, err := batchapi.NewClient(ctx, batchOpts...)
	if err != nil {
		return nil, fmt.Errorf("controller: batch client: %w", err)
	}
	metadata := &gcp.Metadata{Base: metadataBase}
	cfg.WorkerServiceAccount = s.WorkerServiceAccount
	signer := &gcp.Signer{Bucket: s.Artifacts, ServiceAccount: s.ControllerServiceAccount, Tokens: metadata, Context: ctx}
	if signer.ServiceAccount == "" {
		if signer.ServiceAccount, err = metadata.Email(ctx); err != nil {
			return nil, fmt.Errorf("controller: signing identity: %w", err)
		}
	}
	secrets := &gcp.SecretManager{Tokens: metadata, Base: secretManagerBase}
	artifacts := store.NewGCS(gcs, s.Artifacts)
	state := store.NewGCS(gcs, s.StateBucket)
	// One ModelKeys mints and revokes child keys and reads their usage, so
	// model spend is settled from the provider, never from the worker.
	keys := &gcp.ModelKeys{
		Secrets:      secrets,
		ParentSecret: s.ModelParentSecret,
	}
	reader := readerApp(s, secrets)
	cfg.TargetEvidence = reader
	return &controller.Controller{
		State:     state,
		Artifacts: artifacts,
		Jobs:      batch.NewGCP(jobs, s.Project, s.Region),
		Usage:     keys,
		Preparer: &credentials.Preparer{
			Artifacts: artifacts,
			Signer:    signer,
			Bundler:   &gcp.SourceBundler{Tokens: reader, Base: gitBase},
			Keys:      keys,
			Now:       controller.RealClock{}.Now,
			Task: &credentials.Task{
				Rubric: rubric, Admitted: state,
				Tenants: controller.TenantDir(s.TenantsDir), AgentModel: s.AgentModel,
			},
		},
		Clock:  controller.RealClock{},
		Config: cfg,
	}, nil
}

// loadConfig is the release binding: the digests from the environment,
// the profile and rubric from the image, each pinned by content hash. A
// PROFILE_DIGEST that does not match the profile file is refused: the pass
// must render the digest the manifest promised (P04).
func loadConfig(s settings) (controller.Config, error) {
	cfg := controller.DefaultConfig()
	cfg.SingleAttempt = true
	cfg.InfraCap = 1
	cfg.SemanticCap = 1
	cfg.QuotaCap = 1
	cfg.PilotTotalMicros = 5_000_000
	profileBytes, err := os.ReadFile(s.ProfilePath)
	if err != nil {
		return cfg, fmt.Errorf("controller: profile: %w", err)
	}
	if got := deploy.Digest(profileBytes); got != s.ProfileDigest {
		return cfg, fmt.Errorf("%w: PROFILE_DIGEST %s does not match %s (%s)", controller.ErrInvalidConfig, s.ProfileDigest, s.ProfilePath, got)
	}
	profile, err := deploy.ParseProfile(profileBytes)
	if err != nil {
		return cfg, fmt.Errorf("controller: profile: %w", err)
	}
	rubric, err := os.ReadFile(s.RubricPath)
	if err != nil {
		return cfg, fmt.Errorf("controller: rubric: %w", err)
	}
	cfg.TargetAllowlist, err = runner.LoadTargetAllowlist(s.TargetAllowlistPath)
	if err != nil {
		return cfg, fmt.Errorf("controller: %w", err)
	}
	cfg.WorkerImage, cfg.WorkerImageDigest = s.WorkerImage, s.WorkerDigest
	cfg.Profile, cfg.ProfileBytes = profile, profileBytes
	sum := sha256.Sum256(rubric)
	cfg.Rubric = &factoryv1.PinnedFile{Path: RubricRepositoryPath, Sha256: hex.EncodeToString(sum[:])}
	return cfg, nil
}
