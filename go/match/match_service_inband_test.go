package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/require"
)

// match 的 tip 码要有运行时的故障定性(docs/design/tip-code-axis.md §2.12):main 必须挂 serverbase.UnaryInterceptor,
// 并且 ErrorCodeClassifier 用 tip 轴(JoinQueueResponse 的 error_code 填的也是 tip 码)。
// 删掉这一层,其余测试照样全绿,match 的故障码却不再打 rpc_inband_fault,2026-12-18 之前就是这样。
func TestMainInstallsInbandFaultInterceptorOnTipAxis(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "match_service.go", nil, 0)
	require.NoError(t, err, "解析 match_service.go 失败;文件改名就同步改这里")

	var installed bool
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		fun, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || fun.Sel.Name != "UnaryInterceptor" {
			return true
		}
		if pkg, ok := fun.X.(*ast.Ident); !ok || pkg.Name != "serverbase" {
			return true
		}
		options, ok := call.Args[0].(*ast.CompositeLit)
		require.True(t, ok, "serverbase.UnaryInterceptor 的参数要直接写 serverbase.Options{...}")
		for _, element := range options.Elts {
			field, ok := element.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, isKey := field.Key.(*ast.Ident)
			value, isValue := field.Value.(*ast.SelectorExpr)
			if isKey && isValue && key.Name == "ErrorCodeClassifier" && value.Sel.Name == "TipVerdict" {
				installed = true
			}
		}
		return true
	})
	require.True(t, installed, "main 没有挂 serverbase.UnaryInterceptor(serverbase.Options{ErrorCodeClassifier: serverbase.TipVerdict})")
}
