package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseReportAndMarshalRoundTrip(t *testing.T) {
	report := `{"Issues":[
		{"FromLinter":"gocyclo","Text":"cyclomatic complexity 12 of func ` + "`alpha`" + ` is high (> 10)","Pos":{"Filename":"/repo/pkg/a.go","Line":10,"Column":1}},
		{"FromLinter":"gocyclo","Text":"cyclomatic complexity 12 of func ` + "`alpha`" + ` is high (> 10)","Pos":{"Filename":"/repo/pkg/a.go","Line":10,"Column":1}},
		{"FromLinter":"gocyclo","Text":"cyclomatic complexity 15 of func ` + "`beta`" + ` is high (> 10)","Pos":{"Filename":"pkg/a.go","Line":40,"Column":1}},
		{"FromLinter":"gocognit","Text":"cognitive complexity 14 of func ` + "`alpha`" + ` is high (> 10)","Pos":{"Filename":"./pkg/a.go","Line":10,"Column":1}},
		{"FromLinter":"nestif","Text":"` + "`if x`" + ` has complex nested blocks (complexity: 5)","Pos":{"Filename":"pkg/b.go","Line":5}},
		{"FromLinter":"exhaustive","Text":"missing cases","Pos":{"Filename":"pkg/b.go","Line":20}},
		{"FromLinter":"revive","Text":"early-return","Pos":{"Filename":"pkg/b.go","Line":30}},
		{"FromLinter":"gosec","Text":"G304","Pos":{"Filename":"pkg/b.go","Line":40}},
		{"FromLinter":"unused","Text":"func dead is unused","Pos":{"Filename":"pkg/b.go","Line":50}}
	]}`
	got, err := ParseReport([]byte(report), "/repo")
	if err != nil {
		t.Fatalf("ParseReport failed: %v", err)
	}
	encoded, err := MarshalRatchet(got)
	if err != nil {
		t.Fatalf("MarshalRatchet failed: %v", err)
	}
	rt, err := ParseRatchet(encoded)
	if err != nil {
		t.Fatalf("ParseRatchet failed: %v", err)
	}
	if rt.Files["pkg/a.go"]["gocyclo"] != (LinterCeiling{Count: 2, Max: 15, Sum: 27}) {
		t.Fatalf("gocyclo = %+v", rt.Files["pkg/a.go"]["gocyclo"])
	}
	if rt.Files["pkg/b.go"]["nestif"] != (LinterCeiling{Count: 1, Max: 5, Sum: 5}) {
		t.Fatalf("nestif = %+v", rt.Files["pkg/b.go"]["nestif"])
	}
}

func TestParseErrors(t *testing.T) {
	badReports := []string{
		"{bad",
		`{"Issues":[{"FromLinter":"typecheck","Text":"undefined: x","Pos":{"Filename":"a.go","Line":1}}]}`,
		`{"Issues":[{"FromLinter":"gocyclo","Text":"bad format","Pos":{"Filename":"a.go","Line":1}}]}`,
	}
	for _, raw := range badReports {
		if _, err := ParseReport([]byte(raw), ""); err == nil {
			t.Fatalf("expected ParseReport error for %s", raw)
		}
	}
	if _, err := ParseComplexityScore("gosec", "G101"); err == nil {
		t.Fatal("expected non-complexity error")
	}
	if _, err := ParseComplexityScore("nestif", "(complexity: 0)"); err == nil {
		t.Fatal("expected zero complexity error")
	}
	badRatchets := []string{
		"{", `{"version":2,"files":{}}`,
		`{"version":1,"files":{"/abs.go":{"unused":{"count":1}}}}`,
		`{"version":1,"files":{"../a.go":{"unused":{"count":1}}}}`,
		`{"version":1,"files":{"a.go":{"unused":{"count":0}}}}`,
		`{"version":1,"files":{"a.go":{"gocyclo":{"count":1}}}}`,
		`{"version":1,"files":{"a.go":{"unused":{"count":1,"max":5,"sum":5}}}}`,
	}
	for _, raw := range badRatchets {
		if _, err := ParseRatchet([]byte(raw)); err == nil {
			t.Fatalf("expected ParseRatchet error for %s", raw)
		}
	}
}

func sampleBaseline() Ratchet {
	return Ratchet{
		Version: RatchetVersion,
		Linters: enabledLinters,
		Files: map[string]map[string]LinterCeiling{
			"pkg/a.go": {"gocyclo": {Count: 1, Max: 12, Sum: 12}, "unused": {Count: 1}},
			"pkg/b.go": {"revive": {Count: 1}},
		},
	}
}

func TestEvaluateCeilings(t *testing.T) {
	base := sampleBaseline()
	if v := Evaluate(base, base, nil); len(v) != 0 {
		t.Fatalf("exact baseline failed: %v", v)
	}
	added := cloneRatchet(base)
	added.Files["pkg/new.go"] = map[string]LinterCeiling{"exhaustive": {Count: 1}}
	if v := Evaluate(added, base, nil); len(v) != 1 || !strings.Contains(v[0], "pkg/new.go exhaustive") {
		t.Fatalf("new violation = %v", v)
	}
	bumped := cloneRatchet(base)
	bumped.Files["pkg/a.go"]["gocyclo"] = LinterCeiling{Count: 1, Max: 13, Sum: 13}
	if v := Evaluate(bumped, base, nil); len(v) != 1 || !strings.Contains(v[0], "complexity ceiling exceeded") {
		t.Fatalf("complexity bump = %v", v)
	}
}

func TestEvaluateStaleScopeAndMonotonic(t *testing.T) {
	base := sampleBaseline()
	tighter := cloneRatchet(base)
	delete(tighter.Files, "pkg/b.go")
	tighter.Files["pkg/a.go"]["gocyclo"] = LinterCeiling{Count: 1, Max: 11, Sum: 11}
	if v := Evaluate(tighter, base, nil); len(v) != 2 {
		t.Fatalf("stale violations = %v", v)
	}
	if v := Evaluate(tighter, base, map[string]bool{"pkg/a.go": true}); len(v) != 0 {
		t.Fatalf("subset scope failed: %v", v)
	}
	loosened := cloneRatchet(base)
	loosened.Files["pkg/a.go"]["gocyclo"] = LinterCeiling{Count: 2, Max: 14, Sum: 25}
	if v := CheckMonotonic(loosened, base); len(v) != 2 {
		t.Fatalf("monotonic violations = %v", v)
	}
}

func TestPatchDriverResponse(t *testing.T) {
	tmp := t.TempDir()
	stdlibDir := filepath.Join(tmp, "bazel-out", "k8-fastbuild", "bin", "external", "rules_go+", "stdlib_", "pkg", "linux_amd64")
	if err := os.MkdirAll(filepath.Join(stdlibDir, "container"), 0o700); err != nil {
		t.Fatal(err)
	}
	fmtExport := filepath.Join(stdlibDir, "fmt.a")
	listExport := filepath.Join(stdlibDir, "container", "list.a")
	for _, p := range []string{fmtExport, listExport} {
		if err := os.WriteFile(p, []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	appExport := filepath.Join(tmp, "bazel-out", "k8-fastbuild", "bin", "cli", "cli.x")
	rawBytes, _ := json.Marshal(map[string]any{
		"Roots": []string{"@@//cli:cli"},
		"Packages": []map[string]any{
			{"ID": "@@//cli:cli", "PkgPath": "example/cli", "ExportFile": appExport},
			{"ID": "@@rules_go+//stdlib:fmt", "PkgPath": "fmt"},
			{"ID": "@@rules_go+//stdlib:container/list", "PkgPath": "container/list"},
			{"ID": "@@rules_go+//stdlib:missing", "PkgPath": "missing/pkg"},
		},
	})
	patched, err := PatchDriverResponse(rawBytes, "linux", "amd64", "")
	if err != nil || !strings.Contains(string(patched), fmtExport) || !strings.Contains(string(patched), listExport) {
		t.Fatalf("PatchDriverResponse failed: err=%v out=%s", err, patched)
	}
}

func TestPatchDriverFallbackAndErrors(t *testing.T) {
	tmp := t.TempDir()
	fmtExport := filepath.Join(tmp, "fmt.a")
	if err := os.WriteFile(fmtExport, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchDriverResponse([]byte("{"), "linux", "amd64", ""); err == nil {
		t.Fatal("expected bad json error")
	}
	if _, err := PatchDriverResponse([]byte(`{"Packages":"bad"}`), "linux", "amd64", ""); err == nil {
		t.Fatal("expected bad Packages error")
	}
	fallback, err := PatchDriverResponse([]byte(`{"Packages":[{"ID":"@@rules_go+//stdlib:fmt","PkgPath":"fmt"},{"ID":"@@rules_go+//stdlib:empty","PkgPath":""},{"ID":"@@//app","ExportFile":"no-bin"}]}`), "linux", "amd64", tmp)
	if err != nil || !strings.Contains(string(fallback), fmtExport) {
		t.Fatalf("fallback failed: err=%v out=%s", err, fallback)
	}
	if unquoteJSON([]byte("123")) != "" {
		t.Fatal("expected empty string for non-string json")
	}
}

func TestCLISubcommands(t *testing.T) {
	tmp := t.TempDir()
	reportPath := filepath.Join(tmp, "report.json")
	ratchetPath := filepath.Join(tmp, "ratchet.json")
	report := `{"Issues":[{"FromLinter":"gocyclo","Text":"cyclomatic complexity 11 of func ` + "`f`" + ` is high (> 10)","Pos":{"Filename":"pkg/a.go","Line":1}}]}`
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if run(nil, strings.NewReader(""), &stdout, &stderr) != 2 {
		t.Fatal("expected exit 2 for empty args")
	}
	if run([]string{"generate", "--report", reportPath, "--out", ratchetPath}, strings.NewReader(""), &stdout, &stderr) != 0 {
		t.Fatalf("generate failed: %s", stderr.String())
	}
	if run([]string{"check", "--report", reportPath, "--ratchet", ratchetPath, "--base-ratchet", ratchetPath, "--workspace", tmp, "pkg/a.go"}, strings.NewReader(""), &stdout, &stderr) != 0 {
		t.Fatalf("check failed: %s", stderr.String())
	}
	if run([]string{"patch-driver"}, strings.NewReader(`{"Roots":[]}`), &stdout, &stderr) != 0 {
		t.Fatalf("patch-driver failed: %s", stderr.String())
	}
}

func TestCLIErrors(t *testing.T) {
	tmp := t.TempDir()
	reportPath := filepath.Join(tmp, "report.json")
	ratchetPath := filepath.Join(tmp, "ratchet.json")
	basePath := filepath.Join(tmp, "base.json")
	badJSON := filepath.Join(tmp, "bad.json")
	for p, body := range map[string]string{
		reportPath:  `{"Issues":[{"FromLinter":"gocyclo","Text":"cyclomatic complexity 11 of func ` + "`f`" + ` is high (> 10)","Pos":{"Filename":"pkg/a.go","Line":1}}]}`,
		ratchetPath: `{"version":1,"linters":["gocyclo"],"files":{"pkg/a.go":{"gocyclo":{"count":1,"max":11,"sum":11}}}}`,
		basePath:    `{"version":1,"linters":["gocyclo"],"files":{}}`,
		badJSON:     "{",
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	failArgs := [][]string{
		{"unknown"}, {"patch-driver", "--bad"}, {"generate", "--bad"}, {"generate"},
		{"generate", "--report", filepath.Join(tmp, "no.json"), "--out", ratchetPath},
		{"generate", "--report", badJSON, "--out", ratchetPath},
		{"check", "--bad"}, {"check"},
		{"check", "--report", filepath.Join(tmp, "no.json"), "--ratchet", ratchetPath},
		{"check", "--report", badJSON, "--ratchet", ratchetPath},
		{"check", "--report", reportPath, "--ratchet", filepath.Join(tmp, "no.json")},
		{"check", "--report", reportPath, "--ratchet", badJSON},
		{"check", "--report", reportPath, "--ratchet", ratchetPath, "--base-ratchet", filepath.Join(tmp, "no.json")},
		{"check", "--report", reportPath, "--ratchet", ratchetPath, "--base-ratchet", badJSON},
		{"check", "--report", reportPath, "--ratchet", ratchetPath, "--base-ratchet", basePath},
	}
	for _, args := range failArgs {
		var stdout, stderr bytes.Buffer
		if run(args, strings.NewReader("{"), &stdout, &stderr) == 0 {
			t.Fatalf("args %v unexpectedly succeeded", args)
		}
	}
}

func cloneRatchet(in Ratchet) Ratchet {
	out := Ratchet{Version: in.Version, Linters: append([]string(nil), in.Linters...), Files: make(map[string]map[string]LinterCeiling, len(in.Files))}
	for p, m := range in.Files {
		copyMap := make(map[string]LinterCeiling, len(m))
		for k, v := range m {
			copyMap[k] = v
		}
		out.Files[p] = copyMap
	}
	return out
}
