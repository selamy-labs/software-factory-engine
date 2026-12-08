package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, errUsage)
		return 2
	}
	var err error
	switch args[0] {
	case "patch-driver":
		err = runPatchDriver(args[1:], stdin, stdout, stderr)
	case "generate":
		err = runGenerate(args[1:], stderr)
	case "check":
		err = runCheck(args[1:], stderr)
	default:
		err = errUsage
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func runPatchDriver(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("patch-driver", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stdlibDir := fs.String("stdlib-dir", "", "optional fallback directory containing compiled stdlib .a files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("read driver response: %w", err)
	}
	patched, err := PatchDriverResponse(raw, runtime.GOOS, runtime.GOARCH, *stdlibDir)
	if err != nil {
		return err
	}
	_, err = stdout.Write(patched)
	return err
}

func runGenerate(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	reportPath := fs.String("report", "", "path to golangci-lint JSON output")
	outPath := fs.String("out", "", "path to write ratchet JSON")
	workspace := fs.String("workspace", "", "workspace root for path normalization")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *reportPath == "" || *outPath == "" {
		return fmt.Errorf("generate requires --report and --out")
	}
	raw, err := readFileSafe(*reportPath)
	if err != nil {
		return err
	}
	ratchet, err := ParseReport(raw, *workspace)
	if err != nil {
		return err
	}
	encoded, err := MarshalRatchet(ratchet)
	if err != nil {
		return err
	}
	return writeFileSafe(*outPath, encoded)
}

func runCheck(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	reportPath := fs.String("report", "", "path to golangci-lint JSON output")
	ratchetPath := fs.String("ratchet", "", "path to ratchet baseline JSON")
	baseRatchetPath := fs.String("base-ratchet", "", "optional base commit ratchet JSON for monotonic check")
	workspace := fs.String("workspace", "", "workspace root for path normalization")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *reportPath == "" || *ratchetPath == "" {
		return fmt.Errorf("check requires --report and --ratchet")
	}
	return executeCheck(*reportPath, *ratchetPath, *baseRatchetPath, *workspace, fs.Args(), stderr)
}

func executeCheck(reportPath, ratchetPath, baseRatchetPath, workspace string, scopeArgs []string, stderr io.Writer) error {
	reportRaw, err := readFileSafe(reportPath)
	if err != nil {
		return err
	}
	actual, err := ParseReport(reportRaw, workspace)
	if err != nil {
		return err
	}
	ratchetRaw, err := readFileSafe(ratchetPath)
	if err != nil {
		return err
	}
	baseline, err := ParseRatchet(ratchetRaw)
	if err != nil {
		return err
	}
	violations := Evaluate(actual, baseline, buildScope(scopeArgs, workspace))
	if baseRatchetPath != "" {
		baseViolations, err := checkBaseMonotonic(baseline, baseRatchetPath)
		if err != nil {
			return err
		}
		violations = append(violations, baseViolations...)
	}
	if len(violations) == 0 {
		return nil
	}
	for _, v := range violations {
		_, _ = fmt.Fprintln(stderr, "go-lint:", v)
	}
	return fmt.Errorf("go-lint ratchet failed with %d violation(s)", len(violations))
}

func checkBaseMonotonic(current Ratchet, baseRatchetPath string) ([]string, error) {
	raw, err := readFileSafe(baseRatchetPath)
	if err != nil {
		return nil, err
	}
	base, err := ParseRatchet(raw)
	if err != nil {
		return nil, err
	}
	return CheckMonotonic(current, base), nil
}

func buildScope(files []string, workspace string) map[string]bool {
	if len(files) == 0 {
		return nil
	}
	scope := make(map[string]bool, len(files))
	for _, f := range files {
		scope[NormalizePath(f, workspace)] = true
	}
	return scope
}

func readFileSafe(path string) ([]byte, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(filepath.Base(abs))
}

func writeFileSafe(path string, data []byte) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(abs))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.WriteFile(filepath.Base(abs), data, 0o600)
}
