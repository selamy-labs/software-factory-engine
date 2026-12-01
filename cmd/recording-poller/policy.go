package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
)

const policyPath = "/etc/factory/recording-targets.json"

var (
	repoKey        = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)
	appSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	shaPattern     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// workflowIDs validates required_workflow_ids as an array of distinct positive
// native GitHub Actions workflow IDs, matching cmd/recording-publisher.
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

type configuredRepo struct {
	repo   string
	target target
}

func validateTarget(repo string, t target) error {
	if !repoKey.MatchString(repo) {
		return fmt.Errorf("invalid target repository %q", repo)
	}
	if !appSlugPattern.MatchString(t.AppSlug) || t.WorkflowID < 1 || t.Artifact == "" {
		return errors.New("repository has no complete recording target")
	}
	if t.Checkout != "head" && t.Checkout != "merge" {
		return errors.New("repository has invalid checkout strategy")
	}
	if t.WorkflowBlobSHA != "" && !shaPattern.MatchString(t.WorkflowBlobSHA) {
		return errors.New("invalid workflow blob SHA")
	}
	return nil
}

func parseTargets(policy []byte) ([]configuredRepo, error) {
	var targets map[string]target
	dec := json.NewDecoder(bytes.NewReader(policy))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&targets); err != nil || targets == nil {
		return nil, errors.New("invalid recording target policy")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("invalid recording target policy")
	}
	repos := slices.Sorted(maps.Keys(targets))
	out := make([]configuredRepo, 0, len(repos))
	for _, repo := range repos {
		t := targets[repo]
		if err := validateTarget(repo, t); err != nil {
			return nil, err
		}
		out = append(out, configuredRepo{repo: repo, target: t})
	}
	return out, nil
}
