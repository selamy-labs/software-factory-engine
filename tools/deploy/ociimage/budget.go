package ociimage

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// SizeBudget caps an OCI image's compressed layer bytes, uncompressed tar
// bytes, and layer count. All limits must be positive.
type SizeBudget struct {
	MaxCompressedBytes   int64 `json:"max_compressed_bytes"`
	MaxUncompressedBytes int64 `json:"max_uncompressed_bytes"`
	MaxLayers            int   `json:"max_layers"`
}

// SizeMetrics holds an OCI image's measured layer metrics.
type SizeMetrics struct {
	CompressedBytes   int64
	UncompressedBytes int64
	Layers            int
}

// ParseSizeBudgets decodes and validates a declarative image-size budget map.
func ParseSizeBudgets(r io.Reader) (map[string]SizeBudget, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var budgets map[string]SizeBudget
	if err := dec.Decode(&budgets); err != nil {
		return nil, fmt.Errorf("size budgets: %w", err)
	}
	if len(budgets) == 0 {
		return nil, fmt.Errorf("size budgets: empty")
	}
	for _, name := range slices.Sorted(maps.Keys(budgets)) {
		if err := validateBudget(name, budgets[name]); err != nil {
			return nil, err
		}
	}
	return budgets, nil
}

func validateBudget(name string, b SizeBudget) error {
	if b.MaxCompressedBytes <= 0 || b.MaxUncompressedBytes <= 0 || b.MaxLayers <= 0 {
		return fmt.Errorf("size budgets: %s limits must all be positive", name)
	}
	if b.MaxUncompressedBytes < b.MaxCompressedBytes {
		return fmt.Errorf(
			"size budgets: %s max_uncompressed_bytes (%d) < max_compressed_bytes (%d)",
			name, b.MaxUncompressedBytes, b.MaxCompressedBytes,
		)
	}
	return nil
}

// MeasureSize computes compressed layer bytes, uncompressed tar bytes, and
// layer count for an OCI image.
func MeasureSize(img v1.Image) (SizeMetrics, error) {
	layers, err := img.Layers()
	if err != nil {
		return SizeMetrics{}, err
	}
	metrics := SizeMetrics{Layers: len(layers)}
	for _, layer := range layers {
		comp, uncomp, err := layerSizes(layer)
		if err != nil {
			return SizeMetrics{}, err
		}
		metrics.CompressedBytes += comp
		metrics.UncompressedBytes += uncomp
	}
	return metrics, nil
}

func layerSizes(layer v1.Layer) (int64, int64, error) {
	comp, err := layer.Size()
	if err != nil {
		return 0, 0, err
	}
	stream, err := layer.Uncompressed()
	if err != nil {
		return 0, 0, err
	}
	defer stream.Close()
	uncomp, err := io.Copy(io.Discard, stream)
	if err != nil {
		return 0, 0, err
	}
	return comp, uncomp, nil
}

// SizeBudgetProblems compares measured metrics against a declared budget and
// returns one diagnostic line per exceeded limit.
func SizeBudgetProblems(name string, got SizeMetrics, budget SizeBudget) []string {
	var out []string
	if got.CompressedBytes > budget.MaxCompressedBytes {
		out = append(out, fmt.Sprintf(
			"%s: compressed size %d B (%.2f MiB) exceeds budget %d B (%.2f MiB)",
			name, got.CompressedBytes, mib(got.CompressedBytes), budget.MaxCompressedBytes, mib(budget.MaxCompressedBytes),
		))
	}
	if got.UncompressedBytes > budget.MaxUncompressedBytes {
		out = append(out, fmt.Sprintf(
			"%s: uncompressed size %d B (%.2f MiB) exceeds budget %d B (%.2f MiB)",
			name, got.UncompressedBytes, mib(got.UncompressedBytes), budget.MaxUncompressedBytes, mib(budget.MaxUncompressedBytes),
		))
	}
	if got.Layers > budget.MaxLayers {
		out = append(out, fmt.Sprintf("%s: layer count %d exceeds budget %d", name, got.Layers, budget.MaxLayers))
	}
	return out
}

// InventoryProblems ensures every declared oci_image target has a budget entry
// and that no stale entries remain in the budget map.
func InventoryProblems(declared []string, budgets map[string]SizeBudget) []string {
	var out []string
	seen := make(map[string]bool, len(declared))
	for _, name := range declared {
		seen[name] = true
		if _, ok := budgets[name]; !ok {
			out = append(out, fmt.Sprintf("%s: missing entry in size_budgets.json", name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(budgets)) {
		if !seen[name] {
			out = append(out, fmt.Sprintf("%s: stale entry in size_budgets.json (no oci_image target)", name))
		}
	}
	return out
}

func mib(n int64) float64 {
	return float64(n) / (1024 * 1024)
}
