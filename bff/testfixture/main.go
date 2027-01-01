// Command testfixture serves synthetic evidence through the real local BFF.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/bff"
	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

type unavailable struct{}

func (unavailable) Get(context.Context, string, any) error {
	return errors.New("synthetic source unavailable")
}

type wireReceiptSource struct {
	Repository string `json:"repository"`
	Status     string `json:"status"`
}

type wireReceiptColumn struct {
	Title string `json:"title"`
	Count int    `json:"count"`
}

type wireReceipt struct {
	Seq       int64               `json:"seq"`
	Time      string              `json:"time"`
	Method    string              `json:"method"`
	RequestID string              `json:"request_id"`
	Scene     string              `json:"scene,omitempty"`
	Control   string              `json:"control,omitempty"`
	Outcome   string              `json:"outcome"`
	GRPCCode  string              `json:"grpc_code"`
	Mode      string              `json:"mode,omitempty"`
	Sources   []wireReceiptSource `json:"sources,omitempty"`
	Columns   []wireReceiptColumn `json:"columns,omitempty"`
	FakeCalls []fakeSourceCall    `json:"fake_calls,omitempty"`
	Projects  int                 `json:"projects,omitempty"`
	Error     string              `json:"error,omitempty"`
}

type fixtureOptions struct {
	assets               string
	scene                string
	listen               string
	stateDir             string
	receiptLog           string
	outageCall           int64
	githubDelay          time.Duration
	githubRateLimitAfter int64
	githubRateLimitReset time.Duration
}

type boardGRPCServer struct {
	factoryv1.UnimplementedBoardServiceServer
	service    *core.Service
	api        *syntheticBoardAPI
	scene      string
	control    string
	projects   []*factoryv1.BoardProject
	receiptLog string
	outageCall int64
	onRecover  func()
	seq        atomic.Int64
	receiptMu  sync.Mutex
}

func (s *boardGRPCServer) InspectBoard(ctx context.Context, req *factoryv1.InspectBoardRequest) (*factoryv1.InspectBoardResponse, error) {
	seq := s.seq.Add(1)
	reqID := metadataValue(ctx, "x-request-id")
	if s.service == nil {
		err := status.Error(codes.Unavailable, "fixture service unavailable")
		s.writeReceipt(seq, reqID, "unavailable", codes.Unavailable, nil)
		return nil, err
	}
	if s.outageCall > 0 && seq == s.outageCall {
		s.writeReceipt(seq, reqID, "degraded_outage", codes.Unavailable, nil)
		if s.onRecover != nil {
			s.onRecover()
		}
		return nil, status.Error(codes.Unavailable, "transient owner outage")
	}
	resp, err := s.service.InspectBoard(ctx, req)
	if err != nil {
		s.writeReceipt(seq, reqID, "error", status.Code(err), nil)
		return nil, err
	}
	attachSceneProjects(resp.GetView(), s.projects)
	s.writeReceipt(seq, reqID, "accepted", codes.OK, resp.GetView())
	return resp, nil
}

func metadataValue(ctx context.Context, key string) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get(key)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

func populateReceiptView(rec *wireReceipt, view *factoryv1.BoardView) {
	if view == nil {
		return
	}
	rec.Mode = view.GetMode()
	rec.Error = view.GetError()
	for _, src := range view.GetSources() {
		rec.Sources = append(rec.Sources, wireReceiptSource{Repository: src.GetRepository(), Status: src.GetStatus()})
	}
	for _, col := range view.GetColumns() {
		rec.Columns = append(rec.Columns, wireReceiptColumn{Title: col.GetTitle(), Count: len(col.GetCards())})
	}
	rec.Projects = len(view.GetProjects())
}

func (s *boardGRPCServer) writeReceipt(seq int64, reqID, outcome string, code codes.Code, view *factoryv1.BoardView) {
	if s.receiptLog == "" {
		return
	}
	rec := wireReceipt{
		Seq: seq, Time: time.Now().UTC().Format(time.RFC3339Nano),
		Method: "/selamy.factory.v1.BoardService/InspectBoard", RequestID: reqID,
		Scene: s.scene, Control: s.control,
		Outcome: outcome, GRPCCode: code.String(),
	}
	populateReceiptView(&rec, view)
	if s.api != nil {
		rec.FakeCalls = s.api.snapshotCalls()
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	s.receiptMu.Lock()
	defer s.receiptMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.receiptLog), 0700); err != nil {
		return
	}
	f, err := os.OpenFile(s.receiptLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func requireOperatorToken(service *core.Service) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok || service == nil || !service.AuthorizeOperator(md.Get("authorization")) {
			return nil, status.Error(codes.Unauthenticated, "local authorization required")
		}
		return handler(ctx, req)
	}
}

var pinnedObservationTime = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

func startGRPCBackend(service *core.Service) (*grpc.ClientConn, func(), error) {
	return startGRPCBackendWithOptions(service, fixtureOptions{})
}

func startGRPCBackendWithServer(service *core.Service, backend *boardGRPCServer) (*grpc.ClientConn, func(), error) {
	if service == nil {
		return nil, nil, errors.New("testfixture: service required")
	}
	listener := fixtureValue(net.Listen("tcp", "127.0.0.1:0"))
	server := grpc.NewServer(grpc.UnaryInterceptor(requireOperatorToken(service)))
	factoryv1.RegisterBoardServiceServer(server, backend)
	go func() { _ = server.Serve(listener) }()
	conn := fixtureValue(grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials())))
	stop := func() {
		_ = conn.Close()
		server.Stop()
	}
	return conn, stop, nil
}

func startGRPCBackendWithOptions(service *core.Service, opts fixtureOptions) (*grpc.ClientConn, func(), error) {
	spec, _ := sceneSpecFor(opts.scene)
	return startGRPCBackendWithServer(service, &boardGRPCServer{service: service, scene: opts.scene, control: spec.control, projects: sceneProjects(opts.scene), receiptLog: opts.receiptLog, outageCall: opts.outageCall})
}

func openFixtureStore(stateDir string) (store.Store, string, bool, error) {
	if stateDir == "" {
		root := fixtureValue(os.MkdirTemp("", "factory-bff-test-"))
		return store.NewMemory(), root, true, nil
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, "", false, err
	}
	if err := os.Chmod(stateDir, 0700); err != nil {
		return nil, "", false, err
	}
	fileStore, err := store.NewFile(filepath.Join(stateDir, "store"), 64<<20)
	if err != nil {
		return nil, "", false, err
	}
	return fileStore, stateDir, false, nil
}

func applyFixtureControl(ctx context.Context, state store.Store, service *core.Service, controlMode string) error {
	_, _, err := state.Get(ctx, core.OperatingControlName)
	if err == nil {
		return nil
	}
	switch controlMode {
	case "missing":
		return nil
	case "malformed":
		_, putErr := state.Put(ctx, core.OperatingControlName, []byte{0xff}, 0)
		return putErr
	case "released":
		ctrl := fixtureValue(proto.Marshal(&factoryv1.OperatingControl{Mode: factoryv1.OperatingControl_MODE_RELEASED, Reason: "Synthetic read-only observation film scene"}))
		_, putErr := state.Put(ctx, core.OperatingControlName, ctrl, 0)
		return putErr
	default:
		return service.Pause(ctx, "Synthetic fixture")
	}
}

const (
	defaultRefreshTimeout = 2 * time.Second
	maxRefreshTimeout     = 70 * time.Second
	defaultSetupTimeout   = 5 * time.Second
	maxCallsPerRepo       = 4
)

func refreshPassTimeout(opts fixtureOptions) time.Duration {
	if opts.githubDelay <= 0 {
		return defaultRefreshTimeout
	}
	maxCalls := time.Duration(len(fixtureRepositories(opts.scene)) * maxCallsPerRepo)
	if opts.githubDelay >= (maxRefreshTimeout-defaultRefreshTimeout)/maxCalls {
		return maxRefreshTimeout
	}
	return defaultRefreshTimeout + maxCalls*opts.githubDelay
}

func setupTimeout(opts fixtureOptions) time.Duration {
	spec, err := sceneSpecFor(opts.scene)
	if err != nil || !spec.initialRefresh {
		return defaultSetupTimeout
	}
	return defaultSetupTimeout + refreshPassTimeout(opts)
}

func runSingleRefreshPass(ctx context.Context, state store.Store, service *core.Service, timeout time.Duration) error {
	_, beforeGen, err := state.Get(ctx, "operating/board-snapshot")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	passCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan struct{})
	go func() {
		service.RunObservations(passCtx)
		close(done)
	}()
	for {
		if passCtx.Err() != nil {
			<-done
			return passCtx.Err()
		}
		_, afterGen, readErr := state.Get(passCtx, "operating/board-snapshot")
		if readErr == nil && afterGen > beforeGen {
			cancel()
			<-done
			return nil
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func openFixtureService(ctx context.Context, scene string) (*core.Service, string, func(), error) {
	return openFixtureServiceWithOptions(ctx, fixtureOptions{scene: scene})
}

func openFixtureServiceWithOptions(ctx context.Context, opts fixtureOptions) (*core.Service, string, func(), error) {
	service, token, cleanup, _, _, err := openFixtureSession(ctx, opts)
	return service, token, cleanup, err
}

func writeFixtureWorkers(root string, now time.Time) error {
	if err := os.Chmod(root, 0700); err != nil {
		return err
	}
	freshTS := timestamppb.New(now.Add(-15 * time.Second))
	workers := &factoryv1.WorkerObservations{
		Workers: []*factoryv1.WorkerObservation{
			{WorkerId: "worker-1", Repository: "fictional/project", IssueNumber: 102, HeartbeatTime: freshTS, Status: "running"},
			{WorkerId: "worker-2", Repository: "fictional/second", IssueNumber: 201, HeartbeatTime: freshTS, Status: "running"},
		},
	}
	data, err := protojson.Marshal(workers)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "workers.json"), data, 0600)
}

func ensureInitialSnapshot(ctx context.Context, state store.Store, scene string) (bool, error) {
	_, _, snapErr := state.Get(ctx, "operating/board-snapshot")
	if !errors.Is(snapErr, store.ErrNotFound) {
		return snapErr == nil, snapErr
	}
	snapshot, _, buildErr := buildSceneSnapshot(scene, time.Now().UTC())
	if buildErr != nil {
		return false, buildErr
	}
	data, marshalErr := proto.Marshal(snapshot)
	if marshalErr != nil {
		return false, marshalErr
	}
	_, putErr := state.Put(ctx, "operating/board-snapshot", data, 0)
	return false, putErr
}

func openFixtureSession(ctx context.Context, opts fixtureOptions) (*core.Service, string, func(), store.Store, *syntheticBoardAPI, error) {
	spec, err := sceneSpecFor(opts.scene)
	if err != nil {
		return nil, "", nil, nil, nil, err
	}
	state, root, ephemeral, err := openFixtureStore(opts.stateDir)
	if err != nil {
		return nil, "", nil, nil, nil, err
	}
	hadPrior := fixtureValue(ensureInitialSnapshot(ctx, state, opts.scene))
	if spec.writeWorkers {
		fixtureOK(writeFixtureWorkers(root, time.Now().UTC()))
	}
	api := &syntheticBoardAPI{
		failRepo:       spec.failRepo,
		rateLimitRepo:  spec.rateLimitRepo,
		delay:          opts.githubDelay,
		rateLimitAfter: opts.githubRateLimitAfter,
		rateLimitReset: opts.githubRateLimitReset,
	}
	if hadPrior {
		api.pass.Store(1)
	}
	cfg := &factoryv1.BoardConfig{StateDirectory: root, WorkerSource: filepath.Join(root, "workers.json"), TimeZone: "UTC", Repositories: fixtureRepositories(opts.scene)}
	service := fixtureValue(core.OpenObserverService(ctx, root, state, cfg, api))
	fixtureOK(applyFixtureControl(ctx, state, service, spec.control))
	cleanup := func() {
		_ = service.Close()
		if ephemeral {
			_ = os.RemoveAll(root)
		}
	}
	if spec.initialRefresh {
		if err := runSingleRefreshPass(ctx, state, service, refreshPassTimeout(opts)); err != nil {
			cleanup()
			return nil, "", nil, nil, nil, err
		}
	}
	token := fixtureValue(os.ReadFile(filepath.Join(root, "core.token")))
	return service, string(token), cleanup, state, api, nil
}

func fixtureRepositories(scene string) []*factoryv1.BoardRepository {
	repos := []*factoryv1.BoardRepository{{Repository: "fictional/project", MainBranch: "main", RequiredChecks: []string{"test"}}}
	switch scene {
	case "film-multi-repo", "film-multi-repo-healthy", "film-single-source-failure", "film-rate-limited":
		repos = append(repos, &factoryv1.BoardRepository{Repository: "fictional/second", MainBranch: "main", RequiredChecks: []string{"test"}})
	case "hosted-cross-repo":
		repos = append(repos,
			&factoryv1.BoardRepository{Repository: "fictional/second", MainBranch: "main", RequiredChecks: []string{"test"}},
			&factoryv1.BoardRepository{Repository: "fictional/unavailable", MainBranch: "main", RequiredChecks: []string{"test"}},
		)
	}
	return repos
}

func filmPopulatedSnapshot(now time.Time) *factoryv1.BoardSnapshot {
	freshTS := timestamppb.New(now.Add(-15 * time.Second))
	todayMergeTS := timestamppb.New(now.UTC().Truncate(24 * time.Hour).Add(time.Second))
	const mergeSHA = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	return &factoryv1.BoardSnapshot{
		CollectionTime: freshTS,
		Repositories: []*factoryv1.RepositoryObservation{{
			Repository:      "fictional/project",
			ObservationTime: freshTS,
			Items: []*factoryv1.BoardItem{
				{Key: "issue/101", Title: "Add bounded retry jitter to batch worker", Url: "https://github.com/fictional/project/issues/101", IssueNumber: 101, Status: "Admitted via factoryctl submit; queued for available slot"},
				{Key: "issue/102", Title: "Enforce signed bundle verification in launcher", Url: "https://github.com/fictional/project/issues/102", IssueNumber: 102, Status: "Worker running disposable attempt"},
				{Key: "pr/204", Title: "PR #204: Hermetic Connect BFF and CLI recordings", Url: "https://github.com/fictional/project/pull/204", PullRequestNumber: 204, Status: "Publisher pushed PR; CI green - awaiting independent review"},
				{Key: "pr/203", Title: "PR #203: Persist fail-closed pause state across restarts", Url: "https://github.com/fictional/project/pull/203", PullRequestNumber: 203, Merged: true, MainBound: true, RequiredChecksSucceeded: true, MergeSha: mergeSHA, MainSha: mergeSHA, MergeTime: todayMergeTS, Status: "Merged"},
			},
		}},
		Workers: &factoryv1.WorkerObservations{Workers: []*factoryv1.WorkerObservation{{
			WorkerId: "worker-1", Repository: "fictional/project", IssueNumber: 102, HeartbeatTime: freshTS, Status: "running",
		}}},
	}
}

func filmStaleSnapshot(now time.Time) *factoryv1.BoardSnapshot {
	snap := filmPopulatedSnapshot(now)
	staleTS := timestamppb.New(now.Add(-20 * time.Minute))
	snap.CollectionTime = staleTS
	snap.WorkerError = "synthetic worker source timed out"
	snap.Repositories[0].ObservationTime = staleTS
	snap.Repositories[0].Error = "synthetic GitHub poll timeout"
	snap.Workers.Workers[0].HeartbeatTime = staleTS
	return snap
}

func filmMultiRepoSnapshot(now time.Time) *factoryv1.BoardSnapshot {
	snap := filmPopulatedSnapshot(now)
	freshTS := timestamppb.New(now.Add(-15 * time.Second))
	staleTS := timestamppb.New(now.Add(-20 * time.Minute))
	snap.Repositories = append(snap.Repositories, &factoryv1.RepositoryObservation{
		Repository:      "fictional/second",
		ObservationTime: freshTS,
		Items: []*factoryv1.BoardItem{
			{Key: "issue/201", Title: "fictional/second #201: Stale worker lease retry guard", Url: "https://github.com/fictional/second/issues/201", IssueNumber: 201, Status: "Worker assigned; stale heartbeat detected"},
			{Key: "pull/301", Title: "fictional/second PR #301: Required checks pending", Url: "https://github.com/fictional/second/pull/301", PullRequestNumber: 301, Status: "PR: merge/check evidence not established (checks pending)"},
		},
	})
	snap.Workers.Workers = append(snap.Workers.Workers, &factoryv1.WorkerObservation{
		WorkerId: "worker-2", Repository: "fictional/second", IssueNumber: 201, HeartbeatTime: staleTS, Status: "running",
	})
	return snap
}

func main() {
	os.Exit(realMain(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(ctx context.Context, args []string, readiness, stderr io.Writer) int {
	sigCtx, cancel := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	flags := flag.NewFlagSet("testfixture", flag.ContinueOnError)
	flags.SetOutput(stderr)
	assets := flags.String("assets", "", "optional built static assets directory (default: embedded board bundle)")
	scene := flags.String("scene", "", "optional synthetic film scene profile (default: paused fixture)")
	listen := flags.String("listen", "127.0.0.1:0", "literal loopback address for testfixture")
	stateDir := flags.String("state-dir", "", "optional persistent state directory for restart recovery")
	receiptLog := flags.String("receipt-log", "", "optional JSONL path for wire receipts")
	outageCall := flags.Int64("outage-call", 0, "optional 1-based gRPC call index that returns transient Unavailable")
	githubDelay := flags.Duration("github-delay", 0, "optional simulated GitHub API latency per call")
	githubRateLimitAfter := flags.Int64("github-rate-limit-after", 0, "optional GitHub API call quota before HTTP 429 rate-limit errors (0 = unlimited)")
	githubRateLimitReset := flags.Duration("github-rate-limit-reset", 0, "optional simulated GitHub rate-limit reset window after quota exhaustion (0s = default 30s retry window)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	opts := fixtureOptions{
		assets:               *assets,
		scene:                *scene,
		listen:               *listen,
		stateDir:             *stateDir,
		receiptLog:           *receiptLog,
		outageCall:           *outageCall,
		githubDelay:          *githubDelay,
		githubRateLimitAfter: *githubRateLimitAfter,
		githubRateLimitReset: *githubRateLimitReset,
	}
	if err := validateFixtureOptions(opts); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := runWithOptions(sigCtx, opts, readiness); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func validateFixtureOptions(opts fixtureOptions) error {
	if opts.outageCall < 0 {
		return errors.New("testfixture: --outage-call must be non-negative")
	}
	if opts.githubDelay < 0 || opts.githubRateLimitAfter < 0 || opts.githubRateLimitReset < 0 {
		return errors.New("testfixture: --github-delay, --github-rate-limit-after, and --github-rate-limit-reset must be non-negative")
	}
	return nil
}

func validateLoopbackListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.Equal(net.ParseIP("127.0.0.1")) {
		return fmt.Errorf("testfixture: literal 127.0.0.1 loopback address required, got %q", addr)
	}
	return nil
}

func resolveAssets(path string) (fs.FS, error) {
	if path == "" {
		return embeddedAssets()
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("testfixture: --assets directory %q unavailable (omit --assets to use the embedded fixture assets)", path)
	}
	indexInfo, err := os.Stat(filepath.Join(path, "index.html"))
	if err != nil || indexInfo.IsDir() {
		return nil, fmt.Errorf("testfixture: --assets directory %q missing index.html (omit --assets to use the embedded fixture assets)", path)
	}
	return os.DirFS(path), nil
}

func runWithOptions(ctx context.Context, opts fixtureOptions, readiness io.Writer) error {
	if err := validateLoopbackListen(opts.listen); err != nil {
		return err
	}
	assetsFS, err := resolveAssets(opts.assets)
	if err != nil {
		return err
	}
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), setupTimeout(opts))
	defer cancelSetup()
	service, token, cleanup, state, api, err := openFixtureSession(setupCtx, opts)
	if err != nil {
		return err
	}
	defer cleanup()
	spec, _ := sceneSpecFor(opts.scene)
	backend := &boardGRPCServer{
		service:    service,
		api:        api,
		scene:      opts.scene,
		control:    spec.control,
		projects:   sceneProjects(opts.scene),
		receiptLog: opts.receiptLog,
		outageCall: opts.outageCall,
		onRecover: func() {
			api.pass.Add(1)
			_ = runSingleRefreshPass(ctx, state, service, refreshPassTimeout(opts))
		},
	}
	conn, stopGRPC, err := startGRPCBackendWithServer(service, backend)
	fixtureOK(err)
	defer stopGRPC()
	listener, err := net.Listen("tcp", opts.listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	fixtureOK(json.NewEncoder(readiness).Encode(map[string]string{"origin": "http://" + listener.Addr().String(), "token": token}))
	return bff.ServeWithClient(ctx, listener, factoryv1.NewBoardServiceClient(conn), service.AuthorizeOperator, assetsFS)
}

// Fixture construction is fail-fast: setup failures must terminate the test
// process before it announces readiness. Runtime shutdown keeps normal errors.
func fixtureOK(err error) {
	if err != nil {
		panic(err)
	}
}

func fixtureValue[T any](value T, err error) T {
	fixtureOK(err)
	return value
}
