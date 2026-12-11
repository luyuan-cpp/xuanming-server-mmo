package inbox

import (
	"slices"
	"testing"

	inboxpb "proto/player_inbox"
	"shared/authoritysql"
)

// 预切清单按今天的 proto 钉住:主键列数、索引名与列数写成字面量,和真库里 SHOW INDEX 的结果对得上才算对
// (docs/ops/player-inbox-runbook.md §12 的核对项)。给这三张表加减索引、改主键时这里会红,照 proto 改字面量即可;
// 报「does not start with shard」时不是改字面量的事,要回 presplit.go 给新索引另定切法。
func TestPresplitPlanMatchesTableProtos(t *testing.T) {
	type plan struct {
		table             string
		primaryKeyColumns int
		indexes           []authoritysql.SplitIndex
	}
	want := []plan{
		{"player_inbox_stream", 3, []authoritysql.SplitIndex{{Name: "idx_player_inbox_stream_0", Columns: 2}}},
		{"player_inbox_item", 4, []authoritysql.SplitIndex{
			{Name: "uk_player_inbox_item", Columns: 4},
			{Name: "idx_player_inbox_item_0", Columns: 3}, {Name: "idx_player_inbox_item_1", Columns: 3},
		}},
		{"player_inbox_audit", 5, nil},
	}
	messages := presplitMessages()
	if len(messages) != len(want) {
		t.Fatalf("pre-split covers %d tables, want %d", len(messages), len(want))
	}
	for i, message := range messages {
		table, primaryKeyColumns, indexes, err := presplitPlan(message)
		if err != nil {
			t.Fatalf("presplitPlan(%s): %v", want[i].table, err)
		}
		if table != want[i].table || primaryKeyColumns != want[i].primaryKeyColumns || !slices.Equal(indexes, want[i].indexes) {
			t.Fatalf("pre-split plan = %s %d %+v, want %s %d %+v", table, primaryKeyColumns, indexes, want[i].table, want[i].primaryKeyColumns, want[i].indexes)
		}
	}
}

// 片号切点是 4, 8, …, 60:64 片切成 16 段。
func TestShardCuts(t *testing.T) {
	want := []uint64{4, 8, 12, 16, 20, 24, 28, 32, 36, 40, 44, 48, 52, 56, 60}
	if got := shardCuts(); !slices.Equal(got, want) {
		t.Fatalf("shardCuts() = %v, want %v", got, want)
	}
}

// 键不以 shard 开头就拒绝:本库的表键都以 shard 开头,这里拿一个不是表的 message(没有主键选项)验这条。
func TestPresplitPlanRefusesKeysNotLedByShard(t *testing.T) {
	if _, _, _, err := presplitPlan(&inboxpb.BattleSettlementInboxRequest{}); err == nil {
		t.Fatal("a message whose primary key does not start with shard must be refused")
	}
}
