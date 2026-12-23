#!/usr/bin/env python3
r"""上线后改不了的参数(docs/design/launch-irreversible-parameters.md)的静态守卫。

为什么有这个脚本:存档库数、目录片数、各张表的分片函数、发号计数器布局与打散常量、账号键前缀这些值,
上线后改了就找不到老数据或者发出重号。它们散在 Go、C++、PowerShell、SQL 四种文件里,总表把它们列在一处。
光有总表不够:2026-12-10 当天闸门表分区数由 16 改成 64,总表要靠改的人记得去同步;各行引用的行号几小时内漂了两次。
Go 的金样单测要编译才能跑,而 Go 全模块门禁那时已经红了两周,新的红会淹在旧的红里。本脚本不编译、只读文本,
把「代码里的值」「总表里的行」「总表点名的守卫」三样钉在一起,CI 每次提交都跑。

判定(任意一条不满足就判红):
  1. REGISTRY 的每一条:指定文件里,那条正则出现的次数必须等于登记的次数(缺省 1)。值就写死在正则里,
     所以改值、改公式、挪文件、删掉都会红。登记次数写 0 表示「不许出现」(1.11 的手写建表语句就是这样钉的)。
  2. 总表的每一行(以「| **1.4 」这样的行号开头)都要在 REGISTRY 里有条目;REGISTRY 用到的行号总表里都要有。
  3. REGISTRY 条目指向的文件,总表对应那一行里必须写着这个文件的仓内路径。
  4. 总表里写的仓内路径(go/、cpp/、tools/、deploy/、proto/、docs/ 开头的反引号内容)必须存在。
  5. 总表里点名的 Go 单测(反引号里的 TestXxx)必须真的存在于 go/ 下某个 _test.go:守卫被删、被改名也要红。
  6. proto/ 下的 .proto 文件一个都不许声明 OptionTiDBNonclusteredPK(1.11):整棵扫,新加的表也管得到。
     审过的例外(主键第一列单调又改不了键)在 REGISTRY 给那个文件登记这条正则的次数,就按登记的次数核。

红了怎么办:
  上线前      这些值可以改。把代码、总表对应的行、它的金样单测、本文件的 REGISTRY 四处一起改,再跑本脚本。
  上线后      先看总表那一行的「真要改得做什么」。写着「永不」的把改动撤回;「只加」「重建」的照那一栏做。
  只是挪文件  改 REGISTRY 的路径和总表那一行的路径。
  误报        正则写得太死(例如排版变了)就放宽正则,但不能把值从正则里拿掉。

总表不写行号,只写文件和符号名:行号由本脚本的正则代替,不会漂。

用法:python3 tools/scripts/check_launch_irreversible_parameters.py [--root <仓库根>]
退出码:0 = 干净;1 = 有违规;2 = 用法或环境错误。
"""
from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

DOC = 'docs/design/launch-irreversible-parameters.md'

_PLACEMENT = 'go/shared/placement/placement.go'
_ROUTE = 'go/shared/placement/route.go'
_DIRSHARD = 'go/shared/dirshard/dirshard.go'
_INBOXSHARD = 'go/shared/inboxshard/shard.go'
_SCHEMA = 'go/data_service/internal/store/schema.go'
_ISSUER = 'go/data_service/internal/idissuer/issuer.go'
_MIX_GO = 'go/shared/idsegment/mix.go'
_MIX_CPP = 'cpp/libs/modules/id_segment/guid_mix.h'
_WRITER = 'go/shared/authoritysql/writer.go'
_CATALOG = 'go/shared/authoritysql/catalog.go'
_GATEWAY_SQL = 'deploy/mysql-init/gateway_tables.sql'
_DEPLOY = 'tools/scripts/k8s_deploy.ps1'
_RELEASE_COMMON = 'tools/scripts/lib/release_common.ps1'
_AUTH = 'go/login/internal/logic/pkg/auth/'
_AUTH_INIT = 'go/login/internal/svc/auth_init.go'

# 1.11 用的两条正则:proto 里的选项语句(注释里提到选项名不算),和建表语句里的非聚簇关键字。
_NONCLUSTERED_OPTION = r'^\s*option\s*\(\s*OptionTiDBNonclusteredPK\s*\)'
_NONCLUSTERED_DDL = r'\[clustered_index\] NONCLUSTERED'

# (总表行号, 文件, 正则[, 出现次数])。正则对整份文件按 re.MULTILINE 搜索,\s+ 可以跨行。
REGISTRY: list[tuple] = [
    # 1.1 存档库数 K 与新号落库
    ('1.1', _PLACEMENT, r'return RegionStorageID\(region, uint32\(playerID%uint64\(shards\)\)\)'),
    ('1.1', 'go/login/internal/config/config.go', r'if c\.StorageShards == 0 \{'),
    ('1.1', _DEPLOY, r"\$ReleaseProfileName -eq 'prod' -and \$Backend -cne 'mysql' -and \$k -ne 64\)"),
    # 1.2 存档库编号与库名
    ('1.2', _PLACEMENT, r'FirstStorageID\s+uint32\s*=\s*1000000\b'),
    ('1.2', _PLACEMENT, r'RegionStorageStride\s+uint32\s*=\s*1000\b'),
    ('1.2', _PLACEMENT, r'MaxRegionCode\s+uint32\s*=\s*63\b'),
    ('1.2', _PLACEMENT, r'return FirstStorageID \+ region\*RegionStorageStride \+ shard, nil'),
    ('1.2', _PLACEMENT, r'fmt\.Sprintf\("player_store_%d_db", storageID\)'),
    ('1.2', _RELEASE_COMMON, r'\$first = 1000000 \+ \$Region \* 1000\b'),
    ('1.2', _RELEASE_COMMON, r"'player_store_\{0\}_db' -f \(\$first \+ \$_\)"),
    ('1.2', _SCHEMA, r'CHECK \(`home_zone` IS NULL OR `home_zone` BETWEEN 1 AND 999999\)'),
    # 1.3 目录片数与片号
    ('1.3', _DIRSHARD, r'const Slots = int\(placement\.RouteRowShards\)'),
    ('1.3', _DIRSHARD, r'func SlotOfPlayer\(id uint64, k int\) int \{ return int\(placement\.RouteRowShard\(id\)\) % k \}'),
    ('1.3', _DIRSHARD, r'return int\(crc32\.ChecksumIEEE\(\[\]byte\(key\)\)%uint32\(Slots\)\) % k'),
    ('1.3', _DIRSHARD, r'fmt\.Sprintf\("%s_%02d", base, slot\)'),
    ('1.3', _DIRSHARD, r'return base \+ "_ledger"'),
    ('1.3', 'go/data_service/internal/store/directory_shards.go',
     r"CREATE TABLE IF NOT EXISTS directory_shard \(id INT UNSIGNED NOT NULL COMMENT 'pb:1',logical_shards INT UNSIGNED NOT NULL"),
    ('1.3', _DEPLOY, r"\$ReleaseProfileName -eq 'prod' -and \$k -ne 64\)"),
    # 1.4 路由行分片
    ('1.4', _ROUTE, r'const RouteRowShards uint32 = 64\b'),
    ('1.4', _ROUTE, r'return uint32\(playerID % uint64\(RouteRowShards\)\)'),
    ('1.4', _SCHEMA, r'PRIMARY KEY \(`route_shard`, `player_id`\) /\*T!\[clustered_index\] CLUSTERED \*/'),
    ('1.4', _SCHEMA, r'CHECK \(`route_shard` = `player_id` % 64\)'),
    # 1.5 收件箱行分片
    ('1.5', _INBOXSHARD, r'const ShardCount = 64\b'),
    ('1.5', _INBOXSHARD, r'return uint32\(Mix64\(playerID\) % ShardCount\)'),
    ('1.5', _INBOXSHARD,
     r'x \^= x >> 30\s+x \*= 0xbf58476d1ce4e5b9\s+x \^= x >> 27\s+x \*= 0x94d049bb133111eb\s+x \^= x >> 31\s+return x'),
    # 1.6 审计发件箱片号
    ('1.6', 'go/db/internal/playerstore/audit_outbox.go', r'AuditOutboxShards = 16\b'),
    ('1.6', 'go/db/internal/playerstore/audit_outbox.go', r'return uint32\(inboxshard\.Mix64\(playerID\) % AuditOutboxShards\)'),
    # 1.7 流水与快照分桶
    ('1.7', 'go/data_service/internal/store/audit_shard.go', r'const AuditShardCount = 16\b'),
    ('1.7', 'go/data_service/internal/store/audit_shard.go', r'return uint32\(id % AuditShardCount\)'),
    # 1.8 写者闸门槽
    ('1.8', _WRITER, r'const WriterSlotCount = 64\b'),
    ('1.8', _WRITER, r'const WriterSlotPartitions = 64\b'),
    ('1.8', _CATALOG, r'CONSTRAINT chk_writer_slot_number CHECK\(slot<64\)'),
    ('1.8', _CATALOG, r'PARTITION BY HASH\(slot\) PARTITIONS 64 \*/'),
    ('1.8', _GATEWAY_SQL, r'CONSTRAINT chk_writer_slot_number CHECK\(slot<64\)'),
    ('1.8', _GATEWAY_SQL, r'PARTITION BY HASH\(slot\) PARTITIONS 64 \*/'),
    # 1.9 match 投榜来源片
    ('1.9', 'go/match/internal/authority/rating.go', r'const rankSourceShards = 64\b'),
    ('1.9', 'go/match/internal/authority/rating.go', r'return uint32\(battle % rankSourceShards\)'),
    ('1.9', 'go/rank/internal/data/shards.go', r'const maxSourceShards = 1024\b'),
    # 1.10 聊天世界频道段
    ('1.10', 'go/chat/internal/constants/constants.go', r'const WorldStreamShards = 8\b'),
    ('1.10', 'go/chat/internal/authority/store.go', r'fmt\.Sprintf\("world-v3:%d", shard\)'),
    ('1.10', 'go/chat/internal/authority/store.go', r'worldStreamKeys\[sender%constants\.WorldStreamShards\]'),
    # 2.1 计数器位布局
    ('2.1', _ISSUER, r'regionBits\s*=\s*6\b'),
    ('2.1', _ISSUER, r'timeBits\s*=\s*33\b'),
    ('2.1', _ISSUER, r'seqBits\s*=\s*24\b'),
    ('2.1', _ISSUER, r'regionShift\s*=\s*timeBits \+ seqBits\b'),
    ('2.1', _ISSUER, r'return i\.base \| uint64\(sec\)<<seqBits'),
    # 2.2 时间纪元
    ('2.2', _ISSUER, r'epochUnix\s*=\s*int64\(1767225600\)'),
    # 2.3 打散函数 MixID(Go 与 C++ 逐位相同)
    ('2.3', _MIX_GO, r'mixBits\s*=\s*63\b'),
    ('2.3', _MIX_GO, r'mixC1\s*=\s*uint64\(0xbf58476d1ce4e5b9\)'),
    ('2.3', _MIX_GO, r'mixC2\s*=\s*uint64\(0x94d049bb133111eb\)'),
    ('2.3', _MIX_GO,
     r'x &= mixMask\s+x \^= x >> 30\s+x = x \* mixC1 & mixMask\s+x \^= x >> 27\s+x = x \* mixC2 & mixMask\s+x \^= x >> 31\s+return x'),
    ('2.3', _MIX_CPP, r'kGuidMixMask = \(uint64_t\{1\} << 63\) - 1;'),
    ('2.3', _MIX_CPP, r'kGuidMixC1 = 0xbf58476d1ce4e5b9ULL;'),
    ('2.3', _MIX_CPP, r'kGuidMixC2 = 0x94d049bb133111ebULL;'),
    ('2.3', _MIX_CPP,
     r'x &= kGuidMixMask;\s+x \^= x >> 30;\s+x = \(x \* kGuidMixC1\) & kGuidMixMask;\s+x \^= x >> 27;\s+'
     r'x = \(x \* kGuidMixC2\) & kGuidMixMask;\s+x \^= x >> 31;\s+return x;'),
    ('2.3', 'cpp/tests/bag_test/bag_test.cpp', r'TEST\(GuidSegmentClientTest, MixGuidMatchesGoGolden\)'),
    # 2.4 发号地域码
    ('2.4', _ISSUER, r'MaxRegion\s*=\s*uint8\(1\)<<regionBits - 1'),
    ('2.4', _DEPLOY, r"Resolve-RegionCode -Requested \$IssuerOverride -ReleaseProfileName \$ReleaseProfileName -ParameterName '-IdIssuerRegion'"),
    # 2.5 发号记录
    ('2.5', 'go/data_service/internal/idissuer/etcd_store.go', r'const registryRoot = "/id_registry/v1/"'),
    # 3.1 账号键前缀
    ('3.1', _AUTH + 'idtoken_providers.go', r'prefix:\s+"apple_",'),
    ('3.1', _AUTH + 'idtoken_providers.go', r'prefix:\s+"google_",'),
    ('3.1', _AUTH + 'passport_provider.go', r'passportAccountPrefix\s*=\s*"passport_"'),
    ('3.1', _AUTH + 'providers.go', r'account := "wx_" \+ id\b'),
    ('3.1', _AUTH + 'providers.go', r'account := "qq_" \+ id\b'),
    ('3.1', _AUTH + 'minigame_providers.go', r'miniGameAccount\(WeChatMiniGameAuthType, "wx_",'),
    ('3.1', _AUTH + 'minigame_providers.go', r'miniGameAccount\(DouyinMiniGameAuthType, "dy_",'),
    # 3.2 缺 unionid 时不回落 openid:三个渠道配置的缺省都是「必须有 unionid」
    ('3.2', 'go/login/internal/config/config.go', r'RequireUnionId bool `json:"RequireUnionId,default=true"`', 3),
    # 3.3 登录方式名
    ('3.3', _AUTH + 'idtoken_providers.go', r'AppleAuthType\s*=\s*"apple"'),
    ('3.3', _AUTH + 'idtoken_providers.go', r'GoogleAuthType\s*=\s*"google"'),
    ('3.3', _AUTH + 'minigame_providers.go', r'WeChatMiniGameAuthType\s*=\s*"wechat_minigame"'),
    ('3.3', _AUTH + 'minigame_providers.go', r'DouyinMiniGameAuthType\s*=\s*"douyin_minigame"'),
    ('3.3', _AUTH + 'passport_provider.go', r'PassportAuthType\s*=\s*"passport"'),
    ('3.3', _AUTH_INIT, r'auth\.Register\("wechat",'),
    ('3.3', _AUTH_INIT, r'auth\.Register\("qq",'),
    ('3.3', _AUTH_INIT, r'auth\.Register\("satoken",'),
    ('3.3', _AUTH_INIT, r'auth\.Register\("access_token",'),
    # 3.4 名字归一化
    ('3.4', 'go/shared/playername/playername.go', r's := textnorm\.NFKC\.String\(raw\)\s+s = strings\.TrimSpace\(s\)'),
    ('3.4', 'go/shared/playername/playername.go', r'norm = strings\.ToLower\(s\)'),
    ('3.4', 'go/guild/internal/data/guild_repo.go', r'n := strings\.ToLower\(strings\.TrimSpace\(norm\.NFKC\.String\(display\)\)\)'),
    ('3.4', _SCHEMA, r'PRIMARY KEY \(`name_norm`\) /\*T!\[clustered_index\] CLUSTERED \*/'),
    ('3.4', _SCHEMA, r"COLLATE=utf8mb4_bin\" \+\s+\" COMMENT='player_name';\""),
    # 1.11 主键一律聚簇:手写建表语句不许再写 NONCLUSTERED(登记次数 0 = 一次都不许出现)。
    # proto 里的非聚簇选项由 check() 扫整棵 proto/(判定 6),不在这里逐个文件登记。
    ('1.11', 'go/shared/rolefence/rolefence.go', _NONCLUSTERED_DDL, 0),
    ('1.11', 'go/shared/ownerauthority/ownerauthority.go', _NONCLUSTERED_DDL, 0),
    ('1.11', 'go/data_service/internal/store/schema.go', _NONCLUSTERED_DDL, 0),
    ('1.11', 'go/data_service/internal/store/account_directory_store.go', _NONCLUSTERED_DDL, 0),
    ('1.11', 'go/data_service/internal/store/account_role_ref.go', _NONCLUSTERED_DDL, 0),
    ('1.11', 'go/data_service/internal/store/account_role_removal.go', _NONCLUSTERED_DDL, 0),
    ('1.11', 'go/data_service/internal/store/account_role_rename.go', _NONCLUSTERED_DDL, 0),
    ('1.11', 'go/data_service/internal/store/account_role_trade_store.go', _NONCLUSTERED_DDL, 0),
    ('1.11', 'go/schemamigrate/plan.go', r'Kind: FindingPrimaryKeyLayoutMismatch, Table: t\.name'),
    # 建表连接在会话上钉聚簇,不看集群的全局默认值:共享连接池一处,go/db 的迁移连接不经它、自己带一处
    ('1.11', 'go/shared/authoritysql/pool.go', r'"SET SESSION tidb_enable_clustered_index=ON",'),
    ('1.11', 'go/db/cmd/migrate/main.go', r'myCnf\.Params\["tidb_enable_clustered_index"\] = "ON"'),
    # owner 权威三张表由运维重放建表语句,不经上面两处连接:语句显式写聚簇,scene_manager 启动时核布局
    ('1.11', 'go/shared/ownerauthority/ownerauthority.go', r'PRIMARY KEY \([a-z_]+\) /\*T!\[clustered_index\] CLUSTERED \*/', 3),
    ('1.11', 'go/shared/ownerauthority/ownerauthority.go', r'authoritysql\.RequireClusteredPrimaryKeys\(ctx, db, schema, ownerTables\)'),
    # 每个逻辑库的迁移最后在 TiDB 上整库核一遍,有一张表不是聚簇迁移就失败:
    # 共享入口 EnsureCatalogSchema 一处;data_service 的目录库、流水库不走它,自己调两处(表齐全跳过时、新建完之后);
    # writer_authority prepare-schema 的业务表建在共享入口之后,建完再调一处
    ('1.11', 'go/shared/authoritysql/catalog.go', r'return RequireEveryTableClustered\(ctx, db, schema\)'),
    ('1.11', 'go/data_service/internal/store/schema.go', r'authoritysql\.RequireEveryTableClustered\(ctx, (?:t\.)?db, t\.schema\)', 2),
    ('1.11', 'go/data_service/cmd/writer_authority/main.go', r'return authoritysql\.RequireEveryTableClustered\(ctx, db, schema\)'),
    # 1.12 match 热表分区数:等于后台分工片数。分区声明、九张表的分区列、建表子句、漂移检查、迁移白名单各钉一处
    ('1.12', 'go/match/internal/authority/work_owner.go', r'^const WorkShards = 64\b'),
    ('1.12', 'go/match/internal/authority/table_placement.go', r'schemamigrate\.HashPartition\{Column: column, Count: WorkShards\}'),
    ('1.12', 'go/match/internal/authority/table_placement.go', r'^\t"(?:match|team)_[a-z_]+": +"(?:player|battle|owner|actor|team)_id",$', 9),
    ('1.12', 'go/schemamigrate/plan.go', r'PARTITION BY HASH\(%s\) PARTITIONS %d \*/'),
    ('1.12', 'go/schemamigrate/plan.go', r'Kind: FindingPartitionLayoutMismatch, Table: t\.name'),
    ('1.12', 'go/shared/authoritysql/statement.go', r'"T! PARTITION BY HASH\(`(?:PLAYER|BATTLE|OWNER|ACTOR|TEAM)_ID`\) PARTITIONS 64"', 5),
    # 1.13 邮件、帮会、交易库按玩家分区的六张表:分区数就是共享的分工片数。片数、三份分区清单、三处分区列、三处分区声明、
    # 三张资产指令表的主键(分区列必须在主键里,聚簇主键建表后改不了)、迁移白名单各钉一处
    ('1.13', 'go/shared/workshard/workshard.go', r'^const Shards = 64\b'),
    ('1.13', 'go/mail/internal/data/table_placement.go', r'^var hashPartitionedTables = \[\]string\{"mail_asset_op", "mail_state"\}$'),
    ('1.13', 'go/guild/internal/data/table_placement.go',
     r'^var hashPartitionedTables = \[\]string\{"guild_asset_op", "guild_client_request", "guild_daily_counter"\}$'),
    ('1.13', 'go/trade/internal/data/table_placement.go', r'^var hashPartitionedTables = \[\]string\{AssetOpTableName\}$'),
    ('1.13', 'go/mail/internal/data/table_placement.go', r'^const hashPartitionColumn = "player_id"$'),
    ('1.13', 'go/mail/internal/data/table_placement.go', r'schemamigrate\.HashPartition\{Column: hashPartitionColumn, Count: workshard\.Shards\}'),
    ('1.13', 'go/guild/internal/data/table_placement.go', r'^const hashPartitionColumn = "player_id"$'),
    ('1.13', 'go/guild/internal/data/table_placement.go', r'schemamigrate\.HashPartition\{Column: hashPartitionColumn, Count: workshard\.Shards\}'),
    ('1.13', 'go/trade/internal/data/table_placement.go', r'^const hashPartitionColumn = "player_id"$'),
    ('1.13', 'go/trade/internal/data/table_placement.go', r'schemamigrate\.HashPartition\{Column: hashPartitionColumn, Count: workshard\.Shards\}'),
    ('1.13', 'proto/mail/mail_table.proto', r'^  option \(OptionPrimaryKey\) = "op_id,player_id";$'),
    ('1.13', 'proto/guild/guild_db.proto', r'^  option\(OptionPrimaryKey\) = "op_id,player_id";$'),
    ('1.13', 'proto/trade/trade_table.proto', r'^  option\(OptionPrimaryKey\) = "op_id,player_id";$'),
    ('1.13', 'go/shared/authoritysql/statement.go', r'"T! PARTITION BY HASH\(`PLAYER_ID`\) PARTITIONS 64"'),
    # 1.13 补登(2026-12-21):好友申请表、交易合同表分不了区,把片号存成一列放在后台索引最前面。
    # 两处写片号的语句都用 workshard.ShardOf;片数改小,存量行里超出范围的片号没有副本认领
    ('1.13', 'go/friend/internal/data/friend_repo.go', r'workshard\.ShardOf\(fromPlayerID\)'),
    ('1.13', 'go/trade/internal/data/commerce_repo.go', r'workshard\.ShardOf\(v\.CommerceId\)'),
    # 2026-12-22 再补:帮会历练两张、追杀令、邮件(两处发件)、支付两张,同一个做法
    ('1.13', 'go/guild/internal/data/activity_repo.go', r'workshard\.ShardOf\(battle\.BattleID\)'),
    ('1.13', 'go/guild/internal/data/trial_launch_repo.go', r'workshard\.ShardOf\(requestID\)'),
    ('1.13', 'go/guild/internal/data/war_repo.go', r'workshard\.ShardOf\(rec\.BountyId\)'),
    ('1.13', 'go/mail/internal/data/repo.go', r'workshard\.ShardOf\(id\)'),
    ('1.13', 'go/mail/internal/data/campaign.go', r'workshard\.ShardOf\(id\)'),
    ('1.13', 'go/payment/internal/data/repo.go', r'workshard\.ShardOf\(rec\.(?:OrderLo|TxnLo)\)', 2),
    # 同日又补:历练大厅、帮战对局行、生死状入账闸门,给到期清理用
    ('1.13', 'go/guild/internal/data/trial_lobby_sql.go', r'workshard\.ShardOf\(id\)'),
    ('1.13', 'go/guild/internal/data/war_repo.go', r'workshard\.ShardOf\(rec\.BattleId\)'),
    ('1.13', 'go/guild/internal/data/jianghu_grudge_repo.go', r'workshard\.ShardOf\(ev\.GetBattleId\(\)\)'),
    # 4.x 每次部署必须照传的参数
    ('4.1', _DEPLOY, r'if \(\[int\]\$Requested -gt 63\) \{'),
    ('4.1', _DEPLOY, r"if \(\[int\]\$Requested -eq 0 -and \$ReleaseProfileName -ne 'dev'\) \{"),
    ('4.1', _RELEASE_COMMON, r'if \(\$Region -lt 0 -or \$Region -gt 63\) \{'),
    ('4.2', _DEPLOY, r'^function Resolve-IdIssuerRegion \{'),
    ('4.3', _DEPLOY, r'^function Resolve-DirectoryLogicalShards \{'),
    ('4.4', _DEPLOY, r'^function Resolve-PlayerStoreShards \{'),
    ('4.4', _DEPLOY, r'^function Assert-PlayerStoreAllowlist \{'),
    ('4.5', _DEPLOY, r'^function Resolve-IdRegistryEtcd \{'),
    ('4.6', _DEPLOY, r'^\$GlobalDbName = "mmorpg_global"'),
    ('4.7', 'go/data_service/internal/store/route_store.go', r'SELECT @@GLOBAL\.tidb_enable_check_constraint'),
    ('4.8', 'go/shared/authoritysql/collation.go', r'^func AssertColumnCollationSemantics\('),
]

ROW = re.compile(r'^\| \*\*(\d+\.\d+) ', re.MULTILINE)
REPO_PATH = re.compile(r'`((?:go|cpp|tools|deploy|proto|docs)/[^`\s]+)`')
GO_TEST_NAME = re.compile(r'`(Test[A-Z]\w*)`')
GO_TEST_FUNC = re.compile(r'^func (Test\w+)\(', re.MULTILINE)


def read(path: Path) -> str | None:
    try:
        return path.read_text(encoding='utf-8', errors='replace')
    except OSError:
        return None


def doc_rows(doc: str) -> dict[str, str]:
    """总表各行:行号 -> 那一整行文本。"""
    rows: dict[str, str] = {}
    for match in ROW.finditer(doc):
        end = doc.find('\n', match.start())
        rows[match.group(1)] = doc[match.start():end if end >= 0 else len(doc)]
    return rows


def go_test_names(root: Path) -> set[str]:
    names: set[str] = set()
    for path in (root / 'go').rglob('*_test.go'):
        names.update(GO_TEST_FUNC.findall(read(path) or ''))
    return names


def check(root: Path, registry: list[tuple], doc_rel: str = DOC) -> list[str]:
    """返回全部问题(英文,一条一行);空表 = 干净。"""
    doc = read(root / doc_rel)
    if doc is None:
        return [f'{doc_rel}: the table of launch-irreversible parameters is missing']
    problems: list[str] = []
    rows = doc_rows(doc)
    registered: set[str] = set()
    files: dict[str, str | None] = {}
    for row, rel, pattern, *rest in registry:
        want = rest[0] if rest else 1
        registered.add(row)
        if rel not in files:
            files[rel] = read(root / rel)
        text = files[rel]
        if text is None:
            problems.append(f'row {row}: {rel} is missing, expected /{pattern}/ there')
        else:
            found = len(re.findall(pattern, text, re.MULTILINE))
            if found != want:
                problems.append(f'row {row}: {rel} matches /{pattern}/ {found} time(s), expected {want}')
        if row in rows and rel not in rows[row]:
            problems.append(f'row {row}: {doc_rel} does not name {rel} in that row')
    # 判定 6:只钉改过的那几个 proto 时,新加的表声明非聚簇不会红,迁移时的漂移检查拿 proto 声明比真实布局也不报。
    reviewed = {rel for _row, rel, pattern, *_rest in registry if pattern == _NONCLUSTERED_OPTION}
    for path in sorted((root / 'proto').rglob('*.proto')):
        rel = path.relative_to(root).as_posix()
        if rel not in reviewed and re.search(_NONCLUSTERED_OPTION, read(path) or '', re.MULTILINE):
            problems.append(f'row 1.11: {rel} declares OptionTiDBNonclusteredPK, but every primary key is clustered; '
                            'a monotonic-key exception must be argued in docs/design/horizontal-scale-logical-db.md §8.6 '
                            'and pinned in REGISTRY')
    for row in sorted(registered - rows.keys()):
        problems.append(f'row {row}: registered in REGISTRY but {doc_rel} has no such row')
    for row in sorted(rows.keys() - registered):
        problems.append(f'row {row}: listed in {doc_rel} but REGISTRY pins nothing for it')
    for rel in sorted(set(REPO_PATH.findall(doc))):
        if not (root / rel.rstrip('/')).exists():
            problems.append(f'{doc_rel}: cites {rel}, which does not exist')
    cited_tests = set(GO_TEST_NAME.findall(doc))
    if cited_tests:
        for name in sorted(cited_tests - go_test_names(root)):
            problems.append(f'{doc_rel}: cites the Go test {name}, which no _test.go under go/ defines')
    return problems


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description='Static guard for launch-irreversible parameters.')
    parser.add_argument('--root', default=str(Path(__file__).resolve().parents[2]), help='repository root')
    root = Path(parser.parse_args(argv).root).resolve()
    if not (root / 'AGENTS.md').is_file():
        print(f'error: {root} does not look like the repository root (AGENTS.md not found)', file=sys.stderr)
        return 2
    problems = check(root, REGISTRY)
    for problem in problems:
        print(problem)
    if problems:
        print(f'launch-irreversible parameter check FAILED: {len(problems)} problem(s). These values are one-way doors '
              f'after launch, see {DOC}. Before launch, change the code, the table row, its golden test and REGISTRY '
              'in this script together. After launch, follow the change procedure in the table row or revert.')
        return 1
    print(f'launch-irreversible parameter check passed: {len(REGISTRY)} pins, {len(doc_rows(read(root / DOC) or ""))} table rows')
    return 0


if __name__ == '__main__':
    sys.exit(main())
