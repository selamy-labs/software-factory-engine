package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const testCommitSHA = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"

type sceneSpec struct {
	control        string
	initialRefresh bool
	failRepo       string
	rateLimitRepo  string
	writeWorkers   bool
}

var hostedScenes = map[string]sceneSpec{
	"":                           {control: "paused"},
	"film-populated":             {control: "paused"},
	"film-released":              {control: "released"},
	"film-stale":                 {control: "paused"},
	"film-multi-repo":            {control: "paused"},
	"hosted-cross-repo":          {control: "paused"},
	"hosted-safe-links":          {control: "paused"},
	"hosted-story-portfolio":     {control: "paused"},
	"film-multi-repo-healthy":    {control: "paused", initialRefresh: true, writeWorkers: true},
	"film-single-source-failure": {control: "paused", initialRefresh: true, failRepo: "fictional/second", writeWorkers: true},
	"film-rate-limited":          {control: "paused", initialRefresh: true, rateLimitRepo: "fictional/second"},
	"film-control-missing":       {control: "missing"},
	"film-control-malformed":     {control: "malformed"},
}

func validSceneNames() []string {
	names := make([]string, 0, len(hostedScenes))
	for name := range hostedScenes {
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func sceneSpecFor(scene string) (sceneSpec, error) {
	spec, ok := hostedScenes[scene]
	if !ok {
		return sceneSpec{}, fmt.Errorf(
			"testfixture: unknown scene %q (omit --scene for the default fixture, or choose one of: %s)",
			scene,
			strings.Join(validSceneNames(), ", "),
		)
	}
	return spec, nil
}

func buildSceneSnapshot(scene string, now time.Time) (*factoryv1.BoardSnapshot, bool, error) {
	spec, err := sceneSpecFor(scene)
	if err != nil {
		return nil, false, err
	}
	released := spec.control == "released"
	switch scene {
	case "":
		return defaultXSSSnapshot(), false, nil
	case "film-populated", "film-released", "film-control-missing", "film-control-malformed", "hosted-story-portfolio":
		return filmPopulatedSnapshot(now), released, nil
	case "film-stale":
		return filmStaleSnapshot(now), false, nil
	case "film-multi-repo", "film-multi-repo-healthy", "film-single-source-failure", "film-rate-limited":
		return filmMultiRepoSnapshot(now), false, nil
	case "hosted-cross-repo":
		return hostedCrossRepoSnapshot(now), false, nil
	case "hosted-safe-links":
		return hostedSafeLinksSnapshot(now), false, nil
	default:
		return nil, false, fmt.Errorf("testfixture: unknown scene %q", scene)
	}
}

func defaultXSSSnapshot() *factoryv1.BoardSnapshot {
	return &factoryv1.BoardSnapshot{Repositories: []*factoryv1.RepositoryObservation{{
		Repository:      "fictional/project",
		ObservationTime: timestamppb.New(pinnedObservationTime),
		Items: []*factoryv1.BoardItem{{
			Key: "issue/1", Title: `<script>alert("fixture")</script>`,
			Url: "javascript:alert(1)", IssueNumber: 1, Status: "Ready",
		}},
	}}}
}

func hostedCrossRepoSnapshot(now time.Time) *factoryv1.BoardSnapshot {
	snap := filmPopulatedSnapshot(now)
	futureTS := timestamppb.New(now.Add(10 * time.Minute))
	snap.Repositories = append(snap.Repositories, &factoryv1.RepositoryObservation{
		Repository:      "fictional/second",
		ObservationTime: futureTS,
		Items: []*factoryv1.BoardItem{
			{Key: "issue/201", Title: "fictional/second #201: Future heartbeat worker claim", Url: "https://github.com/fictional/second/issues/201", IssueNumber: 201, Status: "Worker heartbeat claims ahead of clock"},
			{Key: "issue/201", Title: "fictional/second #201 DUPLICATE IGNORED", Url: "https://github.com/fictional/second/issues/201", IssueNumber: 201, Status: "Duplicate ready entry ignored"},
			{Key: "pull/302", Title: "fictional/second PR #302: Future merge timestamp rejected", Url: "https://github.com/fictional/second/pull/302", PullRequestNumber: 302, Merged: true, MainBound: true, RequiredChecksSucceeded: true, MergeSha: testCommitSHA, MainSha: testCommitSHA, MergeTime: futureTS, Status: "Future merge timestamp cannot promote to Done today"},
		},
	})
	snap.Workers.Workers = append(snap.Workers.Workers, &factoryv1.WorkerObservation{
		WorkerId: "worker-2", Repository: "fictional/second", IssueNumber: 201, HeartbeatTime: futureTS, Status: "running",
	})
	return snap
}

func hostedSafeLinksSnapshot(now time.Time) *factoryv1.BoardSnapshot {
	freshTS := timestamppb.New(now.Add(-15 * time.Second))
	return &factoryv1.BoardSnapshot{
		CollectionTime: freshTS,
		Repositories: []*factoryv1.RepositoryObservation{{
			Repository:      "fictional/project",
			ObservationTime: freshTS,
			Items: []*factoryv1.BoardItem{
				{Key: "issue/101", Title: "Approved link: Safe evidence issue #101", Url: "https://github.com/fictional/project/issues/101", IssueNumber: 101, Status: "Approved GitHub issue link clickable"},
				{Key: "issue/102", Title: `<script>alert("xss")</script> Safe escaped title`, Url: "javascript:alert(1)", IssueNumber: 102, Status: "Worker running; script & javascript: link neutralized"},
				{Key: "pull/205", Title: "Rejected non-GitHub link (#205)", Url: "https://evil.invalid/fictional/project/pull/205", PullRequestNumber: 205, Status: "Off-host HTTPS link stripped"},
				{Key: "pull/206", Title: "Rejected userinfo/query link (#206)", Url: "https://user@github.com/fictional/project/pull/206?secret=1", PullRequestNumber: 206, Status: "Credential/query link stripped"},
				{Key: "pull/207", Title: "Rejected cross-repo link (#207)", Url: "https://github.com/other/project/pull/207", PullRequestNumber: 207, Status: "Foreign repository link stripped"},
			},
		}},
		Workers: &factoryv1.WorkerObservations{Workers: []*factoryv1.WorkerObservation{{
			WorkerId: "worker-1", Repository: "fictional/project", IssueNumber: 102, HeartbeatTime: freshTS, Status: "running",
		}}},
	}
}

const (
	defaultGitHubRateLimit      = 60
	defaultGitHubRetryAfter     = 30 * time.Second
	defaultSyntheticSourceError = "synthetic source unavailable"
)

var errGitHubRateLimited = errors.New("github: API rate limit exceeded")

type gitHubRateLimitError struct {
	Route      string
	Limit      int64
	Remaining  int64
	RetryAfter time.Duration
}

func (e *gitHubRateLimitError) Error() string {
	return fmt.Sprintf("github HTTP 429 rate limit exceeded on %s (limit=%d remaining=%d retry_after=%s)", e.Route, e.Limit, e.Remaining, e.RetryAfter)
}

func (e *gitHubRateLimitError) Unwrap() error {
	return errGitHubRateLimited
}

type fakeSourceCall struct {
	Repository string `json:"repository"`
	Route      string `json:"route"`
	Outcome    string `json:"outcome"`
	Error      string `json:"error,omitempty"`
}

// FAKE: GitHub GraphQL/REST board API not wired in testfixture.
// Simulates configurable provider delays, context cancellation, rate-limit
// exhaustion/recovery, per-repo failures, and call-log receipts.
// See https://github.com/selamy-labs/software-factory-engine/issues/32.
type syntheticBoardAPI struct {
	failRepo       string
	rateLimitRepo  string
	delay          time.Duration
	rateLimitAfter int64
	rateLimitReset time.Duration
	now            func() time.Time

	pass       atomic.Int64
	mu         sync.Mutex
	calls      []fakeSourceCall
	quotaCalls int64
	reset      time.Time
}

func (s *syntheticBoardAPI) recordCall(repo, route, outcome, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, fakeSourceCall{Repository: repo, Route: route, Outcome: outcome, Error: errMsg})
}

func (s *syntheticBoardAPI) snapshotCalls() []fakeSourceCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeSourceCall(nil), s.calls...)
}

func routeRepo(route string) string {
	switch {
	case strings.HasPrefix(route, "repos/fictional/second/"),
		strings.Contains(route, "repo%3Afictional%2Fsecond+"),
		strings.Contains(route, "owner%3A%22fictional%22%2Cname%3A%22second%22"):
		return "fictional/second"
	case strings.HasPrefix(route, "repos/fictional/project/"),
		strings.Contains(route, "repo%3Afictional%2Fproject+"),
		strings.Contains(route, "owner%3A%22fictional%22%2Cname%3A%22project%22"):
		return "fictional/project"
	default:
		return ""
	}
}

func (s *syntheticBoardAPI) Get(ctx context.Context, route string, out any) error {
	repo := routeRepo(route)
	if err := s.waitForProviderDelay(ctx); err != nil {
		s.recordCall(repo, route, "error", err.Error())
		return err
	}
	payload := s.responseFor(repo, route)
	if payload == "" {
		err := fmt.Errorf("unexpected synthetic board route: %s", route)
		s.recordCall(repo, route, "error", err.Error())
		return err
	}
	if err := s.checkFailure(repo, route); err != nil {
		s.recordCall(repo, route, "failed", err.Error())
		return err
	}
	if err := json.Unmarshal([]byte(payload), out); err != nil {
		s.recordCall(repo, route, "error", err.Error())
		return err
	}
	s.recordCall(repo, route, "ok", "")
	return nil
}

func (s *syntheticBoardAPI) waitForProviderDelay(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.delay <= 0 {
		return nil
	}
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *syntheticBoardAPI) checkFailure(repo, route string) error {
	if s.failRepo != "" && repo == s.failRepo {
		return errors.New(defaultSyntheticSourceError)
	}
	if s.rateLimitRepo != "" && repo == s.rateLimitRepo {
		return s.rateLimitError(route, 0)
	}
	return s.consumeQuota(route)
}

func (s *syntheticBoardAPI) consumeQuota(route string) error {
	if s.rateLimitAfter <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.currentTime()
	if !s.reset.IsZero() && !now.Before(s.reset) {
		s.quotaCalls = 0
		s.reset = time.Time{}
	}
	s.quotaCalls++
	if s.quotaCalls <= s.rateLimitAfter {
		return nil
	}
	if s.reset.IsZero() {
		s.reset = now.Add(s.effectiveRateLimitReset())
	}
	return s.rateLimitError(route, s.retryAfterLocked(now))
}

func (s *syntheticBoardAPI) effectiveRateLimitReset() time.Duration {
	if s.rateLimitReset > 0 {
		return s.rateLimitReset
	}
	return defaultGitHubRetryAfter
}

func (s *syntheticBoardAPI) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *syntheticBoardAPI) retryAfterLocked(now time.Time) time.Duration {
	if !s.reset.IsZero() && s.reset.After(now) {
		return s.reset.Sub(now)
	}
	return s.effectiveRateLimitReset()
}

func (s *syntheticBoardAPI) rateLimitError(route string, retryAfter time.Duration) error {
	limit := s.rateLimitAfter
	if limit <= 0 {
		limit = defaultGitHubRateLimit
	}
	if retryAfter <= 0 {
		retryAfter = defaultGitHubRetryAfter
	}
	return &gitHubRateLimitError{
		Route:      route,
		Limit:      limit,
		Remaining:  0,
		RetryAfter: retryAfter,
	}
}

type repoFixture struct {
	pr                     int
	issues, pulls, graphql string
}

var syntheticRepoFixtures = map[string]repoFixture{
	"fictional/project": {
		pr:      204,
		issues:  `[{"number":101,"title":"Healthy repo observed issue #101%s","html_url":"https://github.com/fictional/project/issues/101"},{"number":102,"title":"Healthy repo active issue #102%s","html_url":"https://github.com/fictional/project/issues/102"}]`,
		pulls:   `[{"number":204,"title":"PR #204: Healthy source green review%s","html_url":"https://github.com/fictional/project/pull/204","state":"open"}]`,
		graphql: `{"data":{"repository":{"p204":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`,
	},
	"fictional/second": {
		pr:      301,
		issues:  `[{"number":201,"title":"fictional/second #201: Healthy secondary issue%s","html_url":"https://github.com/fictional/second/issues/201"}]`,
		pulls:   `[{"number":301,"title":"fictional/second PR #301: Healthy secondary review%s","html_url":"https://github.com/fictional/second/pull/301","state":"open"}]`,
		graphql: `{"data":{"repository":{"p301":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`,
	},
}

func (s *syntheticBoardAPI) responseFor(repo, route string) string {
	fix, ok := syntheticRepoFixtures[repo]
	if !ok {
		return ""
	}
	statusSuffix := ""
	if pass := s.pass.Load(); pass > 0 {
		statusSuffix = fmt.Sprintf(" (recovered refresh pass %d)", pass)
	}
	switch {
	case route == "repos/"+repo+"/issues?state=open&per_page=100&sort=updated&direction=desc":
		return strings.ReplaceAll(fix.issues, "%s", statusSuffix)
	case route == "repos/"+repo+"/pulls?state=open&sort=updated&direction=desc&per_page=100":
		return strings.ReplaceAll(fix.pulls, "%s", statusSuffix)
	case isValidMergedPRSearch(repo, route):
		return `{"total_count":0,"incomplete_results":false,"items":[]}`
	case isValidGraphQLRoute(repo, fix.pr, route):
		return fix.graphql
	default:
		return ""
	}
}

func isValidMergedPRSearch(repo, route string) bool {
	path, rawQuery, ok := strings.Cut(route, "?")
	if !ok || path != "search/issues" || len(strings.Split(rawQuery, "&")) != 2 {
		return false
	}
	params, err := url.ParseQuery(rawQuery)
	if err != nil || len(params) != 2 {
		return false
	}
	qVals, perPage := params["q"], params["per_page"]
	if len(qVals) != 1 || len(perPage) != 1 || perPage[0] != "100" {
		return false
	}
	return isValidMergedPRQuery(repo, qVals[0])
}

func isValidMergedPRQuery(repo, q string) bool {
	parts := strings.Split(q, " ")
	if len(parts) != 4 || parts[0] != "repo:"+repo || parts[1] != "is:pr" || parts[2] != "is:merged" {
		return false
	}
	since, ok := strings.CutPrefix(parts[3], "merged:>=")
	if !ok || len(since) != len("2006-01-02") {
		return false
	}
	_, err := time.Parse("2006-01-02", since)
	return err == nil
}

func isValidGraphQLRoute(repo string, pr int, route string) bool {
	path, rawQuery, ok := strings.Cut(route, "?")
	if !ok || path != "graphql" || strings.Contains(rawQuery, "&") {
		return false
	}
	params, err := url.ParseQuery(rawQuery)
	if err != nil || len(params) != 1 || len(params["query"]) != 1 {
		return false
	}
	owner, name, _ := strings.Cut(repo, "/")
	want := fmt.Sprintf("query {repository(owner:%q,name:%q){p%d:pullRequest(number:%d){closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}} pageInfo{hasNextPage}}}}}", owner, name, pr, pr)
	return params["query"][0] == want
}
