package inbox

import (
	inboxpb "proto/player_inbox"
)

// owner_epoch 围栏(设计 §7.8、IB-8)。
//
//	| 条件         | 结局           | 动作                                       |
//	| req == 0     | EPOCH_REQUIRED | 拒绝,不改任何状态(fail-closed,同资产通道) |
//	| req < fence  | STALE          | 拒绝,不投递、不终结(另按 R 分类)          |
//	| req == fence | MATCH          | 放行                                       |
//	| fence == 0   | FIRST          | fence = req                                |
//	| req > fence  | ADVANCE        | fence = req                                |
//
// 这里不核 req 的上界:Fetch、Ack 先向目录核完整的入场原件(VerifyAdmission),登记过的 epoch 才走得到围栏,
// 缺陷或伪造的超前 epoch 在那里就被拒了。所以本服务不产生 EPOCH_AHEAD,它的枚举值和 tip 码只留在契约里。
// R 是核心 Redis 里的 owner_epoch,只在判了 STALE 之后读一次,用来分类(ClassifyStale)。
// 判定与写入在同一个事务、持有流行行锁期间完成,不依赖 RowsAffected。

// DecideFence 是围栏判定纯函数。
func DecideFence(req, fence uint64) inboxpb.PlayerInboxFenceVerdict {
	switch {
	case req == 0:
		return inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_EPOCH_REQUIRED
	case req < fence:
		return inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_STALE
	case req == fence:
		return inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_MATCH
	case fence == 0:
		return inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_FIRST
	default:
		return inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_ADVANCE
	}
}

// FenceAllows 报告围栏是否放行(MATCH / FIRST / ADVANCE)。
func FenceAllows(v inboxpb.PlayerInboxFenceVerdict) bool {
	switch v {
	case inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_MATCH,
		inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_FIRST,
		inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_ADVANCE:
		return true
	default:
		return false
	}
}

// FenceWrites 报告放行结局是否要把 fence_epoch 写成 req(FIRST / ADVANCE)。
func FenceWrites(v inboxpb.PlayerInboxFenceVerdict) bool {
	return v == inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_FIRST ||
		v == inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_ADVANCE
}

// StaleKind 是 STALE 的分类(设计 §7.8、§8 #14),只进日志与指标,不改变 STALE 本身的处置。
type StaleKind uint8

const (
	// StaleUnclassified:分类用的那次 R 读失败,无法区分。
	StaleUnclassified StaleKind = iota
	// StaleZombie:R > req,请求来自已失去归属的旧 owner(僵尸 scene),属正常收尾路径上的迟到请求。
	StaleZombie
	// StaleFenceRegressed:R ≤ req < fence,核心 Redis 里的 owner_epoch 倒退了(备份恢复 / AOF 丢尾 / 键被删)。
	// critical:按 db-write-fencing-mysql.md §9.1 定真源、踢下线、epoch-raise(收件箱的 max_fence_epoch 是取最大值的来源之一),
	// **不归零**(设计 §7.8)。
	StaleFenceRegressed
)

// String 返回分类的日志 / 指标标签。
func (k StaleKind) String() string {
	switch k {
	case StaleZombie:
		return "zombie"
	case StaleFenceRegressed:
		return "fence_regressed"
	default:
		return "unclassified"
	}
}

// ClassifyStale 按返回前再读一次的 R 给 STALE 分类。
//
// 设计 §7.8 写的是「R == req 记 fence_regressed,否则 zombie」;这里把 R < req 也归入 fence_regressed:
// 那表示核心 Redis 的值比一个仍在请求的旧 owner 还小,同样只可能是计数器倒退,归进 zombie 会把一条
// critical 信号藏进正常收尾的计数里。
func ClassifyStale(req, r uint64) StaleKind {
	if r <= req {
		return StaleFenceRegressed
	}
	return StaleZombie
}
