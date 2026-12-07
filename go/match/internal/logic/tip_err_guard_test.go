package logic

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/require"
)

func containsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) ||
			(r >= 0x3000 && r <= 0x303F) || // 中日韩标点符号
			(r >= 0xFF00 && r <= 0xFFEF) { // 全角符号
			return true
		}
	}
	return false
}

// TestTipErrBehavior 验证 tipErr 无占位参数时不填充 Parameters，有参数时按序透传。
func TestTipErrBehavior(t *testing.T) {
	empty := tipErr(16004)
	require.Equal(t, uint32(16004), empty.GetId())
	require.Empty(t, empty.GetParameters())

	withArgs := tipErr(16004, "42", "100")
	require.Equal(t, uint32(16004), withArgs.GetId())
	require.Equal(t, []string{"42", "100"}, withArgs.GetParameters())
}

// TestTipErrCallsForbidCJKParameters 防止 match/internal/logic 中的 tipErr 调用夹带中文说明下发给客户端。
func TestTipErrCallsForbidCJKParameters(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	fset := token.NewFileSet()
	var violations []string

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		path := filepath.Join(".", entry.Name())
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, parseErr, "parse %s", path)

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			ident, ok := call.Fun.(*ast.Ident)
			if !ok || ident.Name != "tipErr" {
				return true
			}
			for idx := 1; idx < len(call.Args); idx++ {
				ast.Inspect(call.Args[idx], func(argNode ast.Node) bool {
					lit, ok := argNode.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return true
					}
					val, unquoteErr := strconv.Unquote(lit.Value)
					if unquoteErr != nil {
						return true
					}
					if containsCJK(val) {
						pos := fset.Position(lit.Pos())
						violations = append(violations, pos.String()+": "+lit.Value)
					}
					return true
				})
			}
			return true
		})
	}

	require.Empty(t, violations, "tipErr 参数不得包含 CJK 字符（仅传模板占位符真实值，诊断信息改打英文日志）")
}
