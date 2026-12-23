package inbox

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	dbopts "proto/db"
	inboxpb "proto/player_inbox"
	"shared/authoritysql"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// TiDB 上的预切(设计 §4.2,D8;逐表的取舍见 docs/design/horizontal-scale-logical-db.md §8.5,改成聚簇主键之后的切法见 §8.6)。
//
// 每场战斗结算都要写流表、条目表、审计表(match 把每个人的终局原件整份入箱),开服当天就在写入热路径上;
// 而一张新表的行数据和每条索引各只有一个 Region。三张表的主键(聚簇)和索引都以 shard 开头(0..63,mix64(player_id) % 64,均匀),
// 所以行数据和每条索引都按片号每 presplitShardStep 片切一刀,并设 merge_option=deny
// (不设的话,切出的空段过一小时就被 PD 合回去)。
//
// 能设禁止合并的依据:条目行与审计行从不删除;流行只在删角清除时删(role_fence_purge.go),零散、不按键序,删不空一个 Region。
// 礼物退款表(player_inbox_gift_refund)是先插后删的队列,不切也不设。
// 赠礼台账(player_inbox_gift_ledger)只在付费赠礼到账时写一行,量远小于战斗结算、不在开服热路径上,也不切
// (fair-monetization-v2-asset-seams.md §7.2);写入量真上来时按上面的写法加进 presplitMessages。
//
// 索引清单从表的 proto 选项读,不在这里另抄一份:手册里手抄的那份漏过后加的索引,序号也写错过。
// 索引名是 proto2mysql 的命名(proto2mysql.go 的 indexNameFor / uniqueKeyName):
// 普通索引 idx_<表名>_<在 OptionIndex 里的序号,从 0 起>,唯一键 uk_<表名>。

// presplitShardStep 是每段包含的片数:64 片切成 16 段,和别的预切表段数相同。
const presplitShardStep = 4

// presplitMessages 是要预切的三张表。
func presplitMessages() []proto.Message {
	return []proto.Message{&inboxpb.PlayerInboxStream{}, &inboxpb.PlayerInboxItemRow{}, &inboxpb.PlayerInboxAudit{}}
}

// PresplitTiDB 在 TiDB 上给流表、条目表、审计表设禁止合并并预切,MySQL 上什么都不做。可重复执行,-migrate 每次都调。
func PresplitTiDB(ctx context.Context, db *sql.DB, schema string) error {
	for _, message := range presplitMessages() {
		table, primaryKeyColumns, indexes, err := presplitPlan(message)
		if err != nil {
			return err
		}
		if err := authoritysql.PresplitResidentTable(ctx, db, schema, table, primaryKeyColumns, shardCuts(), indexes); err != nil {
			return err
		}
	}
	return nil
}

// shardCuts 是片号的切点 4, 8, …, 60。
func shardCuts() []uint64 {
	cuts := make([]uint64, 0, ShardCount/presplitShardStep-1)
	for shard := uint64(presplitShardStep); shard < ShardCount; shard += presplitShardStep {
		cuts = append(cuts, shard)
	}
	return cuts
}

// presplitPlan 从表的 proto 选项读出表名、主键列数和要切的二级索引(唯一键、各普通索引)。
// 主键是聚簇的,没有单独的主键索引:它只出列数,给行数据的切点用。
// 主键或哪条索引不以 shard 开头就报错:按片号切对它没有意义,加这样的索引时要回到这里另定切法。
func presplitPlan(message proto.Message) (string, int, []authoritysql.SplitIndex, error) {
	options := message.ProtoReflect().Descriptor().Options()
	option := func(extension protoreflect.ExtensionType) string {
		value, _ := proto.GetExtension(options, extension).(string)
		return value
	}
	table := option(dbopts.E_OptionTableName)
	keys := [][2]string{{"PRIMARY", option(dbopts.E_OptionPrimaryKey)}}
	if unique := option(dbopts.E_OptionUniqueKey); unique != "" {
		keys = append(keys, [2]string{"uk_" + table, unique})
	}
	if index := option(dbopts.E_OptionIndex); index != "" {
		for i, columns := range strings.Split(index, ";") {
			keys = append(keys, [2]string{fmt.Sprintf("idx_%s_%d", table, i), columns})
		}
	}
	primaryKeyColumns := 0
	indexes := make([]authoritysql.SplitIndex, 0, len(keys)-1)
	for i, key := range keys {
		columns := strings.Split(key[1], ",")
		if strings.TrimSpace(columns[0]) != "shard" {
			return "", 0, nil, fmt.Errorf("table %s key %s (%s) does not start with shard, it cannot be pre-split by shard", table, key[0], key[1])
		}
		if i == 0 {
			primaryKeyColumns = len(columns)
			continue
		}
		indexes = append(indexes, authoritysql.SplitIndex{Name: key[0], Columns: len(columns)})
	}
	return table, primaryKeyColumns, indexes, nil
}
