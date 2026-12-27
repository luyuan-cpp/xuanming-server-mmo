package authoritysql

import (
	"strings"
	"testing"
)

// 放得下的名字原样用;放不下的收到上限以内、开头还认得出是哪种锁,只有末尾不同的两个名字仍是两把锁。
func TestLockNameStaysUniqueWithinTheLimit(t *testing.T) {
	exact := strings.Repeat("n", MaxLockNameBytes)
	if LockName("prefix.db") != "prefix.db" || LockName(exact) != exact {
		t.Fatal("a name within the limit must stay as it is")
	}
	long := "prefix." + strings.Repeat("n", MaxLockNameBytes)
	first, second := LockName(long+"_1"), LockName(long+"_2")
	if first == second {
		t.Fatalf("names that differ only at the end share one lock: %q", first)
	}
	if len(first) != MaxLockNameBytes || !strings.HasPrefix(first, "prefix.n") {
		t.Fatalf("overlong name = %q (%d bytes), want the prefix kept within %d bytes", first, len(first), MaxLockNameBytes)
	}
	// 同一个样本也钉在 go/schemamigrate 的 TestAdvisoryLockNameMatchesGoDB:两个迁移工具对同一个库要算出同一把锁。
	if got, want := LockName("mmorpg_db_migrate:"+strings.Repeat("x", 200)), "mmorpg_db_migrate:xxxxxxxxxxxxxxxxxxxxxxxxxxxxx.008637a7fa7914c3"; got != want {
		t.Fatalf("LockName = %q, want %q", got, want)
	}
}

// 维护表的列都是 NOT NULL,驱动把 nil 发成 NULL:换成空串,有值的原样。
func TestBlobColumnNeverSendsNull(t *testing.T) {
	if got := blobColumn(nil); got == nil || len(got) != 0 {
		t.Fatalf("blobColumn(nil) = %v, want an empty non-nil slice", got)
	}
	if got := blobColumn([]byte("id")); string(got) != "id" {
		t.Fatalf("blobColumn must keep a value, got %q", got)
	}
}
