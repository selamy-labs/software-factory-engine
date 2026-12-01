package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	maxGitHubPages    = 100
	maxGitHubBodySize = 8 << 20
	maxErrorBodySize  = 512
)

var errNotFound = errors.New("github resource not found")

var nextLinkPattern = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

type ghClient struct {
	apiBase string
	http    *http.Client
	token   string
}

func newGHClient(apiBase string, httpClient *http.Client, token string) *ghClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &ghClient{
		apiBase: strings.TrimRight(apiBase, "/"),
		http:    httpClient,
		token:   token,
	}
}

func (c *ghClient) fetchURL(ctx context.Context, targetURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("github request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "factory-recording-poller")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("github request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubBodySize))
	if err != nil {
		return nil, "", fmt.Errorf("github read failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := strings.TrimSpace(string(data))
		if len(snippet) > maxErrorBodySize {
			snippet = snippet[:maxErrorBodySize]
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, "", fmt.Errorf("%w: github HTTP 404: %s", errNotFound, snippet)
		}
		return nil, "", fmt.Errorf("github HTTP %d: %s", resp.StatusCode, snippet)
	}
	return data, resp.Header.Get("Link"), nil
}

func (c *ghClient) getJSON(ctx context.Context, path string, out any) error {
	if !strings.HasPrefix(path, "/") {
		return errors.New("invalid GitHub API path")
	}
	data, _, err := c.fetchURL(ctx, c.apiBase+path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode GitHub response: %w", err)
	}
	return nil
}

func (c *ghClient) underAPIBase(link string) bool {
	base, err := url.Parse(c.apiBase)
	if err != nil {
		return false
	}
	u, err := url.Parse(link)
	if err != nil || u.User != nil || !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return false
	}
	prefix := strings.TrimSuffix(base.EscapedPath(), "/") + "/"
	return strings.HasPrefix(u.EscapedPath(), prefix)
}

func (c *ghClient) nextPageURL(linkHeader string) (string, error) {
	m := nextLinkPattern.FindStringSubmatch(linkHeader)
	if m == nil {
		return "", nil
	}
	if !c.underAPIBase(m[1]) {
		return "", errors.New("github pagination escaped API base")
	}
	return m[1], nil
}

func (c *ghClient) getPages(ctx context.Context, path string, each func([]byte) error) error {
	if !strings.HasPrefix(path, "/") {
		return errors.New("invalid GitHub API path")
	}
	next := c.apiBase + path
	for page := 0; page < maxGitHubPages && next != ""; page++ {
		data, link, err := c.fetchURL(ctx, next)
		if err != nil {
			return err
		}
		if err := each(data); err != nil {
			return err
		}
		next, err = c.nextPageURL(link)
		if err != nil {
			return err
		}
	}
	if next != "" {
		return errors.New("github pagination exceeded page cap")
	}
	return nil
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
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
	if err := c.getJSON(ctx, "/apps/"+url.PathEscape(appSlug), &app); err != nil {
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
	if err := c.getJSON(ctx, "/users/"+url.PathEscape(appSlug+"[bot]"), &bot); err != nil {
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
	err := c.getPages(ctx, path, func(page []byte) error {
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
	err := c.getPages(ctx, path, func(page []byte) error {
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
		url.PathEscape(owner), url.PathEscape(repo), escapePath(filePath), url.QueryEscape(ref))
	var blob struct {
		Type string `json:"type"`
		Path string `json:"path"`
		SHA  string `json:"sha"`
	}
	if err := c.getJSON(ctx, apiPath, &blob); err != nil {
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
	err := c.getPages(ctx, path, func(page []byte) error {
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
	if err := c.getJSON(ctx, refPath, &ref); err != nil {
		if errors.Is(err, errNotFound) {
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
	if err := c.getJSON(ctx, commitPath, &commit); err != nil {
		return gitCommitInfo{}, false, err
	}
	return commit, true, nil
}
