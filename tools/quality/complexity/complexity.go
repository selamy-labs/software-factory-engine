// Package main calculates cognitive complexity of Go source code matching gocognit v1.3.0.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// Stat holds the complexity measurement of a single function.
type Stat struct {
	PkgName    string
	FuncName   string
	Complexity int
	Pos        token.Position
}

// AnalyzeFile calculates cognitive complexities of all functions in a Go source file.
func AnalyzeFile(path string) ([]Stat, error) {
	fset := token.NewFileSet()
	node, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return AnalyzeAST(fset, node), nil
}

// AnalyzeAST extracts complexity stats for each function declaration in the AST.
func AnalyzeAST(fset *token.FileSet, file *ast.File) []Stat {
	return AnalyzeFilesAST(fset, []*ast.File{file})
}

// AnalyzeFilesAST extracts complexity stats across files in the same package.
func AnalyzeFilesAST(fset *token.FileSet, files []*ast.File) []Stat {
	allDecls := collectAllDecls(files)
	adj := buildAdjacency(allDecls)
	var stats []Stat
	for _, file := range files {
		stats = append(stats, analyzeFileDecls(fset, file, adj)...)
	}
	return stats
}

func collectAllDecls(files []*ast.File) []*ast.FuncDecl {
	var allDecls []*ast.FuncDecl
	for _, file := range files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				allDecls = append(allDecls, fn)
			}
		}
	}
	return allDecls
}

func analyzeFileDecls(fset *token.FileSet, file *ast.File, adj map[*ast.FuncDecl][]*ast.FuncDecl) []Stat {
	var stats []Stat
	pkgName := file.Name.Name
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		name := funcName(fn)
		isRec := isNodeOnCycle(fn, adj)
		score := computeComplexityWithRecursion(fn, isRec)
		stats = append(stats, Stat{
			PkgName:    pkgName,
			FuncName:   name,
			Complexity: score,
			Pos:        fset.Position(fn.Pos()),
		})
	}
	return stats
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv != nil && fn.Recv.NumFields() > 0 {
		return fmt.Sprintf("(%s).%s", recvString(fn.Recv.List[0].Type), fn.Name.Name)
	}
	return fn.Name.Name
}

func recvString(recv ast.Expr) string {
	switch t := recv.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + recvString(t.X)
	case *ast.IndexExpr:
		return recvString(t.X)
	case *ast.IndexListExpr:
		return recvString(t.X)
	default:
		return "BADRECV"
	}
}

func buildAdjacency(decls []*ast.FuncDecl) map[*ast.FuncDecl][]*ast.FuncDecl {
	byName, byMethod := indexDecls(decls)
	adj := make(map[*ast.FuncDecl][]*ast.FuncDecl, len(decls))
	for _, fn := range decls {
		adj[fn] = callees(fn, byName, byMethod)
	}
	return adj
}

func indexDecls(decls []*ast.FuncDecl) (map[string]*ast.FuncDecl, map[string]map[string]*ast.FuncDecl) {
	byName := make(map[string]*ast.FuncDecl)
	byMethod := make(map[string]map[string]*ast.FuncDecl)
	for _, fn := range decls {
		if fn.Recv == nil || fn.Recv.NumFields() == 0 {
			byName[fn.Name.Name] = fn
			continue
		}
		addMethodDecl(fn, byMethod)
	}
	return byName, byMethod
}

func addMethodDecl(fn *ast.FuncDecl, byMethod map[string]map[string]*ast.FuncDecl) {
	recvType := recvTypeName(fn.Recv.List[0].Type)
	if recvType == "" {
		return
	}
	if byMethod[recvType] == nil {
		byMethod[recvType] = make(map[string]*ast.FuncDecl)
	}
	byMethod[recvType][fn.Name.Name] = fn
}

func callees(fn *ast.FuncDecl, byName map[string]*ast.FuncDecl, byMethod map[string]map[string]*ast.FuncDecl) []*ast.FuncDecl {
	if fn.Body == nil {
		return nil
	}
	var out []*ast.FuncDecl
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if target := resolveCallTarget(call.Fun, fn, byName, byMethod); target != nil {
			out = append(out, target)
		}
		return true
	})
	return out
}

func resolveCallTarget(fun ast.Expr, current *ast.FuncDecl, byName map[string]*ast.FuncDecl, byMethod map[string]map[string]*ast.FuncDecl) *ast.FuncDecl {
	switch f := fun.(type) {
	case *ast.ParenExpr:
		return resolveCallTarget(f.X, current, byName, byMethod)
	case *ast.IndexExpr:
		return resolveCallTarget(f.X, current, byName, byMethod)
	case *ast.IndexListExpr:
		return resolveCallTarget(f.X, current, byName, byMethod)
	case *ast.Ident:
		return resolveIdentCall(f, byName)
	case *ast.SelectorExpr:
		return resolveSelectorCall(f, current, byMethod)
	}
	return nil
}

func resolveIdentCall(id *ast.Ident, byName map[string]*ast.FuncDecl) *ast.FuncDecl {
	if id.Obj != nil {
		if fd, ok := id.Obj.Decl.(*ast.FuncDecl); ok && fd.Body != nil {
			return fd
		}
	}
	return byName[id.Name]
}

func resolveSelectorCall(sel *ast.SelectorExpr, current *ast.FuncDecl, byMethod map[string]map[string]*ast.FuncDecl) *ast.FuncDecl {
	if current.Recv == nil || current.Recv.NumFields() == 0 {
		return nil
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || !isReceiverName(current, id.Name) {
		return nil
	}
	recvType := recvTypeName(current.Recv.List[0].Type)
	if methods := byMethod[recvType]; methods != nil {
		if target := methods[sel.Sel.Name]; target != nil {
			return target
		}
	}
	if sel.Sel.Name == current.Name.Name {
		return current
	}
	return nil
}

func isNodeOnCycle(start *ast.FuncDecl, adj map[*ast.FuncDecl][]*ast.FuncDecl) bool {
	if start == nil {
		return false
	}
	visited := make(map[*ast.FuncDecl]bool)
	var queue []*ast.FuncDecl
	for _, next := range adj[start] {
		if next == start {
			return true
		}
		if !visited[next] {
			visited[next] = true
			queue = append(queue, next)
		}
	}
	return bfsReach(start, queue, adj, visited)
}

func bfsReach(target *ast.FuncDecl, queue []*ast.FuncDecl, adj map[*ast.FuncDecl][]*ast.FuncDecl, visited map[*ast.FuncDecl]bool) bool {
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, next := range adj[curr] {
			if next == target {
				return true
			}
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
}

func recvTypeName(recv ast.Expr) string {
	switch t := recv.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return recvTypeName(t.X)
	case *ast.IndexExpr:
		return recvTypeName(t.X)
	case *ast.IndexListExpr:
		return recvTypeName(t.X)
	default:
		return ""
	}
}

func computeComplexity(fn *ast.FuncDecl) int {
	return computeComplexityWithRecursion(fn, directRecursive(fn))
}

func computeComplexityWithRecursion(fn *ast.FuncDecl, isRecursive bool) int {
	if fn == nil || fn.Body == nil {
		return 0
	}
	v := &complexityVisitor{}
	ast.Walk(v, fn)
	if isRecursive {
		v.complexity++
	}
	return v.complexity
}

func directRecursive(fn *ast.FuncDecl) bool {
	if fn.Body == nil {
		return false
	}
	adj := buildAdjacency([]*ast.FuncDecl{fn})
	return isNodeOnCycle(fn, adj)
}

func isReceiverName(fn *ast.FuncDecl, name string) bool {
	for _, field := range fn.Recv.List {
		for _, id := range field.Names {
			if id.Name == name {
				return true
			}
		}
	}
	return false
}

type complexityVisitor struct {
	complexity      int
	nesting         int
	elseNodes       map[ast.Node]bool
	calculatedExprs map[ast.Expr]bool
}

// Visit implements the ast.Visitor interface.
func (v *complexityVisitor) Visit(n ast.Node) ast.Visitor {
	switch n := n.(type) {
	case *ast.IfStmt:
		return v.visitIfStmt(n)
	case *ast.SwitchStmt:
		return v.visitSwitchStmt(n)
	case *ast.TypeSwitchStmt:
		return v.visitTypeSwitchStmt(n)
	case *ast.SelectStmt:
		return v.visitSelectStmt(n)
	case *ast.ForStmt:
		return v.visitForStmt(n)
	case *ast.RangeStmt:
		return v.visitRangeStmt(n)
	case *ast.FuncLit:
		return v.visitFuncLit(n)
	case *ast.BranchStmt:
		return v.visitBranchStmt(n)
	case *ast.BinaryExpr:
		return v.visitBinaryExpr(n)
	}
	return v
}

func (v *complexityVisitor) visitIfStmt(n *ast.IfStmt) ast.Visitor {
	if v.elseNodes != nil && v.elseNodes[n] {
		v.complexity++
	} else {
		v.complexity += v.nesting + 1
	}

	if n.Init != nil {
		ast.Walk(v, n.Init)
	}
	ast.Walk(v, n.Cond)

	v.nesting++
	ast.Walk(v, n.Body)
	v.nesting--

	if el, ok := n.Else.(*ast.BlockStmt); ok {
		v.complexity++
		v.nesting++
		ast.Walk(v, el)
		v.nesting--
	} else if el, ok := n.Else.(*ast.IfStmt); ok {
		if v.elseNodes == nil {
			v.elseNodes = make(map[ast.Node]bool)
		}
		v.elseNodes[el] = true
		ast.Walk(v, el)
	}
	return nil
}

func (v *complexityVisitor) visitSwitchStmt(n *ast.SwitchStmt) ast.Visitor {
	v.complexity += v.nesting + 1
	if n.Init != nil {
		ast.Walk(v, n.Init)
	}
	if n.Tag != nil {
		ast.Walk(v, n.Tag)
	}
	v.nesting++
	ast.Walk(v, n.Body)
	v.nesting--
	return nil
}

func (v *complexityVisitor) visitTypeSwitchStmt(n *ast.TypeSwitchStmt) ast.Visitor {
	v.complexity += v.nesting + 1
	if n.Init != nil {
		ast.Walk(v, n.Init)
	}
	if n.Assign != nil {
		ast.Walk(v, n.Assign)
	}
	v.nesting++
	ast.Walk(v, n.Body)
	v.nesting--
	return nil
}

func (v *complexityVisitor) visitSelectStmt(n *ast.SelectStmt) ast.Visitor {
	v.complexity += v.nesting + 1
	v.nesting++
	ast.Walk(v, n.Body)
	v.nesting--
	return nil
}

func (v *complexityVisitor) visitForStmt(n *ast.ForStmt) ast.Visitor {
	v.complexity += v.nesting + 1
	if n.Init != nil {
		ast.Walk(v, n.Init)
	}
	if n.Cond != nil {
		ast.Walk(v, n.Cond)
	}
	if n.Post != nil {
		ast.Walk(v, n.Post)
	}
	v.nesting++
	ast.Walk(v, n.Body)
	v.nesting--
	return nil
}

func (v *complexityVisitor) visitRangeStmt(n *ast.RangeStmt) ast.Visitor {
	v.complexity += v.nesting + 1
	if n.Key != nil {
		ast.Walk(v, n.Key)
	}
	if n.Value != nil {
		ast.Walk(v, n.Value)
	}
	ast.Walk(v, n.X)
	v.nesting++
	ast.Walk(v, n.Body)
	v.nesting--
	return nil
}

func (v *complexityVisitor) visitFuncLit(n *ast.FuncLit) ast.Visitor {
	ast.Walk(v, n.Type)
	v.nesting++
	ast.Walk(v, n.Body)
	v.nesting--
	return nil
}

func (v *complexityVisitor) visitBranchStmt(n *ast.BranchStmt) ast.Visitor {
	if n.Label != nil {
		v.complexity++
	}
	return v
}

func (v *complexityVisitor) visitBinaryExpr(n *ast.BinaryExpr) ast.Visitor {
	if isBinaryLogicalOp(n.Op) && !v.isCalculated(n) {
		ops := v.collectBinaryOps(n)
		var lastOp token.Token
		for _, op := range ops {
			if lastOp != op {
				v.complexity++
				lastOp = op
			}
		}
	}
	return v
}

func (v *complexityVisitor) isCalculated(e ast.Expr) bool {
	return v.calculatedExprs != nil && v.calculatedExprs[e]
}

func (v *complexityVisitor) markCalculated(e ast.Expr) {
	if v.calculatedExprs == nil {
		v.calculatedExprs = make(map[ast.Expr]bool)
	}
	v.calculatedExprs[e] = true
}

func (v *complexityVisitor) collectBinaryOps(exp ast.Expr) []token.Token {
	v.markCalculated(exp)
	if paren, ok := exp.(*ast.ParenExpr); ok {
		return v.collectBinaryOps(paren.X)
	}
	if bin, ok := exp.(*ast.BinaryExpr); ok {
		return mergeBinaryOps(v.collectBinaryOps(bin.X), bin.Op, v.collectBinaryOps(bin.Y))
	}
	return nil
}

func mergeBinaryOps(x []token.Token, op token.Token, y []token.Token) []token.Token {
	out := append([]token.Token(nil), x...)
	if isBinaryLogicalOp(op) {
		out = append(out, op)
	}
	return append(out, y...)
}

func isBinaryLogicalOp(op token.Token) bool {
	return op == token.LAND || op == token.LOR
}

// CollectFiles filters a list of files or directories to Go source files, ignoring test files and vendor/.
func CollectFiles(paths []string) ([]string, error) {
	var files []string
	for _, p := range paths {
		collected, err := collectPath(p)
		if err != nil {
			return nil, err
		}
		files = append(files, collected...)
	}
	return files, nil
}

func collectPath(p string) ([]string, error) {
	info, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		if isCheckableGoFile(p) {
			return []string{p}, nil
		}
		return nil, nil
	}
	return walkGoDir(p)
}

func walkGoDir(dir string) ([]string, error) {
	var files []string
	err := filepath.Walk(dir, func(sub string, subInfo os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !subInfo.IsDir() && isCheckableGoFile(sub) {
			files = append(files, sub)
		}
		return nil
	})
	return files, err
}

func isCheckableGoFile(path string) bool {
	if !strings.HasSuffix(path, ".go") {
		return false
	}
	if strings.HasSuffix(path, "_test.go") {
		return false
	}
	if strings.Contains(path, "vendor/") || strings.Contains(path, ".specify/") {
		return false
	}
	return true
}
