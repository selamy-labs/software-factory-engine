// Package cli implements the thin Factory gRPC client.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Run sends one command to a loopback Core service and prints its response.
func Run(ctx context.Context, args []string, out, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("cli: command required")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	endpoint := flags.String("endpoint", "127.0.0.1:8080", "Core loopback address")
	tokenFile := flags.String("token-file", "", "private Core authorization token file")
	key := flags.String("key", "", "request key")
	repository := flags.String("repository", "", "owner/repository")
	issue := flags.Int64("issue", 0, "issue number")
	label := flags.String("label", "", "opt-in label")
	modelKey := flags.String("model-key", "", "model key secret reference")
	requester := flags.String("requester", "", "requesting operator")
	name := flags.String("name", "", "item name")
	epoch := flags.Int64("epoch", 0, "attempt epoch")
	artifact := flags.String("artifact", "manifest", "artifact name")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("cli: unexpected positional arguments")
	}
	if err := validateEndpoint(*endpoint); err != nil {
		return err
	}
	ctx, err := authorize(ctx, *tokenFile)
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(*endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(protocol.MaxArtifactRPCBytes)))
	if err != nil {
		return err
	}
	defer conn.Close()
	client := factoryv1.NewFactoryServiceClient(conn)
	var response proto.Message
	switch args[0] {
	case "submit":
		response, err = client.SubmitJob(ctx, &factoryv1.SubmitJobRequest{RequestKey: *key, Request: &factoryv1.IntakeRequest{Repository: *repository, IssueNumber: *issue, Label: *label, Requester: *requester, ModelKey: &factoryv1.SecretReference{Secret: *modelKey}}})
	case "status":
		response, err = client.InspectJob(ctx, &factoryv1.InspectJobRequest{Name: *name})
	case "result":
		response, err = client.InspectJobArtifact(ctx, &factoryv1.InspectJobArtifactRequest{Name: fmt.Sprintf("%s/attempts/%d/artifacts/%s", *name, *epoch, *artifact)})
	default:
		return fmt.Errorf("cli: unknown command %q", args[0])
	}
	if err != nil {
		return err
	}
	data, err := (protojson.MarshalOptions{Multiline: true}).Marshal(response)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}

func validateEndpoint(endpoint string) error {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("cli: endpoint must be a loopback IP and port")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("cli: invalid port")
	}
	return nil
}

func authorize(ctx context.Context, tokenFile string) (context.Context, error) {
	if tokenFile == "" {
		return ctx, nil
	}
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		return ctx, fmt.Errorf("cli: read authorization token: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if len(token) != 64 {
		return ctx, errors.New("cli: invalid authorization token")
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token), nil
}
