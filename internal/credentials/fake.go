package credentials

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// FakeSigner produces deterministic URLs,
// `https://signed.example/<object>?exp=<unix>`, and records every signing.
type FakeSigner struct {
	mu sync.Mutex
	// Err, when set, is returned by every SignedURL, or only by signings
	// of objects with the FailSuffix when that is set too.
	Err        error
	FailSuffix string
	// Signed records (object, method) pairs in order.
	Signed []SignedRecord
}

// SignedRecord is one signing the fake performed.
type SignedRecord struct {
	Object, Method string
	Expiry         time.Time
}

// SignedURL implements Signer.
func (f *FakeSigner) SignedURL(object, method string, expiry time.Time) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil && (f.FailSuffix == "" || strings.HasSuffix(object, f.FailSuffix)) {
		return "", f.Err
	}
	f.Signed = append(f.Signed, SignedRecord{Object: object, Method: method, Expiry: expiry})
	return fmt.Sprintf("https://signed.example/%s?exp=%d", object, expiry.Unix()), nil
}

// FakeBundler serves bundles from a map keyed by `repository@sha`.
type FakeBundler struct {
	// Bundles maps BundleKey(repository, sha) to bundle bytes.
	Bundles map[string][]byte
	// Err, when set, is returned by every Bundle.
	Err error
}

// BundleKey is the FakeBundler map key.
func BundleKey(repository, sha string) string { return repository + "@" + sha }

// NewFakeBundler returns an empty FakeBundler.
func NewFakeBundler() *FakeBundler { return &FakeBundler{Bundles: map[string][]byte{}} }

// Bundle implements SourceBundler. An unknown commit is an error, as the
// reader App would report.
func (f *FakeBundler) Bundle(_ context.Context, repository, sha string) (io.ReadCloser, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	b, ok := f.Bundles[BundleKey(repository, sha)]
	if !ok {
		return nil, fmt.Errorf("fake bundler: no bundle for %s", BundleKey(repository, sha))
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), b...))), nil
}

// FakeModelKeys mints predictable child keys and tracks revocations.
type FakeModelKeys struct {
	mu   sync.Mutex
	next int
	keys map[string]MintedKey
	// MintErr, when set, is returned by MintChild; RevokeErr by Revoke.
	MintErr, RevokeErr error
}

// MintedKey is what the fake remembers about one child key.
type MintedKey struct {
	Parent       string
	CreditMicros int64
	TTL          time.Duration
	Revoked      bool
}

// NewFakeModelKeys returns an empty FakeModelKeys.
func NewFakeModelKeys() *FakeModelKeys { return &FakeModelKeys{keys: map[string]MintedKey{}} }

// MintChild implements ModelKeys. Keys are `child-key-<n>`, IDs
// `child-<n>`.
func (f *FakeModelKeys) MintChild(_ context.Context, parentSecret string, creditMicros int64, ttl time.Duration) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.MintErr != nil {
		return "", "", f.MintErr
	}
	f.next++
	id := fmt.Sprintf("child-%d", f.next)
	f.keys[id] = MintedKey{Parent: parentSecret, CreditMicros: creditMicros, TTL: ttl}
	return fmt.Sprintf("child-key-%d", f.next), id, nil
}

// Revoke implements ModelKeys.
func (f *FakeModelKeys) Revoke(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.RevokeErr != nil {
		return f.RevokeErr
	}
	k, ok := f.keys[id]
	if ok {
		k.Revoked = true
		f.keys[id] = k
	}
	return nil
}

// Key returns what was minted under id.
func (f *FakeModelKeys) Key(id string) (MintedKey, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.keys[id]
	return k, ok
}

// Live returns the IDs of keys minted and not revoked, sorted.
func (f *FakeModelKeys) Live() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id, k := range f.keys {
		if !k.Revoked {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// FakeTenants serves trailer policies from a map keyed by owner; an absent
// owner is an error, as a missing tenant file would be.
type FakeTenants map[string]TenantTrailers

// Trailers implements Tenants.
func (f FakeTenants) Trailers(owner string) (TenantTrailers, error) {
	t, ok := f[owner]
	if !ok {
		return TenantTrailers{}, fmt.Errorf("fake tenants: no policy for %q", owner)
	}
	return t, nil
}
