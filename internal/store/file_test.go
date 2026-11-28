package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/store"
)

func TestFileStorePersistsAcrossReopen(t *testing.T) {
	// Arrange
	root := t.TempDir()
	first, err := store.NewFile(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Put(context.Background(), "items/a", []byte("value"), 0); err != nil {
		t.Fatal(err)
	}
	second, err := store.NewFile(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	data, _, err := second.Get(context.Background(), "items/a")

	// Assert
	if err != nil || string(data) != "value" {
		t.Fatalf("reopened value=%q err=%v", data, err)
	}
}

func TestFileStoreRejectsInvalidSnapshot(t *testing.T) {
	for _, content := range []string{"{", "null", strings.Repeat("x", 1025)} {
		t.Run(content[:1], func(t *testing.T) {
			// Arrange
			root := t.TempDir()
			s, err := store.NewFile(root, 1024)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "objects.json"), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			// Act
			_, _, err = s.Get(context.Background(), "item")
			// Assert
			if err == nil {
				t.Fatal("invalid snapshot accepted")
			}
		})
	}
}

func TestFileStoreRejectsSnapshotOverLimitWithoutReplacingData(t *testing.T) {
	// Arrange
	s, err := store.NewFile(t.TempDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), "a", []byte("kept"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	_, writeErr := s.Put(context.Background(), "b", []byte(strings.Repeat("x", 90)), 0)
	data, _, readErr := s.Get(context.Background(), "a")
	// Assert
	if writeErr == nil || readErr != nil || string(data) != "kept" {
		t.Fatalf("write=%v read=%v data=%q", writeErr, readErr, data)
	}
}

func TestFileStoreHonorsCancelledContext(t *testing.T) {
	// Arrange
	s, err := store.NewFile(t.TempDir(), 1024)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Act
	_, err = s.Put(ctx, "item", []byte("value"), 0)
	// Assert
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("write returned %v", err)
	}
}

func TestFileStoreRejectsStaleDeleteWithoutRemovingValue(t *testing.T) {
	// Arrange
	s, err := store.NewFile(t.TempDir(), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), "item", []byte("value"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = s.Delete(context.Background(), "item", 2)
	data, _, readErr := s.Get(context.Background(), "item")
	// Assert
	if !errors.Is(err, store.ErrPreconditionFailed) || readErr != nil || string(data) != "value" {
		t.Fatalf("delete=%v read=%v data=%q", err, readErr, data)
	}
}

func TestFileStoreRejectsInvalidSizeAndOversizedObject(t *testing.T) {
	// Arrange
	_, invalidErr := store.NewFile(t.TempDir(), 0)
	s, err := store.NewFile(t.TempDir(), 64)
	if err != nil {
		t.Fatal(err)
	}
	// Act
	_, objectErr := s.Put(context.Background(), "item", make([]byte, 65), 0)
	// Assert
	if invalidErr == nil || objectErr == nil {
		t.Fatalf("limit=%v object=%v", invalidErr, objectErr)
	}
}

func TestFileStoreRejectsInvalidGenerationReads(t *testing.T) {
	// Arrange
	s, err := store.NewFile(t.TempDir(), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), "item", []byte("value"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	_, invalidErr := s.GetGeneration(context.Background(), "item", 0)
	_, staleErr := s.GetGeneration(context.Background(), "item", 2)
	// Assert
	if !errors.Is(invalidErr, store.ErrInvalidGeneration) || !errors.Is(staleErr, store.ErrNotFound) {
		t.Fatalf("invalid=%v stale=%v", invalidErr, staleErr)
	}
}

func TestFileStoreRejectsStaleGeneration(t *testing.T) {
	// Arrange
	s, err := store.NewFile(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), "items/a", []byte("first"), 0); err != nil {
		t.Fatal(err)
	}

	// Act
	_, err = s.Put(context.Background(), "items/a", []byte("second"), 0)

	// Assert
	if !errors.Is(err, store.ErrPreconditionFailed) {
		t.Fatalf("stale write returned %v", err)
	}
}
