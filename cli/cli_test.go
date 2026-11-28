package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/cli"
	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

func TestStatusCallsCoreOverGRPC(t *testing.T) {
	// Arrange
	state := store.NewMemory()
	data, err := proto.Marshal(&factoryv1.Item{Name: "items/job-1", State: factoryv1.Item_STATE_ADMITTED})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), "items/job-1", data, 0); err != nil {
		t.Fatal(err)
	}
	service, err := core.OpenService(t.TempDir(), state, state, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	factoryv1.RegisterFactoryServiceServer(server, service)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	var output bytes.Buffer

	// Act
	err = cli.Run(context.Background(), []string{"status", "--endpoint", listener.Addr().String(), "--name", "items/job-1"}, &output, &output)

	// Assert
	if err != nil || !strings.Contains(output.String(), "items/job-1") {
		t.Fatalf("status output=%q error=%v", output.String(), err)
	}
}

func TestRejectsNonLoopbackEndpoint(t *testing.T) {
	// Arrange
	var output bytes.Buffer

	// Act
	err := cli.Run(context.Background(), []string{"status", "--endpoint", "192.0.2.1:8080"}, &output, &output)

	// Assert
	if err == nil {
		t.Fatal("remote endpoint accepted")
	}
}

func TestRejectsInvalidCommandsAndEndpoints(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"missing command", nil},
		{"unknown flag", []string{"status", "--unknown"}},
		{"unexpected argument", []string{"status", "extra"}},
		{"invalid address", []string{"status", "--endpoint", "not-an-address"}},
		{"invalid port", []string{"status", "--endpoint", "127.0.0.1:0"}},
		{"unknown command", []string{"unknown"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			var output bytes.Buffer
			// Act
			err := cli.Run(context.Background(), tc.args, &output, &output)
			// Assert
			if err == nil {
				t.Fatal("invalid command accepted")
			}
		})
	}
}

func TestStatusPropagatesCoreNotFound(t *testing.T) {
	// Arrange
	service, err := core.OpenService(t.TempDir(), store.NewMemory(), store.NewMemory(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	factoryv1.RegisterFactoryServiceServer(server, service)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	var output bytes.Buffer
	// Act
	err = cli.Run(context.Background(), []string{"status", "--endpoint", listener.Addr().String(), "--name", "items/missing"}, &output, &output)
	// Assert
	if err == nil || !strings.Contains(err.Error(), "NotFound") {
		t.Fatalf("error=%v", err)
	}
}

func TestResultRetrievesRetainedTestEvidence(t *testing.T) {
	// Arrange
	artifacts := store.NewMemory()
	if _, err := artifacts.Put(context.Background(), "attempts/job-1/1/test-result.json", []byte(`{"passed":true}`), 0); err != nil {
		t.Fatal(err)
	}
	service, err := core.OpenService(t.TempDir(), store.NewMemory(), artifacts, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	factoryv1.RegisterFactoryServiceServer(server, service)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	var output bytes.Buffer

	// Act
	err = cli.Run(context.Background(), []string{"result", "--endpoint", listener.Addr().String(), "--name", "items/job-1", "--epoch", "1", "--artifact", "test-result"}, &output, &output)

	// Assert
	if err != nil || !strings.Contains(output.String(), "eyJwYXNzZWQiOnRydWV9") {
		t.Fatalf("result output=%q error=%v", output.String(), err)
	}
}

func TestResultRetrievesMaximumPatchAndRejectsLargerArtifact(t *testing.T) {
	// Arrange
	artifacts := store.NewMemory()
	patch := bytes.Repeat([]byte("p"), protocol.MaxArtifactBytes)
	if _, err := artifacts.Put(context.Background(), "attempts/job-1/1/patch.diff", patch, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := artifacts.Put(context.Background(), "attempts/job-1/1/test-result.json", append(patch, 'x'), 0); err != nil {
		t.Fatal(err)
	}
	service, err := core.OpenService(t.TempDir(), store.NewMemory(), artifacts, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	factoryv1.RegisterFactoryServiceServer(server, service)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	var output bytes.Buffer
	args := []string{"result", "--endpoint", listener.Addr().String(), "--name", "items/job-1", "--epoch", "1", "--artifact", "patch"}
	// Act
	ok := cli.Run(context.Background(), args, &output, &output)
	var response struct {
		Content []byte `json:"content"`
	}
	decodeErr := json.Unmarshal(output.Bytes(), &response)
	args[len(args)-1] = "test-result"
	oversized := cli.Run(context.Background(), args, &output, &output)
	// Assert
	if ok != nil || decodeErr != nil || !bytes.Equal(response.Content, patch) || oversized == nil || !strings.Contains(oversized.Error(), "ResourceExhausted") {
		t.Fatalf("boundary=%v decode=%v oversized=%v", ok, decodeErr, oversized)
	}
}

type submitProbe struct {
	factoryv1.UnimplementedFactoryServiceServer
	request *factoryv1.SubmitJobRequest
}

func (s *submitProbe) SubmitJob(_ context.Context, request *factoryv1.SubmitJobRequest) (*factoryv1.SubmitJobResponse, error) {
	s.request = request
	return &factoryv1.SubmitJobResponse{Item: &factoryv1.Item{Name: "items/job-1"}}, nil
}

func TestSubmitSendsKeyAndRequestToCore(t *testing.T) {
	// Arrange
	probe := &submitProbe{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	factoryv1.RegisterFactoryServiceServer(server, probe)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	var output bytes.Buffer

	// Act
	err = cli.Run(context.Background(), []string{"submit", "--endpoint", listener.Addr().String(), "--key", "key-1", "--repository", "example-partner/platform", "--issue", "42", "--requester", "operator"}, &output, &output)

	// Assert
	if err != nil || probe.request.GetRequestKey() != "key-1" || probe.request.GetRequest().GetRequester() != "operator" || probe.request.GetRequest().GetIssueNumber() != 42 {
		t.Fatalf("request=%v error=%v", probe.request, err)
	}
}

func TestAuthorizeRejectsMissingTokenFile(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "missing")
	// Act
	err := cli.Run(context.Background(), []string{"status", "--token-file", path}, &bytes.Buffer{}, &bytes.Buffer{})
	// Assert
	if err == nil {
		t.Fatal("missing token accepted")
	}
}

func TestAuthorizeRejectsMalformedToken(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	err := cli.Run(context.Background(), []string{"status", "--token-file", path}, &bytes.Buffer{}, &bytes.Buffer{})
	// Assert
	if err == nil {
		t.Fatal("malformed token accepted")
	}
}
