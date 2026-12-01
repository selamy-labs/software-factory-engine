package gcp

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// DefaultCloudRunBase is the Cloud Run Admin v2 API.
const DefaultCloudRunBase = "https://run.googleapis.com"

// CloudRunJobs triggers Cloud Run Jobs v2 executions using the runtime's
// Compute metadata OAuth token.
type CloudRunJobs struct {
	Tokens AccessTokens
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
	// Base is the API base URL; empty means DefaultCloudRunBase.
	Base string
}

var cloudRunJobPattern = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/locations/[a-z0-9-]+/jobs/[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// ErrInvalidCloudRunJob is returned when a Cloud Run job resource path is invalid.
var ErrInvalidCloudRunJob = fmt.Errorf("%w: cloudrun job name", ErrInvalidDeps)

// RunJob triggers one execution of jobName (`projects/{p}/locations/{r}/jobs/{j}`)
// with container args override and returns the operation resource name.
func (c *CloudRunJobs) RunJob(ctx context.Context, jobName string, args []string) (string, error) {
	if c == nil || c.Tokens == nil {
		return "", fmt.Errorf("%w: cloudrun: Tokens is nil", ErrInvalidDeps)
	}
	if !cloudRunJobPattern.MatchString(jobName) {
		return "", fmt.Errorf("%w %q", ErrInvalidCloudRunJob, jobName)
	}
	token, err := c.Tokens.AccessToken(ctx)
	if err != nil {
		return "", fmt.Errorf("gcp: cloudrun token: %w", err)
	}
	base := strings.TrimRight(c.Base, "/")
	if base == "" {
		base = DefaultCloudRunBase
	}
	payload := map[string]any{
		"overrides": map[string]any{
			"containerOverrides": []map[string]any{
				{"args": args},
			},
		},
	}
	var out struct {
		Name string `json:"name"`
	}
	if err := postJSON(ctx, orDefault(c.HTTP), "cloudrun", http.MethodPost, base+"/v2/"+jobName+":run", token, payload, &out); err != nil {
		return "", err
	}
	return out.Name, nil
}
