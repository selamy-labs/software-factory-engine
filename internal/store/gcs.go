package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

// GCS is the Store over one Cloud Storage bucket. Every write and delete
// carries a generation precondition (storage.Conditions), so the bucket
// itself enforces compare-and-swap; the adapter only maps the outcome.
type GCS struct {
	bucket *storage.BucketHandle
	// MaxReadBytes bounds what Get reads of one object; an object larger
	// than it is ErrTooLarge, never a partial read. Zero means
	// DefaultMaxReadBytes.
	MaxReadBytes int64
}

// DefaultMaxReadBytes bounds a Get: 64 MiB, far above any record or
// manifest the factory writes, and the bound on every object a worker may
// upload through a signed URL.
const DefaultMaxReadBytes = 64 << 20

// ErrTooLarge is returned by GCS.Get for an object above MaxReadBytes. It
// is an infrastructure error, neither ErrNotFound nor
// ErrPreconditionFailed.
var ErrTooLarge = errors.New("store: object exceeds the read bound")

func (g *GCS) maxRead() int64 {
	if g.MaxReadBytes <= 0 {
		return DefaultMaxReadBytes
	}
	return g.MaxReadBytes
}

// NewGCS returns a Store over bucket. The client's credentials decide what
// the store may do; the adapter adds no identity of its own.
func NewGCS(client *storage.Client, bucket string) *GCS {
	return &GCS{bucket: client.Bucket(bucket)}
}

// Get implements Store. It reads at most MaxReadBytes: an object whose
// stored size, or whose body, exceeds the bound is ErrTooLarge.
func (g *GCS) Get(ctx context.Context, name string) ([]byte, int64, error) {
	return g.read(ctx, g.bucket.Object(name), name)
}

// GetGeneration implements Store. The read names the generation, so the
// bucket serves exactly it or 404 (an overwritten or deleted generation is
// not the live object; the artifacts bucket is not versioned). The client
// does not expose the served generation (Reader.Attrs.Generation echoes the
// request), so the only independent check on the bytes is the caller's
// digest comparison (publisher.readBound).
func (g *GCS) GetGeneration(ctx context.Context, name string, generation int64) ([]byte, error) {
	if generation <= 0 {
		return nil, ErrInvalidGeneration
	}
	data, _, err := g.read(ctx, g.bucket.Object(name).Generation(generation), name)
	return data, err
}

// read is the bounded body read behind Get and GetGeneration.
func (g *GCS) read(ctx context.Context, obj *storage.ObjectHandle, name string) ([]byte, int64, error) {
	r, err := obj.NewReader(ctx)
	if err != nil {
		return nil, 0, mapError(err)
	}
	defer r.Close()
	limit := g.maxRead()
	if r.Attrs.Size > limit {
		return nil, 0, fmt.Errorf("%w: %s is %d bytes, bound %d", ErrTooLarge, name, r.Attrs.Size, limit)
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, 0, mapError(err)
	}
	if int64(len(data)) > limit {
		return nil, 0, fmt.Errorf("%w: %s exceeds %d bytes", ErrTooLarge, name, limit)
	}
	return data, r.Attrs.Generation, nil
}

// Put implements Store.
func (g *GCS) Put(ctx context.Context, name string, data []byte, ifGeneration int64) (int64, error) {
	return g.PutFrom(ctx, name, bytes.NewReader(data), ifGeneration)
}

// PutFrom implements Streamer. The client's writer buffers at most one
// chunk (storage.Writer.ChunkSize, 16 MiB by default) and uploads as it
// goes, so the object is never held whole. A read error cancels the upload
// before Close, so nothing is committed; a write error is reported by
// Close, which reports the outcome of the whole upload.
func (g *GCS) PutFrom(ctx context.Context, name string, r io.Reader, ifGeneration int64) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := g.bucket.Object(name).If(putConditions(ifGeneration)).NewWriter(ctx)
	src := &readErrors{r: r}
	if _, err := io.Copy(w, src); err != nil && src.err != nil {
		cancel()
		_ = w.Close()
		return 0, fmt.Errorf("store: read %s: %w", name, src.err)
	}
	if err := w.Close(); err != nil {
		return 0, g.withActual(ctx, name, ifGeneration, mapError(err))
	}
	return w.Attrs().Generation, nil
}

// readErrors remembers the error its reader returned, so PutFrom can tell
// a failed source from a failed upload.
type readErrors struct {
	r   io.Reader
	err error
}

func (e *readErrors) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		e.err = err
	}
	return n, err
}

// Delete implements Store.
func (g *GCS) Delete(ctx context.Context, name string, ifGeneration int64) error {
	obj := g.bucket.Object(name)
	if ifGeneration != 0 {
		obj = obj.If(storage.Conditions{GenerationMatch: ifGeneration})
	}
	err := g.withActual(ctx, name, ifGeneration, mapError(obj.Delete(ctx)))
	if actual, ok := ActualGeneration(err); ok && actual == 0 {
		return ErrNotFound
	}
	return err
}

// List implements Store.
func (g *GCS) List(ctx context.Context, prefix string) ([]string, error) {
	names := []string{}
	it := g.bucket.Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return names, nil
		}
		if err != nil {
			return nil, mapError(err)
		}
		names = append(names, attrs.Name)
	}
}

// putConditions is the precondition for a Put: create-only for generation
// 0, generation match otherwise.
func putConditions(ifGeneration int64) storage.Conditions {
	if ifGeneration == 0 {
		return storage.Conditions{DoesNotExist: true}
	}
	return storage.Conditions{GenerationMatch: ifGeneration}
}

// withActual turns a bare ErrPreconditionFailed into a *PreconditionError
// carrying the generation the bucket holds now (0 if absent). Cloud Storage
// does not report the actual generation in a 412, so it costs one metadata
// read; the value is informational and may itself be stale by the time the
// caller sees it. Other errors pass through unchanged.
func (g *GCS) withActual(ctx context.Context, name string, expected int64, err error) error {
	if !errors.Is(err, ErrPreconditionFailed) {
		return err
	}
	actual, aerr := g.generation(ctx, name)
	if aerr != nil {
		return aerr
	}
	return &PreconditionError{Name: name, Expected: expected, Actual: actual}
}

// generation returns the object's current generation, 0 when absent.
func (g *GCS) generation(ctx context.Context, name string) (int64, error) {
	attrs, err := g.bucket.Object(name).Attrs(ctx)
	err = mapError(err)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return attrs.Generation, nil
}

// statusErrors maps the HTTP statuses Cloud Storage uses for the port's two
// semantic outcomes. Every other status is an infrastructure error.
var statusErrors = map[int]error{
	http.StatusNotFound:           ErrNotFound,
	http.StatusPreconditionFailed: ErrPreconditionFailed,
}

// mapError maps a Cloud Storage client error to the port's errors. It is
// pure so it can be tested without a client.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, storage.ErrObjectNotExist) {
		return ErrNotFound
	}
	var gerr *googleapi.Error
	if errors.As(err, &gerr) {
		if mapped, ok := statusErrors[gerr.Code]; ok {
			return mapped
		}
	}
	return fmt.Errorf("store: gcs: %w", err)
}
