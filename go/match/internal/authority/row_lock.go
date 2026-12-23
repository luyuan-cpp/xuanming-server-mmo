package authority

import (
	"context"
	"database/sql"
	"errors"
)

// lockRowTx 锁住 key 指的那一行并读出 dest,行还不存在就先插上再锁。
//
// 本库读已提交(schema.go):TiDB 的 SELECT … FOR UPDATE 只锁查得到的行,行不存在时什么都没锁住。
// 拿一行当闸、或者「没有就新建」的地方,只查一遍等于没锁:两个事务都查到没有,就都往下走了。
// insertIfMissing 要写成 INSERT … ON DUPLICATE KEY UPDATE 主键列=主键列,与 selectForUpdate 用同一组 key。
func lockRowTx(ctx context.Context, tx *sql.Tx, selectForUpdate, insertIfMissing string, key []any, dest ...any) error {
	err := tx.QueryRowContext(ctx, selectForUpdate, key...).Scan(dest...)
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = tx.ExecContext(ctx, insertIfMissing, key...); err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, selectForUpdate, key...).Scan(dest...)
}
