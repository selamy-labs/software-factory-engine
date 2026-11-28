package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/core"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/store"
)

func validSettings() settings {
	return settings{listen: "127.0.0.1:8080", stateDir: "/tmp/factory-state", launcher: "/tmp/launcher", readerID: 1, readerKey: "/tmp/key", modelKey: "projects/test/secrets/model", workerImage: "example/worker", workerDigest: "sha256:" + strings.Repeat("a", 64), workerSA: "worker@example.invalid", agentModel: "example/model", maxScratch: 1024}
}

func TestPodmanSelectionRejectsMissingResourceLimits(t *testing.T) {
	// Arrange
	s := validSettings()
	s.executor = "podman"

	// Act
	err := s.validate()

	// Assert
	if err == nil {
		t.Fatal("Podman accepted missing resource limits")
	}
}

func TestRejectsUnknownExecutor(t *testing.T) {
	// Arrange
	s := validSettings()
	s.executor = "unknown"

	// Act
	err := s.validate()

	// Assert
	if err == nil {
		t.Fatal("unknown executor accepted")
	}
}

func TestFlagsReadLocalServiceSettings(t *testing.T) {
	// Arrange
	previousFlags, previousArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = previousFlags, previousArgs })
	flag.CommandLine = flag.NewFlagSet("factoryd", flag.ContinueOnError)
	os.Args = []string{"factoryd", "--state-dir", "/tmp/state", "--listen", "127.0.0.1:7777", "--max-scratch-bytes", "123"}
	// Act
	s := flags()
	// Assert
	if s.stateDir != "/tmp/state" || s.listen != "127.0.0.1:7777" || s.maxScratch != 123 {
		t.Fatalf("settings=%+v", s)
	}
}

func TestRunRefusesIncompleteConfiguration(t *testing.T) {
	// Arrange
	previousFlags, previousArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = previousFlags, previousArgs })
	flag.CommandLine = flag.NewFlagSet("factoryd", flag.ContinueOnError)
	os.Args = []string{"factoryd"}
	// Act
	err := run()
	// Assert
	if err == nil {
		t.Fatal("incomplete configuration accepted")
	}
}

func TestRunReportsUnavailableReaderKey(t *testing.T) {
	// Arrange
	previousFlags, previousArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = previousFlags, previousArgs })
	flag.CommandLine = flag.NewFlagSet("factoryd", flag.ContinueOnError)
	root := privateTestDir(t)
	os.Args = []string{"factoryd", "--state-dir", root, "--listen", "127.0.0.1:0", "--launcher-bin", filepath.Join(root, "launcher"), "--reader-app-id", "1", "--reader-key-file", filepath.Join(root, "missing"), "--model-key", "projects/test/secrets/model", "--worker-image", "example/worker", "--worker-digest", "sha256:" + strings.Repeat("a", 64), "--worker-service-account", "worker@example.invalid", "--agent-model", "fixture"}
	// Act
	err := run()
	// Assert
	if err == nil || !strings.Contains(err.Error(), "reader app") {
		t.Fatalf("error=%v", err)
	}
}

func TestNewItemIDIsDistinctAndValid(t *testing.T) {
	// Arrange
	first := newItemID()
	// Act
	second := newItemID()
	// Assert
	if first == second || !strings.HasPrefix(first, "item-") || len(first) != 29 {
		t.Fatalf("ids %q %q", first, second)
	}
}

func TestBuildServiceFailsOnInvalidProductionKey(t *testing.T) {
	// Arrange
	s := validSettings()
	s.readerKey = filepath.Join(privateTestDir(t), "missing")
	// Act
	_, err := buildService(s, nil)
	// Assert
	if err == nil {
		t.Fatal("missing reader key accepted")
	}
}

func TestServePropagatesBuilderFailure(t *testing.T) {
	// Arrange
	s := validSettings()
	s.stateDir = privateTestDir(t)
	errBuilder := errors.New("builder failed")
	// Act
	err := serveWithBuilder(context.Background(), s, func(_ settings, _ *core.LocalObjects) (*core.Service, error) { return nil, errBuilder })
	// Assert
	if !errors.Is(err, errBuilder) {
		t.Fatalf("error=%v", err)
	}
}

func TestServeRefusesInvalidLauncherAndListenAddress(t *testing.T) {
	// Arrange
	s := validSettings()
	s.stateDir = privateTestDir(t)
	build := func(s settings, _ *core.LocalObjects) (*core.Service, error) {
		return core.OpenLocalService(s.stateDir, 1<<20, nil, nil, &controller.Controller{})
	}
	// Act
	s.launcher = filepath.Join(s.stateDir, "missing")
	launcherErr := serveWithBuilder(context.Background(), s, build)
	s.launcher = filepath.Join(s.stateDir, "launcher")
	if err := os.WriteFile(s.launcher, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s.listen = "invalid"
	listenErr := serveWithBuilder(context.Background(), s, build)
	// Assert
	if launcherErr == nil || listenErr == nil {
		t.Fatalf("launcher=%v listen=%v", launcherErr, listenErr)
	}
}

func TestServeRejectsInvalidStateDirectory(t *testing.T) {
	// Arrange
	s := validSettings()
	s.stateDir = filepath.Join(privateTestDir(t), "file")
	if err := os.WriteFile(s.stateDir, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	err := serveWithBuilder(context.Background(), s, buildService)
	// Assert
	if err == nil {
		t.Fatal("file accepted as state directory")
	}
}

func TestServeRejectsArtifactPathThatIsAFile(t *testing.T) {
	// Arrange
	s := validSettings()
	s.stateDir = privateTestDir(t)
	if err := os.WriteFile(filepath.Join(s.stateDir, "artifacts"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	err := serveWithBuilder(context.Background(), s, buildService)
	// Assert
	if err == nil {
		t.Fatal("file accepted as artifact directory")
	}
}

func TestBuildServiceRejectsMalformedProfile(t *testing.T) {
	// Arrange
	s := validSettings()
	s.profile = filepath.Join(privateTestDir(t), "profile.json")
	if err := os.WriteFile(s.profile, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	reader := github.NewFakeReader()
	deps := serviceDeps{reader: reader, evidence: reader, bundler: credentials.NewFakeBundler(), keys: credentials.NewFakeModelKeys()}
	// Act
	_, err := buildServiceWithDeps(s, nil, deps)
	// Assert
	if err == nil {
		t.Fatal("malformed profile accepted")
	}
}

func TestServeStopsOnCancelledContext(t *testing.T) {
	// Arrange
	s := validSettings()
	s.stateDir = privateTestDir(t)
	s.launcher = filepath.Join(s.stateDir, "launcher")
	if err := os.WriteFile(s.launcher, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.listen = l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serveWithBuilder(ctx, s, func(s settings, _ *core.LocalObjects) (*core.Service, error) {
			return core.OpenLocalService(s.stateDir, 1<<20, nil, nil, &controller.Controller{})
		})
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("invalid controller accepted")
		}
		return
	case <-time.After(100 * time.Millisecond):
	}
	// Act
	cancel()
	err = <-done
	// Assert
	if err == nil {
		t.Fatal("invalid controller unexpectedly served")
	}
}

func TestSettingsAcceptLoopback(t *testing.T) {
	// Arrange
	s := validSettings()

	// Act
	err := s.validate()

	// Assert
	if err != nil {
		t.Fatal(err)
	}
}

func TestSettingsRejectPublicListenAddress(t *testing.T) {
	// Arrange
	s := validSettings()
	s.listen = "0.0.0.0:8080"

	// Act
	err := s.validate()

	// Assert
	if err == nil {
		t.Fatal("public listen address accepted")
	}
}

func TestSettingsRejectRelativeStateDirectory(t *testing.T) {
	// Arrange
	s := validSettings()
	s.stateDir = "relative"

	// Act
	err := s.validate()

	// Assert
	if err == nil {
		t.Fatal("relative state directory accepted")
	}
}

func TestSettingsRejectUnboundedScratch(t *testing.T) {
	// Arrange
	s := validSettings()
	s.maxScratch = 0

	// Act
	err := s.validate()

	// Assert
	if err == nil {
		t.Fatal("zero scratch budget accepted")
	}
}

func TestBuildServiceRejectsMissingInjectedDependencies(t *testing.T) {
	// Arrange
	s := validSettings()

	// Act
	_, err := buildServiceWithDeps(s, nil, serviceDeps{})

	// Assert
	if err == nil || !strings.Contains(err.Error(), "missing service dependency") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestProductionDependenciesRejectUnreadableReaderKey(t *testing.T) {
	// Arrange
	s := validSettings()
	s.readerKey = filepath.Join(privateTestDir(t), "missing")
	// Act
	_, err := productionDeps(s)
	// Assert
	if err == nil || !strings.Contains(err.Error(), "reader app") {
		t.Fatalf("error=%v", err)
	}
}

func TestProductionDependenciesLoadReaderKey(t *testing.T) {
	// Arrange
	s := validSettings()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s.readerKey = filepath.Join(privateTestDir(t), "reader.pem")
	if err := os.WriteFile(s.readerKey, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	deps, err := productionDeps(s)
	// Assert
	if err != nil || deps.reader == nil || deps.bundler == nil || deps.keys == nil {
		t.Fatalf("deps=%+v error=%v", deps, err)
	}
}

func TestBuildServiceRejectsMissingInputs(t *testing.T) {
	for _, missing := range []string{"profile", "spec", "rubric", "target-allowlist"} {
		t.Run(missing, func(t *testing.T) {
			// Arrange
			root := privateTestDir(t)
			s := validSettings()
			s.stateDir = root
			s.profile = filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), "infra/profiles/standard-v1.json")
			s.spec, s.rubric = filepath.Join(root, "spec"), filepath.Join(root, "rubric")
			s.targetAllowlist = writeDaemonAllowlist(t, root)
			if err := os.WriteFile(s.spec, []byte("spec"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.rubric, []byte("rubric"), 0600); err != nil {
				t.Fatal(err)
			}
			switch missing {
			case "profile":
				s.profile = filepath.Join(root, "missing")
			case "spec":
				s.spec = filepath.Join(root, "missing")
			case "rubric":
				s.rubric = filepath.Join(root, "missing")
			case "target-allowlist":
				s.targetAllowlist = ""
			}
			reader := github.NewFakeReader()
			deps := serviceDeps{reader: reader, evidence: reader, bundler: credentials.NewFakeBundler(), keys: credentials.NewFakeModelKeys()}
			// Act
			_, err := buildServiceWithDeps(s, nil, deps)
			// Assert
			if err == nil {
				t.Fatal("missing input accepted")
			}
		})
	}
}

func TestBuildServiceOpensLocalStoreWithInjectedAdapters(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	s := validSettings()
	s.stateDir = root
	s.profile = filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), "infra/profiles/standard-v1.json")
	s.spec, s.rubric = filepath.Join(root, "spec"), filepath.Join(root, "rubric")
	s.targetAllowlist = writeDaemonAllowlist(t, root)
	if err := os.WriteFile(s.spec, []byte("spec"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.rubric, []byte("rubric"), 0600); err != nil {
		t.Fatal(err)
	}
	reader := github.NewFakeReader()
	deps := serviceDeps{reader: reader, evidence: reader, bundler: credentials.NewFakeBundler(), keys: credentials.NewFakeModelKeys()}
	// Act
	service, err := buildServiceWithDeps(s, nil, deps)
	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeDaemonAllowlist(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(root, "target-policies.json")
	data := `{"targets":[{"repository":"example-org/software-factory","pinned_commit":"` + strings.Repeat("a", 40) +
		`","config_sha256":"` + strings.Repeat("b", 64) + `","declared_gates":[{"gate":"formatting","command":"prek run --all-files go-format"}]}]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPodmanStartupRefusesUnresolvedLocalAttempt(t *testing.T) {
	root := privateTestDir(t)
	state, err := store.NewFile(filepath.Join(root, "state"), 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(context.Background(), "local-attempts/job-1", []byte(`{"state":"running"}`), 0); err != nil {
		t.Fatal(err)
	}
	s := validSettings()
	s.stateDir = root
	s.executor = "podman"
	err = serveWithBuilder(context.Background(), s, func(_ settings, _ *core.LocalObjects) (*core.Service, error) {
		return core.OpenPodmanService(root, 128<<20, nil, nil, &controller.Controller{})
	})
	if !errors.Is(err, core.ErrWorkerQuarantined) {
		t.Fatalf("err=%v", err)
	}
}
