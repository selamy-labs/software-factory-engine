package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunRejectsMissingProfile(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	// Act
	err := run(context.Background(), root, "127.0.0.1:0", "", "", "", filepath.Join(root, "missing"))
	// Assert
	if !os.IsNotExist(err) {
		t.Fatalf("error=%v", err)
	}
}

func TestRunServesAndStopsWhenCancelled(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	profile := filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), "infra/profiles/standard-v1.json")
	bundle := filepath.Join(root, "source.bundle")
	launcher := filepath.Join(root, "launcher")
	if err := os.WriteFile(bundle, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, root, address, launcher, bundle, "0123456789abcdef0123456789abcdef01234567", profile)
	}()
	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		conn, dialErr := net.DialTimeout("tcp", address, 50*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("daemon did not start")
	}
	// Act
	cancel()
	err = <-done
	// Assert
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v", err)
	}
}

func TestRunRejectsInvalidProfile(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	profile := filepath.Join(root, "profile.json")
	if err := os.WriteFile(profile, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	err := run(context.Background(), root, "127.0.0.1:0", "", "", "", profile)
	// Assert
	if err == nil {
		t.Fatal("invalid profile accepted")
	}
}

func TestRunRejectsMissingBundle(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	profile := filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), "infra/profiles/standard-v1.json")
	// Act
	err := run(context.Background(), root, "127.0.0.1:0", "", filepath.Join(root, "missing"), "", profile)
	// Assert
	if !os.IsNotExist(err) {
		t.Fatalf("error=%v", err)
	}
}

func TestRunRejectsInvalidLauncherAndListener(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	profile := filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), "infra/profiles/standard-v1.json")
	bundle := filepath.Join(root, "bundle")
	if err := os.WriteFile(bundle, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "a"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "b"), 0700); err != nil {
		t.Fatal(err)
	}
	// Act
	launcherErr := run(context.Background(), filepath.Join(root, "a"), "127.0.0.1:0", "/missing/launcher", bundle, "0123456789abcdef0123456789abcdef01234567", profile)
	launcher := filepath.Join(root, "launcher")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	listenerErr := run(context.Background(), filepath.Join(root, "b"), "not an address", launcher, bundle, "0123456789abcdef0123456789abcdef01234567", profile)
	// Assert
	if launcherErr == nil || listenerErr == nil {
		t.Fatalf("launcher=%v listener=%v", launcherErr, listenerErr)
	}
}

func TestRunRejectsInvalidArtifactStore(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	profile := filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), "infra/profiles/standard-v1.json")
	bundle := filepath.Join(root, "bundle")
	if err := os.WriteFile(bundle, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "artifacts"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	err := run(context.Background(), root, "127.0.0.1:0", "", bundle, "", profile)
	// Assert
	if err == nil {
		t.Fatal("invalid artifact store accepted")
	}
}

func TestRunRejectsCorruptDurableState(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	profile := filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), "infra/profiles/standard-v1.json")
	bundle := filepath.Join(root, "bundle")
	if err := os.WriteFile(bundle, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "state"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "state", "objects.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	err := run(context.Background(), root, "127.0.0.1:0", "", bundle, "", profile)
	// Assert
	if err == nil {
		t.Fatal("corrupt state accepted")
	}
}

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFixtureReleaseRejectsUnavailableState(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	if err := os.WriteFile(filepath.Join(root, "state"), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	err := enableFixtureExecutor(context.Background(), nil, root, "unused")
	// Assert
	if err == nil {
		t.Fatal("executor enabled without durable release")
	}
}

func TestFixtureReleaseRejectsCanceledContext(t *testing.T) {
	// Arrange
	root := privateTestDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Act
	err := releaseFixture(ctx, root)
	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("release error=%v", err)
	}
}
