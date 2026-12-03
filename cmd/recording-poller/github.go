package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/github"
)

type ghClient struct {
	rest  *github.Client
	token string
}

func newGHClient(apiBase string, httpClient *http.Client, token string) *ghClient {
	return &ghClient{
		rest:  &github.Client{HTTP: httpClient, APIBase: apiBase},
		token: token,
	}
}

type pullRequest struct {
	ID             int64  `json:"id"`
	Number         int64  `json:"number"`
	State          string `json:"state"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	Head           struct {
		SHA  string `json:"sha"`
		Repo *struct {
			ID int64 `json:"id"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		SHA  string `json:"sha"`
		Repo struct {
			ID            int64  `json:"id"`
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		} `json:"repo"`
	} `json:"base"`
}

type linkedPull struct {
	ID     int64 `json:"id"`
	Number int64 `json:"number"`
	Head   struct {
		SHA  string `json:"sha"`
		Repo struct {
			ID int64 `json:"id"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		SHA  string `json:"sha"`
		Repo struct {
			ID int64 `json:"id"`
		} `json:"repo"`
	} `json:"base"`
}

type workflowRun struct {
	ID           int64        `json:"id"`
	WorkflowID   int64        `json:"workflow_id"`
	RunAttempt   int64        `json:"run_attempt"`
	Event        string       `json:"event"`
	Status       string       `json:"status"`
	Conclusion   string       `json:"conclusion"`
	HeadSHA      string       `json:"head_sha"`
	Path         string       `json:"path"`
	CreatedAt    time.Time    `json:"created_at"`
	RunStartedAt time.Time    `json:"run_started_at"`
	PullRequests []linkedPull `json:"pull_requests"`
	Repository   struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	} `json:"repository"`
	HeadRepository struct {
		ID int64 `json:"id"`
	} `json:"head_repository"`
}

type issueComment struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
	User struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"user"`
	PerformedViaGitHubApp *struct {
		ID int64 `json:"id"`
	} `json:"performed_via_github_app"`
}

func (c *ghClient) verifyBotUserID(ctx context.Context, appSlug string, appID int64) (int64, error) {
	var app struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}
	if err := c.rest.GetJSON(ctx, c.token, "/apps/"+url.PathEscape(appSlug), &app); err != nil {
		return 0, err
	}
	if app.ID != appID || app.Slug != appSlug {
		return 0, errors.New("configured App identity mismatch")
	}
	var bot struct {
		ID    int64  `json:"id"`
		Type  string `json:"type"`
		Login string `json:"login"`
	}
	if err := c.rest.GetJSON(ctx, c.token, "/users/"+url.PathEscape(appSlug+"[bot]"), &bot); err != nil {
		return 0, err
	}
	if bot.Type != "Bot" || bot.Login != appSlug+"[bot]" || bot.ID <= 0 {
		return 0, errors.New("unexpected publisher Bot account")
	}
	return bot.ID, nil
}

func (c *ghClient) openPullRequests(ctx context.Context, owner, repo string) ([]pullRequest, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100", url.PathEscape(owner), url.PathEscape(repo))
	var out []pullRequest
	err := c.rest.GetPages(ctx, c.token, path, func(page []byte) error {
		var rows []pullRequest
		if err := json.Unmarshal(page, &rows); err != nil {
			return fmt.Errorf("decode pull requests: %w", err)
		}
		out = append(out, rows...)
		return nil
	})
	return out, err
}

func (c *ghClient) workflowRuns(ctx context.Context, owner, repo string, workflowID int64, headSHA string) ([]workflowRun, error) {
	path := fmt.Sprintf("/repos/%s/%s/actions/workflows/%d/runs?event=pull_request&head_sha=%s&per_page=100",
		url.PathEscape(owner), url.PathEscape(repo), workflowID, url.QueryEscape(headSHA))
	var out []workflowRun
	err := c.rest.GetPages(ctx, c.token, path, func(page []byte) error {
		var body struct {
			WorkflowRuns []workflowRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return fmt.Errorf("decode workflow runs: %w", err)
		}
		out = append(out, body.WorkflowRuns...)
		return nil
	})
	return out, err
}

func (c *ghClient) workflowBlobSHA(ctx context.Context, owner, repo, filePath, ref string) (string, error) {
	apiPath := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s",
		url.PathEscape(owner), url.PathEscape(repo), github.EscapePath(filePath), url.QueryEscape(ref))
	var blob struct {
		Type string `json:"type"`
		Path string `json:"path"`
		SHA  string `json:"sha"`
	}
	if err := c.rest.GetJSON(ctx, c.token, apiPath, &blob); err != nil {
		return "", err
	}
	if blob.Type != "file" || blob.Path != filePath || !shaPattern.MatchString(blob.SHA) {
		return "", errors.New("workflow is not a valid repository file")
	}
	return blob.SHA, nil
}

func (c *ghClient) issueComments(ctx context.Context, owner, repo string, prNumber int64) ([]issueComment, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100",
		url.PathEscape(owner), url.PathEscape(repo), prNumber)
	var out []issueComment
	err := c.rest.GetPages(ctx, c.token, path, func(page []byte) error {
		var rows []issueComment
		if err := json.Unmarshal(page, &rows); err != nil {
			return fmt.Errorf("decode PR comments: %w", err)
		}
		out = append(out, rows...)
		return nil
	})
	return out, err
}

type gitCommitInfo struct {
	Message   string `json:"message"`
	Committer struct {
		Date time.Time `json:"date"`
	} `json:"committer"`
}

func (c *ghClient) recordingRefCommit(ctx context.Context, owner, repo string, prNumber int64) (gitCommitInfo, bool, error) {
	refPath := fmt.Sprintf("/repos/%s/%s/git/ref/heads/demo-evidence/pr-%d",
		url.PathEscape(owner), url.PathEscape(repo), prNumber)
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := c.rest.GetJSON(ctx, c.token, refPath, &ref); err != nil {
		if github.IsStatus(err, http.StatusNotFound) {
			return gitCommitInfo{}, false, nil
		}
		return gitCommitInfo{}, false, err
	}
	if !shaPattern.MatchString(ref.Object.SHA) {
		return gitCommitInfo{}, false, errors.New("invalid recording ref commit SHA")
	}
	commitPath := fmt.Sprintf("/repos/%s/%s/git/commits/%s",
		url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref.Object.SHA))
	var commit gitCommitInfo
	if err := c.rest.GetJSON(ctx, c.token, commitPath, &commit); err != nil {
		return gitCommitInfo{}, false, err
	}
	return commit, true, nil
}
