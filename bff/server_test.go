package bff

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1/factoryv1connect"
)

type unavailable struct{}

func (unavailable) Get(context.Context, string, any) error {
	return errors.New("private source detail")
}

func fixture(t *testing.T) (*core.Service, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := &factoryv1.BoardConfig{StateDirectory: root, WorkerSource: filepath.Join(root, "workers.json"), TimeZone: "UTC", Repositories: []*factoryv1.BoardRepository{{Repository: "fictional/project", MainBranch: "main", RequiredChecks: []string{"test"}}}}
	service, err := core.OpenObserverService(context.Background(), root, store.NewMemory(), cfg, unavailable{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	token, err := os.ReadFile(filepath.Join(root, "core.token"))
	if err != nil {
		t.Fatal(err)
	}
	return service, string(token)
}

func TestGeneratedClientRealOperatorAuthentication(t *testing.T) {
	// Arrange
	service, token := fixture(t)
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = Handler(service, fstest.MapFS{"index.html": {Data: []byte("public shell")}}, server.Listener.Addr().String())
	server.Start()
	defer server.Close()
	client := factoryv1connect.NewBoardServiceClient(connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL)))
	// Act / Assert: no fabricated identity or cookies can authorize a query.
	for _, credential := range []string{"", "Bearer test:operator", "Basic " + token, "Bearer " + token} {
		ctx, info := connect.NewClientContext(context.Background())
		info.RequestHeader().Set("Authorization", credential)
		info.RequestHeader().Set("Cookie", "authorization=Bearer "+token)
		response, err := client.InspectBoard(ctx, &factoryv1.InspectBoardRequest{})
		if credential == "Bearer "+token {
			if err != nil || len(response.GetView().GetColumns()) != 4 || !strings.HasPrefix(response.GetView().GetMode(), "PAUSED") {
				t.Fatalf("query=%v err=%v", response, err)
			}
			continue
		}
		if connect.CodeOf(err) != connect.CodeUnauthenticated || strings.Contains(err.Error(), token) {
			t.Fatalf("authentication error=%v", err)
		}
	}
}

func TestGeneratedBoardHandlerRejectsMalformedAuthorizedRequest(t *testing.T) {
	service, token := fixture(t)
	const address = "127.0.0.1:8787"
	handler := Handler(service, fstest.MapFS{}, address)
	request := httptest.NewRequest(http.MethodPost, "http://"+address+factoryv1connect.BoardServiceInspectBoardProcedure, strings.NewReader("{"))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Connect-Protocol-Version", "1")
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("malformed authorized request returned %d: %s", response.Code, response.Body.String())
	}
}

func TestGeneratedBoardHandlerWithoutImplementationReturnsTypedError(t *testing.T) {
	_, err := (factoryv1connect.UnimplementedBoardServiceHandler{}).InspectBoard(context.Background(), &factoryv1.InspectBoardRequest{})
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("unimplemented board method returned %v", err)
	}
}

func TestOriginHostAndDuplicateCredentials(t *testing.T) {
	// Arrange
	service, token := fixture(t)
	handler := Handler(service, fstest.MapFS{"index.html": {Data: []byte("shell")}}, "127.0.0.1:8787")
	for _, tc := range []struct {
		host, origin string
		code         int
	}{{"127.0.0.1:8787", "", 200}, {"evil.invalid:8787", "", 403}, {"127.0.0.1:8787", "https://evil.invalid", 403}, {"127.0.0.1:8787", "http://127.0.0.1:8787", 200}} {
		// Act
		request := httptest.NewRequest("GET", "http://"+tc.host+"/", nil)
		request.Header.Set("Origin", tc.origin)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		// Assert
		if response.Code != tc.code || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("boundary=%d", response.Code)
		}
	}
	if service.AuthorizeOperator([]string{"Bearer " + token, "Bearer " + token}) {
		t.Fatal("duplicate authorization accepted")
	}
}

func TestQueryErrorsAreTypedAndSanitized(t *testing.T) {
	// Arrange
	q := query{service: &core.Service{}}
	// Act
	_, err := q.InspectBoard(context.Background(), &factoryv1.InspectBoardRequest{})
	// Assert
	if connect.CodeOf(err) != connect.CodeUnavailable || strings.Contains(err.Error(), "configured") {
		t.Fatalf("error=%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = q.InspectBoard(ctx, &factoryv1.InspectBoardRequest{})
	if connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatal(err)
	}
	ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = q.InspectBoard(ctx, &factoryv1.InspectBoardRequest{})
	if connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		t.Fatal(err)
	}
}

func TestTransportLifecycle(t *testing.T) {
	// Arrange
	service, _ := fixture(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, listener, service, fstest.MapFS{"index.html": {Data: []byte("shell")}}) }()
	client := &http.Client{Timeout: time.Second}
	response, err := client.Get("http://" + listener.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	// Act
	cancel()
	// Assert
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	public, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer public.Close()
	if Serve(context.Background(), public, service, fstest.MapFS{}) == nil {
		t.Fatal("public listener accepted")
	}
	if Serve(context.Background(), listener, nil, fstest.MapFS{}) == nil {
		t.Fatal("nil service accepted")
	}
}

type fakeGRPCBoardServer struct {
	factoryv1.UnimplementedBoardServiceServer
	view      *factoryv1.BoardView
	err       error
	calls     atomic.Int64
	mu        sync.Mutex
	lastAuth  []string
	lastReqID string
}

func (f *fakeGRPCBoardServer) InspectBoard(ctx context.Context, _ *factoryv1.InspectBoardRequest) (*factoryv1.InspectBoardResponse, error) {
	f.calls.Add(1)
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		f.mu.Lock()
		f.lastAuth = append([]string(nil), md.Get("authorization")...)
		if reqID := md.Get("x-request-id"); len(reqID) > 0 {
			f.lastReqID = reqID[0]
		}
		f.mu.Unlock()
	}
	if f.err != nil {
		return nil, f.err
	}
	return &factoryv1.InspectBoardResponse{View: f.view}, nil
}

func startFakeGRPCBoard(t *testing.T, server *fakeGRPCBoardServer) (factoryv1.BoardServiceClient, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	factoryv1.RegisterBoardServiceServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		grpcServer.Stop()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		grpcServer.Stop()
	})
	return factoryv1.NewBoardServiceClient(conn), grpcServer.Stop
}

func TestGRPCBackedClientForwardsAuthAndServesView(t *testing.T) {
	// Arrange
	service, token := fixture(t)
	fake := &fakeGRPCBoardServer{view: &factoryv1.BoardView{
		Mode: "PAUSED",
		Columns: []*factoryv1.BoardColumn{
			{Title: "Up next"}, {Title: "Building"}, {Title: "Review / CI"}, {Title: "Done today"},
		},
	}}
	grpcClient, _ := startFakeGRPCBoard(t, fake)
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = HandlerWithClient(grpcClient, service.AuthorizeOperator, fstest.MapFS{"index.html": {Data: []byte("public shell")}}, server.Listener.Addr().String())
	server.Start()
	defer server.Close()
	client := factoryv1connect.NewBoardServiceClient(connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL)))

	// Act
	unauthCtx, _ := connect.NewClientContext(context.Background())
	_, unauthErr := client.InspectBoard(unauthCtx, &factoryv1.InspectBoardRequest{})
	authCtx, info := connect.NewClientContext(context.Background())
	info.RequestHeader().Set("Authorization", "Bearer "+token)
	response, err := client.InspectBoard(authCtx, &factoryv1.InspectBoardRequest{})

	// Assert
	if connect.CodeOf(unauthErr) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated error=%v", unauthErr)
	}
	if err != nil || response.GetView().GetMode() != "PAUSED" || len(response.GetView().GetColumns()) != 4 {
		t.Fatalf("response=%v err=%v", response, err)
	}
	fake.mu.Lock()
	gotAuth := append([]string(nil), fake.lastAuth...)
	fake.mu.Unlock()
	if fake.calls.Load() != 1 || len(gotAuth) != 1 || gotAuth[0] != "Bearer "+token {
		t.Fatalf("calls=%d auth=%v", fake.calls.Load(), gotAuth)
	}
	req, reqErr := http.NewRequest("POST", server.URL+"/selamy.factory.v1.BoardService/InspectBoard", strings.NewReader("{}"))
	if reqErr != nil {
		t.Fatal(reqErr)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	httpResp, doErr := server.Client().Do(req)
	if doErr != nil {
		t.Fatal(doErr)
	}
	_ = httpResp.Body.Close()
	gotID := httpResp.Header.Get("X-Request-Id")
	fake.mu.Lock()
	forwardedID := fake.lastReqID
	fake.mu.Unlock()
	if gotID == "" || forwardedID != gotID || fake.calls.Load() != 2 {
		t.Fatalf("header X-Request-Id=%q gRPC x-request-id=%q calls=%d", gotID, forwardedID, fake.calls.Load())
	}
}

func TestGRPCBackedErrorsAreTypedAndSanitized(t *testing.T) {
	// Arrange
	cases := []struct {
		name string
		err  error
		want connect.Code
	}{
		{"unauthenticated", status.Error(codes.Unauthenticated, "secret internal token"), connect.CodeUnauthenticated},
		{"permission denied", status.Error(codes.PermissionDenied, "secret policy"), connect.CodePermissionDenied},
		{"deadline exceeded", status.Error(codes.DeadlineExceeded, "secret backend slow"), connect.CodeDeadlineExceeded},
		{"canceled", status.Error(codes.Canceled, "secret cancel"), connect.CodeCanceled},
		{"internal mapped to unavailable", status.Error(codes.Internal, "secret internal detail"), connect.CodeUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeGRPCBoardServer{err: tc.err}
			grpcClient, _ := startFakeGRPCBoard(t, fake)
			q := query{client: grpcClient}

			// Act
			_, err := q.InspectBoard(context.Background(), &factoryv1.InspectBoardRequest{})

			// Assert
			if connect.CodeOf(err) != tc.want || strings.Contains(err.Error(), "secret") {
				t.Fatalf("err=%v want=%v", err, tc.want)
			}
		})
	}
	// Missing backend fails safely as Unavailable.
	if _, err := (query{}).InspectBoard(context.Background(), &factoryv1.InspectBoardRequest{}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil backend err=%v", err)
	}
}

func TestServeWithClientLifecycleAndFailClosedAuth(t *testing.T) {
	// Arrange
	service, token := fixture(t)
	fake := &fakeGRPCBoardServer{view: &factoryv1.BoardView{Mode: "PAUSED"}}
	grpcClient, stopGRPC := startFakeGRPCBoard(t, fake)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ServeWithClient(ctx, listener, grpcClient, service.AuthorizeOperator, fstest.MapFS{"index.html": {Data: []byte("shell")}})
	}()
	client := factoryv1connect.NewBoardServiceClient(connect.NewClient(connecthttp.NewTransport(&http.Client{Timeout: time.Second}, "http://"+listener.Addr().String())))
	reqCtx, info := connect.NewClientContext(context.Background())
	info.RequestHeader().Set("Authorization", "Bearer "+token)

	// Act
	okResp, okErr := client.InspectBoard(reqCtx, &factoryv1.InspectBoardRequest{})
	stopGRPC()
	_, downErr := client.InspectBoard(reqCtx, &factoryv1.InspectBoardRequest{})
	cancel()

	// Assert
	if okErr != nil || okResp.GetView().GetMode() != "PAUSED" {
		t.Fatalf("ok=%v err=%v", okResp, okErr)
	}
	if connect.CodeOf(downErr) != connect.CodeUnavailable {
		t.Fatalf("stopped backend err=%v", downErr)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("serve err=%v", err)
	}
	if ServeWithClient(context.Background(), listener, nil, service.AuthorizeOperator, fstest.MapFS{}) == nil {
		t.Fatal("nil client accepted")
	}
	nilAuth := httptest.NewRecorder()
	nilAuthReq := httptest.NewRequest("POST", "http://127.0.0.1:8787/selamy.factory.v1.BoardService/InspectBoard", strings.NewReader("{}"))
	nilAuthReq.Header.Set("Content-Type", "application/json")
	HandlerWithClient(grpcClient, nil, fstest.MapFS{}, "127.0.0.1:8787").ServeHTTP(nilAuth, nilAuthReq)
	if nilAuth.Code != http.StatusUnauthorized {
		t.Fatalf("nil authorize status=%d", nilAuth.Code)
	}
}
