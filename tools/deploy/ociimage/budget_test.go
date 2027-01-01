package ociimage

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

func TestParseSizeBudgets(t *testing.T) {
	valid := `{"app":{"max_compressed_bytes":100,"max_uncompressed_bytes":200,"max_layers":2}}`
	got, err := ParseSizeBudgets(strings.NewReader(valid))
	if err != nil {
		t.Fatalf("valid budgets rejected: %v", err)
	}
	if got["app"].MaxLayers != 2 || got["app"].MaxCompressedBytes != 100 || got["app"].MaxUncompressedBytes != 200 {
		t.Fatalf("unexpected parsed budget: %+v", got["app"])
	}

	invalid := []struct {
		name string
		body string
	}{
		{"malformed json", `{`},
		{"unknown field", `{"app":{"max_compressed_bytes":10,"max_uncompressed_bytes":20,"max_layers":1,"extra":1}}`},
		{"empty map", `{}`},
		{"zero compressed", `{"app":{"max_compressed_bytes":0,"max_uncompressed_bytes":20,"max_layers":1}}`},
		{"negative layers", `{"app":{"max_compressed_bytes":10,"max_uncompressed_bytes":20,"max_layers":-1}}`},
		{"uncompressed smaller than compressed", `{"app":{"max_compressed_bytes":200,"max_uncompressed_bytes":100,"max_layers":1}}`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseSizeBudgets(strings.NewReader(tc.body)); err == nil {
				t.Fatalf("%s unexpectedly accepted", tc.name)
			}
		})
	}
}

func TestSizeBudgetGateRejectsPlantedBloat(t *testing.T) {
	// Arrange: baseline synthetic OCI layout that passes its declared budget.
	base := load(t, writeLayout(t, nil, []member{file("app", []byte("hello"), 0o755)}))
	gotBase, err := MeasureSize(base.Image)
	if err != nil {
		t.Fatalf("measure baseline: %v", err)
	}
	budget := SizeBudget{
		MaxCompressedBytes:   gotBase.CompressedBytes + 1024,
		MaxUncompressedBytes: gotBase.UncompressedBytes + 4096,
		MaxLayers:            gotBase.Layers,
	}
	if probs := SizeBudgetProblems("app", gotBase, budget); len(probs) != 0 {
		t.Fatalf("baseline rejected: %q", probs)
	}

	// Act: plant an incompressible 32 KiB bloat layer.
	bloat := make([]byte, 32*1024)
	var state uint32 = 0x12345678
	for i := range bloat {
		state = state*1664525 + 1013904223
		bloat[i] = byte(state >> 24)
	}
	bloatedImg, err := mutate.AppendLayers(base.Image, layerOf(t, []member{file("bloat.bin", bloat, 0o644)}))
	if err != nil {
		t.Fatalf("append bloat layer: %v", err)
	}
	gotBloated, err := MeasureSize(bloatedImg)
	if err != nil {
		t.Fatalf("measure bloated: %v", err)
	}
	probs := SizeBudgetProblems("app", gotBloated, budget)

	// Assert: all three budget limits report clear violations.
	for _, want := range []string{"compressed size", "uncompressed size", "layer count"} {
		if !slices.ContainsFunc(probs, func(p string) bool { return strings.Contains(p, want) }) {
			t.Fatalf("planted bloat missing %q diagnostic; got %q", want, probs)
		}
	}
}

func TestInventoryProblems(t *testing.T) {
	budgets := map[string]SizeBudget{
		"a": {MaxCompressedBytes: 10, MaxUncompressedBytes: 20, MaxLayers: 1},
		"b": {MaxCompressedBytes: 10, MaxUncompressedBytes: 20, MaxLayers: 1},
	}
	if probs := InventoryProblems([]string{"a", "b"}, budgets); len(probs) != 0 {
		t.Fatalf("matching inventory rejected: %q", probs)
	}
	probs := InventoryProblems([]string{"a", "c"}, budgets)
	if len(probs) != 2 || !strings.Contains(probs[0], "c: missing") || !strings.Contains(probs[1], "b: stale") {
		t.Fatalf("unexpected inventory problems: %q", probs)
	}
}

type failingImage struct {
	v1.Image
	layers []v1.Layer
	err    error
}

func (f failingImage) Layers() ([]v1.Layer, error) { return f.layers, f.err }

type failingLayer struct {
	sizeErr   error
	uncompErr error
	readErr   error
}

func (f failingLayer) Digest() (v1.Hash, error)            { return v1.Hash{}, nil }
func (f failingLayer) DiffID() (v1.Hash, error)            { return v1.Hash{}, nil }
func (f failingLayer) Compressed() (io.ReadCloser, error)  { return nil, nil }
func (f failingLayer) MediaType() (types.MediaType, error) { return types.OCILayer, nil }
func (f failingLayer) Size() (int64, error)                { return 0, f.sizeErr }
func (f failingLayer) Uncompressed() (io.ReadCloser, error) {
	if f.uncompErr != nil {
		return nil, f.uncompErr
	}
	return errReader{err: f.readErr}, nil
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
func (e errReader) Close() error             { return nil }

func TestMeasureSizePropagatesErrors(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name string
		img  v1.Image
	}{
		{"layers error", failingImage{err: boom}},
		{"size error", failingImage{layers: []v1.Layer{failingLayer{sizeErr: boom}}}},
		{"uncompressed open error", failingImage{layers: []v1.Layer{failingLayer{uncompErr: boom}}}},
		{"uncompressed read error", failingImage{layers: []v1.Layer{failingLayer{readErr: boom}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := MeasureSize(tc.img); !errors.Is(err, boom) {
				t.Fatalf("got %v, want %v", err, boom)
			}
		})
	}
}
