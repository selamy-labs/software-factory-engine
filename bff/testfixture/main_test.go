package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/selamy-labs/software-factory-engine/bff"
	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestFixtureSetupFailsBeforeReadiness(t *testing.T) {
	// Arrange
	failure := errors.New("fixture setup failed")
	defer func() {
		// Assert
		if got := recover(); got != failure {
			t.Fatalf("panic=%v", got)
		}
	}()
	// Act
	fixtureValue("unusable", failure)
}

func TestFixtureSetupPreservesSuccessfulValue(t *testing.T) {
	// Arrange and Act
	got := fixtureValue("ready", nil)
	// Assert
	if got != "ready" {
		t.Fatalf("value=%q", got)
	}
}

func TestFixtureSourceCannotProduceLiveObservations(t *testing.T) {
	// Arrange and Act
	err := (unavailable{}).Get(context.Background(), "repos/fictional/project", nil)
	// Assert
	if err == nil {
		t.Fatal("synthetic fixture attempted live observations")
	}
}

const (
	validProjectIssuesRoute = "repos/fictional/project/issues?state=open&per_page=100&sort=updated&direction=desc"
	validProjectPullsRoute  = "repos/fictional/project/pulls?state=open&sort=updated&direction=desc&per_page=100"
	validSecondIssuesRoute  = "repos/fictional/second/issues?state=open&per_page=100&sort=updated&direction=desc"
	validProjectSearchRoute = "search/issues?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E%3D2026-12-06&per_page=100"
)

func readReceiptFileForTest(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := fs.ReadFile(os.DirFS(filepath.Dir(path)), filepath.Base(path))
	if err != nil {
		t.Fatalf("read receipt %s: %v", path, err)
	}
	return raw
}

func assertIssuesAndPullsRoutes(t *testing.T, ctx context.Context, api *syntheticBoardAPI) {
	t.Helper()
	var issues []struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		HTMLURL string `json:"html_url"`
	}
	if err := api.Get(ctx, validProjectIssuesRoute, &issues); err != nil {
		t.Fatalf("issues route failed: %v", err)
	}
	if len(issues) != 2 || issues[0].Number != 101 || issues[0].HTMLURL != "https://github.com/fictional/project/issues/101" {
		t.Fatalf("unexpected issues payload: %+v", issues)
	}
	api.pass.Add(1)
	var pulls []struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		State  string `json:"state"`
	}
	if err := api.Get(ctx, validProjectPullsRoute, &pulls); err != nil {
		t.Fatalf("pulls route failed: %v", err)
	}
	if len(pulls) != 1 || pulls[0].Number != 204 || pulls[0].State != "open" || !strings.Contains(pulls[0].Title, "recovered refresh pass 1") {
		t.Fatalf("unexpected pulls payload: %+v", pulls)
	}
}

func TestSyntheticBoardAPISimulatesGitHubRoutesAndFailsUnexpectedRoutes(t *testing.T) {
	ctx := context.Background()
	api := &syntheticBoardAPI{failRepo: "fictional/second"}
	assertIssuesAndPullsRoutes(t, ctx, api)

	var search struct {
		TotalCount int `json:"total_count"`
	}
	if err := api.Get(ctx, validProjectSearchRoute, &search); err != nil || search.TotalCount != 0 {
		t.Fatalf("search route got %+v err=%v", search, err)
	}

	validGraphQL := "graphql?query=" + url.QueryEscape(`query {repository(owner:"fictional",name:"project"){p204:pullRequest(number:204){closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}} pageInfo{hasNextPage}}}}}`)
	var gql map[string]any
	if err := api.Get(ctx, validGraphQL, &gql); err != nil || gql["data"] == nil {
		t.Fatalf("graphql route got %+v err=%v", gql, err)
	}

	var issues []map[string]any
	if err := api.Get(ctx, validSecondIssuesRoute, &issues); err == nil || !strings.Contains(err.Error(), "synthetic source unavailable") {
		t.Fatalf("expected failRepo error, got %v", err)
	}
	if err := api.Get(ctx, "repos/fictional/project/commits/main", &gql); err == nil || !strings.Contains(err.Error(), "unexpected synthetic board route") {
		t.Fatalf("expected unexpected route error, got %v", err)
	}
}

func assertProviderDelayAndCancellation(t *testing.T) {
	t.Helper()
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	var issues []map[string]any
	if err := (&syntheticBoardAPI{}).Get(canceledCtx, validProjectIssuesRoute, &issues); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on pre-canceled call, got %v", err)
	}
	delayedAPI := &syntheticBoardAPI{delay: 20 * time.Millisecond}
	start := time.Now()
	if err := delayedAPI.Get(context.Background(), validProjectIssuesRoute, &issues); err != nil {
		t.Fatalf("delayed Get failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Fatalf("expected simulated provider delay >= 15ms, got %s", elapsed)
	}
	slowAPI := &syntheticBoardAPI{delay: 500 * time.Millisecond}
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelShort()
	if err := slowAPI.Get(shortCtx, validProjectIssuesRoute, &issues); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded during provider delay, got %v", err)
	}
}

type quotaCase struct {
	name        string
	quota       int64
	reset       time.Duration
	wantInitial string
	step        time.Duration
	wantMid     string
	recoverStep time.Duration
}

func runQuotaResetCase(t *testing.T, tc quotaCase) {
	t.Helper()
	var issues []map[string]any
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	quotaAPI := &syntheticBoardAPI{
		rateLimitAfter: tc.quota,
		rateLimitReset: tc.reset,
		now:            func() time.Time { return now },
	}
	for i := int64(0); i < tc.quota; i++ {
		if err := quotaAPI.Get(context.Background(), validProjectIssuesRoute, &issues); err != nil {
			t.Fatalf("call %d within quota failed: %v", i+1, err)
		}
	}
	err := quotaAPI.Get(context.Background(), validProjectPullsRoute, &issues)
	if !errors.Is(err, errGitHubRateLimited) || !strings.Contains(err.Error(), tc.wantInitial) {
		t.Fatalf("expected quota rate limit error (%s), got %v", tc.wantInitial, err)
	}
	now = now.Add(tc.step)
	err = quotaAPI.Get(context.Background(), validProjectPullsRoute, &issues)
	if !errors.Is(err, errGitHubRateLimited) || !strings.Contains(err.Error(), tc.wantMid) {
		t.Fatalf("expected remaining %s before window reset, got %v", tc.wantMid, err)
	}
	now = now.Add(tc.recoverStep)
	if err := quotaAPI.Get(context.Background(), validProjectPullsRoute, &issues); err != nil {
		t.Fatalf("expected quota reset after retry window, got %v", err)
	}
}

func TestSyntheticBoardAPISimulatesDelaysCancellationAndRateLimiting(t *testing.T) {
	assertProviderDelayAndCancellation(t)

	var issues []map[string]any
	repoLimited := &syntheticBoardAPI{rateLimitRepo: "fictional/second"}
	err := repoLimited.Get(context.Background(), validSecondIssuesRoute, &issues)
	if !errors.Is(err, errGitHubRateLimited) || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("expected HTTP 429 rate-limit error for fictional/second, got %v", err)
	}
	if err := repoLimited.Get(context.Background(), validProjectIssuesRoute, &issues); err != nil {
		t.Fatalf("expected unaffected repo to succeed, got %v", err)
	}

	for _, tc := range []quotaCase{
		{
			name:        "default zero reset window uses 30s retry window",
			quota:       2,
			wantInitial: "retry_after=30s",
			step:        10 * time.Second,
			wantMid:     "retry_after=20s",
			recoverStep: 20 * time.Second,
		},
		{
			name:        "explicit reset window overrides default",
			quota:       1,
			reset:       5 * time.Second,
			wantInitial: "retry_after=5s",
			step:        2 * time.Second,
			wantMid:     "retry_after=3s",
			recoverStep: 3 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runQuotaResetCase(t, tc)
		})
	}
}

func TestGRPCBackendEnforcesOperatorAuthAndServesView(t *testing.T) {
	// Arrange
	ctx := context.Background()
	service, token, cleanup, err := openFixtureService(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	conn, stopGRPC, err := startGRPCBackend(service)
	if err != nil {
		t.Fatal(err)
	}
	defer stopGRPC()
	client := factoryv1.NewBoardServiceClient(conn)

	// Act
	_, unauthErr := client.InspectBoard(ctx, &factoryv1.InspectBoardRequest{})
	badCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer invalid-token")
	_, badErr := client.InspectBoard(badCtx, &factoryv1.InspectBoardRequest{})
	goodCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	resp, okErr := client.InspectBoard(goodCtx, &factoryv1.InspectBoardRequest{})
	resp2, okErr2 := client.InspectBoard(goodCtx, &factoryv1.InspectBoardRequest{})

	// Assert
	if status.Code(unauthErr) != codes.Unauthenticated || status.Code(badErr) != codes.Unauthenticated {
		t.Fatalf("unauth=%v bad=%v", unauthErr, badErr)
	}
	if okErr != nil || okErr2 != nil || !strings.HasPrefix(resp.GetView().GetMode(), "PAUSED") || len(resp.GetView().GetColumns()) != 4 {
		t.Fatalf("resp=%v err=%v err2=%v", resp, okErr, okErr2)
	}
	if !proto.Equal(resp, resp2) {
		t.Fatalf("expected deterministic pinned view across calls: %v vs %v", resp, resp2)
	}
}

func TestFilmSceneProfilesServeAllColumnsAndModes(t *testing.T) {
	// Arrange
	ctx := context.Background()
	cases := []struct {
		scene      string
		wantMode   string
		wantStatus string
	}{
		{"film-populated", "PAUSED", "worker-1: running"},
		{"film-released", "RELEASED", "Merged into main"},
		{"film-stale", "PAUSED", "worker-1 (stale heartbeat)"},
	}
	for _, tc := range cases {
		t.Run(tc.scene, func(t *testing.T) {
			service, token, cleanup, err := openFixtureService(ctx, tc.scene)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			conn, stopGRPC, err := startGRPCBackend(service)
			if err != nil {
				t.Fatal(err)
			}
			defer stopGRPC()
			goodCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
			resp, err := factoryv1.NewBoardServiceClient(conn).InspectBoard(goodCtx, &factoryv1.InspectBoardRequest{})
			if err != nil || !strings.Contains(resp.GetView().GetMode(), tc.wantMode) {
				t.Fatalf("mode=%q err=%v", resp.GetView().GetMode(), err)
			}
			var found bool
			for _, col := range resp.GetView().GetColumns() {
				if len(col.GetCards()) != 1 {
					t.Fatalf("column %q cards=%d want 1", col.GetTitle(), len(col.GetCards()))
				}
				c := col.GetCards()[0]
				if strings.Contains(c.GetStatus(), tc.wantStatus) || strings.Contains(c.GetWorkerStatus(), tc.wantStatus) {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected status matching %q in %v", tc.wantStatus, resp.GetView())
			}
		})
	}
	if _, _, _, err := openFixtureService(ctx, "unknown"); err == nil {
		t.Fatal("expected error for unknown scene")
	}
}

func TestMultiRepoSceneProjectsDistinctReposAndCheckIndicators(t *testing.T) {
	ctx := context.Background()
	service, token, cleanup, err := openFixtureService(ctx, "film-multi-repo")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	conn, stopGRPC, err := startGRPCBackend(service)
	if err != nil {
		t.Fatal(err)
	}
	defer stopGRPC()
	goodCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	resp, err := factoryv1.NewBoardServiceClient(conn).InspectBoard(goodCtx, &factoryv1.InspectBoardRequest{})
	if err != nil {
		t.Fatal(err)
	}
	sources := resp.GetView().GetSources()
	if len(sources) < 2 || sources[0].GetRepository() != "fictional/project" || sources[1].GetRepository() != "fictional/second" {
		t.Fatalf("unexpected sources: %v", sources)
	}
	var sawStaleWorker, sawChecksPending bool
	for _, col := range resp.GetView().GetColumns() {
		for _, c := range col.GetCards() {
			sawStaleWorker = sawStaleWorker || strings.Contains(c.GetWorkerStatus(), "worker-2 (stale heartbeat)")
			sawChecksPending = sawChecksPending || strings.Contains(c.GetStatus(), "merge/check evidence not established")
		}
	}
	if !sawStaleWorker || !sawChecksPending {
		t.Fatalf("stale=%v checks=%v in %v", sawStaleWorker, sawChecksPending, resp.GetView())
	}
}

func TestGRPCBackendRejectsNilServiceAndRunCancellation(t *testing.T) {
	// Arrange
	if _, _, err := startGRPCBackend(nil); err == nil {
		t.Fatal("nil service accepted by gRPC backend")
	}
	if _, err := (&boardGRPCServer{}).InspectBoard(context.Background(), &factoryv1.InspectBoardRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("nil service InspectBoard err=%v", err)
	}
	assets := t.TempDir()
	if err := os.WriteFile(filepath.Join(assets, "index.html"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var readiness, stderr bytes.Buffer

	// Act
	badCases := []struct {
		name string
		args []string
		want int
	}{
		{"unknown", []string{"--unknown"}, 2},
		{"bad-scene", []string{"--assets", assets, "--scene", "unknown"}, 1},
		{"bad-listen", []string{"--assets", assets, "--listen", "0.0.0.0:9090"}, 1},
		{"bad-outage", []string{"--assets", assets, "--outage-call", "-1"}, 1},
		{"bad-delay", []string{"--assets", assets, "--github-delay", "-1s"}, 1},
		{"bad-rate", []string{"--assets", assets, "--github-rate-limit-after", "-1"}, 1},
		{"bad-reset", []string{"--assets", assets, "--github-rate-limit-reset", "-1s"}, 1},
	}
	for _, tc := range badCases {
		if got := realMain(ctx, tc.args, &readiness, &stderr); got != tc.want {
			t.Fatalf("%s=%d want %d stderr=%q", tc.name, got, tc.want, stderr.String())
		}
	}
	okCode := realMain(ctx, []string{"--assets", assets, "--listen", "127.0.0.1:0"}, &readiness, &stderr)

	// Assert
	if okCode != 0 {
		t.Fatalf("okCode=%d stderr=%q", okCode, stderr.String())
	}
	var announced map[string]string
	if decodeErr := json.Unmarshal(readiness.Bytes(), &announced); decodeErr != nil || !strings.HasPrefix(announced["origin"], "http://127.0.0.1:") || len(announced["token"]) != 64 {
		t.Fatalf("readiness=%q decode=%v", readiness.String(), decodeErr)
	}
}

func assertBlockedPersistentStore(t *testing.T, relative string) {
	t.Helper()
	root := t.TempDir()
	blocker := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(blocker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	var readiness, stderr bytes.Buffer
	code := realMain(context.Background(), []string{"--state-dir", filepath.Join(root, "fixture")}, &readiness, &stderr)
	if code != 1 || readiness.Len() != 0 || !strings.Contains(stderr.String(), blocker) {
		t.Fatalf("blocked state returned %d, readiness=%q, stderr=%q", code, readiness.String(), stderr.String())
	}
}

func TestFixtureReportsUnusablePersistentStoreBeforeReadiness(t *testing.T) {
	for _, relative := range []string{"fixture", "fixture/store"} {
		t.Run(relative, func(t *testing.T) {
			assertBlockedPersistentStore(t, relative)
		})
	}
}

func TestFixtureKeepsReadinessQuietWhenAddressIsAlreadyInUse(t *testing.T) {
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	var readiness, stderr bytes.Buffer
	code := realMain(context.Background(), []string{"--listen", occupied.Addr().String()}, &readiness, &stderr)
	if code != 1 || readiness.Len() != 0 || !strings.Contains(stderr.String(), occupied.Addr().String()) {
		t.Fatalf("occupied address returned %d, readiness=%q, stderr=%q", code, readiness.String(), stderr.String())
	}
}

func TestHostedScenesWireReceiptsOutageAndRestartPersistence(t *testing.T) {
	// Arrange
	ctx := context.Background()
	for _, tc := range []struct {
		scene       string
		wantMode    string
		wantSource  string
		wantMissing bool
	}{
		{"hosted-cross-repo", "PAUSED", "unavailable — no observation", false},
		{"hosted-safe-links", "PAUSED", "fictional/project: observed", false},
		{"film-single-source-failure", "PAUSED", "fictional/second: stale — refresh unavailable or incomplete", false},
		{"film-rate-limited", "PAUSED", "fictional/second: stale — refresh unavailable or incomplete", false},
		{"film-control-missing", "PAUSED — control unavailable", "fictional/project: observed", true},
		{"film-control-malformed", "PAUSED — control unavailable", "fictional/project: observed", false},
	} {
		t.Run(tc.scene, func(t *testing.T) {
			receiptFile := filepath.Join(t.TempDir(), "receipts.jsonl")
			opts := fixtureOptions{scene: tc.scene, receiptLog: receiptFile}
			service, token, cleanup, err := openFixtureServiceWithOptions(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			conn, stopGRPC, err := startGRPCBackendWithOptions(service, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer stopGRPC()

			reqCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token, "x-request-id", "req-"+tc.scene)
			resp, err := factoryv1.NewBoardServiceClient(conn).InspectBoard(reqCtx, &factoryv1.InspectBoardRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(resp.GetView().GetMode(), tc.wantMode) {
				t.Fatalf("mode=%q want=%q", resp.GetView().GetMode(), tc.wantMode)
			}
			var matchedSource bool
			for _, src := range resp.GetView().GetSources() {
				if strings.Contains(src.GetStatus(), tc.wantSource) || strings.Contains(src.GetRepository()+": "+src.GetStatus(), tc.wantSource) {
					matchedSource = true
				}
			}
			if !matchedSource {
				t.Fatalf("sources=%v missing %q", resp.GetView().GetSources(), tc.wantSource)
			}
			rawReceipts, readErr := os.ReadFile(receiptFile)
			if readErr != nil || !strings.Contains(string(rawReceipts), "req-"+tc.scene) {
				t.Fatalf("receipts=%q readErr=%v", string(rawReceipts), readErr)
			}
		})
	}

	// Persistent --state-dir survives restart with rotated core.token and preserved PAUSED control.
	stateDir := t.TempDir()
	receiptFile := filepath.Join(t.TempDir(), "restart.jsonl")
	opts1 := fixtureOptions{scene: "film-populated", stateDir: stateDir, receiptLog: receiptFile, outageCall: 2}
	s1, tok1, c1, err := openFixtureServiceWithOptions(ctx, opts1)
	if err != nil {
		t.Fatal(err)
	}
	conn1, stop1, err := startGRPCBackendWithOptions(s1, opts1)
	if err != nil {
		c1()
		t.Fatal(err)
	}
	client1 := factoryv1.NewBoardServiceClient(conn1)
	gCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok1, "x-request-id", "bff-1")
	if _, err := client1.InspectBoard(gCtx, &factoryv1.InspectBoardRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, outageErr := client1.InspectBoard(gCtx, &factoryv1.InspectBoardRequest{}); status.Code(outageErr) != codes.Unavailable {
		t.Fatalf("expected injected outage call 2, got %v", outageErr)
	}
	if _, err := client1.InspectBoard(gCtx, &factoryv1.InspectBoardRequest{}); err != nil {
		t.Fatalf("expected call 3 recovery, got %v", err)
	}
	stop1()
	c1()

	opts2 := fixtureOptions{scene: "film-released", stateDir: stateDir, receiptLog: receiptFile}
	s2, tok2, c2, err := openFixtureServiceWithOptions(ctx, opts2)
	if err != nil {
		t.Fatal(err)
	}
	defer c2()
	if tok2 == tok1 {
		t.Fatal("expected rotated core.token after restart")
	}
	conn2, stop2, err := startGRPCBackendWithOptions(s2, opts2)
	if err != nil {
		t.Fatal(err)
	}
	defer stop2()
	r2, err := factoryv1.NewBoardServiceClient(conn2).InspectBoard(
		metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok2, "x-request-id", "bff-restart"),
		&factoryv1.InspectBoardRequest{},
	)
	if err != nil || r2.GetView().GetMode() != "PAUSED" {
		t.Fatalf("restarted mode=%q err=%v (expected persisted PAUSED)", r2.GetView().GetMode(), err)
	}
}

func inspectSceneWithReceipt(t *testing.T, ctx context.Context, stateDir, scene, reqID string) (*factoryv1.InspectBoardResponse, wireReceipt) {
	t.Helper()
	receiptFile := filepath.Join(t.TempDir(), scene+".jsonl")
	s, tok, cleanup, _, api, err := openFixtureSession(ctx, fixtureOptions{scene: scene, stateDir: stateDir, receiptLog: receiptFile})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	conn, stop, err := startGRPCBackendWithServer(s, &boardGRPCServer{service: s, api: api, receiptLog: receiptFile})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	resp, err := factoryv1.NewBoardServiceClient(conn).InspectBoard(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok, "x-request-id", reqID), &factoryv1.InspectBoardRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var rec wireReceipt
	raw := readReceiptFileForTest(t, receiptFile)
	if err := json.Unmarshal(bytes.TrimSpace(raw), &rec); err != nil {
		t.Fatalf("%s receipt unmarshal err=%v raw=%q", scene, err, string(raw))
	}
	return resp, rec
}

func assertHealthyControlReceipt(t *testing.T, r1 *factoryv1.InspectBoardResponse, healthyRec wireReceipt) {
	t.Helper()
	sources := r1.GetView().GetSources()
	if len(sources) != 2 || !strings.Contains(sources[0].GetStatus(), "fictional/project: observed") || !strings.Contains(sources[1].GetStatus(), "fictional/second: observed") {
		t.Fatalf("healthy sources=%v", sources)
	}
	if healthyRec.RequestID != "req-healthy" || len(healthyRec.FakeCalls) == 0 {
		t.Fatalf("healthy receipt=%+v", healthyRec)
	}
	for _, call := range healthyRec.FakeCalls {
		if call.Outcome != "ok" {
			t.Fatalf("expected all healthy fake calls ok, got %+v", call)
		}
	}
}

func checkSingleSourceCard(t *testing.T, card *factoryv1.BoardCard) (healthyRefreshed, secondStale bool) {
	t.Helper()
	if strings.HasPrefix(card.GetKey(), "fictional/project/") {
		if strings.HasPrefix(card.GetStatus(), "STALE") {
			t.Fatalf("healthy card unexpectedly stale: %+v", card)
		}
		return strings.Contains(card.GetTitle(), "(recovered refresh pass 1)"), false
	}
	return false, strings.HasPrefix(card.GetKey(), "fictional/second/") && strings.HasPrefix(card.GetStatus(), "STALE — ")
}

func assertSingleSourceFailureCards(t *testing.T, view *factoryv1.BoardView) {
	t.Helper()
	var sawHealthyRefreshed, sawSecondStale bool
	for _, col := range view.GetColumns() {
		for _, card := range col.GetCards() {
			refreshed, stale := checkSingleSourceCard(t, card)
			sawHealthyRefreshed = sawHealthyRefreshed || refreshed
			sawSecondStale = sawSecondStale || stale
		}
	}
	if !sawHealthyRefreshed || !sawSecondStale {
		t.Fatalf("healthyRefreshed=%v secondStale=%v view=%v", sawHealthyRefreshed, sawSecondStale, view)
	}
}

func assertSingleSourceFailureFakeCalls(t *testing.T, calls []fakeSourceCall) {
	t.Helper()
	var sawProjectOK, sawSecondFail bool
	for _, call := range calls {
		sawProjectOK = sawProjectOK || (call.Repository == "fictional/project" && call.Outcome == "ok")
		sawSecondFail = sawSecondFail || (call.Repository == "fictional/second" && call.Outcome == "failed" && call.Error == "synthetic source unavailable")
	}
	if !sawProjectOK || !sawSecondFail {
		t.Fatalf("expected correlated fake calls projectOK=%v secondFail=%v in %+v", sawProjectOK, sawSecondFail, calls)
	}
}

func TestSingleSourceFailurePositiveControlAndFakeReceipts(t *testing.T) {
	ctx, stateDir := context.Background(), t.TempDir()
	r1, healthyRec := inspectSceneWithReceipt(t, ctx, stateDir, "film-multi-repo-healthy", "req-healthy")
	assertHealthyControlReceipt(t, r1, healthyRec)

	r2, failRec := inspectSceneWithReceipt(t, ctx, stateDir, "film-single-source-failure", "req-failure")
	sources := r2.GetView().GetSources()
	if len(sources) != 2 || !strings.Contains(sources[0].GetStatus(), "fictional/project: observed") || sources[1].GetStatus() != "fictional/second: stale — refresh unavailable or incomplete" {
		t.Fatalf("failure sources=%v", sources)
	}
	assertSingleSourceFailureCards(t, r2.GetView())
	assertSingleSourceFailureFakeCalls(t, failRec.FakeCalls)
}

func assertFailClosedRoutes(t *testing.T, api *syntheticBoardAPI, routes []string) {
	t.Helper()
	var out any
	for _, route := range routes {
		if err := api.Get(context.Background(), route, &out); err == nil || !strings.Contains(err.Error(), "unexpected synthetic board route:") {
			t.Fatalf("expected fail-closed error for unsupported route %q, got %v", route, err)
		}
	}
}

func assertAllCallsErrored(t *testing.T, calls []fakeSourceCall, want int) {
	t.Helper()
	if len(calls) != want {
		t.Fatalf("calls=%d want %d: %+v", len(calls), want, calls)
	}
	for _, call := range calls {
		if call.Outcome != "error" {
			t.Fatalf("unexpected non-error call: %+v", call)
		}
	}
}

func TestSyntheticBoardAPIRoutesAndErrors(t *testing.T) {
	api := &syntheticBoardAPI{}
	var out any
	badRoutes := []string{
		"repos/fictional/project/unknown",
		"repos/fictional/second/unknown",
		"repos/other/unknown/issues?state=open",
		"repos/fictional/project2/issues?state=open",
		"search/issues?q=repo%3Aother%2Funknown+is%3Apr&per_page=100",
		"search/issues?q=repo%3Afictional%2Fproject+is%3Aissue&per_page=100",
		"search/issues?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E%3D2026-12-06+label%3Abug&per_page=100",
		"search/issues?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E2026-12-06&per_page=100",
		"search/issues?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E%3D2026-02-30&per_page=100",
		"search/issues?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E%3D2026-12-06&per_page=50",
		"search/issues?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E%3D2026-12-06",
		"search/issues?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E%3D2026-12-06&per_page=100&sort=updated",
		"search/issues/extra?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E%3D2026-12-06&per_page=100",
		"search/issues?foo=repo%3Afictional%2Fproject+&per_page=100",
		"search/issues?q=repo%3Afictional%2Fproject+%ZZ&per_page=100",
		"search/issues?q=repo%3Afictional%2Fsecond+is%3Apr&per_page=100",
		"repos/fictional/project/issues?state=open&extra=1",
		"repos/fictional/project/pulls?state=open&extra=1",
		"graphql?query=query+%7Brepository%28owner%3A%22other%22%2Cname%3A%22project%22%29%7B%7D%7D",
		"graphql?query=query+%7Brepository%28owner%3A%22fictional%22%2Cname%3A%22project%22%29%7B%7D%7D",
		"graphql?query=query+%7Brepository%28owner%3A%22fictional%22%2Cname%3A%22project%22%29%7Bp204%7D%7D&extra=1",
		"graphql?query=%ZZowner%3A%22fictional%22%2Cname%3A%22project%22",
		"graphql?query=" + url.QueryEscape(`query {repository(owner:"fictional",name:"project"){p204:pullRequest(number:204){title}}}`),
		"graphql?query=" + url.QueryEscape(`query {repository(owner:"fictional",name:"project"){p204:pullRequest(number:204){closingIssuesReferences(first:100){nodes{number title repository{nameWithOwner}} pageInfo{hasNextPage}}}}}`),
		"graphql?query=" + url.QueryEscape(`query {repository(owner:"fictional",name:"project"){p999:pullRequest(number:999){closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}} pageInfo{hasNextPage}}}}}`),
		"graphql?query=" + url.QueryEscape(`mutation {repository(owner:"fictional",name:"project"){p204:pullRequest(number:204){closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}} pageInfo{hasNextPage}}}}}`),
	}
	assertFailClosedRoutes(t, api, badRoutes)
	var badTarget int
	if err := api.Get(context.Background(), validProjectIssuesRoute, &badTarget); err == nil {
		t.Fatal("expected unmarshal error into int")
	}
	assertAllCallsErrored(t, api.snapshotCalls(), len(badRoutes)+1)

	validGraphQL := "graphql?query=" + url.QueryEscape(`query {repository(owner:"fictional",name:"project"){p204:pullRequest(number:204){closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}} pageInfo{hasNextPage}}}}}`)
	if err := api.Get(context.Background(), validProjectSearchRoute, &out); err != nil {
		t.Fatalf("expected valid merged PR search to succeed, got %v", err)
	}
	if err := api.Get(context.Background(), validGraphQL, &out); err != nil {
		t.Fatalf("expected valid GraphQL query to succeed, got %v", err)
	}
	failAPI := &syntheticBoardAPI{failRepo: "fictional/second"}
	assertFailClosedRoutes(t, failAPI, []string{
		"search/issues?q=repo%3Afictional%2Fsecond+is%3Aissue&per_page=100",
		"graphql?query=" + url.QueryEscape(`query {repository(owner:"fictional",name:"second"){p301:pullRequest(number:301){title}}}`),
	})
	assertAllCallsErrored(t, failAPI.snapshotCalls(), 2)
}

type controlConnectCase struct {
	scene, wantControl, wantMode string
	wantAbsent, wantCorrupt      bool
}

func assertControlStoreState(t *testing.T, ctx context.Context, state store.Store, tc controlConnectCase) {
	t.Helper()
	rawControl, _, stateErr := state.Get(ctx, core.OperatingControlName)
	if tc.wantAbsent {
		if !errors.Is(stateErr, store.ErrNotFound) {
			t.Fatalf("expected absent control, got data=%v err=%v", rawControl, stateErr)
		}
		return
	}
	if stateErr != nil {
		t.Fatalf("unexpected control read err=%v", stateErr)
	}
	if tc.wantCorrupt && !bytes.Equal(rawControl, []byte{0xff}) {
		t.Fatalf("expected corrupt control byte, got %v", rawControl)
	}
}

func postBoardInspect(t *testing.T, srv *httptest.Server, auth string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/selamy.factory.v1.BoardService/InspectBoard", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, doErr := srv.Client().Do(req)
	if doErr != nil {
		t.Fatal(doErr)
	}
	return resp
}

func assertWireReceiptMatchesControlCase(t *testing.T, receiptFile, reqID string, tc controlConnectCase) {
	t.Helper()
	var rec wireReceipt
	rawReceipts := readReceiptFileForTest(t, receiptFile)
	if reqID == "" || json.Unmarshal(bytes.TrimSpace(rawReceipts), &rec) != nil {
		t.Fatalf("reqID=%q raw=%q", reqID, string(rawReceipts))
	}
	if rec.RequestID != reqID || rec.Scene != tc.scene || rec.Control != tc.wantControl {
		t.Fatalf("unexpected wire receipt identity %+v for reqID=%q", rec, reqID)
	}
	if rec.Mode != tc.wantMode || rec.Outcome != "accepted" || rec.GRPCCode != "OK" {
		t.Fatalf("unexpected wire receipt outcome %+v for reqID=%q", rec, reqID)
	}
}

func assertControlConnectResponse(t *testing.T, resp *http.Response, receiptFile string, tc controlConnectCase) {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200", resp.StatusCode)
	}
	var body struct {
		View struct {
			Mode    string            `json:"mode"`
			Columns []json.RawMessage `json:"columns"`
		} `json:"view"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.View.Mode != tc.wantMode || len(body.View.Columns) != 4 {
		t.Fatalf("decode=%v view=%+v want mode=%q and 4 columns", err, body.View, tc.wantMode)
	}
	assertWireReceiptMatchesControlCase(t, receiptFile, resp.Header.Get("X-Request-Id"), tc)
}

func runControlConnectCase(t *testing.T, ctx context.Context, tc controlConnectCase) {
	t.Helper()
	receiptFile := filepath.Join(t.TempDir(), tc.scene+"-receipts.jsonl")
	opts := fixtureOptions{scene: tc.scene, receiptLog: receiptFile}
	service, token, cleanup, state, _, err := openFixtureSession(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	assertControlStoreState(t, ctx, state, tc)

	conn, stopGRPC, err := startGRPCBackendWithOptions(service, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer stopGRPC()

	assets := fstest.MapFS{"index.html": {Data: []byte("ok")}}
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = bff.HandlerWithClient(factoryv1.NewBoardServiceClient(conn), service.AuthorizeOperator, assets, srv.Listener.Addr().String())
	srv.Start()
	defer srv.Close()

	unauthResp := postBoardInspect(t, srv, "")
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status=%d want 401", unauthResp.StatusCode)
	}
	if _, statErr := os.Stat(receiptFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unauth request emitted owner receipt: %v", statErr)
	}
	assertControlConnectResponse(t, postBoardInspect(t, srv, "Bearer "+token), receiptFile, tc)
}

func TestControlMissingAndMalformedFailClosedOverConnectBFFWithPositiveControls(t *testing.T) {
	ctx := context.Background()
	cases := []controlConnectCase{
		{"film-control-missing", "missing", "PAUSED — control unavailable", true, false},
		{"film-control-malformed", "malformed", "PAUSED — control unavailable", false, true},
		{"film-populated", "paused", "PAUSED", false, false},
		{"film-released", "released", "RELEASED — board remains read-only", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.scene, func(t *testing.T) {
			runControlConnectCase(t, ctx, tc)
		})
	}
}

func startRealMainFixtureForTest(t *testing.T, args []string) (map[string]string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	exitCh := make(chan int, 1)
	go func() {
		exitCh <- realMain(ctx, args, pw, &stderr)
		_ = pw.Close()
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		cancel()
		t.Fatalf("readiness failed for args=%v: %v stderr=%q", args, err, stderr.String())
	}
	var announced map[string]string
	if err := json.Unmarshal([]byte(line), &announced); err != nil {
		cancel()
		t.Fatalf("invalid readiness %q: %v", line, err)
	}
	stop := func() {
		cancel()
		if code := <-exitCh; code != 0 {
			t.Fatalf("fixture exited %d stderr=%q", code, stderr.String())
		}
	}
	return announced, stop
}

func callInspectBoardHTTP(t *testing.T, client *http.Client, origin, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, origin+"/selamy.factory.v1.BoardService/InspectBoard", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestFixtureConsumerObservesProviderDelayCancellationAndRateLimiting(t *testing.T) {
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelShort()
	if _, _, _, _, _, err := openFixtureSession(shortCtx, fixtureOptions{
		scene:       "film-rate-limited",
		githubDelay: 500 * time.Millisecond,
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected initial refresh deadline exceeded with slow provider, got %v", err)
	}

	announced, stop := startRealMainFixtureForTest(t, []string{
		"--scene", "film-populated",
		"--outage-call", "2",
		"--github-delay", "5ms",
		"--github-rate-limit-after", "2",
	})
	defer stop()

	client := &http.Client{Timeout: 2 * time.Second}
	if statusCode, _ := callInspectBoardHTTP(t, client, announced["origin"], announced["token"]); statusCode != http.StatusOK {
		t.Fatalf("call 1 status=%d want 200", statusCode)
	}
	if statusCode, _ := callInspectBoardHTTP(t, client, announced["origin"], announced["token"]); statusCode != http.StatusServiceUnavailable {
		t.Fatalf("call 2 outage status=%d want 503", statusCode)
	}
	statusCode, body := callInspectBoardHTTP(t, client, announced["origin"], announced["token"])
	if statusCode != http.StatusOK || !strings.Contains(body, "stale — refresh unavailable or incomplete") {
		t.Fatalf("call 3 status=%d body=%q (expected stale source after rate-limited refresh)", statusCode, body)
	}
}

func TestRefreshAndSetupTimeoutsScaleWithGitHubDelay(t *testing.T) {
	for _, tc := range []struct {
		name        string
		opts        fixtureOptions
		wantRefresh time.Duration
		wantSetup   time.Duration
	}{
		{
			name:        "default delay uses base timeouts",
			opts:        fixtureOptions{scene: "film-rate-limited"},
			wantRefresh: 2 * time.Second,
			wantSetup:   7 * time.Second,
		},
		{
			name:        "non-refresh scene keeps base setup timeout",
			opts:        fixtureOptions{scene: "film-populated", githubDelay: 2 * time.Second},
			wantRefresh: 10 * time.Second,
			wantSetup:   5 * time.Second,
		},
		{
			name:        "initial-refresh scene scales both timeouts",
			opts:        fixtureOptions{scene: "film-single-source-failure", githubDelay: 600 * time.Millisecond},
			wantRefresh: 2*time.Second + 8*600*time.Millisecond,
			wantSetup:   7*time.Second + 8*600*time.Millisecond,
		},
		{
			name:        "extreme delay clamps without overflow",
			opts:        fixtureOptions{scene: "film-rate-limited", githubDelay: 24 * time.Hour},
			wantRefresh: maxRefreshTimeout,
			wantSetup:   defaultSetupTimeout + maxRefreshTimeout,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := refreshPassTimeout(tc.opts); got != tc.wantRefresh {
				t.Fatalf("refreshPassTimeout=%s want %s", got, tc.wantRefresh)
			}
			if got := setupTimeout(tc.opts); got != tc.wantSetup {
				t.Fatalf("setupTimeout=%s want %s", got, tc.wantSetup)
			}
		})
	}
}

func runSlowGitHubDelaySceneCase(t *testing.T, scene string) {
	t.Helper()
	announced, stop := startRealMainFixtureForTest(t, []string{"--scene", scene, "--github-delay", "550ms"})
	defer stop()
	statusCode, body := callInspectBoardHTTP(t, &http.Client{Timeout: 5 * time.Second}, announced["origin"], announced["token"])
	if statusCode != http.StatusOK || !strings.Contains(body, "fictional/project: observed") || !strings.Contains(body, "fictional/second: stale — refresh unavailable or incomplete") {
		t.Fatalf("unexpected board response status=%d body=%q", statusCode, body)
	}
}

func TestInitialRefreshScenesStartWithSlowGitHubDelay(t *testing.T) {
	for _, scene := range []string{"film-rate-limited", "film-single-source-failure"} {
		scene := scene
		t.Run(scene, func(t *testing.T) {
			t.Parallel()
			runSlowGitHubDelaySceneCase(t, scene)
		})
	}
}

func assertDefaultFixtureHTTP(t *testing.T, origin, token string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	indexResp, err := client.Get(origin + "/")
	if err != nil {
		t.Fatal(err)
	}
	indexBody, _ := io.ReadAll(indexResp.Body)
	_ = indexResp.Body.Close()
	if indexResp.StatusCode != http.StatusOK || !bytes.Contains(indexBody, []byte("Factory operating board")) || !bytes.Contains(indexBody, []byte("main.js")) {
		t.Fatalf("embedded index status=%d body=%q", indexResp.StatusCode, string(indexBody))
	}
	jsResp, err := client.Get(origin + "/main.js")
	if err != nil {
		t.Fatal(err)
	}
	_ = jsResp.Body.Close()
	if jsResp.StatusCode != http.StatusOK {
		t.Fatalf("embedded main.js status=%d want 200", jsResp.StatusCode)
	}
	if statusCode, _ := callInspectBoardHTTP(t, client, origin, ""); statusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d want 401", statusCode)
	}
	if statusCode, body := callInspectBoardHTTP(t, client, origin, token); statusCode != http.StatusOK || !strings.Contains(body, `"mode":"PAUSED"`) {
		t.Fatalf("authenticated status=%d body=%q", statusCode, body)
	}
}

func assertActionableFlagError(t *testing.T, args, want []string) {
	t.Helper()
	var r, e bytes.Buffer
	if code := realMain(context.Background(), args, &r, &e); code != 1 || r.Len() != 0 {
		t.Fatalf("code=%d readiness=%q stderr=%q", code, r.String(), e.String())
	}
	for _, sub := range want {
		if !strings.Contains(e.String(), sub) {
			t.Fatalf("stderr %q missing %q", e.String(), sub)
		}
	}
}

func TestDefaultFixtureServesEmbeddedAssetsAndActionableErrors(t *testing.T) {
	announced, stop := startRealMainFixtureForTest(t, nil)
	assertDefaultFixtureHTTP(t, announced["origin"], announced["token"])
	stop()

	emptyDir := t.TempDir()
	filePath := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"missing assets dir", []string{"--assets", filepath.Join(t.TempDir(), "absent")}, []string{"--assets", "omit --assets"}},
		{"assets file", []string{"--assets", filePath}, []string{"--assets", "omit --assets"}},
		{"assets missing index", []string{"--assets", emptyDir}, []string{"index.html", "omit --assets"}},
		{"unknown scene", []string{"--scene", "bogus"}, []string{"omit --scene", "film-populated"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertActionableFlagError(t, tc.args, tc.want)
		})
	}
}
