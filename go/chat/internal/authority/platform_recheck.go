package authority

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	chatpb "proto/chat"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"shared/gaugefresh"
)

// 世界频道的平台补审待办(docs/design/rename-and-content-safety.md §7.3)。
//
// 世界消息先按本地层的结果发出。平台在先行时限里没答复的,发送事务里同时写一行待补审:消息落了库,待办就在,
// 进程在发出之后崩溃也丢不了。各副本的后台循环(svc/platform_recheck.go)按行认领、送平台、违规就撤回,最后写结局。
// 运行账号只有 SELECT / INSERT,所以三张表都只追加:
//   - chat_platform_recheck:待补审,一条世界消息一行;
//   - chat_platform_recheck_claim:认领,第 n 次尝试一行(attempt 从 0 起),主键冲突决定哪个副本拿到这一次;
//     认领过了租期还没有结局(那个副本崩了,或平台这一次不可用),别的副本认领下一次;
//   - chat_platform_recheck_done:结局,有了就不再扫到它。
//
// 同一条消息只有拿到认领的副本会送平台,平台的调用量不随副本数翻倍。
//
// 做完的待办删不掉,所以每个副本在内存里记着还没有结局的最早一条在哪儿(Store.recheckScanFromMs),下一轮从那里找起:
// 读多少行只看手上还有多少没做完、刚做完了多少,不随历史长度涨。一条待办不管等多久都会有结局,积压看 chat_world_platform_recheck_lag_seconds。
const (
	// platformRecheckLookbackMs:副本刚起来时不知道做到哪儿了,从这么久以前找起。
	// 全部聊天副本停了超过这么久,更早的待办不再补审(消息照常可见,打不到平台这一层)。
	platformRecheckLookbackMs = 24 * 3600 * 1000
	// platformRecheckLateCommitMs:待办的时刻是发送事务里取的,提交要晚一点。最近这么久的每轮都重看,晚提交的才不会漏;远大于一次发送的时限。
	platformRecheckLateCommitMs = 60 * 1000
	// platformRecheckPageRows 是一页读多少条。platformRecheckMaxPages 是一轮最多翻多少页:刚起来的副本要翻过一天里做完的,分几轮翻。
	platformRecheckPageRows = 256
	platformRecheckMaxPages = 40
	// platformRecheckLeaseMs 是一次认领的租期:要盖住一次平台调用(最长 4 秒)加一次撤回落库(最长 3 秒)。
	// 平台不可用时下一次尝试也要等到租期过了才开始,它同时是重试的间隔。
	platformRecheckLeaseMs = 20 * 1000
	// PlatformRecheckMaxAttempts 是一条待办最多送几次平台;用完了还没有结局就记「放弃」并报错。
	PlatformRecheckMaxAttempts = 3
)

// RecheckOutcome 是一条待补审的结局,存在 chat_platform_recheck_done.outcome。只追加取值,不复用。
type RecheckOutcome uint8

const (
	RecheckPassed    RecheckOutcome = 1 // 平台判通过
	RecheckRetracted RecheckOutcome = 2 // 平台判违规并已撤回,或在补审之前已被撤回
	RecheckGaveUp    RecheckOutcome = 3 // 尝试次数用完平台仍不可用,或原件已不在
)

// platformRecheckLagSeconds:还没有结局的最早一条待办已经等了多久。平台不可用时一条最多等三次尝试(一分钟多),更久说明做不过来。
var platformRecheckLagSeconds = prometheus.NewGauge(prometheus.GaugeOpts{
	Subsystem: "chat",
	Name:      "world_platform_recheck_lag_seconds",
	Help:      "Age in seconds of the oldest world chat message still waiting for its platform recheck outcome; 0 when none is waiting.",
})

// PlatformRecheckLagReading 是上面这个读数的新鲜度:认领一直失败时它停在旧值上,ChatPlatformRecheckLagging 不会响,由 GaugeReadingStale 报
// (docs/design/alert-reading-freshness.md)。起补审循环时登记(svc/platform_recheck.go),认领一轮成功后记时刻。
const PlatformRecheckLagReading gaugefresh.Reading = "chat.platform_recheck_lag"

// PlatformRecheckTask 是认领到的一条待补审。
type PlatformRecheckTask struct {
	SenderPlayerID uint64
	AcceptedMs     int64
	// Attempt 是这一次是第几次尝试,从 0 起。
	Attempt uint32
	// Content 是发送请求里的原文(去掉首尾空白)。送平台的是原文,不是打码之后落库的显示原件。
	Content string
	// AlreadyRetracted:补审之前这条已经撤回了(运维撤回,或上一次尝试撤回成功但没来得及写结局),不用再送平台。
	AlreadyRetracted bool
	// Exhausted:尝试次数用完了还没有结局。这条没有被认领,调用方只记一条「放弃」。
	Exhausted bool
	// Missing:原件已经不在(保留期删掉了),送不了平台,调用方记「放弃」。
	Missing bool
}

// enqueuePlatformRecheck 在发送事务里写一行待补审,和消息原件同进同退。
func enqueuePlatformRecheck(ctx context.Context, tx *sql.Tx, sender, acceptedMs uint64) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO chat_platform_recheck(sender_player_id,accepted_ms,accepted_at) VALUES (?,?,?)",
		sender, acceptedMs, acceptedAt(acceptedMs))
	return err
}

// ClaimPlatformRechecks 认领至多 limit 条该做的待补审,先发的先做:还没有结局、上一次认领已过租期(或从没被认领过)的。
// 别的副本先认领了的跳过。尝试次数已用完的也返回(Exhausted),由调用方记「放弃」。
//
// 从还没有结局的最早一条往后一页一页读,认领够了就停。在租期里的跳过去、接着往后读:平台不可用时前面压着一大片等重试的,
// 不能让它们占掉名额,把后面的新消息挡在外面。
func (s *Store) ClaimPlatformRechecks(ctx context.Context, limit int) ([]PlatformRecheckTask, error) {
	if limit <= 0 {
		return nil, ErrInvalid
	}
	now, err := s.readClock(ctx)
	if err != nil {
		return nil, err
	}
	after := recheckKey{acceptedMs: s.recheckScanFromMs.Load()}
	if after.acceptedMs == 0 {
		after.acceptedMs = now - min(now, platformRecheckLookbackMs)
	}
	var tasks []PlatformRecheckTask
	var oldestUnfinishedMs uint64 // 0 = 读过的都有结局
	readToEnd := false
	for page := 0; page < platformRecheckMaxPages && len(tasks) < limit && !readToEnd; page++ {
		keys, finished, leased, err := s.recheckPage(ctx, after, now)
		if err != nil {
			return tasks, err
		}
		for _, key := range keys {
			if finished[key] {
				continue
			}
			if oldestUnfinishedMs == 0 {
				oldestUnfinishedMs = key.acceptedMs
			}
			if leased[key] {
				continue
			}
			task, claimed, err := s.claimPlatformRecheck(ctx, key.sender, key.acceptedMs)
			if err != nil {
				return tasks, err
			}
			if claimed {
				tasks = append(tasks, task)
			}
			if len(tasks) == limit {
				break
			}
		}
		if readToEnd = len(keys) < platformRecheckPageRows; !readToEnd {
			after = keys[len(keys)-1]
		}
	}
	scanFromMs, lagMs := now, uint64(0)
	switch {
	case oldestUnfinishedMs != 0:
		scanFromMs, lagMs = oldestUnfinishedMs, now-min(now, oldestUnfinishedMs)
	case !readToEnd:
		scanFromMs = after.acceptedMs // 页数用完了还没翻到头,翻过的都有结局:下一轮接着翻
	}
	s.recheckScanFromMs.Store(min(scanFromMs, now-min(now, platformRecheckLateCommitMs)))
	platformRecheckLagSeconds.Set(float64(lagMs) / 1000)
	PlatformRecheckLagReading.Refreshed()
	return tasks, nil
}

// recheckKey 认一条待办:发送者和发送时刻,三张表用同一个键。
type recheckKey struct{ sender, acceptedMs uint64 }

// recheckPage 读 after 之后的一页待办,以及其中哪些已有结局、哪些还在租期里。
// 拆成三条语句,每条都按索引定位、读的行数不超过一页;写成一条带 NOT EXISTS 的查询,会不会通读另外两张表就要看优化器怎么选。
func (s *Store) recheckPage(ctx context.Context, after recheckKey, now uint64) (keys []recheckKey, finished, leased map[recheckKey]bool, err error) {
	err = s.eachRecheckKey(ctx, func(key recheckKey) { keys = append(keys, key) },
		"SELECT sender_player_id,accepted_ms FROM chat_platform_recheck WHERE accepted_ms>=? AND (accepted_ms>? OR sender_player_id>?) ORDER BY accepted_ms,sender_player_id LIMIT ?",
		after.acceptedMs, after.acceptedMs, after.sender, platformRecheckPageRows)
	if err != nil || len(keys) == 0 {
		return nil, nil, nil, err
	}
	args := make([]any, 0, 2*len(keys)+1)
	for _, key := range keys {
		args = append(args, key.sender, key.acceptedMs)
	}
	inPage := "(sender_player_id,accepted_ms) IN (" + strings.TrimSuffix(strings.Repeat("(?,?),", len(keys)), ",") + ")"
	finished, leased = make(map[recheckKey]bool, len(keys)), map[recheckKey]bool{}
	if err = s.eachRecheckKey(ctx, func(key recheckKey) { finished[key] = true },
		"SELECT sender_player_id,accepted_ms FROM chat_platform_recheck_done WHERE "+inPage, args...); err != nil {
		return nil, nil, nil, err
	}
	err = s.eachRecheckKey(ctx, func(key recheckKey) { leased[key] = true },
		"SELECT sender_player_id,accepted_ms FROM chat_platform_recheck_claim WHERE "+inPage+" AND claimed_ms>?", append(args, now-min(now, platformRecheckLeaseMs))...)
	return keys, finished, leased, err
}

// eachRecheckKey 跑一条只返回待办键的查询,逐行交给 visit。
func (s *Store) eachRecheckKey(ctx context.Context, visit func(recheckKey), query string, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key recheckKey
		if err := rows.Scan(&key.sender, &key.acceptedMs); err != nil {
			return err
		}
		visit(key)
	}
	return rows.Err()
}

// claimPlatformRecheck 认领一条待补审的下一次尝试。返回 false = 这一次不归本副本(在租期里,或别的副本先认领了)。
func (s *Store) claimPlatformRecheck(ctx context.Context, sender, acceptedMs uint64) (PlatformRecheckTask, bool, error) {
	task := PlatformRecheckTask{SenderPlayerID: sender, AcceptedMs: int64(acceptedMs)}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return task, false, err
	}
	defer tx.Rollback()
	now, err := s.clock(ctx, tx)
	if err != nil {
		return task, false, err
	}
	var attempts uint32
	var lastClaimMs uint64
	if err = tx.QueryRowContext(ctx,
		"SELECT COUNT(*),COALESCE(MAX(claimed_ms),0) FROM chat_platform_recheck_claim WHERE sender_player_id=? AND accepted_ms=?",
		sender, acceptedMs).Scan(&attempts, &lastClaimMs); err != nil {
		return task, false, err
	}
	if attempts > 0 && lastClaimMs+platformRecheckLeaseMs > now {
		return task, false, nil // 上一次还在租期里:可能有副本正在做,也可能是平台不可用之后的重试间隔
	}
	task.Attempt = attempts
	if attempts >= PlatformRecheckMaxAttempts {
		task.Exhausted = true
		return task, true, nil
	}
	res, err := tx.ExecContext(ctx,
		"INSERT IGNORE INTO chat_platform_recheck_claim(sender_player_id,accepted_ms,attempt,claimed_ms,accepted_at) VALUES (?,?,?,?,?)",
		sender, acceptedMs, attempts, now, acceptedAt(acceptedMs))
	if err != nil {
		return task, false, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return task, false, nil // 别的副本先认领了这一次
	}
	var found int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM chat_world_retraction WHERE sender_player_id=? AND accepted_ms=? LIMIT 1",
		sender, acceptedMs).Scan(&found)
	switch {
	case err == nil:
		task.AlreadyRetracted = true
	case !errors.Is(err, sql.ErrNoRows):
		return task, false, err
	default:
		var payload []byte
		err = tx.QueryRowContext(ctx,
			"SELECT request_payload FROM chat_send_authority WHERE player_id=? AND state=1 AND accepted_ms=? AND stream_key=? LIMIT 1",
			sender, acceptedMs, []byte(worldStreamKey(sender))).Scan(&payload)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			task.Missing = true
		case err != nil:
			return task, false, err
		default:
			request := &chatpb.SendChatRequest{}
			if proto.Unmarshal(payload, request) != nil || request.GetMessage() == nil {
				return task, false, errors.New("chat permanent original record is corrupt")
			}
			task.Content = strings.TrimSpace(request.GetMessage().GetContent())
		}
	}
	if err = tx.Commit(); err != nil {
		return task, false, err
	}
	return task, true, nil
}

// FinishPlatformRecheck 记下一条待补审的结局。同一条记过就不再记(INSERT IGNORE):两个副本都判了「放弃」也只有一行。
func (s *Store) FinishPlatformRecheck(ctx context.Context, sender uint64, acceptedMs int64, outcome RecheckOutcome) error {
	if sender == 0 || acceptedMs <= 0 || outcome < RecheckPassed || outcome > RecheckGaveUp {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now, err := s.clock(ctx, tx)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx,
		"INSERT IGNORE INTO chat_platform_recheck_done(sender_player_id,accepted_ms,outcome,done_ms,accepted_at) VALUES (?,?,?,?,?)",
		sender, uint64(acceptedMs), uint8(outcome), now, acceptedAt(uint64(acceptedMs))); err != nil {
		return err
	}
	return tx.Commit()
}

// readClock 在一个短事务里取库的时间:各副本按同一个钟判租期与积压。不设 ReadOnly,与本包其余事务同一写法。
func (s *Store) readClock(ctx context.Context) (uint64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	return s.clock(ctx, tx)
}
