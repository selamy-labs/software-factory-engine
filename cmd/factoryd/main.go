// Command factoryd serves the local Factory Core gRPC API.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/gcp"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

const defaultScratch = 512 << 20

type settings struct {
	listen, stateDir, launcher, profile, spec, rubric, tenants           string
	executor, podmanBin, targetAllowlist                                 string
	readerKey, modelKey, workerImage, workerDigest, workerSA, agentModel string
	readerID                                                             int64
	maxScratch                                                           int64
	workerMemory                                                         int64
	workerPids                                                           int
}

type keyFile struct{}

func (keyFile) Read(_ context.Context, name string) ([]byte, error) { return os.ReadFile(name) }

// serviceDeps contains existing ports at the daemon's external boundaries.
// Production constructs them below; tests can supply local implementations.
type serviceDeps struct {
	reader   github.Reader
	evidence runner.TargetRepoEvidence
	bundler  credentials.SourceBundler
	keys     credentials.ModelKeys
	usage    controller.UsageReader
}

func productionDeps(s settings) (serviceDeps, error) {
	reader := &github.Client{App: &github.App{ID: s.readerID, KeySecret: s.readerKey, Secrets: keyFile{}}}
	if _, err := reader.App.JWT(context.Background()); err != nil {
		return serviceDeps{}, fmt.Errorf("reader app: %w", err)
	}
	metadata := &gcp.Metadata{}
	keys := &gcp.ModelKeys{Secrets: &gcp.SecretManager{Tokens: metadata}, ParentSecret: s.modelKey}
	return serviceDeps{reader: reader, evidence: reader, bundler: &gcp.SourceBundler{Tokens: reader, TempDir: s.stateDir}, keys: keys, usage: keys}, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "factoryd:", err)
		os.Exit(1)
	}
}

func flags() settings {
	var s settings
	flag.StringVar(&s.listen, "listen", "127.0.0.1:8080", "loopback gRPC address")
	flag.StringVar(&s.stateDir, "state-dir", "", "absolute durable state directory")
	flag.StringVar(&s.launcher, "launcher-bin", "", "absolute path to launcher")
	flag.StringVar(&s.executor, "executor", "local", "executor backend: local or podman")
	flag.StringVar(&s.podmanBin, "podman-bin", "podman", "Podman executable")
	flag.Int64Var(&s.workerMemory, "worker-memory", 1<<30, "worker memory limit in bytes")
	flag.IntVar(&s.workerPids, "worker-pids-limit", 64, "worker process limit")
	flag.Int64Var(&s.maxScratch, "max-scratch-bytes", defaultScratch, "monitored scratch budget (not a hard filesystem quota)")
	flag.StringVar(&s.profile, "profile", "infra/profiles/standard-v1.json", "job profile")
	flag.StringVar(&s.spec, "spec", "specs/002-single-worker-batch-pilot/spec.md", "pinned task spec")
	flag.StringVar(&s.rubric, "rubric", "specs/002-single-worker-batch-pilot/rubric.md", "review rubric")
	flag.StringVar(&s.targetAllowlist, "target-allowlist", credentials.Getenv(credentials.KeyFactoryTargetAllowlistPath), "operator target policy JSON file")
	flag.StringVar(&s.tenants, "tenants", "infra/profiles/tenants", "tenant policies")
	flag.Int64Var(&s.readerID, "reader-app-id", 0, "GitHub reader app ID")
	flag.StringVar(&s.readerKey, "reader-key-file", "", "GitHub reader app key file")
	flag.StringVar(&s.modelKey, "model-key", "", "allowed model key secret reference")
	flag.StringVar(&s.workerImage, "worker-image", "", "approved worker image name")
	flag.StringVar(&s.workerDigest, "worker-digest", "", "approved worker image digest")
	flag.StringVar(&s.workerSA, "worker-service-account", "", "worker service account")
	flag.StringVar(&s.agentModel, "agent-model", "", "approved agent model")
	flag.Parse()
	return s
}

func (s settings) validate() error {
	host, _, err := net.SplitHostPort(s.listen)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("listen must be a loopback IP and port")
	}
	if s.executor != "" && s.executor != "local" && s.executor != "podman" {
		return errors.New("executor must be local or podman")
	}
	if s.executor == "podman" && (s.workerMemory <= 0 || s.workerPids <= 0 || s.maxScratch < 3*4096) {
		return errors.New("podman requires positive worker resource limits")
	}
	if !s.hasRequiredSettings() {
		return errors.New("state-dir, launcher, reader, model, and worker settings are required")
	}
	return nil
}

func (s settings) hasRequiredSettings() bool {
	return filepath.IsAbs(s.stateDir) && (s.executor == "podman" || filepath.IsAbs(s.launcher)) &&
		s.readerID > 0 && s.readerKey != "" && s.modelKey != "" && s.workerImage != "" &&
		s.workerDigest != "" && s.workerSA != "" && s.agentModel != "" && s.maxScratch > 0
}

func newItemID() string {
	var data [12]byte
	if _, err := rand.Read(data[:]); err != nil {
		return ""
	}
	return "item-" + hex.EncodeToString(data[:])
}

func run() error {
	s := flags()
	if err := s.validate(); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	return serve(ctx, s)
}

func serve(ctx context.Context, s settings) error {
	return serveWithBuilder(ctx, s, buildService)
}

func serveWithBuilder(ctx context.Context, s settings, build func(settings, *core.LocalObjects) (*core.Service, error)) error {
	if err := os.MkdirAll(s.stateDir, 0700); err != nil {
		return err
	}
	artifacts, err := store.NewFile(filepath.Join(s.stateDir, "artifacts"), 128<<20)
	if err != nil {
		return err
	}
	objectsListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer objectsListener.Close()
	signer, err := core.NewLocalObjects(objectsListener, artifacts, 64<<20)
	if err != nil {
		return err
	}
	service, err := build(s, signer)
	if err != nil {
		return err
	}
	defer service.Close()
	var executorErr error
	if s.executor == "podman" {
		executorErr = service.EnablePodmanExecutor(ctx, signer, core.PodmanConfig{PodmanBin: s.podmanBin, MaxScratchBytes: s.maxScratch, MemoryBytes: s.workerMemory, PidsLimit: s.workerPids})
	} else {
		executorErr = service.EnableLocalExecutor(s.launcher, s.maxScratch)
	}
	if executorErr != nil {
		return executorErr
	}
	listener, err := net.Listen("tcp", s.listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, 2)
	go func() { results <- signer.Run(ctx) }()
	go func() { results <- service.Serve(ctx, listener, time.Second) }()
	err = <-results
	cancel()
	<-results
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func buildService(s settings, signer *core.LocalObjects) (*core.Service, error) {
	deps, err := productionDeps(s)
	if err != nil {
		return nil, err
	}
	return buildServiceWithDeps(s, signer, deps)
}

func buildServiceWithDeps(s settings, signer *core.LocalObjects, deps serviceDeps) (*core.Service, error) {
	if deps.reader == nil || deps.evidence == nil || deps.bundler == nil || deps.keys == nil {
		return nil, errors.New("factoryd: missing service dependency")
	}
	profileBytes, err := os.ReadFile(s.profile)
	if err != nil {
		return nil, err
	}
	profile, err := deploy.ParseProfile(profileBytes)
	if err != nil {
		return nil, err
	}
	spec, err := os.ReadFile(s.spec)
	if err != nil {
		return nil, err
	}
	rubric, err := os.ReadFile(s.rubric)
	if err != nil {
		return nil, err
	}
	targetAllowlist, err := runner.LoadTargetAllowlist(s.targetAllowlist)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(rubric)
	cfg := controller.DefaultConfig()
	cfg.SingleAttempt = true
	cfg.InfraCap, cfg.SemanticCap, cfg.QuotaCap = 1, 1, 1
	cfg.WorkerImage, cfg.WorkerImageDigest, cfg.WorkerServiceAccount = s.workerImage, s.workerDigest, s.workerSA
	cfg.Profile, cfg.ProfileBytes = profile, profileBytes
	cfg.Rubric = &factoryv1.PinnedFile{Path: "specs/002-single-worker-batch-pilot/rubric.md", Sha256: hex.EncodeToString(digest[:])}
	cfg.TargetAllowlist, cfg.TargetEvidence = targetAllowlist, deps.evidence
	ctrl := &controller.Controller{Clock: controller.RealClock{}, Config: cfg, Usage: deps.usage, Preparer: &credentials.Preparer{
		Signer: signer, Bundler: deps.bundler, Keys: deps.keys, Now: time.Now,
		LogObjects: []string{"logs/launcher.log", "logs/worker.log", "patch.diff", "test-result.json"},
		Task:       &credentials.Task{Rubric: rubric, Tenants: controller.TenantDir(s.tenants), AgentModel: s.agentModel},
	}}
	intakeConfig := intake.DefaultConfig()
	intakeConfig.OptInLabel, intakeConfig.SpecPath = "factory", "specs/002-single-worker-batch-pilot/spec.md"
	intakeConfig.AllowedModelKeys, intakeConfig.TargetAllowlist, intakeConfig.TargetEvidence = []string{s.modelKey}, targetAllowlist, deps.evidence
	intakeDeps := &intake.Deps{Reader: deps.reader, Now: time.Now, NewItemID: newItemID, SpecBytes: spec, TenantDecided: publisher.DirPolicies{Dir: s.tenants}.Decided}
	if s.executor == "podman" {
		return core.OpenPodmanService(s.stateDir, 128<<20, &intakeConfig, intakeDeps, ctrl)
	}
	return core.OpenLocalService(s.stateDir, 128<<20, &intakeConfig, intakeDeps, ctrl)
}
