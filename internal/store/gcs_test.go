package store

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// Table over the client errors the adapter can see. A new status must be
// classified here before the adapter maps it.
func TestMapErrorClassifiesClientErrors(t *testing.T) {
	// Arrange
	plain := errors.New("dial tcp: connection refused")
	cases := []struct {
		name string
		in   error
		want error // sentinel the result must satisfy errors.Is for; nil = nil
		wrap bool  // the original error stays reachable
	}{
		{name: "nil", in: nil, want: nil},
		{name: "object does not exist", in: storage.ErrObjectNotExist, want: ErrNotFound},
		{name: "wrapped object does not exist", in: fmt.Errorf("get: %w", storage.ErrObjectNotExist), want: ErrNotFound},
		{name: "404", in: &googleapi.Error{Code: http.StatusNotFound}, want: ErrNotFound},
		{name: "412", in: &googleapi.Error{Code: http.StatusPreconditionFailed}, want: ErrPreconditionFailed},
		{name: "wrapped 412", in: fmt.Errorf("put: %w", &googleapi.Error{Code: http.StatusPreconditionFailed}), want: ErrPreconditionFailed},
		{name: "403 is infrastructure", in: &googleapi.Error{Code: http.StatusForbidden}, wrap: true},
		{name: "500 is infrastructure", in: &googleapi.Error{Code: http.StatusInternalServerError}, wrap: true},
		{name: "transport error", in: plain, wrap: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			got := mapError(tc.in)

			// Assert
			switch {
			case tc.wrap && (!errors.Is(got, tc.in) || errors.Is(got, ErrNotFound) || errors.Is(got, ErrPreconditionFailed)):
				t.Fatalf("mapError(%v) = %v; want the input wrapped and no port sentinel", tc.in, got)
			case !tc.wrap && tc.want == nil && got != nil:
				t.Fatalf("mapError(nil) = %v", got)
			case !tc.wrap && tc.want != nil && got != tc.want:
				t.Fatalf("mapError(%v) = %v; want %v", tc.in, got, tc.want)
			}
		})
	}
}

func newFakeClient(t *testing.T) *storage.Client {
	t.Helper()
	srv := newFakeGCS().serve(t)
	client, err := storage.NewClient(context.Background(),
		option.WithEndpoint(srv.URL+"/storage/v1/"),
		option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// The adapter against the fake server: one fresh bucket per contract case.
func TestGCSContractAgainstFakeServer(t *testing.T) {
	client := newFakeClient(t)
	n := 0
	RunContractTests(t, func() Store {
		n++
		return NewGCS(client, fmt.Sprintf("bucket-%d", n))
	})
}

// Every operation surfaces an infrastructure error as neither ErrNotFound
// nor ErrPreconditionFailed.
func TestGCSInfrastructureErrorsAreNotMappedToPortErrors(t *testing.T) {
	// Arrange
	ctx := context.Background()
	s := NewGCS(newFakeClient(t), failBucket)

	// Act
	_, _, getErr := s.Get(ctx, "x")
	_, putErr := s.Put(ctx, "x", []byte("x"), 0)
	delErr := s.Delete(ctx, "x", 1)
	_, listErr := s.List(ctx, "")

	// Assert
	for name, err := range map[string]error{"get": getErr, "put": putErr, "delete": delErr, "list": listErr} {
		if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrPreconditionFailed) {
			t.Fatalf("%s: %v; want an unmapped infrastructure error", name, err)
		}
	}
}

// prefixed scopes a Store to one name prefix so a shared real bucket can
// host every contract case without collisions.
type prefixed struct {
	Store
	prefix string
}

func (p prefixed) Get(ctx context.Context, name string) ([]byte, int64, error) {
	return p.Store.Get(ctx, p.prefix+name)
}

func (p prefixed) GetGeneration(ctx context.Context, name string, generation int64) ([]byte, error) {
	return p.Store.GetGeneration(ctx, p.prefix+name, generation)
}

func (p prefixed) Put(ctx context.Context, name string, data []byte, ifGeneration int64) (int64, error) {
	return p.Store.Put(ctx, p.prefix+name, data, ifGeneration)
}

func (p prefixed) Delete(ctx context.Context, name string, ifGeneration int64) error {
	return p.Store.Delete(ctx, p.prefix+name, ifGeneration)
}

func (p prefixed) List(ctx context.Context, prefix string) ([]string, error) {
	names, err := p.Store.List(ctx, p.prefix+prefix)
	for i, name := range names {
		names[i] = strings.TrimPrefix(name, p.prefix)
	}
	return names, err
}

// The adapter against a real bucket. Needs Application Default Credentials
// with object admin on FACTORY_STORE_TEST_BUCKET; CI has neither and skips.
// Objects are written under contract-test/<run>/ and left for the bucket's
// lifecycle rule.
func TestGCSContractAgainstBucket(t *testing.T) {
	bucket := os.Getenv("FACTORY_STORE_TEST_BUCKET")
	if bucket == "" {
		t.Skip("set FACTORY_STORE_TEST_BUCKET to a bucket the caller's ADC may write to run the GCS contract test")
	}
	client, err := storage.NewClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	run := fmt.Sprintf("contract-test/%d/", time.Now().UnixNano())
	n := 0
	RunContractTests(t, func() Store {
		n++
		return prefixed{Store: NewGCS(client, bucket), prefix: fmt.Sprintf("%s%d/", run, n)}
	})
}

// Get refuses an object above the read bound instead of reading it whole;
// at the bound it reads normally, and the default bound is 64 MiB.
func TestGCSGetIsBounded(t *testing.T) {
	// Arrange
	ctx := context.Background()
	s := NewGCS(newFakeClient(t), "bounded")
	if _, err := s.Put(ctx, "big", []byte("12345"), 0); err != nil {
		t.Fatal(err)
	}
	s.MaxReadBytes = 4
	atBound := NewGCS(newFakeClient(t), "bounded-ok")
	atBound.MaxReadBytes = 5
	if _, err := atBound.Put(ctx, "ok", []byte("12345"), 0); err != nil {
		t.Fatal(err)
	}

	// Act
	data, gen, err := s.Get(ctx, "big")
	okData, _, okErr := atBound.Get(ctx, "ok")

	// Assert
	if !errors.Is(err, ErrTooLarge) || data != nil || gen != 0 || errors.Is(err, ErrNotFound) {
		t.Fatalf("over the bound: %q %d %v", data, gen, err)
	}
	if okErr != nil || string(okData) != "12345" {
		t.Fatalf("at the bound: %q %v", okData, okErr)
	}
	if (&GCS{}).maxRead() != 64<<20 {
		t.Fatal("default read bound is not 64 MiB")
	}
}
