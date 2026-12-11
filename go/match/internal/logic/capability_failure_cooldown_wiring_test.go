package logic

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCapabilityQueryFailureCoolsDownTheInstance 静态钉住「建房预检问不到目标实例时熔断它」的接线(不连库,任何环境都跑)。
//
// 战斗服崩溃后它在 etcd 里的注册要等租约过期才消失(本机 180 秒),这期间选点仍会选中它:同负载取 NodeId 小者,
// 重启出来的新实例拿到的是更大的号。预检(queryOutcomeCapability)在原地址上问到的是新实例或拒连,本局干净失败回队;
// 不熔断的话下一拍又选中同一个死实例,直到注册过期前一局都开不出来。这条路径要连 Authority、scene 与 battle 才跑得起来,
// 行为单测管不到;演练见 tools/scripts/fault_drill_battle_crash.ps1(docs/design/smoke-only-defect-gates.md 第 7 节 C)。
func TestCapabilityQueryFailureCoolsDownTheInstance(t *testing.T) {
	parsed, err := parser.ParseFile(token.NewFileSet(), "gather.go", nil, 0)
	require.NoError(t, err)

	branches, cooled := 0, 0
	ast.Inspect(parsed, func(n ast.Node) bool {
		branch, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		// 只看条件恰好是 `cerr != nil` 的分支:cerr 是 queryOutcomeCapability 的错误,全文件只有这一处。
		cond, ok := branch.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op != token.NEQ {
			return true
		}
		left, leftOk := cond.X.(*ast.Ident)
		right, rightOk := cond.Y.(*ast.Ident)
		if !leftOk || !rightOk || left.Name != "cerr" || right.Name != "nil" {
			return true
		}
		branches++
		ast.Inspect(branch.Body, func(m ast.Node) bool {
			if id, ok := m.(*ast.Ident); ok && id.Name == "MarkUnavailable" {
				cooled++
				return false
			}
			return true
		})
		return true
	})
	// 夹具前提:变量改名后一个分支都找不到,本用例不能空转通过。
	require.Equal(t, 1, branches, "gather.go 里应当恰好有一处 `if cerr != nil`(queryOutcomeCapability 失败的分支);改了名字就同步改本用例")
	require.Equal(t, 1, cooled, "queryOutcomeCapability 失败的分支必须调 Placement.MarkUnavailable")
}
