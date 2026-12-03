package github

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// ErrRemote is any failure of the GitHub API the port does not map to a
// more specific error; the wrapped *APIError carries the status and body.
var ErrRemote = errors.New("github: remote error")

// APIError is a non-2xx answer from GitHub.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%v: HTTP %d: %s", ErrRemote, e.Status, e.Body)
}

// Unwrap makes errors.Is(err, ErrRemote) true.
func (e *APIError) Unwrap() error { return ErrRemote }

const maxErrorBody = 512

// call makes one JSON request with a bearer token and decodes a 2xx body
// into out (when out is not nil). It returns the status code; a non-2xx
// status is an *APIError.
func createRequestPayload(in any) (io.Reader, error) {
	if in == nil {
		return nil, nil
	}
	data, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("github: encode request: %w", err)
	}
	return bytes.NewReader(data), nil
}

func doRequest(ctx context.Context, client *http.Client, method, url, bearer string, in any) (int, []byte, string, error) {
	payload, err := createRequestPayload(in)
	if err != nil {
		return 0, nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return 0, nil, "", fmt.Errorf("github: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, "", fmt.Errorf("%w: %v", ErrRemote, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, "", fmt.Errorf("%w: read body: %v", ErrRemote, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, nil, "", &APIError{Status: resp.StatusCode, Body: bounded(data)}
	}
	return resp.StatusCode, data, resp.Header.Get("Link"), nil
}

func call(ctx context.Context, client *http.Client, method, url, bearer string, in, out any) (int, error) {
	status, data, _, err := doRequest(ctx, client, method, url, bearer, in)
	if err != nil || out == nil || len(data) == 0 {
		return status, err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return status, fmt.Errorf("%w: decode body: %v", ErrRemote, err)
	}
	return status, nil
}

// bounded trims an error body to maxErrorBody.
func bounded(data []byte) string {
	body := strings.TrimSpace(string(data))
	if len(body) > maxErrorBody {
		body = body[:maxErrorBody]
	}
	return body
}

// IsStatus reports whether err is an *APIError with the status.
func IsStatus(err error, status int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == status
}

// DefaultGitBase is where repositories are pushed to.
const DefaultGitBase = "https://github.com"

// Client is the Reader and Publisher over the GitHub REST API (and the
// one GraphQL mutation REST lacks, the draft toggle), authenticated as
// App through installation tokens the App mints per repository. It is
// thin: each method is one or a few calls and maps their answers onto the
// port's errors.
type Client struct {
	// App mints the tokens.
	App *App
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
	// APIBase is the API; empty means DefaultAPIBase.
	APIBase string
	// GitBase is the push endpoint; empty means DefaultGitBase.
	GitBase string

	mu            sync.Mutex
	installations map[string]int64
}

func (c *Client) apiBase() string {
	if c.APIBase == "" {
		return DefaultAPIBase
	}
	return strings.TrimRight(c.APIBase, "/")
}

func (c *Client) gitBase() string {
	if c.GitBase == "" {
		return DefaultGitBase
	}
	return c.GitBase
}

func (c *Client) http() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

func repoAPIPath(owner, repo, path string) string {
	return fmt.Sprintf("/repos/%s/%s%s", url.PathEscape(owner), url.PathEscape(repo), path)
}

func (c *Client) repoURL(owner, repo, path string) string {
	return c.apiBase() + repoAPIPath(owner, repo, path)
}

// token returns an installation token for the repository.
func (c *Client) token(ctx context.Context, owner, repo string) (string, error) {
	id, err := c.InstallationForRepository(ctx, owner, repo)
	if err != nil {
		return "", err
	}
	return c.App.installationToken(ctx, id)
}

// GetJSON makes an authenticated GET to path (starting with "/") with a
// caller-supplied bearer token and decodes the JSON response into out.
func (c *Client) GetJSON(ctx context.Context, token, path string, out any) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%w: invalid GitHub API path %q", ErrRemote, path)
	}
	_, err := call(ctx, c.http(), http.MethodGet, c.apiBase()+path, token, nil, out)
	return err
}

// get makes an authenticated GET.
func (c *Client) get(ctx context.Context, owner, repo, path string, out any) error {
	token, err := c.token(ctx, owner, repo)
	if err != nil {
		return err
	}
	return c.GetJSON(ctx, token, repoAPIPath(owner, repo, path), out)
}

// write makes an authenticated POST, PATCH, PUT or DELETE.
func (c *Client) write(ctx context.Context, method, owner, repo, path string, in, out any) error {
	token, err := c.token(ctx, owner, repo)
	if err != nil {
		return err
	}
	_, err = call(ctx, c.http(), method, c.repoURL(owner, repo, path), token, in, out)
	return err
}

const maxPaginationPages = 100

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func (c *Client) parseNextURL(linkHeader string) (string, error) {
	m := nextLink.FindStringSubmatch(linkHeader)
	if m == nil {
		return "", nil
	}
	if !c.underAPIBase(m[1]) {
		return "", fmt.Errorf("%w: next page %q is outside %s", ErrRemote, m[1], c.apiBase())
	}
	return m[1], nil
}

// GetPages follows `Link: rel="next"` starting from path (with a leading "/")
// using a caller-supplied bearer token and calls each for every page.
func (c *Client) GetPages(ctx context.Context, token, path string, each func(page []byte) error) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("%w: invalid GitHub API path %q", ErrRemote, path)
	}
	next := c.apiBase() + path
	for page := 0; page < maxPaginationPages && next != ""; page++ {
		_, data, link, err := doRequest(ctx, c.http(), http.MethodGet, next, token, nil)
		if err != nil {
			return err
		}
		if err := each(data); err != nil {
			return err
		}
		next, err = c.parseNextURL(link)
		if err != nil {
			return err
		}
	}
	if next != "" {
		return fmt.Errorf("%w: pagination exceeded %d pages", ErrRemote, maxPaginationPages)
	}
	return nil
}

// getPages follows `Link: rel="next"` and calls each for every page.
func (c *Client) getPages(ctx context.Context, owner, repo, path string, each func(page []byte) error) error {
	token, err := c.token(ctx, owner, repo)
	if err != nil {
		return err
	}
	return c.GetPages(ctx, token, repoAPIPath(owner, repo, path), each)
}

// underAPIBase reports whether link is on the API base's scheme and host
// and under its path, so a `Link: rel="next"` never carries the
// installation token anywhere else.
func (c *Client) underAPIBase(link string) bool {
	base, err := url.Parse(c.apiBase())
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

// --- Reader -----------------------------------------------------------------

// InstallationForRepository implements Reader with the App JWT.
func (c *Client) InstallationForRepository(ctx context.Context, owner, repo string) (int64, error) {
	key := RepositoryKey(owner, repo)
	c.mu.Lock()
	id, ok := c.installations[key]
	c.mu.Unlock()
	if ok {
		return id, nil
	}
	jwt, err := c.App.JWT(ctx)
	if err != nil {
		return 0, err
	}
	var body struct {
		ID int64 `json:"id"`
	}
	_, err = call(ctx, c.http(), http.MethodGet, c.repoURL(owner, repo, "/installation"), jwt, nil, &body)
	if IsStatus(err, http.StatusNotFound) {
		return 0, ErrNotInstalled
	}
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	if c.installations == nil {
		c.installations = map[string]int64{}
	}
	c.installations[key] = body.ID
	c.mu.Unlock()
	return body.ID, nil
}

type restIssue struct {
	Number int64  `json:"number"`
	State  string `json:"state"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct{} `json:"pull_request"`
}

// Issue implements Reader.
func (c *Client) Issue(ctx context.Context, owner, repo string, number int64) (Issue, error) {
	var body restIssue
	err := c.get(ctx, owner, repo, fmt.Sprintf("/issues/%d", number), &body)
	if IsStatus(err, http.StatusNotFound) {
		return Issue{}, ErrIssueNotFound
	}
	if err != nil {
		return Issue{}, err
	}
	issue := Issue{Number: body.Number, State: body.State, IsPullRequest: body.PullRequest != nil, Body: body.Body, Title: body.Title}
	for _, l := range body.Labels {
		issue.Labels = append(issue.Labels, l.Name)
	}
	return issue, nil
}

// BranchExists implements Reader.
func (c *Client) BranchExists(ctx context.Context, owner, repo, branch string) (bool, error) {
	_, exists, err := c.BranchHead(ctx, owner, repo, branch)
	return exists, err
}

// DefaultBranchHead implements Reader.
func (c *Client) DefaultBranchHead(ctx context.Context, owner, repo string) (string, error) {
	var body struct {
		DefaultBranch string `json:"default_branch"`
	}
	err := c.get(ctx, owner, repo, "", &body)
	if IsStatus(err, http.StatusNotFound) {
		return "", ErrRepositoryNotFound
	}
	if err != nil {
		return "", err
	}
	sha, exists, err := c.BranchHead(ctx, owner, repo, body.DefaultBranch)
	if err == nil && !exists {
		return "", fmt.Errorf("%w: default branch %q has no head", ErrRepositoryNotFound, body.DefaultBranch)
	}
	return sha, err
}

// --- Publisher --------------------------------------------------------------

// BranchHead implements Publisher.
func (c *Client) BranchHead(ctx context.Context, owner, repo, branch string) (string, bool, error) {
	var body struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err := c.get(ctx, owner, repo, "/git/ref/heads/"+EscapePath(branch), &body)
	if IsStatus(err, http.StatusNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return body.Object.SHA, true, nil
}

// EscapePath escapes each segment of a `/`-separated path.
func EscapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// Tree implements Publisher.
func (c *Client) Tree(ctx context.Context, owner, repo, sha string) ([]TreeEntry, error) {
	var body struct {
		Truncated bool        `json:"truncated"`
		Tree      []TreeEntry `json:"tree"`
	}
	err := c.get(ctx, owner, repo, "/git/trees/"+url.PathEscape(sha)+"?recursive=1", &body)
	if IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusUnprocessableEntity) {
		return nil, fmt.Errorf("%w: %s", ErrObjectNotFound, sha)
	}
	if err != nil {
		return nil, err
	}
	if body.Truncated {
		return nil, fmt.Errorf("%w: tree listing of %s is truncated", ErrRemote, sha)
	}
	return body.Tree, nil
}

// CreateDraftPR implements Publisher.
func (c *Client) CreateDraftPR(ctx context.Context, owner, repo, head, base, title, body string) (int64, error) {
	in := map[string]any{"title": title, "body": body, "head": head, "base": base, "draft": true}
	var out struct {
		Number int64 `json:"number"`
	}
	if err := c.write(ctx, http.MethodPost, owner, repo, "/pulls", in, &out); err != nil {
		return 0, err
	}
	return out.Number, nil
}

// FindPullRequest implements Publisher.
func (c *Client) FindPullRequest(ctx context.Context, owner, repo, headBranch string) (int64, bool, error) {
	var pulls []restPull
	path := "/pulls?state=all&sort=created&direction=desc&per_page=1&head=" + url.QueryEscape(owner+":"+headBranch)
	if err := c.get(ctx, owner, repo, path, &pulls); err != nil {
		return 0, false, err
	}
	if len(pulls) == 0 {
		return 0, false, nil
	}
	return pulls[0].Number, true, nil
}

type restPull struct {
	Number int64  `json:"number"`
	State  string `json:"state"`
	Draft  bool   `json:"draft"`
	NodeID string `json:"node_id"`
	Merged bool   `json:"merged"`
	Merge  string `json:"merge_commit_sha"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func (c *Client) pull(ctx context.Context, owner, repo string, number int64) (restPull, error) {
	var body restPull
	err := c.get(ctx, owner, repo, fmt.Sprintf("/pulls/%d", number), &body)
	if IsStatus(err, http.StatusNotFound) {
		return restPull{}, fmt.Errorf("%w: #%d", ErrPullRequestNotFound, number)
	}
	return body, err
}

// PRState implements Publisher.
func (c *Client) PRState(ctx context.Context, owner, repo string, number int64) (PullRequest, error) {
	p, err := c.pull(ctx, owner, repo, number)
	if err != nil {
		return PullRequest{}, err
	}
	pr := PullRequest{Number: p.Number, Open: p.State == "open" && !p.Merged, HeadSHA: p.Head.SHA, Draft: p.Draft, Merged: p.Merged}
	if p.Merged {
		pr.MergeSHA = p.Merge
	}
	return pr, nil
}

// draftMutations are the GraphQL mutations that toggle the draft flag; the
// REST API has no equivalent.
var draftMutations = map[bool]string{
	true:  `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`,
	false: `mutation($id: ID!) { convertPullRequestToDraft(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`,
}

// SetReady implements Publisher.
func (c *Client) SetReady(ctx context.Context, owner, repo string, number int64, ready bool) error {
	p, err := c.pull(ctx, owner, repo, number)
	if err != nil {
		return err
	}
	if p.Draft == ready {
		if err := c.graphql(ctx, owner, repo, draftMutations[ready], map[string]any{"id": p.NodeID}); err != nil {
			return err
		}
	}
	if ready {
		return c.write(ctx, http.MethodPost, owner, repo, fmt.Sprintf("/issues/%d/labels", number), map[string]any{"labels": []string{ReadyLabel}}, nil)
	}
	err = c.write(ctx, http.MethodDelete, owner, repo, fmt.Sprintf("/issues/%d/labels/%s", number, ReadyLabel), nil, nil)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// graphql runs one mutation and surfaces its errors array as ErrRemote.
func (c *Client) graphql(ctx context.Context, owner, repo, query string, variables map[string]any) error {
	token, err := c.token(ctx, owner, repo)
	if err != nil {
		return err
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	in := map[string]any{"query": query, "variables": variables}
	if _, err := call(ctx, c.http(), http.MethodPost, c.apiBase()+"/graphql", token, in, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		return &APIError{Status: http.StatusOK, Body: "graphql: " + out.Errors[0].Message}
	}
	return nil
}

type restComment struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Body      string    `json:"body"`
	Path      string    `json:"path"`
	Line      int32     `json:"line"`
	CommitID  string    `json:"commit_id"`
	State     string    `json:"state"`
	Submitted time.Time `json:"submitted_at"`
}

// UpsertConsolidatedComment implements Publisher.
func (c *Client) UpsertConsolidatedComment(ctx context.Context, owner, repo string, number int64, marker, body string) error {
	var existing int64
	err := c.getPages(ctx, owner, repo, fmt.Sprintf("/issues/%d/comments?per_page=100", number), func(page []byte) error {
		var comments []restComment
		if err := json.Unmarshal(page, &comments); err != nil {
			return fmt.Errorf("%w: decode comments: %v", ErrRemote, err)
		}
		for _, cm := range comments {
			if existing == 0 && strings.Contains(cm.Body, marker) {
				existing = cm.ID
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	in := map[string]any{"body": body}
	if existing != 0 {
		return c.write(ctx, http.MethodPatch, owner, repo, fmt.Sprintf("/issues/comments/%d", existing), in, nil)
	}
	return c.write(ctx, http.MethodPost, owner, repo, fmt.Sprintf("/issues/%d/comments", number), in, nil)
}

// feedbackSource is one list endpoint ListFeedbackEvents reads and how
// its rows become events.
type feedbackSource struct {
	path func(number int64, since string) string
	kind feedback.Kind
}

var feedbackSources = []feedbackSource{
	{func(n int64, since string) string { return fmt.Sprintf("/issues/%d/comments?per_page=100%s", n, since) }, feedback.KindConversationComment},
	{func(n int64, since string) string { return fmt.Sprintf("/pulls/%d/comments?per_page=100%s", n, since) }, feedback.KindReviewComment},
	{func(n int64, _ string) string { return fmt.Sprintf("/pulls/%d/reviews?per_page=100", n) }, feedback.KindReview},
}

func parseCommentEvent(kind feedback.Kind, row restComment, since time.Time) (feedback.Event, bool) {
	if kind == feedback.KindReview && !since.IsZero() && row.Submitted.Before(since) {
		return feedback.Event{}, false
	}
	return feedback.Event{
		Kind: kind, ID: row.ID, Author: row.User.Login, Body: row.Body,
		Path: row.Path, Line: row.Line, CommitID: row.CommitID, ReviewState: row.State,
	}, true
}

func (c *Client) collectSourceFeedback(ctx context.Context, owner, repo, path string, kind feedback.Kind, since time.Time) ([]feedback.Event, error) {
	var events []feedback.Event
	err := c.getPages(ctx, owner, repo, path, func(page []byte) error {
		var rows []restComment
		if err := json.Unmarshal(page, &rows); err != nil {
			return fmt.Errorf("%w: decode %d: %v", ErrRemote, kind, err)
		}
		for _, row := range rows {
			if ev, ok := parseCommentEvent(kind, row, since); ok {
				events = append(events, ev)
			}
		}
		return nil
	})
	return events, err
}

func checkRunsToEvents(runs []restCheckRun, headSHA string) []feedback.Event {
	out := make([]feedback.Event, len(runs))
	for i, run := range runs {
		out[i] = feedback.Event{
			Kind: feedback.KindCheckRun, ID: run.ID, Body: run.Conclusion,
			CheckName: run.Name, AppID: run.App.ID, HeadSHA: headSHA,
		}
	}
	return out
}

// ListFeedbackEvents implements Publisher.
func (c *Client) ListFeedbackEvents(ctx context.Context, owner, repo string, number int64, since time.Time) ([]feedback.Event, error) {
	p, err := c.pull(ctx, owner, repo, number)
	if err != nil {
		return nil, err
	}
	sinceParam := ""
	if !since.IsZero() {
		sinceParam = "&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	}
	var out []feedback.Event
	for _, src := range feedbackSources {
		events, err := c.collectSourceFeedback(ctx, owner, repo, src.path(number, sinceParam), src.kind, since)
		if err != nil {
			return nil, err
		}
		out = append(out, events...)
	}
	runs, err := c.checkRuns(ctx, owner, repo, p.Head.SHA, "")
	if err != nil {
		return nil, err
	}
	return append(out, checkRunsToEvents(runs, p.Head.SHA)...), nil
}

type restCheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	App        struct {
		ID int64 `json:"id"`
	} `json:"app"`
}

func (c *Client) checkRuns(ctx context.Context, owner, repo, sha, name string) ([]restCheckRun, error) {
	path := "/commits/" + url.PathEscape(sha) + "/check-runs?per_page=100"
	if name != "" {
		path += "&check_name=" + url.QueryEscape(name)
	}
	var out []restCheckRun
	err := c.getPages(ctx, owner, repo, path, func(page []byte) error {
		var body struct {
			CheckRuns []restCheckRun `json:"check_runs"`
		}
		if err := json.Unmarshal(page, &body); err != nil {
			return fmt.Errorf("%w: decode check runs: %v", ErrRemote, err)
		}
		out = append(out, body.CheckRuns...)
		return nil
	})
	return out, err
}

// conclusions maps GitHub's check-run conclusions onto the proto. Absent
// (still running) is UNSPECIFIED; anything not listed is OTHER.
var conclusions = map[string]factoryv1.CiResult_Conclusion{
	"":        factoryv1.CiResult_CONCLUSION_UNSPECIFIED,
	"success": factoryv1.CiResult_CONCLUSION_SUCCESS,
	"failure": factoryv1.CiResult_CONCLUSION_FAILURE,
}

// Conclusion maps a GitHub check-run conclusion string onto the proto.
func Conclusion(s string) factoryv1.CiResult_Conclusion {
	if c, ok := conclusions[s]; ok {
		return c
	}
	return factoryv1.CiResult_CONCLUSION_OTHER
}

// CheckRun implements Publisher.
func (c *Client) CheckRun(ctx context.Context, owner, repo, sha, checkName string, appID int64) (*factoryv1.CiResult, error) {
	runs, err := c.checkRuns(ctx, owner, repo, sha, checkName)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		if run.Name == checkName && run.App.ID == appID {
			return &factoryv1.CiResult{CheckRunId: run.ID, HeadSha: sha, Conclusion: Conclusion(run.Conclusion)}, nil
		}
	}
	return nil, nil
}

// SquashMerge implements Publisher.
func (c *Client) SquashMerge(ctx context.Context, owner, repo string, number int64, expectedHead string) (string, error) {
	in := map[string]any{"merge_method": "squash", "sha": expectedHead}
	var out struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	err := c.write(ctx, http.MethodPut, owner, repo, fmt.Sprintf("/pulls/%d/merge", number), in, &out)
	switch {
	case IsStatus(err, http.StatusConflict):
		p, readErr := c.pull(ctx, owner, repo, number)
		if readErr != nil {
			return "", readErr
		}
		return "", &BranchMovedError{Branch: fmt.Sprintf("#%d", number), Expected: expectedHead, Observed: p.Head.SHA}
	case IsStatus(err, http.StatusMethodNotAllowed), IsStatus(err, http.StatusForbidden):
		return "", fmt.Errorf("%w: merge #%d: %v", ErrForbidden, number, err)
	case IsStatus(err, http.StatusNotFound):
		return "", fmt.Errorf("%w: #%d", ErrPullRequestNotFound, number)
	case err != nil:
		return "", err
	case !out.Merged:
		return "", fmt.Errorf("%w: merge #%d reported merged=false", ErrRemote, number)
	}
	return out.SHA, nil
}

func splitRepo(repo string) (string, string, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("invalid repository format %q, expected owner/repo", repo)
	}
	return parts[0], parts[1], nil
}

// CheckAncestry checks whether descendant descends from ancestor in repo via GitHub compare API.
func (c *Client) CheckAncestry(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	if ancestor == descendant {
		return true, nil
	}
	owner, repoName, err := splitRepo(repo)
	if err != nil {
		return false, err
	}
	path := fmt.Sprintf("/compare/%s...%s", url.PathEscape(ancestor), url.PathEscape(descendant))
	var body struct {
		Status   string `json:"status"`
		AheadBy  int    `json:"ahead_by"`
		BehindBy int    `json:"behind_by"`
	}
	if err := c.get(ctx, owner, repoName, path, &body); err != nil {
		if IsStatus(err, http.StatusNotFound) {
			return false, fmt.Errorf("%w: compare %s...%s", ErrObjectNotFound, ancestor, descendant)
		}
		return false, err
	}
	if (body.Status == "ahead" || body.Status == "identical") && body.BehindBy == 0 {
		return true, nil
	}
	return false, nil
}

// getFileContent retrieves the raw content of path at ref from GitHub.
func (c *Client) getFileContent(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	apiPath := "/contents/" + EscapePath(path) + "?ref=" + url.QueryEscape(ref)
	var body struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	err := c.get(ctx, owner, repo, apiPath, &body)
	if err != nil {
		if IsStatus(err, http.StatusNotFound) {
			return nil, fmt.Errorf("%w: %s@%s", ErrObjectNotFound, path, ref)
		}
		return nil, err
	}
	if body.Type != "file" && body.Type != "" {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if body.Encoding == "base64" {
		cleaned := strings.ReplaceAll(body.Content, "\n", "")
		cleaned = strings.ReplaceAll(cleaned, "\r", "")
		data, err := base64.StdEncoding.DecodeString(cleaned)
		if err != nil {
			return nil, fmt.Errorf("decode file content %s: %w", path, err)
		}
		return data, nil
	}
	return []byte(body.Content), nil
}

// GetConfigHash computes the sha256 of the gate configuration file at commit in repo.
func (c *Client) GetConfigHash(ctx context.Context, repo, commit string) (string, error) {
	owner, repoName, err := splitRepo(repo)
	if err != nil {
		return "", err
	}
	candidates := []string{".pre-commit-config.yaml", ".pre-commit-config.yml", "prek.toml"}
	var foundContent []byte
	var foundName string
	for _, name := range candidates {
		content, err := c.getFileContent(ctx, owner, repoName, name, commit)
		if err != nil {
			if errors.Is(err, ErrObjectNotFound) {
				continue
			}
			return "", err
		}
		if foundName != "" {
			return "", fmt.Errorf("multiple gate config files found: %s and %s", foundName, name)
		}
		foundContent = content
		foundName = name
	}
	if foundName == "" {
		return "", fmt.Errorf("read gate config: no config found (.pre-commit-config.yaml or prek.toml)")
	}
	h := sha256.Sum256(foundContent)
	return hex.EncodeToString(h[:]), nil
}
