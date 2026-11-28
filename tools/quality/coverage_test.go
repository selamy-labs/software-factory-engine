package quality

import (
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestParseLCOVAggregatesPerPackage(t *testing.T) {
	// Arrange
	report := strings.NewReader("SF:internal/protocol/a.go\nLF:10\nLH:5\nend_of_record\nSF:internal/protocol/b.go\nLF:10\nLH:10\nend_of_record\n")

	// Act
	measured, err := ParseLCOV(report)

	// Assert
	if err != nil || measured["internal/protocol"] != 75 {
		t.Fatalf("want 75%% for internal/protocol, got %v (err %v)", measured, err)
	}
}

func TestParseLCOVUsesTheSamePackageForGeneratedConnectBuilds(t *testing.T) {
	report := strings.NewReader(
		"SF:bazel-out/k8-fastbuild/bin/proto/example/factoryconnect/board.connect.go\nLF:10\nLH:8\nend_of_record\n" +
			"SF:bazel-out/arm64-fastbuild/bin/proto/example/factoryconnect/worker.connect.go\nLF:10\nLH:10\nend_of_record\n",
	)
	measured, err := ParseLCOV(report)
	if err != nil || len(measured) != 1 || measured["proto/example/factoryconnect"] != 90 {
		t.Fatalf("want one canonical package at 90%%, got %v (err %v)", measured, err)
	}
}

func TestViolationsRetainsBothMeasurementAndRatchetFailures(t *testing.T) {
	current := Floors{"example": 90, "other": 80}
	base := Floors{"example": 92, "missing": 90}
	got := Violations(map[string]float64{"example": 89, "other": 95}, current, base)
	want := []string{
		"example: coverage 89.0 below floor 90.0",
		"example: coverage floor decreased 92.0 -> 90.0",
		"missing: coverage floor removed (was 90.0)",
		"other: new floor 80.0 below the new-package floor 90",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("violations = %q, want %q", got, want)
	}
}

func TestViolationsReportsRemovedFloor(t *testing.T) {
	// Arrange
	base := Floors{"internal/protocol": 90}

	// Act
	got := Violations(map[string]float64{}, Floors{}, base)

	// Assert
	if len(got) != 1 || !strings.Contains(got[0], "removed") {
		t.Fatalf("want one removed-floor violation, got %v", got)
	}
}

// A floor that only rises and coverage at or above it never produces a
// violation; any decrease always does.
func TestPropertyFloorsOnlyRise(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		was := rapid.Float64Range(0, 100).Draw(rt, "was")
		now := rapid.Float64Range(0, 100).Draw(rt, "now")
		measured := map[string]float64{"p": 100}

		// Act
		got := Violations(measured, Floors{"p": now}, Floors{"p": was})

		// Assert
		if (now < was) != (len(got) == 1) {
			rt.Fatalf("was %.2f now %.2f: violations %v", was, now, got)
		}
	})
}
