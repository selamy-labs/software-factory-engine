// Command recording-publisher processes one native CI run for a configured repository.
// The deployed target map and program image are controlled by the publisher operator.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func invocation(policy []byte, args []string, appID int64) ([]string, error) {
	if len(args) != 4 || !repoKey.MatchString(args[0]) || appID <= 0 {
		return nil, errors.New("expected repository, PR number, run ID and attempt")
	}
	for _, v := range args[1:] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id < 1 || strconv.FormatInt(id, 10) != v {
			return nil, errors.New("invalid native run identifier")
		}
	}
	var targets map[string]target
	dec := json.NewDecoder(bytes.NewReader(policy))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&targets); err != nil {
		return nil, errors.New("invalid recording target policy")
	}
	t, ok := targets[args[0]]
	if !ok || t.AppSlug == "" || t.WorkflowID < 1 || t.Artifact == "" || (t.Checkout != "head" && t.Checkout != "merge") {
		return nil, errors.New("repository has no complete recording target")
	}
	childArgs := []string{"-E", "-s", "-B", runnerPath, "--repo", args[0], "--pr", args[1], "--run", args[2], "--attempt", args[3], "--app-id", strconv.FormatInt(appID, 10), "--app-slug", t.AppSlug, "--workflow-id", strconv.FormatInt(t.WorkflowID, 10), "--artifact", strings.ReplaceAll(t.Artifact, "{attempt}", args[3]), "--prefix", t.Prefix, "--checkout", t.Checkout}
	if t.WorkflowBlobSHA != "" {
		if ok, _ := regexp.MatchString(`^[0-9a-f]{40}$`, t.WorkflowBlobSHA); !ok {
			return nil, errors.New("invalid workflow blob SHA")
		}
		childArgs = append(childArgs, "--workflow-blob-sha", t.WorkflowBlobSHA)
	}
	return childArgs, nil
}

func execute(ctx context.Context, args []string) error {
	appID, err := strconv.ParseInt(credentials.Getenv(credentials.KeyFactoryPublisherAppID), 10, 64)
	if err != nil {
		return errors.New("publisher App ID is missing or invalid")
	}
	policy, err := os.ReadFile(policyPath)
	if err != nil {
		return fmt.Errorf("read mounted target policy: %w", err)
	}
	childArgs, err := invocation(policy, args, appID)
	if err != nil {
		return err
	}
	client := github.Client{App: &github.App{ID: appID, KeySecret: credentials.Getenv(credentials.KeyFactoryPublisherAppKeySecret), Secrets: &gcp.SecretManager{Tokens: &gcp.Metadata{}}}}
	owner, repo, _ := strings.Cut(args[0], "/")
	token, err := client.RecordingToken(ctx, owner, repo)
	if err != nil {
		return errors.New("could not mint scoped recording token for the configured repository")
	}
	child := exec.CommandContext(ctx, "/usr/bin/python3", childArgs...)
	child.Env = []string{"PATH=/usr/bin:/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"}
	child.Stdin = strings.NewReader(token)
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	return child.Run()
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := execute(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
