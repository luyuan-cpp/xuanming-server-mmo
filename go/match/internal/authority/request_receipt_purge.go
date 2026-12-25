package authority

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// 玩家请求收据的保留期清理(2026-12-10,docs/design/player-data-capacity-and-slimming-audit.md §9.1)。
//
// 这几类行都只为一件事留着:同一个 request_id 重放时回同一个结论。以前没有清理,每个请求永久留一行,整队和点名成局意图还带整份原件。
// 能删的依据是两边各守一半的约定:
//   - 客户端把原件(本机落盘的,以及进程里还挂着的)从第一次落盘起只留 7 天,过期不再重放
//     (mmorpg-client DurableRequestFileStore.MatchRequestMaxAge;本机时钟被拨回时最多拖到 14 天);
//   - 服务端把终态的收据从请求第一次落库起留够保留期(logic.requestReceiptRetention,30 天)再删,比客户端那一头至少长 16 天。
//
// 这条约定防的是老实的客户端隔了很久把旧请求再办一次,不是防攻击:想多办一次的人随时可以发一个新请求,走的是同一套准入。
// 入队请求的原件客户端本来就不重放(只带着 request_id 查状态、撤销);万象残局每次点击都是新 request_id,也不落盘。
//
// 点名成局意图八种都清(2026-12-25;之前只清 1、8,帮战的 6 是同一天先加的)。留着它们代价不只是行数:原件里有全员的票
// (账号、网络画像),帮战攻旗局的正文还带着守旗阵至多三人的整份战斗快照,一个人注销之后这些还一直在。
// request_id 不由客户端发的几种,键由各自的业务定,逐种看过谁会在三十天以后再拿它来:
//   - 帮会活动(2):帮会服照落盘的开战原件重放、取消,而一局满 30 天读不到结果就记成失败、不再办(guild 历练巡检,
//     completion_payload_purge.go 文件头)。真有更晚的开战,全团的占用租约早已到期,准入不过;取消则重新立一条墓碑。
//   - 切磋(3)、生死状(7):键是战书号,几分钟就有结论。应战都先读战书行:切磋的意图不在就按战书过期回(decideChallengeOnce),
//     生死状的战书成局之后不会再发起第二次。
//   - 群仙问道赛(4):键是(对局号, 第几局, 就位时刻),成局时先核赛事对局行还停在这一次就位(lockTournamentLaunchTx)。
//   - 瑞兽(5):准入按数据库时钟核活动窗口。
//   - 帮战(6):帮会服每次开战现发 request_id,调用返回后没有人再拿着它;正文只在建房那一刻读(DirectPayloadByBattle)。
//
// 过了保留期的 request_id 再来,按一个新请求办:照常过全部准入校验,不是放行(与观战意图的保留期同口径,PurgeClosedSpectatorIntents)。
//
// 只删终态的行。还在恢复游标里的(等观战退出的入队意图、没成局也没关闭的点名成局意图、没关单的整队)多久都不删;
// 时间列是 0 的行年龄未知(加列之前写的),也不删。

// RequestReceiptKind 是一类请求收据。
type RequestReceiptKind int

const (
	ReceiptTeamAction RequestReceiptKind = iota // 组队动作回执 team_action_receipt:写入即终态
	ReceiptJoinIntent                           // 入队意图 match_join_intent:2 已提交原票、3 已撤销
	// 点名成局意图 match_direct_intent,一种一类:已成局或已关闭(切磋还有拒战)
	ReceiptPlayerLaunchIntent        // kind=1 玩家本人发起
	ReceiptGuildActivityLaunchIntent // kind=2 帮会活动
	ReceiptChallengeLaunchIntent     // kind=3 切磋
	ReceiptTournamentLaunchIntent    // kind=4 群仙问道赛
	ReceiptFestivalBeastLaunchIntent // kind=5 瑞兽迎春
	ReceiptGuildWarLaunchIntent      // kind=6 帮战
	ReceiptJianghuDuelLaunchIntent   // kind=7 天墉生死状
	ReceiptPuzzleLaunchIntent        // kind=8 万象残局坊
	ReceiptTeamLaunch                // 整队开战 team_launch:5 已关单;成员占用行与同主键的点名成局意图随它一起删
)

// RequestReceiptKinds 是清理循环逐类清的顺序。
var RequestReceiptKinds = []RequestReceiptKind{ReceiptTeamAction, ReceiptJoinIntent,
	ReceiptPlayerLaunchIntent, ReceiptGuildActivityLaunchIntent, ReceiptChallengeLaunchIntent, ReceiptTournamentLaunchIntent,
	ReceiptFestivalBeastLaunchIntent, ReceiptGuildWarLaunchIntent, ReceiptJianghuDuelLaunchIntent, ReceiptPuzzleLaunchIntent, ReceiptTeamLaunch}

// requestReceiptSpec 是一类收据的翻页与删除写法。terminal 里的等值条件加上 (timeColumn, ownerColumn, request_high, request_low)
// 必须正好是一条索引,CheckCandidateIndexes 核对它们在:缺了每一页都是全表扫描加排序,一步的预算内跑不完,清理永远不前进。
type requestReceiptSpec struct {
	name        string // 指标 receipt 标签的取值
	table       string
	timeColumn  string // 请求第一次落库的时刻(match 库时钟,毫秒)
	ownerColumn string // 发起请求的玩家,由帮会、赛事发起的是帮会号、对局号;各副本按它分片
	terminal    string // 终态条件:读页时筛选,删除时复核
	keyColumns  string // 主键列
	keyRow      string // 主键的一行占位符,三个 ? 依次是 ownerColumn、request_high、request_low
}

var requestReceiptSpecs = map[RequestReceiptKind]requestReceiptSpec{
	ReceiptTeamAction: {name: "team_action", table: "team_action_receipt", timeColumn: "created_ms", ownerColumn: "actor_id",
		terminal: "1=1", keyColumns: "actor_id,request_high,request_low", keyRow: "(?,?,?)"},
	ReceiptJoinIntent: {name: "join_intent", table: "match_join_intent", timeColumn: "created_ms", ownerColumn: "player_id",
		terminal: "state IN (2,3)", keyColumns: "player_id,request_high,request_low", keyRow: "(?,?,?)"},
	ReceiptPlayerLaunchIntent:        directIntentReceipt("player_launch_intent", DirectKindPlayerLaunch, directIntentClosed),
	ReceiptGuildActivityLaunchIntent: directIntentReceipt("guild_activity_launch_intent", DirectKindGuildActivity, directIntentClosed),
	// 拒战只落一条墓碑:没成局、没关闭,准入也没备过(decideChallengeOnce)。还等着退出观战的应战 exit_prepared=1,不在其中。
	ReceiptChallengeLaunchIntent:     directIntentReceipt("challenge_launch_intent", DirectKindChallenge, directIntentClosed+" OR exit_prepared=0"),
	ReceiptTournamentLaunchIntent:    directIntentReceipt("tournament_launch_intent", DirectKindTournament, directIntentClosed),
	ReceiptFestivalBeastLaunchIntent: directIntentReceipt("festival_beast_launch_intent", DirectKindFestivalBeast, directIntentClosed),
	ReceiptGuildWarLaunchIntent:      directIntentReceipt("guild_war_launch_intent", DirectKindGuildWar, directIntentClosed),
	ReceiptJianghuDuelLaunchIntent:   directIntentReceipt("jianghu_duel_launch_intent", DirectKindJianghuDuel, directIntentClosed),
	ReceiptPuzzleLaunchIntent:        directIntentReceipt("puzzle_launch_intent", DirectKindTacticalPuzzle, directIntentClosed),
	ReceiptTeamLaunch: {name: "team_launch", table: "team_launch", timeColumn: "enqueued_ms", ownerColumn: "actor_id",
		terminal: "state=5", keyColumns: "actor_id,request_high,request_low", keyRow: "(?,?,?)"},
}

// directIntentClosed 是点名成局意图有了结论:已成局,或已关闭。
const directIntentClosed = "battle_id<>0 OR cancelled=1"

// directIntentReceipt 是一种点名成局意图的写法。kind 写死在语句里,一种走索引里自己的那一段。
func directIntentReceipt(name string, kind uint32, terminal string) requestReceiptSpec {
	k := strconv.FormatUint(uint64(kind), 10)
	return requestReceiptSpec{name: name, table: "match_direct_intent", timeColumn: "created_ms", ownerColumn: "owner_id",
		terminal: "kind=" + k + " AND (" + terminal + ")", keyColumns: "kind,owner_id,request_high,request_low", keyRow: "(" + k + ",?,?,?)"}
}

// String 是这类收据在指标与日志里的名字(代码常量)。
func (k RequestReceiptKind) String() string { return requestReceiptSpecs[k].name }

// expired 是「终态且早于截止时刻」的条件,带一个绑定参数(截止时刻)。
func (spec requestReceiptSpec) expired() string {
	return spec.terminal + " AND " + spec.timeColumn + ">0 AND " + spec.timeColumn + "<?"
}

// keys 回 rows 这些行的主键占位符(每行一个 keyRow)与绑定参数。
func (spec requestReceiptSpec) keys(rows []RequestReceiptCursor) (string, []any) {
	args := make([]any, 0, 3*len(rows)+1)
	for _, row := range rows {
		args = append(args, row.Owner, row.High, row.Low)
	}
	return strings.TrimSuffix(strings.Repeat(spec.keyRow+",", len(rows)), ","), args
}

// RequestReceiptCursor 是保留期清理的翻页位置:上一页最后一行的 (时间列, ownerColumn, request_high, request_low)。零值 = 从头扫。
type RequestReceiptCursor struct {
	CreatedMs, Owner, High, Low uint64
}

// PurgeExpiredRequestReceipts 读本副本片里一页「终态、第一次落库早于 match 库当前时刻 − retention」的 kind 类收据并按主键删掉,
// 返回下一页的位置与删掉的行数(整队按整队行计)。扫到末尾时位置回到零值。
// 按游标翻页、不每轮从头删前 N 条:TiDB 删掉的索引项在 GC 之前仍留在区间前端,同 PurgeExpiredBattleScriptReviews。
// 幂等,多副本同时跑无害,也不持玩家锁:终态不会变回非终态;行被删后同一 request_id 重放重建的行时间列是新的,
// 删除语句上的终态与时间条件挡住它。
func (s *Store) PurgeExpiredRequestReceipts(ctx context.Context, kind RequestReceiptKind, retention time.Duration, after RequestReceiptCursor, limit int) (RequestReceiptCursor, int64, error) {
	spec, known := requestReceiptSpecs[kind]
	if !known || retention <= 0 {
		// 保留期 0 等于办完即删:只可能是装配错了,不删。
		return after, 0, errors.New("request receipt purge: unknown receipt kind or non-positive retention")
	}
	retentionMs := uint64(retention.Milliseconds())
	stamp, err := s.Now(ctx)
	if err != nil {
		return after, 0, err
	}
	if stamp < retentionMs {
		return RequestReceiptCursor{}, 0, nil
	}
	cutoff := stamp - retentionMs
	page, err := s.expiredRequestReceiptPage(ctx, spec, after, cutoff, limit)
	if err != nil {
		return after, 0, err
	}
	var next RequestReceiptCursor
	if len(page) > 0 && len(page) == limit {
		next = page[len(page)-1]
	}
	if len(page) == 0 {
		return next, 0, nil
	}
	var deleted int64
	if kind == ReceiptTeamLaunch {
		deleted, err = s.deleteClosedTeamLaunches(ctx, page, cutoff)
	} else {
		deleted, err = s.deleteExpiredRequestReceipts(ctx, spec, page, cutoff)
	}
	if err != nil {
		return after, 0, err
	}
	return next, deleted, nil
}

// expiredRequestReceiptPage 沿 (时间列, 主键) 索引读 after 之后的一页过期终态收据,只读本副本负责的片。
// 时间列 >= 是给优化器的范围下界,元组比较才是精确的翻页条件(同 PurgeClosedSpectatorIntents)。
func (s *Store) expiredRequestReceiptPage(ctx context.Context, spec requestReceiptSpec, after RequestReceiptCursor, cutoff uint64, limit int) ([]RequestReceiptCursor, error) {
	source, owned, shardArgs := s.WorkShardScan(workRequestReceipt, spec.table)
	order := spec.timeColumn + "," + spec.ownerColumn + ",request_high,request_low"
	args := append([]any{cutoff, after.CreatedMs, after.CreatedMs, after.Owner, after.High, after.Low}, shardArgs...)
	rows, err := s.DB.QueryContext(ctx, "SELECT "+order+" FROM "+source+" WHERE "+spec.expired()+" AND "+spec.timeColumn+">=? AND ("+order+")>(?,?,?,?) AND "+owned+
		" ORDER BY "+order+" LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []RequestReceiptCursor
	for rows.Next() {
		var row RequestReceiptCursor
		if err = rows.Scan(&row.CreatedMs, &row.Owner, &row.High, &row.Low); err != nil {
			return nil, err
		}
		page = append(page, row)
	}
	return page, rows.Err()
}

// deleteExpiredRequestReceipts 按主键删 page 里的行,带终态与时间条件复核,回删掉的行数。
func (s *Store) deleteExpiredRequestReceipts(ctx context.Context, spec requestReceiptSpec, page []RequestReceiptCursor, cutoff uint64) (int64, error) {
	keys, args := spec.keys(page)
	result, err := s.DB.ExecContext(ctx, "DELETE FROM "+spec.table+" WHERE ("+spec.keyColumns+") IN ("+keys+") AND "+spec.expired(), append(args, cutoff)...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// deleteClosedTeamLaunches 把 page 里仍是已关单且过期的整队连同从属行删掉,回删掉的整队行数。三处行必须在同一事务里删:
//   - 成员占用行 team_launch_role:它只能顺着整队行的主键找到,留下它就再也没有人删;
//   - 同主键的点名成局意图 match_direct_intent kind=1:意图在而整队不在时,同一 request_id 重放会新建整队,再在
//     reserveTeamLaunchOnce 逐字节核对载荷时撞上旧意图,这个 request_id 永远开不了战。
//
// 先锁住仍符合条件的整队行,再按锁到的主键删:读页之后被别的副本删掉、又被重放重建的同主键整队(enqueued_ms 是新的)不在其中,
// 它的从属行不会被误删。加锁顺序 整队 → 意图 → 占用行,与 reserveTeamLaunchOnce 相同。
func (s *Store) deleteClosedTeamLaunches(ctx context.Context, page []RequestReceiptCursor, cutoff uint64) (int64, error) {
	launch, intent := requestReceiptSpecs[ReceiptTeamLaunch], requestReceiptSpecs[ReceiptPlayerLaunchIntent]
	keys, args := launch.keys(page)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT actor_id,request_high,request_low FROM team_launch WHERE ("+launch.keyColumns+") IN ("+keys+") AND "+launch.expired()+
		" ORDER BY actor_id,request_high,request_low FOR UPDATE", append(args, cutoff)...)
	if err != nil {
		return 0, err
	}
	var locked []RequestReceiptCursor
	for rows.Next() {
		var row RequestReceiptCursor
		if err = rows.Scan(&row.Owner, &row.High, &row.Low); err != nil {
			rows.Close()
			return 0, err
		}
		locked = append(locked, row)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	if len(locked) == 0 {
		return 0, nil
	}
	// 意图带终态复核:已关单的整队名下不会有没成局的意图(成局与意图的 battle_id 在同一事务里写),万一有也不删非终态的行。
	keys, args = intent.keys(locked)
	if _, err = tx.ExecContext(ctx, "DELETE FROM match_direct_intent WHERE ("+intent.keyColumns+") IN ("+keys+") AND "+intent.terminal, args...); err != nil {
		return 0, err
	}
	keys, args = launch.keys(locked)
	if _, err = tx.ExecContext(ctx, "DELETE FROM team_launch_role WHERE ("+launch.keyColumns+") IN ("+keys+")", args...); err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM team_launch WHERE ("+launch.keyColumns+") IN ("+keys+")", args...); err != nil {
		return 0, err
	}
	return int64(len(locked)), tx.Commit()
}
