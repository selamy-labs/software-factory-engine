// Command recording-poller polls configured repositories for eligible
// pull_request CI runs and dispatches the trusted recording-publisher Cloud Run Job.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/gcp"
	"github.com/selamy-labs/software-factory-engine/internal/github"
)

const (
	defaultMaxDispatch = 10
	pollTimeout        = 5 * time.Minute
)

var (
	gcpProjectPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	gcpRegionPattern  = regexp.MustCompile(`^[a-z0-9-]+$`)
	jobShortPattern   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	jobPathPattern    = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/locations/[a-z0-9-]+/jobs/[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Endpoints used by deployed wiring; tests override them with local httptest servers.
var (
	metadataBase      = gcp.DefaultMetadataBase
	secretManagerBase = gcp.DefaultSecretManagerBase
	githubAPIBase     = github.DefaultAPIBase
	cloudRunBase      = gcp.DefaultCloudRunBase
)

type settings struct {
	Project      string
	Region       string
	PublisherJob string
	AppID        int64
	AppKeySecret string
	MaxDispatch  int
}

var errUsage = errors.New("recording-poller: usage")

func parseSettings(args []string, getenv func(credentials.Key) string, stderr io.Writer) (settings, error) {
	fs := flag.NewFlagSet("recording-poller", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return settings{}, fmt.Errorf("%w: %v", errUsage, err)
	}
	if fs.NArg() != 0 {
		return settings{}, fmt.Errorf("%w: unexpected arguments %v", errUsage, fs.Args())
	}
	s := settings{
		Project:      getenv(credentials.KeyFactoryProject),
		Region:       getenv(credentials.KeyFactoryRegion),
		AppKeySecret: getenv(credentials.KeyFactoryPublisherAppKeySecret),
		MaxDispatch:  defaultMaxDispatch,
	}
	if !gcpProjectPattern.MatchString(s.Project) {
		return settings{}, fmt.Errorf("%w: invalid FACTORY_PROJECT", errUsage)
	}
	if !gcpRegionPattern.MatchString(s.Region) {
		return settings{}, fmt.Errorf("%w: invalid FACTORY_REGION", errUsage)
	}
	job, err := resolvePublisherJob(s.Project, s.Region, getenv(credentials.KeyFactoryRecordingPublisherJob))
	if err != nil {
		return settings{}, err
	}
	s.PublisherJob = job
	appID, err := parsePositiveInt64(getenv(credentials.KeyFactoryPublisherAppID), "FACTORY_PUBLISHER_APP_ID")
	if err != nil {
		return settings{}, err
	}
	s.AppID = appID
	if s.AppKeySecret == "" {
		return settings{}, fmt.Errorf("%w: FACTORY_PUBLISHER_APP_KEY_SECRET is not set", errUsage)
	}
	maxDispatch, err := parseOptionalMaxDispatch(getenv(credentials.KeyFactoryPollerMaxDispatch))
	if err != nil {
		return settings{}, err
	}
	s.MaxDispatch = maxDispatch
	return s, nil
}

func resolvePublisherJob(project, region, raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: FACTORY_RECORDING_PUBLISHER_JOB is not set", errUsage)
	}
	if strings.HasPrefix(raw, "projects/") {
		if !jobPathPattern.MatchString(raw) {
			return "", fmt.Errorf("%w: invalid FACTORY_RECORDING_PUBLISHER_JOB resource path", errUsage)
		}
		return raw, nil
	}
	if !jobShortPattern.MatchString(raw) {
		return "", fmt.Errorf("%w: invalid FACTORY_RECORDING_PUBLISHER_JOB name", errUsage)
	}
	return fmt.Sprintf("projects/%s/locations/%s/jobs/%s", project, region, raw), nil
}

func parsePositiveInt64(raw, name string) (int64, error) {
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("%w: %s %q is not a positive integer", errUsage, name, raw)
	}
	return v, nil
}

func parseOptionalMaxDispatch(raw string) (int, error) {
	if raw == "" {
		return defaultMaxDispatch, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 {
		return 0, fmt.Errorf("%w: FACTORY_POLLER_MAX_DISPATCH %q is not a positive integer", errUsage, raw)
	}
	return v, nil
}

func deployed(s settings, log *slog.Logger) poller {
	metadata := &gcp.Metadata{Base: metadataBase}
	secrets := &gcp.SecretManager{Tokens: metadata, Base: secretManagerBase}
	gh := &github.Client{
		App: &github.App{
			ID:        s.AppID,
			KeySecret: s.AppKeySecret,
			Secrets:   secrets,
			APIBase:   githubAPIBase,
		},
		APIBase: githubAPIBase,
	}
	cr := &gcp.CloudRunJobs{Tokens: metadata, Base: cloudRunBase}
	return poller{
		policyPath:  policyPath,
		apiBase:     githubAPIBase,
		appID:       s.AppID,
		jobName:     s.PublisherJob,
		maxDispatch: s.MaxDispatch,
		mint:        gh.RecordingPollerToken,
		runJob:      cr.RunJob,
		now:         time.Now,
		log:         log,
	}
}

func run(args []string, getenv func(credentials.Key) string, stdout, stderr io.Writer, wire func(settings, *slog.Logger) poller) int {
	s, err := parseSettings(args, getenv, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	log := slog.New(slog.NewJSONHandler(stdout, nil))
	ctx, cancel := context.WithTimeout(context.Background(), pollTimeout)
	defer cancel()
	p := wire(s, log)
	summary, err := p.poll(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		log.Error("poll failed", "targets", summary.Targets, "dispatched", summary.Dispatched, "error", err.Error())
		return 1
	}
	_ = json.NewEncoder(stdout).Encode(summary)
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], func(k credentials.Key) string { return credentials.Getenv(k) }, os.Stdout, os.Stderr, deployed))
}
