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
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/gcp"
	"github.com/selamy-labs/software-factory-engine/internal/github"
)

const policyPath = "/etc/factory/recording-targets.json"
const runnerPath = "/opt/factory/recording/publish_recording.py"

var repoKey = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

type target struct {
	WorkflowBlobSHA string `json:"workflow_blob_sha"`
	AppSlug         string `json:"app_slug"`
	WorkflowID      int64  `json:"workflow_id"`
	Artifact        string `json:"artifact"`
	Prefix          string `json:"prefix"`
	Checkout        string `json:"checkout"`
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
	return childArgs, nil
}

// The deployed launcher fixes the policy, script, interpreter and identity.
type launcher struct {
	policy  string
	python  string
	program string
	appID   int64
	mint    func(context.Context, string, string) (string, error)
}

func deployed() launcher {
	appID, _ := strconv.ParseInt(credentials.Getenv(credentials.KeyFactoryPublisherAppID), 10, 64)
	client := github.Client{App: &github.App{ID: appID, KeySecret: credentials.Getenv(credentials.KeyFactoryPublisherAppKeySecret), Secrets: &gcp.SecretManager{Tokens: &gcp.Metadata{}}}}
	return launcher{policy: policyPath, python: "/usr/bin/python3", program: runnerPath, appID: appID, mint: client.RecordingToken}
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
	child := exec.CommandContext(ctx, l.python, append([]string{"-E", "-s", "-B", l.program}, childArgs...)...)
	child.Env = []string{"PATH=/usr/bin:/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"}
	child.Stdin = strings.NewReader(token)
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	return child.Run()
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
