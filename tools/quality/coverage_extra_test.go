package quality

import (
	"strings"
	"testing"
)

func TestParseFloorsRejectsMalformedJSON(t *testing.T) {
	// Arrange
	bad := strings.NewReader("{")

	// Act
	_, err := ParseFloors(bad)

	// Assert
	if err == nil {
		t.Fatal("want error for malformed floors")
	}
}

func TestParseLCOVIgnoresNonNumericCounts(t *testing.T) {
	// Arrange
	report := strings.NewReader("SF:x/y.go\nLF:abc\nLH:3\nend_of_record\n")

	// Act
	measured, err := ParseLCOV(report)

	// Assert
	if err != nil || len(measured) != 0 {
		t.Fatalf("want no measurement for zero lines found, got %v (err %v)", measured, err)
	}
}

func TestViolationsRejectsNewFloorBelowPolicy(t *testing.T) {
	// Arrange
	measured := map[string]float64{"p": 100}

	// Act
	low := Violations(measured, Floors{"p": NewPackageFloor - 1}, nil)
	ok := Violations(measured, Floors{"p": NewPackageFloor}, nil)

	// Assert
	if len(low) != 1 || !strings.Contains(low[0], "new-package floor") || len(ok) != 0 {
		t.Fatalf("low=%v ok=%v", low, ok)
	}
}

func TestViolationsNamesUnmeasuredAndUnflooredPackages(t *testing.T) {
	// Arrange
	measured := map[string]float64{"new": 50}
	current := Floors{"gone": 90}

	// Act
	got := Violations(measured, current, nil)

	// Assert
	if len(got) != 2 || !strings.Contains(got[0], "no coverage measured") || !strings.Contains(got[1], "has no floor") {
		t.Fatalf("got %v", got)
	}
}
