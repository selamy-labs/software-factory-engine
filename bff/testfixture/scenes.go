package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"film-multi-repo-healthy":    {control: "paused", initialRefresh: true, writeWorkers: true},
	"film-single-source-failure": {control: "paused", initialRefresh: true, failRepo: "fictional/second", writeWorkers: true},
	"film-control-missing":       {control: "missing"},
	"film-control-malformed":     {control: "malformed"},
}

func sceneSpecFor(scene string) (sceneSpec, error) {
	spec, ok := hostedScenes[scene]
	if !ok {
		return sceneSpec{}, fmt.Errorf("testfixture: unknown scene %q", scene)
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
	case "film-populated", "film-released", "film-control-missing", "film-control-malformed":
		return filmPopulatedSnapshot(now), released, nil
	case "film-stale":
		return filmStaleSnapshot(now), false, nil
	case "film-multi-repo", "film-multi-repo-healthy", "film-single-source-failure":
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

type fakeSourceCall struct {
	Repository string `json:"repository"`
	Route      string `json:"route"`
	Outcome    string `json:"outcome"`
	Error      string `json:"error,omitempty"`
}

type syntheticBoardAPI struct {
	failRepo string
	pass     atomic.Int64
	mu       sync.Mutex
	calls    []fakeSourceCall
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
	case strings.Contains(route, "fictional/second"),
		strings.Contains(route, "fictional%2Fsecond"),
		strings.Contains(route, "name%3A%22second%22"):
		return "fictional/second"
	case strings.Contains(route, "fictional/project"),
		strings.Contains(route, "fictional%2Fproject"),
		strings.Contains(route, "name%3A%22project%22"):
		return "fictional/project"
	default:
		return ""
	}
}

func (s *syntheticBoardAPI) Get(_ context.Context, route string, out any) error {
	repo := routeRepo(route)
	if s.failRepo != "" && repo == s.failRepo {
		err := errors.New("synthetic source unavailable")
		s.recordCall(repo, route, "failed", err.Error())
		return err
	}
	payload := s.responseFor(repo, route)
	if payload == "" {
		err := fmt.Errorf("unexpected synthetic board route: %s", route)
		s.recordCall(repo, route, "error", err.Error())
		return err
	}
	if err := json.Unmarshal([]byte(payload), out); err != nil {
		s.recordCall(repo, route, "error", err.Error())
		return err
	}
	s.recordCall(repo, route, "ok", "")
	return nil
}

func (s *syntheticBoardAPI) responseFor(repo, route string) string {
	pass := s.pass.Load()
	statusSuffix := ""
	if pass > 0 {
		statusSuffix = fmt.Sprintf(" (recovered refresh pass %d)", pass)
	}
	if repo == "fictional/second" {
		return secondResponse(route, statusSuffix)
	}
	return projectResponse(route, statusSuffix)
}

func projectResponse(route, statusSuffix string) string {
	switch {
	case strings.Contains(route, "/issues?state=open"):
		return fmt.Sprintf(`[{"number":101,"title":"Healthy repo observed issue #101%s","html_url":"https://github.com/fictional/project/issues/101"},{"number":102,"title":"Healthy repo active issue #102%s","html_url":"https://github.com/fictional/project/issues/102"}]`, statusSuffix, statusSuffix)
	case strings.Contains(route, "/pulls?state=open"):
		return fmt.Sprintf(`[{"number":204,"title":"PR #204: Healthy source green review%s","html_url":"https://github.com/fictional/project/pull/204","state":"open"}]`, statusSuffix)
	case strings.HasPrefix(route, "search/issues"):
		return `{"total_count":0,"incomplete_results":false,"items":[]}`
	case strings.HasPrefix(route, "graphql?"):
		return `{"data":{"repository":{"p204":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`
	default:
		return ""
	}
}

func secondResponse(route, statusSuffix string) string {
	switch {
	case strings.Contains(route, "/issues?state=open"):
		return fmt.Sprintf(`[{"number":201,"title":"fictional/second #201: Healthy secondary issue%s","html_url":"https://github.com/fictional/second/issues/201"}]`, statusSuffix)
	case strings.Contains(route, "/pulls?state=open"):
		return fmt.Sprintf(`[{"number":301,"title":"fictional/second PR #301: Healthy secondary review%s","html_url":"https://github.com/fictional/second/pull/301","state":"open"}]`, statusSuffix)
	case strings.HasPrefix(route, "search/issues"):
		return `{"total_count":0,"incomplete_results":false,"items":[]}`
	case strings.HasPrefix(route, "graphql?"):
		return `{"data":{"repository":{"p301":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`
	default:
		return ""
	}
}
