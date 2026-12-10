# 玩家数据瘦身第一批：交接单（2026-12-09）

> 设计与理由：[player-data-capacity-and-slimming-audit.md](../design/player-data-capacity-and-slimming-audit.md) §7–§9。
> 负责人口径：个人游戏、未上线、玩家数据可全清；全部在 main 上改、不开分支、不提交；按最标准的做法定，不等压测；Java 只登记待做。
> Claude 已改完第一批代码与文档，**没有编译、没有跑测**。下面 §1–§3 是 Gemini 的活，§4 是剩余的代码项（Claude 容量不够时交给 Gemini 接着做）。

## 1. 生成与编译

1. `dev_tools.ps1 -Command proto-gen-run`。本批改过的 proto：
   - `proto/common/database/bag_quest_mail_data.proto`：`ItemEntry` 只留 4 / 5 / 15，其余 `reserved`（B2）。
   - `proto/match/match_authority.proto`：只改了 `MatchBattleSettlementSourceRecord` 的注释。
   - 生成器会重出 `proto/persist_schema_gen.txt`（`tools/proto_generator/protogen/internal/persistschema`），不手改。
   - 这两个都是服务端存储 proto，客户端不需要同步。
2. 编译 scene（C++）与受影响的 Go 服务：`shared`、`player_inbox`、`mail`、`match`、`data_service`、`friend`、`trade`、`guild`。

## 2. 要跑的测试

C++：
- `cpp/tests/bag_test/`：`bag_instance_data_test.cpp`、`bag_java_parity_test.cpp`、`player_feature_persistence_test.cpp`、`player_equip_attribute_test.cpp`、`player_mission_system_test.cpp`。
- `cpp/tests/currency_test/`：`asset_op_ledger_test.cpp`、`asset_op_system_test.cpp`。
- `cpp/tests/cross_zone_test/cross_zone_test.cpp`（含 `ExitPersistCause.*`）。

Go 单测：
- `go/shared/assetop/...`
- `go/player_inbox/...`
- `go/mail/internal/...`
- `go/match/internal/...`
- `go/data_service/internal/config/...`
- `go/friend/...`

Go 真库用例：
- `go/player_inbox/internal/inbox/payload_clear_integration_test.go`（`-tags integration`）。
- `go/mail/internal/data/sweep_test.go` 的 TiDB 用例，门控 `MAIL_RANK_TEST_TIDB`。
- `go/match/internal/authority/completion_test.go` 的 `TestTerminalTiDB*`，含新加的 `TestTerminalTiDBPublishedCompletionPayloadClearedAfterRetention`。
- 两个全链路用例：`go/mail/internal/data/asset_arrival_fullstack_integration_test.go`、`go/trade/internal/commerce/asset_arrival_fullstack_integration_test.go`。

PowerShell 契约：
- `tools/scripts/tests/loop_liveness_alerts_contract.tests.ps1`：新加了 `purge="completion_payload"`。

失败保留首错日志，回报给 Claude 修。

## 3. 全量清档（上线前一次性，B1 / B2 让旧存档 fail-closed）

按 [stress-testing.md](../rules/stress-testing.md) 的清场流程清：
- MySQL 全部逻辑库，包括 Go 各服务的 seq 表；
- Redis；
- Kafka；
- etcd，但保留 `/id_issuer/` 与 `/id_registry/` 两组键。

只在本地 / 测试环境做，不碰生产集群。

## 4. 剩余代码项（照审计文档 §7.7 的范式做）

通用要求：
- 先把每张表的**全部读者**找全（`grep` 表名与列名），确认清掉的行 / 列没有人再读。
- 有长期读者的行要排除，判定函数与读者共用一份。
- 片条件按实体 id 取模、放在 `LIMIT` 之前、尽量落在索引列上。
- 每条写带原条件复核；翻页用游标。
- 失败口径按所在服务既有约定。
- 每项配纯 SQL 形状单测加一个真库用例，并在对应设计文档写明保留期与理由。

| 表 | 已知约束（Claude 核过的部分） | 建议 |
|---|---|---|
| `match_formation` | 试炼约战帖签发读 `create_request`（`trial_challenge_card.go`），可签发的局要留（判定用 `trialCardEligibleFor`，它的数据在 `match_battle_completion.raw_payload`，这类局的原件已保留）；恢复类流程（`ready_recovery.go`、`manual_abort.go`、`terminal_abort.go`、`instance_gone.go`、`occupancy.go`、`rejected_original_abort.go`、`role_fence_pending.go`）都按 `battle_id` 读它 | 只清终态（4 完成 / 5 作废）且终局满 30 天的；先列清每个读者在终态之后还读不读 |
| `match_join_intent` / `match_direct_intent` / `match_challenge_invitation` / `match_jianghu_duel_invitation` | 是客户端请求与邀约的幂等收据；`join_intent` 现在只在删角时清 | 终态满 30 天删；保留期必须长于客户端重试与 Kafka 重放窗口（Kafka `RetentionMs` 30 天） |
| `team_action_receipt` / `team_launch` / `team_launch_role` | 同上；`team_action_receipt` 只在删角时清 | 同上 |
| `match_ranked_battle` / `match_rating_applied` / `match_grudge_applied` | 按 `battle_id` 去重，防同一局重复计分；`ranked_battle` 带玩家可见的 `summary` | 去重标记保留期长于 match-results 的 Kafka 重放窗口（建议 90 天）；排位对局历史按赛季保留（近 1–2 季），跟策划确认可见范围 |
| `trade_commerce` | 8 条索引，终态行只增 | 终态满 90 天删或归档；先查玩家可见的交易记录与 GM 查询用不用它 |
| `mail_request_receipt` | 生产方 `(sender_kind, request_id)` 的幂等收据；[mail-system.md](../design/mail-system.md) §2.4 靠它在邮件被清理后重寄仍回原 `mail_id` | 只有列清每个生产方的最长重试窗口之后才能定保留期；定不下来就不删，收据行本身很小 |
| `guild_trial_*` / `guild_war_battle` | 无清理 | 同上范式，先列读者 |
| `transaction_log` | 保留 180 天不变（审计文档 §7.4） | 只复核索引：每条索引都有查询在用，没用的删 |

P1（审计文档 §5.2），涉及 C++ / proto / 配表，清档后无兼容包袱：
- `match_battle_report` 100 → 20 局且满 30 天：被约战帖引用的（`ref_count > 0`）不删。
- `PlayerActivityLedger` 4096 → 256。
- `item_holds` 上限。
- 临时背包 200 → 40–50 格。
- `spirit_shop` 过期。
- `TravelPass` / `Craft` / `Pet` 字段瘦身与位图化：`PetInstance` 冗余字段；无上限数组加上限。

改客户端可见 proto 或配表时，按 `AGENTS.md §4` 同步客户端。

## 5. Java 版

不写代码，已在 Java 仓 `PARITY.md` 登记「2026-12-09 玩家数据瘦身第一批（Java 待做）」。
