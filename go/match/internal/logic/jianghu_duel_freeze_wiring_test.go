package logic

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBuildGlobalDirectFreezesJianghuCaptainOwners 静态钉住生死状归属冻结的接线(不连库,任何环境都跑)。
//
// freezeJianghuCaptainOwners 自己有行为单测,但 buildGlobalDirect 要连 Authority 与战斗节点快照才跑得起来,
// 行为单测管不到"成局时到底有没有先冻结再写进原件"。谁把这一步改回直接序列化 opts.jianghuDuelContext,
// 成局原件里就没有两个队长归属修订号,applyJianghuDuelResult 会对每一局都跳过个人恩怨录(数据覆写审计 r2 第 5 轮)。
func TestBuildGlobalDirectFreezesJianghuCaptainOwners(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "global_match.go", nil, 0)
	require.NoError(t, err)

	var body *ast.BlockStmt
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "buildGlobalDirect" {
			body = fn.Body
		}
	}
	require.NotNil(t, body, "global_match.go 里找不到 buildGlobalDirect")

	isOptsDuelContext := func(expr ast.Expr) bool {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "jianghuDuelContext" {
			return false
		}
		recv, ok := sel.X.(*ast.Ident)
		return ok && recv.Name == "opts"
	}
	// frozenVar:接 freezeJianghuCaptainOwners(opts.jianghuDuelContext, …) 结果的变量;
	// marshaledVar:被序列化进 f.JianghuDuelContext 的变量。两者必须是同一个。
	var frozenVar, marshaledVar string
	ast.Inspect(body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) == 0 || len(assign.Rhs) != 1 {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if fun.Name == "freezeJianghuCaptainOwners" && isOptsDuelContext(call.Args[0]) {
				if id, ok := assign.Lhs[0].(*ast.Ident); ok {
					frozenVar = id.Name
				}
			}
		case *ast.SelectorExpr:
			lhs, ok := assign.Lhs[0].(*ast.SelectorExpr)
			if !ok || lhs.Sel.Name != "JianghuDuelContext" || fun.Sel.Name != "Marshal" {
				return true
			}
			require.False(t, isOptsDuelContext(call.Args[0]),
				"%s: 生死状上下文必须先经 freezeJianghuCaptainOwners 冻结队长归属再写进成局原件", fset.Position(call.Pos()))
			if id, ok := call.Args[0].(*ast.Ident); ok {
				marshaledVar = id.Name
			}
		}
		return true
	})
	require.NotEmpty(t, frozenVar, "buildGlobalDirect 必须把 opts.jianghuDuelContext 交给 freezeJianghuCaptainOwners")
	require.Equal(t, frozenVar, marshaledVar, "写进 f.JianghuDuelContext 的必须是冻结后的副本")
}
