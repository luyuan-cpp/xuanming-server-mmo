# 排行榜(leaderboard / rank)v1 设计

> **2026-11-05 评分与评分榜按模式分开(R5,未编译)**:评分按 `(player_id, mode)` 存,每个计分模式一张榜:`board_type` 1 = 1V1(沿用原来那张榜的键)、2 = 5V5、3 = PVP_TEAM,其余键固定为 GLOBAL、period `all`、第 1 代;投榜来源与 outbox 按 `(epoch, mode, shard)` 分,封榜按模式停写。计分局回合打满按平局不再读 `RatingDrawRoundCap*`(已删),先看个人原件里 0 队是否全灭。rank 服务没有改动。下文「一个全服榜、不分模式」「按模式分榜拆不出两份分」与 `RatingDrawRoundCapFor` 的描述只作历史保留,现行口径见 [global-match-hierarchical-pools.md](global-match-hierarchical-pools.md) §8。

> **2026-11-12 `board_type` 取值登记进 proto(未生成、未编译)**:`rank.proto` 新增枚举 `RankBoardType`(1 = MATCH_1V1、2 = MATCH_5V5、3 = MATCH_PVP_TEAM),match 与客户端都用生成常量,不再各写数字;`RankBoardKey.board_type` 仍是 uint32,rank 服务是通用榜,不按枚举校验。新增一种榜先在枚举里登记一个值,已上线的值不改不复用。客户端论剑榜按模式分三个页签、默认看 PVP_TEAM 榜,见 [global-match-hierarchical-pools.md](global-match-hierarchical-pools.md) §9。

> **2026-10-30**:`match-rating-snapshot` topic、`PlayerRatingSnapshotEvent`、`RatingSnapshot*` 配置、`-MatchRatingSnapshotPublish` 都已删除。评分只在全球权威库(`match_rating`、`match_rating_applied`),写榜走 `match_rank_source` 和 `go/match/internal/authority/rank_publisher.go`。下文 §2.4、§5.4 等关于这个 topic 的内容只作历史保留。

> **2026-10-19 主干合并口径**：现役为 SQL 权威的通用榜代次、封榜、快照及邮件奖励链，配置入口为 `go/rank/etc/rank.yaml`（DSNEnv、RequireTiDB、MaxOpenConns、MailRpc、Producers）。R2/R2b 的 Redis/Kafka 消费榜、redis-rank 和消费类告警保留为历史设计，不能与现役同时作为写者启用。全局服务登记、端口、冗余部署和失败可观测性继续保留。

> **2026-10-31 移除成员是这一代内的终局**:`RemoveRankEntry` 删 `rank_score` 的行,同一事务写一条墓碑 `rank_removed_entry`。`Submit` 整代读一次墓碑,跳过被移除的实体,这一批照样推进游标。原来只删行会把 `score_version` 一起丢掉,其他片迟到的旧批次能把人带回榜上。换代之后不受影响。

> **2026-10-21 SQL 可观测性接缝**：`rank_write_total{operation,outcome}` 在 Open/Submit/Freeze/Remove/Delete 外层返回后记录确认提交、原回执重放、业务拒绝与错误；事务内尝试与回滚不计成功，提交未知只计 error。奖励工作器的 `rank_reward_dispatch_total{outcome}` 仅在邮件 ID 和奖励终态 SQL 提交都确认时记 delivered；未知结果保留原奖励恢复。`rank_reward_scan_total{outcome}` 与 `rank_reward_due_delay_seconds` 沿现有 `(status,next_attempt_ms)` 索引的有界 DueRewards 查询读取首行，不增全表计数；首次成功查询前无延迟样本，失败保旧，真实空结果才清零。延迟覆盖已到期且未持租约的奖励，活租约到期后恢复可见。`deploy/k8s/rank-alerts.yaml` 已按此现役语义替换历史 Redis 消费/榜大小告警；仍实际发出的 match 快照发布指标保留独立告警。标签仅封闭 operation/outcome，不含玩家、榜或请求 ID。源码与回归已准备，实际编译、真库及告警合同验证由本轮主控执行。

> **2026-11-05 奖励邮件过期写定与放弃终态(未编译)**:过期时刻在封榜事务里写进 `rank_mail_reward.expire_ms` = 封榜 + min(30 天, `MailMaxPersonalMailTtlDays`),不再由工作器按 `created_ms + 30 天` 现算;新增状态 3 = 放弃(终态)、`rank_reward_dispatch_total{outcome="abandoned"}` 与 `RankRewardAbandoned` 告警;明确拒收按 1 分钟起、1 小时封顶退避,到过期(或只在时钟、数据异常时才可能先到的第 50000 次)转放弃,结果未知不转终态。规则、发布检查与人工重投语句见下文「2026-11-05 奖励邮件过期写定、放弃终态与人工重投」小节(在「2026-10-17 来源至奖励邮件的整链验收」之后)。


> **本文只是设计,未落码、未编译。** 本文不改任何 proto / yaml / 配表 / 代码;文中出现的文件改动全部是"将来那一批要改什么"的清单。
> 日期:2026-09-20(同日经三视角评审回修一轮,见 §10)。前情:`docs/handoff/friend-handoff-20260920.md`（已清理，见 `ccf2840b2`） §4.2(leaderboard 一节)、§4.4(A 仓服务对照表中 `runtime/leaderboard` 一行)。
> 约束来源:[`microservice-zone-contract-20260914.md`](microservice-zone-contract-20260914.md)(下称"契约")§3 / §4 / §6 / §7 / §8;[`xuanming-port-decisions-20260910.md`](xuanming-port-decisions-20260910.md) D-9 / D-11 / D-12 / D-13 / D-14;仓根 `AGENTS.md` §4 / §7 / §11。
> **读者**:零上下文的接手人。**先读 §2**,它是全文唯一的硬阻塞;§2 与 §9.1 没拍板,后面各节都不能开工。§9.1 的七项已于 2026-09-20 全部由用户拍板(结果见 §9.1 与 §6),正文里原"待拍板"标记已改为"已拍板"。

---

## 目录

1. 背景与范围
2. ⚠ 硬阻塞:写分来源这条东西向边不存在
3. 数据模型与键设计(含 §3.7 告警)
4. 协议与客户端读
5. 部署与登记清单
6. 决策记录 L-1…L-21
7. 分批建议(R0 / R1p / R1 / R2a-读 / R2a-写 / R2b / R3)
8. 验证清单
9. 未核实项 / 拍板记录
10. 评审记录
11. 2026-10-15 三仓调用链核对与既有帮会榜读取快照
12. 落码记录(R1p / R1 / R2a,2026-10-16)

命名约定:**"leaderboard"是功能名,"rank"是工程名**。进程、目录、proto 包、端口登记一律用 `rank`(理由见 L-3:节点枚举已经叫 `RankNodeService = 13`,生成器靠目录名推节点类型)。

---

## 1. 背景与范围

### 1.1 为什么要做

- A 仓的 `runtime/leaderboard` 在 B 仓没有对应物(`friend-handoff §4.4` 表中标"缺 / 待做")。B 仓现有的唯一的榜是**公会榜**,在 `go/guild/internal/data/guild_repo.go`,只服务 GUILD 这一个维度。
- 玩家侧天然存在一个可排的量:match 的 Elo 评分(`go/match/internal/logic/rating.go`,Redis hash `match:rating:{player_id}`)。它今天只在 match 内部用于匹配,**没有任何对外视图**,玩家看不到自己排第几。
- 基础设施已经半就绪:`proto/common/base/node.proto` 的 `RankNodeService = 13` 已存在;`proto/db/proto_option.proto` 的 `NODE_RANK = 18` 已存在;`data/tip/Tip.xlsx` 已给 `rank_error 21000` 留了预留注释。缺的是服务本体、协议、写分来源。

### 1.2 v1 做什么

| 项 | 内容 |
|---|---|
| 榜 | **一个**全服榜:match 评分榜(`RANK_BOARD_MATCH_RATING`)。不分模式、不分 zone |
| 存储 | Redis ZSET(派生视图,权威在 match),见 §3 |
| 写 | 消费 match **新增**的评分快照事件(§2 推荐方案 a),只有这一个写入口 |
| 读 | 客户端一个 RPC:拉一页 + 顺带"我的名次"(§4) |
| 进程 | 新建全局 Go 服务 `go/rank`,无状态,端口 `51100` / 指标 `:9250`(§5) |

### 1.3 v1 不做什么(以及解禁条件)

| 不做项 | 理由 | 解禁条件 |
|---|---|---|
| **发奖 / 赛季结算(A 仓 `SettleBoard`)** | 发奖要走资产通道的 `ASSET_OP_STREAM_SYSTEM_CREDIT` 流(`proto/common/asset/asset_op.proto:33`,注释"预留:邮件/GM 发物")。`cpp/tests/currency_test/asset_op_auth_test.cpp:362` 明写"SYSTEM_CREDIT 在 v1 没有合法调用方,任何签名都过不去";`docs/design/guild-phase2/04-asset-channel.md` I6 把这条流独占给"将来的邮件/GM 发物服务"。rank 自己去发物会成为这条流的第二个 seq 分配者,违反 I6 | SYSTEM_CREDIT 白名单开放(mail 服务落地后),且 rank 发奖改为"结算出名单 → 交给 mail 发"而不是自己发物 |
| **赛季 / 快照 / 历史榜** | 需要永久快照 id(要开号段 biz_tag)和持久化(要开库,触发 D-14 全套),v1 没有需求方 | 产品给出赛季规则;届时同批开 `mmorpg_rank` 库与 biz_tag |
| **按模式分榜(1V1 / 5V5 各一榜)** | match 的评分**不分模式**:`keys.go` 的 `matchRatingKey` 只有 `playerId` 一个参数,1V1 与 5V5 共用一个 rating。rank 侧无论怎么做都拆不出两份分 | match 先把评分按 mode 拆开(match 的领域变更,不是 rank 的) |
| **按 zone 分区榜** | match 入账路径上拿不到 zone(`BattleResultEvent` 无 zone 字段;匹配池全局,D1);归属 zone 要额外查 data_service 的 `BatchGetPlayerHomeZone`,且合服时 `RemapHomeZoneForMerge` 会改写归属,事件里写死的 zone 会过期(详见 §3.4) | 产品确认"本区榜"需求,并拍板合服时分区榜的迁移口径 |
| **GUILD 维度** | 公会榜已经在 `go/guild` 里完整实现了两层榜 + MySQL 权威 + 启动重建,搬过来只增加风险,且 GUILD 分值写入今天没有调用方(见 §3.1) | 不计划解禁。rank 的榜类型枚举**不预留** GUILD 值(L-15) |
| **等级 / 战力榜** | 写分方是 C++ scene,要么走 Kafka 要么直连 gRPC(契约 §8 的六处改动),v1 不背这个成本 | 有需求时另立一批,写分通道按 §2 的同一套判据选 |
| **全量对账 / 重建** | match 的 `match:rating:*` 放在可集群的 MatchRedis,没有索引集,只能逐分片 SCAN;而跨服务读对方存储违反 D-14 第 6 条。正确做法是 match 提供导出 gRPC,这是对 match 的第二处侵入 | 线上观测到榜漏人比例超出容忍(看 §3.6 的指标),或需要"冷启动一次到位"。7 天内的恢复已有零成本路径(§3.5 offset 重放) |
| **S2C 推送("你的名次变了")** | 契约 §5:推送 at-most-once,必须有全量拉取兜底;榜是拉模型天然满足,推送没有收益 | 不计划 |
| **客户端 UI** | 修改客户端仓(`../mmorpg-client/`)**没有授权**(`friend-handoff §4.3` 只授权只读),本文只给客户端规格(§4.6) | 用户授权客户端改仓 |

---

## 2. ⚠ 硬阻塞:写分来源这条东西向边不存在

### 2.1 事实

- 早期说法"leaderboard 消费 match 的 `PlayerRatingChangedEvent`"**是错的**:`RatingChanged|rating_changed|rating-changed` 在 `go/`、`proto/`、`cpp/` 全部零命中,只出现在 `friend-handoff-20260920.md` 的两行。`proto/contracts/kafka/` 下没有任何评分相关 message。**match 不对外发布任何评分变更。**
- match 的评分链(`go/match/internal/logic/rating.go`):
  - 输入:topic `match-results`(全局、无 zone 段、key=battle_id、payload 直接是 `BattleResultEvent` 不套信封),消费组 `match-rating`(`go/match/etc/match_service.yaml` 的 `ResultConsumerGroup`),3 分区,保留 7 天。
  - `ApplyBattleResult(svcCtx, *kafkapb.BattleResultEvent) (outcome string, err error)`,outcome ∈ applied / duplicate / ignored / partial / error;`match_service.go` 注入的回调**丢弃 outcome**,只返回 err。
  - 只有 1V1 / 5V5、outcome 为胜/负/平、恰好两支非空队伍才计分(`isRatedMode`、`splitResultTeams`);回合打满(`total_rounds >= RatingDrawRoundCapFor(battle_config_id)`,yaml `RatingDrawRoundCap: 300`)按平局。
  - Δ 是**队伍级**:`deltaA = 32 × (scoreA − eloExpected(avgA, avgB))`,`deltaB = −deltaA`;赛前分由 `loadRatings` 读取,读失败按 1500。`now := nowMs()` 在每次 `ApplyBattleResult` 调用时重新取(续写时比真实写分时间晚)。
  - 逐人写:Lua `ratingApplyScript`,KEYS=[`match:rating:{pid}`]:
    - `recent_battles`(窗口 8)已含本局 → 返回 `{0, HGET rating, HGET games or 0}`。**这里的 games 是 HGET 的 bulk string**,Go 侧拿到的是 `string`("5");不存在时是整数 0。
    - 否则 `rating = max(0, 当前 + Δ)` 按 `%.2f` 存、**无条件** `HSET updated_at_ms = ARGV[2]`(分数没变也写)、`HINCRBY games 1`、返回 `{1, 新rating, 新games}`,**这里的 games 是 HINCRBY 的整数**(Go 侧 `int64`)。
    - 两条分支都**不返回** `updated_at_ms`。**Go 侧 `applyRatingDelta` 只取 `arr[0].(int64)` 与 `arr[1].(string)`,丢掉了 games**。
  - 两层幂等:对局级 SETNX `match:rating:applied:{battle_id}` = `applying|Δ_A`(TTL 7 天),续写时用标记里的 Δ 不重算;玩家级靠 `recent_battles`。写到一半失败不回滚。
  - 消费者重试 3 次(间隔 1s)后**跳过并提交 offset**(注释"评分是软数据")—— partial 的对局剩余玩家永远补不上。
  - `match:rating:{pid}` **会丢**:`match_service.yaml` 注释写明 MatchRedis 回落共享库且库配 `allkeys-lfu` 时"评分可能被淘汰回落 1500"(`deploy/docker-compose.yml` 的共享 Redis 就是 `--maxmemory-policy allkeys-lfu`);`AGENTS.md §6.2` 要求每次登录压测前清空全部 Redis。键一丢,`games` 从 1 重新计数 —— **games 只在键存活期间单调**(§2.4 的 `rating_gen` 就是为此而加)。
- 包依赖:`svc` import `match/internal/kafka`;`kafka` 只 import `match/internal/metrics`;`logic` import `svc`。**`kafka` 包不能 import `svc` / `logic`(`svc → kafka → logic → svc` 成环)**,反过来 `logic` import `kafka` 不成环(`result_consumer.go` 注释)。
- 可测试性接缝的仓内先例:`go/match/internal/team/notify.go` 的包级变量 `sceneRefreshFn = writeSceneCommand`(测试在 `team/service_test.go` 里替换);`rating.go` 的 `ratingAfterLoadHook`(`rating_review_fix_test.go` 替换并 `t.Cleanup` 还原)。`svcCtx.Kafka` 是具体类型 `*kafka.Writer`(同步、`MaxAttempts=1`、RequireOne),不可在测试里拦截。
- 东西向合法通道只有两条(契约 §8):**Kafka(带幂等键)** 或 **直连 gRPC(专用 READY 选择器)**;路由服不是东西向通道(`go/client_rpc_router/internal/logic/forwardlogic.go` 缺会话元数据直接回 `Unauthenticated`)。

### 2.2 两个候选

- **(a) match 新增出站事件**:match 在入账成功后,对每个参赛玩家发一条**评分快照事件**到新 topic;rank 消费它写 ZSET。
- **(b) rank 自己消费 `match-results` 重算**:rank 用独立消费组读 `BattleResultEvent`,在 rank 里复刻 Elo 计算与入账状态。

(直连 gRPC 的第三种形态 "match 调 rank 的写分 RPC" 被排除:它会第一次触发 D-13 的待拍项 —— go-zero key 叫什么、`-Zone` 的 `.z<N>` 怎么豁免 —— 而且 match 自己的 `match_service.yaml` 仍注册 `Key: matchservice.rpc`、会被 `-Zone` 切分;不想走 go-zero 就得第三次复制 NodeInfo watcher。它相对 Kafka 没有任何收益,却把 rank 的可用性绑进 match 的评分循环。)

### 2.3 逐条对比

| 维度 | (a) match 新增出站事件 | (b) rank 消费 `match-results` 重算 |
|---|---|---|
| **改动面** | **match 侧**:`proto/contracts/kafka/match_event.proto`(加一个 message,见 §2.4);`go/match/internal/logic/rating.go`(`ratingApplyScript` 扩返回值 + `HSETNX rating_gen`;`applyRatingDelta` 改签名透出快照;`ApplyBattleResult` 在全员写完、置 done 之前经可替换接缝批量发布);新文件 `go/match/internal/kafka/rating_snapshot.go`(只做 proto 构造与 `*kafkago.Writer` 参数化写入,**不 import svc/logic**);`internal/metrics`;`internal/config` + `etc/match_service.yaml`(topic 名、分区数、保留期、发布开关);`match_service.go`(启动时对新 topic 调 `kafkautil.EnsureTopics`);`tools/scripts/k8s_deploy.ps1` 的 match ConfigMap case;测试。约 10–11 个手写文件(§7 R1)。**rank 侧**:一个普通消费者 + 一条 Lua | **match 侧零改动**。**rank 侧**:要复制 `eloK=32`、`defaultRating=1500`、0 分下限、`%.2f` 精度、`isRatedMode`、`splitResultTeams`、`RatingDrawRoundCap` / `RatingDrawRoundCapByConfigId`(这两项在 match 的 yaml 里,rank 要么抄一份配置要么跨服务读配置)、`applied` 标记状态机、`recent_battles` 窗口、`teamAverageRating`。rank 还必须自己持有每个玩家的赛前分 —— 等于 rank 维护一份完整的 `rating` 存储 |
| **幂等键** | `(player_id, rating_gen, games)`:games 由 `HINCRBY` 维护,**在同一代际内**严格单调;`rating_gen` 是评分 hash 首次写入时间(`HSETNX`),键丢失重建后代际变大。按 `(rating_gen, games)` 字典序比较:同一局重放 → no-op;不同局乱序 → 小者被拒;match 侧丢键 → 新代际覆盖。battle_id 作为诊断字段随行,不参与判定 | `battle_id` 对局级标记(照 match 的 SETNX)+ 玩家级窗口。rank 的标记 TTL 必须 ≥ `match-results` 保留期 7 天(契约 §6) |
| **失败与重放语义** | 发布在 Lua 之后:Redis 写成功、发布失败 → `ApplyBattleResult` 返回 error → 消费者按现有逻辑重试该对局 → 续写路径上所有 Lua 返回 `written=0` **但仍带回当前 rating / games / updated_at_ms / rating_gen**(§2.4 要求 Lua 扩返回值、Go 侧两种类型都能解析)→ 重新发布**当前快照**(不依赖 written=1)。重试用尽 → 该局的快照丢失,但**下一局会带着完整的最新快照覆盖**,自愈。**评分本身不受发布失败影响**(Lua 在前) | rank 自己消费失败 → 自己重试 / 跳过。但与 match **相互独立地**跳过:match 跳过某局而 rank 成功(或反之),两边从此**永久分叉**,没有任何机制能收敛,因为 Elo 是路径相关的 |
| **"两份真相"位置** | 只有一份:`match:rating:{pid}`。rank 的 ZSET 是它的**派生视图**,事件携带的是结果(rating/games)而不是规则 | 规则两份(`rating.go` 常量 vs rank 复刻);配置两份(`match_service.yaml` 的 `RatingDrawRoundCap*`);状态两份(match 的 `match:rating:*` vs rank 自己的评分存储);顺序两份:`match-results` 按 battle_id 分区,同一玩家的两局可能落在不同分区,match 实例与 rank 实例的处理顺序不同,Elo 结果就不同。`RatingEnabled=false` 时 match 停在 1500 而 rank 照算 |
| **与成环约束的关系** | 发布调用点只能在 `logic`(只有 `ApplyBattleResult` 同时拿得到 battle_id 与每人快照);构造器放 `kafka` 包、以参数接收 writer,**不 import svc**。`logic → kafka` 方向已被允许,不成环。照 `team/notify.go` 的 `sceneRefreshFn = writeSceneCommand` 写法,在 logic 里放包级接缝变量 `ratingSnapshotPublishFn`(§2.4),生产实现拿 `svcCtx.Kafka` 调构造器 | 与 match 的包结构无关;rank 自己的包按 friend 样板排 |
| **对 match 的侵入** | 中等:改 `ratingApplyScript` 的返回值 + 一个 `HSETNX` + 一个函数签名 + 一个发布点 + 配置;复用已有的 `svcCtx.Kafka` writer(`Hash` 回落按 Key 分区,不必另建)。**评分计算逻辑不动**(Δ、下限、精度、幂等判定一行不改) | 零侵入 —— 但代价是把 match 的内部规则变成 rank 的隐式依赖,match 以后改 K 值、改平局规则,rank **零报错地**算出不同的分 |
| **回滚方式** | match 加开关 `RatingSnapshotPublishEnabled`(建议 v1 默认 `false`,rank 上线后再翻 `true`;K8s 上由 `k8s_deploy.ps1` 显式参数控制,§5.4);回滚 = 翻回 `false` 重启 match,评分链不受影响,榜停止更新但仍可读。rank 整体下线不影响 match | rank 停掉消费者即可;match 不受影响。但回滚后再恢复时,rank 自己的评分存储已与 match 分叉,只能清空重算(且 7 天保留期外的对局永远算不回) |

### 2.4 选定:(a),附带设计要点 —— **已拍板(用户 2026-09-20 拍板)**

**推荐 (a)。** 理由按 `AGENTS.md §11` 的优先级排:

1. **正确性 / 数据一致性**:(b) 在规则、配置、状态、顺序四个维度同时产生第二份真相,其中"顺序"这一条**无解**(两个消费组对同一分区的相对进度不可控),分叉是必然而非偶然。(a) 只有一份真相,rank 只是它的投影。
2. **自愈性**:(a) 的事件是**快照**而不是增量,任何一条丢失都会被该玩家的下一条快照覆盖;(b) 丢一局就永远错。
3. **侵入的代价可控**:(a) 对 match 的改动是"加出口",不动计算;带开关,可以独立回滚。

(a) 的具体形状(落码时照此写,字段名可再议):

- **事件**:`PlayerRatingSnapshotEvent`(**刻意不叫** `PlayerRatingChangedEvent`:续写路径上 `written=0` 时也要发,那时分数并没有"变",发的是当前状态)。字段:
  - `player_id uint64`
  - `rating_centi uint32`:分×100 的**精确**整数。match 存的是 `%.2f` 字符串,**必须按十进制字符串解析**:按 `.` 拆成整数部分与小数部分(小数不足两位补 0),`整数×100 + 小数`;或者 `uint32(math.Round(f*100))`。**禁止** `uint32(f*100)` 截断 —— `"0.29"` 会得到 28、`"1516.29"` 会得到 151628,展示少 0.01 并与真差 0.01 的玩家变成同分,零报错。解析失败 → 返回 error(走重试),不发布。
  - `games uint64`:Lua 返回的第 3 个元素。**两条分支类型不同**(写入分支 `int64`、续写分支 bulk `string`),Go 侧必须同时接受 `int64` 与 `string`(`strconv.ParseUint`);解析失败**或结果为 0** → 返回 error,**不许回落成 0**(否则续写路径发出 games=0,已在榜的玩家被当 stale 拒掉、新玩家以 0 局入榜,§2.3 的唯一补偿手段静默失效)。落码时同时把续写分支改成 `tonumber(redis.call("HGET", KEYS[1], "games")) or 0`,让两条分支都返回整数;Go 侧双类型解析仍保留,作纵深防御。
  - `updated_at_ms uint64`:**必须与 rating / games 同源** —— 由 `ratingApplyScript` 在同一次 Lua 里 `HGET updated_at_ms` 原子读出(第 4 个返回元素),**禁止**用 Go 侧的 `now` 或 `finished_at_ms` 代替(续写时 `now` 是重试时刻;续写读到的 rating/games 可能含另一 match 实例后写的更晚一局,`finished_at_ms` 对不上)。
  - `rating_gen uint64`:评分 hash 的**代际**,由 `ratingApplyScript` 开头 `HSETNX KEYS[1] rating_gen ARGV[2]`(nowMs)建立,第 5 个返回元素 `HGET rating_gen`。键被淘汰 / 清空后首次写入会建立更大的代际,rank 据此覆盖旧条目而不是永久拒写(§3.2)。存量玩家(升级前已有 hash、无 `rating_gen`)在升级后的第一次写入时补上。
  - `battle_id uint64`(诊断)、`finished_at_ms uint64`(诊断 + `rank_consume_lag_seconds`)。
  - **不放 zone**(§3.4)、**不放 Δ**(0 分下限使实际变化可能小于 Δ;续写路径拿不到可靠的赛前分;快照语义不需要 Δ)、**不放 match_mode**(评分跨模式累计,§1.3;带上会让将来的消费者误以为是"该模式的分";诊断要对局信息用 `battle_id` 回查)。字段号上线后不复用(`AGENTS.md §4`),所以无消费方的字段一律不加。
  - 放 `proto/contracts/kafka/match_event.proto`,与 `BattleResultEvent` 同文件:生产方是 match,契约归属跟生产方走。注释写明 match 对外承诺:**同一 `rating_gen` 内 games 严格单调;`rating_gen` 只增不减**。
- **`ratingApplyScript` 的返回形态**(只改返回值与一个 HSETNX,不动计算):两条分支统一返回 `{written, rating, games, updated_at_ms, rating_gen}`。`applyRatingDelta` 的形态检查从 `len(arr) < 2` 改为 `< 5`。
- **topic**(**已拍板,2026-09-20,见 §9.1#5**):`match-rating-snapshot`(照 `match-results` 的 kebab-case、全局、无 zone 段、不套信封);**key = player_id**(`AGENTS.md §7` #3:同一玩家有序);推荐分区数 3、保留 7 天(与 `match-results` 对齐)。
  - **保留期只由生产方 match 声明**:match 调 `kafkautil.EnsureTopics` 时带显式 `RetentionMs`(7d,从 match 配置读);**rank 调 `EnsureTopics` 时传 `RetentionMs: -1`**(`topic_init.go` 的语义:用 broker 默认、不改写),只校验分区契约。理由:`EnsureTopics` 在 `RetentionMs > 0` 时每次启动都 `IncrementalAlterConfigs` 改写 `retention.ms`;两边各写一份数,保留期就会随重启顺序来回改(`deploy/k8s/README.md` "Kafka 保留期"一节记过 `db_task_zone_<N>` 的同一个坑),且零报错。
  - 两边都 Ensure 分区契约:match 的 writer `AllowAutoTopicCreation=true`,若没人 Ensure,broker 会按默认分区数自动建 topic,破坏契约。
    (**2026-12-11 修订**:match 的共享 writer 已改为 `false`,broker 也已关自动建,没人 Ensure 时发布直接失败、不会建坏;两边照旧都 Ensure。
    见 `docs/design/control-plane-topic-partitioning-20260908.md` §10。)
  - 不适用 `target_instance_id`:`AGENTS.md §7` #2 只约束 `{type}-{id}` 形态的 topic;本 topic 无目标实例语义(同 `match-results`,见 `cpp/nodes/battle/logic/battle_room_manager.cpp` 注释)。
- **发布点**:`ApplyBattleResult` 在**全员 Lua 写完之后、`Setex(appliedKey, done)` 之前**,把本局所有人的快照**一次**发出。
  - **接缝(写死)**:`logic` 包加 `var ratingSnapshotPublishFn = publishRatingSnapshots`,签名 `func(ctx context.Context, svcCtx *svc.ServiceContext, events []*kafkapb.PlayerRatingSnapshotEvent) error`;生产实现调 `kafka` 包的构造器、再 `svcCtx.Kafka.WriteMessages` 一次批量写。测试照 `rating_review_fix_test.go` 替换 `ratingAfterLoadHook` 的写法替换它并 `t.Cleanup` 还原 —— R1 的发布类用例因此只用 miniredis + 替身,不连 Kafka。
  - 为什么批量:现有 writer 是同步、`MaxAttempts=1`、`WriteTimeout=5s`;5V5 逐人同步发最坏 10×5s,把 Kafka 延迟整个塞进评分循环。一次批量写最坏 5s。
  - 为什么在置 done 之前:发布失败 → 返回 error → 标记仍是 applying → 重试走续写路径 → 所有人 `written=0` 但带回当前快照 → 重新批量发布。置 done 之后再发就没有重试机会了。
  - 续写路径的 rating/games 可能已经包含后来的对局(同一玩家另一局由另一 match 实例入账),这**不是错**:快照就是"当前状态",updated_at_ms 与之同源(同一次 Lua 读出),games 更大,rank 照收。
  - 开关 `false` 时不调用接缝、行为与旧版逐字一致。
- **不做 outbox(v1)**:outbox 要 Lua 同时写一条待发记录;MatchRedis 可集群、`match:rating:{pid}` 按玩家分布,待发记录要么与评分 key 同 slot(每玩家一个待发队列 + 后台扫描,又要 SCAN),要么跨 slot(违反契约 §4)。收益只是把"重试 3 次后丢一条快照"降到零,而快照语义已经让这条丢失在下一局自愈。**代价**:长期不再打排位的玩家,若最后一局的快照丢了,榜上停在倒数第二局的分,直到下一局。
- **match 需要改的签名**:`applyRatingDelta` 现返回 `(written bool, rating string, err)`,改为返回 `(written bool, snap ratingSnapshot, err)`,`ratingSnapshot` 含按上面规则解析好的 `ratingCenti / games / updatedAtMs / ratingGen`。match 现有用 `rating string` 的日志 / 指标照旧从 snap 里取原串。

**已拍板(用户 2026-09-20 拍板)**:选 (a);三个附属决定一并按本文推荐 —— 发布开关默认 `false`、v1 不做 outbox、在 match 评分 hash 里新增 `rating_gen` 字段(§9.1#1)。

### 2.5 这条边上游仍然会丢的口子(两个方案都一样)

| 丢失点 | 位置 | 后果 | 处置 |
|---|---|---|---|
| battle 发 `match-results` 至多一次 | `battle_room_manager.cpp` `SendBattleResultEvent` 失败只 `LOG_ERROR` | 评分本身没入账,榜与评分**一致地**缺这一局 | 不归 rank 管 |
| match 消费者重试 3 次后跳过 | `result_consumer.go` `runResultConsumer` | partial 对局剩余玩家的评分没入账;(a) 下榜与评分仍一致 | 不归 rank 管;在 match 侧另立待办 |
| `RatingEnabled=false` | `match_service.go` | 不消费、评分恒 1500、不发快照;榜冻结 | 设计内行为 |
| match 评分键被淘汰 / 清空 | MatchRedis 回落共享库 + `allkeys-lfu`;压测前 `FLUSHALL` | 该玩家评分回到 1500、games 从 1 重计;有 `rating_gen` 时 rank 按新代际覆盖(§3.2),榜与评分重新一致;没有 `rating_gen` 时 rank 会**永久拒写**该玩家 | `rating_gen` + 运维规则(§3.5)+ `rank_write_total{outcome="gen_reset"}` 告警(§3.7) |

---

## 3. 数据模型与键设计

### 3.1 与公会榜的边界(为什么不能照抄 `guild_repo.go`)

| 公会榜做法(`go/guild/internal/data/guild_repo.go`) | rank 为什么不照抄 |
|---|---|
| 键 `guild_rank:zone:{gr:<id>}` / `guild_rank:version:{gr:<id>}` / `guild_rank:tombstone:{gr:<id>}` / `guild_rank:maintenance_lock:{gr:<id>}`(2026-11-12 起带控制集群 tag) | `RebuildRanks` 按 zone 清单(从 SQL 推出)逐张读 `guild_rank:zone:{gr:<id>}`,把每张榜上与 MySQL 对不上的成员摘掉;摘榜、折叠也按这几个键名读写。别的服务以 `guild_rank` 开头的键会被当成公会榜改写。**rank 的所有键不得以 `guild_rank` 开头**;同理避开 `match:*`(match 已有 `match:{mq}:rank:*`) |
| MySQL `guild.score` 是权威,ZSET 是读加速 | rank v1 **没有**持久化副本,权威在 match(§3.5) |
| 写分不拿锁(2026-11-11 起):按 `guild.score_version` 的 Lua 条件写入;全服 SETNX 锁只让启动重建与合服折叠互斥 | 同样不拿全局锁:玩家评分每局每人一次,全局锁会把写路径串行化;rank 单条写是一条 Lua,本身原子 |
| 版本来自 MySQL:`guild.score_version` 在写分事务里加 1,榜上只接受不比已记版本旧的分数 | 版本来自上游:Kafka 会乱序与重放,必须带单调版本(`rating_gen`, `games`) |
| 同分依赖 Redis member 字节序(十进制 id 字符串) | 既不是先到先得也不按数值,rank 显式定义同分规则(§3.3) |
| `RebuildRanks` 用 SCAN + 多键 RENAME | 契约 §4:私有 Redis 不用 SCAN、不做跨 slot 多键操作 |
| 分页越界返回**空页**(`rank_page_test.go` 的"超过末页""页码为零"断言空) | rank 越界**钳到末页**、page=0 当 1(§4.2),语义相反,测试不能照抄期望值(T5) |

顺带核实的事实:公会榜今天**没有写分来源** —— 除 `CreateGuild` 写 0 分(`guild_logic.go` 里 `UpdateGuildScore(ctx, guildID, zoneID, 0)`)外,全仓无手写调用方。这是 GUILD 不值得搬的另一个理由。

### 3.2 键

所有键用独立根前缀 `lb:`,并用 hash tag 把"同一榜的 ZSET 与版本表"钉在同一 slot(Lua 要同时读写两者,契约 §4:"跨 key 原子才收 hash tag"):

| 键 | 类型 | 内容 | TTL |
|---|---|---|---|
| `lb:{rating}:z` | ZSET | member = player_id 十进制串;score = 复合分(§3.3) | 无 |
| `lb:{rating}:v` | HASH | field = player_id;value = `"<rating_gen>:<games>"` | 无 |

- **键只由构造函数产生**:rank 的 data 包只有一个根前缀常量(`lb:`),所有键都经构造函数生成,禁止在别处拼字符串(T9 靠这一点做表驱动断言)。
- **为什么版本表单独放 HASH 而不是编码进 score**:score 已经用满 53 位(§3.3),放不下版本。
- **为什么 ZSET 与 HASH 同 slot**:写入必须"比较版本 → 更新 ZSET → 更新版本"原子完成,否则两个 rank 实例并发消费同一玩家(再均衡窗口)时会互相覆盖。代价:整张榜落在单个 slot,集群下无法横向切分。按"全服有排位记录的玩家数"估,单 ZSET 数十万到百万成员,单 slot 可承受;超出时再按分片拆(那时也需要重新设计分页)。
- **无 TTL**:榜是长期视图;没有赛季概念时不设过期(赛季是不做项)。
- **写入 Lua**(单条,KEYS=[`lb:{rating}:z`, `lb:{rating}:v`],ARGV=[pid, rating_gen, games, rating_centi, compositeScore]):
  1. `HGET v pid` → 解出 `(ogen, ogames)`;若存在且 `(rating_gen, games) <= (ogen, ogames)`(字典序)→ 返回 0(**stale**:幂等重放 / 乱序旧事件 / 旧代际残留)。
  2. 若存在且 `rating_gen > ogen` → 本次记为 **gen_reset**(match 侧评分键丢过,新代际直接覆盖,不管 games 大小)。
  3. **同代际且同分时保留时间分量**〔2026-10-16 落码更正:只在第 2 步没判为 gen_reset 时适用(同代际,或版本表里没有该玩家 —— 首次上榜或 §3.5 的只丢了版本表);
  gen_reset 一律按新代际的时刻重写,见 §12.3 偏差第 8 条〕:`ZSCORE z pid` 存在且 `floor(old / 2^32) == rating_centi` → **不改 ZSET**(保留"最初达到该分"的时间);否则 `ZADD z compositeScore pid`。这样 §3.3 的同分规则真正实现为"先达到该分者在前",而不是"最近一局更早者在前"(match 的 Lua 每局都无条件改 `updated_at_ms`,0 分下限钳住、Δ=0 的平局、|Δ|<0.005 都会出现"分没变、时间前移")。
  4. `HSET v pid "<rating_gen>:<games>"` → 返回 1(written)或 3(gen_reset)。
  - Lua 里 `floor(old/2^32)` 在 double 下精确(score < 2^53)。
- **幂等标记 TTL ≥ 保留期**(契约 §6):本设计的"标记"就是 `lb:{rating}:v`,无 TTL,天然满足。

### 3.3 score 编码、精度与同分排序

**同分规则(L-9;已拍板(用户 2026-09-20 拍板),见 §9.1#3)**:分数高者在前;**分数相同,先达到该分者在前**;名次连续(1,2,3,不做 1,1,3 的并列名次)。

- 为什么连续名次:客户端分页需要"第 N 页从第几名开始"可直接计算;并列名次要在每页首条额外做一次 `ZCOUNT`,且"并列第 5"占几行在翻页时语义模糊。Elo 保留两位小数,真正同分的概率本来就低,"先到先得"对玩家也可解释。
- 为什么"先达到":这是唯一有业务含义、且能从快照里拿到依据(`updated_at_ms`,与 rating 同源)的决胜键。"先达到"的语义由 §3.2 写入 Lua 第 3 步(同分不改时间分量)保证 —— 光靠 `updated_at_ms` 做不到,因为 match 在分数不变时也会推进它。
- "达到"的定义:分数**变成**该值的那一刻。玩家从 1500 掉到 1490 再回到 1500,"达到 1500"的时间是回来的那一刻。

**编码**(Redis ZSET score 是 float64,整数 **< 2^53** 才精确):

```
compositeScore = rating_centi × 2^32 + (2^32 − 1 − (updated_sec − EPOCH))
  rating_centi : 分×100 的精确整数(§2.4 的字符串解析),取值 [0, 2^21−1] = [0, 20971.51]
  updated_sec  : updated_at_ms / 1000(updated_at_ms 与 rating 同源,§2.4)
  EPOCH        : 1773446400(沿用 shared/snowflake 的秒级 epoch,仓内已有常量)
  最大值       : (2^21−1)×2^32 + (2^32−1) = 2^53 − 1   —— 恰好不越界
```

- 时间取补数,使同分时"更早"的值更大,ZREVRANGE 排在前面。32 位秒可覆盖 EPOCH 之后约 136 年。
- **越界处置(fail-closed 到可观测)**:`rating_centi ≥ 2^21` 或 `updated_sec < EPOCH` 时**拒写该条**并计 `rank_write_total{outcome="out_of_range"}`,不截断 —— 截断会让两个不同分数排出错误顺序且零报错。K=32 的 Elo 实际不可能逼近 20971,这条是防御。
- 读回时 `rating_centi = floor(score / 2^32)`;展示值由服务端解码后下发(客户端永不见复合分)。
- 代价:同分秒级分辨率;同一秒达到同分的两人仍按 member 字节序排 —— 可接受。

### 3.4 zone 维度:v1 只做全服榜

- match 匹配池全局(`config.go` `ZoneId` 注释"设计决策 D1"),评分也不分 zone;全服榜是评分的自然形状。
- 要做分区榜,zone 的唯一合法来源是 data_service 的 home zone 映射(契约 §0:全局服务**禁止**读 `cfg.ZoneId` 做分支;契约 §4:`zone_id` 唯一写入路径是 `BatchGetPlayerHomeZone`)。`player:{id}:location` 的 `zone_id` 是**当前场景所在 zone**,不是归属,不能用。
- 若由 match 在发布时查 zone 写进事件:合服 `RemapHomeZoneForMerge` 之后事件里的 zone 全部过期,rank 需要迁移分区榜;若由 rank 消费时查:每条事件多一次 RPC,且 data_service 不可用时要 fail-closed(拒写)。两者都要先定合服口径,v1 不背。
- **v1 全服榜与合服无关**:`tools/merge_zone` 只处理 `guild_rank:zone:*`、`guild_rank:maintenance_lock`、zone 库里的玩家行与 home_zone 映射(`main.go`、`merge_run.go`、`fence.go`、`audit_resources.go` 的 Redis 分布表),全目录对 `match:rating` 与 `lb:` **零命中**;player_id 是 login 的全局 snowflake,合服不改写。所以合服前后无需任何榜操作。将来开分区榜时,要把 `lb` 分区键纳入 merge_zone 的步骤与 `audit_resources.go` 的 Redis 分布表。

### 3.5 持久性:Redis-only 的风险与处置

- **事实**:公会榜有 MySQL 权威副本,能 `RebuildRanks`;rank v1 **没有**。`lb:{rating}:*` 丢了就没了。
- **权威定位(L-6)**:ZSET 是 `match:rating:*` 的**派生视图**,不是任何数据的唯一权威 —— 丢失的是视图,不是玩家资产。
- **丢失后的恢复路径(v1)**,两条叠加:
  1. **offset 重放(零成本 runbook,首选)**:快照 topic 保留 7 天,写入按 `(rating_gen, games)` 版本幂等,版本表丢了也就没有旧版本挡着,重放一遍即得正确终态。步骤:① 确认 `lb:{rating}:z` 与 `lb:{rating}:v` **一起**清空(只丢了一个时,先把另一个也 `DEL`,否则残留的版本表会把重放全部判成 stale、或残留的 ZSET 留下无版本的旧条目);② 停掉所有 rank 实例的消费者(缩容到 0 或停进程 —— 消费组必须无活跃成员才能重置);③ 把消费组 `rank-rating` 的 offset 重置到 earliest(`kafka-consumer-groups.sh --group rank-rating --topic match-rating-snapshot --reset-offsets --to-earliest --execute`);④ 重启 rank。7 天内打过排位的玩家全部恢复。
  2. **增量自愈**:7 天前最后一次打排位的玩家,等他打下一局时带着完整快照重新入榜。**代价**:这部分不活跃玩家在回来打一局之前不在榜上。
- **match 评分存储清空时的运维规则**:清空 MatchRedis(或其中的 `match:rating:*`,例如压测前 `FLUSHALL`)时,**必须同时** `DEL lb:{rating}:z lb:{rating}:v`,让榜与评分同口径重置。`rating_gen` 是忘了这一步时的兜底(新代际会覆盖旧条目),不是替代:不清的话,清空后没再打排位的玩家会以旧分一直挂在榜上。
- **为什么 v1 不做全量重建**:全量重建只有两条路 —— SCAN match 的 Redis(违反 D-14 第 6 条 + 契约 §4 不用 SCAN),或让 match 新增导出 gRPC(对 match 的第二处侵入 + 第一个 Go→Go 全局直连,触发 D-13 待拍项)。有 offset 重放兜 7 天,在没有线上数据证明"榜漏人"是问题之前不做。
- **部署侧减损(已拍板(用户 2026-09-20 拍板),见 §9.1#4)**:虽然 ZSET 不是唯一权威,仍按契约 §4 的严格档部署 —— staging / prod 的 `RankRedis` 用独立实例、`maxmemory-policy=noeviction`。理由:被淘汰是**静默**的(榜上少人没有任何报错),而这类 key 无 TTL,在 `allkeys-lfu` / `volatile-lru` 的共享库上会被悄悄驱逐;§3.7 告警④是事后发现手段,不是预防。本地 compose 缺省回落共享库时启动打 **WARN**(照 `go/chat/internal/svc/servicecontext.go`)。
- **不做维护锁 / 重建切换**:没有重建就没有锁;将来若加重建,锁必须带 fencing 或续期(公会榜的锁 TTL 5 分钟不续期,重建超过 5 分钟会并发重建 —— 已知坑,不照抄)。

### 3.6 可观测性(低基数,不含 player_id)

| 指标 | label | 用途 |
|---|---|---|
| `rank_write_total` | `outcome` ∈ written / stale(版本不新) / gen_reset(match 侧代际变了,覆盖写) / out_of_range / invalid(反序列化失败或快照字段为 0,永久跳过;2026-10-16 落码补,§12.3 偏差第 7 条) / malformed_version(某个玩家的版本值被手写坏,永久跳过;2026-10-17 补,同上) / error(瞬时写失败,每次失败的尝试记一次,重试不跳过) | 写入健康;`stale` 比例反映重放 / 乱序程度;`gen_reset` 非零说明 match 评分键丢过(§3.5)。⚠ Redis 变慢时 go-zero 客户端会重发已生效的写 Lua,重发那次读到新版本、记成 stale:此时 written / gen_reset 偏低、stale 偏高,只作趋势 |
| `rank_consume_errors_total` | 无 | 消费失败(反序列化 / Redis 写失败)次数 |
| `rank_last_consume_unixtime` | 无 | gauge,每条消息处理到终态(写入 / stale / 永久跳过)写入 `time.Now().Unix()`,**消费循环启动时先写一次启动时刻**(2026-10-17 补,§12.3 偏差第 10 条);消费者卡死 / 再均衡卡住时它停住,告警①靠它 |
| `rank_consume_lag_seconds` | 无 | `now − finished_at_ms`,榜的新鲜度。**只在收到消息时更新**,卡死时停在最后一次正常值,**不能**用来发现卡死 |
| `rank_read_total` | `method`、`outcome` | 读路径 |
| `rank_read_duration_seconds` | `method` | 读延迟 |
| `rank_name_lookup_total` | `outcome` ∈ ok / error | 名字补全 fail-open 的可观测性(§4.3) |
| `rank_board_size` | `board` | ZCARD 定时采样(每个副本各自采样,聚合一律 `max()`);配合 match 侧的评分人数可粗略估漏人 |

match 侧新增 `match_rating_snapshot_publish_total{outcome}`(ok / error;**按消息条数**计,批量写失败时整批计 error)。

### 3.7 告警

照 `deploy/k8s/scene-manager-alerts.yaml` 的 PrometheusRule 形状新建 `deploy/k8s/rank-alerts.yaml`,放进 R2b。所有表达式只用上表的低基数 label,不加 player_id;多副本采样的 gauge 一律 `max()` 聚合。

| # | 名称 | 表达式(草案) | 级别 | 说明 |
|---|---|---|---|---|
| ① | RankConsumerStalled | `sum(increase(match_rating_snapshot_publish_total{outcome="ok"}[15m])) > 0 and (time() - max(rank_last_consume_unixtime)) > 900` | critical | **必须以"match 这 15 分钟确实发过"为前提**:只看 `time() - rank_last_consume_unixtime` 会在深夜没人打排位、或开关为 false 时误报。rank 看不到 match 的开关,用 match 的发布计数代替"开关打开且有流量" |
| ② | RankWriteFailing | `sum(rate(rank_write_total{outcome="error"}[5m])) > 0`,`for: 10m` | warning | 只看瞬时的 error(RankRedis 不可达、写满):持续 10 分钟才报,一次抖动不报。〔2026-10-17 拆分:永久跳过的三档挪到 ②b,原因见 ②b〕 |
| ②b | RankWriteSkipped | `sum(increase(rank_write_total{outcome=~"invalid\|out_of_range\|malformed_version"}[15m])) > 0 or sum(rank_write_total{outcome=~"invalid\|out_of_range\|malformed_version"} and on(instance) (time() - process_start_time_seconds) < 900) > 0`,`for: 0m` | warning | 永久跳过出现一次就报:out_of_range 理论上不可能出现,出现即 bug;invalid 是上游契约被破坏;malformed_version 是版本表被手写坏、要人修。跳过时 `rank_last_consume_unixtime` 照常前进,告警①看不见。写成 `rate > 0` + `for: 10m` 时,不足 5 分钟的一阵跳过永远满足不了 `for`(2026-10-17 复审补)。`or` 后半句补进程刚起的窗口:预建的 0 值序列只有在第一次被抓取之前没涨过才有用,新 Pod 起来几秒内就跳过的话第一个样本已是 1,`increase()` 看不到(2026-10-17 复审补) |
| ③ | MatchRatingSnapshotPublishFailing | `sum(rate(match_rating_snapshot_publish_total{outcome="error"}[5m])) / sum(rate(match_rating_snapshot_publish_total[5m])) > 0.05` | warning | 发布失败会被重试吸收,持续 >5% 说明 Kafka 侧有问题 |
| ④ | RankBoardShrunk | `max(rank_board_size) < 0.9 * max_over_time(max(rank_board_size)[1h:1m])` | critical | 榜只增不减(v1 无删除),缩水 = Redis 丢失 / 淘汰。注意 PromQL 子查询必须写 `[1h:1m]`,`[1h]` 对聚合结果是语法错误 |
| ⑤ | RankReadFaults | `sum(rate(rank_read_total{outcome="fault"}[5m])) / sum(rate(rank_read_total[5m])) > 0.05` | warning | outcome 取值落码时与 `serverbase.TipVerdict` 的分类对齐 |
| ⑥ | MatchRatingGenReset | `sum(increase(rank_write_total{outcome="gen_reset"}[15m])) > 0 or sum(rank_write_total{outcome="gen_reset"} and on(instance) (time() - process_start_time_seconds) < 900) > 0` | warning | match 评分键丢过;非压测环境出现即查 MatchRedis 的淘汰策略。Redis 变慢时 gen_reset 可能被记成 stale(见 §3.6;那次连 ERROR 日志也不打),本条可能漏报 |

---

## 4. 协议与客户端读

### 4.1 服务与文件

- 文件:`proto/rank/rank.proto`,`package rankpb`,文件级 `option (OptionFileDefaultNode) = NODE_RANK;`(`NODE_RANK = 18` 已存在;friend 不写是因为没有 `NODE_FRIEND`,rank 没有这个问题)。
- 服务:`service ClientPlayerRank`,标 `option (OptionIsClientProtocolService) = true`。
- **目录必须叫 `proto/rank/`**:protogen `NodeServiceForCpp`(`tools/proto_generator/protogen/internal/model.go`)三级回落 —— `ClientPlayerRankNodeService` 不在枚举 → `Rankpb` + NodeService 不在枚举 → 回落目录名 `Rank` → `RankNodeService = 13`。目录若叫 `leaderboard`,会生成不存在的 `base.ENodeType_LeaderboardNodeService`,`route_table.go` 编不过。
- **服务名必须含 `ClientPlayer`**:`unity_client_handler.go` / `robot_case.go` 的 `isRelevantService` 只认 `ClientPlayer` / `GamePlayer`,不含就不出 robot handler,robot 冒烟无法做。代价:默认 `enable_unity_client: true` 会往客户端仓写 `ClientPlayerRank*Handler.cs` 桩并重写 `HandlerRegistry.cs`,客户端 `tools/gen_proto.ps1` 必须同批收录 `proto/rank/rank.proto`,否则客户端 CS0246(team / friend / jubaozhai 都踩过)。
- **写接口不存在**:写分只走 Kafka 消费,`ClientPlayerRank` 里**只有读方法**。这比公会的做法("写方法同 service、靠 session 白名单挡")更干净:服务级开关把同 service 的所有方法带进 gate 白名单与路由表,不放进去就不用挡。session 仍保留 fail-closed 方法白名单作纵深防御(L-12)。

### 4.2 方法与消息形状

**一个 RPC:`GetRankPage`**,把"拉一页"和"我的名次"合并。

- 为什么合并:客户端 gRPC 回包 id 为 0,只能按 message_id FIFO 匹配(客户端 `GameClient.DispatchInbound` Tier 2),同一功能只能单请求在途;拆成两个 RPC 就得串行两次往返。公会榜拆了,结果客户端从未调用过 `GetGuildRankByGuild`(客户端仓 grep 只命中常量)。

形状(草案,落码时字段号从 1 起;遵守 `AGENTS.md §4` 类型约束:`player_id` uint64,时间戳 uint64):

```proto
enum RankBoard {
  RANK_BOARD_UNSPECIFIED  = 0;
  RANK_BOARD_MATCH_RATING = 1;
}

message GetRankPageRequest {
  RankBoard board     = 1;
  uint32    page      = 2;  // 从 1 起;0 视为 1;超过末页按末页(照 jubaozhai BrowseListingsRequest)
  uint32    page_size = 3;  // 0 取默认 20;超过上限按上限 50
  // 刻意没有 player_id(D-9:我是谁只从会话取),也没有 zone_id(v1 只有全服榜)
}

message RankEntry {
  uint32 rank          = 1;  // 从 1 起,连续名次(§3.3)
  uint64 player_id     = 2;
  string name          = 3;  // 展示名;补全失败为空(§4.3)
  uint32 rating_centi  = 4;  // 分×100;客户端自己格式化两位小数
  uint64 games         = 5;
}

message GetRankPageResponse {
  TipInfoMessage     error_message = 1;
  repeated RankEntry entries       = 2;
  uint32             total_count   = 3;
  uint32             page          = 4;  // 钳制后
  uint32             page_size     = 5;  // 钳制后
  uint32             page_count    = 6;  // 至少为 1
  RankEntry          self          = 7;  // 未上榜时 self.rank = 0,其余字段为空(不是错误)
}
```

- **不带 `server_now_ms`**:§4.6 客户端规格里没有用途;字段号上线后收不回(`AGENTS.md §4`)。等客户端出现"最后更新时间"之类的需求再 append,无兼容问题。
- **未上榜不回 tip**:公会榜用 `kGuildNotRanked` tip 表达,对"拉一页 + 我的名次"合并形状不合适 —— 一页数据正常而 self 未上榜不是错误,回 tip 会让客户端把整页当失败。`self.rank = 0` 给客户端一个不报错的空状态。
- **分页防溢出**:照 `GetGuildRankPage` 在 uint64 下算 `start` 并先与榜长比较(防 uint32 / int64 乘法回卷),**但期望值与公会相反**:公会越界返回空页,rank 越界钳到末页(照 jubaozhai),响应里的 `page` 是钳制后的值。空榜时 `page_count = 1`、`page = 1`、entries 为空。
- **非原子**:ZCARD、ZREVRANGE、ZREVRANK 三步不加锁,页间可能重复或漏一条 —— 与公会榜同口径,读的是软数据,接受。推荐用一条只读 Lua 把 ZCARD + ZREVRANGE + ZREVRANK + ZSCORE 合成一次往返,同时消除页内不一致(单 key 同 slot)。
- **不用游标**:榜是"按名次看",页码是用户心智;游标在榜变动时的语义也不比页码好。

### 4.3 名字补全

- 数据源:`data_service` 的 `BatchGetPlayerName`(`proto/data_service/data_service.proto`),真源是 data_service **全局库**的 `player_name` 表(全服唯一,`rollback_database_table.proto` 注释),所以跨 zone 玩家的名字都能查到。
- 整页 + self **一次批量**(上限 500,page_size 上限 50 远低于此),不逐条回表(公会榜逐条 `GetGuild` 是 N+1)。
- **fail-open**:超时 800ms(照 `go/guild/internal/logic/player_name_resolver.go` 的 `DefaultPlayerNameLookupTimeout`),失败时名字留空、榜照返回。依据:名字是展示数据,`player_comp.proto` 注释对战斗快照也是同一口径;风险由 `rank_name_lookup_total{outcome="error"}` 承担(`AGENTS.md §11.3` 要求 fail-open 必须配指标)。
- rank → data_service 是 `RpcClient` + `Key: dataservice.rpc`:data_service 按 zone 部署,**D-13 不禁止**(`go/trade/etc/trade.yaml`、`go/guild/etc/guild.yaml` 已有先例)。本地 `-Zone N` 下会被改写成 `dataservice.rpc.z<N>`,只连本 zone 的 data_service;因为名字表是全局库,查询结果与连哪个 zone 无关 —— **这一点是冒烟 R2 要实测的,不是假设**。
- 预算:zrpc `Timeout 4000` ≥ Redis 读 + 名字 800ms + 余量,够用。

### 4.4 身份、拦截器、超时

- **D-9**:会话从 `x-session-detail-bin` 解码进 ctx(照 `go/friend/internal/session/session.go`);self 名次用会话里的 player_id;请求体**不设** player_id 字段。首个提交就带拦截器,不交付"信请求体"的版本。
- **两种"没身份"分开处理**(与 friend 同口径):
  - **无会话元数据** → 拦截器**放行**(friend `UnaryServerInterceptor` 在 `len(values)==0` 时直接 `return handler(ctx, req)`)→ 逻辑层 `ClientPlayerID` 返回 ok=false → 回 in-band `kInvalidParameter`(非故障码),entries 为空,**不查 Redis**。**不能**用 `kPlayerNotFoundInSession`(1012,fault 码,契约 §3)。
  - **会话头无法解码** → 拦截器回 gRPC `codes.Unauthenticated`,handler 不被调用。
- **拦截器链**:`grpcstats → killswitch → session 解码 → serverbase(TipVerdict) → handler`,以 `go/friend/friend.go` 的 `buildUnaryInterceptors` 为模板,配三个守链测试(`TestBuildUnaryInterceptorsOrder` / `TestKillSwitchWiredIntoUnaryChain` / `TestKillSwitchFailOpenWithoutRules`)。
- **超时**:zrpc `Timeout: 4000`(路由服 `ForwardTimeoutMs 5000 − 1000`),`config.Validate` 拒 0 与 >4000(照 `go/chat`)。
- **幂等**:读方法无副作用,契约 §3 的幂等键要求不适用。

### 4.5 限频与 tip

- **MessageLimiter**:不配档位就吃 gate 默认"1 秒窗口 3 次"。榜是查询类,照 team 的查询档配 **5 次/秒**(`friend-handoff §4.2` 记 team 查询类 5 次/秒)。**必须排在 proto-gen 之后**,按 `proto/message_id.txt` 里新分配的号填 `data/MessageLimiter.xlsx`。被限频时客户端不得自动重试(gate `IllegalPacketCounter` 会累计并 `forceClose`)。
- **tip 段 21000:v1 不开**(L-14)。v1 的错误码全部复用 common 段(已核 `generated/code/proto/tip/common_error_tip.proto` 与 `go/shared/generated/tip/faults.go`):

  | 情形 | 码 | fault | 常量写法(`internal/constants`) |
  |---|---|---|---|
  | 无会话 / 未知榜类型 | `kInvalidParameter = 1005` | 否(不在 `tip.Faults`) | `ErrInvalidParameter = uint32(table.CommonError_kInvalidParameter)` |
  | Redis 故障 / 读路径故障 | `kServiceUnavailable = 1003` | **是**(`tip.Faults` 含 1003,`serverbase.TipVerdict` 计入服务端故障) | `ErrServiceUnavailable = uint32(table.CommonError_kServiceUnavailable)` |

  枚举 Go 名以生成物为准。rank 服务里**不另写故障码集合**(`AGENTS.md §7` #5);`constants_test.go` 照 guild / friend 带 `TestNoHandWrittenTipCodes`。rank 的 21000 段在生成物里零占用。
  - 为什么不开:`Tip.xlsx` 多会话共写,每次改动都有零报错丢失风险(见 memory "共用工作树的多会话纪律");开一个空段还要同步 C++ 表工程三件套(`cpp/generated/table/CMakeLists.txt`、`table.vcxproj`、`table.vcxproj.filters`)与客户端 `gen_proto.ps1`。没有码就没有收益。
  - **开段时机**:第一个 rank 专属码出现的那一批(例如赛季结算"未到结算期")。开段方式:**新插一行**组头 `//rank_error base=21000 width=1000`(Tip.xlsx 只许 insert_rows);**不要**按预留注释说的"把本行改成组头" —— 那一行是 `rank / dialogue / battle_result / grant` 四个域共用的注释,改掉会抹掉别人的预留。

### 4.6 客户端规格(只是规格,改客户端仓需要授权)

- 客户端仓三处手改(只跑生成器不够):① `tools/gen_proto.ps1` 的 `$files` 加 `proto/rank/rank.proto`(v1 无 rank tip proto);② `tools/gen_messageids.ps1` 的 `$whitelist` 登记 `"ClientPlayerRankGetRankPage" = "GetRankPage"`(漏配只出 Warning,常量静默不生成);③ 手写 `RankClient`,照 `GuildClient.Request` 用 `_net.Call(MessageIds.GetRankPage, …)`,单请求在途,出错置 `RequiresReconnect`。生成的桩不是接线点(`HandlerRegistry.Register` 客户端全仓零调用)。
- UI:照 `GuildWindow.RenderRanking` + 私有 `Pager`;客户端单页约 5 行,请求 `page_size = 5`。self 条目固定显示在列表下方,`rank = 0` 显示"暂未上榜"。
- ⚠ 客户端仓工作区有一处**未提交**改动(`tools/gen_proto.ps1` 新增 friend.proto 一行),给 rank 补清单时不要冲突,也不要夹带。
- 服务端验收在客户端开工前用 robot `rank-smoke` 代替(§8)。

---

## 5. 部署与登记清单

### 5.1 端口:gRPC `51100` / 指标 `:9250`(已复核)

- **全仓 grep(排除 `third_party/`,`\b51100\b|\b9250\b`,回修时 2026-09-20 再跑一次)**:命中只有 3 个文件 —— `friend-handoff-20260920.md`(建议文字)、`PROGRESS.md`(旧排批记录)、本文。`third_party/zlib/crc32.h` 的 `0x…851100…` 与 `generated/tables/manifest.json` 的 sha256 片段是十六进制子串误报(按词边界 grep 不命中)。
- **旧号 51000 为什么不能用**:`deploy/docker-compose.login-stack.yml`(`"51000:51000"`)与 `deploy/login-stack.linux/login.yaml`(`ListenOn: 0.0.0.0:51000`)是 login 的 staging 端口;本地 `-Zone 3` 位移后 51000 → 53000 撞 zone 1 的 login。
- **本地位移核验**(`tools/scripts/go_services.ps1`:`port = Port + (Zone−1)×ZonePortShift + (Index−1)×PortStride`,`ZonePortShift=1000`、`PortStride=1`,再经 `Resolve-BindablePort` 避开 Windows 保留区):

| zone | rank gRPC | rank 指标 | 最近邻(不撞) |
|---|---|---|---|
| 1 | 51100 | 9250 | match z2 51500、login-stack 51000(非本地栈) |
| 2 | 52100 | 10250 | data_service z2 10000(gRPC,不同端口号) |
| 3 | 53100 | 11250 | login z1 53000(+100)、player_locator z1 53200(−100) |
| 4 | 54100 | 12250 | login z2 54000、player_locator z2 54200 |

  - 对照 `$ServiceCatalogue` 全部 11 个基址(db 6000、data_service 9000、player_locator 53200、login 53000、scene_manager 60300、match 50500、client_rpc_router 50600、chat 50700、guild 50300、trade 50800、friend 50400)在 zone 1–4 的位移值,**全部不撞**;现有基址没有以 `100` 结尾的,多实例步长 1 要开到第 101 个 login 实例才会碰到 rank。
  - 指标端口:顶层 `MetricsListenAddr` 的服务(match 9170 / friend 9180 / db 9160 / scene_manager 9150 / chat 9210 / trade 9230)位移后落在 x150–x230,9250 系列不撞;login 9101 / player_locator 9190 / guild 9220 是嵌套 `Prometheus: Port:`,`-Zone` 不改写它们,也不撞。
  - K8s 不按 zone 位移,`$GoSvcCatalogue` 端口集(6000 / 9000 / 50000 / 50100 / 60000 / 50500 / 50700 / 50600 / 50800 / 50400)与 51100 不撞;K8s 已用指标端口 9150 / 9170 / 9180 / 9200 / 9210 / 9230。
  - Windows 保留区每次开机随机(历史观测 51573–51872;机器 B 2026-09-20 实测 51840–51939),51100 / 52100 / 53100 / 54100 都不在已观测区间内,但**不能保证**;落进去也由 `Resolve-BindablePort` 自动上挪,对等方经 etcd 发现实际端口。

### 5.2 五处登记(契约 §7,端口逐字一致)

| # | 文件 | 内容 |
|---|---|---|
| 1 | `tools/scripts/go_services.ps1` `$ServiceCatalogue` | `rank = @{ Dir = "rank"; Entry = "rank.go"; Port = 51100; Desc = "Rank (全局排行榜,路由服可达)"; ConfigFlag = "-f"; ConfigFile = "etc/rank.yaml"; AllowMultiInstance = $true; Tier = 1 }`。**Tier 1** 的依据与 trade 相同(该文件 trade 条目上方注释):只依赖基础设施(Redis / etcd / Kafka)与 Tier 0 的 data_service,且 `DataServiceRpc` 是 NonBlock 拨号,不拨 login 等服务 |
| 2 | `tools/scripts/go_svc_image.ps1` `$Catalogue` | `rank = @{ Dir = "rank"; Entry = "rank.go"; ImageName = "mmorpg-rank" }`,ImageName 与 #3 逐字一致 |
| 3 | `tools/scripts/k8s_deploy.ps1` | **目录条目**:`rank = @{ ConfigMap = "go-svc-rank-config"; Manifest = "rank.yaml"; Port = 51100; ConfigFlag = "-f"; ConfigFile = "rank.yaml"; ImageName = "mmorpg-rank"; Global = $true }`(**无 `MigrateJob`**)。**`New-GoSvcConfigMapYaml` 的 `rank` case**,逐段:`Name`;`ListenOn: 0.0.0.0:51100`;`Timeout`(`Get-AuthoritativeScalar` 读 `go/rank/etc/rank.yaml`);`Mode`(dev 档取 yaml,staging/prod 固定 `pro`,照 friend);`Etcd.Hosts: etcd.${InfraNamespace}:2379` + `Key: ""`;`ZoneId: ${CurrentZoneId}`;`MetricsListenAddr: ":9250"`;`LeaseTTL`;`KillSwitchPrefix: ""`(照 friend);`Kafka.Brokers: kafka.${InfraNamespace}:9092`;快照 topic 名、分区数、`RatingConsumerGroup`(均 `Get-AuthoritativeScalar`,**不写保留期** —— 保留期只由 match 声明,§2.4);`DataServiceRpc` 段照 trade(`Etcd.Hosts=etcd.${InfraNamespace}:2379`、`Key: dataservice.rpc`、`NonBlock: true`、`Breaker: false`,并注明"调用方发现键,不是 D-13 禁止的注册 Key");`RankRedis` 段(取值按 §9.1#4 的拍板结果,**不写 DB**)。rank **不需要 SharedRedis**;私有句柄必须叫 `RankRedis`,**不得占用 zrpc 自带的 `Redis` 段名**。万一用到 `Redis` 段,必须显式写 `Key: ""`,否则加载期 `"Redis.Key" is not set`、Pod CrashLoop(friend case 注释记过这个坑) |
| 4 | `deploy/k8s/manifests/go-svc/rank.yaml` | 照 `friend.yaml`:Service + Deployment(replicas 2、podAntiAffinity、`POD_IP` Downward API)+ PDB;Service `port`/`targetPort` 51100、`containerPort` 51100 与 9250、探针 51100、`prometheus.io/port: "9250"`;不写 namespace |
| 5 | `tools/scripts/start_game.ps1` | **三行**,照 trade / friend:① `$services += 'rank'`;② `$optionalServices += 'rank'`(理由照该文件头注释:本机可能还没有 exe,为一个服务拒启会让登录、匹配一起不可用;rank 又是纯展示功能);③ 在 friend 那行 `if ('friend' -notin $skippedServices) { Start-LocalGoServices @('friend') }` 之后追加 `if ('rank' -notin $skippedServices) { Start-LocalGoServices @('rank') }`。**不做库预检**(无 MySQL)。只加 ① 的话 rank 不会被启动 —— `$services` 只用于缺 exe 检查,启动靠逐个 `Start-LocalGoServices`;缺 ② 则缺 exe 时整个启动中止 |

本地 `go/rank/etc/rank.yaml` 的锚点(形状一变 `-Zone` 派生就静默失效):顶层单行 `ListenOn: 127.0.0.1:51100`;顶层唯一 `ZoneId: 1`,写在所有嵌套段之前、行尾不带注释;顶层单行 `MetricsListenAddr: ":9250"`(**不能**写成 login/guild 那种嵌套 `Prometheus: Port:`,否则双 zone 撞同一指标端口);`Etcd:` 写 `Hosts` + `Key: ""`;消费组键写 `RatingConsumerGroup: rank-rating`,**不得**出现 `GroupID:`(否则 `-Zone` 加 `_z<N>`,全局 topic 被各 zone 各消费一遍);启动横幅用 `=====` 框住 `RANK SERVICE STARTED SUCCESSFULLY`。

另外几处不属于"五处"但同批要做:
- 契约 §7 的**指标端口分工表**补 `9230 trade` 与 `9250 rank`(该表今天停在 `9220 guild`)—— 改契约文档不属于本轮,只列。
- match 的 K8s ConfigMap case 加 `RatingSnapshotTopic` / 分区 / 保留期,以及开关 `RatingSnapshotPublishEnabled`(取值来源见 §5.4,**不镜像 yaml**)。
- `deploy/k8s/README.md` "Kafka 保留期"一节的**现状表**加一行:`match-rating-snapshot | match EnsureTopics | 显式 7d(match 侧) | rank(组 rank-rating) | ✅`。该节规则要求"任何消费者可能落后的 topic 必须显式声明保留期"。

### 5.3 其余登记

| 项 | 结论 | 依据 |
|---|---|---|
| `proto_gen.yaml` `domain_meta` | 加 `rank` 块,**只出 Go 产物**(`proto` / `handler` / `grpc` 到 `go/generated/rank/...`),形状照 `friend` 块;漏掉此块 = `rank.proto` 根本不被解析,没有消息号也没有路由表条目(team 块注释) | v1 无 C++ 调用方,不出 cpp 产物 |
| C++ `nodeTypeNameMap` / `base_deploy_config.yaml` / K8s C++ 前缀 / scene 白名单 / READY 选择器 | **v1 不改**:这是契约 §8"C++ 直连 gRPC"那条路的清单,v1 写分走 Kafka、客户端走路由服,均不需要 | friend 登记了前两处但依据未核到(§9.2#1) |
| 路由服 | 无配置改动:`TargetNodeTypes(game.RouteTable)` 从生成的路由表自动派生要 watch 的 `RankNodeService.rpc/`;重生成后重部署即可 | `go/client_rpc_router/internal/svc/servicecontext.go` |
| gate 直连白名单 | **不补**(D-12);客户端只承诺路由服模式 | `cpp/nodes/gate/main.cpp` |
| **K8s 可达性** | **K8s 上 rank 默认对客户端不可达**:`k8s_deploy.ps1 -GateRouterMode` 默认 `"0"`(直连),翻成 1 的前置(D-12:K8s 上以路由模式跑通一次 battle-smoke、路由服 manifest 落地、POD_IP 通告)尚未满足。在那之前 rank 在 K8s 上只能消费写榜,Pod Ready、指标正常但玩家请求一个都到不了 —— 与 chat / trade / friend 同一已知缺口,是设计内行为。上线公告与验收**不能**拿 K8s 当可达环境。**〔2026-09-29 更正原因,结论不变〕** K8s 的 `-GateRouterMode` 默认已翻为 `"1"`(turn-based §22 D75,`tools/scripts/k8s_deploy.ps1:163-164`;battle-smoke 改为事后补验),路由模式不再是障碍。rank 在 K8s 上仍**不可达**,原因改为 **rank 尚未登记进 K8s 部署**:2026-09-29 按磁盘核对,`$GoSvcCatalogue` 里没有 `rank` 条目、`deploy/k8s/manifests/go-svc/rank.yaml` 不存在(§5.2 五处登记第 3、4 行 —— `k8s_deploy.ps1` 目录条目、`manifests/go-svc/rank.yaml` —— 尚未落地),部署脚本根本不会拉起它。仍然不能拿 K8s 当验收环境 | D-12;`k8s_deploy.ps1` 目录注释 |
| 库归属(D-14) | **不触发**:D-14 适用于"要建表的新全局服务";v1 零 MySQL,照 chat v1 先例。因此**不需要** `mmorpg_rank` 库、`00_init_zone_dbs.sql`、`start_game.ps1` 库预检、`rank-migrate` Job、`MigrateJob` 字段。私有 Redis 按契约 §4 走独立句柄 `RankRedis` | 契约 §4 "chat v1 零 MySQL" |
| 号段 biz_tag | **不开**:榜条目的身份就是 player_id,没有需要永久 guid 的新实体 | tag 清单(`IdSegment.Tags` 三处:`DefaultIdSegmentTags`、`etc/data_service.yaml`、`k8s_deploy.ps1`)不动(这是 v1 的结论;现行清单里榜单实例、结算批次与发奖记录另有 `rank_board` / `rank_settlement` / `rank_reward`,见 [总体方案](./player-data-tidb-scaling-plan.md) §6.4) |
| `Etcd.Key`(D-13) | 顶层 `Etcd.Key: ""`(显式空串,不能省略整行,否则 go-zero `conf.MustLoad` Fatal);`config.Validate` 拒绝非空;唯一的 `RpcClient` 是 `DataServiceRpc`(`Key: dataservice.rpc`,按 zone 部署,D-13 允许) | `go/chat/etc/chat.yaml` |
| 失租(D-11) | `shared/noderegistry`,`OnReclaimFailed = noderegistry.ReallocateNewID`,`LeaseTTL: 60`;`RegisterAfterListening → KeepAlive`,退出先 `Close` 再停 gRPC。rank 无发号器、无 `{type}-{id}` topic,**不适用** `ExitProcess` | chat / friend / trade 同形 |
| K8s 私有 Redis | **已拍板(用户 2026-09-20 拍板):独立实例、noeviction**(§3.5)。不暂借 `redis-match-cluster` | 契约 §4 |
| killswitch | `GetRankPage` 配规则占位 | D-12 |

### 5.4 发布顺序与开关(契约 §3 + 本服务的 Kafka 边)

1. **R1p 的 proto-gen 只跑一次**(`rank.proto` + `match_event.proto` 的新 message 一起);路由服、gate、robot、客户端桩的生成物必须同源。跑之前客户端仓 `gen_proto.ps1` 已收录 `proto/rank/rank.proto`(否则 CS0246;需要客户端改仓授权,§9.1#6)。
2. 按 `proto/message_id.txt` 填 `data/MessageLimiter.xlsx`(必须在 proto-gen 之后)。
3. 部署 **rank** 与 **match**(新版本,开关 `false`)。**两者谁先起都安全**:双方都 `EnsureTopics` 分区契约,保留期只由 match 声明(§2.4),rank 先起时 topic 暂用 broker 默认保留期、无生产者、空转无害;match 先起时 topic 由 match 建好。K8s 上两者都是 `Global`,由 `Apply-GlobalGoSvcManifests` 在同一个 infra-up 里遍历**无序** hashtable 部署,本来也没有机制保证先后 —— 所以本设计**不依赖**部署顺序。
4. 部署**路由服**,再部署 **gate**(新消息号要重编 gate)。
5. **唯一的上线闸门**:翻 match 的 `RatingSnapshotPublishEnabled = true`,滚动重启 match。
6. 回滚:第 5 步翻回 `false` 即停止写榜(榜仍可读);其余逆序。

**开关的来源**:
- **K8s**:match ConfigMap 的 `RatingSnapshotPublishEnabled` **不镜像** `match_service.yaml`,改为 `k8s_deploy.ps1` 的显式参数(建议 `-MatchRatingSnapshotPublish '0'|'1'`,默认 `'0'`),写法照该文件 trade case 里 `AssetOp.Enabled` 的"所有档位固定值、不镜像服务 yaml"。翻开 / 回滚都是用同一个参数重跑部署,不需要改提交进仓的 yaml(参数形态已拍板(用户 2026-09-20 拍板),§9.1#7)。
- **本地**:`go_services.ps1` 的派生 yaml 来自源 yaml,所以本地开关就是 `go/match/etc/match_service.yaml` 里的值(仓内默认 `false`)。rank-smoke 的步骤说明写明:冒烟前把该值改为 `true`、跑完改回,**不提交**这一改动;或者另加 dev_tools 参数(不在 v1 范围)。

---

## 6. 决策记录

| # | 结论 | 理由 | 代价 |
|---|---|---|---|
| L-1 | 写分来源选 **(a) match 新增出站快照事件**(**已拍板(用户 2026-09-20 拍板)**) | (b) 在规则 / 配置 / 状态 / 顺序四维产生第二份真相,顺序维无解;(a) 只有一份真相且快照可自愈(§2.3) | 要改 `go/match`(约 10–11 文件);match 对外承诺 `(rating_gen, games)` 单调语义;match 那批组队代码未编译,R1 开工前先编译一次(§7 R1 前置) |
| L-2 | 事件是**快照**(rating_centi + games + updated_at_ms + rating_gen),不是增量 Δ;名叫 `PlayerRatingSnapshotEvent`;**updated_at_ms 与 rating/games 同源**(同一次 Lua 读出);不带 match_mode | 丢一条可被下一条覆盖;Δ 在续写路径与 0 分下限下不可靠;Go 侧 `now` 在续写路径上是重试时刻 | 事件略大;消费端必须做版本比较;match 的 Lua 返回值扩到 5 元素 |
| L-3 | 工程名 `rank`:目录 `proto/rank/`、`go/rank/`、端口登记名 `rank` | `RankNodeService = 13`、`NODE_RANK = 18` 已存在;protogen 靠目录名回落出节点类型,叫 leaderboard 会编不过 | 功能名与工程名不一致,文档里要反复说明 |
| L-4 | v1 只做一个榜:match 评分,全服,不分模式 | 评分本身不分模式;zone 拿不到且合服口径未定 | 产品若要"本区榜 / 1V1 榜"都要等前置 |
| L-5 | 发布点在 `ApplyBattleResult` 全员写完、置 done 之前,经包级接缝 `ratingSnapshotPublishFn` **一次批量**写;失败返回 error 走现有重试。topic `match-rating-snapshot` / 3 分区 / 7 天 **(已拍板,见 §9.1#5)** | 置 done 前失败才能重试;批量把最坏延迟从 N×5s 降到 5s;接缝让发布类用例不连 Kafka | 评分循环多一次 Kafka 往返;重试用尽的那局快照丢失(下局自愈) |
| L-6 | ZSET 是派生视图,**不是唯一权威**;v1 无 MySQL、无全量重建;丢失后先 offset 重放(7 天内全恢复),再靠增量自愈 **(恢复口径已拍板(用户 2026-09-20 拍板),见 §9.1#2)** | 权威在 `match:rating:*`;重建需 SCAN 他人存储或 match 导出 RPC,均无当前需求 | 7 天前最后一次打排位的玩家从榜上消失,直到再打一局;重放需要停 rank 消费者 |
| L-7 | staging/prod 的 `RankRedis` 用独立 noeviction 实例 **(已拍板(用户 2026-09-20 拍板))** | 淘汰是静默的,无 TTL 的键在 LRU/LFU 库上会被悄悄驱逐 | 多一个 Redis 实例 |
| L-8 | 键根前缀 `lb:`,hash tag `{rating}` 把 ZSET 与版本 HASH 钉在同一 slot;键只由构造函数生成 | 避开 `guild_rank*`(会被 `RebuildRanks` 扫掉)与 `match:*`;写入 Lua 要跨这两个键原子 | 单榜落单 slot,不能横向切 |
| L-9 | 同分:先达到者在前,名次连续 **(已拍板(用户 2026-09-20 拍板))** | 唯一有业务含义且可从快照得到的决胜键;连续名次让分页可算 | 同秒同分仍按字节序;不提供"并列第 N"展示 |
| L-10 | score = `rating_centi × 2^32 + (2^32−1−(sec−1773446400))`,上限 2^53−1;越界拒写 + 计数;**分数不变时 rank 写入 Lua 保留旧时间分量**,只更新版本 | float64 只在 2^53 内精确;截断会零报错地排错序;match 每局都推进 `updated_at_ms`,不保留就变成"最近一局更早者在前" | rating 上限 20971.51;时间分辨率 1 秒;epoch 后 136 年;写入多一次 ZSCORE |
| L-11 | 幂等 / 乱序靠 `(player_id, rating_gen, games)` 字典序版本比较,单条 Lua 条件写;无全局锁 | games 由 `HINCRBY` 在代际内严格单调;公会榜的全局锁会串行化高频写 | 依赖 match 的两条承诺(代际内 games 单调、代际只增);**失效模式**:没有 `rating_gen` 时,match 评分键被淘汰 / 清空后 games 回退,rank 会**永久拒写**该玩家(榜冻结在旧分);有 `rating_gen` 后由 gen_reset 覆盖并计数告警。match 多实例时钟回拨超过"键丢失到重建"的间隔时代际可能不增 —— 可接受 |
| L-12 | `ClientPlayerRank` 只放读方法;session 仍保留 fail-closed 方法白名单 | 服务级客户端开关会把同 service 的所有方法带进路由表;不放写方法是根治,白名单是纵深 | 将来若加内部写 RPC 必须另建不带开关的 service(照 `trade_admin.proto`) |
| L-13 | 一个 RPC `GetRankPage` 合并"一页 + self";响应不带 `server_now_ms` | 客户端 gRPC 回包 FIFO,单请求在途;公会榜拆开后客户端从未用过查名次;无消费方的字段号收不回 | 每次翻页都附带 self 查询(一次 ZREVRANK + ZSCORE,可并入同一 Lua) |
| L-14 | tip 段 21000 v1 不开,只用通用码:`kInvalidParameter`(1005,非故障)/ `kServiceUnavailable`(1003,故障) | 无专属码需求;Tip.xlsx 多会话共写有丢失风险,开段还要同步 C++ 表工程三件套 | 客户端无法区分"rank 专属错误",v1 也没有 |
| L-15 | 榜类型枚举不预留 GUILD | GUILD 不计划搬;留一个永不实现的枚举值会让人以为它可用 | 将来真要统一时枚举要加值(append-only,无兼容问题) |
| L-16 | 名字补全 fail-open,800ms 预算,整页一次 `BatchGetPlayerName` | 展示数据;名字表是全局库,连任一 zone 的 data_service 都查得到 | 失败时整页空名;由指标暴露 |
| L-17 | 端口 51100 / 指标 9250 | 全仓复核零占用;zone 1–4 位移全部不撞(§5.1) | 契约 §7 分工表需补登 |
| L-18 | D-14 不触发:无库、无 migrate Job、无 biz_tag | v1 零 MySQL,照 chat v1 先例 | 加赛季 / 历史时一次性补齐 D-14 全套 |
| L-19 | 失租用 `ReallocateNewID`,`LeaseTTL 60` | 无发号器、无 per-node topic,无状态服务 | 无 |
| L-20 | match 侧发布带开关,v1 默认 `false`,是**唯一的上线闸门**;K8s 上由 `k8s_deploy.ps1` 显式参数控制、不镜像 yaml;**topic 保留期只由 match 声明**,rank Ensure 时 `RetentionMs: -1` **(topic 参数与开关参数形态均已拍板(用户 2026-09-20 拍板),见 §9.1#5 / #7)** | 独立回滚;K8s 全局服务部署无序,不能靠部署顺序;两处声明保留期会随重启顺序来回改写(`db_task` 的前车之鉴) | 上线多一步翻开关 |
| L-21 | 新增告警文件 `deploy/k8s/rank-alerts.yaml`(§3.7),消费者卡死以"match 有发布而 rank 无消费"判定 | `rank_consume_lag_seconds` 只在收到消息时更新,发现不了卡死;仓内无 Kafka lag exporter | 多一个 PrometheusRule;告警依赖 match 指标 |

---

## 7. 分批建议

`AGENTS.md §10.2`:预计改动 30+ 文件要停下报告。下面的文件数只计**手写文件**;proto-gen 生成物(`go/generated/rank/**`、各服务 `message_id.go`、路由表、robot / 客户端桩)不在手写计数内,但会进入 diff,评审时单独看。

依赖关系:`R0 → R1p →(R1 ∥ R2a-读)→ R2a-写 → R2b`;R3 需授权,排在 R2b 冒烟之后。

| 批 | 前置 | 内容(逐文件) | 手写文件 | 验收判据 |
|---|---|---|---|---|
| **R0**(本批) | — | 本设计文档 | 1 | **§9.1 每一项在 §6 对应行都有用户确认的结论,并去掉"待拍板"标记**;否则 R1p 不能开工。**✅ 已完成(2026-09-20)** |
| **R1p 契约批** | R0 | ① `proto/contracts/kafka/match_event.proto`(新 message `PlayerRatingSnapshotEvent`,字段见 §2.4);② `proto/rank/rank.proto`(§4.2);③ `proto_gen.yaml` 的 `domain_meta` 加 `rank` 块 | 3 | Gemini 跑**唯一一次** proto-gen(与 friend 的 11 个待生成桩同一次,§9.1#6);确认 `go/generated` 里有 `PlayerRatingSnapshotEvent` 与 `rankpb` 两个类型,friend 的待生成桩一起出来;路由表出现 `RankNodeService` 条目 |
| **R1 match 出口** | R1p 生成完成;**match 组队代码先编译通过一次**(`friend-handoff §4.2`) | ① `go/match/internal/logic/rating.go`(Lua 返回 5 元素 + `HSETNX rating_gen` + 续写分支 `tonumber` + `applyRatingDelta` 新签名与双类型解析 + `ratingSnapshotPublishFn` 接缝 + 发布点);② `go/match/internal/kafka/rating_snapshot.go`(构造器,不 import svc/logic);③ `go/match/internal/logic/rating_snapshot_test.go`(新,miniredis + 替身);④ `go/match/internal/kafka/rating_snapshot_test.go`(构造器 / key = player_id);⑤ `go/match/internal/metrics/metrics.go`(`match_rating_snapshot_publish_total`);⑥ `go/match/internal/config/config.go`(topic、分区、保留期、开关、Validate);⑦ `go/match/internal/config/config_test.go`(新建;该目录今天无测试);⑧ `go/match/etc/match_service.yaml`;⑨ `go/match/match_service.go`(EnsureTopics,显式保留期);⑩ `tools/scripts/k8s_deploy.ps1`(match case + `-MatchRatingSnapshotPublish` 参数);⑪ `deploy/k8s/README.md`(保留期现状表一行) | ~11 | 开关 `false` 时行为与旧版逐字一致(已有 rating 测试全绿,且接缝替身调用计数为 0);开关 `true` 时:正常局发出 N 条、各字段与 Lua 返回一致;模拟发布失败 → 返回 error 且标记仍 applying;重放同一局 → 续写路径仍发布当前快照(T10);rating_centi 精确(T4b);rating_gen 行为(T13);**发布类用例只用 miniredis + 替身函数、不连 Kafka,SKIP 数必须为 0**;`go vet` 无 import 环 |
| **R2a-读 rank 服务骨架 + 读路径** | R1p 生成完成 | `go/rank/`:① `go.mod` ② `go.sum` ③ `rank.go`(装配 + `buildUnaryInterceptors`)④ `rank_test.go`(三个守链测试)⑤ `etc/rank.yaml` ⑥ `internal/config/config.go` ⑦ `internal/config/config_test.go` ⑧ `internal/constants/constants.go` ⑨ `internal/constants/constants_test.go`(`TestNoHandWrittenTipCodes`)⑩ `internal/svc/servicecontext.go`(RankRedis 句柄 + 回落 WARN、DataServiceRpc)⑪ `internal/session/session.go` ⑫ `internal/session/session_test.go` ⑬ `internal/lifecycle/lifecycle.go` ⑭ `lifecycle_unix.go` ⑮ `lifecycle_windows.go` ⑯ `internal/data/keys.go`(根前缀常量 + 键构造函数)⑰ `internal/data/keys_test.go`(T9)⑱ `internal/data/read.go`(只读 Lua)⑲ `internal/data/read_test.go` ⑳ `internal/logic/get_rank_page.go` ㉑ `internal/logic/name_resolver.go` ㉒ `internal/logic/get_rank_page_test.go` ㉓ `internal/metrics/metrics.go` ㉔ `internal/server/rank_server.go`(照 friend 的 `internal/server`) | ~24 | T3(读侧)、T5、T6、T7、T7b、T8、T9、T11 通过;三个守链测试;`config.Validate` 拒绝 Timeout 0 / >4000 与非空 Etcd.Key |
| **R2a-写 消费者 + 写路径** | R2a-读 | ① `go/rank/internal/kafka/consumer.go`(消费组 `rank-rating`,EnsureTopics `RetentionMs: -1`)② `internal/kafka/consumer_test.go` ③ `internal/data/write.go`(写 Lua,§3.2)④ `internal/data/write_test.go` ⑤ `rank.go`(接消费者,追改)⑥ `internal/config/config.go`(topic / 分区 / 组,追改)⑦ `internal/metrics/metrics.go`(写侧指标,追改) | ~7(其中 3 个是追改) | T1、T2、T3、T3′、T4、T10(消费端部分)、T12 通过 |
| **R2b 部署登记** | R2a-写;R1 | ① `go_services.ps1` ② `go_svc_image.ps1` ③ `k8s_deploy.ps1`(rank 目录 + case)④ `deploy/k8s/manifests/go-svc/rank.yaml` ⑤ `start_game.ps1`(三行)⑥ `deploy/k8s/rank-alerts.yaml`(§3.7)⑦ `data/MessageLimiter.xlsx` ⑧–⑨ robot `rank-smoke` 场景 + 配置 ⑩ `PROGRESS.md` 追加 | ~10 | 端口登记用**限定范围的精确集合**判:`rg -l '\b51100\b' tools/scripts deploy go/rank/etc` 的结果**恰等于** {`tools/scripts/go_services.ps1`, `tools/scripts/k8s_deploy.ps1`, `deploy/k8s/manifests/go-svc/rank.yaml`, `go/rank/etc/rank.yaml`};`rg -l '\b9250\b' tools/scripts deploy go/rank/etc` 恰等于 {`tools/scripts/k8s_deploy.ps1`, `deploy/k8s/manifests/go-svc/rank.yaml`, `go/rank/etc/rank.yaml`}。多一个或少一个都算红(`rank-alerts.yaml` 注释引用端口时写"见 manifest",不写数字)。双 zone 本地栈起得来;`rank-smoke` 按 §8.2 R 系列通过 |
| **R3 客户端**(需授权) | R2b 冒烟通过 | 客户端仓 `gen_proto.ps1`、`gen_messageids.ps1`、`RankClient.cs`、窗口 + 入口 | ~5 | 客户端编译无 CS0246;EditMode 用例 |

- 每一批都只计手写文件,均低于 30;生成物只在 R1p 进 diff。若某批落码时超过估算 5 个以上,停下报告而不是继续堆。

---

## 8. 验证清单

Claude 不跑任何构建 / 测试(`AGENTS.md §10.1`),以下由 Gemini 执行。每条写清"怎么算过";⚠ 标的是**结构性不可能失败的假绿陷阱**。

### 8.1 单元 / 集成(R1、R2a)

| # | 用例 | 怎么算过 | 假绿陷阱 |
|---|---|---|---|
| T1 | 版本比较:同一代际先写 games=5 再写 games=3 | 第二次返回 0,ZSET 分数仍是 games=5 那次的 | ⚠ 若测试只写一次或两次分数相同,"没被覆盖"无法区分;两次必须用**不同分数** |
| T2 | 重放同一事件 | 返回 0,`rank_write_total{outcome="stale"}` +1 | — |
| T3 | 同分决胜 | 两人 rating 相同、updated 早的排前 | ⚠ ZREVRANGE 同分时按 member 字节序**倒序**(大的在前):若早达到者的 id 字节序更大,时间分量失效也照样排第一,测试恒绿。必须构造**早达到者的 id 字节序更小**(例如 `"10"` 对 `"9"`)〔2026-10-16 更正:原文写成"更大",是反的;`board_test.go` 按正确方向构造〕 |
| T3′ | 分数不变的再写一局 | 玩家 A 在 t1 达到 1500.00,玩家 B 在 t2>t1 达到 1500.00;A 再写一次**同分**快照(games+1、updated_at 为 t3>t2)→ A 的名次**不下降**(仍在 B 前),`lb:{rating}:v` 里 A 的 games 已更新 | ⚠ 只写一次测不出;必须有第三方 B 的时间夹在中间,否则名次不变也可能是巧合 |
| T4 | score 编码边界 | rating_centi = 2^21−1 且 sec = EPOCH 时解码回原值;2^21 被拒,`out_of_range` +1 | ⚠ 只测小数值时 float64 永远精确;必须测上界 |
| T4b | rating_centi 精确解析(match 侧) | `"0.29"`→29、`"1516.29"`→151629、`"1523.45"`→152345、`"0.15"`→15、`"1500.00"`→150000;非法串 → error、不发布 | ⚠ 用 1500.00 这类整数值永远测不出截断;必须用 x.29 / x.15 这类二进制不可精确表示的小数 |
| T5 | 分页越界 | **复用 `rank_page_test.go` 的溢出输入**(page=214748366/size=20、page=size=MaxUint32),**期望值按 §4.2 重写**:page=0 返回第 1 页;超过末页与溢出起点都返回末页,且响应 `page` 等于钳制后的值;空榜 page_count=1 | ⚠ 照抄公会测试的期望值(空页)会逼实现违反 §4.2 |
| T6 | self 未上榜 | `self.rank == 0`,`error_message` 为空,entries 正常 | ⚠ 若测试数据集里"自己"本来就在第一页,self 永远上榜;必须有一个**确定不在榜**的会话 |
| T7 | 无会话元数据 | 拦截器**放行** → `GetRankPage` 回 in-band `error_message.id == kInvalidParameter`,entries 为空,**不查 Redis**(Redis 替身调用计数断言为 0) | ⚠ 只断言错误码不断言"没查 Redis",先查后拒的实现也会绿 |
| T7b | 会话头无法解码 | gRPC `codes.Unauthenticated`,handler 未被调用(与 friend `session_test` 同口径) | — |
| T8 | 名字补全失败 | entries 照返回、name 为空、指标 +1 | ⚠ 若 mock 从不返回错误,恒绿;必须注入失败 |
| T9 | 键前缀 | 表驱动枚举 data 包**全部**键构造函数(另有一条断言"表长 == 构造函数个数",加新构造函数不进表就红),对每个结果断言 `HasPrefix(k, "lb:")`、`!HasPrefix(k, "guild_rank")`、`!HasPrefix(k, "match:")`、含 `{rating}` hash tag。**Codex 额外做一次变异验证**:临时把根前缀改成 `guild_rank:x` 跑一次,必须变红,再改回 | ⚠ 不做变异验证,无法证明断言真的在查前缀。**不要**尝试在 go/rank 里跑 guild `RebuildRanks`:`go/guild` 是独立 module 且在 `internal/` 下不可导入,它的数据层测试无 `GUILD_TEST_MYSQL_DSN` 一律 SKIP,而它只 SCAN `guild_rank:zone:*`,提供不了前缀断言之外的信息 |
| T10 | match 发布失败 + 续写重发 | 替身第一次返回 error → `ApplyBattleResult` 返回 error、标记仍 `applying`;替身改为成功后重试 → 每人收到快照,且:**games > 0 且等于 `HGET match:rating:{pid} games`**;**updated_at_ms 等于首次写入时的 `HGET updated_at_ms`**(不是重试时刻);rating_gen 等于 `HGET rating_gen` | ⚠ 只测"写成功就发布"时,`written=0` 路径的 games 字符串 → 0、时间戳取 now 两个 bug 都测不出;替身时钟必须让重试时刻与首次写入时刻不同 |
| T11 | Redis 集成测试 | 实际执行且 PASS | ⚠ **SKIP 不等于 PASS**:无 Redis 时集成测试会 SKIP,Gemini 报告必须列出 SKIP 数且为 0 才算过 |
| T12 | 代际重置(rank 侧) | 先写 (gen=G1, games=50, 分 X);再写 (gen=G2>G1, games=1, 分 Y≠X) → 返回 gen_reset、ZSET 分数为 Y、`gen_reset` +1;再来一条 (gen=G1, games=51) → stale | ⚠ 若 G2 事件的 games 也 >50,没有代际也会写进,测不出;新代际的 games 必须**小于**旧值 |
| T13 | rating_gen 建立(match 侧) | 首次写入后 `HGET rating_gen` 非空;第二局不变;`DEL` 该键后再写一局,新 rating_gen **大于**旧值(替身时钟推进);存量无 rating_gen 的 hash 写一局后补上 | — |

### 8.2 冒烟(R2b,robot `rank-smoke`)

**R 系列只在本地、路由服模式下验收**;K8s 默认 `GateRouterMode="0"`,rank 在 K8s 上对客户端不可达(§5.3),不能拿 K8s 当验收环境。
(2026-09-29 更正原因:K8s 默认已为 `"1"`(D75);rank 仍不可达,是因为尚未登记进 K8s 部署(无目录条目、无 manifest),见 §5.3 的更正。)

**双 zone 栈怎么起**:`start_game.ps1` 固定 `-Zone 1`,**不能**用它起双 zone。用 `$env:GATE_CLIENT_RPC_ROUTER = '1'` 后 `pwsh tools/scripts/dev_tools.ps1 -Command dev-start-zones -Zones 1,2`(每个 zone 经 `go_services.ps1 -Zone <N>` 派生 yaml / 端口,gate 从父 shell 继承路由模式)。`dev-start-zones` 不起 Java 网关,网关与基础设施按既有 friend 双 zone 冒烟的步骤起(确切步骤见 §9.2#5)。本地开关按 §5.4 改 `match_service.yaml` 为 `true`,跑完改回、不提交。

| # | 步骤 | 怎么算过 | 假绿陷阱 |
|---|---|---|---|
| R1 | 起双 zone 路由服模式栈,开关 `true`,让 ≥4 个账号打 ≥2 局 1V1 | `lb:{rating}:z` 的 ZCARD ≥ 4 | ⚠ **先断言榜非空**再做后续断言;空榜上"排序正确""无重复"全部天然成立 |
| R2 | zone 2 的账号拉一页 | 页里**包含 zone 1 账号的条目**,且该条目 `name` 非空、等于 zone 1 登录时的名字;冒烟前后 `rank_name_lookup_total{outcome="error"}` 没有增长 | ⚠ 只断言"两边看到同一张榜"恒绿:本地 RankRedis 回落共享库,两个 zone 的 rank 读的是同一个 ZSET。真正会跨 zone 出错的是名字补全(zone 2 的 rank 连 `dataservice.rpc.z2` 查 zone 1 玩家的名字),必须断言它 |
| R3 | 胜者名次高于负者 | 一局 1V1 后胜者 rating 高、名次在前 | ⚠ 三账号数据集下"某人不在前 2"的排除断言可能恒成立(friend 的教训);断言要写成**具体名次等于期望值** |
| R4 | self | 未打过排位的账号 `self.rank == 0`;打过的 `self.rank` 与在页中的位置一致 | — |
| R5 | 限频 | 1 秒内连发 6 次,第 6 次被 gate 拒 | ⚠ MessageLimiter 未填时默认 3 次也会拒,要确认拒绝发生在**第 6 次**而不是第 4 次 |
| R6 | 杀一个 rank 实例 | 另一实例接管消费,榜继续更新;路由服把读请求转给存活实例 | — |
| R7 | 端口 | 双 zone 下 rank 监听 51100 / 52100、指标 9250 / 10250(或 `Resolve-BindablePort` 上挪后的值,日志可见) | — |
| R8 | 开关 `false` | 选一个**已上榜**账号,记录 `HGET lb:{rating}:v <pid>` 与 `HGET match:rating:<pid> games`;开关翻 `false` 重启 match 后让它打一局;断言前者**不变**、后者 **+1** | ⚠ 断言 ZCARD 不变恒绿:R1 之后账号都已上榜,开关失效照样写榜时 ZCARD 也不变。必须比较**已上榜账号的版本值**,且前后 games 不同才能区分 |
| R9 | offset 重放恢复 | 记录 ZCARD = N;`DEL lb:{rating}:z lb:{rating}:v`;停 rank → 按 §3.5 重置 `rank-rating` 到 earliest → 起 rank;ZCARD 恢复到 N,且抽查一个账号的分数与 `match:rating` 一致 | ⚠ 若重置前没停消费者,重置命令会失败,但榜也可能被"下一局"慢慢补回看似成功;断言要在**不打新局**的前提下做 |

### 8.3 失败时保留

rank 与 match 的 stdout / stderr 摘要、`:9250/metrics` 与 `:9170/metrics` 快照、`lb:{rating}:v` 的 HLEN、Kafka 消费组 `rank-rating` 的 lag(`kafka-consumer-groups.sh --describe --group rank-rating`)。

---

## 9. 未核实项 / 拍板记录

### 9.1 拍板记录(2026-09-20,用户逐项确认,七项全部定稿)

| # | 问题 | 结论 | 连带影响 |
|---|---|---|---|
| 1 | §2 写分来源 (L-1) | **(a) match 发评分快照事件**。附属三项一并按推荐:发布开关 v1 默认 `false`;v1 不做 outbox;match 评分 hash 新增 `rating_gen` 代际字段(`HSETNX`,随快照下发) | R1 要改 `go/match`(约 10–11 个手写文件,§7);match 那批组队代码从未编译,R1 开工前先编译通过一次 |
| 2 | Redis 丢失后的恢复口径 (L-6) | **接受**:offset 重放恢复 7 天内打过排位的玩家,其余等他们下一局增量补回 | v1 不做 match 全量导出 gRPC,D-13 的两项待定不被触发 |
| 3 | 同分规则 (L-9) | **先达到该分者在前,名次连续**(由 L-10"分数不变时保留旧时间分量"实现) | 不提供"并列第 N";T3′ 必须落地 |
| 4 | K8s 私有 Redis 落点 (L-7) | **独立实例,`maxmemory-policy=noeviction`**,不暂借 `redis-match-cluster` | R2b 的 K8s 登记要多一个 Redis 实例(manifest + ConfigMap 的 `RankRedis` 段) |
| 5 | 新 topic 参数 (L-5 / L-20) | **`match-rating-snapshot`、3 分区、保留 7 天**,照 `match-results` 对齐 | 分区数上线后不可变;真要改走"代号 +1"换代(`deploy/k8s/README.md`「改分区数 = 代号 +1,绝不原地扩分区」)。7 天即 §3.5 的自动恢复窗口 |
| 6 | 客户端改仓授权 | **授权**(R3 的排行榜 UI,以及 R1p 时往客户端 `gen_proto.ps1` 收录 `rank.proto`) | "rank 的 proto-gen 与 friend 的待生成桩同一次跑"**已不可能**:friend 那次 proto-gen 在 2026-09-20 晚已经在进行,rank 的 proto 还没写。R1p 单独跑一次,届时客户端只多出 rank 的桩 |
| 7 | K8s 开关参数形态 (L-20) | **`k8s_deploy.ps1 -MatchRatingSnapshotPublish '0'|'1'`,默认 `'0'`** | 翻开 / 回滚都用同一个参数重跑部署,不改提交进仓的 yaml |

**开工闸门(与拍板无关,仍然成立)**:R1p 起的任何一批都**排在 friend 的全量 proto-gen 与编译通过之后**(`friend-handoff-20260920.md` §4.0 / §4.5:后续新服务都排在 friend 之后)。原因有二:① R1p 要改 `proto/` 并跑一次全量 proto-gen,与正在进行的 friend 那次混在一起会让两批的生成物无法分开验收;② R1 改 `go/match`,而 match 里组队那批代码从未编译过,叠加改动前要先有一次干净的编译基线。

### 9.2 未核实(落码前要自己核)

1. **friend 为什么登记了 C++ `nodeTypeNameMap` 与 `base_deploy_config.yaml` 前缀**:friend 只走路由服,依据未核到(是 gate 发现需要,还是为东西向预留)。若 gate 路由模式下的某条路径依赖它,rank 也要登记;本文 §5.3 暂定不登记。
2. **`IsGlobalPoolNodeType` 要不要加 `RankNodeService`**:只在 C++ 走通用选择路径时有影响,v1 无 C++ 调用方,未深入。
3. **`go_services.ps1` 多实例 `PortStride`**:侦察读到默认值 1;Windows 保留区只能靠 `Resolve-BindablePort` 兜底,不作保证。
4. **消费组初始 offset**:rank 新消费组从 `FirstOffset` 起,首次上线会回放 7 天内的全部快照(按版本比较幂等,结果正确),回放量未估。开关默认 `false` 时首次上线 topic 为空,不存在这个问题。
5. **双 zone 冒烟栈的完整步骤**:`dev-start-zones` 不起 Java 网关与基础设施;friend 双 zone 冒烟用的确切命令序列本文未核,R2b 写 rank-smoke 步骤时照它补全。

(原"通用服务不可用码未核实""rank 的 Tier / 是否进 `$optionalServices`""match 组队代码未编译"三条已在回修中定稿或并入 §7 前置,见 §10。)

### 9.3 文档不一致(本轮只列,不改)

- `docs/design/jubaozhai-market.md` J-7 写"17000–19999 留给 mail/chat/rank",`Tip.xlsx` 把 rank 钉在 **21000**;`docs/design/tip-code-axis.md` 约第 213 行又把 trade 列进移植预留。**以 `Tip.xlsx` 为准**(导表器输入)。
- 契约 §7 指标端口分工表缺 `9230 trade`,落码批补 `9250 rank` 时一并补。
- `friend-handoff §4.1` 记号段 tag "6 个",工作树里已是 7 个(帮会会话未提交的 `guild_asset_op`);rank 不开 tag,不受影响,但接手 mail 的人要注意。
- `PROGRESS.md:5361` 的"rank 51000/:9250"已被本文 L-17 取代(PROGRESS 只追加,不改旧条目)。

---

## 10. 评审记录

**做法**:2026-09-20 初稿后由三个视角(correctness / ops / feasibility)各自独立评审,共提交 **28 条**发现。回修人默认发现可能是错的,逐条对着磁盘取证(`go/match/internal/logic/rating.go` 的 Lua 与 `applyRatingDelta`、`go/shared/kafkautil/topic_init.go`、`deploy/k8s/README.md` 保留期一节、`tools/scripts/start_game.ps1` / `go_services.ps1` / `k8s_deploy.ps1`、`generated/code/proto/tip/common_error_tip.proto` 与 `go/shared/generated/tip/faults.go`、`go/guild/internal/data/rank_page_test.go`、`go/friend/internal/session/session.go`、`tools/merge_zone/`、`go/match/etc/match_service.yaml` 与 `deploy/docker-compose.yml`、`deploy/k8s/scene-manager-alerts.yaml`,并按词边界重跑端口 grep),成立的就地改正文。

**结果**:28 条**全部确认**,0 条整条驳回。其中 3 组是跨视角重复(#19 的三点分别与 #1、#2、#5 相同;#8/#16/#28 相同;#11/#23 相同),去掉 4 条重复后是 **24 个独立问题**。2 条是**部分采纳**(修法有误,按取证改写):

- #4 的"最低方案②:games 小于已存值记为 `regressed` 并告警" —— 不采纳。同一玩家两局由两个 match 实例并发入账时,后写的 games 可能先发布,"games 小于已存值"在正常路径上就会出现,无法与"match 丢键回退"区分,告警会持续误报。改为采纳推荐方案 `rating_gen`,由 `gen_reset` 这一可区分的 outcome 承担告警(§3.6 / §3.7⑥);最低方案①(运维同步清榜)与③(L-11 代价栏)采纳。
- #12 的告警① `time() - max(rank_last_consume_unixtime) > 900` —— 按原式会在深夜无排位、或 match 开关为 false 时误报(rank 看不到 match 的开关)。改为以"match 15 分钟内确实发布过"为前提。告警④原式 `max_over_time(max(rank_board_size)[1h])` 是 PromQL 语法错误,改为子查询 `[1h:1m]`。

**会让接手人做错事的更正**(照初稿落码会静默出错的几条):

1. **续写路径的 games 是字符串**:`ratingApplyScript` 幂等分支 `HGET games` 返回 bulk string,照 `arr[2].(int64)` 取会得到 0,唯一的补偿手段(续写重发)静默失效。现要求 Lua 两支都返回整数 + Go 侧双类型解析、0 即报错(§2.4、T10)。
2. **updated_at_ms 必须由 Lua 同源读出**,不能用 Go 的 `now`(续写时是重试时刻)或 `finished_at_ms`(§2.4、L-2、T10)。
3. **同分规则原写法实现的是"最近一局更早者在前"**:match 每局都无条件推进 `updated_at_ms`,分数不变也推进。现由 rank 写入 Lua 在分数不变时保留旧时间分量(§3.2 第 3 步、L-10、T3′)。
4. **match 评分键丢失后 games 回退,rank 会永久拒写该玩家**:新增 `rating_gen` 代际与字典序比较 + 清榜运维规则(§2.4、§3.2、§3.5、L-11、T12/T13)。
5. **rating_centi 不能 `uint32(f*100)` 截断**,`"0.29"` 会变 28(§2.4、T4b)。
6. **保留期只由 match 声明,rank Ensure 传 `RetentionMs: -1`**,否则保留期随重启顺序来回改写(§2.4、L-20、§5.2 README 表)。
7. **start_game.ps1 只加 `$services` 不会启动 rank**,必须三行都加(§5.2 #5)。
8. **R1 与 R2a 都被同一次 proto-gen 卡住**,拆出 R1p 契约批先行(§7)。
9. **测试不能照抄**:T5 期望值与公会分页相反;T7 无会话是拦截器放行 + in-band 码,不是"handler 前被拒";T9 不能在 go/rank 里跑 guild 重建;R2 / R8 原判据结构性恒绿(§8)。
10. **K8s 上 rank 默认对客户端不可达**(`GateRouterMode="0"`),不能拿 K8s 当验收环境(§5.3、§8.2)。(2026-09-29 更正原因:现为 rank 未登记进 K8s 部署,不再是路由模式默认值;K8s 默认已为 `"1"`)

其余已定稿:错误码 `kInvalidParameter`(1005,非故障)/ `kServiceUnavailable`(1003,故障)(§4.5);Tier = 1、进 `$optionalServices`(§5.2);K8s ConfigMap 形状补全(§5.2 #3);发布顺序不再依赖部署先后、开关改为 `k8s_deploy.ps1` 显式参数(§5.4);合服无关结论(§3.4);offset 重放恢复 runbook(§3.5、R9);告警文件(§3.7、L-21);事件删 `match_mode`、响应删 `server_now_ms`(§2.4、§4.2);R0 验收改为"§9.1 全部拍板";R2b 端口判据改为限定范围的精确集合;R1 / R2a 文件数按逐文件清单重估并拆分。

## 11. 2026-10-15 三仓调用链核对与既有帮会榜读取快照

本节记录 D-15 八域继续移植期间完成的已有帮会榜修复。通用榜的 §7 R1p/R1/R2 仍未落地；当前主仓没有 `go/leaderboard` 或 `go/rank`，Java 版没有 `game-leaderboard`。两版实际可达的是帮会榜：Go `GuildServer.GetGuildRank/GetGuildRankByGuild` → `GuildLogic` → `GuildRepo`；Java `GuildRankService` → `GuildRanks` → `RedissonGuildRankRedis`。读入口继续使用既有 27/52 消息号、本区归属及页长限制，不改 proto、生成物或写榜路径。

### 11.1 源仓能力与迁移边界

核对源仓 `xuanming-server@b1f6c1ebf4583b45a9370ad0522c64196dc792b2`：`services/runtime/leaderboard/cmd/leaderboard/main.go` 实际装配 Redis 实时榜、MySQL 结算、inventory 发奖与补扫；`internal/service/leaderboard.go` 提供七个 RPC。不过对非生成、非测试 Go 源码搜索 `NewLeaderboardServiceClient`、`SubmitScoreRequest{`、`SettleBoardRequest{` 未找到业务调用者，不能把 README 的 battle/DS 调用方描述当成已接通的写分来源。本仓仍须按 §2 由 match 发布带代次的评分快照，不能重新计算第二份 Elo。

源仓结算存在需要另批封闭的静态恢复窗口，未在本轮做运行复现，也未修改源仓：`internal/biz/leaderboard.go:SettleBoard` 依次独立调用 `ClaimSettlement`、`SaveSnapshot`、逐名次 `ClaimReward`；`internal/data/leaderboard_repo.go` 三者分别使用 `db.ExecContext`，没有同一个事务。若批次头写成后、快照或奖励意图写全前中止，同键重试会走 `AlreadySettled` 回放，补扫又只扫描已有 reward_log，缺失意图无法靠补扫生成。其后 Kafka 失败与 `Clear` 失败只告警，且读 Top-N 至清榜之间没有冻结写入口。未来奖励迁移必须先定义冻结榜及同 TiDB 事务内的快照、奖励意图、可靠事件；资产发放仍走现有唯一权威。

### 11.2 已有帮会榜的单次读取契约

Go 原实现 `GuildRepo.GetGuildRankPage` 分开执行 `ZCARD` 与 `ZREVRANGE WITHSCORES`，`GetGuildRank` 分开执行 `ZREVRANK` 与 `ZSCORE`。另一个连接可在两条命令间解散帮会或改分，使同一回包出现旧总数配新页、旧名次配新分，或把正常删榜误报为 `redis.Nil` 故障。源仓通用榜 `internal/data/board_store.go:Rank` 也有同类分段读取，不能直接作为更强的实现复用。

Java 版已有更完整的接缝：`game-guild/.../rank/RedissonGuildRankRedis.java` 的 `PAGE`、`RANK` 各用一段 Lua 同时读取相关字段。本批 Go 对齐此行为：每个脚本只传一个榜键，Redis Cluster 下天然同槽；页总数与本页、单帮名次与分数取自同一脚本快照。页码/页长按 uint64 计算起点，超大起点在调用范围查询前判空；缺榜、未上榜仍返回原来的空页/零值，同分顺序与 double 转 int64 语义保持。脚本不写键、不续 TTL，也不持有排行维护锁。Redis 是排行的派生缓存，这个读取快照不等于 SQL 与 Redis 跨存储强一致。

新增 `go/guild/internal/data/rank_read_snapshot_test.go` 在第一次成功的榜读取响应后，由独立连接立即删成员或改分，确定复现三种交错。默认使用 miniredis；设置 `GUILD_RANK_TEST_REDIS` 则走真实 Redis，所有榜键在测试传输边界映射到每例随机的 `guild-rank-it:{UUID}:rank`，只清理本例键，不使用 FLUSH。红回归在两种后端均实际得到三条失败；最终验证证据见 `build/guild-rank-read-20261015/`，完整命令与结果由本轮交付记录列出。

本批实际验证：Go 新增三条交错与既有全服/分区 16 个分页边界在 miniredis、真实 Redis `13379` 均通过，`internal/data` 全部默认测试、该包 build/vet 退出 0；Java 独立 HEAD 快照执行 `GuildRanksTest` 18 项及 `GuildRanksRedisIntegrationTest` 10 项，共 28/28、无跳过、10 reactor 成功。Java 排行生产和测试的七个文件与当前工作树按 UTF-8/LF 比对一致；该证据不覆盖并行配额改动。Go 整服测试及 Java 其他域的整合结果另按本轮进度记录，不能由这组局部证据推断。

## 2026-10-15 通用榜完整代次与奖励实施（进行中）

用户已授权完整榜与邮件奖励闭环；本节替代旧v1不发奖的实施范围，不把尚未运行的工作标绿。新协议源为proto/rank/{rank,rank_admin,rank_table}.proto。

SQL是榜代次、分数、写入游标、封榜快照与邮件奖励意图的权威；Redis只能作为可重建展示投影。内部生产者每个board/generation独占source_epoch及从1起无缺口cursor，batch写分与cursor收据同事务提交；重复cursor核完整请求摘要回放，跳号、混配、旧代次及未授权生产者拒绝。SET/SET_IF_HIGHER/INCREMENT只在该有序入口操作，不在rank重算Elo。

封榜先取得生产者源SQL中停止本代写的真实屏障及最终cursor；榜端只有committed_cursor等于最终cursor才可seal。seal、TopN静态快照、全部逐玩家邮件奖励意图必须同TiDB事务提交；重试回放同settlement，不从Redis重读名单，不以写一个批次头冒充结算完成。后台按reward_id幂等调用MailAdmin，邮件未持久接收时保留奖励意图。新一代使用新的generation，不删除旧榜模拟reset。

原仓SettleBoard（biz/leaderboard.go:242）按独立Exec写批次279、快照307、奖励意图383，且读榜至Clear331没有冻结；此恢复窗口不复制。旧设计的match快照出口允许末条丢失后靠下一局修复，只适用于派生展示，不能证明赛季奖励输入齐全。匹配代理负责评分SQL事务、可靠投榜outbox与源侧停代屏障，本模块负责生产者鉴权、游标、封榜与邮件奖励投递；两边共同验收才算完成。

客户端新增通用榜分页/本人及周围名次，服务器一份读快照返回页/总数/本人，换账号或连接后旧回包失效。当前仅协议源及实施设计已落；未生成、未编译、未测试。

## 2026-10-16 通用榜进程、封榜与邮件奖验收

`go/rank`（gRPC51100、node13）和Java `game-rank`（Triple20917、group rank）已提供实际独立进程、内部生产者接口及客户端分页/周围名次入口。共享客户端契约来自主仓proto；Java拥有独立领域表和按命名空间配置的全局TiDB库。两版均固定强读、悲观事务及会话门禁，不从Redis或当前展示列表决定奖励归属。

每个榜/代次固定producer、source_epoch和连续source_cursor；批次分数与完整摘要收据同事务。重复游标核同一内容，缺口与变更重放拒绝。SET、SET_IF_HIGHER和INCREMENT保留确定的同分顺序（先达成时间、再实体ID），溢出拒绝。分页、总数、本人和榜状态读取同一SQL快照，空period/generation可查最新可见代次。

来源停止本代写后提供最终cursor；榜端确认全部游标到齐，原子写封榜状态、TopN静态快照及所有邮件奖励意图。奖励意图通过独立租约工作器按固定reward_id投递MailAdmin，传输结局未知仍用原载荷和原ID重投；不直接争用SYSTEM_CREDIT。奖励邮件的到期时间由封榜意图时间固定，重投不会延长它或改变摘要。隐藏一代只隐藏入口，不删除未投奖励、收据或封榜快照。

真实TiDB回归：Go榜2/2；Java榜4/4，覆盖双实例同cursor只增一次、改载荷/跳号/未到最终cursor拒绝、封榜后拒写、快照/发奖意图故障整事务回滚、worker重启保留邮件幂等键、隐藏代次不丢奖励。Java同时验证每个实际物理连接的TiDB强读会话；两个JAR真实启动及客户端RankClient3/3证据见 `build/mail-rank-complete-20261015/`。来源侧评分SQL/outbox/停写屏障由匹配域实现，整链部署和跨区故障验收仍须与其合并验证；本节不代替该证据，也不宣称容量结论。

### 2026-10-17 来源至奖励邮件的整链验收（本地验收完成）

本批验证职责是把匹配域唯一的SQL评分与投榜outbox，经真实生产者鉴权及连续游标送入通用榜，源侧停代后封榜，再由奖励工作器调用实际MailAdmin RPC，最终从邮箱权威列表核对邮件。两版使用各自随机隔离的TiDB库与本机RPC端口，不复制Elo、榜排序、发件规则，不通过手工写入成功终态替代生产入口。

重点注入邮件事务已经提交、调用方却未收到回复的UNKNOWN窗口；重新创建工作器并重投原reward_id和原载荷后，只能保留一封邮件及原幂等收据。两版均已实际验证缺口游标不能封榜、停代后迟到评分整事务回滚、重复评分/投榜/封榜不增加奖励；恢复后原奖励、附件、正文摘要及到期时间保持，权威玩家列表仅一封原mail_id。

Go使用mail、rank实际仓储和服务的独立gRPC测试进程，由match的真实评分/outbox调用；排行榜进程退出后以同库重启，重投仍回原settlement及原邮件。3个测试程序编译及相关包vet全部exit0，真实TiDB整链1/1、11.74秒、0失败/跳过，629份Go及模块输入SHA未变。Java经真实Triple RankProvider/MailProvider及玩家分发入口，重建仓储和工作器后同样恢复；集成profile的clean test为14个reactor成功、整链1/1；默认profile的clean verify为9个reactor成功、原榜真TiDB4/4，0失败/错误/跳过，2324份输入SHA一致。Java仅重建对象，未执行完整JVM进程重启；Dubbo实际anyhost监听且客户端被改为本机网卡地址，不能称为严格回环或跨主机验收。两版只新增测试及Java隔离测试profile，未改生产业务逻辑。

汇总证据为 `build/rank-mail-chain-20261017/two-version-rank-mail-chain-proof-20261017.json`（SHA256 `0A5BC76B3DC3F6AB0B6EF562A42C3DB7D1B69AD7C21D4F7DCB2CAC1BCD4EB644`），关联Go、Java最终proof、原失败日志和清理记录；20个来源/产物/日志/XML文件已复核摘要。Go首次子进程AccessDenied发生在业务调用前，原EXE纯启动探针成功后单次重跑通过，未改安全配置；Java两次新增测试配置/编译错误修正后才重跑，未跳测试。自身随机数据库、Go夹具进程和JavaRPC端口已清理，未清共享数据。

验收到奖励邮件持久可见为止；附件领取仍走scene资产与SQL证据链，不能把生成奖励邮件等同于资产到账。Go独立进程是装配生产RPC/仓储及Worker.Tick的测试夹具，并非完整成品main、注册中心、真实gate或战斗Kafka全进程链；该整链的奖励样本为货币，未覆盖物品奖励全链。客户端沿用既有协议及UI，本批无契约变化且未新跑Unity；个人到账SQL收据、归属与父快照围栏、跨区真实故障和容量不由本节替代。

### 2026-11-05 奖励邮件过期写定、放弃终态与人工重投(已落码,未编译,需先重新生成协议)

**问题**(第二轮数据审计 r2-mail#2、一致性核对 social-global#2):工作器按 `created_ms + 30 天` 现算过期时刻,与邮件可配的 `Mail.MaxPersonalMailTtlDays` 不联动,调小有效期时奖励被判非法、按分钟级无上限重投;收件箱一直满到过期,奖励永远停在待投,没有终态,重投也没有次数上限(AGENTS §11.3)。

**改法**:

- 过期时刻在封榜事务里写定:`rank_mail_reward.expire_ms`(`proto/rank/rank_table.proto` 新列)= 封榜时刻 + min(30 天, `MailMaxPersonalMailTtlDays` 天)。每次重投原样带上,请求号是 reward_id、标题正文是常量,载荷摘要不变,封榜后改配置不影响已写的行。邮件按「过期 − 发件时刻 ≤ 有效期」校验,发件不早于封榜,所以两边配置同值就不会被判超长。
- rank 读不到邮件配置:`go/rank/etc/rank.yaml` 显式写 `MailMaxPersonalMailTtlDays`(必填),与 `go/mail/etc/mail.yaml` 的 `Mail.MaxPersonalMailTtlDays` 同值。加载配置与启动入口按邮件的允许范围 1~365 校验,越界拒启;`go/rank/config_test.go` 核对两份源配置相等(K8s 两份 ConfigMap 由这两份源配置生成,不改这两个键)。
- **发布检查**:改邮件有效期时两边同批改。调小有效期后,已封榜且剩余窗口长于新有效期的奖励会被邮件判参数非法,按下面的拒收规则重投,窗口缩进新有效期后照常投出。
- 状态 `status`:1 待投、2 已投、3 放弃(终态,取值在 `go/rank/internal/data/rewards.go`)。去向由 `go/rank/internal/reward/policy.go` 的 `nextStep` 与 `sendDeferredTo` 决定:
  - **截止点**(2026-11-06 评审跟进):发件时剩余可领时长不得少于 `data.MinRewardMailClaimWindow` = 24 小时(一个日常登录周期,每天上线一次的玩家也来得及领);截止点 = 过期时刻 − 24 小时,截止点那一刻(含)还能发。原来只靠邮件拒收 `expire_ms <= now`,过期前几分钟那一投会生成一封马上过期、玩家领不到的邮件,却被记成已投,奖励静默丢失。
  - **过了截止点不发件,也不直接放弃**:之前的尝试可能已经写了邮件(结果未知;或上一个领租约的副本发出请求后崩溃,行上不留痕迹),行上又记不下上一次是不是结果未知,当场放弃会让人工补发重复发奖。所以一律推迟到**过期后 1 小时的判重探询**(推迟不计尝试次数):用原请求再发一次,过期以后邮件对同一请求只会回原邮件(判重先于一切校验;那封信发出时剩余不少于 24 小时,记已投)或明确拒收(邮件确认没有这封信,转放弃),不会新建。晚 1 小时是为了盖住 rank 与邮件两边的时钟偏差;奖励此时已不可领,晚一点探询不影响结局。
  - 投到(含判重回原邮件)→ 已投。
  - 结果未知(传输失败、没有回包、成功码却没有 mail_id、邮件回故障码或码表外的码)→ 留在待投,1 秒起翻倍、60 秒封顶,下次尝试落在截止点与探询之间的挪到探询时刻;**不因过期或次数转终态**:邮件可能已提交,放弃会把可能已到账的奖励记成没发;探询时邮件对同一请求只会回原邮件或明确拒收,重投必然收敛。
  - 明确拒收(tip 码表的业务拒绝:收件箱满、参数非法含已过期、同请求号不同载荷等)→ 过期后的探询被拒,或本次已是第 50000 次(`MaxAttempts`,计全部尝试),转放弃;截止点之前 1 分钟起翻倍、1 小时封顶,下次尝试不晚于截止点;截止点之后的拒收(截止点那一刻发出的一投)推迟到探询。上限必须大于发件期内可能的最多次数:29 天发件期里即使全程按结果未知最快的节奏(60 秒一次)重投也只有约 41765 次,所以上限只在时钟或数据异常时才会先于截止点到达(2026-11-06 评审修正:原为 2000,邮件结果未知连续约 33 小时后的第一次拒收就会把还能领几十天的奖励提前放弃;回归 `TestAttemptCapNeverPreemptsExpiryWithinRewardWindow`)。
  - 封榜原件损坏(附件解不开、缺 `expire_ms`)→ 不发信,按明确拒收处理;缺 `expire_ms` 没有可投窗口,直接放弃。
  - 于是「放弃」只有两种来历:过期后的探询被邮件确认没有这封信,或次数到顶。
- 窗口下限:可投窗口不短于 2 天(截止点之前至少留出与最短可领时长等长的发件期),`MailMaxPersonalMailTtlDays` 配成 1 时 `RewardMailWindow` 拒启。
- 观测:`rank_reward_dispatch_total{outcome="abandoned"}` 预建 0 值序列;`deploy/k8s/rank-alerts.yaml` 新增 `RankRewardAbandoned`(warning,出现即报);日志 `[rank] mail reward abandoned, needs manual follow-up: reward_id=… last_outcome=…`。截止点之后推迟不发件计 `outcome="rejected"`,日志 `[rank] mail reward has less than the minimum claim window left, not sending; duplicate check after expiry: reward_id=… check_at_ms=…`(错误级,比放弃早约 25 小时)。
- 回归:`policy_test.go` 的 `TestSendDeferredToBlocksOnlyBetweenCutoffAndExpiryCheck`、`TestNextStepBoundsRejectionRetriesByExpiryAndAttempts`;`worker_test.go` 的 `TestWorkerNeverSendsWithLessThanMinimumClaimWindowLeft`、`TestWorkerDefersRowFoundPastCutoffUntilExpiryCheck`、`TestWorkerRetriesBoxFullWithBackoffUntilExpiryThenAbandons`(业务时钟手拨,不读墙钟)。

**人工处理**(运维;2026-11-06 改,原步骤按「未过期 / 已过期」分,没有先核对邮件是否已存在):

1. 查放弃的行:`SELECT reward_id,settlement_id,player_id,attempts,expire_ms,updated_ms FROM rank_mail_reward WHERE status=3`;原因看同 reward_id 那条 abandoned 日志的 `last_outcome`。
2. **先在邮件库核对这个请求号有没有邮件**:`SELECT mail_id,owner_player_id,request_hash,expire_ms FROM mail_message WHERE sender_kind=3 AND request_id=<reward_id>`。邮件行过 `expire_ms + RetentionDays` 会被清理,核对要在清理之前做。经过期后探询才放弃的行按设计这里没有;次数到顶放弃的,或探询与在途请求交错的极端情形,可能已有。
   - 有一行、收件人是这名玩家:奖励其实已经到账。执行第 3 步改回待投,工作器用原 reward_id、原载荷重投,邮件判重回原邮件,记为已投(过了截止点的,等过期后探询时认领)。**不要另发补偿**。
   - 有一行但收件人或载荷对不上(重投会回 `kMailRequestConflict`,即同请求号不同载荷):不要改回待投(只会再次放弃),人工核对那封邮件的来源与附件,上报负责人。
   - 没有:剩余可领时长(`expire_ms` 减当前毫秒)不少于 24 小时的(只会是次数到顶),先处理原因(如收件箱满)再执行第 3 步;不足 24 小时的(通常如此)原意图投不出了,走第 4 步补偿。
3. 改回待投:`UPDATE rank_mail_reward SET status=1,attempts=0,next_attempt_ms=0,lease_until_ms=0 WHERE reward_id=? AND status=3`。载荷与写定的过期时刻都不动,邮件按 (sender_kind, request_id) 判重、核全文摘要,不会重复发;剩余不足 24 小时的,工作器照样不发件,等过期后探询。这条语句与 `go/rank/internal/data/repo_integration_test.go` 的 `requeueAbandonedRewardSQL` 一字不差,由 `TestTiDBRewardIntentFixesMailExpireAndAbandonIsTerminal` 覆盖。
4. 补偿:`mailadmin personal` 带附件,显式给**新的** `-request-id` 与 `-expire-ms`(不复用 reward_id;mailadmin 的 sender_kind 是 1,与 rank 的 3 判重互不相干,所以第 2 步是防重复发的唯一闸门),补偿的请求号记进工单,放弃的行保持 status=3 作为记录。补偿命令结果未知时按 mailadmin 打印的重试命令原样重跑。

**残余**:结果未知不设终态,邮件长期不可达时待投奖励按 60 秒一次重投,靠 `RankRewardDispatchFailing` / `RankRewardOverdue` 发现;rank 停摆超过过期后 `RetentionDays` 才探询时,邮件行可能已被清理,判重查不到,已到账的也会记成放弃,第 2 步同样查不到,需要按邮件 sweep 日志核对;人工处理暂为文档化 SQL,没有 RankAdmin 接口或 CLI。

**Java 版**:`game-rank` 的 `RankRewardWorker` 仍按 `created + 30 天` 发、任何未投到的结果 2 秒后重投,没有终态和次数上限,也没有最短可领时长(过期前最后一投同样会生成领不到的邮件,2026-11-06 只读核对),待做;Java 邮件有效期写死 30 天,过期联动的问题在 Java 不存在。

**验证**(交 Gemini):与本文末「2026-11-05 名次读写走索引」节同一次 `proto-gen-run`,然后 `cd go/rank && go build ./... && go vet ./... && go test ./...`;真库设 `MAIL_RANK_TEST_TIDB` 跑 `go test ./internal/data/ -run 'TestTiDB' -count=1`。

> 以下 R2b 记录保留旧 Redis/Kafka 榜的运维设计与验证历史；现役运行时为上面的 SQL 权威榜、封榜及邮件奖励链，不重新启用第二个评分写者。

## 12. 落码记录(2026-10-16,Claude;Go 未编译、未跑任何 Go 测试)

§11 写的"主仓没有 `go/rank`"到本节为止已不成立:R1p、R1、R2a 三批在分支 `feat/rank-r1` 上落码,合入 main 的提交号见 `docs/PROGRESS.md` 同日条目。
R2b(部署登记、`rank-smoke`、告警文件、MessageLimiter)与 R3(客户端)在各自的分支上(见 §12.5),**不随本批进 main**,所以合入后 rank 不在任何服务目录里,
`dev.bat` 的一键起服与 K8s 部署都不会碰它;`go/rank` 在 CI 排除清单里(要等 proto-gen 产物 `go/proto/rank` 入库)。

**Java 版(AGENTS §12)**:待做。`rank.proto` 是客户端可见契约,两版要同批对齐;本机没有 Java 仓(`D:\luyuan\xuanming-server-mmo` 不存在)〔2026-12-08 更正:Java 仓即 `luyuan-java/xuanming-server-mmo`(AGENTS §9 按 GitHub 地址定位,不写死盘符)〕,
`PARITY.md` 未登记,交由 Java 版负责人按本节与 §4 的协议对齐。

### 12.1 R1p 契约批

- `proto/rank/rank.proto`(新,形状照 §4.2,`RankBoard` 不预留 GUILD,L-15);`proto/contracts/kafka/match_event.proto` 加 `PlayerRatingSnapshotEvent`(字段照 §2.4)。
- `tools/proto_generator/protogen/etc/proto_gen.yaml` 与 `proto_gen.no-unity.yaml` 各加同样的 `rank:` domain_meta 块(只写 Go outputs,照 friend / mail);
  team 块的客户端门禁注释改成"五行"(加 `proto/rank/rank.proto`)。
- `tools/scripts/rank_postgen.py`(新):`verify` / `register-cpp` / `vendor-robot` / `all`,复用 `mail_postgen.py` 的通用机制,只描述 rank 的产物清单;
  `tools/scripts/dev_tools.ps1` 的 `$ProtoGenPostHooks` 加 rank 一条,`proto-gen-run` 成功后自动跑 `register-cpp` 与 `vendor-robot`(幂等)。
- **只对 `match_event.proto` 做了一次窄面 protoc 重生成**(R1 的 match 代码要用新事件类型,而 go/match 在服务目录里、不能等全量 proto-gen):
  先用未改动的 proto 重生成一遍,确认与库里的产物逐字节一致,再生成新版本。产物:`go/proto/contracts/kafka/match_event.pb.go`、C++ 的
  `match_event.pb.{cc,h}`,以及三份暂存副本(`generated/proto/_unified`、`db`、`login` 下的 `match_event.proto`,三份只差 `go_package`)。
  **rank 自己的产物**(`go/proto/rank`、消息号、gate 白名单与路由表、robot / Unity 桩)**必须出自一次全量 proto-gen**,归构建方(§12.4)。

### 12.2 R1 match 出口

- `go/match/internal/logic/rating.go`:`ratingApplyScript` 两条分支统一返回 `{written, rating, games, updated_at_ms, rating_gen}`,开头 `HSETNX rating_gen`,
  续写分支 `tonumber(HGET)`;`applyRatingDelta(..., strictSnapshot bool)` 返回 `ratingSnapshot`(rating_centi 按十进制字符串精确解析,games 双类型解析且拒 0);
  `ratingSnapshotPublishFn` 接缝;全员写完之后、`Setex(appliedKey, done)` 之前一次批量发布,发布失败返回 error、标记保持 applying。
- `go/match/internal/kafka/rating_snapshot.go`(新):消息构造(key = player_id 十进制串,value 是事件本体)、一次批量写(`SnapshotWriter` 接口)、
  `EnsureRatingSnapshotTopic`(带显式保留期);参数守卫用哨兵错误(`ErrNoSnapshotWriter` / `ErrNoSnapshotBrokers` / `ErrInvalidSnapshotTopicSpec`)。
- `go/match/internal/metrics/metrics.go`:`match_rating_snapshot_publish_total{outcome}`(按消息条数计)。
- `go/match/internal/config/config.go`:`RatingSnapshotPublishEnabled`(默认 false)、`RatingSnapshotTopic`、`RatingSnapshotTopicPartitions`、
  `RatingSnapshotRetentionHours`;`Validate` 先调内嵌 `RpcServerConf.Validate`(本方法会遮蔽它)。`go/match/etc/match_service.yaml` 同名四键。
- `go/match/match_service.go`:`RatingEnabled=true` 时不论开关都声明快照 topic;开关打开时,结果消费者必须在 topic 声明成功**之后**才起
  (共享 writer 开着 `AllowAutoTopicCreation`,声明失败期间发布会让 broker 按默认分区数自动建 topic,永久破坏 3 分区契约);两步串成一步、30s 后台重试。
  (2026-12-11 起共享 writer 与 broker 都不自动建,声明失败期间的发布改为直接失败;「先声明再起」的顺序照旧。)
- K8s:`k8s_deploy.ps1 -MatchRatingSnapshotPublish 0|1`(不粘滞,缺省 "0"),取值写进 match Pod 模板注解 `mmorpg.io/rating-snapshot-publish`
  (翻值必然滚动 match;ConfigMap 只在启动时读);本次不部署全局 Go 服务却显式传它时告警。`dev_tools.ps1` 的 k8s-infra-up / k8s-all-up 同名参数透传。
  `deploy/k8s/README.md` 保留期表加一行 + 新小节「排行榜评分快照开关」;契约测试与客户端入口契约测试相应补断言。
- 测试:`rating_snapshot_test.go`(logic,miniredis + 替身,不连 Kafka:T4b、T10、T13、部分写入不发布、开关两态)、`kafka/rating_snapshot_test.go`、
  `config/config_test.go`(新,含"conf.Load 会调 Validate")。

**与本文设计的偏差**:

1. **`strictSnapshot`**:开关关闭时快照字段解析失败只记日志、评分入账照旧(**入账路径**与 R1 之前一致,§2.4"开关 false 时行为与旧版逐字一致"指的是这条路径;
   进程层面仍有两处不同:`rating_gen` 字段照常补写,快照 topic 照常在后台声明);
   开关打开时解析失败返回 error、走重试,不发布半截快照。
2. **topic 声明与结果消费者的先后**(§2.4 只写了"两边都 Ensure"):见上面 `match_service.go` 一条,R1 评审时补上。
3. **K8s 开关进 Pod 模板注解**(§5.4 只写了参数):只改 ConfigMap 时 apply 是 no-op、match 不滚动,开关 / 回滚都不生效。
   - **开关关闭时快照 topic 只在后台声明**(复审补):不在 gRPC 起服之前同步试 —— Kafka 建得了连却不回包时一次 admin 调用最坏几十秒,叠在结果消费者的
     启动之后会把起服推迟一倍、被 liveness 杀掉;开关关着时没有任何东西等这个 topic。开关打开时仍同步先声明(防 broker 自动建错分区)。

### 12.3 R2a rank 服务(读 + 写)

`go/rank/` 全部新建:`go.mod` / `go.sum`(起步取自 go/mail 去掉 MySQL 一支,构建方 tidy 收敛)、`etc/rank.yaml`、`rank.go` + `rank_test.go`、
`internal/{config,constants,session,lifecycle,data,metrics,logic,kafka,svc,server}`。

- **读**:`GetRankPage` = 会话取"我"(D-9)→ 榜类型校验 → 页码 / 页长钳制(0→1、0→20、>50→50)→ 一条只读 Lua(ZCARD + ZREVRANGE + HMGET 版本 + ZREVRANK + ZSCORE,
  越界钳到末页)→ 一页 + self 一次 `BatchGetPlayerName`(800ms,fail-open,`rank_name_lookup_total`)。无会话 / 未知榜 → kInvalidParameter 且**不查 Redis**;
  读榜失败 → kServiceUnavailable(fault)。拦截器链 grpcstats → killswitch → session → serverbase,三个守链测试 + 坏会话头 + NodeInfo + 横幅。
- **写**:`internal/kafka` 消费 `match-rating-snapshot`(组 `rank-rating`,新组从最早;`EnsureTopics` 传 `RetentionMs: -1`,只校验分区)。写 Lua 按 (rating_gen, games)
  字典序取新;同代际同分不改时间分量;代际变大覆盖(gen_reset)。终态分类:写入 / stale / gen_reset 提交;反序列化失败、快照非法、越界、单个玩家的版本值被手写坏
  → 永久错误,计数、跳过并提交;其余写错误(RankRedis 不可达、整键类型错)→ 指数退避(200ms 起,封顶 30s)无限重试、不跳过,停机打断时不提交。
  Kafka 起不来时降级为告警 + 30s 后台重试,读路径照常服务。
- **存储**:`RankRedis`(独立句柄)没配时回落共享库并 WARN(§3.5,线上必须独立 noeviction 实例);键 `lb:{rating}:z` / `lb:{rating}:v`;
  score = rating_centi << 32 + (2^32 − 1 − (秒 − snowflake.Epoch)),上限 2^53 − 1。
- **指标**:§3.6 全表;`rank_board_size` 每副本 30s 采样一次,**刻意不预建 0 值**(单副本重启时先报 0 会让 RankBoardShrunk 误报)。

**与本文设计的偏差**:

4. **文件布局**:§7 列的 `internal/data/read.go` / `write.go` 合成了 `board.go`(读写两段 Lua 共用键与解码),`get_rank_page_test.go` 之外另有
   `consumer_test.go`;`internal/svc` 与 `internal/kafka` 是 §7 没列但必需的装配 / 消费包。
5. **永久错误多了"版本值被手写坏"一类**(`data.ErrMalformedVersion`):只坏一个成员时跳过,不卡整个分区;整键类型错(WRONGTYPE)不归这类,卡住等人修。
6. **瞬时写错误不跳过**(match 的结果消费者是重试 3 次后跳过):投影消费者跳过 = 这条快照要等该玩家下一局才自愈,而 Redis 宕机期间每条都会被跳过;
   卡住由 RankConsumerStalled 告警兜着。
7. **`rank_write_total` 多两档 `invalid` / `malformed_version`**(§3.6 原表没有):反序列化失败与快照字段为 0 记 `invalid`;某个玩家的版本值被手写坏记
   `malformed_version`(2026-10-17 复审改:原先记 `error`,与瞬时写失败混在一起,告警分不出"跳过了一条"与"Redis 一直写不进")。三类永久跳过由告警 ②b
   出现一次就报(跳过会推进 `rank_last_consume_unixtime`,只靠告警①看不见),瞬时的 `error` 由告警②持续 10 分钟才报。
8. **gen_reset 一律按新代际的时刻重写时间分量**(§3.2 第 3 步原文没限定"同代际"):旧代际的"达到时刻"属于评分键丢失前的历史,新代际从这一刻重新算。
9. **停机时有上限地等消费 goroutine 离组**(复审补):不等的话进程先退出、broker 收不到离组,其余副本要等会话超时(30s)才接管分区。
   上限取 min(4s, 从开始收尾算起的截止点 − 当前),截止点 = HardTimeout − FinishTimeout − 2s:消费者从 ctx 取消起就与注销、排空并行退出,
   前两步用满时 wait 不再阻塞,串行最坏仍在 24s 硬截止之内(`consumer_handle_test.go` 钉住)。后台重试在声明 topic 期间遇上停机时不再建 reader 入组
   (admin 调用不认 ctx;建 reader 会立刻 JoinGroup、触发全组再均衡)。
10. **`rank_last_consume_unixtime` 在消费循环启动时先写一次**(2026-10-17 复审补,照 mail 的 sweep 指标):不写的话新进程在第一条消息之前一直是 0,
   安静期里滚动发布一次(两个副本都换掉),`max()` 就从 0 起算,告警①在 match 15 分钟内发过快照时误报 critical;写了之后,起来就卡住或一直没起来的
   消费者照样在 15 分钟后被报出来。

**本批实际跑过的**(Claude 执行,如实):全部 `.go` 过 gofmt;改动的 `.ps1` 过 `Parser::ParseFile`;`rank_postgen.py` 在 scratchpad 的仿真目录里连跑两次
(第二次零改动,幂等);`match_event.proto` 窄面重生成前的基线逐字节一致。变基到 `1af63ad54c`(邮件启用链合入后)之后重跑:
`k8s_deploy_contract.tests.ps1` 178/178 全过(主干 177 条 + 本批的快照开关 1 条);`k8s_client_entry_contract.tests.ps1` 102 条中 92 过,
失败的 10 条在同一提交 `1af63ad54c` 的干净检出上逐条相同(gate 入口 / nodePort / Ingress 与 dev_tools 透传 DbConsumerGroup,既有,与本批无关)。
**Go(go/match、go/rank)一行未编译、未跑任何 Go 测试**。

### 12.4 给构建方的顺序(前一步不过不做下一步)

1. **一次全量 proto-gen**(先 `proto-gen-build` 再 `proto-gen-run`;与邮件 M1 的 proto-gen 可以是同一次):生成后钩子自动跑
   `rank_postgen.py register-cpp` / `vendor-robot`;再手动 `python tools/scripts/rank_postgen.py verify`,必须全过(恰好 1 个 rank 消息号、路由表 1 条
   `RankNodeService` 客户端协议、`PlayerRatingSnapshotEvent` 有事件号)。核对 `match_event.pb.go` 与本批窄面生成的版本逐字节相同。提交全部产物。
2. `cd go/match; go vet ./... ; go build ./... ; go test -count=1 ./...`(T4b、T10、T13 与 config 用例;SKIP 数必须为 0)。
3. `cd go/rank; go mod tidy; go vet ./... ; go build ./... ; go test -count=1 ./...`(T1–T9、T11、T12 与消费者 / 读路径 / 配置 / 守链用例;miniredis,不连外部依赖)。
   tidy 后直接依赖块里不应出现 `github.com/redis/go-redis/v9`。都过了之后删掉 `.github/workflows/go-modules-ci.yml` 里 `go/rank` 那条排除。
4. 脚本测试(仓库根目录):`k8s_deploy_contract.tests.ps1`(match 开关注解、ConfigMap)、`k8s_client_entry_contract.tests.ps1`(dev_tools 透传);
   通过标准:除 §12.3 末尾"本批实际跑过的"登记的既有失败外全绿。
5. R2b 之前不要把 rank 写进任何服务目录(那是 R2b 的事,届时照邮件 M1d 的两提交做法)。

失败时保留:proto-gen 输出与 `git status`;`go test -v` 全文;`rank_postgen.py verify` 输出。

### 12.5 R2b / R3:在分支上,等 proto-gen 之后合入

〔2026-10-17 更新:proto-gen 已由构建方完成(`5778ccae92`),R2b 与 R3 均已合入 main,见 §12.6 的合入记录。〕

与邮件 M1d 同一做法(`docs/design/mail-system.md` §12.3「为什么拆成两个提交」):rank 一旦写进 `go_services.ps1` / `go_svc_image.ps1` / `k8s_deploy.ps1`
的服务目录,所有不带 `-Services` 的一键构建都会编 `go/rank`,而它在 `go/proto/rank` 入库之前一定编不过;客户端的 `RankClient` 引用的
`MessageIds.GetRankPage` 也要等服务端 proto-gen 之后由 `gen_messageids.ps1` 生成。所以:

- **服务端分支 `feat/rank-r2b-enable`**:服务目录登记(本机 / 镜像 / K8s 全局池 + 专用 noeviction Redis `redis-rank`)、`deploy/k8s/manifests/go-svc/rank.yaml`、
  `deploy/k8s/manifests/infra/redis-rank.yaml`、`deploy/k8s/rank-alerts.yaml`、`start_game.ps1`、robot `rank-smoke`(场景 + 配置 + 模式登记)、
  `tools/scripts/rank_xlsx_patch.py`(MessageLimiter 5 次 / 秒,proto-gen 之后跑)、契约测试、README / AGENTS、CI 收回 `go/rank` 排除条目。
  文件清单、合入顺序与验证命令随该分支的提交写在本节之后的 §12.6。
- **客户端分支 `feat/rank-r3`**(客户端仓):第一个提交只收录 `rank.proto` 并生成 `Rank.cs`(服务端 main 有 `proto/rank/rank.proto` 之后即可合入客户端 main);
  第二个提交是 `gen_messageids.ps1` 白名单、`RankClient`、论剑榜窗口与入口(左栏 `论剑榜 [K]`)、EditMode 测试,要等服务端 proto-gen 之后
  重跑 `gen_messageids.ps1` 生成 `MessageIds.GetRankPage` 再合入。
  〔2026-10-17 更新:两个提交都已合入客户端 main(`ca8ee046`;第二个提交补上 gen_messageids 生成的常量后以 `04012dd3` 合入)。评审后入口挪到左栏帮会入口右侧
  (左栏 y 288–468 是任务追踪面板),客户端按 gate 的整秒限流窗口本地节流(0.4s 间隔、2.5s 内最多 5 次,同 TeamClient),被限频(1008)时退避、不自动重试。〕

### 12.6 R2b 部署登记(2026-10-17 合入 main;robot 未编译、rank-smoke 未跑)

**改了什么**:

- 本机:`go_services.ps1` 目录条目(Tier 1,`AllowMultiInstance`;双 zone 时两份 rank 同属一个消费组、写同一个共享 Redis,分摊分区);
  `go_svc_image.ps1` 镜像条目 `mmorpg-rank`(只有 replace proto / shared,不改 Dockerfile);`start_game.ps1` 可选服务(只在缺 exe 时跳过,零 MySQL 没有库预检;
  不是命令主题生产者,不进 `Test-UsesKafkaCommandContract`)、单独启动行。
- K8s:`manifests/go-svc/rank.yaml`(2 副本滚动 + PDB + 反亲和 + POD_IP)、`manifests/infra/redis-rank.yaml`(专用 noeviction + AOF,§3.5;复用可选 Secret `redis-auth`,
  不写 PDB)、`rank-alerts.yaml`(§3.7 七条,含 2026-10-17 拆出的 ②b `RankWriteSkipped`);`k8s_deploy.ps1`:目录条目(`Global`,无 MigrateJob)、路由服预算表 `RankNodeService`、ConfigMap 生成器
  (值镜像 `go/rank/etc/rank.yaml`,staging / prod 固定 `Mode: pro`;**只写 `RankRedis` 不写共享 Redis 段**;快照 topic 名与分区数和 `match_service.yaml` 不一致即拒绝部署)、
  基础设施清单加 `redis-rank.yaml`(排在共享 Redis 之后)、Redis 连接总账注明 rank 不连共享库。
- robot:`rank_smoke_scenario.go` + `etc/rank_smoke.yaml`(§8.2 的 A / B / N 三账号流程)、`config.RankSmokeConfig`(含 validate 与缺省值)、模式白名单与 `main.go` 分发、README 一行。
- `tools/scripts/rank_xlsx_patch.py`:给 `GetRankPage` 在 `data/MessageLimiter.xlsx` 登记每秒 5 次(复用 `mail_xlsx_patch.py` 的并发安全写表机制;proto-gen 之前跑会在写任何文件之前中止)。
- 测试:`k8s_deploy_contract.tests.ps1` 加 6 条(部署形态、ConfigMap 镜像与 topic 契约、staging 的 `Mode` 与 `RankRedis.Pass`、redis-rank 形态与先后、镜像名与端口三处一致、
  告警引用的指标名都已注册、`RankWriteSkipped` 覆盖永久跳过三档且 for 0m、`RankWriteFailing` 只看持续的 error);`go_services_stop.tests.ps1` 加 rank 的停机时限。
  **端口不写字面量**:测试一律从 `go/rank/etc/rank.yaml` 取端口去核对 manifest / ConfigMap / 两份目录。
- 文档与 CI:`deploy/k8s/README.md`「排行榜 rank」一节、`deploy/k8s/AGENTS.md` 一条;`deploy-config-tests.yml` 路径过滤加
  `go/rank/internal/metrics/**` 与 `go/match/internal/metrics/**`(告警指标名用例直接读这两个文件)。

**合入记录**(2026-10-17):构建方完成 §12.4(`5778ccae92`:含 rank 的全量 proto-gen,GetRankPage = 275;`rank_postgen.py verify`;
go/match、go/rank、robot 的 build / vet / test 全过;CI 收回 go/rank)之后,原先"等 proto-gen"的理由不复存在,本批直接合入 main:
- 变基到 main 后由编译级静态核对抓到并修掉一处 robot 编译错误(生成的消息号是无类型常量,绑定到变量时推成 int,四处要 uint32 的地方编不过);
- `rank_xlsx_patch.py message-limiter` 已执行(MessageLimiter 新增 id=275 一行 —— 第 87 条数据、表格第 92 行 —— 每秒 5 次 / tip 1000,幂等复跑报 ALREADY CURRENT。
  **2026-12-22 更正**:随后的一次合并把 `GetRankPage` 重排成 292 号,这一行留在 275,翻榜一直按默认档 3 次/秒拦;已改到 292,并加了按消息名核对的单测,见 [smoke-only-defect-gates.md](smoke-only-defect-gates.md)「第六轮」第 7 条),
  导出物用导表器的沙盒模式生成(对仓库只读):先证明未改动时 1262 个产物与仓内逐字节一致、内容不同 0 个,改表后与基线相比只有
  `generated/tables/messagelimiter.json`、`messagelimiter.pb`、`manifest.json`(version 27 → 28)三个文件变化,只拷回这三个;
- 客户端两个提交都已进客户端 main(`ca8ee046`、`04012dd3`,后者含 gen_messageids 生成的 `MessageIds.GetRankPage`)。

**还要构建方做的**(前一步不过不做下一步):

1. robot:`cd robot; go vet -mod=vendor ./... ; go build -mod=vendor ./... ; go test -mod=vendor -count=1 ./config/...`(模式白名单用例会核对 `rank-smoke` 已放行);
   go/rank 复跑一次(`eaa41b7e24` 改了指标语义:启动先写最后消费时刻、版本值坏了单独记 malformed_version)。
2. 脚本测试复跑(仓库根目录):`k8s_deploy_contract.tests.ps1`(全过,含本批 6 条)、`go_services_stop`、`go_services_ports`、`start_game_command_contract`、
   `k8s_migrate_gate` 与主干同结果;`k8s_client_entry_contract.tests.ps1` 只允许主干既有的那 1 条 `DbConsumerGroup` 失败(构建方 10-17 已修掉其余 9 条)。
3. 本机冒烟(两区栈、路由服模式,前置条件全写在 `robot/etc/rank_smoke.yaml` 文件头):本机把 `go/match/etc/match_service.yaml` 的 `RatingSnapshotPublishEnabled` 临时改成 true
   并重启 match(**跑完改回、不要提交**),`start_game.ps1` 起栈后 rank 横幅显示 `consumer: topic=match-rating-snapshot ... group=rank-rating`;
   `robot.exe -c etc/rank_smoke.yaml` 退出码 0、日志有 `RANK_SMOKE_OK`。MessageLimiter 已配,可把 `rate_limit_check` 打开再跑一遍;
   gate 要用导过表之后的配置重载 MessageLimiter。
4. 客户端:Unity EditMode 跑 `RankClientTests`(Unity 之外已实跑 23/23,见客户端提交说明)→ 主城截图目视入口位置(左栏帮会右侧)与窗口。
5. K8s:按 `deploy/k8s/README.md`「排行榜 rank」的上线顺序 —— 先 `-MatchRatingSnapshotPublish 0` 部署 rank 与 redis-rank,两个 Pod Ready 后再用 `1` 重跑 `infra-up`。

失败时保留:脚本测试全文;robot 冒烟日志里 `RANK_SMOKE_FAIL` 那一行与 rank / match 的日志。

## 2026-11-05 名次读写走索引(服务器缺口清单第 17、18 条;已落码,未编译,需先重新生成协议)

**问题**(全链路水平扩展盘点):`GetRankPage` / `GetRankAround` 每次都对全榜 `ROW_NUMBER() OVER` + `COUNT`,开销随榜长线性增长、全压在库上;降序榜的名次顺序是「score DESC, achieved_ms ASC」混合方向,原索引 `(board_id,generation,score,achieved_ms,entity_id)` 用不上,封榜取前 N 也是整榜排序。写入一侧,`Submit` 在榜行锁里对每个实体一读一写,一批 128 个实体两百多次往返,同一张榜的写入吞吐被往返时延封顶。

**改法**(`go/rank/internal/data`,表结构 `proto/rank/rank_table.proto`):

- `rank_score.order_key`:升序榜 = score,降序榜 = `^score`(按位取反 = `-score-1`,单调递减、覆盖整个 int64 不溢出)。名次索引改为 `(board_id,generation,order_key,achieved_ms,entity_id)`,两种榜同一方向。只由 `data.orderKey` 写,与 score 同一条语句。
- 本代现有实体数(11-05 时是 `rank_board.entries` 一列;2026-11-11 起拆到 `rank_board_shard` 的各片行上,总数是各片之和,见本文末「同榜写入按来源片并行」)。`Submit` 新增实体时加、`Remove` 删到一行时减,都与分数同事务、在同一把锁下;删到一行而计数已是 0 时整笔回滚(数据被绕过服务改过,fail-closed)。
- 读:页、总数、本人在同一个可重复读事务里取(不设 READ ONLY:写者闸门进事务要改写 writer_slot 行)。总数取 `entries`;这一页顺着索引 `LIMIT / OFFSET`;本人名次 = 1 + 索引上严格排在他前面的行数(三段 OR 的范围计数);附近名次从本人位置倒着、顺着各扫 radius 行,名次由本人名次推出。
- 写:`Submit` 整批一次 `IN (…)` 读、一次多行 `INSERT … ON DUPLICATE KEY UPDATE` 写,合并规则(版本、SET_IF_HIGHER、INCREMENT 溢出、achieved_ms)原样搬到内存里逐个算。
- 封榜取前 N 顺着同一索引。

**不变**:客户端契约(消息、字段、tip 码)不变;名次仍精确、连续、不并列(L-9),页码钳制与空榜口径同前;同榜写入仍由榜行锁串行,正确性论证不变。

**为什么这样选、被否决的做法、代价与边界**(2026-11-26 入档;此前只写在 `scores.go` 的注释与 PROGRESS 里,落码时没有逐条留下比较记录,下面补上):

- **排序键 `order_key`**:
  - 要解决的是方向:降序榜的名次顺序是「score 降、achieved_ms 升、entity_id 升」,三列方向不一致,一个普通的组合索引顺着扫不出这个顺序,只能整榜排序。
  - 为什么用按位取反 `^score`:它等于 `-score-1`,在整个 int64 上单调递减、一一对应,`MinInt64` 与 `MaxInt64` 互换,不会溢出。转换之后两种榜都是「键越小越靠前」,再接 `achieved_ms` 升、`entity_id` 升,三列同向,一条索引同时服务分页、求名次、附近名次、封榜取前 N。
  - 被否决的做法:
    - 取负 `-score`:`-MinInt64` 溢出,分数可以是任意 int64(INCREMENT 也可能走到边界),要另外钳值,语义就变了。
    - 降序索引(`score DESC`):TiDB 的兼容性文档把降序索引列为不支持(`DESC` 只解析、不生效;按文档,未在本库实测);即使支持,也要按榜的方向选两套索引和两套 SQL。
    - 生成列(按 `ascending` 算出键):方向存在榜行上,分数行里没有;要么把方向冗余进每一行,要么生成列引用不到。写入方在 Go 里算、与 score 同一条语句写更简单,而且只有一个写者(`data.orderKey`),单测直接覆盖边界值。
    - 每次读整榜 `ROW_NUMBER() OVER`:原状,开销随榜长线性增长。
  - 代价与边界:每行多一个 BIGINT。方向在开代时写进榜行(`Open` 插入后没有任何语句改 `ascending`),整代不变,所以同一代里的 `order_key` 不会混用两种算法;换方向只能开新的一代。
- **实体计数**:
  - 为什么维护计数,不在读时 `COUNT(*)`:页的总数每次翻页都要,`COUNT(*)` 随榜长线性增长;计数与分数在同一事务、同一把锁下改,读时与这一页、本人名次在同一个可重复读快照里取,总数与名次互相对得上,仍是精确值(L-9)。
  - 被否决的做法:
    - 读 `information_schema` / 统计信息里的行数:近似值,不满足精确。
    - 计数放 Redis:分数在库里、计数在 Redis,跨存储没有原子性,崩溃或重试会让两边对不上。
  - 代价与边界:
    - 每次写多改一行计数,这一行与分数在同一事务、同一把锁下,不多加锁。2026-11-11 起计数拆到各片行上,同榜不同片的写入不再争同一行。
    - 读时求和最多 1024 行(片号上限 `maxSourceShards`)。
    - 删到一行而计数已是 0 说明数据被绕过服务改过,整笔回滚、fail-closed,不把计数改成负数或悄悄跳过。

**残余**:

1. ~~同一张榜的写入仍串行~~:2026-11-11 已按来源片拆开,同榜不同片的写入并行,见本文末「2026-11-11 同榜写入按来源片并行」。
2. ~~本人名次的计数开销随名次增长~~:2026-11-11 负责人定「前 N 名精确、之后显示 N+」(N = 10000),已改,见本文末「2026-11-11 前 N 名精确、之后显示 N+」。
3. ~~`OFFSET` 翻到很深的页同样随页码增长~~:同上,翻页只到第 N 名为止,`OFFSET` 不超过 N。

**Java 版**:`game-rank` 的 `RankStore` 有同样问题,已在 Java 仓 `PARITY.md` 登记待做(2026-11-05「排行榜读写按名次索引走」)。

**验证**(交 Gemini,仓库根):先 `proto-gen-build`(生成器有变化或没有工具时)、再 `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run -ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`;然后 `cd go/rank && go build ./... && go vet ./... && go test ./...`,真库回归设 `MAIL_RANK_TEST_TIDB=127.0.0.1:<端口>` 跑 `go test ./internal/data/ -run 'TestTiDB' -count=1`(新用例 `TestTiDBRankReadsMatchBruteForceOrder` 与原有 6 条都要绿)。


## 2026-11-11 同榜写入按来源片并行(服务器缺口清单第 17 条;已落码,未编译,需先重新生成协议)

**起因**:负责人 11-11 定「不用等压测数据了,先写完」。11-05 之后,同一张榜的写入仍由榜行锁串行(每批持锁常数次往返),一张热榜的写吞吐被一把行锁封顶。

**改法**(`go/rank/internal/data`,表结构 `proto/rank/rank_table.proto`):

- 新表 `rank_board_shard`,主键 `(board_id, generation, source_shard)`:
  - `committed_cursor`:本片已落账到的游标;
  - `entries`:记在本片行上的实体数。
- `rank_board` 删掉 `committed_cursor`(9)、`entries`(18) 两列(`reserved 9, 18`)。本代已落账的批次总数与现有实体数,都是各片行之和。
- 锁序只有一条:榜行 → 片行(按片号升序)→ 分数行(按 entity_id 升序)。写在 `shards.go` 文件头。
  - `Submit` 先锁自己那一片的片行,不锁榜行,榜行只做普通读。事务是读已提交,持片行锁之后读到的就是最新提交的榜行。
  - 本片第一次写入时,才去锁榜行、在榜行锁里建片行。拿到锁之后再查一次片行,防止同片的重放刚建好。
  - `Freeze`、`Remove`(移除实体与隐藏整代)先锁榜行,再按片号升序锁本代全部片行(`lockAllShards`)。建片行要先拿榜行锁,所以它们锁住的就是本代此刻全部的片行。在途的批次要么已经提交,要么等它们结束、读到新状态后被拒。
  - 同一实体可能来自不同片:
    - `loadScores` 用 `FOR UPDATE` 锁住已有的分数行,在锁住的现值上合并;
    - 新实体用普通 `INSERT`(不带 `ON DUPLICATE KEY`)。别的片抢先插入了同一实体就撞唯一键,回 `errScoreInsertRace` 让整笔重试;重试时它已是已有行。
  - `r.tx` 的重试条件改为 `retryableTxError`:死锁 1213、锁等待超时 1205、`errScoreInsertRace`。
- 计数:
  - `Submit` 把本批新上榜的实体数加到本片行上。
  - `Remove` 删到一行时,从片号最小、计数大于 0 的片行上减一(`shardToDecrement`)。实体记在哪一片行上没有业务含义,只有和有意义。
  - 各片计数全是 0 时整笔回滚(fail-closed,同以前)。
- 读:`Page` 的总数 = 本代各片行 `entries` 之和(`boardEntries`),与这一页、本人名次在同一个可重复读事务里取,快照一致。
- 封榜:按各片游标之和核 `ExpectedSourceCursor`;结算的 `final_cursor` 记这个和。
- 片号上限 `maxSourceShards = 1024`,越界回参数无效。封榜、移除要锁住本代全部片行,片数必须有界;现有生产者 match 用 64 片。

**并发推演**:

| 并发 | 结果 |
|---|---|
| 同片两批(含重放) | 片行锁串行;重放读到 `cursor <= committed`,按收据摘要判重 |
| 不同片两批改同一实体 | 已有行由 `FOR UPDATE` 串行,后者在前者的结果上合并,INCREMENT 不丢;新实体由后插入者撞 1062,整笔重试 |
| 批次与封榜 | 封榜持榜行锁之后逐片加锁:先拿到片行的批次先提交,封榜计入它;后到的批次等封榜提交,读到 SEALED 被拒 |
| 新片第一次写入与封榜 | 建片行要拿榜行锁,封榜持锁期间建不了;封榜提交之后读到 SEALED 被拒 |
| 批次与移除、隐藏 | 同上;移除提交之后,批次读到墓碑,跳过该实体 |
| 死锁 | 锁序一致。个别交错(MySQL 读已提交下,新行的插入锁与另一笔的已有行锁)可能被库判死锁,由 `r.tx` 整笔重试,生产者重投同一批兜底 |

**不变**:客户端契约(消息、字段、tip 码),名次规则(L-9),游标与幂等语义(按「片 + 游标」),封榜的核齐口径。

**迁移**:改了 proto(删两列、加一张表),要先重新生成协议;开发、测试环境的 rank 库删库重建。项目未上线,不做数据迁移。

**残余**:

- 同一实体在不同片之间仍按行锁串行,这本来就必须串行;同一片内的批次仍串行,这是游标连续性的要求。
- 本人深名次的计数与深页 `OFFSET`(上一节残余第 2、3 条):负责人 11-11 定「前 N 名精确、之后显示 N+」,已改,见下一节。

**Java 版**:`game-rank` 同样是榜行锁串行,已在 Java 仓 `PARITY.md` 登记待做。

**验证**(交 Gemini,仓库根,PowerShell 7,`$env:GOTOOLCHAIN='local'; $env:GOPROXY='off'`):

1. 重新生成协议:`pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run -ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`。
   通过标准:`go/proto/rank/rank_table.pb.go` 的 `RankBoardRecord` 不再有 `CommittedCursor`、`Entries`,新增 `RankBoardShardRecord`。
2. `cd go/rank; gofmt -l internal/data; go build ./...; go vet ./...; go test ./... -count=1`。
   通过标准:gofmt 无输出;新单测 `TestCommittedTotalSumsEveryShard`、`TestShardToDecrementPicksLowestShardWithEntries`、`TestRetryableTxError`、`TestSubmitRejectsSourceShardOutOfRange` 在列且 PASS。
3. 真 TiDB:`$env:MAIL_RANK_TEST_TIDB='127.0.0.1:<端口>'; $env:MAIL_RANK_REQUIRE_TESTS='1'; go test ./internal/data/ -run 'TestTiDB' -count=1`。
   通过标准:新用例 `TestTiDBShardsSubmitInParallelWithoutLostUpdates`、`TestTiDBSubmitOnExistingShardDoesNotWaitForBoardLock` 与原有用例全部 PASS,没有 Skip。
4. `cd go/match; go vet ./...`;真 TiDB 跑 `internal/authority/rank_mail_chain_integration_test.go`(读榜上游标的那句改成了各片之和),门控按该文件头。
5. 变异取红(在 `%TEMP%` 副本里改,不动主仓):
   - `loadScores` 去掉 `FOR UPDATE`:`TestTiDBShardsSubmitInParallelWithoutLostUpdates` 红在「不得丢更新」。并发下是概率性的,跑 3 遍、记下红了几遍,至少 1 遍才算取红;
   - `writeScores` 的新行改回 `ON DUPLICATE KEY UPDATE`:同一用例红在「不得丢更新」或计数断言(同样记遍数);
   - `Submit` 的已有片行路径也改成锁榜行:`TestTiDBSubmitOnExistingShardDoesNotWaitForBoardLock` 红在「已有片行的批次不等榜行锁」;
   - `Freeze` 去掉 `lockAllShards`,游标和当作 0:`TestTiDBShardsSubmitInParallelWithoutLostUpdates` 红在 `ErrCursor` 那一步。

## 2026-11-11 前 N 名精确、之后显示 N+(服务器缺口清单第 18 条;服务端与客户端已落码,未生成、未编译)

**定案**:负责人 11-11 在两条路里选了「前 N 名精确、之后显示 N+」,N = 10000(`data.RankExactLimit`)。另一条 Redis 有序集合投影不做。

**为什么必须封顶**:名次索引上的范围计数和 `OFFSET` 都随名次增长;排在百万名之后的玩家每查一次自己的名次,都要数过前面的全部索引项。名次精确、开销又有界,在 SQL 上做不到;要么像这里这样给精确名次封顶,要么另起一份内存有序结构。

**协议**(`proto/rank/rank.proto`,客户端可见,两版同批改;Java 待做):

- `RankEntry.beyond_rank_limit = 6`:这一行排在上限之后,`rank` 为 0,客户端显示「{rank_limit}+」。不在榜上仍是没有这一行 / `self` 为空。
- `GetRankPageResponse.rank_limit = 10`、`GetRankAroundResponse.rank_limit = 5`:本次回包的上限。
- `total_count` 仍是榜上的真实人数;`page_count` 按 `min(total_count, rank_limit)` 算。

**服务端**(`go/rank/internal/data/read.go`):

- 翻页(`pageWindowFor`):页数按 `min(总数, 上限)` 算,页码钳进 `[1, 页数]`,最后一页只取到第 N 名为止。`OFFSET` 不超过 N,页内名次全部精确。
- 本人名次(`selfRank`):范围计数改成「最多数 countCap 行」(`SELECT COUNT(*) FROM (SELECT 1 … LIMIT ?)`)。`Page` 数到 N:没数满就是精确名次;数满了就标 `beyond_rank_limit`。
- 附近名次(`Around`):本人前面最多数 N + radius 行。
  - 没数满:本人名次精确,邻居的名次由它推出,超过 N 的标 `beyond_rank_limit`;
  - 数满了:本人与这 radius 名邻居都排在 N 之后,全部标上。
  - 邻居条目本来就是顺着索引从本人位置扫 radius 行,开销不变。
- `positionAround`、`rankOrBeyond` 是纯函数;上限在 `Repo.rankLimit`,缺省 `RankExactLimit`,用例调小。
- 每次读的开销都以 N(附近名次是 N + 25)为界,与榜长、名次无关。封榜取前 N 名(≤ 1000)不受影响。

**客户端**(`../mmorpg-client`):

- `RankClient.RankLimit` 取最近一次回包的上限。`FormatRowRank` 让列表里上限之后的条目显示「10000+」;`FormatSelfRank` 让「我的名次」精确时显示「第 N 名」,上限之后显示「10000+」。
- `RankWindow`:不在榜上的判定改为「没有 self,或名次为 0 且不是上限之后」,不再把上限之后的玩家显示成「暂未上榜」。上限之后的行按玩家编号起名,不撞名。
- 用例 `RankClientTests.EntriesBeyondTheRankLimitShowLimitPlus`(标签与上限取值)、`RankClientTests.WindowShowsLimitPlusForSelfBeyondTheRankLimit`(界面层:我的名次与行名)。

**robot**:`rank_smoke_scenario.go` 判「在不在榜上」改用 `rankSmokeOnBoard`(名次非 0,或上限之后)。冒烟要按名次翻页、比较先后,两人任一在上限之后就直接报前提不满足(冒烟只在人数少于上限的榜上跑)。用例 `rank_smoke_scenario_test.go`。

**Java 版**:`game-rank` 与 Java 侧客户端分发同样要改,已在 Java 仓 `PARITY.md` 登记待做。在 Java 版改好之前,两版回包的形状不一致。

**验证**(交 Gemini;仓库根,PowerShell 7,`$env:GOTOOLCHAIN='local'; $env:GOPROXY='off'`):

1. 重新生成协议。客户端任务已授权,用**默认配置**(会写同级客户端仓):`pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`。
   通过标准:Go 的 `rank.pb.go`(含 robot 的 vendor 副本)、C++、客户端 `Assets/Scripts/Proto/Generated/Rank.cs` 都有 `BeyondRankLimit`、`RankLimit`。
2. `cd go/rank; gofmt -l internal/data; go build ./...; go vet ./...; go test ./... -count=1`。
   通过标准:`TestPageWindowStopsAtRankLimit`、`TestRankOrBeyond`、`TestPositionAround` 在列且 PASS。
3. 真 TiDB:`$env:MAIL_RANK_TEST_TIDB='127.0.0.1:<端口>'; $env:MAIL_RANK_REQUIRE_TESTS='1'; go test ./internal/data/ -run 'TestTiDB' -count=1`。
   通过标准:新用例 `TestTiDBRankReadsStopCountingAtRankLimit` 与原有用例(含 `TestTiDBRankReadsMatchBruteForceOrder`)全部 PASS,没有 Skip。
4. `cd robot; go vet ./...; go test -run 'RankSmoke' -count=1 .`。
5. Unity EditMode:跑 `RankClientTests`(新用例 `EntriesBeyondTheRankLimitShowLimitPlus` 与原有用例),以及引用 `RankWindow` 的帮会 / 排行界面校验。
6. 变异取红(在 `%TEMP%` 副本里改):
   - `pageWindowFor` 去掉 `min(total, limit)`:`TestPageWindowStopsAtRankLimit` 与真库用例红;
   - `selfRank` 的计数去掉 `LIMIT ?`:结果不变,只是开销不再有界,功能用例取不了红。改为在 TiDB 上对这条计数跑一次 `EXPLAIN`,确认聚合之下有 `Limit` 截住索引扫描,把原文贴进 PROGRESS;
   - `RankWindow.RenderSelf` 的判定改回 `self.Rank == 0`:界面层用例 `RankClientTests.WindowShowsLimitPlusForSelfBeyondTheRankLimit` 红在「排在上限之后仍在榜上」。
