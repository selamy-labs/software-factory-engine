// Package quality holds the coverage ratchet: per-package line-coverage
// floors that may only rise.
package quality

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

// Floors maps a Go package directory to its minimum line coverage, in
// percent. The file tools/quality/package_coverage_floors.json is one.
type Floors map[string]float64

// NewPackageFloor is the floor a package gets the first time it is covered.
const NewPackageFloor = 90.0

// ErrFloorViolation is returned when coverage is below a floor or a floor
// went down.
var ErrFloorViolation = errors.New("coverage floor violation")

// ParseFloors reads a floors file.
func ParseFloors(r io.Reader) (Floors, error) {
	var f Floors
	if err := json.NewDecoder(r).Decode(&f); err != nil {
		return nil, fmt.Errorf("floors: %w", err)
	}
	return f, nil
}

// ParseLCOV returns measured line coverage per package directory from an
// lcov report. Only `SF:`, `LF:` and `LH:` records are read.
func ParseLCOV(r io.Reader) (map[string]float64, error) {
	found, hit := map[string]int{}, map[string]int{}
	var pkg string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		key, value, _ := strings.Cut(scanner.Text(), ":")
		switch key {
		case "SF":
			pkg = coveragePackage(value)
		case "LF":
			found[pkg] += atoi(value)
		case "LH":
			hit[pkg] += atoi(value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("lcov: %w", err)
	}
	measured := map[string]float64{}
	for p, lines := range found {
		if lines > 0 {
			measured[p] = 100 * float64(hit[p]) / float64(lines)
		}
	}
	return measured, nil
}

func coveragePackage(source string) string {
	if output, ok := strings.CutPrefix(source, "bazel-out/"); ok {
		if _, relative, ok := strings.Cut(output, "/bin/"); ok {
			source = relative
		}
	}
	return path.Dir(source)
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// Violations compares measured coverage with the current floors, the
// current floors with the base commit's floors, and any floor new since the
// base commit with NewPackageFloor (so a baseline is never set low). It returns one line per
// violation, sorted, and nil when there is none.
func Violations(measured map[string]float64, current, base Floors) []string {
	out := append(measurementViolations(measured, current), floorChangeViolations(current, base)...)
	sort.Strings(out)
	return out
}

func measurementViolations(measured map[string]float64, current Floors) []string {
	var out []string
	for pkg, floor := range current {
		got, ok := measured[pkg]
		if !ok {
			out = append(out, fmt.Sprintf("%s: floor %.1f but no coverage measured", pkg, floor))
			continue
		}
		if got < floor {
			out = append(out, fmt.Sprintf("%s: coverage %.1f below floor %.1f", pkg, got, floor))
		}
	}
	for pkg := range measured {
		if _, ok := current[pkg]; !ok {
			out = append(out, fmt.Sprintf("%s: covered package has no floor (new packages start at %.0f)", pkg, NewPackageFloor))
		}
	}
	return out
}

func floorChangeViolations(current, base Floors) []string {
	var out []string
	for pkg, was := range base {
		now, ok := current[pkg]
		if !ok {
			out = append(out, fmt.Sprintf("%s: coverage floor removed (was %.1f)", pkg, was))
		} else if now < was {
			out = append(out, fmt.Sprintf("%s: coverage floor decreased %.1f -> %.1f", pkg, was, now))
		}
	}
	for pkg, now := range current {
		if _, inBase := base[pkg]; !inBase && now < NewPackageFloor {
			out = append(out, fmt.Sprintf("%s: new floor %.1f below the new-package floor %.0f", pkg, now, NewPackageFloor))
		}
	}
	return out
}
