package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"shared/rolefence"
)

// rolePurgeBatches 是越积越多、一个事务清不完的几张表,一次清一批,回 true = 可能还有剩。都清完了才做 RoleFencePurge 余下的收尾。
var rolePurgeBatches = []struct {
	table string
	purge func(ctx context.Context, tx *sql.Tx, player uint64) (bool, error)
}{
	{"match_player_battle_report", purgeBattleReportListTx},
	{"match_ranked_rivalry", purgeRankedRivalryTx}, // 按赛季行找他打过哪几季,要排在删赛季行(rolePurgeDeletes)之前
	{"match_grudge_relation", purgeJianghuGrudgesTx},
	{"match_tournament_member", purgeTournamentSeasonsTx},
	{"match_tactical_puzzle_clear", purgePuzzleClearsTx}, // 锁着他的残局行,排在最后:清别的表时不挡别人闯关
}

// rolePurgeDeletes 是删角收尾按玩家整删的行:他一个人的,加上他下过、收到的战书;别的玩家没有指向它们的引用。每条一次最多删一批(purgeRowsTx)。
var rolePurgeDeletes = []struct{ table, query string }{
	{"match_rating", "DELETE FROM match_rating WHERE player_id=?"},
	{"match_network_profile", "DELETE FROM match_network_profile WHERE player_id=?"},
	// 只删已到期的:未到期的占用由挂起判定挡住删角,走到这里的只会是到期行;万一不是,留给历练释放。
	{"match_role_occupancy", "DELETE FROM match_role_occupancy WHERE player_id=? AND expires_ms<=" + fenceNowMsSQL},
	// 观战与入队意图只删终态:观战占用 5=已证实关闭,观战意图 5=已关闭,入队意图 2=已提交原票、3=已取消。
	{"match_spectator", "DELETE FROM match_spectator WHERE player_id=? AND state=5"},
	{"match_spectator_intent", "DELETE FROM match_spectator_intent WHERE player_id=? AND state=5"},
	{"match_join_intent", "DELETE FROM match_join_intent WHERE player_id=? AND state IN (2,3)"},
	{"team_action_receipt", "DELETE FROM team_action_receipt WHERE actor_id=?"},
	{"match_ranked_player_prefs", "DELETE FROM match_ranked_player_prefs WHERE player_id=?"},
	{"match_ranked_player_season", "DELETE FROM match_ranked_player_season WHERE player_id=?"},
	{"match_ranked_reward", "DELETE FROM match_ranked_reward WHERE player_id=?"},
	{"match_ranked_battle", "DELETE FROM match_ranked_battle WHERE player_id=?"},
	// 他发起天墉生死状的同目标冷却与每日未成局计数(主键以他开头);别人对他的冷却行只有双方 id 与时刻,是对方的数据,不动。
	{"match_jianghu_duel_cooldown", "DELETE FROM match_jianghu_duel_cooldown WHERE challenger_player_id=?"},
	// 他下过、收到的战书:行里有双方的账号,生死状还有双方队员的名字;过了应答时限就没有人再查,对方那边也没有列表指着它,整行删。
	// 没有结论的切磋(没过期的待应答、4 已接受待退出)挡着删角,走到这里不会有。生死状不挡:他应不了,对方按战书已失效处理。
	{"match_challenge_invitation", "DELETE FROM match_challenge_invitation WHERE challenger_player_id=? AND state<>4"},
	{"match_challenge_invitation", "DELETE FROM match_challenge_invitation WHERE target_player_id=? AND state<>4"},
	{"match_jianghu_duel_invitation", "DELETE FROM match_jianghu_duel_invitation WHERE challenger_captain_id=?"},
	{"match_jianghu_duel_invitation", "DELETE FROM match_jianghu_duel_invitation WHERE target_captain_id=?"},
}

// RoleFencePurge 是 match(含组队)的删角收尾清理(docs/design/account-deletion.md §6.2),在 PurgeRemovedRole 的事务里跑:
// 调用方已持这名玩家的护栏副本行锁、核过是墓碑。删他一个人的行:匹配票、评分、网络画像、本人战报列表、已到期的历练占用、终态的观战占用与
// 观战 / 入队意图、组队动作回执、本人的战斗剧本与选用(审核流水按审计保留)、他下过与收到的战书、本人的天墉生死状恩怨录(别人恩怨录里只清他的名字,
// purgeJianghuGrudgesTx)、约战帖与战报分享帖、他编的残局、试炼以弱胜强榜上他的解法、群仙问道赛里的助威、竞猜、奖励与邀请(共有战绩里只清他的名字,
// 他在的草稿队按退队处理、队长交给队友,tournament_purge.go);评级榜上的条目经待摘榜表异步摘掉(queueRankRemovalsTx)。
// 两张以弱胜强榜的分界是「这一局是不是他一个人打的」:试炼榜整行删、录像跟着放掉;论剑神局榜是一队人共有的,只清他的名字。
// 对局、结算、整队与点名成局意图是多名玩家共有的,不在这里删,各有各的期限:意图与整队终态满三十天删(request_receipt_purge.go),
// 成局行里的建房原件与带名字的上下文同样三十天清空(completion_payload_purge.go),结算行一落到终态就清掉账号(outcome_outbox.go);
// match_rating_applied、match_grudge_applied 按对局 id 记「这一局只入账一次」,不按玩家,删了重放的结果会给同局其他人再算一次,保留。
//
// 打得越久行越多(论剑每名对手一行、每局一行,热门残局的闯关记录上万行,问道赛每参加一季都要逐季清),一个事务清不完,所以每次只清一批,没清完回 true
// (rolefence.PurgeFunc)。每一批自己是完整的:战报列表行和正文引用数、宿敌行和对手那一行上他的名字、待摘榜和评分行,各在同一个事务里。
//
// 墓碑之后写这些行的入口(入队、观战、组队、生死战书、占用、终局)都先锁他的副本,在我们之后被拒;迟到的战果入账也先锁,看到墓碑就不写他的行
// (lockRoleFences)。剩下的只有观战意图的保留期清理、占用释放、生死状成局后扣回下帖次数,只动已有的行,一次只碰他的行、不等别的锁。
// 唯一与别人共有的是战报正文:本人的列表行、帖子、残局、解法删掉后给正文减引用数,减到 0 删正文,与终局挤出同一段(releaseBattleReportsTx,battle_id 升序加锁)。
// 减过引用就先提交、下一批再往下:正文行总是一个事务里最后锁的,别的入口也是这个次序。
func RoleFencePurge(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	// 匹配票一人一行,有他的账号与网络画像,整行删;没有这一行本来就等于空闲(各入口占票前都先补一行空的)。
	// 冻结之后没有入口能改他的票,走到这里要么空闲,要么已完赛、只等结算执行(删角准备只放行这一种 state=3,removalPendingTicketSQL):
	// 这一局他本人的结算随角色作废,收件箱收尾作废他的条目,发件箱查到作废或「角色已删除」就销账(outcome_outbox.go),都不看票。
	// 同局别人的票、结算发件行与整局原件都不动。整队在建房成功时就已关单(FinishTeamLaunchTx),不用他收尾。
	if _, err := tx.ExecContext(ctx, "DELETE FROM match_authority_ticket WHERE player_id=?", player); err != nil {
		return false, fmt.Errorf("purge match_authority_ticket of removed player %d: %w", player, err)
	}
	for _, batch := range rolePurgeBatches {
		more, err := batch.purge(ctx, tx, player)
		if err != nil {
			return false, fmt.Errorf("purge %s of removed player %d: %w", batch.table, player, err)
		}
		if more {
			return true, nil
		}
	}
	if err := clearFeaturedBuildNameTx(ctx, tx, player); err != nil {
		return false, fmt.Errorf("clear featured build name of removed player %d: %w", player, err)
	}
	if err := clearRankedUnderdogPlayerNamesTx(ctx, tx, player); err != nil {
		return false, fmt.Errorf("clear ranked underdog name of removed player %d: %w", player, err)
	}
	released := map[uint64]uint32{} // battle_id → 要给战报正文减的引用数
	if err := purgeTrialUnderdogSolutionsTx(ctx, tx, player, released); err != nil {
		return false, fmt.Errorf("purge match_trial_underdog_solution of removed player %d: %w", player, err)
	}
	if err := purgeTrialChallengeCardsTx(ctx, tx, player, released); err != nil {
		return false, fmt.Errorf("purge match_trial_challenge_card of removed player %d: %w", player, err)
	}
	if err := purgeSharedBattleReportsTx(ctx, tx, player, released); err != nil {
		return false, fmt.Errorf("purge match_shared_battle_report of removed player %d: %w", player, err)
	}
	if err := purgeTacticalPuzzlesTx(ctx, tx, player, released); err != nil {
		return false, fmt.Errorf("purge match_tactical_puzzle of removed player %d: %w", player, err)
	}
	if len(released) > 0 {
		if err := releaseBattleReportsTx(ctx, tx, released); err != nil {
			return false, fmt.Errorf("release battle reports of removed player %d: %w", player, err)
		}
		return true, nil // 先提交再往下:锁着正文行再去等赛季行、问道赛的行,与换季收尾的次序相反,会互等
	}
	// 先记待摘榜再删评分行:评分行在,榜上就可能有他。评分行是 rolePurgeDeletes 的第一条,后面哪张表没删完要先提交,这两步也在同一个事务里。
	if err := queueRankRemovalsTx(ctx, tx, player); err != nil {
		return false, fmt.Errorf("queue rank removals of removed player %d: %w", player, err)
	}
	for _, purge := range rolePurgeDeletes {
		more, err := purgeRowsTx(ctx, tx, purge.query, player)
		if err != nil {
			return false, fmt.Errorf("purge %s of removed player %d: %w", purge.table, player, err)
		}
		if more {
			return true, nil
		}
	}
	// 他当过赛季榜首的,清掉展示名。放在删他的赛季行之后:换季定榜首要先锁那一行(crownRankedChampion),
	// 走到这里时要么名字已经写上、在这里清掉,要么那一行没了、不会再写他。这张表一季一行。
	if _, err := tx.ExecContext(ctx, "UPDATE match_ranked_season SET champion_name='' WHERE champion_player_id=?", player); err != nil {
		return false, fmt.Errorf("clear season champion name of removed player %d: %w", player, err)
	}
	if err := purgeBattleScriptsTx(ctx, tx, player); err != nil {
		return false, fmt.Errorf("purge battle scripts of removed player %d: %w", player, err)
	}
	more, err := purgeTournamentTx(ctx, tx, player)
	if err != nil {
		return false, fmt.Errorf("purge tournament rows of removed player %d: %w", player, err)
	}
	if more {
		return true, nil
	}
	// 请求头指向的意图读不到按损坏拒绝(readSpectatorHead 的读者):还有没终结的意图就留着头。
	var open int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_spectator_intent WHERE player_id=?", player).Scan(&open); err != nil {
		return false, fmt.Errorf("count spectator intents of removed player %d: %w", player, err)
	}
	if open == 0 {
		if _, err := tx.ExecContext(ctx, "DELETE FROM match_spectator_head WHERE player_id=?", player); err != nil {
			return false, fmt.Errorf("purge match_spectator_head of removed player %d: %w", player, err)
		}
	}
	return false, nil
}

// purgeRowsTx 跑一条清多行的语句(删行或清名字),一次最多动 rolefence.PurgeBatchRows 行,回是不是满了(可能还有剩)。
func purgeRowsTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (bool, error) {
	result, err := tx.ExecContext(ctx, query+" LIMIT ?", append(slices.Clip(args), rolefence.PurgeBatchRows)...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == rolefence.PurgeBatchRows, err
}

// playerSeasonRows 拼「他在这些赛季里的行」的条件和参数,给主键以 (season_id, player_id) 开头、又没有按玩家索引的表用。
// 全部赛季放进一条语句,按主键点查。不要逐季各发一条:赛季只增不删,语句数会跟着开服时间涨,总有一天一轮 2 秒做不完,
// 账号就永远注销不掉(docs/design/account-deletion.md §6.1)。
func playerSeasonRows(player uint64, seasons []uint64) (string, []any) {
	return "player_id=? AND season_id IN(" + sqlPlaceholders(len(seasons)) + ")", uint64Args([]any{player}, seasons)
}

// sortedSeasonsTx 读出 query 列的赛季,从旧到新。
func sortedSeasonsTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]uint64, error) {
	seasons, err := queryUint64Set(ctx, tx, query, args...)
	return slices.Sorted(maps.Keys(seasons)), err
}

// removedPlayers 挑出 players 里已经注销的(护栏副本是墓碑,account 空串)。只读不锁:护栏行要先于业务行加锁,调用方手里已经有业务行的锁,
// 再去锁就反了。所以调用方自己要保证先后:他的收尾也锁调用方手里的那一行赛季行(问道赛、论剑各锁自己的),谁先提交后面的都看得见。
func removedPlayers(ctx context.Context, tx *sql.Tx, players []uint64) (map[uint64]bool, error) {
	if len(players) == 0 {
		return nil, nil
	}
	return queryUint64Set(ctx, tx, "SELECT player_id FROM role_fence WHERE account='' AND player_id IN("+sqlPlaceholders(len(players))+")", uint64Args(nil, players)...)
}

// queueRankRemovalsTx 按他有评分的计分模式各记一行待摘榜(match_rank_removal),投榜循环随后向 rank 摘掉他(publishRankRemovals)。
// 评分行与榜项同生:有评分的模式才可能在那张榜上;不计分的模式没有榜,不记。重放时评分行已删(上一次提交了)就什么都不记,
// 没提交则整笔回滚,所以同一 (模式, 玩家) 至多一行;主键冲突按已记处理。
func queueRankRemovalsTx(ctx context.Context, tx *sql.Tx, player uint64) error {
	rows, err := tx.QueryContext(ctx, "SELECT mode FROM match_rating WHERE player_id=? ORDER BY mode", player)
	if err != nil {
		return err
	}
	var modes []uint32
	for rows.Next() {
		var mode uint32
		if err = rows.Scan(&mode); err != nil {
			rows.Close()
			return err
		}
		modes = append(modes, mode)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, mode := range modes {
		if _, rated := RankBoardType(mode); !rated {
			continue
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO match_rank_removal (mode,player_id,created_ms) VALUES (?,?,"+fenceNowMsSQL+
			") ON DUPLICATE KEY UPDATE created_ms=created_ms", mode, player); err != nil {
			return err
		}
	}
	return nil
}

// purgeBattleScriptsTx 删这名玩家自己写的战斗剧本和他的选用(docs/design/battle-script.md §6):剧本正文是他写的内容,随角色删;
// 选用只指向本人剧本或官方剧本,别的玩家没有指向它们的引用。审核流水 match_battle_script_review 是审核留痕(谁在什么时候审了
// 哪一版正文),按审计保留,这里不删;过了保留期(缺省 180 天)由 PurgeExpiredBattleScriptReviews 统一删(docs/design/account-deletion.md §6.2)。
// 剧本行先按 owner 索引普通读候选,再按主键逐行删,与审核对剧本行的 FOR UPDATE 点锁串行:审核先提交,我们随后删掉;
// 我们先删,审核读不到行按过时拒绝。玩家自己的提交、删除、选用都先锁他的副本,墓碑之后不会再有新行。
func purgeBattleScriptsTx(ctx context.Context, tx *sql.Tx, player uint64) error {
	rows, err := tx.QueryContext(ctx, "SELECT script_id FROM match_battle_script WHERE owner_player_id=? ORDER BY script_id", player)
	if err != nil {
		return err
	}
	var scripts []uint64
	for rows.Next() {
		var id uint64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		scripts = append(scripts, id)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM match_battle_script_loadout WHERE player_id=?", player); err != nil {
		return err
	}
	for _, id := range scripts {
		if _, err = tx.ExecContext(ctx, "DELETE FROM match_battle_script WHERE script_id=? AND owner_player_id=?", id, player); err != nil {
			return err
		}
	}
	return nil
}

// purgeBattleReportListTx 删这名玩家的一批战报列表行,同一事务给正文减引用数。与 evictBattleReportsTx 同一口径:
// 只按真正删掉的行计数,同一行被并发删到 0 行时不多减。每行 3 条语句:删列表行、正文减引用、减到 0 删正文。
// 删过就回 true、先提交:正文要按 battle_id 升序加锁(releaseBattleReportsTx),约战帖和残局随后也要减引用,放在同一个事务里升序就断了。
func purgeBattleReportListTx(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT created_ms,battle_id FROM match_player_battle_report WHERE player_id=? ORDER BY created_ms,battle_id LIMIT ?",
		player, rolefence.PurgeBatchStatements/3)
	if err != nil {
		return false, err
	}
	type listKey struct{ createdMs, battleID uint64 }
	var victims []listKey
	for rows.Next() {
		var k listKey
		if err = rows.Scan(&k.createdMs, &k.battleID); err != nil {
			rows.Close()
			return false, err
		}
		victims = append(victims, k)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	released := map[uint64]uint32{}
	for _, v := range victims {
		result, err := tx.ExecContext(ctx, "DELETE FROM match_player_battle_report WHERE player_id=? AND created_ms=? AND battle_id=?", player, v.createdMs, v.battleID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if n == 1 {
			released[v.battleID]++
		}
	}
	return len(victims) > 0, releaseBattleReportsTx(ctx, tx, released)
}

// purgeRankedRivalryTx 清一批他的论剑宿敌账本(最多 rolefence.PurgeBatchRows 行),清过就回 true。
// 每名交过手的对手一行,打满一季有上千行。宿敌关系是对称的:有 (赛季, 他, 对手) 就有 (赛季, 对手, 他)。所以先按主键前缀
// (season_id, player_id) 读出一批,按完整主键清掉对手那一行上他的名字(对手自己的胜负统计不动),再删他自己的这一批行。
// 两步在同一个事务里,「他自己的行还在」就等于「对手那一行还没清」,下一批接着剩下的做。不全表扫描,也不用另加按对手的索引。
// 互为宿敌的两名角色同时收尾可能互等,数据库让其中一方回滚,下一轮重来。
func purgeRankedRivalryTx(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	seasons, err := sortedSeasonsTx(ctx, tx,
		"SELECT season_id FROM match_ranked_player_season WHERE player_id=? UNION SELECT season_id FROM match_ranked_season", player)
	if err != nil || len(seasons) == 0 {
		return false, err
	}
	his, args := playerSeasonRows(player, seasons)
	rows, err := tx.QueryContext(ctx, "SELECT season_id,opponent_id FROM match_ranked_rivalry WHERE "+his+" ORDER BY season_id,opponent_id LIMIT ?",
		append(args, rolefence.PurgeBatchRows)...)
	if err != nil {
		return false, err
	}
	var mirrors, own []any
	for rows.Next() {
		var seasonID, rival uint64
		if err = rows.Scan(&seasonID, &rival); err != nil {
			rows.Close()
			return false, err
		}
		mirrors = append(mirrors, seasonID, rival, player)
		own = append(own, seasonID, player, rival)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil || len(own) == 0 {
		return false, err
	}
	keys := "(season_id,player_id,opponent_id) IN (" + sqlRows(len(own)/3, 3) + ")"
	if _, err = tx.ExecContext(ctx, "UPDATE match_ranked_rivalry SET opponent_name='' WHERE "+keys, mirrors...); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM match_ranked_rivalry WHERE "+keys, own...)
	return true, err
}

// clearFeaturedBuildNameTx 问道名局汇总表里代表玩家是他的,清掉展示名(按 featured_player_id 索引找,不逐季翻流派表)。
// 他有的局可能还没并进汇总表,所以先锁最新的赛季行,后台合并每一批也先锁它(mergeFeaturedBuildPage):要么那一批已经并完、在这里清掉,
// 要么它等我们提交、看到墓碑就不写他的名字。加锁次序与合并相同:赛季行 → 汇总行 → 战报正文,所以排在释放战报引用之前。
// 不要改成逐局锁他没并的局:合并停得越久语句越多,一轮做不完,合并恢复之前就注销不掉。
func clearFeaturedBuildNameTx(ctx context.Context, tx *sql.Tx, player uint64) error {
	if _, err := lockLatestRankedSeasonTx(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE match_ranked_featured_build SET featured_player_name='' WHERE featured_player_id=?", player)
	return err
}

// purgeJianghuGrudgesTx 清理他的天墉生死状个人恩怨录(docs/design/account-deletion.md §6.2,2026-11-30):
//   - 他自己的宿敌行 match_grudge_relation 与交手摘要 match_grudge_log 整删:玩家个人数据,别人没有指向它们的引用;
//   - 别人恩怨录里指向他的镜像行只清名字(peer_name 置空,客户端显示「道友 <id>」),对方的胜负、连胜与交手摘要照留,那是对方自己的历史;
//     同论剑宿敌账本(purgeRankedRivalryTx)的口径。
//
// 和他打过的人越多,镜像行越多,所以每次只清一批还带着名字的,清过就回 true;镜像行都清完了才删他自己的行。
//
// 镜像行按 peer_player_id 二级索引普通读出完整主键,再逐行主键点更新(本库锁定语句只做主键点操作),按 (player_id, owner_revision)
// 升序,与入账事务「按 player_id 升序加锁」同向。不按他自己的宿敌行回查对端(Java 版 purgePlayerData 的做法):两边各自只留最近 50 位宿敌,
// 他裁掉的对手可能还留着他。墓碑之后他不会再成局,写镜像行的只剩对方的「一笔勾销」与入账裁剪,都是单行操作,不会与这里成环。
// 按局记的入账闸门 match_grudge_applied 保留(只有对局 id,删了重放会给对手再算一次胜负)。
func purgeJianghuGrudgesTx(ctx context.Context, tx *sql.Tx, player uint64) (bool, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT player_id,owner_revision FROM match_grudge_relation WHERE peer_player_id=? AND peer_name<>'' ORDER BY player_id,owner_revision LIMIT ?",
		player, rolefence.PurgeBatchStatements)
	if err != nil {
		return false, err
	}
	type mirrorKey struct{ playerID, ownerRevision uint64 }
	var mirrors []mirrorKey
	for rows.Next() {
		var key mirrorKey
		if err = rows.Scan(&key.playerID, &key.ownerRevision); err != nil {
			rows.Close()
			return false, err
		}
		mirrors = append(mirrors, key)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for _, key := range mirrors {
		if _, err = tx.ExecContext(ctx,
			"UPDATE match_grudge_relation SET peer_name='' WHERE player_id=? AND owner_revision=? AND peer_player_id=?",
			key.playerID, key.ownerRevision, player); err != nil {
			return false, err
		}
	}
	if len(mirrors) > 0 {
		return true, nil
	}
	if more, err := purgeRowsTx(ctx, tx, "DELETE FROM match_grudge_log WHERE player_id=?", player); err != nil || more {
		return more, err
	}
	return purgeRowsTx(ctx, tx, "DELETE FROM match_grudge_relation WHERE player_id=?", player)
}
