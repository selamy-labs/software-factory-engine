package archcheck_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/selamy-labs/software-factory-engine/tools/go/archcheck"
)

type diagRecord struct {
	pos     token.Pos
	message string
}

type fakeImporter struct {
	pkgs map[string]*types.Package
}

func newFakeImporter() *fakeImporter {
	imp := &fakeImporter{pkgs: make(map[string]*types.Package)}

	stringType := types.Typ[types.String]
	boolType := types.Typ[types.Bool]
	errorType := types.Universe.Lookup("error").Type()

	// os
	osPkg := types.NewPackage("os", "os")
	sigGetenv := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "key", stringType)),
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "", stringType)), false)
	sigLookupEnv := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "key", stringType)),
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "", stringType), types.NewVar(token.NoPos, osPkg, "", boolType)), false)
	sigEnviron := types.NewSignatureType(nil, nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "", types.NewSlice(stringType))), false)
	sigExpand := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "s", stringType), types.NewVar(token.NoPos, osPkg, "mapping", sigGetenv)),
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "", stringType)), false)
	sigStartProcess := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "name", stringType), types.NewVar(token.NoPos, osPkg, "argv", types.NewSlice(stringType)), types.NewVar(token.NoPos, osPkg, "attr", types.Typ[types.UnsafePointer])),
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "", types.Typ[types.UnsafePointer]), types.NewVar(token.NoPos, osPkg, "", errorType)), false)
	sigReadFile := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "name", stringType)),
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "", types.NewSlice(types.Typ[types.Byte])), types.NewVar(token.NoPos, osPkg, "", errorType)), false)

	fileInfoIface := types.NewInterfaceType([]*types.Func{
		types.NewFunc(token.NoPos, osPkg, "Name", types.NewSignatureType(nil, nil, nil, nil, types.NewTuple(types.NewVar(token.NoPos, osPkg, "", stringType)), false)),
	}, nil)
	fileInfoIface.Complete()
	fileInfoNamed := types.NewNamed(types.NewTypeName(token.NoPos, osPkg, "FileInfo", nil), fileInfoIface, nil)

	osPkg.Scope().Insert(types.NewFunc(token.NoPos, osPkg, "Getenv", sigGetenv))
	osPkg.Scope().Insert(types.NewFunc(token.NoPos, osPkg, "LookupEnv", sigLookupEnv))
	osPkg.Scope().Insert(types.NewFunc(token.NoPos, osPkg, "Environ", sigEnviron))
	osPkg.Scope().Insert(types.NewFunc(token.NoPos, osPkg, "Expand", sigExpand))
	osPkg.Scope().Insert(types.NewFunc(token.NoPos, osPkg, "ExpandEnv", sigGetenv))
	sigSetenv := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "key", stringType), types.NewVar(token.NoPos, osPkg, "value", stringType)),
		types.NewTuple(types.NewVar(token.NoPos, osPkg, "", errorType)), false)
	osPkg.Scope().Insert(types.NewFunc(token.NoPos, osPkg, "Setenv", sigSetenv))
	osPkg.Scope().Insert(types.NewFunc(token.NoPos, osPkg, "StartProcess", sigStartProcess))
	osPkg.Scope().Insert(types.NewFunc(token.NoPos, osPkg, "ReadFile", sigReadFile))
	osPkg.Scope().Insert(types.NewTypeName(token.NoPos, osPkg, "FileInfo", fileInfoNamed))
	osPkg.MarkComplete()
	imp.pkgs["os"] = osPkg

	// syscall
	sysPkg := types.NewPackage("syscall", "syscall")
	sigForkExec := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, sysPkg, "argv0", stringType), types.NewVar(token.NoPos, sysPkg, "argv", types.NewSlice(stringType)), types.NewVar(token.NoPos, sysPkg, "attr", types.Typ[types.UnsafePointer])),
		types.NewTuple(types.NewVar(token.NoPos, sysPkg, "", types.Typ[types.Int]), types.NewVar(token.NoPos, sysPkg, "", errorType)), false)
	sigExec := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, sysPkg, "argv0", stringType), types.NewVar(token.NoPos, sysPkg, "argv", types.NewSlice(stringType)), types.NewVar(token.NoPos, sysPkg, "envv", types.NewSlice(stringType))),
		types.NewTuple(types.NewVar(token.NoPos, sysPkg, "", errorType)), false)
	sysPkg.Scope().Insert(types.NewFunc(token.NoPos, sysPkg, "Getenv", sigLookupEnv))
	sysPkg.Scope().Insert(types.NewFunc(token.NoPos, sysPkg, "ForkExec", sigForkExec))
	sysPkg.Scope().Insert(types.NewFunc(token.NoPos, sysPkg, "Exec", sigExec))
	sysPkg.Scope().Insert(types.NewFunc(token.NoPos, sysPkg, "StartProcess", sigForkExec))
	sysPkg.Scope().Insert(types.NewFunc(token.NoPos, sysPkg, "Environ", sigEnviron))
	sigSyscall := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(
			types.NewVar(token.NoPos, sysPkg, "trap", types.Typ[types.Uintptr]),
			types.NewVar(token.NoPos, sysPkg, "a1", types.Typ[types.Uintptr]),
			types.NewVar(token.NoPos, sysPkg, "a2", types.Typ[types.Uintptr]),
			types.NewVar(token.NoPos, sysPkg, "a3", types.Typ[types.Uintptr]),
		),
		types.NewTuple(types.NewVar(token.NoPos, sysPkg, "r1", types.Typ[types.Uintptr]), types.NewVar(token.NoPos, sysPkg, "r2", types.Typ[types.Uintptr]), types.NewVar(token.NoPos, sysPkg, "err", errorType)), false)
	sysPkg.Scope().Insert(types.NewFunc(token.NoPos, sysPkg, "Syscall", sigSyscall))
	sigKill := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, sysPkg, "pid", types.Typ[types.Int]), types.NewVar(token.NoPos, sysPkg, "sig", types.Typ[types.Int])),
		types.NewTuple(types.NewVar(token.NoPos, sysPkg, "", errorType)), false)
	sysPkg.Scope().Insert(types.NewFunc(token.NoPos, sysPkg, "Kill", sigKill))
	sysPkg.MarkComplete()
	imp.pkgs["syscall"] = sysPkg

	// golang.org/x/sys/unix
	unixPkg := types.NewPackage("golang.org/x/sys/unix", "unix")
	unixPkg.Scope().Insert(types.NewFunc(token.NoPos, unixPkg, "Exec", sigExec))
	unixPkg.Scope().Insert(types.NewFunc(token.NoPos, unixPkg, "ForkExec", sigForkExec))
	sigUnixKill := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, unixPkg, "pid", types.Typ[types.Int]), types.NewVar(token.NoPos, unixPkg, "sig", types.Typ[types.Int])),
		types.NewTuple(types.NewVar(token.NoPos, unixPkg, "", errorType)), false)
	unixPkg.Scope().Insert(types.NewFunc(token.NoPos, unixPkg, "Kill", sigUnixKill))
	unixPkg.MarkComplete()
	imp.pkgs["golang.org/x/sys/unix"] = unixPkg

	// internal/credentials
	credPkg := types.NewPackage("github.com/selamy-labs/software-factory-engine/internal/credentials", "credentials")
	credPkg.Scope().Insert(types.NewFunc(token.NoPos, credPkg, "Getenv", sigGetenv))
	credPkg.Scope().Insert(types.NewFunc(token.NoPos, credPkg, "LookupEnv", sigLookupEnv))
	credPkg.MarkComplete()
	imp.pkgs["github.com/selamy-labs/software-factory-engine/internal/credentials"] = credPkg

	// os/exec
	execPkg := types.NewPackage("os/exec", "exec")
	sigCommand := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, execPkg, "name", stringType)),
		types.NewTuple(types.NewVar(token.NoPos, execPkg, "", types.Typ[types.UnsafePointer])), false)
	execPkg.Scope().Insert(types.NewFunc(token.NoPos, execPkg, "Command", sigCommand))
	execPkg.MarkComplete()
	imp.pkgs["os/exec"] = execPkg

	// strings
	strPkg := types.NewPackage("strings", "strings")
	sigToLower := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, strPkg, "s", stringType)),
		types.NewTuple(types.NewVar(token.NoPos, strPkg, "", stringType)), false)
	sigJoin := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, strPkg, "elems", types.NewSlice(stringType)), types.NewVar(token.NoPos, strPkg, "sep", stringType)),
		types.NewTuple(types.NewVar(token.NoPos, strPkg, "", stringType)), false)
	strPkg.Scope().Insert(types.NewFunc(token.NoPos, strPkg, "ToLower", sigToLower))
	strPkg.Scope().Insert(types.NewFunc(token.NoPos, strPkg, "Join", sigJoin))
	strPkg.MarkComplete()
	imp.pkgs["strings"] = strPkg

	// context
	ctxPkg := types.NewPackage("context", "context")
	ctxIface := types.NewInterfaceType(nil, nil)
	ctxIface.Complete()
	ctxNamed := types.NewNamed(types.NewTypeName(token.NoPos, ctxPkg, "Context", nil), ctxIface, nil)
	ctxPkg.Scope().Insert(types.NewTypeName(token.NoPos, ctxPkg, "Context", ctxNamed))
	ctxPkg.MarkComplete()
	imp.pkgs["context"] = ctxPkg

	// internal/procrun
	procPkg := types.NewPackage("github.com/selamy-labs/software-factory-engine/internal/procrun", "procrun")
	optNamed := types.NewNamed(types.NewTypeName(token.NoPos, procPkg, "Options", nil), types.NewStruct(nil, nil), nil)
	progNamed := types.NewNamed(types.NewTypeName(token.NoPos, procPkg, "Program", nil), types.NewStruct(nil, nil), nil)
	sigProcRun := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(
			types.NewVar(token.NoPos, procPkg, "ctx", ctxNamed),
			types.NewVar(token.NoPos, procPkg, "opt", optNamed),
			types.NewVar(token.NoPos, procPkg, "prog", types.NewInterfaceType(nil, nil)),
			types.NewVar(token.NoPos, procPkg, "args", types.NewSlice(stringType)),
		),
		types.NewTuple(types.NewVar(token.NoPos, procPkg, "", types.Typ[types.Int]), types.NewVar(token.NoPos, procPkg, "", errorType)), true)
	sigNewProg := types.NewSignatureType(nil, nil, nil, nil, types.NewTuple(types.NewVar(token.NoPos, procPkg, "", progNamed)), false)
	sigPathProg := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, procPkg, "path", stringType)),
		types.NewTuple(types.NewVar(token.NoPos, procPkg, "", progNamed)), false)
	procPkg.Scope().Insert(types.NewTypeName(token.NoPos, procPkg, "Program", progNamed))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewGitProgram", sigNewProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewGHProgram", sigNewProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewRecordingPythonProgram", sigNewProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewShellProgram", sigNewProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewDuProgram", sigNewProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewBazelProgram", sigPathProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewOpenCodeProgram", sigPathProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewLauncherProgram", sigPathProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewPodmanProgram", sigPathProg))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "NewRunnerProgram", sigPathProg))
	procPkg.Scope().Insert(types.NewTypeName(token.NoPos, procPkg, "Options", optNamed))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "Run", sigProcRun))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "Output", sigProcRun))
	procPkg.Scope().Insert(types.NewFunc(token.NoPos, procPkg, "CombinedOutput", sigProcRun))
	procPkg.MarkComplete()
	imp.pkgs["github.com/selamy-labs/software-factory-engine/internal/procrun"] = procPkg

	// path/filepath
	fpPkg := types.NewPackage("path/filepath", "filepath")
	sigFpJoin := types.NewSignatureType(nil, nil, nil,
		types.NewTuple(types.NewVar(token.NoPos, fpPkg, "elem", types.NewSlice(stringType))),
		types.NewTuple(types.NewVar(token.NoPos, fpPkg, "", stringType)), true)
	fpPkg.Scope().Insert(types.NewFunc(token.NoPos, fpPkg, "Join", sigFpJoin))
	fpPkg.MarkComplete()
	imp.pkgs["path/filepath"] = fpPkg

	// internal/trustedrepo
	trPkg := types.NewPackage("github.com/selamy-labs/software-factory-engine/internal/trustedrepo", "trustedrepo")
	gitNamed := types.NewNamed(types.NewTypeName(token.NoPos, trPkg, "Git", nil), types.NewStruct(nil, nil), nil)
	trPkg.Scope().Insert(types.NewTypeName(token.NoPos, trPkg, "Git", gitNamed))
	trPkg.MarkComplete()
	imp.pkgs["github.com/selamy-labs/software-factory-engine/internal/trustedrepo"] = trPkg

	// github.com/go-git/go-git/v5
	goGitPkg := types.NewPackage("github.com/go-git/go-git/v5", "git")
	goGitPkg.MarkComplete()
	imp.pkgs["github.com/go-git/go-git/v5"] = goGitPkg

	return imp
}

func (f *fakeImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := f.pkgs[path]; ok {
		return pkg, nil
	}
	pkg := types.NewPackage(path, path)
	f.pkgs[path] = pkg
	return pkg, nil
}

func runAnalyzerOnSource(t *testing.T, pkgPath, filename, src string) []diagRecord {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}

	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}

	conf := &types.Config{
		Importer: newFakeImporter(),
	}
	pkg, err := conf.Check(pkgPath, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("type check error: %v", err)
	}

	var diags []diagRecord
	pass := &analysis.Pass{
		Analyzer:  archcheck.Analyzer,
		Fset:      fset,
		Files:     []*ast.File{file},
		Pkg:       pkg,
		TypesInfo: info,
		Report: func(d analysis.Diagnostic) {
			diags = append(diags, diagRecord{pos: d.Pos, message: d.Message})
		},
	}

	if _, err := archcheck.Analyzer.Run(pass); err != nil {
		t.Fatalf("analyzer run error: %v", err)
	}
	return diags
}

func TestProcessBoundaries(t *testing.T) {
	src := `package unauthorized

import (
	"os"
	"os/exec"
	"syscall"
)

func Bad() {
	_ = exec.Command("ls")
	_, _ = os.StartProcess("ls", nil, nil)
	_, _ = syscall.ForkExec("ls", nil, nil)
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) < 3 {
		t.Fatalf("expected at least 3 diagnostics, got %d: %+v", len(diags), diags)
	}
	hasExecImport := false
	hasStartProcess := false
	hasForkExec := false
	for _, d := range diags {
		if strings.Contains(d.message, "os/exec may only be imported") {
			hasExecImport = true
		}
		if strings.Contains(d.message, "os.StartProcess may only be used") {
			hasStartProcess = true
		}
		if strings.Contains(d.message, "syscall.ForkExec may only be used") {
			hasForkExec = true
		}
	}
	if !hasExecImport || !hasStartProcess || !hasForkExec {
		t.Fatalf("missing expected diagnostics: exec=%v, startProcess=%v, forkExec=%v in %+v", hasExecImport, hasStartProcess, hasForkExec, diags)
	}
}

func TestEnvironmentBoundaries_BypassForms(t *testing.T) {
	TestEnvironmentBoundaries_AllBypassForms(t)
}

func TestEnvironmentBoundaries_AllBypassForms(t *testing.T) {
	src := `package unauthorized

import (
	"os"
	"strings"
	"syscall"
)

func BadEnv() {
	// Sol Form 2: Parenthesized os.Getenv with runtime string construction
	_ = (os.Getenv)(strings.Join([]string{"FACT", "ORY_UNREVIEWED"}, ""))

	// Sol Form 3: Function value assignment
	fn := os.Getenv
	_ = fn("ANY")

	// Argon Form 1: Composite literal wrapping
	fns := []func(string) string{os.Getenv}
	_ = fns[0]("ANY")

	// Argon Form 1b: Direct constant unreviewed read
	_ = os.Getenv("GITHUB_TOKEN")

	// LookupEnv
	_, _ = os.LookupEnv("ANY")

	// syscall.Getenv
	_, _ = syscall.Getenv("ANY")

	// os.Environ
	_ = os.Environ()

	// os.Expand with os.Getenv
	_ = os.Expand("${FOO}", os.Getenv)
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) < 8 {
		t.Fatalf("expected at least 8 diagnostics for all bypass forms, got %d: %+v", len(diags), diags)
	}
}

func TestGitExecutionBoundaries_BypassForms(t *testing.T) {
	src := `package unauthorized

import (
	"context"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func BadGitCalls(ctx context.Context) {
	// Sol Form 1: "gi" + strings.ToLower("T")
	_, _ = procrun.Run(ctx, procrun.Options{}, "gi" + strings.ToLower("T"), "status")

	// strings.ToLower("GIT")
	_, _ = procrun.Run(ctx, procrun.Options{}, strings.ToLower("GIT"), "status")

	// String literal "git"
	_, _ = procrun.Run(ctx, procrun.Options{}, "git", "status")

	// Constant gitBin
	const gitBin = "git"
	_, _ = procrun.Run(ctx, procrun.Options{}, gitBin, "status")

	// Shell invocation of git
	_, _ = procrun.Run(ctx, procrun.Options{}, "/bin/sh", "-c", "git status")
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) < 5 {
		t.Fatalf("expected at least 5 diagnostics for git execution bypass forms, got %d: %+v", len(diags), diags)
	}
}

func TestGitMetadataBoundaries_BypassForms(t *testing.T) {
	src := `package unauthorized

import (
	"os"
)

func BadGit() {
	// Argon Form 2: os.ReadFile inside binary expression
	base := "other"
	if base == func() string { _, _ = os.ReadFile(".git/config"); return "" }() {
	}

	// Direct .git metadata access
	_, _ = os.ReadFile(".git/HEAD")
	_, _ = os.ReadFile("foo/.git/HEAD")
	_, _ = os.ReadFile("packed-refs")
	_, _ = os.ReadFile("alternates")
}

func GoodGit(base string, fi os.FileInfo) {
	// Allowed directory-skip comparisons
	if base == ".git" {
	}
	if base != ".git" {
	}
	if fi.Name() == ".git" {
	}
	if ".git" == base {
	}
	if ".git" == fi.Name() {
	}
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	for _, d := range diags {
		if strings.Contains(d.message, "GoodGit") {
			t.Errorf("unexpected diagnostic on GoodGit: %s", d.message)
		}
	}
	if len(diags) < 5 {
		t.Fatalf("expected at least 5 diagnostics, got %d: %+v", len(diags), diags)
	}

	// GoGitAuthorized package may use ".git"
	pubSrc := `package publisher
func Url() string {
	return ".git"
}
`
	pubDiags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/publisher", "pub.go", pubSrc)
	if len(pubDiags) != 0 {
		t.Fatalf("expected 0 diagnostics for publisher using .git, got %+v", pubDiags)
	}
}

func TestGoGitImportRestriction(t *testing.T) {
	src := `package unauth

import (
	_ "github.com/go-git/go-git/v5"
)
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) != 1 || !strings.Contains(diags[0].message, "github.com/go-git/go-git may only be imported") {
		t.Fatalf("expected go-git diagnostic, got %+v", diags)
	}
}

func TestProcessSpawnAndEnviron(t *testing.T) {
	src := `package unauth

import (
	"context"
	"os"
	"syscall"
	"golang.org/x/sys/unix"
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
	"github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
)

type Config struct {
	gitBin string
}

func BadOps(ctx context.Context, cfg Config) {
	_ = syscall.Exec("/bin/sh", nil, nil)
	_, _ = syscall.StartProcess("/bin/sh", nil, nil)
	_ = unix.Exec("/bin/sh", nil, nil)
	_ = os.Environ()
	_ = syscall.Environ()
	_ = os.Expand("hello", os.Getenv)
	_ = os.ExpandEnv("hello")
	_ = os.Setenv("UNAUTH", "1")
	var _ trustedrepo.Git

	// Selector containing git passed to procrun.Run
	_, _ = procrun.Run(ctx, procrun.Options{}, cfg.gitBin, "status")
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) < 7 {
		t.Fatalf("expected at least 7 diagnostics for spawn, environ and git selector, got %d: %+v", len(diags), diags)
	}
}

func TestCredentialsGetenvCheck(t *testing.T) {
	src := `package unauth

import (
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
)

func CheckEnvs(dynamicKey string) {
	_ = credentials.Getenv("FACTORY_UNREVIEWED_XYZ")
	_ = credentials.Getenv("UNREVIEWED_SYSTEM_VAR")
	_ = credentials.Getenv(dynamicKey)
	_, _ = credentials.LookupEnv("FACTORY_ANOTHER_UNREVIEWED")
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) < 4 {
		t.Fatalf("expected at least 4 diagnostics for unreviewed/dynamic credentials.Getenv, got %d: %+v", len(diags), diags)
	}
}

func TestSkippedPackages(t *testing.T) {
	src := `package tools

import (
	"os/exec"
)

func ToolExec() {
	_ = exec.Command("true")
}
`
	// tools/go/archcheck package should be skipped
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/tools/go/archcheck", "tool.go", src)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics for tools/go/archcheck, got %+v", diags)
	}

	// tools/deploy is NOT skipped
	diags = runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/tools/deploy", "deploy.go", src)
	if len(diags) == 0 {
		t.Fatalf("expected diagnostics for tools/deploy using os/exec, got 0")
	}

	// proto package should be skipped
	diags = runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/proto/v1", "v1.go", src)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics for proto package, got %+v", diags)
	}

	// external package should be skipped
	diags = runAnalyzerOnSource(t, "example.com/external/pkg", "ext.go", src)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics for external package, got %+v", diags)
	}
}

func TestFoldedDotGitMetadataAccess(t *testing.T) {
	src := `package unauth

import (
	"os"
	"path/filepath"
)

const dir = ".gi" + "t"

func ReadHead(clone string) {
	_, _ = os.ReadFile(filepath.Join(clone, dir, "HEAD"))
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) == 0 {
		t.Fatalf("expected diagnostic for folded .git metadata access, got 0")
	}
}

func TestProcrunConstructorAuthorization(t *testing.T) {
	src := `package unauth

import (
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func BadGit() {
	_ = procrun.NewGitProgram()
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) == 0 {
		t.Fatalf("expected diagnostic for unauthorized procrun.NewGitProgram, got 0")
	}
}

func TestFunctionValueCredentialsForbidden(t *testing.T) {
	src := `package unauth

import (
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
)

func Bad() {
	get := credentials.Getenv
	_ = get
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) == 0 {
		t.Fatalf("expected diagnostic for function-value credentials.Getenv, got 0")
	}
}

func TestFunctionValueProcrunForbidden(t *testing.T) {
	src := `package unauth

import (
	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func Bad() {
	run := procrun.Run
	_ = run
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) == 0 {
		t.Fatalf("expected diagnostic for function-value procrun.Run, got 0")
	}
}

func TestParenthesizedCredentialsGetenv(t *testing.T) {
	src := `package unauth

import (
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
)

func Bad() {
	_ = (credentials.Getenv)("FACTORY_UNREVIEWED_SECRET")
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) == 0 {
		t.Fatalf("expected diagnostic for parenthesized credentials.Getenv with unreviewed secret, got 0")
	}
}

func TestDynamicProcrunExecutableForbidden(t *testing.T) {
	src := `package unauth

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func Bad(ctx context.Context, opt procrun.Options) {
	cmd := string([]byte{'g', 'i', 't'})
	_, _ = procrun.Run(ctx, opt, cmd, "status")
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) == 0 {
		t.Fatalf("expected diagnostic for dynamically computed procrun executable, got 0")
	}
}

func TestRawSyscallAndOtherConstructors(t *testing.T) {
	src := `package unauth

import (
	"syscall"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func Bad() {
	_, _, _ = syscall.Syscall(0, 0, 0, 0)
	_ = procrun.NewShellProgram()
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", src)
	if len(diags) < 2 {
		t.Fatalf("expected at least 2 diagnostics, got %d: %+v", len(diags), diags)
	}
}

func TestKillBoundaries(t *testing.T) {
	// 1. Unauthorized package calling syscall.Kill
	unauthSrc := `package unauth

import "syscall"

func Bad() {
	_ = syscall.Kill(1234, 9)
}
`
	diags := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "unauth.go", unauthSrc)
	if len(diags) != 1 || !strings.Contains(diags[0].message, "syscall.Kill may only be used by internal/procrun") {
		t.Fatalf("expected 1 diagnostic about syscall.Kill unauthorized, got %+v", diags)
	}

	// 2. internal/procrun calling syscall.Kill with non-positive or negative literal pid
	procrunBadSrc := `package procrun

import "syscall"

func Bad() {
	_ = syscall.Kill(-1, 9)
	_ = syscall.Kill(0, 9)
}
`
	diags = runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/procrun", "procrun.go", procrunBadSrc)
	if len(diags) < 2 {
		t.Fatalf("expected at least 2 diagnostics for non-positive pids, got %d: %+v", len(diags), diags)
	}

	// 3. internal/procrun calling syscall.Kill inside safeKill / safeKillGroup
	procrunGoodSrc := `package procrun

import "syscall"

func safeKill(pid int, sig int) error {
	if pid > 1 {
		_ = syscall.Kill(pid, sig)
	}
	return nil
}

func safeKillGroup(pgid int, sig int) error {
	if pgid > 1 {
		_ = syscall.Kill(-pgid, sig)
	}
	return nil
}
`
	diags = runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/procrun", "procrun.go", procrunGoodSrc)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics for valid safeKill/safeKillGroup, got %+v", diags)
	}

	// 4. internal/procrun calling syscall.Kill outside safeKill/safeKillGroup
	procrunUnguardedSrc := `package procrun

import "syscall"

func otherFunc(pid int) {
	if pid > 1 {
		_ = syscall.Kill(pid, 9)
	}
}
`
	diags = runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/procrun", "procrun.go", procrunUnguardedSrc)
	if len(diags) != 1 || !strings.Contains(diags[0].message, "outside safeKill and safeKillGroup") {
		t.Fatalf("expected diagnostic for kill outside safeKill, got %+v", diags)
	}
}

func TestComputedProgramConstructorArgumentsRefused(t *testing.T) {
	// Form 1: NewBazelProgram(strings.Join(...)) in cmd/launcher
	src1 := `package launcher

import (
	"context"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func RunBazel(ctx context.Context) {
	_, _ = procrun.Run(ctx, procrun.Options{}, procrun.NewBazelProgram(strings.Join([]string{"b", "a", "z", "e", "l"}, "")))
}
`
	diags1 := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/cmd/launcher", "launcher.go", src1)
	if len(diags1) == 0 || !strings.Contains(diags1[0].message, "computed executable argument") {
		t.Fatalf("expected diagnostic for computed argument to NewBazelProgram, got %+v", diags1)
	}

	// Form 2: NewOpenCodeProgram("/usr/bin/" + x) in cmd/launcher
	src2 := `package launcher

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func RunOpenCode(ctx context.Context, x string) {
	_, _ = procrun.Run(ctx, procrun.Options{}, procrun.NewOpenCodeProgram("/usr/bin/" + x))
}
`
	diags2 := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/cmd/launcher", "agent.go", src2)
	if len(diags2) == 0 || !strings.Contains(diags2[0].message, "computed executable argument") {
		t.Fatalf("expected diagnostic for computed argument to NewOpenCodeProgram, got %+v", diags2)
	}

	// Form 3: NewRunnerProgram(strings.Join(...)) in internal/runner
	src3 := `package runner

import (
	"context"
	"strings"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

func RunRunner(ctx context.Context) {
	_, _ = procrun.Run(ctx, procrun.Options{}, procrun.NewRunnerProgram(strings.Join([]string{"p", "r", "e", "k"}, "")))
}
`
	diags3 := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/runner", "preflight.go", src3)
	if len(diags3) == 0 || !strings.Contains(diags3[0].message, "computed executable argument") {
		t.Fatalf("expected diagnostic for computed argument to NewRunnerProgram, got %+v", diags3)
	}

	// Form 4: Valid identifier / selector in cmd/launcher produces 0 diagnostics
	src4 := `package launcher

import (
	"context"

	"github.com/selamy-labs/software-factory-engine/internal/procrun"
)

type Config struct {
	Bazel string
}

func RunValid(ctx context.Context, cfg Config, bin string) {
	_, _ = procrun.Run(ctx, procrun.Options{}, procrun.NewBazelProgram(cfg.Bazel))
	_, _ = procrun.Run(ctx, procrun.Options{}, procrun.NewOpenCodeProgram(bin))
	_, _ = procrun.Run(ctx, procrun.Options{}, procrun.NewDuProgram())
}
`
	diags4 := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/cmd/launcher", "valid.go", src4)
	if len(diags4) != 0 {
		t.Fatalf("expected 0 diagnostics for valid identifier/selector arguments, got %+v", diags4)
	}
}

func TestLocalLauncherConstructorRestrictedToCore(t *testing.T) {
	// Arrange
	src := `package caller
import "github.com/selamy-labs/software-factory-engine/internal/procrun"
func f(path string) { _ = procrun.NewLauncherProgram(path) }
`

	// Act
	allowed := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/core", "local.go", src)
	denied := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "local.go", src)

	// Assert
	if len(allowed) != 0 || len(denied) == 0 {
		t.Fatalf("allowed=%v denied=%v", allowed, denied)
	}
}

func TestPodmanConstructorAllowsCore(t *testing.T) {
	// Arrange
	src := `package caller
import "github.com/selamy-labs/software-factory-engine/internal/procrun"
func f(path string) { _ = procrun.NewPodmanProgram(path) }
`

	// Act
	diagnostics := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/core", "podman.go", src)

	// Assert
	if len(diagnostics) != 0 {
		t.Fatalf("Core rejected: %v", diagnostics)
	}
}

func TestPodmanConstructorRejectsOtherPackages(t *testing.T) {
	// Arrange
	src := `package caller
import "github.com/selamy-labs/software-factory-engine/internal/procrun"
func f(path string) { _ = procrun.NewPodmanProgram(path) }
`

	// Act
	diagnostics := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "podman.go", src)

	// Assert
	if len(diagnostics) == 0 {
		t.Fatal("unauthorized package can use the Podman constructor")
	}
}

func TestGHConstructorRestrictedToBoard(t *testing.T) {
	// Arrange
	source := `package observer
 import "github.com/selamy-labs/software-factory-engine/internal/procrun"
 func Run(){_ = procrun.NewGHProgram()}`
	// Act
	bad := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/internal/unauth", "observer.go", source)
	good := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/cmd/factoryboard", "observer.go", source)
	// Assert
	if len(bad) == 0 || len(good) != 0 {
		t.Fatalf("bad=%v good=%v", bad, good)
	}
}

func TestRecordingPythonRestrictedToPublisher(t *testing.T) {
	// Arrange
	source := `package publisher
 import "github.com/selamy-labs/software-factory-engine/internal/procrun"
 func Run(){_ = procrun.NewRecordingPythonProgram()}`
	// Act
	bad := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/core", "publisher.go", source)
	good := runAnalyzerOnSource(t, "github.com/selamy-labs/software-factory-engine/cmd/recording-publisher", "publisher.go", source)
	// Assert
	if len(bad) == 0 || len(good) != 0 {
		t.Fatalf("unauthorized=%v authorized=%v", bad, good)
	}
}
