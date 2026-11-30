// Command recording-publisher processes one native CI run for a configured repository.
// The deployed target map and program image are controlled by the publisher operator.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/gcp"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

const policyPath = "/etc/factory/recording-targets.json"
const runnerPath = "/opt/factory/recording/publish_recording.py"

var repoKey = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

// An absent list leaves the producer as the only workflow. Explicit policy
// input must be an array of distinct positive native workflow IDs.
type workflowIDs []int64

func (w *workflowIDs) UnmarshalJSON(data []byte) error {
	var ids []int64
	if err := json.Unmarshal(data, &ids); err != nil || ids == nil {
		return errors.New("required_workflow_ids must be an array of integers")
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return errors.New("required workflow IDs must be positive and distinct")
		}
		seen[id] = true
	}
	*w = ids
	return nil
}

type target struct {
	RequiredWorkflows workflowIDs `json:"required_workflow_ids"`
	WorkflowBlobSHA   string      `json:"workflow_blob_sha"`
	AppSlug           string      `json:"app_slug"`
	WorkflowID        int64       `json:"workflow_id"`
	Artifact          string      `json:"artifact"`
	Prefix            string      `json:"prefix"`
	Checkout          string      `json:"checkout"`
}

func validateRequest(args []string, appID int64) error {
	if len(args) != 4 || !repoKey.MatchString(args[0]) || appID <= 0 {
		return errors.New("expected repository, PR number, run ID and attempt")
	}
	for _, value := range args[1:] {
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil || number < 1 || strconv.FormatInt(number, 10) != value {
			return errors.New("invalid native run identifier")
		}
	}
	return nil
}

func configuredTarget(policy []byte, repo string) (target, error) {
	var targets map[string]target
	dec := json.NewDecoder(bytes.NewReader(policy))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&targets); err != nil {
		return target{}, errors.New("invalid recording target policy")
	}
	t, ok := targets[repo]
	if !ok || t.AppSlug == "" || t.WorkflowID < 1 || t.Artifact == "" || (t.Checkout != "head" && t.Checkout != "merge") {
		return target{}, errors.New("repository has no complete recording target")
	}
	return t, nil
}

func invocation(policy []byte, args []string, appID int64) ([]string, error) {
	if err := validateRequest(args, appID); err != nil {
		return nil, err
	}
	t, err := configuredTarget(policy, args[0])
	if err != nil {
		return nil, err
	}
	childArgs := []string{"--repo", args[0], "--pr", args[1], "--run", args[2], "--attempt", args[3], "--app-id", strconv.FormatInt(appID, 10), "--app-slug", t.AppSlug, "--workflow-id", strconv.FormatInt(t.WorkflowID, 10), "--artifact", strings.ReplaceAll(t.Artifact, "{attempt}", args[3]), "--prefix", t.Prefix, "--checkout", t.Checkout}
	if t.WorkflowBlobSHA != "" {
		if ok, _ := regexp.MatchString(`^[0-9a-f]{40}$`, t.WorkflowBlobSHA); !ok {
			return nil, errors.New("invalid workflow blob SHA")
		}
		childArgs = append(childArgs, "--workflow-blob-sha", t.WorkflowBlobSHA)
	}
	for _, id := range t.RequiredWorkflows {
		childArgs = append(childArgs, "--required-workflow-id", strconv.FormatInt(id, 10))
	}
	return childArgs, nil
}

// The deployed launcher fixes the policy, script, interpreter and identity.
type launcher struct {
	policy  string
	program string
	appID   int64
	mint    func(context.Context, string, string) (string, error)
}

func deployed() launcher {
	appID, _ := strconv.ParseInt(credentials.Getenv(credentials.KeyFactoryPublisherAppID), 10, 64)
	client := github.Client{App: &github.App{ID: appID, KeySecret: credentials.Getenv(credentials.KeyFactoryPublisherAppKeySecret), Secrets: &gcp.SecretManager{Tokens: &gcp.Metadata{}}}}
	return launcher{policy: policyPath, program: runnerPath, appID: appID, mint: client.RecordingToken}
}

func (l launcher) execute(ctx context.Context, args []string) error {
	policy, err := os.ReadFile(l.policy)
	if err != nil {
		return fmt.Errorf("read mounted target policy: %w", err)
	}
	childArgs, err := invocation(policy, args, l.appID)
	if err != nil {
		return err
	}
	owner, repo, _ := strings.Cut(args[0], "/")
	token, err := l.mint(ctx, owner, repo)
	if err != nil {
		return errors.New("could not mint scoped recording token for the configured repository")
	}
	return runPublisher(ctx, l.program, childArgs, token, os.Stdout)
}

// Only the trusted child receives this credential. Discard its diagnostics and
// emit output only after a successful exit so failures cannot echo the pipe.
func runPublisher(ctx context.Context, script string, args []string, token string, output io.Writer) error {
	if len(token) == 0 || len(token) > 8192 {
		return errors.New("invalid recording token size")
	}
	var stdout bytes.Buffer
	options := procrun.Options{
		Env:   []string{"PATH=/usr/bin:/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"},
		Stdin: strings.NewReader(token), Stdout: &stdout, Stderr: io.Discard,
		Timeout: 10 * time.Minute, WaitDelay: time.Second,
	}
	childArgs := append([]string{"-E", "-s", "-B", script}, args...)
	result, err := procrun.Run(ctx, options, procrun.NewRecordingPythonProgram(), childArgs...)
	if err != nil {
		return formatSubprocessError(result, err, token)
	}
	if bytes.Contains(stdout.Bytes(), []byte(token)) {
		return errors.New("recording result contained credential material")
	}
	_, err = stdout.WriteTo(output)
	return err
}

func formatSubprocessError(result procrun.Result, err error, token string) error {
	var exitErr *procrun.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("recording subprocess failed (exit %d)", result.ExitCode)
	}
	msg := strings.ReplaceAll(err.Error(), token, "[redacted]")
	return fmt.Errorf("recording subprocess failed to start: %s", msg)
}

func run(args []string, l launcher, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := l.execute(ctx, args); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func main() { os.Exit(run(os.Args[1:], deployed(), os.Stderr)) }
