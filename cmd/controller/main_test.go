package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"pgregory.net/rapid"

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

const (
	workerImage  = "us-central1-docker.pkg.dev/p/software-factory-workers/worker"
	workerDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	baseSHA      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	specText     = "# Spec\n"
	rubricText   = "| C01 | x | BLOCKER |\n"
	issueText    = "### Scope\n\ndocs/\n"
	parentKey    = "projects/example-factory/secrets/example-model-parent"
	repository   = "example-org/fixture"
	readerKey    = "projects/example-factory/secrets/example-reader-key"
)

var (
	specSHA   = sha256Hex(specText)
	rubricSHA = sha256Hex(rubricText)
	issueSHA  = sha256Hex(issueText)
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func readRunfile(t *testing.T, rel string) []byte {
	t.Helper()
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append([]string{filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel)}, candidates...)
	}
	for _, c := range candidates {
		if b, err := os.ReadFile(c); err == nil {
			return b
		}
	}
	t.Fatalf("%s not found in runfiles (tried %v)", rel, candidates)
	return nil
}

// env is a complete runtime environment for a real pass.
func env(t *testing.T, profilePath string) map[string]string {
	t.Helper()
	return map[string]string{
		"FACTORY_PROJECT": "p", "FACTORY_REGION": "us-central1",
		"FACTORY_STATE_BUCKET": "state", "FACTORY_ARTIFACTS_BUCKET": "artifacts",
		"FACTORY_RELEASE": "rev1", "FACTORY_WORKER_IMAGE": workerImage,
		"WORKER_IMAGE_DIGEST": workerDigest, "PROFILE_DIGEST": deploy.Digest(readRunfile(t, "infra/profiles/standard-v1.json")),
		"FACTORY_WORKER_SERVICE_ACCOUNT": "worker@p.iam.gserviceaccount.com",
		"FACTORY_MODEL_PARENT_SECRET":    parentKey,
		"FACTORY_READER_APP_ID":          "101",
		"FACTORY_READER_APP_KEY_SECRET":  readerKey,
		"FACTORY_AGENT_MODEL":            "openrouter/test-model",
		"FACTORY_PROFILE_PATH":           profilePath,
		"FACTORY_TARGET_ALLOWLIST_PATH":  testAllowlistPath(t),
	}
}

func testAllowlistPath(t *testing.T) string {
	t.Helper()
	policy := runner.TargetRepoPolicy{
		Repository: repository, PinnedCommit: baseSHA, ConfigSHA256: strings.Repeat("a", 64),
		DeclaredGates: []runner.GateDefinition{{Gate: runner.GateFormatting, Command: "prek run --all-files go-format"}},
	}
	data, err := json.Marshal(map[string][]runner.TargetRepoPolicy{"targets": {policy}})
	if err != nil {
		t.Fatal(err)
	}
	return writeFile(t, "target-policies.json", data)
}

func getenv(m map[string]string) func(credentials.Key) string {
	return func(k credentials.Key) string { return m[k.String()] }
}

// fakes is a controller over in-memory ports.
type fakes struct {
	state *store.Memory
	jobs  *batch.Fake
	c     *controller.Controller
}

// newFakes builds a controller whose Batch fake stamps jobs at jobTime.
func newFakes(t *testing.T, jobTime time.Time) *fakes {
	t.Helper()
	profileBytes := readRunfile(t, "infra/profiles/standard-v1.json")
	profile, err := deploy.ParseProfile(profileBytes)
	if err != nil {
		t.Fatal(err)
	}
	cfg := controller.DefaultConfig()
	cfg.TargetAllowlist = map[string]runner.TargetRepoPolicy{
		repository: {
			Repository:   repository,
			PinnedCommit: baseSHA,
			ConfigSHA256: strings.Repeat("a", 64),
			DeclaredGates: []runner.GateDefinition{
				{
					Gate:        runner.GateFormatting,
					Description: "Formatting",
					Command:     "prek run --all-files go-format",
				},
			},
		},
	}
	cfg.WorkerImage, cfg.WorkerImageDigest = workerImage, workerDigest
	cfg.WorkerServiceAccount = "worker@p.iam.gserviceaccount.com"
	cfg.Profile, cfg.ProfileBytes = profile, profileBytes
	cfg.Rubric = &factoryv1.PinnedFile{Path: RubricRepositoryPath, Sha256: rubricSHA}
	cfg.CancelWait, cfg.CancelPoll = time.Millisecond, time.Millisecond
	bundler := credentials.NewFakeBundler()
	bundler.Bundles[credentials.BundleKey(repository, baseSHA)] = []byte("bundle")
	f := &fakes{state: store.NewMemory(), jobs: batch.NewFake(func() time.Time { return jobTime })}
	artifacts := store.NewMemory()
	f.c = &controller.Controller{
		State: f.state, Artifacts: artifacts, Jobs: f.jobs,
		Preparer: &credentials.Preparer{
			Artifacts: artifacts, Signer: &credentials.FakeSigner{}, Bundler: bundler,
			Keys: credentials.NewFakeModelKeys(), Now: time.Now,
			Task: &credentials.Task{
				Rubric: []byte(rubricText), Admitted: f.state,
				Tenants: credentials.FakeTenants{"example-org": {CommitAuthorName: "Software Factory", CommitAuthorEmail: "factory@example.invalid", Keys: []string{"Co-Authored-By"}, CoAuthoredBy: "T <t@example.invalid>"}},
			},
		},
		Clock: controller.RealClock{}, Config: cfg,
	}
	return f
}

func (f *fakes) put(t *testing.T, name string, m proto.Message) {
	t.Helper()
	data, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	_, gen, _ := f.state.Get(context.Background(), name)
	if _, err := f.state.Put(context.Background(), name, data, gen); err != nil {
		t.Fatal(err)
	}
}

func (f *fakes) admit(t *testing.T, id string, state factoryv1.Item_State) *factoryv1.Item {
	t.Helper()
	item := &factoryv1.Item{
		Name: "items/" + id,
		Request: &factoryv1.IntakeRequest{
			Repository: repository, IssueNumber: 42, Label: "factory", Requester: "fixture:test",
			ModelKey: &factoryv1.SecretReference{Secret: parentKey},
			Limits:   &factoryv1.SpendLimits{TotalMicros: 25_000_000, PerAttemptMicros: 5_000_000, ModelCreditMicros: 3_000_000},
		},
		State: state, Owner: factoryv1.Item_OWNER_FACTORY,
		BaseSha: baseSHA, Branch: "factory/" + id,
		SpecPath: "specs/002-single-worker-batch-pilot/spec.md", SpecSha256: specSHA,
		IssueBodySha256: issueSHA,
	}
	f.put(t, item.GetName(), item)
	for name, text := range map[string]string{credentials.IssueObject(id): issueText, credentials.SpecObject(id): specText} {
		_, gen, _ := f.state.Get(context.Background(), name)
		if _, err := f.state.Put(context.Background(), name, []byte(text), gen); err != nil {
			t.Fatal(err)
		}
	}
	f.put(t, controller.PilotStateName, &factoryv1.PilotState{ActiveItem: item.GetName()})
	f.put(t, "decisions/"+id, &factoryv1.IntakeDecision{Outcome: factoryv1.IntakeDecision_OUTCOME_ADMITTED, Item: item.GetName()})
	return item
}

func (f *fakes) deps() deps {
	return deps{
		wire:      func(context.Context, settings) (*controller.Controller, error) { return f.c, nil },
		newPassID: func() string { return "pass-1" },
		timeout:   time.Minute,
	}
}

// logLines decodes the JSON log.
func logLines(t *testing.T, out string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		lines = append(lines, m)
	}
	return lines
}

// Parsing.

func TestParseRequiresEveryRuntimeVariableForARealPass(t *testing.T) {
	full := env(t, "/x")
	for _, v := range envVars {
		if !v.required {
			continue
		}
		t.Run(v.key.String(), func(t *testing.T) {
			// Arrange
			missing := map[string]string{}
			for k, val := range full {
				missing[k] = val
			}
			delete(missing, v.key.String())

			// Act
			_, err := parse(nil, getenv(missing), io.Discard)

			// Assert
			if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), v.key.String()) {
				t.Fatalf("want usage error naming %s, got %v", v.key.String(), err)
			}
		})
	}
}

func TestParseDefaultsAndOverrides(t *testing.T) {
	// Arrange
	e := env(t, "")
	delete(e, "FACTORY_PROFILE_PATH")
	e["FACTORY_RUBRIC_PATH"] = "/r.md"
	e["FACTORY_CONTROLLER_SERVICE_ACCOUNT"] = "ctl@p.iam.gserviceaccount.com"

	// Act
	s, err := parse(nil, getenv(e), io.Discard)

	// Assert
	if err != nil || s.ProfilePath != DefaultProfilePath || s.RubricPath != "/r.md" || !s.Once || s.PrintRelease || s.ControllerServiceAccount != "ctl@p.iam.gserviceaccount.com" {
		t.Fatalf("settings %+v err %v", s, err)
	}
	if s.TenantsDir != controller.DefaultTenantsDir || s.AgentModel != "openrouter/test-model" {
		t.Fatalf("task settings %+v", s)
	}
}

func TestParseRejectsBadFlagsAndArguments(t *testing.T) {
	cases := map[string][]string{"unknown flag": {"--bogus"}, "positional": {"extra"}}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			_, err := parse(args, getenv(env(t, "/x")), io.Discard)

			// Assert
			if !errors.Is(err, errUsage) {
				t.Fatalf("want errUsage, got %v", err)
			}
		})
	}
}

func TestParsePrintReleaseNeedsNoRuntimeEnvironment(t *testing.T) {
	// Act
	s, err := parse([]string{"--print-release"}, getenv(map[string]string{}), io.Discard)

	// Assert
	if err != nil || !s.PrintRelease {
		t.Fatalf("settings %+v err %v", s, err)
	}
}

// --print-release.

func writeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPrintReleasePrintsBothDigests(t *testing.T) {
	// Arrange
	profile := readRunfile(t, "infra/profiles/standard-v1.json")
	e := map[string]string{"WORKER_IMAGE_DIGEST": workerDigest, "PROFILE_DIGEST": deploy.Digest(profile), "FACTORY_PROFILE_PATH": writeFile(t, "p.json", profile)}
	var out, errOut bytes.Buffer

	// Act
	code := run([]string{"--print-release"}, getenv(e), &out, &errOut, deps{})

	// Assert
	if code != exitOK || out.String() != "worker="+workerDigest+" profile="+deploy.Digest(profile)+"\n" || errOut.Len() != 0 {
		t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
	}
}

func TestPrintReleaseRefuses(t *testing.T) {
	profile := readRunfile(t, "infra/profiles/standard-v1.json")
	good := writeFile(t, "p.json", profile)
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"missing worker digest":    {map[string]string{"PROFILE_DIGEST": deploy.Digest(profile), "FACTORY_PROFILE_PATH": good}, "WORKER_IMAGE_DIGEST"},
		"malformed profile digest": {map[string]string{"WORKER_IMAGE_DIGEST": workerDigest, "PROFILE_DIGEST": "sha256:short", "FACTORY_PROFILE_PATH": good}, "PROFILE_DIGEST"},
		"profile digest mismatch":  {map[string]string{"WORKER_IMAGE_DIGEST": workerDigest, "PROFILE_DIGEST": workerDigest, "FACTORY_PROFILE_PATH": good}, "does not match"},
		"profile file missing":     {map[string]string{"WORKER_IMAGE_DIGEST": workerDigest, "PROFILE_DIGEST": deploy.Digest(profile), "FACTORY_PROFILE_PATH": filepath.Join(t.TempDir(), "nope")}, "profile"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			var out, errOut bytes.Buffer

			// Act
			code := run([]string{"--print-release"}, getenv(tc.env), &out, &errOut, deps{})

			// Assert
			if code != exitError || out.Len() != 0 || !strings.Contains(errOut.String(), tc.want) {
				t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
			}
		})
	}
}

// Passes.

func TestRunUsageErrorExitsOne(t *testing.T) {
	// Arrange
	var errOut bytes.Buffer

	// Act
	code := run(nil, getenv(map[string]string{}), io.Discard, &errOut, deps{})

	// Assert
	if code != exitError || !strings.Contains(errOut.String(), "FACTORY_PROJECT") {
		t.Fatalf("code %d err %q", code, errOut.String())
	}
}

func TestRunWireFailureExitsOneWithoutASecretInTheLog(t *testing.T) {
	// Arrange
	var out bytes.Buffer
	d := deps{
		wire:      func(context.Context, settings) (*controller.Controller, error) { return nil, errors.New("no client") },
		newPassID: func() string { return "pass-1" },
		timeout:   time.Minute,
	}

	// Act
	code := run(nil, getenv(env(t, "/x")), &out, io.Discard, d)

	// Assert
	lines := logLines(t, out.String())
	if code != exitError || lines[0]["msg"] != "wire" || lines[0]["pass_id"] != "pass-1" || lines[0]["error"] != "no client" {
		t.Fatalf("code %d log %v", code, lines)
	}
}

func TestRunWithNothingToDoExitsZero(t *testing.T) {
	// Arrange
	f := newFakes(t, time.Now())
	var out bytes.Buffer

	// Act
	code := run(nil, getenv(env(t, "/x")), &out, io.Discard, f.deps())

	// Assert
	lines := logLines(t, out.String())
	if code != exitOK || lines[0]["msg"] != "nothing to claim" || lines[1]["msg"] != "pass complete" || lines[1]["release"] != "rev1" {
		t.Fatalf("code %d log %v", code, lines)
	}
}

func TestRunClaimsTheAdmittedItemAndLogsItemAndEpoch(t *testing.T) {
	// Arrange
	f := newFakes(t, time.Now())
	f.admit(t, "fixture-1", factoryv1.Item_STATE_ADMITTED)
	var out bytes.Buffer

	// Act
	code := run([]string{"--once"}, getenv(env(t, "/x")), &out, io.Discard, f.deps())

	// Assert
	lines := logLines(t, out.String())
	claimed := lines[1]
	switch {
	case code != exitOK:
		t.Fatalf("code %d log %v", code, lines)
	case lines[0]["msg"] != "nothing to observe" || lines[0]["item"] != "items/fixture-1":
		t.Fatalf("observe line %v", lines[0])
	case claimed["msg"] != "claimed" || claimed["item"] != "items/fixture-1" || claimed["epoch"] != 1.0 || claimed["job_id"] != "fixture-1-1":
		t.Fatalf("claim line %v", claimed)
	case len(f.jobs.Live()) != 1:
		t.Fatalf("live jobs %v", f.jobs.Live())
	}
	if strings.Contains(out.String(), "child-key") || strings.Contains(out.String(), "signed.example") {
		t.Fatalf("a credential reached the log: %s", out.String())
	}
}

// A pass that settles an attempt claims nothing (round-4 review, S2): the
// publisher's pass acts on the settled item first; the next controller
// pass claims again.
func TestRunObservesATerminalJobThenClaimsOnTheNextPass(t *testing.T) {
	// Arrange
	f := newFakes(t, time.Now())
	f.admit(t, "fixture-1", factoryv1.Item_STATE_ADMITTED)
	if code := run(nil, getenv(env(t, "/x")), io.Discard, io.Discard, f.deps()); code != exitOK {
		t.Fatalf("first pass %d", code)
	}
	f.jobs.SetState("fixture-1-1", batch.StateFailed, "boom")
	var out, next bytes.Buffer

	// Act
	code := run(nil, getenv(env(t, "/x")), &out, io.Discard, f.deps())
	nextCode := run(nil, getenv(env(t, "/x")), &next, io.Discard, f.deps())

	// Assert
	lines := logLines(t, out.String())
	if code != exitOK || lines[0]["msg"] != "observed" || lines[0]["outcome"] != "OUTCOME_INFRA_FAILURE" || lines[0]["epoch"] != 1.0 ||
		lines[1]["msg"] != "attempt settled; claiming on the next pass" || strings.Contains(out.String(), `"msg":"claimed"`) {
		t.Fatalf("code %d log %v", code, lines)
	}
	nextLines := logLines(t, next.String())
	if nextCode != exitOK || nextLines[0]["msg"] != "nothing to observe" || nextLines[1]["msg"] != "claimed" || nextLines[1]["epoch"] != 2.0 {
		t.Fatalf("next pass code %d log %v", nextCode, nextLines)
	}
}

func TestRunStuckJobExitsThree(t *testing.T) {
	// Arrange: a running attempt whose job was created past the queue
	// bound and never settles after the cancel (F07).
	f := newFakes(t, time.Now().Add(-3*time.Hour))
	f.jobs.CancelSettles = false
	item := f.admit(t, "fixture-1", factoryv1.Item_STATE_RUNNING)
	item.Epoch = 1
	item.Attempts = []*factoryv1.Attempt{{Epoch: 1, Kind: factoryv1.Attempt_KIND_WORK, JobId: "fixture-1-1", ReservedMicros: 5_000_000, CreateTime: timestamppb.Now()}}
	f.put(t, item.GetName(), item)
	f.put(t, controller.PilotStateName, &factoryv1.PilotState{ActiveItem: item.GetName(), Slot: &factoryv1.PilotState_Slot{Item: item.GetName(), Epoch: 1}, ReservedMicros: 5_000_000})
	if _, err := f.jobs.Create(context.Background(), jobSpec("fixture-1-1")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer

	// Act
	code := run(nil, getenv(env(t, "/x")), &out, io.Discard, f.deps())

	// Assert
	lines := logLines(t, out.String())
	if code != exitStuck || lines[0]["level"] != "ERROR" || !strings.Contains(lines[0]["msg"].(string), "STUCK JOB") {
		t.Fatalf("code %d log %v", code, lines)
	}
}

func jobSpec(id string) batch.JobSpec {
	return batch.JobSpec{
		JobID: id, Item: "fixture-1", Epoch: 1, Kind: factoryv1.Attempt_KIND_WORK,
		MachineType: "e2-standard-4", BootDiskGB: 50, RunBound: time.Hour,
		Image: workerImage + "@" + workerDigest, Network: "n", Subnet: "s",
		Env: map[string]string{batch.EnvRequestURL: "u", batch.EnvRequestSHA256: "d", batch.EnvCredentialsURL: "c"},
	}
}

func TestRunObserveFailureExitsOne(t *testing.T) {
	// Arrange
	f := newFakes(t, time.Now())
	f.admit(t, "fixture-1", factoryv1.Item_STATE_RUNNING)
	f.jobs.GetErr = errors.New("batch down")
	item := &factoryv1.Item{}
	data, _, _ := f.state.Get(context.Background(), "items/fixture-1")
	_ = proto.Unmarshal(data, item)
	item.Attempts = []*factoryv1.Attempt{{Epoch: 1, JobId: "fixture-1-1"}}
	f.put(t, item.GetName(), item)
	var out bytes.Buffer

	// Act
	code := run(nil, getenv(env(t, "/x")), &out, io.Discard, f.deps())

	// Assert
	lines := logLines(t, out.String())
	if code != exitError || lines[0]["msg"] != "pass failed" || !strings.Contains(lines[0]["error"].(string), "batch down") {
		t.Fatalf("code %d log %v", code, lines)
	}
}

func TestActiveItemErrors(t *testing.T) {
	// Arrange
	f := newFakes(t, time.Now())
	if _, err := f.state.Put(context.Background(), controller.PilotStateName, []byte{0xff, 0xff, 0xff}, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	_, decodeErr := activeItem(context.Background(), f.state)
	_, getErr := activeItem(context.Background(), failingStore{})

	// Assert
	if decodeErr == nil || !strings.Contains(decodeErr.Error(), "decode") {
		t.Fatalf("want a decode error, got %v", decodeErr)
	}
	if getErr == nil || !strings.Contains(getErr.Error(), "read pilot state") {
		t.Fatalf("want a read error, got %v", getErr)
	}
}

type failingStore struct{ store.Store }

func (failingStore) Get(context.Context, string) ([]byte, int64, error) {
	return nil, 0, errors.New("down")
}

func TestPassIDsAreHexAndDistinct(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		n := rapid.IntRange(2, 8).Draw(rt, "n")
		seen := map[string]bool{}

		// Act
		for range n {
			seen[newPassID()] = true
		}

		// Assert
		if len(seen) != n {
			rt.Fatalf("collision among %d pass IDs", n)
		}
		for id := range seen {
			if len(id) != 16 || strings.Trim(id, "0123456789abcdef") != "" {
				rt.Fatalf("pass id %q is not 16 hex chars", id)
			}
		}
	})
}

// Wiring.

// localClients are client options that reach a local HTTP server for
// Storage and never dial for Batch (the gRPC client connects lazily).
func localClients(t *testing.T) (storageOpts, batchOpts []option.ClientOption) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	t.Cleanup(srv.Close)
	storageOpts = []option.ClientOption{option.WithoutAuthentication(), option.WithEndpoint(srv.URL)}
	batchOpts = []option.ClientOption{
		option.WithoutAuthentication(), option.WithEndpoint("127.0.0.1:1"),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}
	return storageOpts, batchOpts
}

func wiringSettings(t *testing.T) settings {
	t.Helper()
	profile := readRunfile(t, "infra/profiles/standard-v1.json")
	return settings{
		Project: "p", Region: "us-central1", StateBucket: "state", Artifacts: "artifacts",
		WorkerImage: workerImage, WorkerDigest: workerDigest,
		ProfileDigest: deploy.Digest(profile), ProfilePath: writeFile(t, "p.json", profile),
		RubricPath:           writeFile(t, "rubric.md", []byte(rubricText)),
		TenantsDir:           t.TempDir(),
		TargetAllowlistPath:  testAllowlistPath(t),
		AgentModel:           "openrouter/m",
		WorkerServiceAccount: "worker@p.iam.gserviceaccount.com",
		ModelParentSecret:    parentKey,
		ReaderAppID:          101,
		ReaderAppKeySecret:   readerKey,
	}
}

func TestWireGCPBuildsAValidControllerOverTheRealAdapters(t *testing.T) {
	// Arrange
	s := wiringSettings(t)
	s.ControllerServiceAccount = "ctl@p.iam.gserviceaccount.com"
	storageOpts, batchOpts := localClients(t)

	// Act
	c, err := wireGCP(context.Background(), s, storageOpts, batchOpts)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	signer, ok := c.Preparer.Signer.(*gcp.Signer)
	keys, okKeys := c.Preparer.Keys.(*gcp.ModelKeys)
	switch {
	case !ok || signer.Bucket != "artifacts" || signer.ServiceAccount != "ctl@p.iam.gserviceaccount.com":
		t.Fatalf("signer %+v", c.Preparer.Signer)
	case !okKeys || keys.ParentSecret != parentKey:
		t.Fatalf("keys %+v", c.Preparer.Keys)
	case c.Config.Validate() != nil:
		t.Fatalf("config: %v", c.Config.Validate())
	case c.Config.Rubric.GetPath() != RubricRepositoryPath || len(c.Config.Rubric.GetSha256()) != 64:
		t.Fatalf("rubric %v", c.Config.Rubric)
	case c.Preparer.Task.Validate() != nil || c.Preparer.Task.Admitted != c.State ||
		c.Preparer.Task.Tenants != controller.TenantDir(s.TenantsDir) || c.Preparer.Task.AgentModel != "openrouter/m":
		t.Fatalf("task %+v", c.Preparer.Task)
	}
	// The bundler fetches with the reader App, whose key is read by
	// reference through Secret Manager.
	bundler, ok := c.Preparer.Bundler.(*gcp.SourceBundler)
	if !ok || bundler.Base != gcp.DefaultGitHubBase {
		t.Fatalf("bundler %+v", c.Preparer.Bundler)
	}
	reader, ok := bundler.Tokens.(*github.Client)
	switch {
	case !ok || reader.App == nil:
		t.Fatalf("token source %+v", bundler.Tokens)
	case reader.App.ID != 101 || reader.App.KeySecret != readerKey:
		t.Fatalf("reader app %d %q", reader.App.ID, reader.App.KeySecret)
	case reader.App.Secrets != keys.Secrets:
		t.Fatal("the App key is not read through the controller's Secret Manager")
	}
}

func TestWireGCPTakesTheSigningIdentityFromMetadata(t *testing.T) {
	// Arrange
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "controller@p.iam.gserviceaccount.com")
	}))
	t.Cleanup(meta.Close)
	old := metadataBase
	metadataBase = meta.URL
	t.Cleanup(func() { metadataBase = old })
	storageOpts, batchOpts := localClients(t)

	// Act
	c, err := wireGCP(context.Background(), wiringSettings(t), storageOpts, batchOpts)

	// Assert
	if err != nil || c.Preparer.Signer.(*gcp.Signer).ServiceAccount != "controller@p.iam.gserviceaccount.com" {
		t.Fatalf("err %v signer %+v", err, c)
	}
}

func TestWireGCPRefuses(t *testing.T) {
	cases := map[string]struct {
		edit func(*testing.T, *settings)
		want string
	}{
		"profile missing": {func(t *testing.T, s *settings) { s.ProfilePath = filepath.Join(t.TempDir(), "nope") }, "profile"},
		"profile digest":  {func(_ *testing.T, s *settings) { s.ProfileDigest = workerDigest }, "does not match"},
		"profile malformed": {func(t *testing.T, s *settings) {
			bad := []byte(`{"name":"x"}`)
			s.ProfilePath, s.ProfileDigest = writeFile(t, "bad.json", bad), deploy.Digest(bad)
		}, "profile"},
		"rubric missing":  {func(t *testing.T, s *settings) { s.RubricPath = filepath.Join(t.TempDir(), "nope") }, "rubric"},
		"metadata absent": {func(_ *testing.T, s *settings) { s.ControllerServiceAccount = "" }, "signing identity"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			old := metadataBase
			metadataBase = "http://127.0.0.1:1"
			t.Cleanup(func() { metadataBase = old })
			s := wiringSettings(t)
			s.ControllerServiceAccount = "ctl@p.iam.gserviceaccount.com"
			tc.edit(t, &s)
			storageOpts, batchOpts := localClients(t)

			// Act
			_, err := wireGCP(context.Background(), s, storageOpts, batchOpts)

			// Assert
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestWireGCPReportsClientFailures(t *testing.T) {
	// Arrange
	s := wiringSettings(t)
	s.ControllerServiceAccount = "ctl@p.iam.gserviceaccount.com"
	storageOpts, batchOpts := localClients(t)

	// Act
	// WithoutAuthentication and an API key together are refused by every
	// client as "multiple credential options".
	conflicting := []option.ClientOption{option.WithoutAuthentication(), option.WithAPIKey("k")}
	_, storageErr := wireGCP(context.Background(), s, conflicting, batchOpts)
	_, batchErr := wireGCP(context.Background(), s, storageOpts, conflicting)

	// Assert
	if storageErr == nil || !strings.Contains(storageErr.Error(), "storage client") {
		t.Fatalf("storage client error not reported: %v", storageErr)
	}
	if batchErr == nil || !strings.Contains(batchErr.Error(), "batch client") {
		t.Fatalf("batch client error not reported: %v", batchErr)
	}
}

func TestParseRefusesAReaderAppIDThatIsNotAPositiveInteger(t *testing.T) {
	for _, id := range []string{"abc", "0", "-3", "1.5"} {
		t.Run(id, func(t *testing.T) {
			// Arrange
			e := env(t, "/x")
			e["FACTORY_READER_APP_ID"] = id

			// Act
			_, err := parse(nil, getenv(e), io.Discard)

			// Assert
			if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), "FACTORY_READER_APP_ID") {
				t.Fatalf("want usage error, got %v", err)
			}
		})
	}
}

// pointAt sets a package variable for the test.
func pointAt(t *testing.T, v *string, value string) {
	t.Helper()
	old := *v
	*v = value
	t.Cleanup(func() { *v = old })
}

func TestWiredBundlerResolvesTheReaderInstallationOfTheItemsRepository(t *testing.T) {
	// Arrange: the metadata server's token reads the reader App key from
	// Secret Manager; the GitHub API knows no installation on the
	// repository.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+strings.SplitN(r.Header.Get("Authorization"), ".", 2)[0])
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			_, _ = io.WriteString(w, `{"access_token":"ya29.ctl"}`)
		case strings.HasSuffix(r.URL.Path, ":access"):
			_ = json.NewEncoder(w).Encode(map[string]any{"payload": map[string]string{"data": base64.StdEncoding.EncodeToString(pemKey)}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	pointAt(t, &metadataBase, srv.URL)
	pointAt(t, &secretManagerBase, srv.URL)
	pointAt(t, &githubAPIBase, srv.URL)
	s := wiringSettings(t)
	s.ControllerServiceAccount = "ctl@p.iam.gserviceaccount.com"
	storageOpts, batchOpts := localClients(t)
	c, err := wireGCP(context.Background(), s, storageOpts, batchOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	_, err = c.Preparer.Bundler.Bundle(context.Background(), repository, baseSHA)

	// Assert: the failure is explicit, and the path was the reader App's.
	if !errors.Is(err, github.ErrNotInstalled) {
		t.Fatalf("want ErrNotInstalled, got %v", err)
	}
	want := []string{
		"GET /computeMetadata/v1/instance/service-accounts/default/token ",
		"GET /v1/" + readerKey + "/versions/latest:access Bearer ya29",
		"GET /repos/" + repository + "/installation Bearer eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s", strings.Join(seen, "\n"))
	}
}

func TestLoadConfig_EnforcesSingleAttemptPolicy(t *testing.T) {
	s := wiringSettings(t)
	cfg, err := loadConfig(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.AdmitTargetRepo(repository, baseSHA, cfg.TargetAllowlist); err != nil {
		t.Fatal(err)
	}
	if !cfg.SingleAttempt {
		t.Fatal("expected loadConfig to set SingleAttempt=true")
	}
	if cfg.InfraCap != 1 || cfg.SemanticCap != 1 || cfg.QuotaCap != 1 {
		t.Fatalf("expected caps to be 1, got infra=%d semantic=%d quota=%d", cfg.InfraCap, cfg.SemanticCap, cfg.QuotaCap)
	}
	if cfg.PilotTotalMicros != 5_000_000 {
		t.Fatalf("expected PilotTotalMicros=5000000, got %d", cfg.PilotTotalMicros)
	}
}
