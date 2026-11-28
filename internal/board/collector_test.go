package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

type fixtureAPI struct {
	fail    string
	replace map[string]string
	now     time.Time
}

func (f fixtureAPI) Get(_ context.Context, route string, out any) error {
	if f.fail != "" && strings.Contains(route, f.fail) {
		return errors.New("source failed")
	}
	response := ""
	for match, value := range f.replace {
		if strings.Contains(route, match) {
			response = value
		}
	}
	if response == "" {
		response = f.response(route)
	}
	if response == "" {
		return fmt.Errorf("unexpected fixture route %s", route)
	}
	return json.Unmarshal([]byte(response), out)
}
func (f fixtureAPI) response(route string) string {
	sha := strings.Repeat("a", 40)
	switch {
	case strings.HasPrefix(route, "graphql?"):
		return `{"data":{"repository":{"p2":{"closingIssuesReferences":{"nodes":[{"number":1,"repository":{"nameWithOwner":"fictional/project"}}],"pageInfo":{"hasNextPage":false}}},"p3":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`
	case strings.Contains(route, "/issues?state=open"):
		return `[{"number":1,"title":"Issue","html_url":"https://github.com/fictional/project/issues/1"}]`
	case strings.Contains(route, "/pulls?state=open"):
		return `[{"number":2,"title":"Open PR","html_url":"https://github.com/fictional/project/pull/2","state":"open"}]`
	case strings.HasPrefix(route, "search/issues?"):
		return `{"total_count":1,"items":[{"number":3}]}`
	case strings.Contains(route, "/commits/main"):
		return `{"sha":"` + sha + `"}`
	case strings.Contains(route, "/pulls/3"):
		return `{"number":3,"title":"Merged PR","html_url":"https://github.com/fictional/project/pull/3","merged":true,"merged_at":"` + f.now.Add(-time.Hour).UTC().Format(time.RFC3339) + `","merge_commit_sha":"` + sha + `"}`
	case strings.Contains(route, "/compare/"):
		return `{"status":"identical"}`
	case strings.Contains(route, "/check-runs?"):
		return `{"total_count":1,"check_runs":[{"name":"ci","head_sha":"` + sha + `","status":"completed","conclusion":"success"}]}`
	}
	return ""
}

func TestCollectionJoinsIssuePRAndMergeEvidence(t *testing.T) {
	// Arrange
	now := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)
	cfg := testConfig(t)
	// Act
	snapshot := Collect(context.Background(), cfg, &factoryv1.BoardSnapshot{}, fixtureAPI{now: now}, now)
	// Assert
	source := snapshot.GetRepositories()[0]
	if source.GetError() != "" || len(source.GetItems()) != 2 || snapshot.GetWorkerError() != "" {
		t.Fatalf("collection=%v", snapshot)
	}
	if source.Items[0].GetIssueNumber() != 1 || source.Items[0].GetPullRequestNumber() != 2 || !doneToday(source.Items[1], now, time.UTC) {
		t.Fatalf("join/proof failed: %v", source)
	}
}

func TestEveryFailedGitHubBoundaryRetainsSource(t *testing.T) {
	// Arrange
	now := time.Now()
	cfg := testConfig(t)
	routes := []string{"/issues?", "/pulls?", "search/issues?", "/commits/main", "/pulls/3", "/compare/", "/check-runs?", "graphql?"}
	for _, route := range routes {
		t.Run(route, func(t *testing.T) {
			// Act
			source := collectRepository(context.Background(), cfg.Repositories[0], &factoryv1.BoardSnapshot{}, fixtureAPI{now: now, fail: route}, now)
			// Assert
			if source.GetError() == "" || source.GetObservationTime() != nil {
				t.Fatalf("failed source became healthy: %v", source)
			}
		})
	}
}

func TestIncompleteOrInvalidEvidenceCannotComplete(t *testing.T) {
	// Arrange
	now := time.Now()
	cfg := testConfig(t)
	cases := []struct{ name, route, body string }{
		{"partial search", "search/issues?", `{"total_count":1,"incomplete_results":true}`},
		{"search limit", "search/issues?", `{"total_count":101}`},
		{"invalid main", "/commits/main", `{"sha":"bad"}`},
		{"unconfirmed merge", "/pulls/3", `{"merged":false}`},
		{"future merge", "/pulls/3", `{"merged":true,"merged_at":"2999-01-01T00:00:00Z","merge_commit_sha":"` + strings.Repeat("a", 40) + `"}`},
		{"check limit", "/check-runs?", `{"total_count":101}`},
		{"query error", "graphql?", `{"errors":[{"message":"no access"}]}`},
		{"missing PR association", "graphql?", `{"data":{"repository":{}}}`},
		{"partial association", "graphql?", `{"data":{"repository":{"p2":{"closingIssuesReferences":{"pageInfo":{"hasNextPage":true}}}}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := fixtureAPI{now: now, replace: map[string]string{tc.route: tc.body}}
			// Act
			source := collectRepository(context.Background(), cfg.Repositories[0], &factoryv1.BoardSnapshot{}, api, now)
			// Assert
			if source.GetError() == "" {
				t.Fatalf("invalid evidence accepted: %v", source)
			}
		})
	}
}

func TestNoPRsNeedsNoAssociationOrMainQuery(t *testing.T) {
	// Arrange
	cfg := testConfig(t)
	cfg.Repositories[0].Label = "factory"
	api := fixtureAPI{now: time.Now(), replace: map[string]string{"/pulls?": "[]", "search/issues?": `{"total_count":0,"items":[]}`}}
	// Act
	items, err := repositoryItems(context.Background(), cfg.Repositories[0], api, time.Now())
	// Assert
	if err != nil || len(items) != 1 || items[0].GetIssueNumber() != 1 {
		t.Fatalf("items=%v err=%v", items, err)
	}
}

func TestAssociationIgnoresOtherRepositoriesAndNonpositiveIssues(t *testing.T) {
	// Arrange
	query := "query {repository(owner:\"fictional\",name:\"project\"){p2:pullRequest(number:2){closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}} pageInfo{hasNextPage}}}}}"
	response := `{"data":{"repository":{"p2":{"closingIssuesReferences":{"nodes":[{"number":1,"repository":{"nameWithOwner":"other/project"}},{"number":0,"repository":{"nameWithOwner":"fictional/project"}}]}}}}}`
	api := &fakeAPI{responses: map[string]string{"graphql?query=" + url.QueryEscape(query): response}}
	// Act
	items, err := joinIssues(context.Background(), testConfig(t).Repositories[0], api, []*factoryv1.BoardItem{{Key: "pull/2", PullRequestNumber: 2}})
	// Assert
	if err != nil || items[0].GetIssueNumber() != 0 {
		t.Fatalf("foreign issue joined: %v %v", items, err)
	}
}
