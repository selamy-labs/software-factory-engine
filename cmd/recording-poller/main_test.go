package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
)

const (
	testHeadSHA1 = "1111111111111111111111111111111111111111"
	testHeadSHA2 = "2222222222222222222222222222222222222222"
	testBaseSHA  = "3333333333333333333333333333333333333333"
	testMergeSHA = "4444444444444444444444444444444444444444"
	testBlobSHA1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testBlobSHA2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func testEnvMap() map[string]string {
	return map[string]string{
		"FACTORY_PROJECT":                  "example-project",
		"FACTORY_REGION":                   "us-central1",
		"FACTORY_RECORDING_PUBLISHER_JOB":  "factory-recording-publisher",
		"FACTORY_PUBLISHER_APP_ID":         "42",
		"FACTORY_PUBLISHER_APP_KEY_SECRET": "projects/example-project/secrets/factory-publisher-app-key",
	}
}

func mapGetenv(env map[string]string) func(credentials.Key) string {
	return func(k credentials.Key) string {
		return env[k.String()]
	}
}

func TestParseSettingsAndErrors(t *testing.T) {
	s, err := parseSettings(nil, mapGetenv(testEnvMap()), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	wantJob := "projects/example-project/locations/us-central1/jobs/factory-recording-publisher"
	if s.PublisherJob != wantJob || s.MaxDispatch != 10 || s.AppID != 42 {
		t.Fatalf("unexpected settings: %+v", s)
	}

	fullEnv := testEnvMap()
	fullEnv["FACTORY_RECORDING_PUBLISHER_JOB"] = "projects/other-project/locations/europe-west1/jobs/custom-job"
	fullEnv["FACTORY_POLLER_MAX_DISPATCH"] = "3"
	s, err = parseSettings(nil, mapGetenv(fullEnv), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.PublisherJob != fullEnv["FACTORY_RECORDING_PUBLISHER_JOB"] || s.MaxDispatch != 3 {
		t.Fatalf("unexpected custom settings: %+v", s)
	}

	badCases := []struct {
		name string
		args []string
		mut  func(map[string]string)
	}{
		{"extra arg", []string{"unexpected"}, nil},
		{"unknown flag", []string{"--unknown"}, nil},
		{"bad project", nil, func(m map[string]string) { m["FACTORY_PROJECT"] = "BAD" }},
		{"bad region", nil, func(m map[string]string) { m["FACTORY_REGION"] = "" }},
		{"missing job", nil, func(m map[string]string) { m["FACTORY_RECORDING_PUBLISHER_JOB"] = "" }},
		{"bad short job", nil, func(m map[string]string) { m["FACTORY_RECORDING_PUBLISHER_JOB"] = "BAD_JOB" }},
		{"bad job path", nil, func(m map[string]string) { m["FACTORY_RECORDING_PUBLISHER_JOB"] = "projects/bad/jobs/x" }},
		{"bad app id", nil, func(m map[string]string) { m["FACTORY_PUBLISHER_APP_ID"] = "0" }},
		{"missing secret", nil, func(m map[string]string) { m["FACTORY_PUBLISHER_APP_KEY_SECRET"] = "" }},
		{"zero max dispatch", nil, func(m map[string]string) { m["FACTORY_POLLER_MAX_DISPATCH"] = "0" }},
		{"non-int max dispatch", nil, func(m map[string]string) { m["FACTORY_POLLER_MAX_DISPATCH"] = "ten" }},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			env := testEnvMap()
			if tc.mut != nil {
				tc.mut(env)
			}
			if _, err := parseSettings(tc.args, mapGetenv(env), io.Discard); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestParseTargetsStrictPolicy(t *testing.T) {
	empty, err := parseTargets([]byte(`{}`))
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty policy failed: %v %v", empty, err)
	}

	valid := []byte(`{
		"example-org/repo-b": {"app_slug":"example-factory-publisher","workflow_id":22,"artifact":"a","prefix":"","checkout":"merge","required_workflow_ids":[91,92],"workflow_blob_sha":"` + testBlobSHA1 + `"},
		"example-org/repo-a": {"app_slug":"example-factory-publisher","workflow_id":11,"artifact":"b","prefix":"sub","checkout":"head"}
	}`)
	got, err := parseTargets(valid)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].repo != "example-org/repo-a" || got[1].repo != "example-org/repo-b" {
		t.Fatalf("expected sorted targets, got %+v", got)
	}

	invalidPolicies := []string{
		`null`,
		`{} {}`,
		`{"example-org/repo":{"app_slug":"app","workflow_id":1,"artifact":"a","checkout":"head","unknown":true}}`,
		`{"invalid-repo":{"app_slug":"app","workflow_id":1,"artifact":"a","checkout":"head"}}`,
		`{"example-org/repo":{"app_slug":"","workflow_id":1,"artifact":"a","checkout":"head"}}`,
		`{"example-org/repo":{"app_slug":"app","workflow_id":0,"artifact":"a","checkout":"head"}}`,
		`{"example-org/repo":{"app_slug":"app","workflow_id":1,"artifact":"","checkout":"head"}}`,
		`{"example-org/repo":{"app_slug":"app","workflow_id":1,"artifact":"a","checkout":"other"}}`,
		`{"example-org/repo":{"app_slug":"app","workflow_id":1,"artifact":"a","checkout":"head","workflow_blob_sha":"not-a-sha"}}`,
		`{"example-org/repo":{"app_slug":"app","workflow_id":1,"artifact":"a","checkout":"head","required_workflow_ids":null}}`,
		`{"example-org/repo":{"app_slug":"app","workflow_id":1,"artifact":"a","checkout":"head","required_workflow_ids":[0]}}`,
		`{"example-org/repo":{"app_slug":"app","workflow_id":1,"artifact":"a","checkout":"head","required_workflow_ids":[5,5]}}`,
	}
	for _, raw := range invalidPolicies {
		if _, err := parseTargets([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid policy: %s", raw)
		}
	}
}

type fakeRepoState struct {
	pulls    []pullRequest
	runs     map[int64][]workflowRun
	blobs    map[string]string
	comments map[int64][]issueComment
	refs     map[string]string
	commits  map[string]gitCommitInfo
}

type fakeGitHubServer struct {
	t         *testing.T
	appID     int64
	appSlug   string
	botUserID int64
	repos     map[string]*fakeRepoState
	tokenSeq  int
	srv       *httptest.Server
}

func newFakeGitHubServer(t *testing.T, appID int64, appSlug string, botUserID int64) *fakeGitHubServer {
	t.Helper()
	f := &fakeGitHubServer{
		t:         t,
		appID:     appID,
		appSlug:   appSlug,
		botUserID: botUserID,
		repos:     map[string]*fakeRepoState{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHubServer) handle(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/repos/") && strings.HasSuffix(path, "/installation") && r.Method == http.MethodGet:
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1001})
		return
	case strings.HasPrefix(path, "/app/installations/") && strings.HasSuffix(path, "/access_tokens") && r.Method == http.MethodPost:
		f.tokenSeq++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": fmt.Sprintf("ghs_fake_%d", f.tokenSeq)})
		return
	case path == "/apps/"+f.appSlug:
		_ = json.NewEncoder(w).Encode(map[string]any{"id": f.appID, "slug": f.appSlug})
		return
	case path == "/users/"+f.appSlug+"[bot]":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": f.botUserID, "type": "Bot", "login": f.appSlug + "[bot]"})
		return
	}
	if !strings.HasPrefix(path, "/repos/") {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(path, "/repos/"), "/")
	if len(parts) < 3 {
		http.NotFound(w, r)
		return
	}
	repoKey := parts[0] + "/" + parts[1]
	state, ok := f.repos[repoKey]
	if !ok {
		http.NotFound(w, r)
		return
	}
	f.handleRepo(w, r, state, parts[2:])
}

func (f *fakeGitHubServer) handleRepo(w http.ResponseWriter, r *http.Request, state *fakeRepoState, tail []string) {
	switch {
	case len(tail) == 1 && tail[0] == "pulls":
		var open []pullRequest
		for _, pr := range state.pulls {
			if pr.State == "open" {
				open = append(open, pr)
			}
		}
		if r.URL.Query().Get("page") == "" && len(open) > 1 {
			// Exercise Link rel="next" pagination when multiple PRs exist.
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?state=open&per_page=100&page=2>; rel="next"`, f.srv.URL, r.URL.Path))
			_ = json.NewEncoder(w).Encode(open[:1])
			return
		}
		if r.URL.Query().Get("page") == "2" {
			_ = json.NewEncoder(w).Encode(open[1:])
			return
		}
		_ = json.NewEncoder(w).Encode(open)
	case len(tail) == 4 && tail[0] == "actions" && tail[1] == "workflows" && tail[3] == "runs":
		wfID, _ := strconv.ParseInt(tail[2], 10, 64)
		headSHA := r.URL.Query().Get("head_sha")
		event := r.URL.Query().Get("event")
		var out []workflowRun
		for _, run := range state.runs[wfID] {
			if (headSHA == "" || run.HeadSHA == headSHA) && (event == "" || run.Event == event) {
				out = append(out, run)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": out})
	case len(tail) >= 2 && tail[0] == "contents":
		filePath := strings.Join(tail[1:], "/")
		ref := r.URL.Query().Get("ref")
		sha, ok := state.blobs[ref+":"+filePath]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "file", "path": filePath, "sha": sha})
	case len(tail) == 3 && tail[0] == "issues" && tail[2] == "comments":
		prNum, _ := strconv.ParseInt(tail[1], 10, 64)
		_ = json.NewEncoder(w).Encode(state.comments[prNum])
	case len(tail) >= 3 && tail[0] == "git" && tail[1] == "ref":
		ref := strings.Join(tail[2:], "/")
		sha, ok := state.refs[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]any{"sha": sha}})
	case len(tail) == 3 && tail[0] == "git" && tail[1] == "commits":
		commit, ok := state.commits[tail[2]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(commit)
	default:
		http.NotFound(w, r)
	}
}

func makePR(repoFull string, repoID, headRepoID, prID, num int64, state, headSHA, mergeSHA string) pullRequest {
	var pr pullRequest
	pr.ID = prID
	pr.Number = num
	pr.State = state
	pr.MergeCommitSHA = mergeSHA
	pr.Head.SHA = headSHA
	pr.Head.Repo = &struct {
		ID int64 `json:"id"`
	}{ID: headRepoID}
	pr.Base.SHA = testBaseSHA
	pr.Base.Repo.ID = repoID
	pr.Base.Repo.FullName = repoFull
	pr.Base.Repo.DefaultBranch = "main"
	return pr
}

func makeRun(repoFull string, repoID, headRepoID, wfID, runID, attempt int64, event, status, conclusion, headSHA, wfPath string, createdAt time.Time, prID, prNum int64) workflowRun {
	var run workflowRun
	run.ID = runID
	run.WorkflowID = wfID
	run.RunAttempt = attempt
	run.Event = event
	run.Status = status
	run.Conclusion = conclusion
	run.HeadSHA = headSHA
	run.Path = wfPath
	run.CreatedAt = createdAt
	run.Repository.ID = repoID
	run.Repository.FullName = repoFull
	run.HeadRepository.ID = headRepoID
	var lp linkedPull
	lp.ID = prID
	lp.Number = prNum
	lp.Head.SHA = headSHA
	lp.Head.Repo.ID = headRepoID
	lp.Base.SHA = testBaseSHA
	lp.Base.Repo.ID = repoID
	run.PullRequests = []linkedPull{lp}
	return run
}

func makeEvidenceComment(botID, appID int64, headSHA string, runID, attempt int64, started time.Time, gates map[string][2]int64) issueComment {
	meta := map[string]any{
		"pr_head_sha":    headSHA,
		"run_id":         strconv.FormatInt(runID, 10),
		"run_attempt":    attempt,
		"run_started_at": started.UTC().Format(time.RFC3339),
	}
	if len(gates) > 0 {
		meta["gate_versions"] = gates
	}
	raw, _ := json.Marshal(meta)
	var c issueComment
	c.ID = 500 + attempt
	c.Body = evidenceMarker + "\n<!-- story-evidence-meta:" + string(raw) + " -->\n### Story evidence"
	c.User.ID = botID
	c.User.Type = "Bot"
	c.PerformedViaGitHubApp = &struct {
		ID int64 `json:"id"`
	}{ID: appID}
	return c
}

func TestPollerScenarios(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	wfPath := ".github/workflows/ci.yml"

	t.Run("fresh PR, rerun attempt 2, idempotent skip, gate missing, closed/fork/unconfigured skipped", func(t *testing.T) {
		gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
		repoA := "example-org/repo-a"
		gh.repos[repoA] = &fakeRepoState{
			pulls: []pullRequest{
				// PR 1: fresh open PR -> DISPATCH
				makePR(repoA, 10, 10, 1001, 1, "open", testHeadSHA1, testMergeSHA),
				// PR 2: attempt 1 comment exists, attempt 2 succeeded -> DISPATCH attempt 2
				makePR(repoA, 10, 10, 1002, 2, "open", testHeadSHA1, testMergeSHA),
				// PR 3: already published attempt 1 -> SKIP
				makePR(repoA, 10, 10, 1003, 3, "open", testHeadSHA1, testMergeSHA),
				// PR 4: closed PR -> SKIP
				makePR(repoA, 10, 10, 1004, 4, "closed", testHeadSHA1, testMergeSHA),
				// PR 5: fork PR -> SKIP
				makePR(repoA, 10, 99, 1005, 5, "open", testHeadSHA1, testMergeSHA),
				// PR 6: required workflow 5678 missing -> SKIP
				makePR(repoA, 10, 10, 1006, 6, "open", testHeadSHA2, testMergeSHA),
			},
			runs: map[int64][]workflowRun{
				1234: {
					makeRun(repoA, 10, 10, 1234, 7001, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1001, 1),
					// Non-PR push event on PR 1 should not match.
					makeRun(repoA, 10, 10, 1234, 7000, 1, "push", "completed", "success", testHeadSHA1, wfPath, now.Add(time.Minute), 1001, 1),
					// PR 2 rerun attempt 2.
					makeRun(repoA, 10, 10, 1234, 7002, 2, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1002, 2),
					// PR 3 already published attempt 1.
					makeRun(repoA, 10, 10, 1234, 7003, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1003, 3),
					// PR 4 closed.
					makeRun(repoA, 10, 10, 1234, 7004, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1004, 4),
					// PR 5 fork.
					makeRun(repoA, 10, 99, 1234, 7005, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1005, 5),
					// PR 6 producer succeeded, required gate missing.
					makeRun(repoA, 10, 10, 1234, 7006, 1, "pull_request", "completed", "success", testHeadSHA2, wfPath, now, 1006, 6),
				},
				5678: {
					makeRun(repoA, 10, 10, 5678, 8001, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1001, 1),
					makeRun(repoA, 10, 10, 5678, 8002, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1002, 2),
					makeRun(repoA, 10, 10, 5678, 8003, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1003, 3),
					// PR 6 has failure on required workflow 5678.
					makeRun(repoA, 10, 10, 5678, 8006, 1, "pull_request", "completed", "failure", testHeadSHA2, wfPath, now, 1006, 6),
				},
			},
			blobs: map[string]string{
				"main:" + wfPath:            testBlobSHA1,
				testMergeSHA + ":" + wfPath: testBlobSHA1,
			},
			comments: map[int64][]issueComment{
				// Forged user comment on PR 1 should be ignored.
				1: {{ID: 10, Body: evidenceMarker + "\n<!-- story-evidence-meta:{\"pr_head_sha\":\"" + testHeadSHA1 + "\",\"run_id\":\"7001\",\"run_attempt\":1,\"run_started_at\":\"" + now.Format(time.RFC3339) + "\"} -->"}},
				2: {makeEvidenceComment(9001, 42, testHeadSHA1, 7002, 1, now, map[string][2]int64{"5678": {8002, 1}})},
				3: {makeEvidenceComment(9001, 42, testHeadSHA1, 7003, 1, now, map[string][2]int64{"5678": {8003, 1}})},
			},
		}
		// Unconfigured repo present on GitHub server must never be touched.
		gh.repos["example-org/unconfigured"] = &fakeRepoState{
			pulls: []pullRequest{makePR("example-org/unconfigured", 20, 20, 2001, 1, "open", testHeadSHA1, testMergeSHA)},
		}

		policyFile := filepath.Join(t.TempDir(), "targets.json")
		policy := `{"example-org/repo-a":{"app_slug":"example-factory-publisher","workflow_id":1234,"required_workflow_ids":[5678],"artifact":"story-evidence-{attempt}","prefix":"","checkout":"head"}}`
		if err := os.WriteFile(policyFile, []byte(policy), 0600); err != nil {
			t.Fatal(err)
		}

		var dispatches [][]string
		p := poller{
			policyPath:  policyFile,
			apiBase:     gh.srv.URL,
			httpClient:  gh.srv.Client(),
			appID:       42,
			jobName:     "projects/example-project/locations/us-central1/jobs/factory-recording-publisher",
			maxDispatch: 10,
			now:         func() time.Time { return time.Unix(0, 0) },
			mint: func(_ context.Context, owner, repo string) (string, error) {
				if owner != "example-org" || repo != "repo-a" {
					t.Fatalf("minted for unconfigured repo %s/%s", owner, repo)
				}
				return "tok", nil
			},
			runJob: func(_ context.Context, job string, args []string) (string, error) {
				dispatches = append(dispatches, args)
				return "op-1", nil
			},
		}

		summary, err := p.poll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := [][]string{
			{repoA, "1", "7001", "1"},
			{repoA, "2", "7002", "2"},
		}
		if summary.Targets != 1 || summary.Dispatched != 2 || !reflect.DeepEqual(dispatches, want) {
			t.Fatalf("summary=%+v dispatches=%v want=%v", summary, dispatches, want)
		}
	})

	t.Run("workflow_blob_sha configured vs omitted and max dispatch cap", func(t *testing.T) {
		gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
		repoA := "example-org/repo-a"
		repoB := "example-org/repo-b"
		gh.repos[repoA] = &fakeRepoState{
			pulls: []pullRequest{
				makePR(repoA, 10, 10, 1001, 1, "open", testHeadSHA1, testMergeSHA),
				makePR(repoA, 10, 10, 1002, 2, "open", testHeadSHA2, testMergeSHA),
			},
			runs: map[int64][]workflowRun{
				11: {
					makeRun(repoA, 10, 10, 11, 101, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1001, 1),
					makeRun(repoA, 10, 10, 11, 102, 1, "pull_request", "completed", "success", testHeadSHA2, wfPath, now, 1002, 2),
				},
			},
			blobs: map[string]string{
				// Default branch has testBlobSHA1, PR merge has testBlobSHA2 -> permitted only when workflow_blob_sha=testBlobSHA2.
				"main:" + wfPath:            testBlobSHA1,
				testMergeSHA + ":" + wfPath: testBlobSHA2,
			},
			comments: map[int64][]issueComment{},
		}
		gh.repos[repoB] = &fakeRepoState{
			pulls: []pullRequest{
				makePR(repoB, 20, 20, 2001, 1, "open", testHeadSHA1, testMergeSHA),
			},
			runs: map[int64][]workflowRun{
				22: {
					makeRun(repoB, 20, 20, 22, 201, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 2001, 1),
				},
			},
			blobs: map[string]string{
				"main:" + wfPath:            testBlobSHA1,
				testMergeSHA + ":" + wfPath: testBlobSHA2, // Omitted workflow_blob_sha: mismatch with main -> skipped!
			},
			comments: map[int64][]issueComment{},
		}

		policyFile := filepath.Join(t.TempDir(), "targets.json")
		policy := `{
			"example-org/repo-b":{"app_slug":"example-factory-publisher","workflow_id":22,"artifact":"story-{attempt}","checkout":"merge"},
			"example-org/repo-a":{"app_slug":"example-factory-publisher","workflow_id":11,"artifact":"story-{attempt}","checkout":"head","workflow_blob_sha":"` + testBlobSHA2 + `"}
		}`
		if err := os.WriteFile(policyFile, []byte(policy), 0600); err != nil {
			t.Fatal(err)
		}

		var dispatches [][]string
		p := poller{
			policyPath:  policyFile,
			apiBase:     gh.srv.URL,
			httpClient:  gh.srv.Client(),
			appID:       42,
			jobName:     "projects/example-project/locations/us-central1/jobs/factory-recording-publisher",
			maxDispatch: 1, // Cap at 1 dispatch!
			now:         func() time.Time { return time.Unix(0, 0) },
			mint:        func(context.Context, string, string) (string, error) { return "tok", nil },
			runJob: func(_ context.Context, _ string, args []string) (string, error) {
				dispatches = append(dispatches, args)
				return "op-cap", nil
			},
		}

		summary, err := p.poll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := [][]string{{repoA, "1", "101", "1"}}
		if summary.Dispatched != 1 || !reflect.DeepEqual(dispatches, want) {
			t.Fatalf("expected deterministic max_dispatch=1 (%v), got %+v %v", want, summary, dispatches)
		}

		// With cap raised and repo-b having mismatched default-branch workflow blob, repo-a PR 2 dispatches and repo-b skips.
		dispatches = nil
		p.maxDispatch = 5
		summary, err = p.poll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want = [][]string{
			{repoA, "1", "101", "1"},
			{repoA, "2", "102", "1"},
		}
		if summary.Dispatched != 2 || !reflect.DeepEqual(dispatches, want) {
			t.Fatalf("expected repo-b skipped on workflow blob mismatch, got %+v %v", summary, dispatches)
		}
	})
}

func TestDeployedEndToEndWithFakeGCPAndGitHub(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)})

	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing metadata header", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ya29.fake"})
	}))
	defer metaSrv.Close()

	secretSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ya29.fake" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"payload": map[string]any{"data": base64.StdEncoding.EncodeToString(pemBytes)},
		})
	}))
	defer secretSrv.Close()

	var runRequests [][]string
	cloudRunSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/projects/example-project/locations/us-central1/jobs/factory-recording-publisher:run" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Overrides struct {
				ContainerOverrides []struct {
					Args []string `json:"args"`
				} `json:"containerOverrides"`
			} `json:"overrides"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		runRequests = append(runRequests, body.Overrides.ContainerOverrides[0].Args)
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "projects/example-project/locations/us-central1/operations/op-99"})
	}))
	defer cloudRunSrv.Close()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
	repoFull := "example-org/example-repo"
	wfPath := ".github/workflows/ci.yml"
	gh.repos[repoFull] = &fakeRepoState{
		pulls: []pullRequest{makePR(repoFull, 10, 10, 1001, 7, "open", testHeadSHA1, testMergeSHA)},
		runs: map[int64][]workflowRun{
			1234: {makeRun(repoFull, 10, 10, 1234, 98901, 2, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1001, 7)},
		},
		blobs: map[string]string{
			"main:" + wfPath:            testBlobSHA1,
			testMergeSHA + ":" + wfPath: testBlobSHA1,
		},
		comments: map[int64][]issueComment{
			7: {makeEvidenceComment(9001, 42, testHeadSHA1, 98901, 1, now, nil)},
		},
	}

	policyFile := filepath.Join(t.TempDir(), "targets.json")
	if err := os.WriteFile(policyFile, []byte(`{"example-org/example-repo":{"app_slug":"example-factory-publisher","workflow_id":1234,"artifact":"story-evidence-{attempt}","checkout":"head"}}`), 0600); err != nil {
		t.Fatal(err)
	}

	origMeta, origSecret, origGH, origRun := metadataBase, secretManagerBase, githubAPIBase, cloudRunBase
	metadataBase = metaSrv.URL
	secretManagerBase = secretSrv.URL
	githubAPIBase = gh.srv.URL
	cloudRunBase = cloudRunSrv.URL
	t.Cleanup(func() {
		metadataBase, secretManagerBase, githubAPIBase, cloudRunBase = origMeta, origSecret, origGH, origRun
	})

	var stdout, stderr bytes.Buffer
	code := run(nil, mapGetenv(testEnvMap()), &stdout, &stderr, func(s settings, log *slog.Logger) poller {
		p := deployed(s, log)
		p.policyPath = policyFile
		return p
	})
	if code != 0 {
		t.Fatalf("run exited %d: stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	want := [][]string{{repoFull, "7", "98901", "2"}}
	if !reflect.DeepEqual(runRequests, want) {
		t.Fatalf("runRequests=%v want=%v", runRequests, want)
	}
}

func TestRunErrorsAndEmptyPolicy(t *testing.T) {
	var stderr bytes.Buffer
	if code := run([]string{"bad-arg"}, mapGetenv(testEnvMap()), io.Discard, &stderr, deployed); code != 1 {
		t.Fatalf("expected usage failure exit 1, got %d", code)
	}

	missingPolicy := filepath.Join(t.TempDir(), "missing.json")
	if code := run(nil, mapGetenv(testEnvMap()), io.Discard, &stderr, func(s settings, log *slog.Logger) poller {
		p := deployed(s, log)
		p.policyPath = missingPolicy
		return p
	}); code != 1 {
		t.Fatalf("expected missing policy exit 1, got %d", code)
	}

	emptyPolicy := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyPolicy, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if code := run(nil, mapGetenv(testEnvMap()), &stdout, &stderr, func(s settings, log *slog.Logger) poller {
		p := deployed(s, log)
		p.policyPath = emptyPolicy
		return p
	}); code != 0 || !strings.Contains(stdout.String(), `"targets":0,"dispatched":0`) {
		t.Fatalf("empty policy run failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestObservationAndCommentMetadataEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// Gate version advancement on same run_id and run_attempt.
	c := makeEvidenceComment(9001, 42, testHeadSHA1, 500, 1, now, map[string][2]int64{"5678": {800, 1}})
	candSame := candidateObservation{headSHA: testHeadSHA1, runStartedAt: now, runID: 500, runAttempt: 1, gateVersions: map[string][2]int64{"5678": {800, 1}}}
	if ok, err := shouldDispatchComment([]issueComment{c}, 42, 9001, candSame, true); err != nil || ok {
		t.Fatalf("dispatched identical gate versions: ok=%v err=%v", ok, err)
	}
	candGateRerun := candidateObservation{headSHA: testHeadSHA1, runStartedAt: now, runID: 500, runAttempt: 1, gateVersions: map[string][2]int64{"5678": {800, 2}}}
	if ok, err := shouldDispatchComment([]issueComment{c}, 42, 9001, candGateRerun, true); err != nil || !ok {
		t.Fatalf("failed to dispatch when required gate attempt advanced: ok=%v err=%v", ok, err)
	}

	// Numeric run_id and new head SHA.
	numMeta := issueComment{Body: evidenceMarker + "\n<!-- story-evidence-meta:{\"pr_head_sha\":\"" + testHeadSHA1 + "\",\"run_id\":500,\"run_attempt\":1} -->"}
	numMeta.User.ID = 9001
	numMeta.User.Type = "Bot"
	if ok, err := shouldDispatchComment([]issueComment{numMeta}, 42, 9001, candidateObservation{headSHA: testHeadSHA2, runID: 501, runAttempt: 1}, true); err != nil || !ok {
		t.Fatalf("failed to dispatch on new head SHA: ok=%v err=%v", ok, err)
	}

	// Multiple or malformed App comments fail closed with an error.
	if ok, err := shouldDispatchComment([]issueComment{c, c}, 42, 9001, candGateRerun, true); err == nil || ok {
		t.Fatalf("expected error with duplicate App comments: ok=%v err=%v", ok, err)
	}
	malformed := c
	malformed.Body = evidenceMarker + "\n<!-- story-evidence-meta:not-json -->"
	if ok, err := shouldDispatchComment([]issueComment{malformed}, 42, 9001, candGateRerun, true); err == nil || ok {
		t.Fatalf("expected error with malformed metadata: ok=%v err=%v", ok, err)
	}

	// Mint failure and runJob failure propagate cleanly without leaking tokens.
	policyFile := filepath.Join(t.TempDir(), "targets.json")
	if err := os.WriteFile(policyFile, []byte(`{"example-org/repo-a":{"app_slug":"app","workflow_id":1,"artifact":"a","checkout":"head"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	p := poller{
		policyPath:  policyFile,
		maxDispatch: 1,
		mint: func(context.Context, string, string) (string, error) {
			return "", errors.New("secret-provider-diagnostic")
		},
	}
	if _, err := p.poll(context.Background()); err == nil || strings.Contains(err.Error(), "secret-provider-diagnostic") {
		t.Fatalf("mint error not redacted: %v", err)
	}

	// Unused slices import guard if needed in future expansions.
	_ = slices.Sort[[]string]
}

func TestGitHubClientErrorsAndRunSelectionEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// Verify older run is ignored when a newer failed run exists on same head SHA.
	olderOK := makeRun("example-org/repo", 1, 1, 10, 100, 1, "pull_request", "completed", "success", testHeadSHA1, ".github/workflows/ci.yml", now, 1, 1)
	newerFail := makeRun("example-org/repo", 1, 1, 10, 101, 1, "pull_request", "completed", "failure", testHeadSHA1, ".github/workflows/ci.yml", now.Add(time.Minute), 1, 1)
	pr := makePR("example-org/repo", 1, 1, 1, 1, "open", testHeadSHA1, testMergeSHA)
	if _, _, found := pickLatestRunForPR([]workflowRun{olderOK, newerFail}, 10, "example-org/repo", pr); !found {
		t.Fatal("expected latest run to be found")
	}
	best, _, _ := pickLatestRunForPR([]workflowRun{olderOK, newerFail}, 10, "example-org/repo", pr)
	if best.ID != 101 || best.Conclusion != "failure" {
		t.Fatalf("expected newer failed run 101, got %+v", best)
	}

	// Tie-break by run ID when CreatedAt is equal.
	sameTimeHigherID := makeRun("example-org/repo", 1, 1, 10, 102, 1, "pull_request", "completed", "success", testHeadSHA1, ".github/workflows/ci.yml", now, 1, 1)
	best, _, _ = pickLatestRunForPR([]workflowRun{olderOK, sameTimeHigherID}, 10, "example-org/repo", pr)
	if best.ID != 102 {
		t.Fatalf("expected tie-break run 102, got %d", best.ID)
	}

	// Older observation timestamp never advances.
	oldComment := makeEvidenceComment(9001, 42, testHeadSHA2, 999, 1, now.Add(time.Hour), nil)
	if ok, err := shouldDispatchComment([]issueComment{oldComment}, 42, 9001, candidateObservation{headSHA: testHeadSHA1, runStartedAt: now, runID: 1000, runAttempt: 1}, true); err != nil || ok {
		t.Fatalf("dispatched older observation: ok=%v err=%v", ok, err)
	}

	// GitHub HTTP error and identity mismatch handling.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apps/wrong-app":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 999, "slug": "wrong-app"})
		default:
			http.Error(w, "upstream error", http.StatusBadGateway)
		}
	}))
	defer errSrv.Close()
	c := newGHClient(errSrv.URL, errSrv.Client(), "tok")
	if _, err := c.verifyBotUserID(context.Background(), "wrong-app", 42); err == nil {
		t.Fatal("expected app ID mismatch error")
	}
	if _, err := c.openPullRequests(context.Background(), "example-org", "repo"); err == nil {
		t.Fatal("expected HTTP 502 error")
	}
	if _, err := c.workflowBlobSHA(context.Background(), "example-org", "repo", ".github/workflows/ci.yml", "main"); err == nil {
		t.Fatal("expected HTTP 502 error on blob")
	}
	if err := c.rest.GetJSON(context.Background(), c.token, "no-leading-slash", nil); err == nil {
		t.Fatal("expected invalid path error")
	}
	if err := c.rest.GetPages(context.Background(), c.token, "no-leading-slash", nil); err == nil {
		t.Fatal("expected invalid pages path error")
	}
	if _, err := c.workflowRuns(context.Background(), "example-org", "repo", 1, testHeadSHA1); err == nil {
		t.Fatal("expected HTTP 502 error on workflowRuns")
	}
	if _, err := c.issueComments(context.Background(), "example-org", "repo", 1); err == nil {
		t.Fatal("expected HTTP 502 error on issueComments")
	}
}

func TestAdditionalCoverageBranches(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	wfPath := ".github/workflows/ci.yml"

	// ghClient error decoding, truncated error body, bot verification errors, blob validation, pagination errors.
	badClient := newGHClient("https://api.github.com", &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/apps/ok-app":
			return jsonResp(http.StatusOK, `{"id":42,"slug":"ok-app"}`), nil
		case "/users/ok-app[bot]":
			return jsonResp(http.StatusOK, `{"id":0,"type":"User","login":"other"}`), nil
		case "/repos/example-org/repo/contents/" + wfPath:
			return jsonResp(http.StatusOK, `{"type":"dir","path":"`+wfPath+`","sha":"`+testBlobSHA1+`"}`), nil
		case "/repos/example-org/repo/pulls":
			switch r.URL.Query().Get("page") {
			case "bad-link":
				resp := jsonResp(http.StatusOK, `[]`)
				resp.Header.Set("Link", `<https://evil.example.com/next>; rel="next"`)
				return resp, nil
			case "bad-url":
				resp := jsonResp(http.StatusOK, `[]`)
				resp.Header.Set("Link", `<://bad>; rel="next"`)
				return resp, nil
			case "userinfo":
				resp := jsonResp(http.StatusOK, `[]`)
				resp.Header.Set("Link", `<https://user@api.github.com/repos/a/b>; rel="next"`)
				return resp, nil
			case "ok-1":
				resp := jsonResp(http.StatusOK, `[]`)
				resp.Header.Set("Link", `<https://api.github.com/repos/example-org/repo/pulls?page=ok-2>; rel="next"`)
				return resp, nil
			case "ok-2":
				return jsonResp(http.StatusOK, `[]`), nil
			}
			return jsonResp(http.StatusOK, `{not-json}`), nil
		case "/repos/example-org/repo/actions/workflows/1/runs":
			return jsonResp(http.StatusOK, `{not-json}`), nil
		case "/repos/example-org/repo/issues/1/comments":
			return jsonResp(http.StatusOK, `{not-json}`), nil
		case "/long-error":
			return jsonResp(http.StatusInternalServerError, strings.Repeat("x", 600)), nil
		case "/bad-json":
			return jsonResp(http.StatusOK, `{not-json`), nil
		default:
			return nil, errors.New("dial failed")
		}
	})}, "tok")

	if _, err := badClient.verifyBotUserID(context.Background(), "missing-app", 42); err == nil {
		t.Fatal("expected dial error on /apps")
	}
	if _, err := badClient.verifyBotUserID(context.Background(), "ok-app", 42); err == nil {
		t.Fatal("expected unexpected bot account error")
	}
	if _, err := badClient.workflowBlobSHA(context.Background(), "example-org", "repo", wfPath, "main"); err == nil {
		t.Fatal("expected non-file blob error")
	}
	if _, err := badClient.openPullRequests(context.Background(), "example-org", "repo"); err == nil {
		t.Fatal("expected decode error on pulls")
	}
	if _, err := badClient.workflowRuns(context.Background(), "example-org", "repo", 1, testHeadSHA1); err == nil {
		t.Fatal("expected decode error on runs")
	}
	if _, err := badClient.issueComments(context.Background(), "example-org", "repo", 1); err == nil {
		t.Fatal("expected decode error on comments")
	}
	if err := badClient.rest.GetJSON(context.Background(), badClient.token, "/long-error", &map[string]any{}); err == nil || len(err.Error()) > 560 {
		t.Fatalf("expected truncated error, got %v", err)
	}
	if err := badClient.rest.GetJSON(context.Background(), badClient.token, "/bad-json", &map[string]any{}); err == nil {
		t.Fatal("expected JSON decode error")
	}
	for _, page := range []string{"bad-link", "bad-url", "userinfo"} {
		if err := badClient.rest.GetPages(context.Background(), badClient.token, "/repos/example-org/repo/pulls?page="+page, func([]byte) error { return nil }); err == nil {
			t.Fatalf("expected error for %s", page)
		}
	}
	pages := 0
	if err := badClient.rest.GetPages(context.Background(), badClient.token, "/repos/example-org/repo/pulls?page=ok-1", func([]byte) error { pages++; return nil }); err != nil || pages != 2 {
		t.Fatalf("expected 2 valid pages, got pages=%d err=%v", pages, err)
	}

	// Verify runMatchesPR, verifyWorkflowPin, verifyRequiredWorkflows, observationAdvances, gateVersionsAdvance edge cases.
	pr := makePR("example-org/repo", 10, 10, 100, 1, "open", testHeadSHA1, testMergeSHA)
	baseRun := makeRun("example-org/repo", 10, 10, 11, 500, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 100, 1)

	wrongWF := baseRun
	wrongWF.WorkflowID = 99
	if _, ok := runMatchesPR(wrongWF, 11, "example-org/repo", pr); ok {
		t.Fatal("matched wrong workflow ID")
	}
	wrongRepo := baseRun
	wrongRepo.Repository.FullName = "example-org/other"
	if _, ok := runMatchesPR(wrongRepo, 11, "example-org/repo", pr); ok {
		t.Fatal("matched wrong repository full name")
	}
	wrongHeadRepo := baseRun
	wrongHeadRepo.HeadRepository.ID = 999
	if _, ok := runMatchesPR(wrongHeadRepo, 11, "example-org/repo", pr); ok {
		t.Fatal("matched wrong head repository ID")
	}
	dupPR := baseRun
	dupPR.PullRequests = append(dupPR.PullRequests, dupPR.PullRequests[0])
	if _, ok := runMatchesPR(dupPR, 11, "example-org/repo", pr); ok {
		t.Fatal("matched ambiguous duplicate pull_requests entries")
	}

	// verifyWorkflowPin failure modes.
	if ok, err := verifyWorkflowPin(context.Background(), badClient, "example-org", "repo", target{}, pr, "not-a-workflow.yml"); err != nil || ok {
		t.Fatalf("accepted invalid workflow path: ok=%v err=%v", ok, err)
	}
	prNoDefault := pr
	prNoDefault.Base.Repo.DefaultBranch = ""
	if ok, err := verifyWorkflowPin(context.Background(), badClient, "example-org", "repo", target{}, prNoDefault, wfPath); err != nil || ok {
		t.Fatalf("accepted empty default branch: ok=%v err=%v", ok, err)
	}
	if ok, err := verifyWorkflowPin(context.Background(), badClient, "example-org", "repo", target{}, pr, wfPath); err == nil || ok {
		t.Fatalf("expected error on failing blob fetch: ok=%v err=%v", ok, err)
	}

	// verifyRequiredWorkflows base SHA mismatch.
	gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
	gateRun := makeRun("example-org/repo", 10, 10, 5678, 800, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 100, 1)
	gateRun.PullRequests[0].Base.SHA = testHeadSHA2 // Mismatched base SHA!
	gh.repos["example-org/repo"] = &fakeRepoState{
		runs: map[int64][]workflowRun{5678: {gateRun}},
	}
	ghClient := newGHClient(gh.srv.URL, gh.srv.Client(), "tok")
	if _, _, ok, err := verifyRequiredWorkflows(context.Background(), ghClient, "example-org", "repo", "example-org/repo", []int64{5678}, pr, testBaseSHA); err != nil || ok {
		t.Fatalf("expected base SHA mismatch skip, got ok=%v err=%v", ok, err)
	}

	// parseCommentMeta, observationAdvances, gateVersionsAdvance edge cases.
	if _, ok := parseCommentMeta(evidenceMarker + evidenceMarker + `<!-- story-evidence-meta:{} -->`); ok {
		t.Fatal("accepted duplicate evidence marker")
	}
	if _, ok := parseCommentMeta(evidenceMarker + `<!-- story-evidence-meta:{"pr_head_sha":"` + testHeadSHA1 + `","run_id":"1","run_attempt":1,"run_started_at":"not-a-time"} -->`); ok {
		t.Fatal("accepted invalid timestamp")
	}
	if _, ok := parseCommentMeta(evidenceMarker + `<!-- story-evidence-meta:{"pr_head_sha":"` + testHeadSHA1 + `","run_id":"bad","run_attempt":1} -->`); ok {
		t.Fatal("accepted non-numeric run_id")
	}
	if observationAdvances(candidateObservation{headSHA: testHeadSHA1, runStartedAt: now, runID: 499, runAttempt: 1}, parsedMeta{prHeadSHA: testHeadSHA1, runStartedAt: now, runID: 500, runAttempt: 1}) {
		t.Fatal("dispatched lower runID")
	}
	if observationAdvances(candidateObservation{headSHA: testHeadSHA1, runStartedAt: now, runID: 500, runAttempt: 1}, parsedMeta{prHeadSHA: testHeadSHA1, runStartedAt: now, runID: 500, runAttempt: 2}) {
		t.Fatal("dispatched lower runAttempt")
	}
	if gateVersionsAdvance(map[string][2]int64{"1": {10, 1}}, map[string][2]int64{}) {
		t.Fatal("advanced with mismatched gate key count")
	}
	if gateVersionsAdvance(map[string][2]int64{"1": {9, 1}}, map[string][2]int64{"1": {10, 1}}) {
		t.Fatal("advanced with lower gate run ID")
	}
	if gateVersionsAdvance(map[string][2]int64{"2": {10, 1}}, map[string][2]int64{"1": {10, 1}}) {
		t.Fatal("advanced with missing gate key")
	}

	// poller error logging and invalid policy JSON path.
	invalidPolicy := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(invalidPolicy, []byte(`{`), 0600); err != nil {
		t.Fatal(err)
	}
	pBadPolicy := poller{policyPath: invalidPolicy, maxDispatch: 1}
	if _, err := pBadPolicy.poll(context.Background()); err == nil {
		t.Fatal("expected invalid policy JSON error")
	}

	// runJob error during maybeDispatchPR logs warning AND returns error so pass exits non-zero.
	validPolicy := filepath.Join(t.TempDir(), "ok.json")
	if err := os.WriteFile(validPolicy, []byte(`{"example-org/repo":{"app_slug":"example-factory-publisher","workflow_id":11,"artifact":"a","checkout":"head"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	gh.repos["example-org/repo"] = &fakeRepoState{
		pulls:    []pullRequest{pr},
		runs:     map[int64][]workflowRun{11: {baseRun}},
		blobs:    map[string]string{"main:" + wfPath: testBlobSHA1, testMergeSHA + ":" + wfPath: testBlobSHA1},
		comments: map[int64][]issueComment{},
	}
	var logBuf bytes.Buffer
	pRunErr := poller{
		policyPath:  validPolicy,
		apiBase:     gh.srv.URL,
		httpClient:  gh.srv.Client(),
		appID:       42,
		jobName:     "projects/example-project/locations/us-central1/jobs/factory-recording-publisher",
		maxDispatch: 5,
		now:         func() time.Time { return time.Unix(0, 0) },
		mint:        func(context.Context, string, string) (string, error) { return "tok", nil },
		runJob:      func(context.Context, string, []string) (string, error) { return "", errors.New("cloud run 503") },
		log:         slog.New(slog.NewJSONHandler(&logBuf, nil)),
	}
	summary, err := pRunErr.poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cloud run 503") || summary.Dispatched != 0 || !strings.Contains(logBuf.String(), "cloud run 503") {
		t.Fatalf("expected propagated error and logged warning on runJob failure, got summary=%+v err=%v log=%s", summary, err, logBuf.String())
	}
}

func TestReviewFindingsStaleFailureErrorsAndStarvation(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	wfPath := ".github/workflows/ci.yml"
	repo := "example-org/repo"

	// P1: Terminal failure on producer or required workflow dispatches when an earlier App comment exists,
	// so the publisher can mark the stale recording, and stays idempotent once that failure is recorded.
	t.Run("terminal failure marks earlier comment stale and stays idempotent", func(t *testing.T) {
		gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
		gh.repos[repo] = &fakeRepoState{
			pulls: []pullRequest{
				// PR 1: earlier verified comment for headSHA1, now headSHA2 producer failed -> DISPATCH.
				makePR(repo, 10, 10, 1001, 1, "open", testHeadSHA2, testMergeSHA),
				// PR 2: earlier verified comment for headSHA1 (attempt 1), required gate attempt 2 failed -> DISPATCH.
				makePR(repo, 10, 10, 1002, 2, "open", testHeadSHA1, testMergeSHA),
				// PR 3: already marked stale for headSHA2 failure -> SKIP.
				makePR(repo, 10, 10, 1003, 3, "open", testHeadSHA2, testMergeSHA),
			},
			runs: map[int64][]workflowRun{
				1234: {
					makeRun(repo, 10, 10, 1234, 7101, 1, "pull_request", "completed", "failure", testHeadSHA2, wfPath, now.Add(time.Minute), 1001, 1),
					makeRun(repo, 10, 10, 1234, 7102, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1002, 2),
					makeRun(repo, 10, 10, 1234, 7103, 1, "pull_request", "completed", "failure", testHeadSHA2, wfPath, now.Add(time.Minute), 1003, 3),
				},
				5678: {
					makeRun(repo, 10, 10, 5678, 8101, 1, "pull_request", "completed", "success", testHeadSHA2, wfPath, now.Add(time.Minute), 1001, 1),
					makeRun(repo, 10, 10, 5678, 8102, 2, "pull_request", "completed", "failure", testHeadSHA1, wfPath, now, 1002, 2),
					makeRun(repo, 10, 10, 5678, 8103, 1, "pull_request", "completed", "success", testHeadSHA2, wfPath, now.Add(time.Minute), 1003, 3),
				},
			},
			blobs: map[string]string{
				"main:" + wfPath:            testBlobSHA1,
				testMergeSHA + ":" + wfPath: testBlobSHA1,
			},
			comments: map[int64][]issueComment{
				1: {makeEvidenceComment(9001, 42, testHeadSHA1, 7001, 1, now, map[string][2]int64{"5678": {8001, 1}})},
				2: {makeEvidenceComment(9001, 42, testHeadSHA1, 7102, 1, now, map[string][2]int64{"5678": {8102, 1}})},
				3: {makeEvidenceComment(9001, 42, testHeadSHA2, 7103, 1, now.Add(time.Minute), map[string][2]int64{"5678": {8103, 1}})},
			},
		}

		policyFile := filepath.Join(t.TempDir(), "targets.json")
		if err := os.WriteFile(policyFile, []byte(`{"example-org/repo":{"app_slug":"example-factory-publisher","workflow_id":1234,"required_workflow_ids":[5678],"artifact":"a","checkout":"head"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		var dispatches [][]string
		p := poller{
			policyPath:  policyFile,
			apiBase:     gh.srv.URL,
			httpClient:  gh.srv.Client(),
			appID:       42,
			jobName:     "projects/example-project/locations/us-central1/jobs/factory-recording-publisher",
			maxDispatch: 10,
			now:         func() time.Time { return time.Unix(0, 0) },
			mint:        func(context.Context, string, string) (string, error) { return "tok", nil },
			runJob: func(_ context.Context, _ string, args []string) (string, error) {
				dispatches = append(dispatches, args)
				return "op-stale", nil
			},
		}
		summary, err := p.poll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := [][]string{
			{repo, "1", "7101", "1"},
			{repo, "2", "7102", "1"},
		}
		if summary.Dispatched != 2 || !reflect.DeepEqual(dispatches, want) {
			t.Fatalf("expected stale failure dispatches %v, got summary=%+v dispatches=%v", want, summary, dispatches)
		}
	})

	// P1 (Codex): Producer fails on a new head while a required workflow is missing or still in_progress;
	// an existing App comment is marked stale, whereas a fresh PR without a comment or a passing producer skips.
	t.Run("producer failure dispatches for stale comment even when required workflow is missing or running", func(t *testing.T) {
		gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
		gh.repos[repo] = &fakeRepoState{
			pulls: []pullRequest{
				// PR 1: prior comment on headSHA1, producer failed on headSHA2, required workflow 5678 missing -> DISPATCH.
				makePR(repo, 10, 10, 1001, 1, "open", testHeadSHA2, testMergeSHA),
				// PR 2: prior comment on headSHA1, producer failed on headSHA2, required workflow 5678 in_progress -> DISPATCH.
				makePR(repo, 10, 10, 1002, 2, "open", testHeadSHA2, testMergeSHA),
				// PR 3: NO prior comment, producer failed on headSHA2, required workflow 5678 missing -> SKIP.
				makePR(repo, 10, 10, 1003, 3, "open", testHeadSHA2, testMergeSHA),
				// PR 4: prior comment on headSHA1, producer SUCCEEDED on headSHA2, required workflow 5678 in_progress -> SKIP (wait for gate).
				makePR(repo, 10, 10, 1004, 4, "open", testHeadSHA2, testMergeSHA),
			},
			runs: map[int64][]workflowRun{
				1234: {
					makeRun(repo, 10, 10, 1234, 7201, 1, "pull_request", "completed", "failure", testHeadSHA2, wfPath, now.Add(time.Minute), 1001, 1),
					makeRun(repo, 10, 10, 1234, 7202, 1, "pull_request", "completed", "failure", testHeadSHA2, wfPath, now.Add(time.Minute), 1002, 2),
					makeRun(repo, 10, 10, 1234, 7203, 1, "pull_request", "completed", "failure", testHeadSHA2, wfPath, now.Add(time.Minute), 1003, 3),
					makeRun(repo, 10, 10, 1234, 7204, 1, "pull_request", "completed", "success", testHeadSHA2, wfPath, now.Add(time.Minute), 1004, 4),
				},
				5678: {
					makeRun(repo, 10, 10, 5678, 8202, 1, "pull_request", "in_progress", "", testHeadSHA2, wfPath, now.Add(time.Minute), 1002, 2),
					makeRun(repo, 10, 10, 5678, 8204, 1, "pull_request", "in_progress", "", testHeadSHA2, wfPath, now.Add(time.Minute), 1004, 4),
				},
			},
			blobs: map[string]string{
				"main:" + wfPath:            testBlobSHA1,
				testMergeSHA + ":" + wfPath: testBlobSHA1,
			},
			comments: map[int64][]issueComment{
				1: {makeEvidenceComment(9001, 42, testHeadSHA1, 7001, 1, now, map[string][2]int64{"5678": {8001, 1}})},
				2: {makeEvidenceComment(9001, 42, testHeadSHA1, 7002, 1, now, map[string][2]int64{"5678": {8002, 1}})},
				4: {makeEvidenceComment(9001, 42, testHeadSHA1, 7004, 1, now, map[string][2]int64{"5678": {8004, 1}})},
			},
		}

		policyFile := filepath.Join(t.TempDir(), "targets.json")
		if err := os.WriteFile(policyFile, []byte(`{"example-org/repo":{"app_slug":"example-factory-publisher","workflow_id":1234,"required_workflow_ids":[5678],"artifact":"a","checkout":"head"}}`), 0600); err != nil {
			t.Fatal(err)
		}
		var dispatches [][]string
		p := poller{
			policyPath:  policyFile,
			apiBase:     gh.srv.URL,
			httpClient:  gh.srv.Client(),
			appID:       42,
			jobName:     "projects/example-project/locations/us-central1/jobs/factory-recording-publisher",
			maxDispatch: 10,
			now:         func() time.Time { return time.Unix(0, 0) },
			mint:        func(context.Context, string, string) (string, error) { return "tok", nil },
			runJob: func(_ context.Context, _ string, args []string) (string, error) {
				dispatches = append(dispatches, args)
				return "op-stale-gate", nil
			},
		}
		summary, err := p.poll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := [][]string{
			{repo, "1", "7201", "1"},
			{repo, "2", "7202", "1"},
		}
		if summary.Dispatched != 2 || !reflect.DeepEqual(dispatches, want) {
			t.Fatalf("expected stale failure dispatches %v, got summary=%+v dispatches=%v", want, summary, dispatches)
		}
	})

	// P2: Active reservation ref skips without consuming budget, expired reservation retries,
	// and rotation across passes prevents an early failing PR from starving later PRs.
	t.Run("active reservation fence and cross-pass rotation prevent budget starvation", func(t *testing.T) {
		gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
		activeSHA := "5555555555555555555555555555555555555555"
		expiredSHA := "6666666666666666666666666666666666666666"
		gh.repos[repo] = &fakeRepoState{
			pulls: []pullRequest{
				makePR(repo, 10, 10, 1001, 1, "open", testHeadSHA1, testMergeSHA),
				makePR(repo, 10, 10, 1002, 2, "open", testHeadSHA1, testMergeSHA),
			},
			runs: map[int64][]workflowRun{
				1234: {
					makeRun(repo, 10, 10, 1234, 7001, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1001, 1),
					makeRun(repo, 10, 10, 1234, 7002, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1002, 2),
				},
			},
			blobs: map[string]string{
				"main:" + wfPath:            testBlobSHA1,
				testMergeSHA + ":" + wfPath: testBlobSHA1,
			},
			comments: map[int64][]issueComment{},
			refs: map[string]string{
				"heads/demo-evidence/pr-1": activeSHA,
			},
			commits: map[string]gitCommitInfo{
				activeSHA: {
					Message: "Factory recording publication\n\n{\"phase\":\"posting\"}",
					Committer: struct {
						Date time.Time `json:"date"`
					}{Date: now.Add(-5 * time.Minute)},
				},
				expiredSHA: {
					Message: "Factory recording publication\n\n{\"phase\":\"posting\"}",
					Committer: struct {
						Date time.Time `json:"date"`
					}{Date: now.Add(-80 * time.Minute)},
				},
			},
		}

		policyFile := filepath.Join(t.TempDir(), "targets.json")
		if err := os.WriteFile(policyFile, []byte(`{"example-org/repo":{"app_slug":"example-factory-publisher","workflow_id":1234,"artifact":"a","checkout":"head"}}`), 0600); err != nil {
			t.Fatal(err)
		}

		// With PR 1 actively posting within 75m and maxDispatch=1, PR 2 is dispatched instead of wasting budget on PR 1.
		var dispatches [][]string
		tickTime := now
		p := poller{
			policyPath:  policyFile,
			apiBase:     gh.srv.URL,
			httpClient:  gh.srv.Client(),
			appID:       42,
			jobName:     "projects/example-project/locations/us-central1/jobs/factory-recording-publisher",
			maxDispatch: 1,
			now:         func() time.Time { return tickTime },
			mint:        func(context.Context, string, string) (string, error) { return "tok", nil },
			runJob: func(_ context.Context, _ string, args []string) (string, error) {
				dispatches = append(dispatches, args)
				return "op-ok", nil
			},
		}
		summary, err := p.poll(context.Background())
		if err != nil || summary.Dispatched != 1 || !reflect.DeepEqual(dispatches, [][]string{{repo, "2", "7002", "1"}}) {
			t.Fatalf("expected PR 2 dispatched while PR 1 posting is active, got summary=%+v dispatches=%v err=%v", summary, dispatches, err)
		}

		// Without active reservation (e.g. PR 1's publisher keeps failing before reserving) and maxDispatch=1:
		// Even when polling interval (2 minutes = 120s) aligns with len(eligible)=2, seeded permutation
		// visits both PR 1 and PR 2 across consecutive interval-aligned passes without starvation.
		delete(gh.repos[repo].refs, "heads/demo-evidence/pr-1")
		seenPRs := map[string]bool{}
		for step := int64(1); step <= 12; step++ {
			dispatches = nil
			tickTime = time.Unix(step*120, 0)
			if _, err := p.poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(dispatches) != 1 {
				t.Fatalf("step %d: expected 1 dispatch, got %v", step, dispatches)
			}
			seenPRs[dispatches[0][1]] = true
		}
		if !seenPRs["1"] || !seenPRs["2"] {
			t.Fatalf("expected both PR 1 and PR 2 visited across 2-minute aligned passes, got %v", seenPRs)
		}

		// Expired posting reservation (>75m) is eligible for takeover dispatch.
		gh.repos[repo].refs["heads/demo-evidence/pr-1"] = expiredSHA
		dispatches = nil
		tickTime = now
		p.maxDispatch = 2
		if _, err := p.poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(dispatches) != 2 {
			t.Fatalf("expected expired reservation to allow dispatch, got %v", dispatches)
		}
	})

	// P2: Per-PR dispatch error does not abort remaining PRs AND still causes poll() + run() to return failure.
	t.Run("partial PR error continues remaining PRs and fails run exit code", func(t *testing.T) {
		gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
		gh.repos[repo] = &fakeRepoState{
			pulls: []pullRequest{
				makePR(repo, 10, 10, 1001, 1, "open", testHeadSHA1, testMergeSHA),
				makePR(repo, 10, 10, 1002, 2, "open", testHeadSHA1, testMergeSHA),
			},
			runs: map[int64][]workflowRun{
				1234: {
					makeRun(repo, 10, 10, 1234, 7001, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1001, 1),
					makeRun(repo, 10, 10, 1234, 7002, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1002, 2),
				},
			},
			blobs: map[string]string{
				"main:" + wfPath:            testBlobSHA1,
				testMergeSHA + ":" + wfPath: testBlobSHA1,
			},
			comments: map[int64][]issueComment{},
		}
		policyFile := filepath.Join(t.TempDir(), "targets.json")
		if err := os.WriteFile(policyFile, []byte(`{"example-org/repo":{"app_slug":"example-factory-publisher","workflow_id":1234,"artifact":"a","checkout":"head"}}`), 0600); err != nil {
			t.Fatal(err)
		}

		var succeeded [][]string
		var stdout, stderr bytes.Buffer
		code := run(nil, mapGetenv(testEnvMap()), &stdout, &stderr, func(_ settings, log *slog.Logger) poller {
			return poller{
				policyPath:  policyFile,
				apiBase:     gh.srv.URL,
				httpClient:  gh.srv.Client(),
				appID:       42,
				jobName:     "projects/example-project/locations/us-central1/jobs/factory-recording-publisher",
				maxDispatch: 1,
				now:         func() time.Time { return time.Unix(0, 0) },
				mint:        func(context.Context, string, string) (string, error) { return "tok", nil },
				runJob: func(_ context.Context, _ string, args []string) (string, error) {
					if args[1] == "1" {
						return "", errors.New("permission denied")
					}
					succeeded = append(succeeded, args)
					return "op-2", nil
				},
				log: log,
			}
		})
		if code != 1 || len(succeeded) != 1 || succeeded[0][1] != "2" || !strings.Contains(stderr.String(), "permission denied") {
			t.Fatalf("expected exit 1 with PR 2 still dispatched, code=%d succeeded=%v stderr=%s", code, succeeded, stderr.String())
		}
	})

	// P1/P2: Attempt 3 dispatches when created_at < prior comment run_started_at and run_started_at is decoded/skewed.
	t.Run("attempt 3 dispatches after attempt 2 comment despite earlier created_at", func(t *testing.T) {
		createdAt := time.Date(2026, 12, 1, 7, 35, 34, 0, time.UTC)
		attempt2CommentAt := time.Date(2026, 12, 1, 8, 10, 1, 0, time.UTC)
		attempt3RunStarted := time.Date(2026, 12, 1, 8, 14, 57, 0, time.UTC)

		gh := newFakeGitHubServer(t, 42, "example-factory-publisher", 9001)
		run3 := makeRun(repo, 10, 10, 1234, 46374905461, 3, "pull_request", "completed", "success", testHeadSHA1, wfPath, createdAt, 1001, 1)
		run3.RunStartedAt = attempt3RunStarted

		// Also verify PR 2 with same run_id=46374905462 and attempt=2 stays skipped even with 1s clock skew.
		run2Same := makeRun(repo, 10, 10, 1234, 46374905462, 2, "pull_request", "completed", "success", testHeadSHA1, wfPath, createdAt, 1002, 2)
		run2Same.RunStartedAt = attempt2CommentAt.Add(-time.Second)

		gh.repos[repo] = &fakeRepoState{
			pulls: []pullRequest{
				makePR(repo, 10, 10, 1001, 1, "open", testHeadSHA1, testMergeSHA),
				makePR(repo, 10, 10, 1002, 2, "open", testHeadSHA1, testMergeSHA),
			},
			runs: map[int64][]workflowRun{
				1234: {run3, run2Same},
			},
			blobs: map[string]string{
				"main:" + wfPath:            testBlobSHA1,
				testMergeSHA + ":" + wfPath: testBlobSHA1,
			},
			comments: map[int64][]issueComment{
				1: {makeEvidenceComment(9001, 42, testHeadSHA1, 46374905461, 2, attempt2CommentAt, nil)},
				2: {makeEvidenceComment(9001, 42, testHeadSHA1, 46374905462, 2, attempt2CommentAt, nil)},
			},
		}
		policyFile := filepath.Join(t.TempDir(), "targets.json")
		if err := os.WriteFile(policyFile, []byte(`{"example-org/repo":{"app_slug":"example-factory-publisher","workflow_id":1234,"artifact":"a-{attempt}","checkout":"head"}}`), 0600); err != nil {
			t.Fatal(err)
		}

		var dispatches [][]string
		p := poller{
			policyPath:  policyFile,
			apiBase:     gh.srv.URL,
			httpClient:  gh.srv.Client(),
			appID:       42,
			jobName:     "projects/example-project/locations/us-central1/jobs/factory-recording-publisher",
			maxDispatch: 10,
			now:         func() time.Time { return time.Unix(0, 0) },
			mint:        func(context.Context, string, string) (string, error) { return "tok", nil },
			runJob: func(_ context.Context, _ string, args []string) (string, error) {
				dispatches = append(dispatches, args)
				return "op-rerun3", nil
			},
		}
		summary, err := p.poll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := [][]string{{repo, "1", "46374905461", "3"}}
		if summary.Dispatched != 1 || !reflect.DeepEqual(dispatches, want) {
			t.Fatalf("expected attempt 3 dispatch %v, got summary=%+v dispatches=%v", want, summary, dispatches)
		}

		// Even when RunStartedAt is absent (falling back to earlier CreatedAt), same run_id attempt 3 must still advance.
		run3.RunStartedAt = time.Time{}
		gh.repos[repo].runs[1234][0] = run3
		dispatches = nil
		summary, err = p.poll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if summary.Dispatched != 1 || !reflect.DeepEqual(dispatches, want) {
			t.Fatalf("expected attempt 3 dispatch with CreatedAt fallback %v, got summary=%+v dispatches=%v", want, summary, dispatches)
		}
	})

	// P3: Identity checks fail closed when workflow_id, base repo ID, head repository ID, PR ID, or linked PR ID is zero.
	t.Run("zero identity fields fail closed", func(t *testing.T) {
		pr := makePR(repo, 10, 10, 1001, 1, "open", testHeadSHA1, testMergeSHA)
		noRepoID := pr
		noRepoID.Base.Repo.ID = 0
		if isEligiblePR(noRepoID, repo) {
			t.Fatal("accepted PR with zero base repo ID")
		}
		noPRID := pr
		noPRID.ID = 0
		if isEligiblePR(noPRID, repo) {
			t.Fatal("accepted PR with zero PR ID")
		}
		noFullName := pr
		noFullName.Base.Repo.FullName = ""
		if isEligiblePR(noFullName, repo) {
			t.Fatal("accepted PR with empty base repo full name")
		}

		baseRun := makeRun(repo, 10, 10, 1234, 7001, 1, "pull_request", "completed", "success", testHeadSHA1, wfPath, now, 1001, 1)
		zeroWF := baseRun
		zeroWF.WorkflowID = 0
		if _, ok := runMatchesPR(zeroWF, 1234, repo, pr); ok {
			t.Fatal("matched run with zero workflow_id")
		}
		zeroHeadRepo := baseRun
		zeroHeadRepo.HeadRepository.ID = 0
		if _, ok := runMatchesPR(zeroHeadRepo, 1234, repo, pr); ok {
			t.Fatal("matched run with zero head_repository.id")
		}
		zeroRepoName := baseRun
		zeroRepoName.Repository.FullName = ""
		if _, ok := runMatchesPR(zeroRepoName, 1234, repo, pr); ok {
			t.Fatal("matched run with empty repository.full_name")
		}
		zeroLinkID := baseRun
		zeroLinkID.PullRequests[0].ID = 0
		if _, ok := runMatchesPR(zeroLinkID, 1234, repo, pr); ok {
			t.Fatal("matched run with zero linked pull ID")
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
