// Package store is the compare-and-swap object store port of the factory.
//
// Every durable record (specs/002-single-worker-batch-pilot/data-model.md,
// *Records*) is one object changed only by a write conditioned on the
// object generation. The port exposes exactly that: Get returns the data and
// its generation; Put and Delete take the generation the caller last saw and
// fail with ErrPreconditionFailed when the object moved. Generation 0 means
// "absent": a Put with ifGeneration 0 is create-only.
//
// Two implementations exist: Memory (the fake, used by every unit test) and
// GCS (the adapter over Cloud Storage). Both pass RunContractTests.
package store

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// ErrNotFound is returned by Get and Delete when no object has the name.
var ErrNotFound = errors.New("store: object not found")

// ErrInvalidGeneration is returned by GetGeneration for a generation that
// is not positive: 0 is "absent" for Put and "unconditional" for Delete,
// never a wildcard for a read.
var ErrInvalidGeneration = errors.New("store: generation must be positive")

// ErrPreconditionFailed is returned by Put and Delete when the object's
// current generation differs from ifGeneration. The returned error is a
// *PreconditionError, so errors.As yields the actual generation.
var ErrPreconditionFailed = errors.New("store: generation precondition failed")

// PreconditionError is the ErrPreconditionFailed returned by Put and Delete.
// Actual is the object's generation at the time of the attempt, 0 when the
// object was absent.
type PreconditionError struct {
	Name     string
	Expected int64
	Actual   int64
}

func (e *PreconditionError) Error() string {
	return fmt.Sprintf("%v: %s expected generation %d, actual %d", ErrPreconditionFailed, e.Name, e.Expected, e.Actual)
}

// Unwrap makes errors.Is(err, ErrPreconditionFailed) true.
func (e *PreconditionError) Unwrap() error { return ErrPreconditionFailed }

// ActualGeneration returns the generation a failed precondition observed.
// ok is false when err is not a precondition failure.
func ActualGeneration(err error) (actual int64, ok bool) {
	var pe *PreconditionError
	if !errors.As(err, &pe) {
		return 0, false
	}
	return pe.Actual, true
}

// Store is the compare-and-swap object store port.
//
// Generations are positive and strictly increase for one name across every
// successful Put, including a Put that re-creates a deleted name, so a stale
// generation never matches again.
type Store interface {
	// Get returns the object's data and generation. Absent: ErrNotFound and
	// generation 0.
	Get(ctx context.Context, name string) (data []byte, generation int64, err error)

	// GetGeneration returns the data of exactly that generation of name. It
	// never returns another generation's data: when that generation is not
	// the live object (replaced, deleted, or never written) the result is
	// ErrNotFound, even if the live object has the same bytes. A generation
	// that is not positive is ErrInvalidGeneration.
	GetGeneration(ctx context.Context, name string, generation int64) ([]byte, error)

	// Put writes data. ifGeneration 0 creates only (the object must be
	// absent); any other value replaces only if it equals the current
	// generation. On mismatch it returns a *PreconditionError wrapping
	// ErrPreconditionFailed, whose Actual is the current generation (0 if
	// absent). On success it returns the new generation.
	Put(ctx context.Context, name string, data []byte, ifGeneration int64) (newGeneration int64, err error)

	// Delete removes the object. ifGeneration 0 deletes unconditionally; any
	// other value deletes only if it equals the current generation
	// (*PreconditionError otherwise). Absent: ErrNotFound.
	Delete(ctx context.Context, name string, ifGeneration int64) error

	// List returns the names with the prefix, in lexical order.
	List(ctx context.Context, prefix string) ([]string, error)
}

// Streamer is a Store that writes an object from a reader. GCS sends the
// reader through its upload in bounded chunks, so an object larger than
// memory (a source bundle) is never held whole; Memory reads it in.
type Streamer interface {
	// PutFrom is Put with the data read from r. A read error aborts the
	// write: nothing is created or replaced.
	PutFrom(ctx context.Context, name string, r io.Reader, ifGeneration int64) (newGeneration int64, err error)
}

// PutFrom writes r to name with Put's precondition semantics, streaming
// when s is a Streamer and otherwise reading r into memory for Put (a
// wrapper of a Store, such as a test's hooked store, keeps its hooks).
func PutFrom(ctx context.Context, s Store, name string, r io.Reader, ifGeneration int64) (int64, error) {
	if streamer, ok := s.(Streamer); ok {
		return streamer.PutFrom(ctx, name, r, ifGeneration)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return 0, fmt.Errorf("store: read %s: %w", name, err)
	}
	return s.Put(ctx, name, data, ifGeneration)
}
