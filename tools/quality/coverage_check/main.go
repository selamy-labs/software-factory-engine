// Command coverage_check enforces tools/quality/package_coverage_floors.json.
//
// Usage: coverage_check --lcov <report> --floors <json> [--base-floors <json>]
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	quality "github.com/selamy-labs/software-factory-engine/tools/quality"
)

func main() {
	os.Exit(realMain(os.Args[1:], os.Stderr))
}

// realMain parses args, runs the check and reports violations on stderr. It
// returns the process exit code so main stays a one-liner.
func realMain(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("coverage_check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	lcov := fs.String("lcov", "", "lcov report from `bazel coverage`")
	floors := fs.String("floors", "", "current floors file")
	baseFloors := fs.String("base-floors", "", "floors file at the base commit (optional)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := run(*lcov, *floors, *baseFloors, stderr); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func run(lcovPath, floorsPath, basePath string, stderr io.Writer) error {
	measured, err := withFile(lcovPath, quality.ParseLCOV)
	if err != nil {
		return err
	}
	current, err := withFile(floorsPath, quality.ParseFloors)
	if err != nil {
		return err
	}
	base := quality.Floors{}
	if basePath != "" {
		if base, err = withFile(basePath, quality.ParseFloors); err != nil {
			return err
		}
	}
	violations := quality.Violations(measured, current, base)
	for _, v := range violations {
		fmt.Fprintln(stderr, v)
	}
	if len(violations) > 0 {
		return quality.ErrFloorViolation
	}
	return nil
}

func withFile[T any](name string, parse func(io.Reader) (T, error)) (T, error) {
	var zero T
	f, err := os.Open(name)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	return parse(f)
}
