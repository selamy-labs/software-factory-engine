package store

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"pgregory.net/rapid"
)

// RunContractTests runs the Store contract against a fresh store from
// newStore for each case. Every implementation of the port runs it: the
// Memory fake in CI, the GCS adapter against a fake server in CI and against
// a real bucket when FACTORY_STORE_TEST_BUCKET is set.
func RunContractTests(t *testing.T, newStore func() Store) {
	t.Helper()
	cases := map[string]func(*testing.T, Store){
		"GetAbsentIsNotFoundWithGenerationZero":          contractGetAbsent,
		"CreateOnlyRefusesAnExistingObject":              contractCreateOnly,
		"ReplaceWithCurrentGenerationSucceeds":           contractReplace,
		"StaleGenerationIsRejectedWithActual":            contractStale,
		"ReplaceOfAbsentReportsActualZero":               contractReplaceAbsent,
		"DeleteHonoursGenerationPreconditions":           contractDelete,
		"DeleteAbsentIsNotFound":                         contractDeleteAbsent,
		"RecreatedObjectGetsAHigherGeneration":           contractRecreate,
		"ListReturnsPrefixMatchesInOrder":                contractList,
		"PropertyCASIsLinearizable":                      contractPropertyCAS,
		"PutFromStreamsWithPreconditions":                contractPutFrom,
		"PutFromAbortsOnAReadError":                      contractPutFromReadError,
		"ExactGenerationReadSelectsThatGeneration":       contractGetGeneration,
		"ExactGenerationReadOfAGoneGenerationIsNotFound": contractGetGenerationGone,
		"ExactGenerationReadRefusesZero":                 contractGetGenerationZero,
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) { run(t, newStore()) })
	}
}

func contractGetAbsent(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()

	// Act
	data, gen, err := s.Get(ctx, "items/absent")

	// Assert
	if !errors.Is(err, ErrNotFound) || gen != 0 || data != nil {
		t.Fatalf("Get absent = (%v, %d, %v); want (nil, 0, ErrNotFound)", data, gen, err)
	}
}

func contractCreateOnly(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	gen1, err := s.Put(ctx, "items/a", []byte("one"), 0)
	if err != nil || gen1 <= 0 {
		t.Fatalf("create: gen=%d err=%v", gen1, err)
	}

	// Act
	_, err = s.Put(ctx, "items/a", []byte("two"), 0)
	actual, ok := ActualGeneration(err)
	data, gen, getErr := s.Get(ctx, "items/a")

	// Assert
	if !errors.Is(err, ErrPreconditionFailed) || !ok || actual != gen1 {
		t.Fatalf("second create: err=%v actual=%d ok=%v; want precondition with actual %d", err, actual, ok, gen1)
	}
	if getErr != nil || gen != gen1 || !bytes.Equal(data, []byte("one")) {
		t.Fatalf("after refused create: data=%q gen=%d err=%v", data, gen, getErr)
	}
}

func contractReplace(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	gen1, err := s.Put(ctx, "items/a", []byte("one"), 0)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	gen2, err := s.Put(ctx, "items/a", []byte("two"), gen1)
	data, gen, getErr := s.Get(ctx, "items/a")

	// Assert
	if err != nil || gen2 <= gen1 {
		t.Fatalf("replace: gen2=%d (gen1=%d) err=%v", gen2, gen1, err)
	}
	if getErr != nil || gen != gen2 || !bytes.Equal(data, []byte("two")) {
		t.Fatalf("after replace: data=%q gen=%d err=%v", data, gen, getErr)
	}
}

func contractStale(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	gen1, _ := s.Put(ctx, "items/a", []byte("one"), 0)
	gen2, _ := s.Put(ctx, "items/a", []byte("two"), gen1)

	// Act
	_, err := s.Put(ctx, "items/a", []byte("stale"), gen1)
	actual, ok := ActualGeneration(err)
	data, gen, _ := s.Get(ctx, "items/a")

	// Assert
	if !errors.Is(err, ErrPreconditionFailed) || !ok || actual != gen2 {
		t.Fatalf("stale put: err=%v actual=%d ok=%v; want actual %d", err, actual, ok, gen2)
	}
	if gen != gen2 || !bytes.Equal(data, []byte("two")) {
		t.Fatalf("stale put changed the object: data=%q gen=%d", data, gen)
	}
}

func contractReplaceAbsent(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()

	// Act
	_, err := s.Put(ctx, "items/absent", []byte("x"), 7)
	actual, ok := ActualGeneration(err)
	_, _, getErr := s.Get(ctx, "items/absent")

	// Assert
	if !errors.Is(err, ErrPreconditionFailed) || !ok || actual != 0 || !errors.Is(getErr, ErrNotFound) {
		t.Fatalf("replace absent: err=%v actual=%d ok=%v get=%v", err, actual, ok, getErr)
	}
}

func contractDelete(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	gen1, _ := s.Put(ctx, "items/a", []byte("one"), 0)
	gen2, _ := s.Put(ctx, "items/a", []byte("two"), gen1)

	// Act
	staleErr := s.Delete(ctx, "items/a", gen1)
	staleActual, staleOK := ActualGeneration(staleErr)
	_, genAfterStale, _ := s.Get(ctx, "items/a")
	matchErr := s.Delete(ctx, "items/a", gen2)
	_, _, getErr := s.Get(ctx, "items/a")

	// Assert
	if !errors.Is(staleErr, ErrPreconditionFailed) || !staleOK || staleActual != gen2 || genAfterStale != gen2 {
		t.Fatalf("stale delete: err=%v actual=%d ok=%v gen=%d", staleErr, staleActual, staleOK, genAfterStale)
	}
	if matchErr != nil || !errors.Is(getErr, ErrNotFound) {
		t.Fatalf("matching delete: err=%v get=%v", matchErr, getErr)
	}
}

func contractDeleteAbsent(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	gen1, _ := s.Put(ctx, "items/b", []byte("one"), 0)

	// Act
	conditional := s.Delete(ctx, "items/absent", 3)
	unconditional := s.Delete(ctx, "items/absent", 0)
	existing := s.Delete(ctx, "items/b", 0)
	_, _, getErr := s.Get(ctx, "items/b")

	// Assert
	if !errors.Is(conditional, ErrNotFound) || !errors.Is(unconditional, ErrNotFound) {
		t.Fatalf("delete absent: conditional=%v unconditional=%v; want ErrNotFound", conditional, unconditional)
	}
	if existing != nil || !errors.Is(getErr, ErrNotFound) || gen1 <= 0 {
		t.Fatalf("unconditional delete of existing: err=%v get=%v", existing, getErr)
	}
}

func contractRecreate(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	gen1, _ := s.Put(ctx, "items/a", []byte("one"), 0)
	if err := s.Delete(ctx, "items/a", gen1); err != nil {
		t.Fatal(err)
	}

	// Act
	gen2, err := s.Put(ctx, "items/a", []byte("again"), 0)
	_, staleErr := s.Put(ctx, "items/a", []byte("stale"), gen1)

	// Assert
	if err != nil || gen2 <= gen1 {
		t.Fatalf("re-create: gen2=%d gen1=%d err=%v; want a higher generation", gen2, gen1, err)
	}
	if !errors.Is(staleErr, ErrPreconditionFailed) {
		t.Fatalf("pre-delete generation matched the re-created object: %v", staleErr)
	}
}

// P1 store contract: the read names a generation; only that generation's bytes
// come back, never the live object's under another generation.
func contractGetGeneration(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	gen1, err := s.Put(ctx, "items/a", []byte("one"), 0)
	if err != nil {
		t.Fatal(err)
	}
	gen2, err := s.Put(ctx, "items/a", []byte("two"), gen1)
	if err != nil {
		t.Fatal(err)
	}

	// Act
	live, liveErr := s.GetGeneration(ctx, "items/a", gen2)
	_, oldErr := s.GetGeneration(ctx, "items/a", gen1)
	_, futureErr := s.GetGeneration(ctx, "items/a", gen2+1)

	// Assert
	if liveErr != nil || !bytes.Equal(live, []byte("two")) {
		t.Fatalf("GetGeneration(live %d) = (%q, %v); want (\"two\", nil)", gen2, live, liveErr)
	}
	if !errors.Is(oldErr, ErrNotFound) {
		t.Fatalf("GetGeneration(replaced %d) = %v; want ErrNotFound", gen1, oldErr)
	}
	if !errors.Is(futureErr, ErrNotFound) {
		t.Fatalf("GetGeneration(unissued %d) = %v; want ErrNotFound", gen2+1, futureErr)
	}
}

// P1 store contract: an object deleted and re-created with the same bytes has a new
// generation; the original generation is gone and its read is refused even
// though the live bytes are identical. The create-only Put that re-created
// it is no protection: it succeeds.
func contractGetGenerationGone(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	gen1, err := s.Put(ctx, "items/a", []byte("same"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "items/a", gen1); err != nil {
		t.Fatal(err)
	}

	// Act
	_, deletedErr := s.GetGeneration(ctx, "items/a", gen1)
	gen2, recreateErr := s.Put(ctx, "items/a", []byte("same"), 0)
	_, staleErr := s.GetGeneration(ctx, "items/a", gen1)
	live, liveErr := s.GetGeneration(ctx, "items/a", gen2)

	// Assert
	if !errors.Is(deletedErr, ErrNotFound) {
		t.Fatalf("GetGeneration after delete = %v; want ErrNotFound", deletedErr)
	}
	if recreateErr != nil || gen2 <= gen1 {
		t.Fatalf("re-create = (%d, %v); want a higher generation than %d", gen2, recreateErr, gen1)
	}
	if !errors.Is(staleErr, ErrNotFound) {
		t.Fatalf("GetGeneration(%d) after re-create with the same bytes = %v; want ErrNotFound", gen1, staleErr)
	}
	if liveErr != nil || !bytes.Equal(live, []byte("same")) {
		t.Fatalf("GetGeneration(%d) = (%q, %v); want the re-created bytes", gen2, live, liveErr)
	}
}

// Generation 0 is "absent" to Put and "unconditional" to Delete; a read
// must not treat it as "whatever is live".
func contractGetGenerationZero(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	if _, err := s.Put(ctx, "items/a", []byte("one"), 0); err != nil {
		t.Fatal(err)
	}

	// Act
	_, zeroErr := s.GetGeneration(ctx, "items/a", 0)
	_, negErr := s.GetGeneration(ctx, "items/a", -1)

	// Assert
	if !errors.Is(zeroErr, ErrInvalidGeneration) || !errors.Is(negErr, ErrInvalidGeneration) {
		t.Fatalf("GetGeneration(0) = %v, (-1) = %v; want ErrInvalidGeneration", zeroErr, negErr)
	}
}

func contractList(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	for _, name := range []string{"items/b", "items/a/intents/1", "items/a", "pilot/state"} {
		if _, err := s.Put(ctx, name, []byte(name), 0); err != nil {
			t.Fatal(err)
		}
	}

	// Act
	items, err := s.List(ctx, "items/")
	a, aErr := s.List(ctx, "items/a")
	none, noneErr := s.List(ctx, "nothing/")

	// Assert
	wantItems := []string{"items/a", "items/a/intents/1", "items/b"}
	if err != nil || !slices.Equal(items, wantItems) {
		t.Fatalf("List(items/) = %v, %v; want %v", items, err, wantItems)
	}
	if aErr != nil || !slices.Equal(a, []string{"items/a", "items/a/intents/1"}) {
		t.Fatalf("List(items/a) = %v, %v", a, aErr)
	}
	if noneErr != nil || len(none) != 0 {
		t.Fatalf("List(nothing/) = %v, %v; want empty", none, noneErr)
	}
}

// casOutcome records one Put attempt of the property below.
type casOutcome struct {
	expected, current, got int64
	err                    error
}

// classify checks one outcome against the CAS contract and returns the new
// current generation. Success is allowed only when expected was the
// then-current generation; failure must report that generation as actual.
func classify(o casOutcome) (int64, string) {
	switch actual, ok := ActualGeneration(o.err); {
	case o.err == nil && o.expected != o.current:
		return 0, "succeeded with a stale generation"
	case o.err == nil && o.got <= o.current:
		return 0, "generation did not increase"
	case o.err == nil:
		return o.got, ""
	case !errors.Is(o.err, ErrPreconditionFailed) || !ok:
		return 0, "unexpected error"
	case actual != o.current || o.expected == o.current:
		return 0, "precondition failure disagrees with the current generation"
	}
	return o.current, ""
}

// Linearizability of CAS on one key: for any sequence of Put attempts with
// arbitrary expected generations, every success used the then-current
// generation, every failure reports it, generations strictly increase, and
// the store ends at the generation of the last success.
func contractPropertyCAS(t *testing.T, s Store) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		ctx := context.Background()
		name := rapid.StringMatching(`prop/[a-z0-9]{1,8}`).Draw(rt, "name")
		attempts := rapid.IntRange(1, 16).Draw(rt, "attempts")
		_, current, _ := s.Get(ctx, name)
		successes := 0

		// Act
		for i := range attempts {
			expected := rapid.OneOf(rapid.Just(current), rapid.Int64Range(0, 1<<40)).Draw(rt, "expected")
			got, err := s.Put(ctx, name, []byte{byte(i)}, expected)
			next, violation := classify(casOutcome{expected: expected, current: current, got: got, err: err})
			if violation != "" {
				rt.Fatalf("attempt %d expected=%d current=%d got=%d err=%v: %s", i, expected, current, got, err, violation)
			}
			if err == nil {
				successes++
			}
			current = next
		}
		_, final, err := s.Get(ctx, name)

		// Assert
		if final != current || (err != nil && !(current == 0 && errors.Is(err, ErrNotFound))) {
			rt.Fatalf("final generation %d (err %v); want %d after %d successes", final, err, current, successes)
		}
	})
}

func contractPutFrom(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()
	payload := bytes.Repeat([]byte("bundle"), 4096)

	// Act
	gen, err := PutFrom(ctx, s, "attempts/a/1/source.bundle", bytes.NewReader(payload), 0)
	_, againErr := PutFrom(ctx, s, "attempts/a/1/source.bundle", bytes.NewReader(payload), 0)
	data, got, getErr := s.Get(ctx, "attempts/a/1/source.bundle")

	// Assert
	if err != nil || gen <= 0 {
		t.Fatalf("PutFrom create: gen=%d err=%v", gen, err)
	}
	if actual, ok := ActualGeneration(againErr); !ok || actual != gen {
		t.Fatalf("second create-only PutFrom: %v; want a precondition failure at %d", againErr, gen)
	}
	if getErr != nil || got != gen || !bytes.Equal(data, payload) {
		t.Fatalf("read back %d bytes gen %d (%v); want %d bytes gen %d", len(data), got, getErr, len(payload), gen)
	}
}

// failingReader yields some bytes, then fails.
type failingReader struct{ sent bool }

var errSource = errors.New("source failed")

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.sent {
		f.sent = true
		return copy(p, "partial"), nil
	}
	return 0, errSource
}

func contractPutFromReadError(t *testing.T, s Store) {
	// Arrange
	ctx := context.Background()

	// Act
	_, err := PutFrom(ctx, s, "attempts/a/1/source.bundle", &failingReader{}, 0)
	_, _, getErr := s.Get(ctx, "attempts/a/1/source.bundle")

	// Assert
	if !errors.Is(err, errSource) {
		t.Fatalf("PutFrom with a failing source: %v; want the source error", err)
	}
	if !errors.Is(getErr, ErrNotFound) {
		t.Fatalf("object after a failed source: %v; want none", getErr)
	}
}
