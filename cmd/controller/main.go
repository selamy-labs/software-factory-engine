// Command controller is the factory's controller Cloud Run Job
// (specs/002-single-worker-batch-pilot/plan.md *Passes*, T026): one bounded
// pass per invocation, Observe for the active item then Claim, over the
// real Cloud Storage, Cloud Batch, IAM Credentials, Secret Manager and
// OpenRouter adapters. `--print-release` is the B10 dry pass: it prints the
// worker and profile digests the pass would render and refuses a
// PROFILE_DIGEST that does not match the profile file baked into the image.
//
// Exit codes: 0 the pass completed (a pass with nothing to do included),
// 1 any error, 3 controller.ErrStuckJob (the job did not settle after the
// cancel; the item and slot stay, the next tick retries). Logs are JSON
// lines on stdout with pass_id, item and epoch; no secret value is ever
// logged: the adapters return handles, never key material, and the log
// carries only names, epochs, outcomes and error strings from this
// repository's own packages.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	"io"
	"log/slog"
	"os"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

// Exit codes.
const (
	exitOK    = 0
	exitError = 1
	exitStuck = 3
)

// passTimeout bounds one invocation (contracts/infrastructure.md,
// *Invocation*: a pass is bounded, 4 min). It is the controller's
// Config.PassTimeout too, which reconcileSlot waits out before it retires a
// slot whose claim is unrecorded.
const passTimeout = controller.DefaultPassTimeout

// Defaults for the files the controller image bakes in
// (//infra/image:controller_image).
const (
	DefaultProfilePath = "/infra/profiles/standard-v1.json"
	DefaultRubricPath  = "/specs/002-single-worker-batch-pilot/rubric.md"
	// RubricRepositoryPath is the path the rubric is pinned under in every
	// review request (contracts/review.md).
	RubricRepositoryPath = "specs/002-single-worker-batch-pilot/rubric.md"
)

func main() {
	os.Exit(run(os.Args[1:], func(k credentials.Key) string { return credentials.Getenv(k) }, os.Stdout, os.Stderr, deps{
		wire: func(ctx context.Context, s settings) (*controller.Controller, error) {
			return wireGCP(ctx, s, nil, nil)
		},
		newPassID: newPassID,
		timeout:   passTimeout,
	}))
}

// deps is what run needs beyond the command line and the environment, so
// a test runs the whole binary logic over fakes.
type deps struct {
	// wire builds the controller over real or fake ports.
	wire func(ctx context.Context, s settings) (*controller.Controller, error)
	// newPassID names the pass in every log line.
	newPassID func() string
	// timeout bounds the pass.
	timeout time.Duration
}

// settings is the runtime binding of one invocation: the environment the
// runtime root sets (contracts/infrastructure.md layer 10) plus the files
// the image bakes in.
type settings struct {
	Project, Region            string
	StateBucket, Artifacts     string
	Release                    string
	WorkerImage, WorkerDigest  string
	ProfileDigest, ProfilePath string
	RubricPath                 string
	TenantsDir                 string
	TargetAllowlistPath        string
	AgentModel                 string
	WorkerServiceAccount       string
	ControllerServiceAccount   string
	ModelParentSecret          string
	ReaderAppID                int64
	ReaderAppKeySecret         string
	PrintRelease, Once         bool
}

// envVars are the required environment variables and the settings fields
// they fill.
var envVars = []struct {
	key      credentials.Key
	required bool
	set      func(*settings, string)
}{
	{credentials.KeyFactoryProject, true, func(s *settings, v string) { s.Project = v }},
	{credentials.KeyFactoryRegion, true, func(s *settings, v string) { s.Region = v }},
	{credentials.KeyFactoryStateBucket, true, func(s *settings, v string) { s.StateBucket = v }},
	{credentials.KeyFactoryArtifactsBucket, true, func(s *settings, v string) { s.Artifacts = v }},
	{credentials.KeyFactoryRelease, true, func(s *settings, v string) { s.Release = v }},
	{credentials.KeyFactoryWorkerImage, true, func(s *settings, v string) { s.WorkerImage = v }},
	{credentials.KeyWorkerImageDigest, true, func(s *settings, v string) { s.WorkerDigest = v }},
	{credentials.KeyProfileDigest, true, func(s *settings, v string) { s.ProfileDigest = v }},
	{credentials.KeyFactoryWorkerServiceAccount, true, func(s *settings, v string) { s.WorkerServiceAccount = v }},
	{credentials.KeyFactoryModelParentSecret, true, func(s *settings, v string) { s.ModelParentSecret = v }},
	{credentials.KeyFactoryReaderAppID, true, func(s *settings, v string) { s.ReaderAppID = parseAppID(v) }},
	{credentials.KeyFactoryReaderAppKeySecret, true, func(s *settings, v string) { s.ReaderAppKeySecret = v }},
	{credentials.KeyFactoryControllerServiceAccount, false, func(s *settings, v string) { s.ControllerServiceAccount = v }},
	{credentials.KeyFactoryProfilePath, false, func(s *settings, v string) { s.ProfilePath = v }},
	{credentials.KeyFactoryRubricPath, false, func(s *settings, v string) { s.RubricPath = v }},
	{credentials.KeyFactoryTargetAllowlistPath, true, func(s *settings, v string) { s.TargetAllowlistPath = v }},
	{credentials.KeyFactoryTenantsDir, false, func(s *settings, v string) { s.TenantsDir = v }},
	{credentials.KeyFactoryAgentModel, true, func(s *settings, v string) { s.AgentModel = v }},
}

// errUsage is a command-line or environment mistake.
var errUsage = errors.New("controller: usage")

// parse reads the flags and the environment. The dry pass needs only the
// two digests and the profile file; a real pass needs everything.
func parse(args []string, getenv func(credentials.Key) string, stderr io.Writer) (settings, error) {
	s := settings{ProfilePath: DefaultProfilePath, RubricPath: DefaultRubricPath, TenantsDir: controller.DefaultTenantsDir}
	fs := flag.NewFlagSet("controller", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&s.Once, "once", true, "run one pass (Observe, then Claim) and exit")
	fs.BoolVar(&s.PrintRelease, "print-release", false, "print the worker and profile digests and exit (B10 dry pass)")
	if err := fs.Parse(args); err != nil {
		return settings{}, fmt.Errorf("%w: %v", errUsage, err)
	}
	if fs.NArg() != 0 {
		return settings{}, fmt.Errorf("%w: unexpected arguments %v", errUsage, fs.Args())
	}
	for _, v := range envVars {
		value := getenv(v.key)
		if value == "" && v.required && !s.PrintRelease {
			return settings{}, fmt.Errorf("%w: %s is not set", errUsage, v.key.String())
		}
		if value != "" {
			v.set(&s, value)
		}
	}
	if !s.PrintRelease && s.ReaderAppID <= 0 {
		return settings{}, fmt.Errorf("%w: FACTORY_READER_APP_ID %q is not a positive integer", errUsage, getenv(credentials.KeyFactoryReaderAppID))
	}
	return s, nil
}

// parseAppID reads a GitHub App ID; anything but a positive decimal
// integer is 0, which parse refuses.
func parseAppID(v string) int64 {
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func run(args []string, getenv func(credentials.Key) string, stdout, stderr io.Writer, d deps) int {
	s, err := parse(args, getenv, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	if s.PrintRelease {
		return printRelease(getenv, s.ProfilePath, stdout, stderr)
	}
	log := slog.New(slog.NewJSONHandler(stdout, nil)).With("pass_id", d.newPassID(), "release", s.Release)
	ctx, cancel := context.WithTimeout(context.Background(), d.timeout)
	defer cancel()
	ctx, shutdownTelemetry := telemetry.Boot(ctx, getenv, "controller", s.Release)
	defer shutdownTelemetry()
	c, err := d.wire(ctx, s)
	if err != nil {
		log.Error("wire", "error", err.Error())
		return exitError
	}
	if err := pass(ctx, c, log); err != nil {
		if errors.Is(err, controller.ErrStuckJob) {
			log.Error("STUCK JOB: not terminal after cancel; slot and item kept for the next pass", "error", err.Error())
			return exitStuck
		}
		log.Error("pass failed", "error", err.Error())
		return exitError
	}
	log.Info("pass complete")
	return exitOK
}

// printRelease is the --print-release dry pass (P04, B10): the digests
// from the environment, checked against the profile file in the image.
func printRelease(getenv func(credentials.Key) string, profilePath string, stdout, stderr io.Writer) int {
	release, err := controller.PrintRelease(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	profile, err := os.ReadFile(profilePath)
	if err != nil {
		fmt.Fprintf(stderr, "controller: profile: %v\n", err)
		return exitError
	}
	if got := deploy.Digest(profile); got != release.ProfileDigest {
		fmt.Fprintf(stderr, "controller: PROFILE_DIGEST %s does not match %s (%s)\n", release.ProfileDigest, profilePath, got)
		return exitError
	}
	fmt.Fprintln(stdout, release.String())
	return exitOK
}

// pass is one controller pass (controller.Pass): Observe the active item,
// then Claim unless the observe settled an attempt.
func pass(ctx context.Context, c *controller.Controller, log *slog.Logger) error {
	active, err := activeItem(ctx, c.State)
	if err != nil {
		return err
	}
	obs, claim, err := c.Pass(ctx, active)
	if err != nil {
		return err
	}
	if obs != nil {
		log.Info("observed", "item", obs.Item, "epoch", obs.Epoch, "outcome", obs.Outcome.String(),
			"reason", obs.Reason, "state", obs.State.String(), "settled_micros", obs.SettledMicros, "job_deleted", obs.JobDeleted)
		log.Info("attempt settled; claiming on the next pass")
		return nil
	}
	if active != "" {
		log.Info("nothing to observe", "item", active)
	}
	if claim == nil {
		log.Info("nothing to claim")
		return nil
	}
	log.Info("claimed", "item", claim.Item, "epoch", claim.Epoch, "kind", claim.Kind.String(),
		"job_id", claim.JobID, "adopted", claim.Adopted, "parked", claim.Parked, "reason", claim.Reason)
	return nil
}

// activeItem reads PilotState.active_item; empty when there is none.
func activeItem(ctx context.Context, state store.Store) (string, error) {
	data, _, err := state.Get(ctx, controller.PilotStateName)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("controller: read pilot state: %w", err)
	}
	pilot := &factoryv1.PilotState{}
	if err := proto.Unmarshal(data, pilot); err != nil {
		return "", fmt.Errorf("controller: decode pilot state: %w", err)
	}
	return pilot.GetActiveItem(), nil
}

func newPassID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
