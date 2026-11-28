package factoryv1connect

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

type testBoardHandler struct{}

func (testBoardHandler) InspectBoard(context.Context, *factoryv1.InspectBoardRequest) (*factoryv1.InspectBoardResponse, error) {
	return &factoryv1.InspectBoardResponse{}, nil
}

func TestBoardServiceBindings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler BoardServiceHandler
		code    connect.Code
	}{
		{name: "success", handler: testBoardHandler{}},
		{name: "unimplemented", handler: UnimplementedBoardServiceHandler{}, code: connect.CodeUnimplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpc := connect.NewServer()
			RegisterBoardServiceHandler(rpc, tc.handler)
			mux := http.NewServeMux()
			connecthttp.Mount(mux, rpc)
			server := httptest.NewServer(mux)
			defer server.Close()

			client := NewBoardServiceClient(connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL)))
			response, err := client.InspectBoard(context.Background(), &factoryv1.InspectBoardRequest{})
			if tc.code != 0 && connect.CodeOf(err) != tc.code {
				t.Fatalf("InspectBoard error = %v, want %v", err, tc.code)
			}
			if tc.code == 0 && (err != nil || response == nil) {
				t.Fatalf("InspectBoard response = %v, error = %v", response, err)
			}
		})
	}
}

func TestBoardServiceBindingsRejectMalformedPayload(t *testing.T) {
	rpc := connect.NewServer()
	RegisterBoardServiceHandler(rpc, testBoardHandler{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	request := httptest.NewRequest(http.MethodPost, BoardServiceInspectBoardProcedure, strings.NewReader("{"))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Connect-Protocol-Version", "1")
	response := httptest.NewRecorder()

	mux.ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("malformed payload returned %d: %s", response.Code, response.Body.String())
	}
}
