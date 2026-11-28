// Command e2etestdaemon is a test-only Core process with in-memory external adapters.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"google.golang.org/protobuf/proto"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

const repository = "example-partner/platform"
const modelKey = "projects/example-factory/secrets/example-model-parent"
const issueBody = "<!-- factory-issue-form: v1 -->\n### Summary\n\nUpdate the fixture.\n\n### Acceptance Criteria\n\n- [ ] fixture passes\n\n### Scope\n\n- README.md\n"

func main() {
	root := flag.String("state-dir", "", "state directory")
	listen := flag.String("listen", "", "loopback address")
	launcher := flag.String("launcher", "", "fixture launcher")
	bundle := flag.String("bundle", "", "fixture git bundle")
	base := flag.String("base", "", "fixture git base")
	profile := flag.String("profile", "", "profile")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *root, *listen, *launcher, *bundle, *base, *profile); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, root, address, launcher, bundle, base, profilePath string) error {
	profileBytes, err := os.ReadFile(profilePath)
	if err != nil {
		return err
	}
	profile, err := deploy.ParseProfile(profileBytes)
	if err != nil {
		return err
	}
	bundleBytes, err := os.ReadFile(bundle)
	if err != nil {
		return err
	}
	artifacts, err := store.NewFile(filepath.Join(root, "artifacts"), 128<<20)
	if err != nil {
		return err
	}
	objects, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer objects.Close()
	signer, err := core.NewLocalObjects(objects, artifacts, 64<<20)
	if err != nil {
		return err
	}
	policy := map[string]runner.TargetRepoPolicy{repository: {
		Repository: repository, PinnedCommit: base, ConfigSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DeclaredGates: []runner.GateDefinition{{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"}},
	}}
	reader := github.NewFakeReader()
	reader.Installations[github.RepositoryKey("example-partner", "platform")] = 1001
	reader.Heads[github.RepositoryKey("example-partner", "platform")] = base
	reader.Issues[github.IssueKey("example-partner", "platform", 42)] = github.Issue{Number: 42, State: github.IssueStateOpen, Body: issueBody, Labels: []string{"factory"}}
	bundler := credentials.NewFakeBundler()
	bundler.Bundles[credentials.BundleKey(repository, base)] = bundleBytes
	rubric := []byte("# fixture rubric\n")
	rubricHash := sha256.Sum256(rubric)
	cfg := controller.DefaultConfig()
	cfg.SingleAttempt = true
	cfg.WorkerImage, cfg.WorkerImageDigest = "example/worker", "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cfg.WorkerServiceAccount = "worker@example.invalid"
	cfg.Profile, cfg.ProfileBytes = profile, profileBytes
	cfg.Rubric = &factoryv1.PinnedFile{Path: "specs/002-single-worker-batch-pilot/rubric.md", Sha256: hex.EncodeToString(rubricHash[:])}
	cfg.TargetAllowlist = policy
	ctrl := &controller.Controller{Clock: controller.RealClock{}, Config: cfg, Preparer: &credentials.Preparer{
		Signer: signer, Bundler: bundler, Keys: credentials.NewFakeModelKeys(), Now: time.Now,
		LogObjects: []string{"logs/launcher.log", "patch.diff", "test-result.json"},
		Task: &credentials.Task{Rubric: rubric, AgentModel: "fixture", Tenants: credentials.FakeTenants{"example-partner": {
			CommitAuthorName: "Software Factory", CommitAuthorEmail: "factory@example.invalid", Keys: []string{"Factory-Item", "Factory-Attempt", "Co-Authored-By"}, CoAuthoredBy: "Fixture <fixture@example.invalid>",
		}}},
	}}
	cfgIntake := intake.DefaultConfig()
	cfgIntake.OptInLabel, cfgIntake.AllowedModelKeys = "factory", []string{modelKey}
	cfgIntake.SpecPath, cfgIntake.TargetAllowlist = "specs/002-single-worker-batch-pilot/spec.md", policy
	deps := &intake.Deps{Reader: reader, Now: time.Now, NewItemID: func() string { return "job-1" }, SpecBytes: []byte("# Fixture\n\n### Scope\n\n- README.md\n"), TenantDecided: func(context.Context, string) (bool, error) { return true, nil }}
	service, err := core.OpenLocalService(root, 128<<20, &cfgIntake, deps, ctrl)
	if err != nil {
		return err
	}
	defer service.Close()
	if err := enableFixtureExecutor(ctx, service, root, launcher); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, 2)
	go func() { results <- signer.Run(ctx) }()
	go func() { results <- service.Serve(ctx, listener, 100*time.Millisecond) }()
	err = <-results
	cancel()
	<-results
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// releaseFixture is test-only authorization for the synthetic executor.
func releaseFixture(ctx context.Context, root string) error {
	state, err := store.NewFile(filepath.Join(root, "state"), 128<<20)
	if err != nil {
		return err
	}
	_, generation, err := state.Get(ctx, core.OperatingControlName)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	data, err := proto.Marshal(&factoryv1.OperatingControl{Mode: factoryv1.OperatingControl_MODE_RELEASED, Reason: "synthetic e2e fixture"})
	if err != nil {
		return err
	}
	_, err = state.Put(ctx, core.OperatingControlName, data, generation)
	return err
}

func enableFixtureExecutor(ctx context.Context, service *core.Service, root, launcher string) error {
	if err := releaseFixture(ctx, root); err != nil {
		return err
	}
	return service.EnableLocalExecutor(launcher, 64<<20)
}
