package authoritysql

import (
	"crypto/sha256"
	"encoding/hex"
)

// MaxLockNameBytes 是 MySQL / TiDB 命名锁(GET_LOCK)名字的上限,超了取锁那条语句直接报错。
const MaxLockNameBytes = 64

// LockName 把命名锁的名字收进上限。放得下就原样用;放不下时保留开头,末尾换成整个名字的摘要。
//
// 不能只截断:锁名在整台服务器上共享,库名放在最后,两个只有末尾不同的长库名截断之后就是同一把锁。
// 同时持有几个库的迁移锁的进程会等自己等到超时,报出来的却是「别的实例持有」(2026-12-25 真库用例抓到)。
//
// go/schemamigrate 不许依赖 shared,那里有同一算法的一份(advisoryLockName);两边的测试钉着同一个样本。
func LockName(name string) string {
	if len(name) <= MaxLockNameBytes {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	digest := hex.EncodeToString(sum[:8])
	return name[:MaxLockNameBytes-1-len(digest)] + "." + digest
}
