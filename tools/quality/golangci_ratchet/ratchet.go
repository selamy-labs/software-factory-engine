package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const RatchetVersion = 1

var enabledLinters = []string{
	"exhaustive", "gocognit", "gocyclo", "gosec", "nestif", "revive", "unused",
}

var complexityPatterns = map[string]*regexp.Regexp{
	"gocyclo":  regexp.MustCompile(`cyclomatic complexity (\d+) of func`),
	"gocognit": regexp.MustCompile(`cognitive complexity (\d+) of func`),
	"nestif":   regexp.MustCompile(`\(complexity: (\d+)\)`),
}

var errUsage = errors.New("usage: golangci_ratchet <patch-driver|generate|check> [flags]")

type LinterCeiling struct {
	Count int `json:"count"`
	Max   int `json:"max,omitempty"`
	Sum   int `json:"sum,omitempty"`
}

type Ratchet struct {
	Version int                                 `json:"version"`
	Linters []string                            `json:"linters"`
	Files   map[string]map[string]LinterCeiling `json:"files"`
}

type lintReport struct {
	Issues []lintIssue `json:"Issues"`
}

type lintIssue struct {
	FromLinter string   `json:"FromLinter"`
	Text       string   `json:"Text"`
	Pos        issuePos `json:"Pos"`
}

type issuePos struct {
	Filename string `json:"Filename"`
	Line     int    `json:"Line"`
	Column   int    `json:"Column"`
}

type issueKey struct {
	file   string
	line   int
	column int
	linter string
	text   string
}

func IsComplexityLinter(name string) bool {
	_, ok := complexityPatterns[name]
	return ok
}

func ParseComplexityScore(linter, text string) (int, error) {
	re, ok := complexityPatterns[linter]
	if !ok {
		return 0, fmt.Errorf("not a complexity linter: %s", linter)
	}
	matches := re.FindStringSubmatch(text)
	if len(matches) != 2 {
		return 0, fmt.Errorf("cannot parse %s score from %q", linter, text)
	}
	score, err := strconv.Atoi(matches[1])
	if err != nil || score <= 0 {
		return 0, fmt.Errorf("invalid %s score in %q", linter, text)
	}
	return score, nil
}

func NormalizePath(filename, workspaceRoot string) string {
	cleaned := filepath.ToSlash(filepath.Clean(filename))
	if workspaceRoot == "" {
		return strings.TrimPrefix(cleaned, "./")
	}
	rootSlash := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(workspaceRoot)), "/")
	if rel, ok := strings.CutPrefix(cleaned, rootSlash+"/"); ok {
		return rel
	}
	abs := filename
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(workspaceRoot, filename)
	}
	if rel, err := filepath.Rel(workspaceRoot, abs); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return strings.TrimPrefix(cleaned, "./")
}

func ParseReport(data []byte, workspaceRoot string) (Ratchet, error) {
	var rep lintReport
	if err := json.Unmarshal(data, &rep); err != nil {
		return Ratchet{}, fmt.Errorf("decode golangci-lint report: %w", err)
	}
	out := Ratchet{
		Version: RatchetVersion,
		Linters: append([]string(nil), enabledLinters...),
		Files:   map[string]map[string]LinterCeiling{},
	}
	seen := make(map[issueKey]struct{}, len(rep.Issues))
	for _, issue := range rep.Issues {
		if err := addIssue(&out, seen, issue, workspaceRoot); err != nil {
			return Ratchet{}, err
		}
	}
	return out, nil
}

func addIssue(out *Ratchet, seen map[issueKey]struct{}, issue lintIssue, workspaceRoot string) error {
	if issue.FromLinter == "typecheck" {
		return fmt.Errorf("golangci-lint typecheck error at %s:%d: %s", issue.Pos.Filename, issue.Pos.Line, issue.Text)
	}
	filePath := NormalizePath(issue.Pos.Filename, workspaceRoot)
	key := issueKey{filePath, issue.Pos.Line, issue.Pos.Column, issue.FromLinter, issue.Text}
	if _, dup := seen[key]; dup {
		return nil
	}
	seen[key] = struct{}{}
	byLinter := out.Files[filePath]
	if byLinter == nil {
		byLinter = map[string]LinterCeiling{}
		out.Files[filePath] = byLinter
	}
	entry := byLinter[issue.FromLinter]
	entry.Count++
	if IsComplexityLinter(issue.FromLinter) {
		score, err := ParseComplexityScore(issue.FromLinter, issue.Text)
		if err != nil {
			return err
		}
		if score > entry.Max {
			entry.Max = score
		}
		entry.Sum += score
	}
	byLinter[issue.FromLinter] = entry
	return nil
}

func ParseRatchet(data []byte) (Ratchet, error) {
	var r Ratchet
	if err := json.Unmarshal(data, &r); err != nil {
		return Ratchet{}, fmt.Errorf("decode ratchet: %w", err)
	}
	if r.Version != RatchetVersion {
		return Ratchet{}, fmt.Errorf("unsupported ratchet version %d (want %d)", r.Version, RatchetVersion)
	}
	if r.Files == nil {
		r.Files = map[string]map[string]LinterCeiling{}
	}
	if err := validateRatchetEntries(r.Files); err != nil {
		return Ratchet{}, err
	}
	return r, nil
}

func validateRatchetEntries(files map[string]map[string]LinterCeiling) error {
	for path, byLinter := range files {
		if path == "" || strings.HasPrefix(path, "/") || strings.HasPrefix(path, "..") {
			return fmt.Errorf("invalid ratchet path %q", path)
		}
		for linter, c := range byLinter {
			if err := validateCeiling(path, linter, c); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateCeiling(path, linter string, c LinterCeiling) error {
	if c.Count <= 0 {
		return fmt.Errorf("invalid ratchet entry %s %s: count must be positive", path, linter)
	}
	if IsComplexityLinter(linter) && (c.Max <= 0 || c.Sum < c.Max) {
		return fmt.Errorf("invalid ratchet entry %s %s: invalid complexity bounds max=%d sum=%d", path, linter, c.Max, c.Sum)
	}
	if !IsComplexityLinter(linter) && (c.Max != 0 || c.Sum != 0) {
		return fmt.Errorf("invalid ratchet entry %s %s: unexpected complexity bounds", path, linter)
	}
	return nil
}

func MarshalRatchet(r Ratchet) ([]byte, error) {
	if r.Version == 0 {
		r.Version = RatchetVersion
	}
	linters := append([]string(nil), r.Linters...)
	if len(linters) == 0 {
		linters = append([]string(nil), enabledLinters...)
	}
	sort.Strings(linters)
	lintersJSON, err := json.Marshal(linters)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "{\n  \"version\": %d,\n  \"linters\": %s,\n  \"files\": {", r.Version, lintersJSON)
	paths := unionMapKeys(r.Files, nil)
	if len(paths) > 0 {
		buf.WriteByte('\n')
		if err := writeFileEntries(&buf, paths, r.Files); err != nil {
			return nil, err
		}
		buf.WriteString("  ")
	}
	buf.WriteString("}\n}\n")
	return buf.Bytes(), nil
}

func writeFileEntries(buf *bytes.Buffer, paths []string, files map[string]map[string]LinterCeiling) error {
	for i, p := range paths {
		keyJSON, err := json.Marshal(p)
		if err != nil {
			return err
		}
		valJSON, err := json.Marshal(files[p])
		if err != nil {
			return err
		}
		fmt.Fprintf(buf, "    %s: %s", keyJSON, valJSON)
		if i+1 < len(paths) {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	return nil
}

func Evaluate(actual, baseline Ratchet, scope map[string]bool) []string {
	var violations []string
	subset := len(scope) > 0
	for _, path := range unionMapKeys(actual.Files, baseline.Files) {
		if subset && !scope[path] {
			continue
		}
		violations = append(violations, evaluateFile(path, actual.Files[path], baseline.Files[path], subset)...)
	}
	sort.Strings(violations)
	return violations
}

func evaluateFile(path string, actual, base map[string]LinterCeiling, subset bool) []string {
	var violations []string
	for _, linter := range unionMapKeys(actual, base) {
		violations = append(violations, compareCeiling(path, linter, actual[linter], base[linter], subset)...)
	}
	return violations
}

func compareCeiling(path, linter string, got, want LinterCeiling, subset bool) []string {
	out := checkExceedsCeiling(path, linter, got, want)
	if subset {
		return out
	}
	return append(out, checkStaleCeiling(path, linter, got, want)...)
}

func checkExceedsCeiling(path, linter string, got, want LinterCeiling) []string {
	var out []string
	if got.Count > want.Count {
		out = append(out, fmt.Sprintf("%s %s: violation count %d exceeds ratchet ceiling %d", path, linter, got.Count, want.Count))
	}
	if IsComplexityLinter(linter) && (got.Max > want.Max || got.Sum > want.Sum) {
		out = append(out, fmt.Sprintf("%s %s: complexity ceiling exceeded (actual max=%d sum=%d > baseline max=%d sum=%d)", path, linter, got.Max, got.Sum, want.Max, want.Sum))
	}
	return out
}

func checkStaleCeiling(path, linter string, got, want LinterCeiling) []string {
	var out []string
	if got.Count < want.Count {
		out = append(out, fmt.Sprintf("%s %s: stale ratchet ceiling (actual count=%d < baseline count=%d; tighten ratchet)", path, linter, got.Count, want.Count))
	}
	if IsComplexityLinter(linter) && got.Count == want.Count && (got.Max < want.Max || got.Sum < want.Sum) {
		out = append(out, fmt.Sprintf("%s %s: stale complexity ceiling (actual max=%d sum=%d < baseline max=%d sum=%d; tighten ratchet)", path, linter, got.Max, got.Sum, want.Max, want.Sum))
	}
	return out
}

func CheckMonotonic(current, base Ratchet) []string {
	var violations []string
	for path, curByLinter := range current.Files {
		violations = append(violations, checkFileMonotonic(path, curByLinter, base.Files[path])...)
	}
	sort.Strings(violations)
	return violations
}

func checkFileMonotonic(path string, curByLinter, baseByLinter map[string]LinterCeiling) []string {
	var violations []string
	for linter, cur := range curByLinter {
		was := baseByLinter[linter]
		if cur.Count > was.Count {
			violations = append(violations, fmt.Sprintf("%s %s: ratchet count increased %d -> %d", path, linter, was.Count, cur.Count))
		}
		if IsComplexityLinter(linter) && (cur.Max > was.Max || cur.Sum > was.Sum) {
			violations = append(violations, fmt.Sprintf("%s %s: ratchet complexity ceiling increased (max %d->%d, sum %d->%d)", path, linter, was.Max, cur.Max, was.Sum, cur.Sum))
		}
	}
	return violations
}

func unionMapKeys[V any](a, b map[string]V) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		seen[k] = struct{}{}
	}
	for k := range b {
		seen[k] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
