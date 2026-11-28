package procrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func fakeCgroup(t *testing.T, dir, populated string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"cgroup.kill": "", "cgroup.procs": "", "cgroup.events": "populated " + populated + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCgroupTeardownRemovesNestedGroups(t *testing.T) {
	// Arrange
	root := filepath.Join(t.TempDir(), "attempt")
	child := filepath.Join(root, "child")
	fakeCgroup(t, root, "0")
	fakeCgroup(t, child, "0")
	var removed []string
	verify := func(string) error { return nil }
	remove := func(dir string) error {
		data, err := os.ReadFile(filepath.Join(dir, "cgroup.kill"))
		if err != nil {
			return err
		}
		if string(data) != "1\n" {
			return errors.New("cgroup.kill was not written")
		}
		removed = append(removed, dir)
		for _, name := range []string{"cgroup.kill", "cgroup.procs", "cgroup.events"} {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
		return os.Remove(dir)
	}
	// Act
	err := terminateAndRemoveCgroup(context.Background(), root, verify, remove)
	// Assert
	if err != nil || !reflect.DeepEqual(removed, []string{child, root}) {
		t.Fatalf("err=%v order=%v", err, removed)
	}
}

func TestCgroupTeardownPreservesPopulatedSubtree(t *testing.T) {
	// Arrange
	root := filepath.Join(t.TempDir(), "attempt")
	fakeCgroup(t, root, "0")
	fakeCgroup(t, filepath.Join(root, "child"), "1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	// Act
	err := terminateAndRemoveCgroup(ctx, root, func(string) error { return nil }, os.Remove)
	_, statErr := os.Stat(root)
	// Assert
	if !errors.Is(err, context.DeadlineExceeded) || statErr != nil {
		t.Fatalf("err=%v stat=%v", err, statErr)
	}
}

func TestCgroupTeardownRejectsUnsafePaths(t *testing.T) {
	// Arrange
	root := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	// Act / Assert
	for _, path := range []string{"", "relative", "/", link} {
		if err := TerminateAndRemoveCgroup(context.Background(), path); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
}

func TestCgroupTeardownMissingIsIdempotent(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "missing")
	// Act
	err := TerminateAndRemoveCgroup(context.Background(), path)
	// Assert
	if err != nil {
		t.Fatal(err)
	}
}

func TestCgroupTeardownRejectsNonCgroupFilesystem(t *testing.T) {
	// Arrange
	root := t.TempDir()
	// Act
	err := TerminateAndRemoveCgroup(context.Background(), root)
	// Assert
	if err == nil {
		t.Fatal("ordinary filesystem accepted")
	}
}

func TestCgroupTeardownWaitsForPopulatedProcs(t *testing.T) {
	// Arrange
	root := filepath.Join(t.TempDir(), "attempt")
	fakeCgroup(t, root, "0")
	if err := os.WriteFile(filepath.Join(root, "cgroup.procs"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	// Act
	err := terminateAndRemoveCgroup(ctx, root, func(string) error { return nil }, os.Remove)
	// Assert
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error=%v", err)
	}
}
