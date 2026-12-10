# 数据覆写审计 r2·换视角查找第 5 轮：给查找代理的简报（2026-12-04）

> 本文是第 5 轮四路查找代理共用的任务说明，等同于前几轮工作流脚本里的 `PRE`。
> 每个代理另有一段自己的视角，写在派发提示里，也抄在同目录 `README.md`。
> 去重清单在同目录 `dsweep-round5-args.json`（133 条）。跑第 6 轮时沿用本文，只改基线、去重清单与「不复审」一节。

## 1. 身份与只读约束（必须遵守）

你是只读审计员，参与 mmorpg 服务器仓库上线前第二轮「数据问题 / 覆盖回档」审计的第 5 轮换视角查找。用中文作答。

- 仓库：`F:\work\xuanming-ai-workspace\xuanming-server-mmo-cpp`〔2026-12-08 更正：即本仓 `luyuan-cpp/xuanming-server-mmo` 在本机的共用检出（AGENTS §9 按 GitHub 地址定位，不写死盘符）〕，`main` 分支，HEAD `067cc18fe`（2026-12-04）。
- 不创建、不修改、不删除任何文件，包括 `%TEMP%`、会话草稿目录、`/tmp`。**唯一的例外**：查完后用 Write 把结果写进本目录下自己那一路的结果文件 `<你的 key>.json`（只写这一个文件，写一次；见 §9）。除此之外不用 Edit、Write、NotebookEdit。
- 四路各在自己的窗口里跑，共用同一个检出。别的窗口的结果文件不读、不改；本目录的 `brief.md`、`dsweep-round5-args.json`、`README.md` 只读。
- 工作区与 HEAD 一致（只有三个子模块指针 `third_party/librdkafka`、`redis`、`sol2` 与本目录是在途的，都不看），直接用 Read、Grep、Glob 读工作区文件。要看历史时只用 `git log`、`git show <rev>:<path>`、`git diff` 直接输出到终端，不得用 `>`、`>>`、`Out-File`、`Set-Content`、`tee` 重定向成文件。
- 不跑任何构建、测试、静态检查、生成或导表（`go build` / `go test` / `go vet` / `msbuild` / `cmake` / `mvn` / `pytest` / `dev.bat` 一律不跑，AGENTS.md §10.1）。
- 不派子代理，不开工作流，不给其他会话或代理发消息，不联网。
- 不提交、不推送、不切分支、不碰子模块。

## 2. 项目状态

- 项目尚未上线（负责人 2026-10-18 确认），玩家数据可以清空，首次上线整批起步。只在混版、滚动升级、降级窗口出现的问题照报，但标明「仅混版窗口」，严重度降一级。
- 所有修复都未编译、未测试，没有运行证据。编译错误、测试会不会红不归本审计，除非它掩盖了一个数据问题。
- 设计稿可能落后于代码。两边不一致时以代码为准；只是文档或注释说法过时的，最高 low。

## 3. 机制现状

**已删除的旧机制，不要再报它们的问题**（文档或注释仍按旧机制描述的只算文档问题）：Redis 父快照存档与 `save_barrier`、go/db saveoutbox 与 Kafka DBTask 存盘和补投、barrierrestore 与 `save_barrier_restore`、data_service 路由自动对账 routereconcile 与 mapping Redis 就绪闸、login dataloader 预加载、Redis pending 战斗结算、copy / pin 改写式合服、`player_database_1`、match 的生死状退费邮件与退费标记表、scene 的悬赏求书揭榜（RPC 560~563 已是墓碑）。

**现行机制**（先读对应设计，再读代码；本节只是索引，细节以代码为准）：

1. **玩家存档只在 TiDB `player_store`**（主键 player_id + kind；kind=0 写权行带 owner_epoch / save_seq / schema_gen / holder_instance / released / claim_seq；数据行 kCharacter、kWallet、kBag、kGrowth、kProfile、kLocation）。
   - go/db：`go/db/internal/playerstore`（`decide.go` 判定表、`store.go` 的 Save / LoadAndClaim 事务、`server.go`、`placement.go`、`audit_outbox.go` 审计发件箱随存盘一笔带完）与 `go/db/player_store_wiring.go`。
   - C++：`cpp/libs/services/scene/player/system/player_store_client.{h,cpp}`、`player_store_projection.{h,cpp}`、`player_persist_marshal.h` 与 `player_lifecycle.cpp` 的存盘状态机。
   - data_service：`internal/store/player_store_access.go`、`player_store_dead_holder.go`、`account_role_dead_holder.go` 与 `cmd/admission_recover`；scene_manager 判死释放调 `ReleaseDeadPlayerStoreHolder`。
   - 设计：`docs/design/player-save-direct-commit.md`（§0、§1.1、§2～§5、§9）、`player-data-tidb-scaling-plan.md`、`horizontal-scale-logical-db.md`、`db-write-fencing-mysql.md`、`mixed-version-persist-field-protection.md`。
2. **交接资格 `player:{id}:handoff_fence`**（E|S|N|A|K|T 永久下限）与 owner_epoch 铸造：`go/shared/handofffence`、`go/shared/ownerepoch`；`go/scene_manager/internal/logic` 的 `owner_epoch.go`、`owner_replaced.go`、`enter_holder_release.go`、`unqualified_holder_revoke.go`、`reentry_barrier.go`；C++ `handoff_sql_barrier.h`、`handoff_mark_withdraw.h`、`release_fence.h`、`exit_release_mark.h`、`relocate_confirm.h`、`role_admission_system.cpp` 与 `player_lifecycle.cpp` 的交接段。设计 `cross-zone-scene-travel.md`（文末写入口对照节、§13.7、§13.10）、`location-release-binding.md` §17、`scene-owner-reentry-barrier.md`。
3. **登录与落点**：`go/login/internal/logic/clientplayerlogin/entergamelogic.go`、`go/login/internal/logic/pkg/loginqueue`、`go/scene_manager`（EnterScene、落点、`internal/svc/role_directory.go`）、`go/player_locator`、gate（`cpp/nodes/gate`）；设计 `login-queue-2026-05.md`、`player-storage-placement.md`、`scene-node-ownership-reconcile.md`、`scene-node-planned-drain.md`、`gate-drain-session-migration.md`。
4. **别名合服**（只写 `zone_merged_into`，不搬数据）：`tools/merge_zone/merge.go`、`route_store.go`；data_service `internal/store/route_store.go`、`directory_shards.go`；`go/shared/mergedzone`、`go/shared/placement/merged_zone.go`；`go/match/internal/authority/merged_zones.go`。设计 `player-route-mapping-durability-proposal.md`、`docs/ops/merge-zone-runbook.md`。
5. **玩家收件箱** `go/player_inbox`（`internal/inbox` 的 `store_enqueue` / `store_consume` / `decide` / `fence` / `reconcile` / `shard` / `role_authority` / `item_gain_blocks` / `loops`，`internal/shardowner`，`internal/logic/gm_sanction_logic.go`）与 C++ `player_inbox_system.cpp`；全球战斗结算只走 match SQL + player_inbox。设计 `player-inbox-service.md`、`docs/ops/player-inbox-runbook.md`。
6. **维护排空消费组** `kafkautil.BoundConsumerGroup`（`go/shared/kafkautil/group_lag.go`）及使用者：`go/guild/internal/kafka/trial_result_consumer.go`、`go/match/internal/kafka/result_consumer.go`、`go/data_service/internal/kafka/consumer.go`。设计 `kafka-bound-consumer-group.md`。
7. **发号器**（永久 ID：player_id、guild_id、物品 guid、流水号、battle_id 等）：`go/data_service/internal/idissuer`（`issuer.go`、`etcd_store.go`）、`internal/logic/id_segment_logic.go`、`go/shared/idsegment`、C++ `cpp/libs/modules/id_segment`；各 minter（`go/login/internal/svc/player_id_minter.go`、`go/guild/internal/svc/guild_id_minter.go`、`go/match/internal/svc/battle_id.go`、`go/trade/internal/svc/assetchannel.go`、`go/friend/internal/svc/request_id.go`）。两套独立 etcd 加全局号源登记处三份都写成功才发号（AGENTS.md §7 第 1 条）。设计 `player-data-tidb-scaling-plan.md` §6、`docs/ops/id-issuer-runbook.md`。
8. **写者名册**：`go/shared/authoritysql`（`writer.go`、`catalog.go`、`maintenance.go`）与 `go/data_service/cmd/writer_authority`。设计 `writer-roster-exhaustion-20261106.md`、`horizontal-scale-logical-db.md`。
9. **分片归属 shardowner**：`go/player_inbox/internal/shardowner/shardowner.go` 与 `internal/inbox/shard.go`；match 的 `WorkShardFilter`（`go/match/internal/authority`）；trade 合同推进按片分工。
10. **线性一致归属权威**（缺省不启用，`Mode=enforce` 启动即拒）：`go/scene_manager/internal/logic/owner_authority_bridge.go`，设计 `linearizable-owner-authority.md`。
11. **资产通道与人工终结**：`go/shared/assetop`（`decide.go`、`seq.go`、`reconcile.go`、`abandon.go`、`manual_evidence.go` 的 JudgeManual / RowQuiet、`receipt_identity.go`、`receipt_ack.go`）；C++ `asset_op_system.cpp`、`cpp/libs/modules/transaction_log`；guild `internal/data/asset_store.go` 与 `cmd/assetopfix`；trade `cmd/assetopfix`；GM 回收 `go/data_service/internal/logic/recall_plan.go`、`recall_logic.go`。设计 `exploit_loss_prevention_zh.md`「人工终结」、`data-consistency-guarantee-map-20261020.md`。
12. **交易托管合同** `go/trade/internal/commerce`（`engine.go`、`delivery_order.go`、`manual.go`、`manual_plan.go`、`rmb.go`、`rmb_mall.go`、`official_reversal.go`、`auction.go`、`market.go`、`mall.go`、`wanted_skill_book.go`、`seller_credit.go`、`role_authority.go`）；商城 `java/mall_game`（Java，属本仓）。设计 `jubaozhai-market.md`、`skill-book-wanted-order-trade-escrow.md`、`docs/ops/trade-commerce-quarantine-runbook.md`。
13. **邮件** `go/mail`（`internal/data/repo.go`、`claim.go`、`sweep.go`，判重收据 `mail_request_receipt`）与 C++ `player_mail_outbox.cpp`。设计 `mail-system.md`。
14. **帮会**：资金、贡献、历练、帮战追杀令与灵脉、待入账 `guild_war_credit_owed`（`go/guild/internal/{war,data,logic}`）。设计 `docs/planning/guild-play-v2-implementation-plan.md`、`docs/design/guild-phase2/05-economy.md`。
15. **对局结算**：锦标赛领奖与生死状（`go/match/internal/logic/tournamentlogic.go`、`jianghu_duel_logic.go`、`go/match/internal/authority`）；C++ `cpp/libs/services/scene/battle/system/player_battle.cpp`、`player_jianghu.cpp`。设计 `docs/planning/season-team-tournament-v1.md`、`battle-jianghu-grudge-duel-phase1-implementation-plan.md`、`docs/design/battle-item-reservation.md`、`turn-battle-gap-closure.md`。
16. **角色护栏**（冻结、删除、过户的 owner_revision）与账号注销清理：各服务的 `role_authority.go`、`role_fence_purge.go`、`role_fence_pending.go`。设计 `horizontal-scale-logical-db.md`、`account-deletion.md`。
17. **客户端请求幂等键**：`go/client_rpc_router` 与 scene 侧账本。设计 `client-request-idempotency.md`。

**第 4 轮（11-26）之后新落的代码**没有经过本审计，自由视角可以优先看：用 `git log --since=2026-11-26 --oneline` 和 `docs/PROGRESS.md` 的标题（`^## 2026-11-2[6-9]`、`^## 2026-11-30`、`^### 2026-12`）定位。例如：悬赏求书的 trade 求购单（kind 7）、名匠代打热榜与口碑台账、激励视频发绑定银两（`docs/design/rewarded-ad-system.md`）、局外人观战交流、C++ 指标导出、Actor 隔离改造、宠物与外观配表清理。第 4 轮 17 条发现几乎都在 11-20 以后新加的玩法代码里。

## 4. 本轮不复审修复本身

下面这些都已落码、待 Gemini 验证，修复本身留给代码冻结后的增量审计。若发现它们与别的模块交互出新问题，或修复引入了新的数据问题，照常报，`related` 写编号。

- r2 文档 `docs/design/data-overwrite-rollback-audit-r2-20261019.md` §5.0 标「已修」的全部条目，含第 4 轮各行：r2-gw#1～#8、r2-tn#1～#3、r2-jh#1～#3、r2-craft#1～#4、r2-mall#1、r2-ops#1～#2、r2-oa#1。
- §6「2026-11-06 收口」的 A～N、TL 各批，11-12 的批 S、T、U，11-19 / 11-20 的评审修正与 11-26 的评审建议项收口。
- 11-27、11-30 处理掉的顺带发现：
  - 删角收尾清帮战三表（`guild_war_player_state`、`guild_war_garrison`、`guild_war_credit_owed`）并在解散时释放灵脉；
  - 账号注销清天墉生死状恩怨数据（match 本人的恩怨录、交手摘要、冷却整删，别人恩怨录里的镜像行只清名字）；
  - `CheckJianghuDuelEligibility` 判旧局待退银两未结清；
  - 锦标赛领奖遇邮箱满透传满箱提示；
  - 角色过户不再清普通战书待退银两；
  - 待退银两按「COMPLETE 已应用」清掉不退时计数并告警；
  - guild 人工终结的条件写补比 `attempts`；
  - 待入账积压 gauge 与告警、`jianghu_duel_fee_overdue` 值班查询；
  - `guild.proto` EXPIRED 注释与客户端状态 6 文案。

## 5. 已知问题不要重报

- 开工前先读同目录 `dsweep-round5-args.json` 的 `seenTitles`（133 条）和 r2 文档 §5.0（最终状态表）。
- 前几轮的排除项：r2 文档 §3.9～§3.12 与 §4；第 4 轮三份查找原文 `docs/handoff/data-overwrite-audit-r2-round4-20261126/*.json` 的 `excluded`。
- 不必通读大文档，报之前按关键词 grep 确认没登记过：`docs/design/data-overwrite-rollback-audit-20261018.md`、`data-overwrite-rollback-audit-r2-20261019.md`、`data-consistency-guarantee-map-20261020.md`，以及所属功能设计稿里的「剩余与取舍」「代价与边界」「残余」各节。
- 已登记条目不重报。发现已登记条目的修复本身有缺陷，或是已登记条目的新变种，要报，并在 `related` 里写关联编号。

## 6. 已定案的行为，别当缺陷报

出处在各设计稿；与设计稿不符时以设计稿为准。

- 排空框架遇到位点越过保留范围就 HOLD，不跳过。
- 混版设计 §8.2 的世代预检不做。
- FIGHTING 冻结续冻上限是到期 + 15 分钟。
- match 不可用时，ABORT 最晚约在截止 + 14.2 分钟。
- go/db 运行期冷却与 storeerr 已删，别接回。
- 「单边失联丢 5 秒」已定案（身份不确认期间每 5 秒补存）。
- 发号器：声明指针不严格化，丢码时 rebind 不放行，本地超上界就拒绝。
- 角色换主人：修订号未知不作废，不按修订号分目录。
- 换场景节点时的单向消息顺序与旧场景消息闸。
- 连接与重连时不做业务逻辑：连接层只做身份握手与 Ready；实例消失看 etcd 摘除；丢消息由业务有主协议兜底，不靠重连补发。
- 玩家存档只存 TiDB，不进 Redis；Redis 只作协调用途。
- C++ 节点除主线程外，只保留 Kafka、日志、Agones 线程。
- 客户端请求幂等账本一律不许整体清空。
- 玩家存档里的集合有上界：旧周期数据清掉，完成状态用位图；上线前清档，不读旧格式。
- go-zero 熔断按方法计失败、不分分片（新的 data_service 调用方过 `dsclient.Conf`）。
- 写者名册缩容收尾：先读目录、后看 Pod。
- 战斗结束直连：时限判平仍走补签是有意留的。
- 第 4 轮各批写明的取舍：
  - 帮战到期退款最晚到期后约 16 分钟才发；灵脉主人帮的成员主动点外帮，打赢打输都不动旗势；冻结中的玩家每轮多一次 `GetRoleFenceState`；追杀令终态行保留期是常量 30 天；过户完成后冻结期间记下的待入账照常补给这名角色。
  - 锦标赛：`mail-producer-match` 由运维预置；启动校验只看启动那一刻的锦标赛开关，运行期靠领取时 fail-closed 兜底；退费标记表在旧库里留成孤表。
  - 生死状：旧局取消丢失时要等旧局复核退款才能再开普通生死状；合并复核今天不会真的合并；拒绝码用 `kFeatureUnavailable`。
  - 帮会恩怨墙按两帮共有的对局历史保留，账号注销不清。

## 7. 要找的问题

- 数据问题：丢失、重复（资产复制）、部分提交、ID 冲突、跨存储不一致。
- 覆盖回档：旧数据盖新数据、双写者、乱序或重试旧载荷、加载旧快照后再存盘。

**严重度**：high = 默认配置下可达的资产复制，或回档 / 丢失资产；medium = 默认可达的丢进度，或需特定故障才可达的资产问题，或门控功能里的严重问题；low = 其余。运维工具需要人为误用才触发的，最高 low，除非缺省参数就会出错。

## 8. 方法

- 每条先自己尝试推翻（读调用方、配置缺省值、上游守卫、Lua 原子性、SQL 事务与行锁、重投与幂等键）再报。推翻成功的不进 `findings`，只在 `excluded` 里各写一行。
- 没有新问题就返回空的 `findings`，并在 `excluded` 里写查过并排除了什么。不要为了凑数而报，也不要把同一个问题拆成几条。
- `locations` 写真实的 `文件:行`（当前工作区）。`trigger` 一步一步写谁先谁后。`reachability` 写默认配置能否触发、受哪个开关门控（配置键、缺省值与出处 `文件:行`）。`registered` 写设计文档里是否已登记为已知残余（`文档:行` 或「未登记」）。`refute_attempt` 写你尝试推翻它为什么没成功。只写结论和证据，不贴大段代码。`unread` 列出没读完的部分。

## 9. 输出格式

把下面这个 JSON 对象写进本目录的 `<你的 key>.json`（UTF-8，不带 BOM，文件里只有这一个对象）。写完后最后一条消息用几句话报告：结果文件路径、几条发现以及每条的级别与标题、没读完的部分。不改代码，不改别的文档（r2 审计文档、交接单、PROGRESS 都由主会话汇总后写），不自己动手修，也不做对抗复核（写的人与复核的人分开）。

```json
{
  "findings": [
    {
      "title": "一句话写清问题",
      "severity": "high | medium | low",
      "kind": "修复缺陷 | 新问题 | 已登记变种",
      "related": "关联编号，没有就留空串",
      "locations": ["文件:行"],
      "trigger": "一步一步的触发时序",
      "reachability": "默认配置能否触发、受哪个开关门控",
      "registered": "文档:行 或 未登记",
      "fix": "修复方向",
      "confidence": "确定 | 很可能 | 存疑",
      "refute_attempt": "尝试推翻它为什么没成功"
    }
  ],
  "excluded": ["查过并排除的每项一行"],
  "unread": ["没读完的部分"],
  "coverage": "实际读了哪些链路、挑了哪几个接缝"
}
```
