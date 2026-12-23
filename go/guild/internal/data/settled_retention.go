package data

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// 已结束对局的保留期(docs/design/horizontal-scale-logical-db.md §8.7「只增不减的表要有保留期」)。
//
// 历练、帮战、生死状的结果都从 match-results 消费,每局留一行去重:重投的结果查到它就不再入账。去重行不删,表就随总局数一直涨;
// 删早了,重投的旧结果又会入账一次。所以两头用同一个时长:
//   - 入口:结束超过 ResultReplayWindow 的结果不再入账(guild.go 分发结果的地方调 ResultPastReplayWindow);
//   - 清理:去重行再多留一天才删,盖住各机器时钟的偏差和还没提交的事务。
//
// 清理总比入口晚,就不会有一条结果过得了入口、却查不到自己的去重行。

// ResultReplayWindow 是一局的结果最晚还能入账的时长:在 match-results 里至多躺 7 天,进了死信主题再留 90 天,都还收;更旧的不收。
const ResultReplayWindow = 100 * 24 * time.Hour

// settledRowRetention 是对局结束之后去重行(历练是整组原件)留多久。
const settledRowRetention = ResultReplayWindow + 24*time.Hour

// ResultPastReplayWindow 报告这一局结束得太久,去重行可能已经清掉,分不清是不是重复的结果。没带结束时刻的不归这里判。
func ResultPastReplayWindow(finishedAtMs, nowMs uint64) bool {
	return finishedAtMs != 0 && finishedAtMs+uint64(ResultReplayWindow.Milliseconds()) < nowMs
}

// settledRowTables 是一局一行、只插不改的去重表,和各自判龄的时刻列。历练不在这里:它要整组清(TrialLobbyRepo.PurgeEndedTrials)。
var settledRowTables = []struct{ name, endedMsColumn string }{
	{guildWarBattleTable, "finished_at_ms"},
	{"guild_jianghu_grudge_applied", "applied_ms"},
}

// PurgeSettledRows 在每张去重表里删至多 limit 行过了保留期的,返回删掉的行数。各副本都跑:逐行按主键删,别的副本先删了就是 0 行。
// 片号全列(everyWorkShard),片内只读过期的那一段;不排序,先删哪一行都一样,读满 limit 行就停。
func (r *WarRepo) PurgeSettledRows(ctx context.Context, nowMs uint64, limit int) (int, error) {
	retentionMs := uint64(settledRowRetention.Milliseconds())
	if limit <= 0 || nowMs <= retentionMs {
		return 0, nil
	}
	deleted := 0
	for _, table := range settledRowTables {
		ids, err := readIDColumn(ctx, r.db, "SELECT battle_id FROM "+table.name+" WHERE "+everyWorkShard.SQL()+" AND "+table.endedMsColumn+"<? LIMIT ?",
			slices.Concat(everyWorkShard.Args(), []any{nowMs - retentionMs, limit})...)
		if err != nil {
			return deleted, fmt.Errorf("list %s past retention: %w", table.name, err)
		}
		for _, id := range ids {
			result, err := r.db.ExecContext(ctx, "DELETE FROM "+table.name+" WHERE battle_id=?", id)
			if err != nil {
				return deleted, fmt.Errorf("delete %s %d past retention: %w", table.name, id, err)
			}
			if n, err := result.RowsAffected(); err == nil {
				deleted += int(n)
			}
		}
	}
	return deleted, nil
}
