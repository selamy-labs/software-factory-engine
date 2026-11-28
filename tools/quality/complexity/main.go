// Command complexity checks cognitive complexity of Go source files.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(args []string, stdout, stderr io.Writer) int {
	if ws := os.Getenv("BUILD_WORKSPACE_DIRECTORY"); ws != "" {
		_ = os.Chdir(ws)
	}

	fs := flag.NewFlagSet("complexity", flag.ContinueOnError)
	fs.SetOutput(stderr)
	over := fs.Int("over", 10, "show functions with complexity > N and exit with non-zero code if any are found")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	paths := fs.Args()
	if len(paths) == 0 {
		paths = []string{"."}
	}

	files, err := CollectFiles(paths)
	if err != nil {
		fmt.Fprintf(stderr, "error collecting files: %v\n", err)
		return 1
	}

	violations, err := checkFiles(stdout, files, *over)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	if violations > 0 {
		return 1
	}
	return 0
}

func checkFiles(w io.Writer, files []string, over int) (int, error) {
	totalViolations := 0
	for _, f := range files {
		v, err := checkFile(w, f, over)
		if err != nil {
			return 0, err
		}
		totalViolations += v
	}
	return totalViolations, nil
}

func checkFile(w io.Writer, path string, over int) (int, error) {
	stats, err := AnalyzeFile(path)
	if err != nil {
		return 0, fmt.Errorf("error analyzing %s: %w", path, err)
	}
	violations := 0
	for _, stat := range stats {
		if over > 0 && stat.Complexity <= over {
			continue
		}
		fmt.Fprintf(w, "%d %s %s %s\n", stat.Complexity, stat.PkgName, stat.FuncName, stat.Pos)
		if over > 0 && stat.Complexity > over {
			violations++
		}
	}
	return violations, nil
}
