package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FindStdlibPkgDir derives Bazel's compiled Go stdlib package directory
// (<bazel-bin>/external/rules_go+/stdlib_/pkg/<goos>_<goarch>) from any
// non-stdlib package's ExportFile in a gopackagesdriver JSON payload.
func FindStdlibPkgDir(pkgs []map[string]json.RawMessage, goos, goarch string) string {
	for _, pkg := range pkgs {
		exportFile := unquoteJSON(pkg["ExportFile"])
		if exportFile == "" {
			continue
		}
		prefix, _, ok := strings.Cut(exportFile, "/bin/")
		if !ok {
			continue
		}
		candidate := filepath.Join(prefix, "bin", "external", "rules_go+", "stdlib_", "pkg", goos+"_"+goarch)
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
	}
	return ""
}

// PatchDriverResponse injects Bazel-compiled stdlib .a ExportFile paths into a
// gopackagesdriver JSON response so golangci-lint can load type export data
// without invoking host Go or network downloads.
func PatchDriverResponse(raw []byte, goos, goarch, fallbackStdlibDir string) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode gopackagesdriver response: %w", err)
	}
	rawPkgs, ok := doc["Packages"]
	if !ok {
		return raw, nil
	}
	var pkgs []map[string]json.RawMessage
	if err := json.Unmarshal(rawPkgs, &pkgs); err != nil {
		return nil, fmt.Errorf("decode gopackagesdriver packages: %w", err)
	}
	stdlibDir := FindStdlibPkgDir(pkgs, goos, goarch)
	if stdlibDir == "" {
		stdlibDir = fallbackStdlibDir
	}
	if stdlibDir == "" {
		return raw, nil
	}
	if err := populateStdlibExports(pkgs, stdlibDir); err != nil {
		return nil, err
	}
	encodedPkgs, err := json.Marshal(pkgs)
	if err != nil {
		return nil, err
	}
	doc["Packages"] = encodedPkgs
	return json.Marshal(doc)
}

func populateStdlibExports(pkgs []map[string]json.RawMessage, stdlibDir string) error {
	for _, pkg := range pkgs {
		if err := populateStdlibExport(pkg, stdlibDir); err != nil {
			return err
		}
	}
	return nil
}

func populateStdlibExport(pkg map[string]json.RawMessage, stdlibDir string) error {
	if unquoteJSON(pkg["ExportFile"]) != "" || !strings.Contains(unquoteJSON(pkg["ID"]), "//stdlib:") {
		return nil
	}
	pkgPath := unquoteJSON(pkg["PkgPath"])
	if pkgPath == "" {
		return nil
	}
	candidate := filepath.Join(stdlibDir, filepath.FromSlash(pkgPath)+".a")
	info, err := os.Stat(candidate)
	if err != nil || info.IsDir() {
		return nil
	}
	encoded, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	pkg["ExportFile"] = encoded
	return nil
}

func unquoteJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}
