package store

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"shared/accountdirectory"
)

// 目录外观投影读写循环(roleAppearanceProjection.run)的无库单测。真库用例在 account_role_appearance_tidb_test.go。

var (
	errPlayerStoreReadForTest = errors.New("player_store read failed")
	errDirectoryReadForTest   = errors.New("account_role read failed")
	errDirectoryWriteForTest  = errors.New("account_role write failed, commit outcome unknown")
)

// appearanceProjectionFake 按脚本回存档读,目录副本放在内存里。
type appearanceProjectionFake struct {
	committedReads    []string // 第 n 次读存档回第 n 个;读完了一直回最后一个
	failReadAt        int      // 第几次读存档(从 1 数)回 errPlayerStoreReadForTest;0 = 不出错
	failReplicaReadAt int      // 第几次不加锁读目录(从 1 数)回 errDirectoryReadForTest;0 = 不出错
	failWriteAt       int      // 第几次写事务(从 1 数)回 errDirectoryWriteForTest,目录不变;0 = 不出错
	replica           string
	roleRemoved       bool // 目录里的角色行已删除:不加锁读回「不用写」,锁内也不写

	readCalls    int
	replicaReads int
	writeCalls   int
	writes       []string // 真的改写了目录的值,按先后
}

func (f *appearanceProjectionFake) projection() roleAppearanceProjection {
	return roleAppearanceProjection{
		readCommitted: func(context.Context) (string, error) {
			f.readCalls++
			if f.readCalls == f.failReadAt {
				return "", errPlayerStoreReadForTest
			}
			return f.committedReads[min(f.readCalls, len(f.committedReads))-1], nil
		},
		replicaDiffers: func(_ context.Context, appearanceID string) (bool, error) {
			f.replicaReads++
			if f.replicaReads == f.failReplicaReadAt {
				return false, errDirectoryReadForTest
			}
			return !f.roleRemoved && f.replica != appearanceID, nil
		},
		writeReplica: func(_ context.Context, appearanceID string) (bool, error) {
			f.writeCalls++
			if f.writeCalls == f.failWriteAt {
				return false, errDirectoryWriteForTest
			}
			if f.roleRemoved || f.replica == appearanceID {
				return false, nil
			}
			f.replica = appearanceID
			f.writes = append(f.writes, appearanceID)
			return true, nil
		},
	}
}

func TestRoleAppearanceProjectionLoop(t *testing.T) {
	cases := []struct {
		name string
		fake appearanceProjectionFake

		wantWritten string
		// wantErr 是错误链里要有的原因(nil = 不查);wantRetryLater 是错误链里有没有 ErrRetryLater(对外是 gRPC Aborted,
		// scene 据此把载入对账也升级为重放到确认)。两个都是零值 = 不出错。
		wantErr        error
		wantRetryLater bool
		wantReplica    string
		wantWrites     []string
		// 每条路径的开销:存档读几次、目录不加锁读几次、开了几次写事务。
		wantStoreReads   int
		wantReplicaReads int
		wantWriteTxs     int
	}{
		{
			// 载入对账的常态:副本已是存档值。一次存档读、一次目录读,不开写事务。
			name:        "replica already equals the store: no write transaction",
			fake:        appearanceProjectionFake{committedReads: []string{"look"}, replica: "look"},
			wantReplica: "look", wantStoreReads: 1, wantReplicaReads: 1,
		},
		{
			name:        "store has no appearance: directory not even read",
			fake:        appearanceProjectionFake{committedReads: []string{""}, replica: "look"},
			wantReplica: "look", wantStoreReads: 1,
		},
		{
			name:        "role removed from the directory: no write transaction",
			fake:        appearanceProjectionFake{committedReads: []string{"b"}, replica: "a", roleRemoved: true},
			wantReplica: "a", wantStoreReads: 1, wantReplicaReads: 1,
		},
		{
			name:        "one write, recheck unchanged",
			fake:        appearanceProjectionFake{committedReads: []string{"b"}, replica: "a"},
			wantWritten: "b", wantReplica: "b", wantWrites: []string{"b"},
			wantStoreReads: 2, wantReplicaReads: 1, wantWriteTxs: 1,
		},
		{
			// 洞三的并发一半:读到 b 之后、写之前又提交了 c(c 自己的投影已经做完),本次把目录写回了 b;复核读到 c,再投一轮。
			name:        "store changed during the write: project again, end on the recheck value",
			fake:        appearanceProjectionFake{committedReads: []string{"b", "c"}, replica: "a"},
			wantWritten: "c", wantReplica: "c", wantWrites: []string{"b", "c"},
			wantStoreReads: 3, wantReplicaReads: 2, wantWriteTxs: 2,
		},
		{
			// 最后一轮写完也复核:对上了就算成,不回「稍后重放」。
			name:        "last allowed write is confirmed by its recheck",
			fake:        appearanceProjectionFake{committedReads: []string{"b", "c", "d"}, replica: "a"},
			wantWritten: "d", wantReplica: "d", wantWrites: []string{"b", "c", "d"},
			wantStoreReads: 4, wantReplicaReads: 3, wantWriteTxs: 3,
		},
		{
			// 写满轮数就停,不多写。
			name:           "store kept changing through every round: retry later, no extra write",
			fake:           appearanceProjectionFake{committedReads: []string{"b", "c", "d", "e"}, replica: "a"},
			wantRetryLater: true,
			wantReplica:    "d", wantWrites: []string{"b", "c", "d"},
			wantStoreReads: 4, wantReplicaReads: 3, wantWriteTxs: 3,
		},
		{
			// 刚写的可能是旧值,复核没做成就不能报成功,也不能当普通故障:要调用方重放。
			name:           "recheck read fails after a write: retry later",
			fake:           appearanceProjectionFake{committedReads: []string{"b"}, failReadAt: 2, replica: "a"},
			wantErr:        errPlayerStoreReadForTest,
			wantRetryLater: true,
			wantReplica:    "b", wantWrites: []string{"b"},
			wantStoreReads: 2, wantReplicaReads: 1, wantWriteTxs: 1,
		},
		{
			// 写事务失败时提交结局未知,目录里可能已经是读到的(也许已过时的)值。
			name:           "write transaction fails: retry later",
			fake:           appearanceProjectionFake{committedReads: []string{"b"}, failWriteAt: 1, replica: "a"},
			wantErr:        errDirectoryWriteForTest,
			wantRetryLater: true,
			wantReplica:    "a",
			wantStoreReads: 1, wantReplicaReads: 1, wantWriteTxs: 1,
		},
		{
			name:           "directory read fails after a write: retry later",
			fake:           appearanceProjectionFake{committedReads: []string{"b", "c"}, failReplicaReadAt: 2, replica: "a"},
			wantErr:        errDirectoryReadForTest,
			wantRetryLater: true,
			wantReplica:    "b", wantWrites: []string{"b"},
			wantStoreReads: 2, wantReplicaReads: 2, wantWriteTxs: 1,
		},
		{
			// 开写事务之前失败:本次没写过,原样回错,不要求重放。
			name:        "first store read fails: nothing touched",
			fake:        appearanceProjectionFake{committedReads: []string{"b"}, failReadAt: 1, replica: "a"},
			wantErr:     errPlayerStoreReadForTest,
			wantReplica: "a", wantStoreReads: 1,
		},
		{
			name:        "directory read fails before any write: plain error",
			fake:        appearanceProjectionFake{committedReads: []string{"b"}, failReplicaReadAt: 1, replica: "a"},
			wantErr:     errDirectoryReadForTest,
			wantReplica: "a", wantStoreReads: 1, wantReplicaReads: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := tc.fake
			written, err := fake.projection().run(context.Background())
			if tc.wantErr == nil && !tc.wantRetryLater {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				if tc.wantErr != nil {
					require.ErrorIs(t, err, tc.wantErr, "the cause stays in the error chain")
				}
				require.Equal(t, tc.wantRetryLater, errors.Is(err, accountdirectory.ErrRetryLater), "retry later (gRPC Aborted)")
			}
			require.Equal(t, tc.wantWritten, written)
			require.Equal(t, tc.wantReplica, fake.replica)
			require.Equal(t, tc.wantWrites, fake.writes)
			require.Equal(t, tc.wantStoreReads, fake.readCalls, "store reads")
			require.Equal(t, tc.wantReplicaReads, fake.replicaReads, "directory reads without lock")
			require.Equal(t, tc.wantWriteTxs, fake.writeCalls, "write transactions opened")
		})
	}
}

// 不加锁读说「不同」只是开写事务的理由:锁内再比发现别的投影已经写成了,不算本次写过,也不复核。
func TestRoleAppearanceProjectionLockedCompareWins(t *testing.T) {
	storeReads := 0
	written, err := roleAppearanceProjection{
		readCommitted:  func(context.Context) (string, error) { storeReads++; return "b", nil },
		replicaDiffers: func(context.Context, string) (bool, error) { return true, nil },
		writeReplica:   func(context.Context, string) (bool, error) { return false, nil },
	}.run(context.Background())
	require.NoError(t, err)
	require.Empty(t, written)
	require.Equal(t, 1, storeReads, "no recheck without a write")
}
