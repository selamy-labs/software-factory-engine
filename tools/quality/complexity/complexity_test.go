package main

import (
	"bytes"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestComplexityCalculation(t *testing.T) {
	src := `package sample

func simple() int {
	return 42
}

func nested(a, b int) int {
	if a > 0 {
		if b > 0 {
			for i := 0; i < 10; i++ {
				if i%2 == 0 {
					return i
				}
			}
		}
	}
	return 0
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "sample.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("expected 2 functions, got %d", len(stats))
	}

	for _, s := range stats {
		if s.FuncName == "simple" && s.Complexity != 0 {
			t.Errorf("expected simple to have complexity 0, got %d", s.Complexity)
		}
		if s.FuncName == "nested" && s.Complexity != 10 {
			t.Errorf("expected nested to have complexity 10, got %d", s.Complexity)
		}
	}
}

func TestAnalyzeFile_MissingFile(t *testing.T) {
	_, err := AnalyzeFile("/nonexistent/file.go")
	if err == nil {
		t.Fatal("expected error on nonexistent file, got nil")
	}
}

func TestSwitchAndSelectArmComplexity(t *testing.T) {
	src := `package sample

func inSwitch(a, b, c, d, e, f bool) {
	switch x := 1; x {
	case 1:
		if a {
			if b {
				if c {
					if d {
						if e {
							if f {
							}
						}
					}
				}
			}
		}
	}
}

func inSelect(a, b, c, d, e, f bool, ch chan bool) {
	select {
	case <-ch:
		if a {
			if b {
				if c {
					if d {
						if e {
							if f {
							}
						}
					}
				}
			}
		}
	}
}

func inTypeSwitch(x any) {
	switch v := x.(type) {
	case int:
		if v > 0 {
			if v > 10 {
			}
		}
	}
}

func inTypeSwitchWithInit(x any) {
	switch y := x; v := y.(type) {
	case string:
		if len(v) > 0 {
		}
	}
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "switch_select.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}
	byName := make(map[string]int)
	for _, s := range stats {
		byName[s.FuncName] = s.Complexity
	}

	// inSwitch: switch (+1), if a (+2), if b (+3), if c (+4), if d (+5), if e (+6), if f (+7) = 28
	if score := byName["inSwitch"]; score != 28 {
		t.Errorf("expected inSwitch to score 28, got %d", score)
	}
	// inSelect: select (+1), if a (+2), if b (+3), if c (+4), if d (+5), if e (+6), if f (+7) = 28
	if score := byName["inSelect"]; score != 28 {
		t.Errorf("expected inSelect to score 28, got %d", score)
	}
	// inTypeSwitch: switch (+1), if v > 0 (+2), if v > 10 (+3) = 6
	if score := byName["inTypeSwitch"]; score != 6 {
		t.Errorf("expected inTypeSwitch to score 6, got %d", score)
	}
	if score := byName["inTypeSwitchWithInit"]; score != 3 {
		t.Errorf("expected inTypeSwitchWithInit to score 3, got %d", score)
	}
}

func TestRangeAndForVariants(t *testing.T) {
	src := `package sample

func loopVariants(items []int) {
	for i, v := range items {
		if i > 0 && v > 0 {
		}
	}
	for _, v := range items {
		if v < 0 {
		}
	}
	for range items {
	}
	for i := 0; i < 5; i++ {
	}
	i := 0
	for i < 5 {
		i++
	}
	for {
		break
	}
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "loops.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("expected 1 function, got %d", len(stats))
	}
	// range 1: for (+1), if (+2), && (+1) = 4
	// range 2: for (+1), if (+2) = 3
	// range 3: for (+1) = 1
	// for 1: for (+1) = 1
	// for 2: for (+1) = 1
	// for 3: for (+1) = 1
	// total = 11
	if stats[0].Complexity != 11 {
		t.Errorf("expected loopVariants to score 11, got %d", stats[0].Complexity)
	}
}

func TestLabeledLoopsAndBranches(t *testing.T) {
	src := `package sample

func labeled() {
Outer:
	for i := 0; i < 5; i++ {
		for j := 0; j < 5; j++ {
			if i == j {
				continue Outer
			}
			if i > j {
				break Outer
			}
		}
	}
}

func withGoto() {
	goto Target
Target:
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "labeled.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}
	byName := make(map[string]int)
	for _, s := range stats {
		byName[s.FuncName] = s.Complexity
	}

	// labeled: for (+1), for (+2), if (+3), continue Outer (+1), if (+3), break Outer (+1) = 11
	if score := byName["labeled"]; score != 11 {
		t.Errorf("expected labeled to score 11, got %d", score)
	}
	// withGoto: goto Target (+1) = 1
	if score := byName["withGoto"]; score != 1 {
		t.Errorf("expected withGoto to score 1, got %d", score)
	}
}

func TestBooleanSequences(t *testing.T) {
	src := `package sample

func boolHeavy(a, b, c, d, e bool) bool {
	x := a && b && c
	y := a || b || c
	z := (a && b) || (c && d)
	return x || y || z
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "bools.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("expected 1 function, got %d", len(stats))
	}
	// x: a && b && c (+1)
	// y: a || b || c (+1)
	// z: (a && b) || (c && d) (+1 for &&, +1 for ||, +1 for &&) = 3
	// return: x || y || z (+1)
	// total = 6
	if stats[0].Complexity != 6 {
		t.Errorf("expected boolHeavy to score 6, got %d", stats[0].Complexity)
	}
}

func TestDirectRecursion(t *testing.T) {
	src := `package sample

func factorial(n int) int {
	if n <= 1 {
		return 1
	}
	return n * factorial(n-1)
}

type Counter struct {
	val int
}

func (c *Counter) CountDown(n int) int {
	if n <= 0 {
		return c.val
	}
	return (c.CountDown)(n - 1)
}

type GenericCounter[T any] struct {
	val T
}

func (g GenericCounter[T]) Get() T {
	return g.val
}

func (g *GenericCounter[T]) Recurse(n int) {
	if n > 0 {
		g.Recurse(n - 1)
	}
}

type MultiGeneric[K comparable, V any] struct{}

func (m MultiGeneric[K, V]) Empty() bool {
	return true
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "recursion.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}
	byName := make(map[string]int)
	for _, s := range stats {
		byName[s.FuncName] = s.Complexity
	}

	// factorial: if (+1), recursion (+1) = 2
	if score := byName["factorial"]; score != 2 {
		t.Errorf("expected factorial to score 2, got %d", score)
	}
	// (*Counter).CountDown: if (+1), recursion (+1) = 2
	if score := byName["(*Counter).CountDown"]; score != 2 {
		t.Errorf("expected (*Counter).CountDown to score 2, got %d", score)
	}
	if score := byName["(*GenericCounter).Recurse"]; score != 2 {
		t.Errorf("expected (*GenericCounter).Recurse to score 2, got %d", score)
	}
}

func TestElseIfVsElse(t *testing.T) {
	src := `package sample

func chainedIf(a, b, c int) {
	if initVal := a; initVal > 0 {
	} else if b > 0 {
		if c > 0 {
		}
	} else {
		if c < 0 {
		}
	}
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "elseif.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}
	// if initVal := a; initVal > 0 (+1)
	// else if b > 0 (+1, nesting not incremented)
	//   if c > 0 (+2, nesting is 1)
	// else (+1, nesting incremented)
	//   if c < 0 (+2, nesting is 1)
	// total = 1 + 1 + 2 + 1 + 2 = 7
	if stats[0].Complexity != 7 {
		t.Errorf("expected chainedIf to score 7, got %d", stats[0].Complexity)
	}
}

func TestFuncLit(t *testing.T) {
	src := `package sample

func withClosure(items []int) {
	fn := func(x int) bool {
		if x > 0 {
			return true
		}
		return false
	}
	_ = fn
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "closure.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}
	// withClosure has a FuncLit with nesting+1 (nesting=1), if x > 0 (+2) = 2
	if stats[0].Complexity != 2 {
		t.Errorf("expected withClosure to score 2, got %d", stats[0].Complexity)
	}
}

func createMainSampleFile(t *testing.T) string {
	t.Helper()
	src := `package sample

func okFunc() int {
	return 1
}

func complexFunc(a, b, c, d, e, f, g bool) {
	if a {
		if b {
			if c {
				if d {
					if e {
						if f {
							if g {
							}
						}
					}
				}
			}
		}
	}
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "main_sample.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRealMain_InvalidFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"-invalid-flag"}, &stdout, &stderr); code != 2 {
		t.Errorf("expected code 2 for invalid flag, got %d", code)
	}
}

func TestRealMain_MissingFile(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"/nonexistent/dir/file.go"}, &stdout, &stderr); code != 1 {
		t.Errorf("expected code 1 for missing file, got %d", code)
	}
}

func TestRealMain_OverNotExceeded(t *testing.T) {
	path := createMainSampleFile(t)
	var stdout, stderr bytes.Buffer
	code := realMain([]string{"-over", "50", path}, &stdout, &stderr)
	if code != 0 || stdout.Len() != 0 {
		t.Errorf("expected code 0 and empty stdout for over=50, got %d; stdout: %s", code, stdout.String())
	}
}

func TestRealMain_OverExceeded(t *testing.T) {
	path := createMainSampleFile(t)
	var stdout, stderr bytes.Buffer
	code := realMain([]string{"-over", "15", path}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stdout.String(), "complexFunc") {
		t.Errorf("expected code 1 mentioning complexFunc, got %d; stdout: %s", code, stdout.String())
	}
}

func TestRealMain_DefaultRunOver10(t *testing.T) {
	path := createMainSampleFile(t)
	var stdout, stderr bytes.Buffer
	code := realMain([]string{path}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stdout.String(), "complexFunc") {
		t.Errorf("expected code 1 for default run over 10, got %d; stdout: %s", code, stdout.String())
	}
}

func TestRealMain_ExplicitZeroOverOutputsAll(t *testing.T) {
	path := createMainSampleFile(t)
	var stdout, stderr bytes.Buffer
	code := realMain([]string{"-over", "0", path}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "okFunc") {
		t.Errorf("expected code 0 for over=0, got %d", code)
	}
}

func TestRealMain_EmptyPaths(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := realMain([]string{"-over", "9999"}, &stdout, &stderr); code != 0 {
		t.Errorf("expected code 0 for empty paths, got %d", code)
	}
}

func setupCollectFilesDir(t *testing.T) (string, string, string) {
	t.Helper()
	tmp := t.TempDir()
	goFile := filepath.Join(tmp, "a.go")
	testFile := filepath.Join(tmp, "a_test.go")
	txtFile := filepath.Join(tmp, "a.txt")
	vendorDir := filepath.Join(tmp, "vendor", "lib")
	vendorFile := filepath.Join(vendorDir, "v.go")

	if err := os.MkdirAll(vendorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{goFile, testFile, txtFile, vendorFile} {
		if err := os.WriteFile(f, []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return tmp, goFile, txtFile
}

func TestCollectFiles_Directory(t *testing.T) {
	tmp, goFile, _ := setupCollectFilesDir(t)
	files, err := CollectFiles([]string{tmp})
	if err != nil || len(files) != 1 || files[0] != goFile {
		t.Fatalf("expected only [a.go], got %v (err=%v)", files, err)
	}
}

func TestCollectFiles_SingleFile(t *testing.T) {
	_, goFile, _ := setupCollectFilesDir(t)
	single, err := CollectFiles([]string{goFile})
	if err != nil || len(single) != 1 {
		t.Fatalf("expected 1 file, got %v (err=%v)", single, err)
	}
}

func TestCollectFiles_NonGoFile(t *testing.T) {
	_, _, txtFile := setupCollectFilesDir(t)
	none, err := CollectFiles([]string{txtFile})
	if err != nil || len(none) != 0 {
		t.Fatalf("expected 0 files for txt, got %v", none)
	}
}

func TestCollectFiles_MissingPath(t *testing.T) {
	if _, err := CollectFiles([]string{"/nonexistent/path"}); err == nil {
		t.Fatal("expected error on nonexistent path, got nil")
	}
}

func TestEdgeCasesAndReceivers(t *testing.T) {
	// Bad receiver expression
	bad := recvString(&ast.BasicLit{Kind: token.INT, Value: "42"})
	if bad != "BADRECV" {
		t.Errorf("expected BADRECV, got %s", bad)
	}

	// DirectRecursive on nil body
	fnNoBody := &ast.FuncDecl{Name: &ast.Ident{Name: "stub"}}
	if directRecursive(fnNoBody) {
		t.Error("expected false for fn with nil body")
	}
	if computeComplexity(fnNoBody) != 0 {
		t.Error("expected 0 for fn with nil body")
	}

	// DirectRecursive on unresolved receiver
	fnDifferentRecv := &ast.FuncDecl{
		Name: &ast.Ident{Name: "Recur"},
		Recv: &ast.FieldList{List: []*ast.Field{{
			Names: []*ast.Ident{{Name: "r"}},
			Type:  &ast.Ident{Name: "Receiver"},
		}}},
		Body: &ast.BlockStmt{
			List: []ast.Stmt{
				&ast.ExprStmt{
					X: &ast.CallExpr{
						Fun: &ast.SelectorExpr{
							X:   &ast.Ident{Name: "other"},
							Sel: &ast.Ident{Name: "Recur"},
						},
					},
				},
			},
		},
	}
	if directRecursive(fnDifferentRecv) {
		t.Error("expected false when calling method on different receiver identifier")
	}

	// CheckFile on invalid Go syntax
	tmp := t.TempDir()
	badGo := filepath.Join(tmp, "bad.go")
	if err := os.WriteFile(badGo, []byte("package bad\nfunc ( {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	_, err := checkFile(&out, badGo, 15)
	if err == nil {
		t.Error("expected error from checkFile on invalid syntax")
	}
	_, err = checkFiles(&out, []string{badGo}, 15)
	if err == nil {
		t.Error("expected error from checkFiles when file has invalid syntax")
	}
}

func TestMutualRecursionCycleDetection(t *testing.T) {
	// Sol 6.1's exact reproducer:
	src := `package sample
func high(n int) int {
	if n > 0 { n-- }
	if n > 1 { n-- }
	if n > 2 { n-- }
	if n > 3 { n-- }
	if n > 4 { n-- }
	if n > 5 { n-- }
	if n > 6 { n-- }
	if n > 7 { n-- }
	if n > 8 { n-- }
	if n > 9 { n-- }
	if n > 10 { n-- }
	if n > 11 { n-- }
	if n > 12 { n-- }
	if n > 13 { n-- }
	if n > 14 { n-- }
	return peer(n)
}
func peer(n int) int { if n > 0 { return high(n-1) }; return 0 }
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "mutual.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}

	scores := make(map[string]int)
	for _, s := range stats {
		scores[s.FuncName] = s.Complexity
	}

	// high has 15 if statements (15) + 1 (mutual recursion) = 16
	if scores["high"] != 16 {
		t.Errorf("expected high to have complexity 16, got %d", scores["high"])
	}
	// peer has 1 if statement (1) + 1 (mutual recursion) = 2
	if scores["peer"] != 2 {
		t.Errorf("expected peer to have complexity 2, got %d", scores["peer"])
	}

	// Verify that checking this file against over=15 reports 1 violation
	var out bytes.Buffer
	violations, err := checkFile(&out, path, 15)
	if err != nil {
		t.Fatalf("checkFile failed: %v", err)
	}
	if violations != 1 {
		t.Errorf("expected 1 violation for over=15, got %d", violations)
	}
	if !strings.Contains(out.String(), "16 sample high") {
		t.Errorf("expected output to contain '16 sample high', got: %s", out.String())
	}
}

func TestMutualRecursionMethodCycle(t *testing.T) {
	src := `package sample
type Worker struct{}
func (w *Worker) StepA(n int) {
	if n > 0 {
		w.StepB(n - 1)
	}
}
func (w *Worker) StepB(n int) {
	if n > 0 {
		w.StepA(n - 1)
	}
}
`
	tmp := t.TempDir()
	path := filepath.Join(tmp, "methods.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := AnalyzeFile(path)
	if err != nil {
		t.Fatalf("AnalyzeFile failed: %v", err)
	}

	scores := make(map[string]int)
	for _, s := range stats {
		scores[s.FuncName] = s.Complexity
	}

	// StepA: 1 if + 1 mutual recursion = 2
	if scores["(*Worker).StepA"] != 2 {
		t.Errorf("expected (*Worker).StepA to have complexity 2, got %d", scores["(*Worker).StepA"])
	}
	// StepB: 1 if + 1 mutual recursion = 2
	if scores["(*Worker).StepB"] != 2 {
		t.Errorf("expected (*Worker).StepB to have complexity 2, got %d", scores["(*Worker).StepB"])
	}
}
