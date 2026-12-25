package commerce

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// EnsureSeqRows 自己开短事务建 seq 行并提交,必须排在合同事务之前。写进事务体(闭包)里,它就会在外层事务握着角色护栏与
// 合同行锁的时候另占一条连接去等 seq 行锁,两份合同反序时互相等到锁超时(全序见 data.AssetOpRepo「seq 行的建行」)。
// 这种错误所有功能用例都是绿的,所以按源码看住。
func TestSeqRowsAreCreatedOutsideTheContractTransaction(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	calls := 0
	countCalls := func(root ast.Node, found func(ast.Node)) {
		ast.Inspect(root, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "EnsureSeqRows" {
				found(sel)
			}
			return true
		})
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err)
		countCalls(file, func(ast.Node) { calls++ })
		ast.Inspect(file, func(n ast.Node) bool {
			if closure, ok := n.(*ast.FuncLit); ok {
				countCalls(closure.Body, func(call ast.Node) {
					t.Errorf("%s: EnsureSeqRows must run before the transaction, not inside a closure", fset.Position(call.Pos()))
				})
			}
			return true
		})
	}
	require.Positive(t, calls, "一个调用点都没扫到,守卫在空转")
}
