package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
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
	ctx := context.Background()
	stateDir := t.TempDir()
	healthyFile := filepath.Join(t.TempDir(), "healthy.jsonl")
	opts1 := fixtureOptions{scene: "film-multi-repo-healthy", stateDir: stateDir, receiptLog: healthyFile}
	s1, tok1, c1, _, api1, err := openFixtureSession(ctx, opts1)
	if err != nil {
		t.Fatal(err)
	}
	conn1, stop1, err := startGRPCBackendWithServer(s1, &boardGRPCServer{service: s1, api: api1, receiptLog: healthyFile})
	if err != nil {
		c1()
		t.Fatal(err)
	}
	r1, err := factoryv1.NewBoardServiceClient(conn1).InspectBoard(
		metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok1, "x-request-id", "req-healthy"),
		&factoryv1.InspectBoardRequest{},
	)
	stop1()
	c1()
	if err != nil {
		t.Fatal(err)
	}
	if len(r1.GetView().GetSources()) != 2 ||
		!strings.Contains(r1.GetView().GetSources()[0].GetStatus(), "fictional/project: observed") ||
		!strings.Contains(r1.GetView().GetSources()[1].GetStatus(), "fictional/second: observed") {
		t.Fatalf("healthy sources=%v", r1.GetView().GetSources())
	}
	var healthyRec wireReceipt
	healthyRaw, err := os.ReadFile(healthyFile)
	if err != nil || json.Unmarshal(bytes.TrimSpace(healthyRaw), &healthyRec) != nil {
		t.Fatalf("healthy receipt read/unmarshal err=%v raw=%q", err, string(healthyRaw))
	}
	if healthyRec.RequestID != "req-healthy" || len(healthyRec.FakeCalls) == 0 {
		t.Fatalf("healthy receipt=%+v", healthyRec)
	}
	for _, call := range healthyRec.FakeCalls {
		if call.Outcome != "ok" {
			t.Fatalf("expected all healthy fake calls ok, got %+v", call)
		}
	}

	failFile := filepath.Join(t.TempDir(), "failure.jsonl")
	opts2 := fixtureOptions{scene: "film-single-source-failure", stateDir: stateDir, receiptLog: failFile}
	s2, tok2, c2, _, api2, err := openFixtureSession(ctx, opts2)
	if err != nil {
		t.Fatal(err)
	}
	defer c2()
	conn2, stop2, err := startGRPCBackendWithServer(s2, &boardGRPCServer{service: s2, api: api2, receiptLog: failFile})
	if err != nil {
		t.Fatal(err)
	}
	defer stop2()
	r2, err := factoryv1.NewBoardServiceClient(conn2).InspectBoard(
		metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok2, "x-request-id", "req-failure"),
		&factoryv1.InspectBoardRequest{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(r2.GetView().GetSources()) != 2 ||
		!strings.Contains(r2.GetView().GetSources()[0].GetStatus(), "fictional/project: observed") ||
		r2.GetView().GetSources()[1].GetStatus() != "fictional/second: stale — refresh unavailable or incomplete" {
		t.Fatalf("failure sources=%v", r2.GetView().GetSources())
	}
	var sawHealthyRefreshed, sawSecondStale bool
	for _, col := range r2.GetView().GetColumns() {
		for _, card := range col.GetCards() {
			if strings.HasPrefix(card.GetKey(), "fictional/project/") {
				if strings.HasPrefix(card.GetStatus(), "STALE") {
					t.Fatalf("healthy card unexpectedly stale: %+v", card)
				}
				if strings.Contains(card.GetTitle(), "(recovered refresh pass 1)") {
					sawHealthyRefreshed = true
				}
			}
			if strings.HasPrefix(card.GetKey(), "fictional/second/") && strings.HasPrefix(card.GetStatus(), "STALE — ") {
				sawSecondStale = true
			}
		}
	}
	if !sawHealthyRefreshed || !sawSecondStale {
		t.Fatalf("healthyRefreshed=%v secondStale=%v view=%v", sawHealthyRefreshed, sawSecondStale, r2.GetView())
	}
	var failRec wireReceipt
	failRaw, err := os.ReadFile(failFile)
	if err != nil || json.Unmarshal(bytes.TrimSpace(failRaw), &failRec) != nil {
		t.Fatalf("failure receipt read/unmarshal err=%v raw=%q", err, string(failRaw))
	}
	var sawProjectOK, sawSecondFail bool
	for _, call := range failRec.FakeCalls {
		if call.Repository == "fictional/project" && call.Outcome == "ok" {
			sawProjectOK = true
		}
		if call.Repository == "fictional/second" && call.Outcome == "failed" && call.Error == "synthetic source unavailable" {
			sawSecondFail = true
		}
	}
	if !sawProjectOK || !sawSecondFail {
		t.Fatalf("expected correlated fake calls projectOK=%v secondFail=%v in %+v", sawProjectOK, sawSecondFail, failRec.FakeCalls)
	}
}

func TestSyntheticBoardAPIRoutesAndErrors(t *testing.T) {
	api := &syntheticBoardAPI{}
	var out any
	if err := api.Get(context.Background(), "repos/fictional/project/unknown", &out); err == nil {
		t.Fatal("expected error for unknown project route")
	}
	if err := api.Get(context.Background(), "repos/fictional/second/unknown", &out); err == nil {
		t.Fatal("expected error for unknown second route")
	}
	var badTarget int
	if err := api.Get(context.Background(), "repos/fictional/project/issues?state=open", &badTarget); err == nil {
		t.Fatal("expected unmarshal error into int")
	}
	calls := api.snapshotCalls()
	if len(calls) != 3 || calls[0].Outcome != "error" || calls[1].Outcome != "error" || calls[2].Outcome != "error" {
		t.Fatalf("unexpected error calls: %+v", calls)
	}
}

func TestControlMissingAndMalformedFailClosedOverConnectBFFWithPositiveControls(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		scene       string
		wantControl string
		wantMode    string
		wantAbsent  bool
		wantCorrupt bool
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
			if tc.wantAbsent && !errors.Is(stateErr, store.ErrNotFound) {
				t.Fatalf("expected missing control ErrNotFound, got data=%v err=%v", rawControl, stateErr)
			}
			if tc.wantCorrupt && (stateErr != nil || !bytes.Equal(rawControl, []byte{0xff})) {
				t.Fatalf("expected malformed control bytes, got data=%v err=%v", rawControl, stateErr)
			}
			if !tc.wantAbsent && !tc.wantCorrupt && stateErr != nil {
				t.Fatalf("expected valid positive control, got err=%v", stateErr)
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

			unauthReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/selamy.factory.v1.BoardService/InspectBoard", strings.NewReader("{}"))
			unauthReq.Header.Set("Content-Type", "application/json")
			unauthResp, err := srv.Client().Do(unauthReq)
			if err != nil {
				t.Fatal(err)
			}
			_ = unauthResp.Body.Close()
			if unauthResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauth status=%d want 401", unauthResp.StatusCode)
			}
			if _, statErr := os.Stat(receiptFile); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unauth request emitted owner receipt: %v", statErr)
			}

			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/selamy.factory.v1.BoardService/InspectBoard", strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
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
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.View.Mode != tc.wantMode || len(body.View.Columns) != 4 {
				t.Fatalf("view=%+v want mode=%q and 4 columns", body.View, tc.wantMode)
			}
			reqID := resp.Header.Get("X-Request-Id")
			if reqID == "" {
				t.Fatal("missing X-Request-Id response header")
			}
			rawReceipts, err := os.ReadFile(receiptFile)
			if err != nil {
				t.Fatal(err)
			}
			var rec wireReceipt
			if err := json.Unmarshal(bytes.TrimSpace(rawReceipts), &rec); err != nil {
				t.Fatal(err)
			}
			if rec.RequestID != reqID || rec.Scene != tc.scene || rec.Control != tc.wantControl || rec.Mode != tc.wantMode || rec.Outcome != "accepted" || rec.GRPCCode != "OK" {
				t.Fatalf("unexpected wire receipt %+v for reqID=%q", rec, reqID)
			}
		})
	}
}
