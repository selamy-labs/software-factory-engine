package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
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
}

var hostedScenes = map[string]sceneSpec{
	"":                           {control: "paused"},
	"film-populated":             {control: "paused"},
	"film-released":              {control: "released"},
	"film-stale":                 {control: "paused"},
	"film-multi-repo":            {control: "paused"},
	"hosted-cross-repo":          {control: "paused"},
	"hosted-safe-links":          {control: "paused"},
	"film-single-source-failure": {control: "paused", initialRefresh: true, failRepo: "fictional/second"},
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
	case "film-populated", "film-released", "film-control-missing", "film-control-malformed":
		return filmPopulatedSnapshot(now), released, nil
	case "film-stale":
		return filmStaleSnapshot(now), false, nil
	case "film-multi-repo":
		return filmMultiRepoSnapshot(now), false, nil
	case "hosted-cross-repo":
		return hostedCrossRepoSnapshot(now), false, nil
	case "hosted-safe-links":
		return hostedSafeLinksSnapshot(now), false, nil
	case "film-single-source-failure":
		return filmMultiRepoSnapshot(now), false, nil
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

// syntheticBoardAPI simulates the GitHub REST and GraphQL API for the
// credentialless public fixture using static responses instead of live GitHub
// calls or full board.API route coverage.
// Tracked in https://github.com/selamy-labs/software-factory-engine/issues/32.
type syntheticBoardAPI struct {
	failRepo string
	pass     atomic.Int64
}

func (s *syntheticBoardAPI) Get(_ context.Context, route string, out any) error {
	if s.failRepo != "" && strings.Contains(route, s.failRepo) {
		return errors.New("synthetic source unavailable")
	}
	payload := s.responseFor(route)
	if payload == "" {
		return fmt.Errorf("unexpected synthetic board route: %s", route)
	}
	return json.Unmarshal([]byte(payload), out)
}

func (s *syntheticBoardAPI) responseFor(route string) string {
	pass := s.pass.Load()
	statusSuffix := ""
	if pass > 0 {
		statusSuffix = fmt.Sprintf(" (recovered refresh pass %d)", pass)
	}
	switch {
	case strings.Contains(route, "/issues?state=open"):
		return fmt.Sprintf(`[{"number":101,"title":"Healthy repo observed issue #101%s","html_url":"https://github.com/fictional/project/issues/101"}]`, statusSuffix)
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
