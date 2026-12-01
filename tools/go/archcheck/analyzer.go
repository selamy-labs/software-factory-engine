package archcheck

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

var Analyzer = &analysis.Analyzer{
	Name: "archcheck",
	Doc:  "enforces software-factory architecture boundaries on subprocesses, git invocations, and environment access",
	Run:  run,
}

var reviewedFactoryEnvs = map[string]bool{
	"FACTORY_TARGET_ALLOWLIST_PATH":      true,
	"FACTORY_TARGET_POLICY":              true,
	"FACTORY_LOCAL_START":                true,
	"FACTORY_REQUEST_URL":                true,
	"FACTORY_REQUEST_SHA256":             true,
	"FACTORY_CREDENTIALS_URL":            true,
	"FACTORY_RELEASE":                    true,
	"FACTORY_TELEMETRY_CONFIG":           true,
	"FACTORY_PROJECT":                    true,
	"FACTORY_REGION":                     true,
	"FACTORY_STATE_BUCKET":               true,
	"FACTORY_ARTIFACTS_BUCKET":           true,
	"FACTORY_WORKER_IMAGE":               true,
	"FACTORY_WORKER_SERVICE_ACCOUNT":     true,
	"FACTORY_MODEL_PARENT_SECRET":        true,
	"FACTORY_READER_APP_ID":              true,
	"FACTORY_READER_APP_KEY_SECRET":      true,
	"FACTORY_CONTROLLER_SERVICE_ACCOUNT": true,
	"FACTORY_PROFILE_PATH":               true,
	"FACTORY_RUBRIC_PATH":                true,
	"FACTORY_TENANTS_DIR":                true,
	"FACTORY_AGENT_MODEL":                true,
	"FACTORY_PUBLISHER_APP_ID":           true,
	"FACTORY_PUBLISHER_APP_KEY_SECRET":   true,
	"FACTORY_RECORDING_PUBLISHER_JOB":    true,
	"FACTORY_POLLER_MAX_DISPATCH":        true,
}
var allowedSystemEnvs = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "TERM": true, "LANG": true,
	"LC_ALL": true, "TMPDIR": true, "TZ": true, "SHELL": true, "PWD": true,
	"SHLVL": true, "_": true, "BATCH_MACHINE_TYPE": true,
}

type pkgContext struct {
	pkgPath           string
	isProcrun         bool
	isCredentials     bool
	isTrustedRepo     bool
	isGitAuthorized   bool
	isGoGitAuthorized bool
	isTelemetry       bool
}

func shouldSkipPackage(pkgPath string) bool {
	if !strings.HasPrefix(pkgPath, "github.com/selamy-labs/software-factory-engine") {
		return strings.Contains(pkgPath, "/") &&
			!strings.Contains(pkgPath, "testdata") &&
			!strings.HasPrefix(pkgPath, "badpkg") &&
			!strings.Contains(pkgPath, "mutant")
	}
	return pkgPath == "github.com/selamy-labs/software-factory-engine/tools/go/archcheck" ||
		pkgPath == "github.com/selamy-labs/software-factory-engine/tools/quality/complexity" ||
		strings.HasPrefix(pkgPath, "github.com/selamy-labs/software-factory-engine/proto")
}

func newPkgContext(pkgPath string) pkgContext {
	isProcrun := pkgPath == "github.com/selamy-labs/software-factory-engine/internal/procrun"
	isCredentials := pkgPath == "github.com/selamy-labs/software-factory-engine/internal/credentials"
	isTrustedRepo := pkgPath == "github.com/selamy-labs/software-factory-engine/internal/trustedrepo"
	isFixture := pkgPath == "github.com/selamy-labs/software-factory-engine/internal/fixture"
	isGitAuthorized := isTrustedRepo || isFixture || isProcrun
	isGoGitAuthorized := isGitAuthorized ||
		pkgPath == "github.com/selamy-labs/software-factory-engine/internal/publisher" ||
		pkgPath == "github.com/selamy-labs/software-factory-engine/internal/github" ||
		pkgPath == "github.com/selamy-labs/software-factory-engine/internal/gcp" ||
		pkgPath == "github.com/selamy-labs/software-factory-engine/cmd/publisher"
	isTelemetry := pkgPath == "github.com/selamy-labs/software-factory-engine/internal/telemetry"

	return pkgContext{
		pkgPath:           pkgPath,
		isProcrun:         isProcrun,
		isCredentials:     isCredentials,
		isTrustedRepo:     isTrustedRepo,
		isGitAuthorized:   isGitAuthorized,
		isGoGitAuthorized: isGoGitAuthorized,
		isTelemetry:       isTelemetry,
	}
}

func checkImports(pass *analysis.Pass, file *ast.File, pc pkgContext) {
	for _, imp := range file.Imports {
		pathVal, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if pathVal == "os/exec" && !pc.isProcrun {
			pass.Reportf(imp.Pos(), "os/exec may only be imported by internal/procrun")
		}
		if strings.HasPrefix(pathVal, "github.com/go-git/go-git") && !pc.isGoGitAuthorized {
			pass.Reportf(imp.Pos(), "github.com/go-git/go-git may only be imported by authorized packages")
		}
	}
}

func isSyscallSpawn(name string) bool {
	return name == "Exec" || name == "ForkExec" || name == "StartProcess"
}

func isRawSyscall(name string) bool {
	return strings.HasPrefix(name, "Syscall") || strings.HasPrefix(name, "RawSyscall")
}

func checkIdentSubprocess(pass *analysis.Pass, node *ast.Ident, p, name string, pc pkgContext) {
	if p == "os" && name == "StartProcess" && !pc.isProcrun {
		pass.Reportf(node.Pos(), "os.StartProcess may only be used by internal/procrun")
	}
	if p != "syscall" && p != "golang.org/x/sys/unix" {
		return
	}
	if !pc.isProcrun && name == "Kill" {
		pass.Reportf(node.Pos(), "%s.Kill may only be used by internal/procrun", p)
	}
	if !pc.isProcrun && isSyscallSpawn(name) {
		pass.Reportf(node.Pos(), "%s.%s may only be used by internal/procrun", p, name)
	}
	if !pc.isProcrun && !pc.isTrustedRepo && isRawSyscall(name) {
		pass.Reportf(node.Pos(), "%s.%s may only be used by internal/procrun and internal/trustedrepo", p, name)
	}
}

func isEnvGetter(name string) bool {
	return name == "Getenv" || name == "LookupEnv"
}

func isEnvModifier(name string) bool {
	return name == "Setenv" || name == "Unsetenv" || name == "Clearenv"
}

func checkOsSyscallEnv(pass *analysis.Pass, node *ast.Ident, p, name string, pc pkgContext) {
	if isEnvGetter(name) && !pc.isCredentials {
		pass.Reportf(node.Pos(), "%s.%s is forbidden outside internal/credentials", p, name)
		return
	}
	if name == "Environ" && !pc.isProcrun && !pc.isTelemetry {
		pass.Reportf(node.Pos(), "%s.Environ is forbidden outside internal/procrun and internal/telemetry", p)
		return
	}
	if isEnvModifier(name) && !pc.isCredentials && !pc.isProcrun {
		pass.Reportf(node.Pos(), "%s.%s is forbidden outside internal/credentials", p, name)
	}
}

func isExpandEnv(name string) bool {
	return name == "Expand" || name == "ExpandEnv"
}

func checkIdentEnv(pass *analysis.Pass, node *ast.Ident, p, name string, pc pkgContext) {
	if p == "os" || p == "syscall" {
		checkOsSyscallEnv(pass, node, p, name, pc)
	}
	if p == "os" && isExpandEnv(name) && !pc.isCredentials {
		pass.Reportf(node.Pos(), "os.%s is forbidden outside internal/credentials", name)
	}
}

func checkIdentGit(pass *analysis.Pass, node *ast.Ident, p, name string, pc pkgContext) {
	if p == "github.com/selamy-labs/software-factory-engine/internal/trustedrepo" && name == "Git" && !pc.isGitAuthorized {
		pass.Reportf(node.Pos(), "trustedrepo.Git is forbidden outside internal/trustedrepo")
	}
	if strings.HasPrefix(p, "github.com/go-git/go-git") && !pc.isGoGitAuthorized {
		pass.Reportf(node.Pos(), "go-git object %s.%s is forbidden outside authorized packages", p, name)
	}
}

func isProcrunPkg(pkg string) bool {
	return pkg == "github.com/selamy-labs/software-factory-engine/internal/procrun"
}

func isConstructorAuthorized(name string, pc pkgContext) bool {
	switch name {
	case "NewGitProgram", "NewTarProgram":
		return pc.isTrustedRepo
	case "NewShellProgram", "NewRunnerProgram":
		return pc.pkgPath == "github.com/selamy-labs/software-factory-engine/internal/runner"
	case "NewRecordingPythonProgram":
		return pc.pkgPath == "github.com/selamy-labs/software-factory-engine/cmd/recording-publisher"
	case "NewGHProgram":
		return pc.pkgPath == "github.com/selamy-labs/software-factory-engine/cmd/factoryboard"
	case "NewLauncherProgram", "NewPodmanProgram":
		return pc.pkgPath == "github.com/selamy-labs/software-factory-engine/core"
	case "NewBazelProgram", "NewOpenCodeProgram", "NewDuProgram":
		return pc.pkgPath == "github.com/selamy-labs/software-factory-engine/cmd/launcher"
	default:
		return false
	}
}

func isComputedArg(expr ast.Expr) bool {
	expr = unwrapExpr(expr)
	switch expr.(type) {
	case *ast.BasicLit, *ast.Ident:
		return false
	case *ast.SelectorExpr:
		return false
	default:
		return true
	}
}

func checkConstructorArgs(pass *analysis.Pass, node *ast.CallExpr, name string) {
	for _, arg := range node.Args {
		if isComputedArg(arg) {
			pass.Reportf(arg.Pos(), "computed executable argument to %s is forbidden: executable must not be dynamically computed", name)
		}
		if tv := pass.TypesInfo.Types[arg]; tv.Value != nil {
			val := constant.StringVal(tv.Value)
			if strings.Contains(strings.ToLower(val), "git") {
				pass.Reportf(arg.Pos(), "executable argument %q passes git to %s (forbidden outside internal/trustedrepo)", val, name)
			}
		}
		checkGitNameUsage(pass, arg)
	}
}

func checkProcrunConstructor(pass *analysis.Pass, node ast.Node, calleeObj types.Object, pc pkgContext) {
	if calleeObj == nil || calleeObj.Pkg() == nil || !isProcrunPkg(calleeObj.Pkg().Path()) {
		return
	}
	name := calleeObj.Name()
	if !strings.HasPrefix(name, "New") || !strings.HasSuffix(name, "Program") {
		return
	}
	if !isConstructorAuthorized(name, pc) {
		pass.Reportf(node.Pos(), "procrun.%s is forbidden outside its authorized package", name)
	}
}

func checkProcrunConstructorCall(pass *analysis.Pass, node *ast.CallExpr, calleeObj types.Object, pc pkgContext) {
	if calleeObj == nil || calleeObj.Pkg() == nil || !isProcrunPkg(calleeObj.Pkg().Path()) {
		return
	}
	name := calleeObj.Name()
	if !strings.HasPrefix(name, "New") || !strings.HasSuffix(name, "Program") {
		return
	}
	if !isConstructorAuthorized(name, pc) {
		pass.Reportf(node.Pos(), "procrun.%s is forbidden outside its authorized package", name)
	}
	checkConstructorArgs(pass, node, name)
}

func isDirectCallCallee(ancestors []ast.Node) bool {
	if len(ancestors) < 2 {
		return false
	}
	var current ast.Expr
	if expr, ok := ancestors[len(ancestors)-1].(ast.Expr); ok {
		current = expr
	} else {
		return false
	}
	for i := len(ancestors) - 2; i >= 0; i-- {
		switch parent := ancestors[i].(type) {
		case *ast.ParenExpr:
			current = parent
		case *ast.SelectorExpr:
			current = parent
		case *ast.CallExpr:
			return parent.Fun == current
		default:
			return false
		}
	}
	return false
}

func checkIdentFunctionValue(pass *analysis.Pass, node *ast.Ident, p, name string, ancestors []ast.Node) {
	if isDirectCallCallee(ancestors) {
		return
	}
	if p == "github.com/selamy-labs/software-factory-engine/internal/credentials" && isEnvGetter(name) {
		pass.Reportf(node.Pos(), "function-value reference to credentials.%s is forbidden", name)
	}
	if isProcrunPkg(p) {
		if name == "Run" || name == "Output" || name == "CombinedOutput" || (strings.HasPrefix(name, "New") && strings.HasSuffix(name, "Program")) {
			pass.Reportf(node.Pos(), "function-value reference to procrun.%s is forbidden", name)
		}
	}
}

func checkIdent(pass *analysis.Pass, node *ast.Ident, ancestors []ast.Node, pc pkgContext) {
	if tv, ok := pass.TypesInfo.Types[node]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		checkConstantString(pass, node, ancestors, pc)
	}
	obj := pass.TypesInfo.Uses[node]
	if obj == nil || obj.Pkg() == nil {
		return
	}
	p := obj.Pkg().Path()
	name := obj.Name()
	checkIdentSubprocess(pass, node, p, name, pc)
	checkIdentEnv(pass, node, p, name, pc)
	checkIdentGit(pass, node, p, name, pc)
	checkProcrunConstructor(pass, node, obj, pc)
	checkIdentFunctionValue(pass, node, p, name, ancestors)
}

func isNameCallExpr(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Name"
}

func getBinaryComparisonOther(bin *ast.BinaryExpr, node *ast.BasicLit) ast.Expr {
	if bin.Op != token.EQL && bin.Op != token.NEQ {
		return nil
	}
	if bin.X == node {
		return bin.Y
	}
	if bin.Y == node {
		return bin.X
	}
	return nil
}

func isAllowedGitBinaryComparison(node *ast.BasicLit, ancestors []ast.Node) bool {
	if len(ancestors) < 2 {
		return false
	}
	bin, ok := ancestors[len(ancestors)-2].(*ast.BinaryExpr)
	if !ok {
		return false
	}
	other := getBinaryComparisonOther(bin, node)
	if other == nil {
		return false
	}
	if id, ok := other.(*ast.Ident); ok && id.Name == "base" {
		return true
	}
	return isNameCallExpr(other)
}

func isGitMetadataString(lower string) bool {
	return lower == ".git" ||
		strings.HasPrefix(lower, ".git/") ||
		strings.Contains(lower, "/.git/") ||
		strings.HasSuffix(lower, "/.git") ||
		lower == "packed-refs" || strings.HasSuffix(lower, "/packed-refs") ||
		lower == "alternates" || strings.HasSuffix(lower, "/alternates")
}

func isAllowedGitLiteral(val string, pc pkgContext, node *ast.BasicLit, ancestors []ast.Node) bool {
	if strings.Contains(val, "http") || strings.HasPrefix(val, "git@") {
		return true
	}
	if val != ".git" {
		return false
	}
	return pc.isGoGitAuthorized || isAllowedGitBinaryComparison(node, ancestors)
}

func checkStringLit(pass *analysis.Pass, node *ast.BasicLit, ancestors []ast.Node, pc pkgContext) {
	if node.Kind != token.STRING || pc.isGitAuthorized {
		return
	}
	val, err := strconv.Unquote(node.Value)
	if err != nil {
		return
	}
	lower := strings.ToLower(val)
	if lower == "git" || strings.HasSuffix(lower, "/git") || strings.HasPrefix(lower, "git ") {
		pass.Reportf(node.Pos(), "string literal %q executes git directly or via shell (forbidden outside internal/trustedrepo)", val)
		return
	}
	if !isGitMetadataString(lower) || isAllowedGitLiteral(val, pc, node, ancestors) {
		return
	}
	pass.Reportf(node.Pos(), ".git metadata access %q is forbidden outside internal/trustedrepo", val)
}

func checkProcrunShellArgs(pass *analysis.Pass, val string, args []ast.Expr) {
	if val != "/bin/sh" && val != "sh" && val != "/bin/bash" && val != "bash" {
		return
	}
	for _, arg := range args {
		if atv := pass.TypesInfo.Types[arg]; atv.Value != nil {
			argVal := constant.StringVal(atv.Value)
			if strings.Contains(argVal, "git ") || strings.Contains(argVal, "git\t") || strings.HasPrefix(argVal, "git") {
				pass.Reportf(arg.Pos(), "shell command %q executes git (forbidden outside internal/trustedrepo)", argVal)
			}
		}
	}
}

func isForbiddenExecExpr(pass *analysis.Pass, execArg ast.Expr) bool {
	execArg = unwrapExpr(execArg)
	call, ok := execArg.(*ast.CallExpr)
	if !ok {
		return true
	}
	calleeObj := getCalleeObject(pass, call.Fun)
	if calleeObj == nil || calleeObj.Pkg() == nil || !isProcrunPkg(calleeObj.Pkg().Path()) {
		return true
	}
	name := calleeObj.Name()
	if !strings.HasPrefix(name, "New") || !strings.HasSuffix(name, "Program") {
		return true
	}
	return false
}

func checkGitNameUsage(pass *analysis.Pass, execArg ast.Expr) {
	execArg = unwrapExpr(execArg)
	name := ""
	if id, ok := execArg.(*ast.Ident); ok {
		name = id.Name
	} else if sel, ok := execArg.(*ast.SelectorExpr); ok {
		name = sel.Sel.Name
	}
	if name != "" && strings.Contains(strings.ToLower(name), "git") {
		pass.Reportf(execArg.Pos(), "executable identifier %q passes git to procrun (forbidden outside internal/trustedrepo)", name)
	}
}

func checkProcrunArg(pass *analysis.Pass, node *ast.CallExpr, execArg ast.Expr) {
	if isForbiddenExecExpr(pass, execArg) {
		pass.Reportf(execArg.Pos(), "computed executable expression is forbidden: executable must not be dynamically computed")
	}
	if call, ok := unwrapExpr(execArg).(*ast.CallExpr); ok {
		calleeObj := getCalleeObject(pass, call.Fun)
		if calleeObj != nil && calleeObj.Pkg() != nil && isProcrunPkg(calleeObj.Pkg().Path()) {
			checkConstructorArgs(pass, call, calleeObj.Name())
		}
	}
	if tv := pass.TypesInfo.Types[execArg]; tv.Value != nil {
		val := constant.StringVal(tv.Value)
		if strings.Contains(strings.ToLower(val), "git") {
			pass.Reportf(execArg.Pos(), "executable %q passes git to procrun (forbidden outside internal/trustedrepo)", val)
		}
		checkProcrunShellArgs(pass, val, node.Args[3:])
	}
	checkGitNameUsage(pass, execArg)
}

func checkProcrunCall(pass *analysis.Pass, node *ast.CallExpr, calleeObj types.Object, pc pkgContext) {
	if calleeObj == nil || calleeObj.Pkg() == nil || !isProcrunPkg(calleeObj.Pkg().Path()) {
		return
	}
	name := calleeObj.Name()
	if name != "Run" && name != "CombinedOutput" && name != "Output" {
		return
	}
	if pc.isGitAuthorized || len(node.Args) < 3 {
		return
	}
	checkProcrunArg(pass, node, node.Args[2])
}

func isCredentialsFunc(calleeObj types.Object) bool {
	if calleeObj == nil || calleeObj.Pkg() == nil {
		return false
	}
	if calleeObj.Pkg().Path() != "github.com/selamy-labs/software-factory-engine/internal/credentials" {
		return false
	}
	name := calleeObj.Name()
	return name == "Getenv" || name == "LookupEnv"
}

func validateEnvKeyConstant(pass *analysis.Pass, arg ast.Expr, val string) {
	if strings.HasPrefix(val, "FACTORY_") {
		if !reviewedFactoryEnvs[val] {
			pass.Reportf(arg.Pos(), "accesses unreviewed environment variable %q (must be in credentials.ReviewedFactoryEnvAllowlist)", val)
		}
	} else if !allowedSystemEnvs[val] {
		pass.Reportf(arg.Pos(), "accesses unreviewed environment variable %q", val)
	}
}

func checkCredentialsCall(pass *analysis.Pass, node *ast.CallExpr, calleeObj types.Object, pc pkgContext) {
	if !isCredentialsFunc(calleeObj) || len(node.Args) == 0 {
		return
	}
	arg := node.Args[0]
	tv := pass.TypesInfo.Types[arg]
	if tv.Value == nil {
		if tv.Type != nil && strings.HasSuffix(tv.Type.String(), "credentials.Key") {
			return
		}
		if !pc.isCredentials && !pc.isProcrun {
			pass.Reportf(arg.Pos(), "non-constant environment variable read (forbidden outside internal/credentials)")
		}
		return
	}
	validateEnvKeyConstant(pass, arg, constant.StringVal(tv.Value))
}

func unwrapExpr(e ast.Expr) ast.Expr {
	for {
		if p, ok := e.(*ast.ParenExpr); ok {
			e = p.X
		} else {
			return e
		}
	}
}

func getCalleeObject(pass *analysis.Pass, fun ast.Expr) types.Object {
	fun = unwrapExpr(fun)
	switch f := fun.(type) {
	case *ast.Ident:
		return pass.TypesInfo.Uses[f]
	case *ast.SelectorExpr:
		return pass.TypesInfo.Uses[f.Sel]
	default:
		return nil
	}
}

func checkConstantString(pass *analysis.Pass, expr ast.Expr, ancestors []ast.Node, pc pkgContext) {
	if pc.isGitAuthorized {
		return
	}
	tv, ok := pass.TypesInfo.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return
	}
	val := constant.StringVal(tv.Value)
	lower := strings.ToLower(val)
	if lower == "git" || strings.HasSuffix(lower, "/git") || strings.HasPrefix(lower, "git ") {
		pass.Reportf(expr.Pos(), "string constant %q executes git directly or via shell (forbidden outside internal/trustedrepo)", val)
		return
	}
	if !isGitMetadataString(lower) {
		return
	}
	if lit, ok := expr.(*ast.BasicLit); ok && isAllowedGitLiteral(val, pc, lit, ancestors) {
		return
	}
	pass.Reportf(expr.Pos(), ".git metadata access %q is forbidden outside internal/trustedrepo", val)
}

func isKillFunc(calleeObj types.Object) (string, bool) {
	if calleeObj == nil || calleeObj.Pkg() == nil || calleeObj.Name() != "Kill" {
		return "", false
	}
	p := calleeObj.Pkg().Path()
	if p == "syscall" || p == "golang.org/x/sys/unix" {
		return p, true
	}
	return "", false
}

func checkKillArg(pass *analysis.Pass, p string, arg ast.Expr) {
	if tv, ok := pass.TypesInfo.Types[arg]; ok && tv.Value != nil {
		if val, ok := constant.Int64Val(tv.Value); ok && val <= 0 {
			pass.Reportf(arg.Pos(), "%s.Kill called with non-positive pid %d", p, val)
			return
		}
	}
	u, ok := arg.(*ast.UnaryExpr)
	if !ok || u.Op != token.SUB {
		return
	}
	if _, isLit := unwrapExpr(u.X).(*ast.BasicLit); isLit {
		pass.Reportf(arg.Pos(), "%s.Kill called with negative literal pid", p)
	}
}

func isEnclosingSafeKill(ancestors []ast.Node) bool {
	for i := len(ancestors) - 1; i >= 0; i-- {
		if fn, ok := ancestors[i].(*ast.FuncDecl); ok {
			name := fn.Name.Name
			return name == "safeKill" || name == "safeKillGroup"
		}
	}
	return false
}

func checkKillCall(pass *analysis.Pass, node *ast.CallExpr, ancestors []ast.Node, pc pkgContext) {
	p, ok := isKillFunc(getCalleeObject(pass, node.Fun))
	if !ok || len(node.Args) == 0 {
		return
	}
	if pc.isProcrun && !isEnclosingSafeKill(ancestors) {
		pass.Reportf(node.Pos(), "%s.Kill is forbidden outside safeKill and safeKillGroup", p)
	}
	checkKillArg(pass, p, unwrapExpr(node.Args[0]))
}

func checkCall(pass *analysis.Pass, node *ast.CallExpr, ancestors []ast.Node, pc pkgContext) {
	calleeObj := getCalleeObject(pass, node.Fun)
	checkProcrunCall(pass, node, calleeObj, pc)
	checkProcrunConstructorCall(pass, node, calleeObj, pc)
	checkCredentialsCall(pass, node, calleeObj, pc)
	checkKillCall(pass, node, ancestors, pc)
}

func inspectNode(pass *analysis.Pass, n ast.Node, ancestors []ast.Node, pc pkgContext) {
	switch node := n.(type) {
	case *ast.Ident:
		checkIdent(pass, node, ancestors, pc)
	case *ast.BasicLit:
		checkStringLit(pass, node, ancestors, pc)
	case *ast.CallExpr:
		checkCall(pass, node, ancestors, pc)
	default:
		if expr, ok := n.(ast.Expr); ok {
			checkConstantString(pass, expr, ancestors, pc)
		}
	}
}

func inspectFile(pass *analysis.Pass, file *ast.File, pc pkgContext) {
	pos := pass.Fset.Position(file.Package)
	if strings.HasSuffix(pos.Filename, "_test.go") {
		return
	}
	checkImports(pass, file, pc)
	var ancestors []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			if len(ancestors) > 0 {
				ancestors = ancestors[:len(ancestors)-1]
			}
			return true
		}
		ancestors = append(ancestors, n)
		inspectNode(pass, n, ancestors, pc)
		return true
	})
}

func run(pass *analysis.Pass) (interface{}, error) {
	pkgPath := pass.Pkg.Path()
	if shouldSkipPackage(pkgPath) {
		return nil, nil
	}
	pc := newPkgContext(pkgPath)
	for _, file := range pass.Files {
		inspectFile(pass, file, pc)
	}
	return nil, nil
}
