// Command workflow_policy enforces the CI efficiency rules on GitHub Actions
// workflows, offline and without credentials:
//
//   - timeout: every runner job has a positive timeout-minutes; reusable
//     workflows are checked at their own job definitions.
//   - concurrency: a workflow with disposable pull_request runs uses a
//     reviewed concurrency group and the reviewed cancel-in-progress, byte
//     for byte on the parsed YAML value (nothing trimmed or case-folded;
//     expressions are never interpreted; block scalars, explicitly tagged
//     scalars and forms padded with any whitespace are rejected); a workflow with no disposable run never cancels
//     and has no group or a reviewed one; job-level concurrency is
//     rejected; environment jobs and reusable-workflow calls in a
//     cancellable workflow need a reviewed `if:` guard, compared the same
//     way, that
//     excludes pull_request runs (or, for a call,
//     `# ci-policy: pr-safe-reusable <reason>`).
//   - fail-fast: `false` carries `# ci-policy: full-matrix <reason>`.
//
// YAML aliases are resolved. A file fails closed (exit 2) when it has more
// than one YAML document, a duplicate key in any mapping (compared
// case-insensitively, as GitHub does, and including keys an alias
// supplies), a key that is not a plain string, a merge key, a recursive
// alias, or no triggers or jobs. Quote a key that YAML would read as a
// number, date, bool or null: `"3.11":`, `"2024-01-01":`, `".inf":`.
//
// Usage: workflow_policy [--root <repo>] [--workflows <rel dir>] [--baseline <file>]
//
// Exit codes: 0 compliant, 1 violations or a stale baseline entry, 2 usage,
// parse or read error.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

func main() {
	os.Exit(realMain(os.Args[1:], os.Stderr))
}

func realMain(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("workflow_policy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", ".", "repository root")
	dir := fs.String("workflows", ".github/workflows", "workflow directory, relative to --root")
	baselinePath := fs.String("baseline", "", "reviewed exceptions file (optional)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	base, err := readBaseline(*baselinePath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	vs, err := CheckDir(*root, *dir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	kept, stale := ApplyBaseline(vs, base)
	for _, v := range kept {
		fmt.Fprintln(stderr, v)
	}
	for _, b := range stale {
		fmt.Fprintf(stderr, "%s:%d: stale baseline entry %s %s %s matches no violation; remove it\n",
			*baselinePath, b.Line, b.File, b.Job, b.Rule)
	}
	if len(kept) > 0 || len(stale) > 0 {
		return 1
	}
	return 0
}

func readBaseline(file string) ([]BaselineEntry, error) {
	if file == "" {
		return nil, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	base, err := ParseBaseline(f)
	_ = f.Close()
	return base, err
}
