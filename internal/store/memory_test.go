package store

import (
	"context"
	"errors"
	"sync"
	"testing"

	"pgregory.net/rapid"
)

func TestMemoryContract(t *testing.T) {
	RunContractTests(t, func() Store { return NewMemory() })
}

// The fake's generations are a per-name counter, so the number of
// successful Puts on one key equals its final generation.
func TestPropertyMemoryGenerationCountsSuccesses(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		ctx := context.Background()
		s := NewMemory()
		attempts := rapid.IntRange(1, 32).Draw(rt, "attempts")
		var current, successes int64

		// Act
		for range attempts {
			expected := rapid.Int64Range(0, int64(attempts)).Draw(rt, "expected")
			if got, err := s.Put(ctx, "k", nil, expected); err == nil {
				successes++
				current = got
			}
		}

		// Assert
		if current != successes {
			rt.Fatalf("final generation %d; want %d successes", current, successes)
		}
	})
}

// Concurrent create-only Puts: exactly one wins, every loser sees the
// winner's generation.
func TestMemoryConcurrentCreateOnlyAdmitsOne(t *testing.T) {
	// Arrange
	ctx := context.Background()
	s := NewMemory()
	const writers = 32
	results := make([]error, writers)
	var wg sync.WaitGroup

	// Act
	for i := range writers {
		wg.Go(func() {
			_, results[i] = s.Put(ctx, "slot", []byte{byte(i)}, 0)
		})
	}
	wg.Wait()
	_, gen, _ := s.Get(ctx, "slot")

	// Assert
	wins := 0
	for _, err := range results {
		if err == nil {
			wins++
			continue
		}
		if actual, ok := ActualGeneration(err); !ok || actual != gen {
			t.Fatalf("loser saw %v; want precondition with actual %d", err, gen)
		}
	}
	if wins != 1 || gen != 1 {
		t.Fatalf("wins=%d gen=%d; want 1 and 1", wins, gen)
	}
}

// Concurrent read-modify-write loops: every writer eventually lands exactly
// once, so the final generation equals the number of writers.
func TestMemoryConcurrentCASLoopsAllLand(t *testing.T) {
	// Arrange
	ctx := context.Background()
	s := NewMemory()
	const writers = 16
	var wg sync.WaitGroup

	// Act
	for range writers {
		wg.Go(func() {
			for {
				_, gen, err := s.Get(ctx, "counter")
				if err != nil && !errors.Is(err, ErrNotFound) {
					return
				}
				if _, err := s.Put(ctx, "counter", nil, gen); err == nil {
					return
				}
			}
		})
	}
	wg.Wait()
	_, gen, err := s.Get(ctx, "counter")

	// Assert
	if err != nil || gen != writers {
		t.Fatalf("final generation %d (err %v); want %d", gen, err, writers)
	}
}

// Get hands out a copy: mutating it does not change the stored object.
func TestMemoryGetReturnsACopy(t *testing.T) {
	// Arrange
	ctx := context.Background()
	s := NewMemory()
	input := []byte("abc")
	if _, err := s.Put(ctx, "k", input, 0); err != nil {
		t.Fatal(err)
	}

	// Act
	input[0] = 'z'
	first, _, _ := s.Get(ctx, "k")
	first[1] = 'z'
	second, _, _ := s.Get(ctx, "k")

	// Assert
	if string(second) != "abc" {
		t.Fatalf("stored object changed to %q", second)
	}
}

func TestPreconditionErrorMessageAndUnwrap(t *testing.T) {
	// Arrange
	err := error(&PreconditionError{Name: "items/a", Expected: 3, Actual: 5})

	// Act
	actual, ok := ActualGeneration(err)
	_, plainOK := ActualGeneration(ErrNotFound)

	// Assert
	if !errors.Is(err, ErrPreconditionFailed) || !ok || actual != 5 || plainOK {
		t.Fatalf("errors.Is=%v actual=%d ok=%v plainOK=%v", errors.Is(err, ErrPreconditionFailed), actual, ok, plainOK)
	}
	if want := "store: generation precondition failed: items/a expected generation 3, actual 5"; err.Error() != want {
		t.Fatalf("message %q; want %q", err.Error(), want)
	}
}
