package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestReadArgumentsNeverAdmitsMutation(t *testing.T) {
	// Arrange
	cases := []struct {
		route   string
		allowed bool
	}{{"repos/fictional/project/issues", true}, {"graphql?query=query+%7Brepository%7D", true}, {"graphql?query=mutation+%7Bdelete%7D", false}, {"graphql?query=%zz", false}}
	for _, tc := range cases {
		// Act
		args, err := readArguments(tc.route)
		// Assert
		if (err == nil) != tc.allowed || (tc.allowed && len(args) == 0) {
			t.Fatalf("route=%q args=%v err=%v", tc.route, args, err)
		}
	}
}

func TestLimitedResponseRejectsOversize(t *testing.T) {
	// Arrange
	var output limitedBuffer
	// Act
	_, err := output.Write(make([]byte, (4<<20)+1))
	// Assert
	if err == nil || output.Len() != 0 {
		t.Fatal("oversize response retained")
	}
}

func TestEnsurePausedNeverOverwritesRelease(t *testing.T) {
	// Arrange
	ctx := context.Background()
	root := t.TempDir()
	state := store.NewMemory()
	service, err := core.OpenService(root, state, state, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	data, err := proto.Marshal(&factoryv1.OperatingControl{Mode: factoryv1.OperatingControl_MODE_RELEASED})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(ctx, core.OperatingControlName, data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	rejected := ensurePaused(ctx, service, state)
	after, _, err := state.Get(ctx, core.OperatingControlName)
	// Assert
	if rejected == nil || err != nil || string(after) != string(data) {
		t.Fatalf("released control overwritten: %v %v", rejected, err)
	}
}

func TestBoardStartsWithoutExecutorOrCredentials(t *testing.T) {
	// Arrange
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	cfg := &factoryv1.BoardConfig{StateDirectory: root, ListenAddress: address, TimeZone: "UTC", WorkerSource: filepath.Join(root, "workers.json"), Repositories: []*factoryv1.BoardRepository{{Repository: "fictional/project", MainBranch: "main", RequiredChecks: []string{"ci"}}}}
	data, err := protojson.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Act
	err = run(ctx, path)
	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected bootstrap error: %v", err)
	}
}

func TestGitHubAdapterUsesBoundedReadCommand(t *testing.T) {
	// Arrange
	root := t.TempDir()
	script := filepath.Join(root, "gh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '{\"ok\":true}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+":/usr/bin:/bin")
	var result struct {
		OK bool `json:"ok"`
	}
	// Act
	err := (githubCLI{}).Get(context.Background(), "repos/fictional/project/issues", &result)
	// Assert
	if err != nil || !result.OK {
		t.Fatalf("read result=%v err=%v", result, err)
	}
}

func TestRunRejectsMissingConfiguration(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "absent.json")
	// Act
	err := run(context.Background(), path)
	// Assert
	if err == nil || strings.Contains(err.Error(), "token") {
		t.Fatalf("missing source accepted: %v", err)
	}
}

func TestPrivateStateRefusesPublicOrSymlinkDirectory(t *testing.T) {
	// Arrange
	for _, linked := range []bool{false, true} {
		root := t.TempDir()
		path := filepath.Join(root, "state")
		if linked {
			if err := os.Symlink(t.TempDir(), path); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.Mkdir(path, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0755); err != nil {
				t.Fatal(err)
			}
		}
		// Act
		_, err := privateState(root)
		// Assert
		if err == nil {
			t.Fatalf("unsafe state directory accepted (symlink=%v)", linked)
		}
	}
}

func writeConfig(t *testing.T, cfg *factoryv1.BoardConfig) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := protojson.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "board.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func commandConfig(t *testing.T) *factoryv1.BoardConfig {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	return &factoryv1.BoardConfig{StateDirectory: root, TimeZone: "UTC", WorkerSource: filepath.Join(root, "missing-workers.json"), Repositories: []*factoryv1.BoardRepository{{Repository: "fictional/project", MainBranch: "main", RequiredChecks: []string{"ci"}}}}
}

func TestCommandLifecycleServesShellButRequiresOperatorForData(t *testing.T) {
	// Arrange
	cfg := commandConfig(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddress = listener.Addr().String()
	_ = listener.Close()
	path := writeConfig(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// No ambient GitHub or production executable is needed for the shell and durable view.
	t.Setenv("PATH", t.TempDir())
	done := make(chan int, 1)
	go func() { done <- realMain(ctx, []string{"--config", path}, io.Discard) }()
	client := &http.Client{Timeout: time.Second}
	var response *http.Response
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		response, err = client.Get("http://" + cfg.ListenAddress + "/")
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Act
	unauth, err := client.Post("http://"+cfg.ListenAddress+"/selamy.factory.v1.BoardService/InspectBoard", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = unauth.Body.Close()
	cancel()
	// Assert
	if response.StatusCode != 200 || !bytes.Contains(body, []byte("main.js")) || unauth.StatusCode != 401 || <-done != 0 {
		t.Fatal("command/auth lifecycle failed")
	}
	// A second process restores the existing durable pause rather than resetting it.
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if realMain(cancelled, []string{"--config", path}, io.Discard) != 0 {
		t.Fatal("cancelled restart failed")
	}
}

func TestCommandRejectsUnsafeStateAndBusyListener(t *testing.T) {
	// Arrange
	for _, kind := range []string{"public-root", "state-file", "public-state", "released", "busy-port"} {
		t.Run(kind, func(t *testing.T) {
			cfg := commandConfig(t)
			switch kind {
			case "public-root":
				if err := os.Chmod(cfg.StateDirectory, 0755); err != nil {
					t.Fatal(err)
				}
			case "state-file":
				if err := os.WriteFile(filepath.Join(cfg.StateDirectory, "state"), []byte("file"), 0600); err != nil {
					t.Fatal(err)
				}
			case "public-state":
				if err := os.Mkdir(filepath.Join(cfg.StateDirectory, "state"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(cfg.StateDirectory, "state"), 0755); err != nil {
					t.Fatal(err)
				}
			case "released":
				state, err := privateState(cfg.StateDirectory)
				if err != nil {
					t.Fatal(err)
				}
				data, _ := proto.Marshal(&factoryv1.OperatingControl{Mode: factoryv1.OperatingControl_MODE_RELEASED})
				if _, err := state.Put(context.Background(), core.OperatingControlName, data, 0); err != nil {
					t.Fatal(err)
				}
			case "busy-port":
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				cfg.ListenAddress = listener.Addr().String()
			}
			// Act / Assert
			if run(context.Background(), writeConfig(t, cfg)) == nil {
				t.Fatal("unsafe startup accepted")
			}
		})
	}
}

func TestCommandFlagsAndBootstrapFailures(t *testing.T) {
	// Arrange / Act / Assert
	if realMain(context.Background(), []string{"--unknown"}, io.Discard) != 2 {
		t.Fatal("invalid flags accepted")
	}
	if realMain(context.Background(), []string{"--config", "/missing/board.json"}, io.Discard) != 1 {
		t.Fatal("missing configuration accepted")
	}
	var stderr bytes.Buffer
	if realMain(context.Background(), nil, &stderr) != 1 {
		t.Fatal("empty configuration accepted")
	}
	msg := stderr.String()
	want := "--config is required; pass --config <path> to a board configuration file (see README.md for local startup)"
	if !strings.Contains(msg, want) {
		t.Fatalf("missing expected guidance in stderr: %q", msg)
	}
	for _, banned := range []string{"testfixture", "e2e_test", "hosted_story_test", "token"} {
		if strings.Contains(msg, banned) {
			t.Fatalf("unexpected banned term %q in stderr: %q", banned, msg)
		}
	}
}

func TestAdapterRejectsFailedInvalidAndMutationResponses(t *testing.T) {
	// Arrange
	for _, script := range []string{"#!/bin/sh\nexit 1\n", "#!/bin/sh\nprintf invalid\n"} {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "gh"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", root+":/usr/bin:/bin")
		// Act / Assert
		if (githubCLI{}).Get(context.Background(), "repos/fictional/project/issues", &map[string]any{}) == nil {
			t.Fatal("failed response accepted")
		}
	}
	if (githubCLI{}).Get(context.Background(), "graphql?query=mutation+%7Bdelete%7D", &map[string]any{}) == nil {
		t.Fatal("mutation accepted")
	}
	var buffer limitedBuffer
	if _, err := buffer.Write([]byte("valid")); err != nil || buffer.String() != "valid" {
		t.Fatal("bounded write failed")
	}
}

type unreadableControl struct{ store.Store }

func (unreadableControl) Get(context.Context, string) ([]byte, int64, error) {
	return nil, 0, errors.New("store unavailable")
}

func TestPausePersistenceAndFailure(t *testing.T) {
	// Arrange
	state := store.NewMemory()
	service, err := core.OpenService(t.TempDir(), state, state, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	// Act / Assert
	if ensurePaused(context.Background(), service, state) != nil {
		t.Fatal("pause not durable")
	}
	if ensurePaused(context.Background(), service, state) != nil {
		t.Fatal("persisted pause not restored")
	}
	if ensurePaused(context.Background(), service, unreadableControl{state}) == nil {
		t.Fatal("failed control read accepted")
	}
}
