package core

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestStoreRootRejectsSecondOwner(t *testing.T) {
	// Arrange
	root := t.TempDir()
	owner, err := LockStoreRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()

	// Act
	_, err = LockStoreRoot(root)

	// Assert
	if !errors.Is(err, ErrStoreOwned) {
		t.Fatalf("second owner: %v", err)
	}
}

func TestStoreRootRejectsInvalidOrMissingDirectory(t *testing.T) {
	// Arrange
	missing := filepath.Join(t.TempDir(), "missing")
	// Act
	_, relativeErr := LockStoreRoot("relative")
	_, missingErr := LockStoreRoot(missing)
	// Assert
	if relativeErr == nil || missingErr == nil {
		t.Fatalf("relative=%v missing=%v", relativeErr, missingErr)
	}
}

func TestStoreRootCanBeReacquiredAfterRelease(t *testing.T) {
	// Arrange
	root := t.TempDir()
	owner, err := LockStoreRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}

	// Act
	replacement, err := LockStoreRoot(root)
	if err == nil {
		defer replacement.Close()
	}

	// Assert
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
}

func TestStoreRootRejectsOtherProcess(t *testing.T) {
	// Arrange
	if root := os.Getenv("FACTORY_LOCK_TEST_ROOT"); root != "" {
		owner, err := LockStoreRoot(root)
		if err == nil {
			_ = owner.Close()
		}
		if !errors.Is(err, ErrStoreOwned) {
			t.Fatalf("other process lock: %v", err)
		}
		return
	}
	root := t.TempDir()
	owner, err := LockStoreRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStoreRootRejectsOtherProcess$")
	cmd.Env = append(os.Environ(), "FACTORY_LOCK_TEST_ROOT="+root)

	// Act
	output, err := cmd.CombinedOutput()

	// Assert
	if err != nil {
		t.Fatalf("lock helper: %v: %s", err, output)
	}
}
