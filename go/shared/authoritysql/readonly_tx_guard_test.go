package authoritysql

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 写者围栏下每一笔事务都是写事务:开事务时围栏先写 writer_slot,所以 sql.TxOptions{ReadOnly: true} 的事务一开就被数据库拒绝
// (MySQL Error 1792,2026-12-10 事故 B3:GetRankedProfile)。用内存假库的单测不经过围栏,这类错只有连上真库才暴露,
// 所以直接扫源码:go/ 下各模块的非测试代码不得开只读事务;纯读用不带事务的查询。
// shortcut: 只认 TxOptions{... ReadOnly: true} 这种字面写法,先建变量再赋值的写法查不到;出现那种写法时改成解析语法树。
func TestNoReadOnlyTransactionInServiceSources(t *testing.T) {
	readOnlyTx := regexp.MustCompile(`TxOptions\{[^}]*ReadOnly:\s*true`)
	var found []string
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if readOnlyTx.Match(source) {
			found = append(found, filepath.ToSlash(path))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("cannot scan go/ sources: %v", err)
	}
	if len(found) > 0 {
		t.Fatalf("read-only transactions are rejected under the writer fence (MySQL Error 1792); use queries without a transaction for pure reads: %v", found)
	}
}
