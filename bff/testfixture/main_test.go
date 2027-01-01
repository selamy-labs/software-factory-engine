package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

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
	badCode := realMain(ctx, []string{"--unknown"}, &readiness, &stderr)
	badSceneCode := realMain(ctx, []string{"--assets", assets, "--scene", "unknown"}, &readiness, &stderr)
	badListenCode := realMain(ctx, []string{"--assets", assets, "--listen", "0.0.0.0:9090"}, &readiness, &stderr)
	badOutageCode := realMain(ctx, []string{"--assets", assets, "--outage-call", "-1"}, &readiness, &stderr)
	okCode := realMain(ctx, []string{"--assets", assets, "--listen", "127.0.0.1:0"}, &readiness, &stderr)

	// Assert
	if badCode != 2 || badSceneCode != 1 || badListenCode != 1 || badOutageCode != 1 || okCode != 0 {
		t.Fatalf("badCode=%d badSceneCode=%d badListenCode=%d badOutageCode=%d okCode=%d stderr=%q", badCode, badSceneCode, badListenCode, badOutageCode, okCode, stderr.String())
	}
	var announced map[string]string
	if decodeErr := json.Unmarshal(readiness.Bytes(), &announced); decodeErr != nil || !strings.HasPrefix(announced["origin"], "http://127.0.0.1:") || len(announced["token"]) != 64 {
		t.Fatalf("readiness=%q decode=%v", readiness.String(), decodeErr)
	}
}

func TestFixtureReportsUnusablePersistentStoreBeforeReadiness(t *testing.T) {
	for _, relative := range []string{"fixture", "fixture/store"} {
		t.Run(relative, func(t *testing.T) {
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

func TestSingleSourceFailurePositiveControlAndFakeReceipts(t *testing.T) {
	ctx, stateDir := context.Background(), t.TempDir()
	inspectScene := func(scene, reqID string) (*factoryv1.InspectBoardResponse, wireReceipt) {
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
		raw, err := os.ReadFile(receiptFile)
		if err != nil || json.Unmarshal(bytes.TrimSpace(raw), &rec) != nil {
			t.Fatalf("%s receipt read/unmarshal err=%v raw=%q", scene, err, string(raw))
		}
		return resp, rec
	}

	r1, healthyRec := inspectScene("film-multi-repo-healthy", "req-healthy")
	if len(r1.GetView().GetSources()) != 2 || !strings.Contains(r1.GetView().GetSources()[0].GetStatus(), "fictional/project: observed") || !strings.Contains(r1.GetView().GetSources()[1].GetStatus(), "fictional/second: observed") {
		t.Fatalf("healthy sources=%v", r1.GetView().GetSources())
	}
	if healthyRec.RequestID != "req-healthy" || len(healthyRec.FakeCalls) == 0 {
		t.Fatalf("healthy receipt=%+v", healthyRec)
	}
	for _, call := range healthyRec.FakeCalls {
		if call.Outcome != "ok" {
			t.Fatalf("expected all healthy fake calls ok, got %+v", call)
		}
	}

	r2, failRec := inspectScene("film-single-source-failure", "req-failure")
	if len(r2.GetView().GetSources()) != 2 || !strings.Contains(r2.GetView().GetSources()[0].GetStatus(), "fictional/project: observed") || r2.GetView().GetSources()[1].GetStatus() != "fictional/second: stale — refresh unavailable or incomplete" {
		t.Fatalf("failure sources=%v", r2.GetView().GetSources())
	}
	var sawHealthyRefreshed, sawSecondStale bool
	for _, col := range r2.GetView().GetColumns() {
		for _, card := range col.GetCards() {
			if strings.HasPrefix(card.GetKey(), "fictional/project/") {
				if strings.HasPrefix(card.GetStatus(), "STALE") {
					t.Fatalf("healthy card unexpectedly stale: %+v", card)
				}
				sawHealthyRefreshed = sawHealthyRefreshed || strings.Contains(card.GetTitle(), "(recovered refresh pass 1)")
			}
			sawSecondStale = sawSecondStale || (strings.HasPrefix(card.GetKey(), "fictional/second/") && strings.HasPrefix(card.GetStatus(), "STALE — "))
		}
	}
	if !sawHealthyRefreshed || !sawSecondStale {
		t.Fatalf("healthyRefreshed=%v secondStale=%v view=%v", sawHealthyRefreshed, sawSecondStale, r2.GetView())
	}
	var sawProjectOK, sawSecondFail bool
	for _, call := range failRec.FakeCalls {
		sawProjectOK = sawProjectOK || (call.Repository == "fictional/project" && call.Outcome == "ok")
		sawSecondFail = sawSecondFail || (call.Repository == "fictional/second" && call.Outcome == "failed" && call.Error == "synthetic source unavailable")
	}
	if !sawProjectOK || !sawSecondFail {
		t.Fatalf("expected correlated fake calls projectOK=%v secondFail=%v in %+v", sawProjectOK, sawSecondFail, failRec.FakeCalls)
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
	for _, route := range badRoutes {
		if err := api.Get(context.Background(), route, &out); err == nil || !strings.Contains(err.Error(), "unexpected synthetic board route:") {
			t.Fatalf("expected fail-closed error for unsupported route %q, got %v", route, err)
		}
	}
	var badTarget int
	if err := api.Get(context.Background(), "repos/fictional/project/issues?state=open&per_page=100&sort=updated&direction=desc", &badTarget); err == nil {
		t.Fatal("expected unmarshal error into int")
	}
	calls := api.snapshotCalls()
	if len(calls) != len(badRoutes)+1 {
		t.Fatalf("calls=%d want %d: %+v", len(calls), len(badRoutes)+1, calls)
	}
	for _, call := range calls {
		if call.Outcome != "error" {
			t.Fatalf("unexpected non-error call: %+v", call)
		}
	}
	validSearch := "search/issues?q=repo%3Afictional%2Fproject+is%3Apr+is%3Amerged+merged%3A%3E%3D2026-12-06&per_page=100"
	validGraphQL := "graphql?query=" + url.QueryEscape(`query {repository(owner:"fictional",name:"project"){p204:pullRequest(number:204){closingIssuesReferences(first:100){nodes{number repository{nameWithOwner}} pageInfo{hasNextPage}}}}}`)
	if err := api.Get(context.Background(), validSearch, &out); err != nil {
		t.Fatalf("expected valid merged PR search to succeed, got %v", err)
	}
	if err := api.Get(context.Background(), validGraphQL, &out); err != nil {
		t.Fatalf("expected valid GraphQL query to succeed, got %v", err)
	}
	failAPI := &syntheticBoardAPI{failRepo: "fictional/second"}
	for _, bad := range []string{
		"search/issues?q=repo%3Afictional%2Fsecond+is%3Aissue&per_page=100",
		"graphql?query=" + url.QueryEscape(`query {repository(owner:"fictional",name:"second"){p301:pullRequest(number:301){title}}}`),
	} {
		if err := failAPI.Get(context.Background(), bad, &out); err == nil || !strings.Contains(err.Error(), "unexpected synthetic board route:") {
			t.Fatalf("expected malformed failRepo route %q to fail closed, got %v", bad, err)
		}
	}
	if fc := failAPI.snapshotCalls(); len(fc) != 2 || fc[0].Outcome != "error" || fc[1].Outcome != "error" {
		t.Fatalf("expected error call receipts for malformed failRepo routes, got %+v", fc)
	}
}

func TestControlMissingAndMalformedFailClosedOverConnectBFFWithPositiveControls(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		scene, wantControl, wantMode string
		wantAbsent, wantCorrupt      bool
	}{
		{"film-control-missing", "missing", "PAUSED — control unavailable", true, false},
		{"film-control-malformed", "malformed", "PAUSED — control unavailable", false, true},
		{"film-populated", "paused", "PAUSED", false, false},
		{"film-released", "released", "RELEASED — board remains read-only", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.scene, func(t *testing.T) {
			receiptFile := filepath.Join(t.TempDir(), tc.scene+"-receipts.jsonl")
			opts := fixtureOptions{scene: tc.scene, receiptLog: receiptFile}
			service, token, cleanup, state, _, err := openFixtureSession(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()

			rawControl, _, stateErr := state.Get(ctx, core.OperatingControlName)
			if tc.wantAbsent && !errors.Is(stateErr, store.ErrNotFound) ||
				tc.wantCorrupt && (stateErr != nil || !bytes.Equal(rawControl, []byte{0xff})) ||
				!tc.wantAbsent && !tc.wantCorrupt && stateErr != nil {
				t.Fatalf("unexpected control state data=%v err=%v", rawControl, stateErr)
			}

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

			postInspect := func(auth string) *http.Response {
				req, _ := http.NewRequest(http.MethodPost, srv.URL+"/selamy.factory.v1.BoardService/InspectBoard", strings.NewReader("{}"))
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

			unauthResp := postInspect("")
			_ = unauthResp.Body.Close()
			if unauthResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauth status=%d want 401", unauthResp.StatusCode)
			}
			if _, statErr := os.Stat(receiptFile); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unauth request emitted owner receipt: %v", statErr)
			}

			resp := postInspect("Bearer " + token)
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
			reqID := resp.Header.Get("X-Request-Id")
			rawReceipts, readErr := os.ReadFile(receiptFile)
			var rec wireReceipt
			if reqID == "" || readErr != nil || json.Unmarshal(bytes.TrimSpace(rawReceipts), &rec) != nil {
				t.Fatalf("reqID=%q readErr=%v raw=%q", reqID, readErr, string(rawReceipts))
			}
			if rec.RequestID != reqID || rec.Scene != tc.scene || rec.Control != tc.wantControl || rec.Mode != tc.wantMode || rec.Outcome != "accepted" || rec.GRPCCode != "OK" {
				t.Fatalf("unexpected wire receipt %+v for reqID=%q", rec, reqID)
			}
		})
	}
}

func TestStoryPortfolioSceneModelsEpicsTasksPRsAndStaleProof(t *testing.T) {
	ctx := context.Background()
	receiptFile := filepath.Join(t.TempDir(), "portfolio.jsonl")
	opts := fixtureOptions{scene: "hosted-story-portfolio", receiptLog: receiptFile}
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

	reqCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token, "x-request-id", "bff-portfolio-1")
	resp, err := factoryv1.NewBoardServiceClient(conn).InspectBoard(reqCtx, &factoryv1.InspectBoardRequest{})
	if err != nil {
		t.Fatal(err)
	}
	projects := resp.GetView().GetProjects()
	if len(projects) != 1 || len(projects[0].GetEpics()) != 1 || len(projects[0].GetEpics()[0].GetStories()) != 3 {
		t.Fatalf("unexpected portfolio shape: %+v", projects)
	}
	stories := projects[0].GetEpics()[0].GetStories()
	if len(stories[0].GetTasks()) != 2 || len(stories[0].GetPullRequests()) != 2 {
		t.Fatalf("expected tasks and ordered PRs on first story, got %+v", stories[0])
	}
	if stories[0].GetPullRequests()[0].GetOrder() != 1 || stories[0].GetPullRequests()[1].GetOrder() != 2 || stories[0].GetProof().GetStale() {
		t.Fatalf("unexpected PR order or proof freshness: %+v", stories[0])
	}
	missing := stories[1]
	if !missing.GetQueued() || len(missing.GetPullRequests()) != 0 || missing.GetProof() != nil || len(missing.GetStillNeeded()) < 2 {
		t.Fatalf("missing story must expose missing stack and missing proof: %+v", missing)
	}
	stale := stories[2]
	if !stale.GetQueued() || !stale.GetProof().GetStale() || len(stale.GetStillNeeded()) < 2 {
		t.Fatalf("stale story must expose stale old-head proof and what is needed: %+v", stale)
	}
	rawReceipts, readErr := os.ReadFile(receiptFile)
	if readErr != nil || !strings.Contains(string(rawReceipts), `"projects":1`) {
		t.Fatalf("expected projects count in wire receipt: %q err=%v", string(rawReceipts), readErr)
	}
}

func TestPortfolioSanitizesUnsafeLinksAndNilProof(t *testing.T) {
	dirty := []*factoryv1.BoardProject{{
		Key: "fictional/project",
		Url: "javascript:alert(1)",
		Epics: []*factoryv1.BoardEpic{{
			Key: "epic/2",
			Url: "https://evil.invalid/fictional/project/issues/2",
			Stories: []*factoryv1.BoardStory{
				{
					Key:   "story/1",
					Url:   "https://github.com/other/project/issues/1",
					Tasks: []*factoryv1.BoardTask{{Key: "t1", Url: "https://user@github.com/fictional/project/issues/1"}},
					PullRequests: []*factoryv1.BoardPullRequest{{
						Order: 1,
						Url:   "https://github.com/fictional/project/pull/204?secret=1",
					}},
					Proof: &factoryv1.BoardProof{
						ExpectedHeadSha: "bbbb",
						TestedRevision:  "aaaa",
						CiRun:           "https://evil.invalid/run/1",
					},
				},
				{Key: "story/2"},
			},
		}},
	}}
	clean := sanitizeProjects(dirty)
	s0 := clean[0].GetEpics()[0].GetStories()[0]
	if clean[0].GetUrl() != "" || clean[0].GetEpics()[0].GetUrl() != "" || s0.GetUrl() != "" ||
		s0.GetTasks()[0].GetUrl() != "" || s0.GetPullRequests()[0].GetUrl() != "" ||
		s0.GetProof().GetCiRun() != "" || !s0.GetProof().GetStale() {
		t.Fatalf("unsafe links or stale detection failed: %+v", clean)
	}
	attachSceneProjects(nil, clean)
	attachSceneProjects(&factoryv1.BoardView{}, nil)
}
