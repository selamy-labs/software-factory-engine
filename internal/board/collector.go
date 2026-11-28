package board

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// API performs a bounded, read-only GitHub API request through the current identity.
type API interface {
	Get(context.Context, string, any) error
}

type githubIssue struct {
	Number      int64     `json:"number"`
	Title       string    `json:"title"`
	HTMLURL     string    `json:"html_url"`
	PullRequest *struct{} `json:"pull_request"`
}
type githubPR struct {
	Number   int64      `json:"number"`
	Title    string     `json:"title"`
	HTMLURL  string     `json:"html_url"`
	Merged   bool       `json:"merged"`
	MergedAt *time.Time `json:"merged_at"`
	MergeSHA string     `json:"merge_commit_sha"`
	State    string     `json:"state"`
	Head     struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// Collect refreshes each source independently and retains failed source evidence.
func Collect(ctx context.Context, cfg *factoryv1.BoardConfig, previous *factoryv1.BoardSnapshot, api API, now time.Time) *factoryv1.BoardSnapshot {
	result := &factoryv1.BoardSnapshot{CollectionTime: timestamppb.New(now), Workers: previous.GetWorkers()}
	for _, repo := range cfg.GetRepositories() {
		sourceCtx, cancel := context.WithTimeout(ctx, 55*time.Second/time.Duration(len(cfg.GetRepositories())))
		result.Repositories = append(result.Repositories, collectRepository(sourceCtx, repo, previous, api, now))
		cancel()
	}
	workers, err := readWorkers(cfg, now)
	if err != nil {
		result.WorkerError = "Worker source unavailable or invalid"
	} else {
		result.Workers = workers
	}
	return result
}

func collectRepository(ctx context.Context, cfg *factoryv1.BoardRepository, previous *factoryv1.BoardSnapshot, api API, now time.Time) *factoryv1.RepositoryObservation {
	result := &factoryv1.RepositoryObservation{Repository: cfg.GetRepository()}
	for _, old := range previous.GetRepositories() {
		if old.GetRepository() == cfg.GetRepository() {
			result.Items = old.GetItems()
			result.ObservationTime = old.GetObservationTime()
		}
	}
	items, err := repositoryItems(ctx, cfg, api, now)
	if err != nil {
		result.Error = "GitHub source unavailable, incomplete or invalid"
		return result
	}
	result.Items = items
	result.ObservationTime = timestamppb.New(now)
	return result
}

func repositoryItems(ctx context.Context, cfg *factoryv1.BoardRepository, api API, now time.Time) ([]*factoryv1.BoardItem, error) {
	root := "repos/" + cfg.GetRepository()
	var issues []githubIssue
	route := root + "/issues?state=open&per_page=100&sort=updated&direction=desc"
	if cfg.GetLabel() != "" {
		route += "&labels=" + url.QueryEscape(cfg.GetLabel())
	}
	if err := api.Get(ctx, route, &issues); err != nil {
		return nil, err
	}
	if len(issues) >= 100 {
		return nil, errors.New("issue observation limit exceeded")
	}
	items := make([]*factoryv1.BoardItem, 0, len(issues))
	for _, issue := range issues {
		if issue.PullRequest == nil {
			items = append(items, &factoryv1.BoardItem{Key: "issue/" + strconv.FormatInt(issue.Number, 10), Title: issue.Title, Url: issue.HTMLURL, IssueNumber: issue.Number, Status: "Open issue"})
		}
	}
	prs, err := pullItems(ctx, cfg, api, now)
	if err != nil {
		return nil, err
	}
	return joinIssues(ctx, cfg, api, append(items, prs...))
}

func pullItems(ctx context.Context, cfg *factoryv1.BoardRepository, api API, now time.Time) ([]*factoryv1.BoardItem, error) {
	root := "repos/" + cfg.GetRepository()
	var pulls []githubPR
	if err := api.Get(ctx, root+"/pulls?state=open&sort=updated&direction=desc&per_page=100", &pulls); err != nil {
		return nil, err
	}
	if len(pulls) >= 100 {
		return nil, errors.New("open PR observation limit exceeded")
	}
	var items []*factoryv1.BoardItem
	for _, pr := range pulls {
		item, err := pullItem(ctx, cfg, api, pr, "", now)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	merged, err := mergedToday(ctx, cfg, api, now)
	if err != nil {
		return nil, err
	}
	return append(items, merged...), nil
}

func mergedToday(ctx context.Context, cfg *factoryv1.BoardRepository, api API, now time.Time) ([]*factoryv1.BoardItem, error) {
	// The last 48 hours safely cover the current local day in every supported
	// timezone; rendering applies the precise configured calendar boundary.
	query := "repo:" + cfg.GetRepository() + " is:pr is:merged merged:>=" + now.Add(-48*time.Hour).UTC().Format("2006-01-02")
	var search struct {
		Total      int           `json:"total_count"`
		Incomplete bool          `json:"incomplete_results"`
		Items      []githubIssue `json:"items"`
	}
	if err := api.Get(ctx, "search/issues?q="+url.QueryEscape(query)+"&per_page=100", &search); err != nil {
		return nil, err
	}
	if search.Total > 100 || search.Incomplete {
		return nil, errors.New("merged PR search incomplete")
	}
	if len(search.Items) == 0 {
		return nil, nil
	}
	root := "repos/" + cfg.GetRepository()
	var main struct {
		SHA string `json:"sha"`
	}
	if err := api.Get(ctx, root+"/commits/"+url.PathEscape(cfg.GetMainBranch()), &main); err != nil {
		return nil, err
	}
	if !shaPattern.MatchString(main.SHA) {
		return nil, errors.New("invalid main SHA")
	}
	return verifiedMerges(ctx, cfg, api, search.Items, main.SHA, now)
}

func verifiedMerges(ctx context.Context, cfg *factoryv1.BoardRepository, api API, foundItems []githubIssue, mainSHA string, now time.Time) ([]*factoryv1.BoardItem, error) {
	root := "repos/" + cfg.GetRepository()
	var items []*factoryv1.BoardItem
	for _, found := range foundItems {
		var pr githubPR
		if err := api.Get(ctx, root+"/pulls/"+strconv.FormatInt(found.Number, 10), &pr); err != nil {
			return nil, err
		}
		if !pr.Merged || pr.MergedAt == nil {
			return nil, errors.New("merge search not confirmed")
		}
		item, err := pullItem(ctx, cfg, api, pr, mainSHA, now)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

func pullItem(ctx context.Context, cfg *factoryv1.BoardRepository, api API, pr githubPR, mainSHA string, now time.Time) (*factoryv1.BoardItem, error) {
	item := &factoryv1.BoardItem{Key: "pull/" + strconv.FormatInt(pr.Number, 10), Title: pr.Title, Url: pr.HTMLURL, PullRequestNumber: pr.Number, MainSha: mainSHA, Status: "PR: merge/check evidence not established"}
	if pr.MergedAt == nil {
		return item, nil
	}
	if pr.MergedAt.After(now) || !shaPattern.MatchString(pr.MergeSHA) {
		return nil, errors.New("invalid merge evidence")
	}
	// The list response's merged_at is the merge observation; an open or unmerged
	// PR is never promoted because its checks happen to be green.
	item.Merged = true
	item.MergeTime = timestamppb.New(*pr.MergedAt)
	item.MergeSha = pr.MergeSHA
	root := "repos/" + cfg.GetRepository()
	var comparison struct {
		Status string `json:"status"`
	}
	if err := api.Get(ctx, root+"/compare/"+pr.MergeSHA+"..."+mainSHA, &comparison); err != nil {
		return nil, err
	}
	item.MainBound = comparison.Status == "ahead" || comparison.Status == "identical"
	checked, err := requiredChecks(ctx, api, root, pr.MergeSHA, cfg.GetRequiredChecks())
	if err != nil {
		return nil, err
	}
	item.RequiredChecksSucceeded = checked
	return item, nil
}

func requiredChecks(ctx context.Context, api API, root, sha string, required []string) (bool, error) {
	var response struct {
		Total int `json:"total_count"`
		Runs  []struct {
			Name       string `json:"name"`
			Head       string `json:"head_sha"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	if err := api.Get(ctx, root+"/commits/"+sha+"/check-runs?per_page=100&filter=latest", &response); err != nil {
		return false, err
	}
	if response.Total > 100 {
		return false, errors.New("check observation limit exceeded")
	}
	checks := map[string]bool{}
	for _, run := range response.Runs {
		success := run.Head == sha && run.Status == "completed" && run.Conclusion == "success"
		old, seen := checks[run.Name]
		checks[run.Name] = success && (!seen || old)
	}
	for _, name := range required {
		if !checks[name] {
			return false, nil
		}
	}
	return true, nil
}

func readWorkers(cfg *factoryv1.BoardConfig, now time.Time) (*factoryv1.WorkerObservations, error) {
	data, err := ReadPrivate(cfg.GetWorkerSource())
	if err != nil {
		return nil, err
	}
	workers := &factoryv1.WorkerObservations{}
	if err := protojson.Unmarshal(data, workers); err != nil {
		return nil, err
	}
	if len(workers.GetWorkers()) > 100 {
		return nil, errors.New("worker limit exceeded")
	}
	allowed := map[string]bool{}
	for _, repo := range cfg.GetRepositories() {
		allowed[repo.GetRepository()] = true
	}
	seen := map[string]bool{}
	for _, worker := range workers.GetWorkers() {
		if err := validateWorker(worker, allowed, seen, now); err != nil {
			return nil, err
		}
		seen[worker.GetWorkerId()] = true
	}
	return workers, nil
}

func validateWorker(w *factoryv1.WorkerObservation, allowed, seen map[string]bool, now time.Time) error {
	if w.GetWorkerId() == "" || seen[w.GetWorkerId()] || !allowed[w.GetRepository()] || w.GetIssueNumber() < 1 {
		return errors.New("invalid worker assignment")
	}
	ts := w.GetHeartbeatTime()
	if ts == nil || ts.CheckValid() != nil || ts.AsTime().After(now) {
		return errors.New("invalid worker heartbeat")
	}
	return nil
}

func joinIssues(ctx context.Context, cfg *factoryv1.BoardRepository, api API, items []*factoryv1.BoardItem) ([]*factoryv1.BoardItem, error) {
	var fields []string
	for _, item := range items {
		if item.GetPullRequestNumber() > 0 {
			fields = append(fields, fmt.Sprintf("p%d:pullRequest(number:%d){closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}} pageInfo{hasNextPage}}}", item.GetPullRequestNumber(), item.GetPullRequestNumber()))
		}
	}
	if len(fields) == 0 {
		return items, nil
	}
	owner, repo, _ := strings.Cut(cfg.GetRepository(), "/")
	query := fmt.Sprintf("query {repository(owner:%q,name:%q){%s}}", owner, repo, strings.Join(fields, " "))
	var response associationResponse
	if err := api.Get(ctx, "graphql?query="+url.QueryEscape(query), &response); err != nil {
		return nil, err
	}
	if len(response.Errors) > 0 || response.Data.Repository == nil {
		return nil, errors.New("issue association unavailable")
	}
	return applyAssociations(cfg.GetRepository(), items, response.Data.Repository)
}

type linkedIssue struct {
	Number     int64 `json:"number"`
	Repository struct {
		Name string `json:"nameWithOwner"`
	} `json:"repository"`
}
type linkedPull struct {
	References struct {
		Nodes []linkedIssue `json:"nodes"`
		Page  struct {
			More bool `json:"hasNextPage"`
		} `json:"pageInfo"`
	} `json:"closingIssuesReferences"`
}
type associationResponse struct {
	Data struct {
		Repository map[string]linkedPull `json:"repository"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func applyAssociations(repository string, items []*factoryv1.BoardItem, pulls map[string]linkedPull) ([]*factoryv1.BoardItem, error) {
	linked := map[int64]bool{}
	for _, item := range items {
		if item.GetPullRequestNumber() == 0 {
			continue
		}
		pull, ok := pulls["p"+strconv.FormatInt(item.GetPullRequestNumber(), 10)]
		if !ok || pull.References.Page.More {
			return nil, errors.New("issue association incomplete")
		}
		item.IssueNumber = matchingIssue(repository, pull.References.Nodes)
		linked[item.GetIssueNumber()] = item.GetIssueNumber() > 0
	}
	return withoutLinkedIssues(items, linked), nil
}

func matchingIssue(repository string, issues []linkedIssue) int64 {
	for _, issue := range issues {
		if issue.Repository.Name == repository && issue.Number > 0 {
			return issue.Number
		}
	}
	return 0
}

func withoutLinkedIssues(items []*factoryv1.BoardItem, linked map[int64]bool) []*factoryv1.BoardItem {
	result := make([]*factoryv1.BoardItem, 0, len(items))
	for _, item := range items {
		if item.GetPullRequestNumber() > 0 || !linked[item.GetIssueNumber()] {
			result = append(result, item)
		}
	}
	return result
}
