// Package bff adapts the Core application query to generated Connect clients.
package bff

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/selamy-labs/software-factory-engine/core"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1/factoryv1connect"
)

type query struct {
	service *core.Service
	client  factoryv1.BoardServiceClient
}

func (q query) InspectBoard(ctx context.Context, req *factoryv1.InspectBoardRequest) (*factoryv1.InspectBoardResponse, error) {
	response, err := q.callInspectBoard(ctx, req)
	if err == nil {
		return response, nil
	}
	return nil, mapBoardError(err)
}

type requestIDKey struct{}

func requestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

func (q query) callInspectBoard(ctx context.Context, req *factoryv1.InspectBoardRequest) (*factoryv1.InspectBoardResponse, error) {
	if q.client != nil {
		if info, ok := connect.CallInfoForServerContext(ctx); ok {
			if auth := info.RequestHeader().Values("Authorization"); len(auth) > 0 {
				ctx = metadata.AppendToOutgoingContext(ctx, "authorization", auth[0])
			}
		}
		if id := requestIDFromContext(ctx); id != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, "x-request-id", id)
		}
		return q.client.InspectBoard(ctx, req)
	}
	if q.service != nil {
		return q.service.InspectBoard(ctx, req)
	}
	return nil, status.Error(codes.Unavailable, "missing board backend")
}

func mapBoardError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded:
		return connect.NewError(connect.CodeDeadlineExceeded, "The request took too long")
	case errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled:
		return connect.NewError(connect.CodeCanceled, "The request was cancelled")
	case status.Code(err) == codes.Unauthenticated:
		return connect.NewError(connect.CodeUnauthenticated, "Local operator authorization required")
	case status.Code(err) == codes.PermissionDenied:
		return connect.NewError(connect.CodePermissionDenied, "This identity cannot view the board")
	default:
		return connect.NewError(connect.CodeUnavailable, "The operating board is unavailable")
	}
}

func authenticated(authorize func([]string) bool) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			info, ok := connect.CallInfoForServerContext(ctx)
			if !ok || authorize == nil || !authorize(info.RequestHeader().Values("Authorization")) {
				return connect.NewError(connect.CodeUnauthenticated, "Local operator authorization required")
			}
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			return next(ctx, spec, stream)
		}
	}
}

func handler(q query, authorize func([]string) bool, assets fs.FS, address string) http.Handler {
	server := connect.NewServer(authenticated(authorize))
	factoryv1connect.RegisterBoardServiceHandler(server, q)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(4096))
	mux.Handle("/", http.FileServer(http.FS(assets)))
	var reqSeq atomic.Uint64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := fmt.Sprintf("bff-%d", reqSeq.Add(1))
		w.Header().Set("X-Request-Id", id)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Host != address || (r.Header.Get("Origin") != "" && r.Header.Get("Origin") != "http://"+address) {
			http.Error(w, "Same-origin loopback access required", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// Handler exposes public static assets and the authenticated, read-only RPC.
// The exact listener origin also protects against DNS rebinding and cross-origin calls.
func Handler(service *core.Service, assets fs.FS, address string) http.Handler {
	var authorize func([]string) bool
	if service != nil {
		authorize = service.AuthorizeOperator
	}
	return handler(query{service: service}, authorize, assets, address)
}

// HandlerWithClient exposes public static assets and the authenticated,
// read-only RPC backed by a BoardService gRPC client.
func HandlerWithClient(client factoryv1.BoardServiceClient, authorize func([]string) bool, assets fs.FS, address string) http.Handler {
	return handler(query{client: client}, authorize, assets, address)
}

func serve(ctx context.Context, listener net.Listener, buildHandler func(string) http.Handler) error {
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !address.IP.Equal(net.ParseIP("127.0.0.1")) {
		return errors.New("bff: literal loopback listener required")
	}
	server := &http.Server{Handler: buildHandler(listener.Addr().String()), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = server.Close()
		<-done
		return ctx.Err()
	}
}

// Serve owns only transport lifetime; Core separately owns the observation loop.
func Serve(ctx context.Context, listener net.Listener, service *core.Service, assets fs.FS) error {
	if service == nil {
		return errors.New("bff: core service required")
	}
	return serve(ctx, listener, func(address string) http.Handler {
		return Handler(service, assets, address)
	})
}

// ServeWithClient owns BFF transport lifetime over a BoardService gRPC client.
func ServeWithClient(ctx context.Context, listener net.Listener, client factoryv1.BoardServiceClient, authorize func([]string) bool, assets fs.FS) error {
	if client == nil {
		return errors.New("bff: board client required")
	}
	return serve(ctx, listener, func(address string) http.Handler {
		return HandlerWithClient(client, authorize, assets, address)
	})
}
