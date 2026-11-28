package quality

import (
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
