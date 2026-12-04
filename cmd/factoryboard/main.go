// Command factoryboard serves the private read-only Factory projection.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/proto"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/selamy-labs/software-factory-engine/bff"
	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/board"
	"github.com/selamy-labs/software-factory-engine/internal/store"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	os.Exit(realMain(ctx, os.Args[1:], os.Stderr))
}

func realMain(ctx context.Context, args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("factoryboard", flag.ContinueOnError)
	flags.SetOutput(stderr)
	config := flags.String("config", "", "absolute private protobuf JSON configuration")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if err := run(ctx, *config); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(stderr, "factoryboard:", err)
		return 1
	}
	return 0
}

func run(ctx context.Context, path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("--config /absolute/path/to/board.json is required for private operation; for a credentialless run use bazelisk run //bff/testfixture or bazelisk test //web/e2e:board_e2e_test //web/e2e:hosted_story_test")
	}
	cfg, err := board.LoadConfig(path)
	if err != nil {
		return err
	}
	if err := board.PrivateDirectory(cfg.GetStateDirectory()); err != nil {
		return err
	}
	state, err := privateState(cfg.GetStateDirectory())
	if err != nil {
		return err
	}
	service, err := core.OpenObserverService(ctx, cfg.GetStateDirectory(), state, cfg, githubCLI{})
	if err != nil {
		return err
	}
	defer service.Close()
	if err := ensurePaused(ctx, service, state); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.GetListenAddress())
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); service.RunObservations(ctx) }()
	err = bff.Serve(ctx, listener, service, browserAssets())
	cancel()
	<-done
	return err
}

func privateState(root string) (store.Store, error) {
	path := filepath.Join(root, "state")
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	if err := board.PrivateDirectory(path); err != nil {
		return nil, err
	}
	return store.NewFile(path, 32<<20)
}

func ensurePaused(ctx context.Context, service *core.Service, state store.Store) error {
	data, _, err := state.Get(ctx, core.OperatingControlName)
	if errors.Is(err, store.ErrNotFound) {
		return service.Pause(ctx, "Read-only operating foundation; qualification pending")
	}
	if err != nil {
		return err
	}
	control := &factoryv1.OperatingControl{}
	if proto.Unmarshal(data, control) != nil || control.GetMode() != factoryv1.OperatingControl_MODE_PAUSED {
		return errors.New("board: existing control is not PAUSED; operator reconciliation required")
	}
	return nil
}
