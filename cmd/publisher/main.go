// Command publisher is the factory's publisher Cloud Run Job
// (specs/002-single-worker-batch-pilot/plan.md *Passes*,
// contracts/publication.md): one bounded publisher.Pass per invocation over
// the real Cloud Storage buckets and GitHub as the `factory-publisher` App,
// with the tenant policies and the review rubric baked into the image
// (//infra/image:publisher_image).
//
// Exit codes: 0 the pass completed (nothing to do, and another live pass
// holding the lease, included); 1 any error. publisher.ErrPolicyUndecided
// (the active item's tenant policy has an undecided field) is logged at
// ERROR with `POLICY UNDECIDED` and exits 0: nothing changed, retrying
// cannot help until the operator decides the policy, and a failed
// execution would only make the scheduler churn. Logs are JSON lines on
// stdout with pass_id, release and item; no secret value is ever logged:
// the App key and installation tokens never leave internal/github.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	"io"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
)

// Exit codes.
const (
	exitOK    = 0
	exitError = 1
)

// passTimeout bounds one invocation (contracts/infrastructure.md,
// *Invocation*: a pass is bounded, 4 min); the lease (5 min) outlives it.
const passTimeout = 4 * time.Minute

// Defaults for the files the publisher image bakes in
// (//infra/image:publisher_image).
const (
	DefaultTenantsDir = "/infra/profiles/tenants"
	DefaultRubricPath = "/specs/002-single-worker-batch-pilot/rubric.md"
	// RubricRepositoryPath is the path the rubric is pinned under; it must
	// equal the controller's (cmd/controller RubricRepositoryPath), since
	// the receipt step refuses a review request pinned differently.
	RubricRepositoryPath = "specs/002-single-worker-batch-pilot/rubric.md"
)

func main() {
	os.Exit(run(os.Args[1:], func(k credentials.Key) string { return credentials.Getenv(k) }, os.Stdout, os.Stderr, deps{
		wire: func(ctx context.Context, s settings, passID string, log *slog.Logger) (passer, error) {
			return wireGCP(ctx, s, passID, log, nil)
		},
		newPassID: newPassID,
		timeout:   passTimeout,
	}))
}

// passer is one publisher tick; *publisher.Publisher implements it.
type passer interface {
	Pass(ctx context.Context) (*publisher.Report, error)
}

// deps is what run needs beyond the command line and the environment, so
// a test runs the whole binary logic over fakes.
type deps struct {
	// wire builds the pass over real or fake ports.
	wire func(ctx context.Context, s settings, passID string, log *slog.Logger) (passer, error)
	// newPassID names the pass: the lease holder and every log line.
	newPassID func() string
	// timeout bounds the pass.
	timeout time.Duration
}

// settings is the runtime binding of one invocation: the environment the
// runtime root sets (contracts/infrastructure.md layer 10) plus the files
// the image bakes in.
type settings struct {
	StateBucket, Artifacts string
	Release                string
	PublisherAppID         int64
	PublisherAppKeySecret  string
	TenantsDir, RubricPath string
}

// envVars are the environment variables and the settings fields they fill.
var envVars = []struct {
	key      credentials.Key
	required bool
	set      func(*settings, string)
}{
	{credentials.KeyFactoryStateBucket, true, func(s *settings, v string) { s.StateBucket = v }},
	{credentials.KeyFactoryArtifactsBucket, true, func(s *settings, v string) { s.Artifacts = v }},
	{credentials.KeyFactoryRelease, true, func(s *settings, v string) { s.Release = v }},
	{credentials.KeyFactoryPublisherAppID, true, func(s *settings, v string) { s.PublisherAppID = parseAppID(v) }},
	{credentials.KeyFactoryPublisherAppKeySecret, true, func(s *settings, v string) { s.PublisherAppKeySecret = v }},
	{credentials.KeyFactoryTenantsDir, false, func(s *settings, v string) { s.TenantsDir = v }},
	{credentials.KeyFactoryRubricPath, false, func(s *settings, v string) { s.RubricPath = v }},
}

// errUsage is a command-line or environment mistake.
var errUsage = errors.New("publisher: usage")

// parse reads the (flag-free) command line and the environment.
func parse(args []string, getenv func(credentials.Key) string, stderr io.Writer) (settings, error) {
	s := settings{TenantsDir: DefaultTenantsDir, RubricPath: DefaultRubricPath}
	fs := flag.NewFlagSet("publisher", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return settings{}, fmt.Errorf("%w: %v", errUsage, err)
	}
	if fs.NArg() != 0 {
		return settings{}, fmt.Errorf("%w: unexpected arguments %v", errUsage, fs.Args())
	}
	for _, v := range envVars {
		value := getenv(v.key)
		if value == "" && v.required {
			return settings{}, fmt.Errorf("%w: %s is not set", errUsage, v.key.String())
		}
		if value != "" {
			v.set(&s, value)
		}
	}
	if s.PublisherAppID <= 0 {
		return settings{}, fmt.Errorf("%w: FACTORY_PUBLISHER_APP_ID %q is not a positive integer", errUsage, getenv(credentials.KeyFactoryPublisherAppID))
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
	passID := d.newPassID()
	log := slog.New(slog.NewJSONHandler(stdout, nil)).With("pass_id", passID, "release", s.Release)
	ctx, cancel := context.WithTimeout(context.Background(), d.timeout)
	defer cancel()
	ctx, shutdownTelemetry := telemetry.Boot(ctx, getenv, "publisher", s.Release)
	defer shutdownTelemetry()
	p, err := d.wire(ctx, s, passID, log)
	if err != nil {
		log.Error("wire", "error", err.Error())
		return exitError
	}
	report, err := p.Pass(ctx)
	if report == nil {
		report = &publisher.Report{}
	}
	switch {
	case errors.Is(err, publisher.ErrPolicyUndecided):
		log.Error("POLICY UNDECIDED: the tenant policy has an undecided field; nothing was published and nothing changed until the operator decides it",
			"item", report.Item, "error", err.Error())
		return exitOK
	case err != nil:
		log.Error("pass failed", "item", report.Item, "state", report.State.String(), "actions", report.Actions, "error", err.Error())
		return exitError
	case !report.Held:
		log.Info("lease held by another live pass; nothing done")
		return exitOK
	}
	log.Info("pass complete", "item", report.Item, "state", report.State.String(), "actions", report.Actions)
	return exitOK
}

func newPassID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
