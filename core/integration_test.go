package core

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

const (
	testRepo = "example-partner/platform"
	testBase = "0123456789abcdef0123456789abcdef01234567"
	testKey  = "projects/example-factory/secrets/example-model-parent"
	testBody = "<!-- factory-issue-form: v1 -->\n### Summary\n\nAdd a thing.\n\n### Acceptance Criteria\n\n- [ ] it works\n\n### Scope\n\n- internal/thing/\n"
)

type integrationClock struct{}

func (integrationClock) Now() time.Time { return time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC) }

func (integrationClock) Sleep(ctx context.Context, _ time.Duration) error { return ctx.Err() }

type integrationWorld struct {
	service *Service
	jobs    *batch.Fake
	client  factoryv1.FactoryServiceClient
	address string
	request *factoryv1.SubmitJobRequest
}

func newIntegrationWorld(t *testing.T) *integrationWorld {
	t.Helper()
	profilePath := filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), "infra/profiles/standard-v1.json")
	profileBytes, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := deploy.ParseProfile(profileBytes)
	if err != nil {
		t.Fatal(err)
	}
	clock := integrationClock{}
	jobs := batch.NewFake(clock.Now)
	bundler := credentials.NewFakeBundler()
	bundler.Bundles[credentials.BundleKey(testRepo, testBase)] = []byte("fake bundle")
	rubric := []byte("# Rubric\n")
	rubricDigest := sha256.Sum256(rubric)
	policy := map[string]runner.TargetRepoPolicy{testRepo: {
		Repository: testRepo, PinnedCommit: testBase, ConfigSHA256: strings.Repeat("a", 64),

		DeclaredGates: []runner.GateDefinition{{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"}},
	}}
	cfg := controller.DefaultConfig()
	cfg.WorkerImage = "us-central1-docker.pkg.dev/factory/software-factory-workers/worker"
	cfg.WorkerImageDigest = "sha256:" + strings.Repeat("1", 64)
	cfg.WorkerServiceAccount = "worker@factory.iam.gserviceaccount.com"
	cfg.Profile, cfg.ProfileBytes = profile, profileBytes
	cfg.Rubric = &factoryv1.PinnedFile{Path: "specs/002-single-worker-batch-pilot/rubric.md", Sha256: fmt.Sprintf("%x", rubricDigest)}
	cfg.TargetAllowlist = policy
	ctrl := &controller.Controller{Jobs: jobs, Clock: clock, Config: cfg, Preparer: &credentials.Preparer{
		Signer: &credentials.FakeSigner{}, Bundler: bundler, Keys: credentials.NewFakeModelKeys(), Now: clock.Now,

		Task: &credentials.Task{Rubric: rubric, AgentModel: "openrouter/test-model", Tenants: credentials.FakeTenants{"example-partner": {
			CommitAuthorName: "Software Factory", CommitAuthorEmail: "factory@example.invalid", Keys: []string{"Factory-Item", "Factory-Attempt", "Co-Authored-By"}, CoAuthoredBy: "Example Partner Bot <bot@example.invalid>",
		}}},
	}}
	reader := github.NewFakeReader()
	reader.Installations[github.RepositoryKey("example-partner", "platform")] = 1001
	reader.Heads[github.RepositoryKey("example-partner", "platform")] = testBase
	reader.Issues[github.IssueKey("example-partner", "platform", 42)] = github.Issue{Number: 42, State: github.IssueStateOpen, Body: testBody, Labels: []string{"factory"}}
	intakeConfig := intake.DefaultConfig()
	intakeConfig.OptInLabel, intakeConfig.AllowedModelKeys = "factory", []string{testKey}
	intakeConfig.SpecPath, intakeConfig.TargetAllowlist = "specs/002-single-worker-batch-pilot/spec.md", policy
	deps := &intake.Deps{Reader: reader, Now: clock.Now, NewItemID: func() string { return "job-1" }, SpecBytes: []byte("# pinned spec\n"), TenantDecided: func(context.Context, string) (bool, error) { return true, nil }}
	service, err := OpenLocalService(privateTestDir(t), 8<<20, &intakeConfig, deps, ctrl)
	if err != nil {
		t.Fatal(err)
	}
	seedReleasedControl(t, service.state)
	t.Cleanup(func() { _ = service.Close() })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	factoryv1.RegisterFactoryServiceServer(server, service)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &integrationWorld{service: service, jobs: jobs, client: factoryv1.NewFactoryServiceClient(conn), address: listener.Addr().String(), request: &factoryv1.SubmitJobRequest{RequestKey: "key-1", Request: &factoryv1.IntakeRequest{Repository: testRepo, IssueNumber: 42, Label: "factory", Requester: "fixture:test", ModelKey: &factoryv1.SecretReference{Secret: testKey}}}}
}

func TestSubmitRetryKeepsOneFakeJob(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	ctx := context.Background()
	first, err := w.client.SubmitJob(ctx, w.request)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	retry, err := w.client.SubmitJob(ctx, w.request)

	// Assert
	if err != nil || first.GetItem().GetName() != retry.GetItem().GetName() || len(w.jobs.All()) != 1 {
		t.Fatalf("retry=%v jobs=%v error=%v", retry, w.jobs.All(), err)
	}
}

func TestSubmitRejectsChangedRequestKey(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	ctx := context.Background()
	if _, err := w.client.SubmitJob(ctx, w.request); err != nil {
		t.Fatal(err)
	}
	changed := &factoryv1.SubmitJobRequest{RequestKey: "key-1", Request: &factoryv1.IntakeRequest{Repository: testRepo, IssueNumber: 43}}

	// Act
	_, err := w.client.SubmitJob(ctx, changed)

	// Assert
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("conflicting retry: %v", err)
	}
}

func TestSubmitReportsInvalidRequestKey(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	request := proto.Clone(w.request).(*factoryv1.SubmitJobRequest)
	request.RequestKey = ""
	// Act
	_, err := w.client.SubmitJob(context.Background(), request)
	// Assert
	if status.Code(err) != codes.Internal {
		t.Fatalf("error=%v", err)
	}
}

func TestFailedFakeJobIsObservedThroughGRPC(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	ctx := context.Background()
	response, err := w.client.SubmitJob(ctx, w.request)
	if err != nil {
		t.Fatal(err)
	}
	jobs := w.jobs.All()
	if len(jobs) != 1 {
		t.Fatalf("jobs: %v", jobs)
	}
	w.jobs.SetState(jobs[0], batch.StateFailed, "fixture failure")
	if err := w.service.reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// Act
	item, err := w.client.InspectJob(ctx, &factoryv1.InspectJobRequest{Name: response.GetItem().GetName()})

	// Assert
	if err != nil || len(item.GetItem().GetAttempts()) != 1 || item.GetItem().GetAttempts()[0].GetOutcome() != factoryv1.Attempt_OUTCOME_INFRA_FAILURE || !strings.Contains(item.GetItem().GetAttempts()[0].GetReason(), "fixture failure") {
		t.Fatalf("observed item=%v error=%v", item, err)
	}
}

func TestRetryAfterFailureDoesNotStartAnotherJob(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	ctx := context.Background()
	first, err := w.client.SubmitJob(ctx, w.request)
	if err != nil {
		t.Fatal(err)
	}
	jobs := w.jobs.All()
	if len(jobs) != 1 {
		t.Fatalf("jobs: %v", jobs)
	}
	w.jobs.SetState(jobs[0], batch.StateFailed, "fixture failure")
	if err := w.service.reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// Act
	retry, err := w.client.SubmitJob(ctx, w.request)

	// Assert
	if err != nil || retry.GetItem().GetName() != first.GetItem().GetName() || len(w.jobs.All()) != 0 {
		t.Fatalf("retry=%v jobs=%v error=%v", retry, w.jobs.All(), err)
	}
}

func TestFakeJobCompletesAndRetainsArtifactsOverGRPC(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	ctx := context.Background()
	response, err := w.client.SubmitJob(ctx, w.request)
	if err != nil {
		t.Fatal(err)
	}
	jobs := w.jobs.All()
	if len(jobs) != 1 {
		t.Fatalf("jobs: %v", jobs)
	}
	manifest := controller.Manifest{Epoch: 1, Outcome: controller.ManifestOutcomeSucceeded,
		Artifact:   &controller.ManifestArtifact{CommitSHA: "c0ffee"},
		GateReport: &runner.GateExecutionReport{Advisory: true, Passed: true, CommitSha: "c0ffee", Results: []runner.GateExecutionResult{{Gate: runner.GateFormatting, Passed: true}}},
	}
	manifestData, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"manifest.json":    manifestData,
		"patch.diff":       []byte("fixture patch"),
		"test-result.json": []byte("fixture test result"),
	} {
		if _, err := w.service.artifacts.Put(ctx, credentials.AttemptPrefix("job-1", 1)+name, data, 0); err != nil {
			t.Fatal(err)
		}
	}
	w.jobs.SetState(jobs[0], batch.StateSucceeded, "")
	if err := w.service.reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	// Act
	item, err := w.client.InspectJob(ctx, &factoryv1.InspectJobRequest{Name: response.GetItem().GetName()})
	if err != nil {
		t.Fatal(err)
	}
	patch, err := w.client.InspectJobArtifact(ctx, &factoryv1.InspectJobArtifactRequest{Name: "items/job-1/attempts/1/artifacts/patch"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := w.client.InspectJobArtifact(ctx, &factoryv1.InspectJobArtifactRequest{Name: "items/job-1/attempts/1/artifacts/test-result"})

	// Assert
	if err != nil || item.GetItem().GetState() != factoryv1.Item_STATE_AWAITING_PUBLISH || string(patch.GetContent()) != "fixture patch" || string(result.GetContent()) != "fixture test result" {
		t.Fatalf("item=%v patch=%v result=%v error=%v", item, patch, result, err)
	}
}

// TestServiceSubprocess runs the same fixture in a separate process so the
// parent exercises the generated client over an actual process boundary.
func TestServiceSubprocess(t *testing.T) {
	if os.Getenv("FACTORY_SERVICE_SUBPROCESS") != "1" {
		return
	}
	w := newIntegrationWorld(t)
	fmt.Println("FACTORY_ADDRESS=" + w.address)
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		if scanner.Text() != "fail" {
			continue
		}
		jobs := w.jobs.All()
		if len(jobs) != 1 {
			t.Fatalf("jobs: %v", jobs)
		}
		w.jobs.SetState(jobs[0], batch.StateFailed, "fixture subprocess failure")
		if err := w.service.reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
		fmt.Println("FACTORY_FAILED")
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestGRPCFailureAndRetryAcrossProcessBoundary(t *testing.T) {
	// Arrange
	cmd := exec.Command(os.Args[0], "-test.run=^TestServiceSubprocess$")
	cmd.Env = append(os.Environ(), "FACTORY_SERVICE_SUBPROCESS=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "FACTORY_ADDRESS=") {
		t.Fatalf("service address: %q", scanner.Text())
	}
	address := strings.TrimPrefix(scanner.Text(), "FACTORY_ADDRESS=")
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := factoryv1.NewFactoryServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request := &factoryv1.SubmitJobRequest{RequestKey: "key-1", Request: &factoryv1.IntakeRequest{Repository: testRepo, IssueNumber: 42, Label: "factory", Requester: "fixture:test", ModelKey: &factoryv1.SecretReference{Secret: testKey}}}
	first, err := client.SubmitJob(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(stdin, "fail"); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() || scanner.Text() != "FACTORY_FAILED" {
		t.Fatalf("failure response: %q", scanner.Text())
	}

	// Act
	retry, err := client.SubmitJob(ctx, request)

	// Assert
	if err != nil || retry.GetItem().GetName() != first.GetItem().GetName() || len(retry.GetItem().GetAttempts()) != 1 || !strings.Contains(retry.GetItem().GetAttempts()[0].GetReason(), "fixture subprocess failure") {
		t.Fatalf("retry=%v error=%v", retry, err)
	}
}

func TestServeStopsAfterCancellation(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- w.service.Serve(ctx, listener, time.Millisecond) }()

	// Act
	cancel()
	err = <-finished

	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve returned %v", err)
	}
}

func TestServeAuthenticatesSubmitStatusAndArtifact(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- w.service.Serve(ctx, listener, time.Second) }()
	defer func() { cancel(); <-finished }()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := factoryv1.NewFactoryServiceClient(conn)
	auth := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+w.service.authToken)
	if _, err := w.service.artifacts.Put(context.Background(), "attempts/job-1/1/patch.diff", []byte("patch"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	_, submitDenied := client.SubmitJob(context.Background(), w.request)
	_, statusDenied := client.InspectJob(context.Background(), &factoryv1.InspectJobRequest{Name: "items/job-1"})
	_, artifactDenied := client.InspectJobArtifact(context.Background(), &factoryv1.InspectJobArtifactRequest{Name: "items/job-1/attempts/1/artifacts/patch"})
	wrongAuth := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+strings.Repeat("0", 64))
	_, wrongDenied := client.InspectJob(wrongAuth, &factoryv1.InspectJobRequest{Name: "items/job-1"})
	submit, submitErr := client.SubmitJob(auth, w.request)
	item, statusErr := client.InspectJob(auth, &factoryv1.InspectJobRequest{Name: "items/job-1"})
	artifact, artifactErr := client.InspectJobArtifact(auth, &factoryv1.InspectJobArtifactRequest{Name: "items/job-1/attempts/1/artifacts/patch"})
	// Assert
	if status.Code(submitDenied) != codes.Unauthenticated || status.Code(statusDenied) != codes.Unauthenticated || status.Code(artifactDenied) != codes.Unauthenticated || status.Code(wrongDenied) != codes.Unauthenticated || submitErr != nil || statusErr != nil || artifactErr != nil || submit.GetItem().GetName() != item.GetItem().GetName() || string(artifact.GetContent()) != "patch" {
		t.Fatalf("denied=%v %v %v %v allowed=%v %v %v", submitDenied, statusDenied, artifactDenied, wrongDenied, submitErr, statusErr, artifactErr)
	}
}

// blockingItemStore exposes whether another controller call reaches the store
// while the first item CAS is in progress.
type blockingItemStore struct {
	store.Store
	blocked        chan struct{}
	release        chan struct{}
	concurrentRead chan struct{}
	armed          atomic.Bool
}

func (s *blockingItemStore) Put(ctx context.Context, name string, data []byte, generation int64) (int64, error) {
	if name == "items/job-1" && generation == 1 && s.armed.CompareAndSwap(false, true) {
		close(s.blocked)
		select {
		case <-s.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return s.Store.Put(ctx, name, data, generation)
}

func (s *blockingItemStore) Get(ctx context.Context, name string) ([]byte, int64, error) {
	if s.armed.Load() {
		select {
		case s.concurrentRead <- struct{}{}:
		default:
		}
	}
	return s.Store.Get(ctx, name)
}

func TestSubmitSerializesControllerWithReconciliation(t *testing.T) {
	// Arrange
	w := newIntegrationWorld(t)
	state := &blockingItemStore{Store: w.service.state, blocked: make(chan struct{}), release: make(chan struct{}), concurrentRead: make(chan struct{}, 1)}
	w.service.state = state
	w.service.controller.State = state
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	submitted := make(chan error, 1)
	go func() { _, err := w.service.SubmitJob(ctx, w.request); submitted <- err }()
	select {
	case <-state.blocked:
	case <-ctx.Done():
		t.Fatal("claim did not reach item CAS")
	}
	reconciled := make(chan error, 1)
	started := make(chan struct{})
	go func() { close(started); reconciled <- w.service.reconcile(ctx) }()
	<-started
	// Act
	var overlapped bool
	select {
	case <-state.concurrentRead:
		overlapped = true
	case <-time.After(50 * time.Millisecond):
	}
	state.armed.Store(false)
	close(state.release)
	submitErr, reconcileErr := <-submitted, <-reconciled
	// Assert
	if overlapped || submitErr != nil || reconcileErr != nil {
		t.Fatalf("overlapped=%v submit=%v reconcile=%v", overlapped, submitErr, reconcileErr)
	}
}
