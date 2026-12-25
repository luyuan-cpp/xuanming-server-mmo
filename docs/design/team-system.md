# 组队系统设计(team-in-match)

> **2026-10-21 全球提交补充（源码，待统一运行）**：首次整队launch与Match落票之间仍是持久工作流；该窗口不能被普通单排、挑战、其它活动或观战抢占。所有接纳入口先持有完整原角色P，再核Team原launch及role、Trial原launch及role、私有Trial SQL slot及真实lobby，不以TTL或缺Match票释放占用。Team仅role5与真实parent5同时安全，Trial仅role2与真实parent3同时安全，私有lobby仅真实state4安全；NULL、孤儿和未知状态全部拒绝。己方例外必须带正规原launch并核actor/UUID、完整原名册、owner修订及载荷，活动还核原Start与原SHA；首次Team/Trial提交反向检查实际Match票，pending0也占用。票的15个业务字段与SQL NULL语义唯一收在`shared/matchentry`。Team完整route前缀抽为`shared/placement.LockRoleRoutes`，与Guild/Inbox共享原home的pid%64围栏→原route复核→全P顺序；没有新增平行权威状态。本段覆盖下文历史Redis权威、逐票补偿与TTL释放口径，历史运行证据不覆盖本次源码。

> **状态**:设计稿，还没有实现。本仓库没有据此改过任何代码，也没有编译或测试过。每一批开工前都要用户授权(AGENTS §10.2)，编译和测试由 Gemini 执行(AGENTS §10.1)。
> **2026-09-15 更新**:批 0–4 的手写部分已在隔离 worktree `feature/team-system` 落码(未生成、未编译、未合并回主工作区),实况、偏离与待办见文末「实现记录(2026-09-15,worktree feature/team-system,未编译)」;正文与该节冲突处以该节为准。
> **2026-09-17 更新**:改动已移到 worktree `E:\work\xuanming-server-mmo-team2`〔2026-12-08 更正:本文 `E:\work\xuanming-server-mmo` 开头的路径(含 `-team`、`-team2`、`-team3`、`-wt-pvematch` 等工作树)指本仓 `luyuan-cpp/xuanming-server-mmo`,`E:\work\mmorpg-client` 指客户端仓 `luhailong-cpp/mmorpg-client`,都是当时的本机检出或工作树;`D:\luyuan\xuanming-server-mmo` 指 Java 仓 `luyuan-java/xuanming-server-mmo`(AGENTS §9 按 GitHub 地址定位,不写死盘符)〕(分支 `feature/team-system-v2`,基于 `4069f33b0`),并按文末「评审记录(2026-09-16,team-system-review)」修了 8 条确认缺陷;仍未生成、未编译。
> **2026-09-18 更新**:组队代码**已合并并推送到 `origin/main`(`66c546e70`)**,文首「状态:设计稿，还没有实现」一行已过期,以本行与文末各记录节为准。同日的收口轮补完了 `robot go mod vendor`、C++ 工程登记、客户端协议管道与合并后语义复核,见文末「收口记录(2026-09-18,主工作区 `main`,未编译未测试)」。**仍然未编译、未测试** —— R.4 ⑦ 的 5 步验证一条都没跑。
> **2026-10-12 口径修订**:标题里的"team-in-match"只指**部署寄宿**在 match 进程,不是领域归属 —— team 属于社交/会话域,与匹配平级,两者只经 `team.BattleStarter` 端口相接(§A.2 已按代码更正)。D7 的同进程理由与 D-2 的 team 行已复核修订,结论(同进程、分协议、全局部署)不变;理由、扩展路径与拆分条件见文末「定案理由复核与扩展路径(2026-10-12)」。
>
> **决策依据**:
> - 用户已拍板的需求:全服服务，数据按 zone_id 区分，默认 `AllowCrossZone=false`，功能全做:组队、整队排战斗、场景跟随;本次不改客户端。
> - 已有决策:`docs/design/xuanming-port-decisions-20260910.md` 的 D-2,`docs/design/xuanming-port-feasibility-20260902.md` 的 D7。
> - 五份摸底地图(match / proto-routing / scene-cpp / presence-profile / legacy-semantics)、三份候选方案、两位评委的结论。
> - 文中凡是写了 `file:line` 的代码断言，都在 2026-09-14 的工作区里亲自打开核实过。核实不了的写"待核实"。
> - 2026-09-14/15 定稿修订：三路对抗评审(并发 / 集成 / scene 生命周期)共 27 条发现，逐条打开代码核实后修订(2026-09-15 完成)。处理记录见文末"评审处理记录"。
>
> **工作区注意(2026-09-15 `git status` 实况，以下均为他人未提交/可能进行中)**:
> - 其他会话未提交的修改：`docs/design/xuanming-port-decisions-20260910.md`、`docs/design/xuanming-port-feasibility-20260902.md`、`go/chat/chat.go`(注册流程已改为"失败返回 error",HEAD 版是 `logx.Must`)、`go/guild/**`、`robot/etc/guild_smoke.yaml`、`tools/scripts/k8s_deploy.ps1`、`tools/scripts/start_game.ps1`。本文引用的 D7 原文取自工作区当前内容，可能还会变。
> - **聚宝斋 trade 会话正在改组队批 0 必须动的生成源**:`data/tip/Tip.xlsx` 已修改(openpyxl 只读核对：工作区第 208 行新增组头 `//trade_error base=20000 width=1000`,第 214 行是 `attribute_error`;team 段第 96–114 行没变);`tools/proto_generator/protogen/etc/proto_gen.yaml` 新增 `domain_meta.trade`(`:420-432`);`proto/trade/`、`go/trade/`、`go/schemamigrate/` 未跟踪,`proto/trade/jubaozhai.proto` 含客户端服务 `ClientPlayerJubaozhai` 与 `TradeAdmin`,**已在工作区生成、未提交**(2026-09-15 复核:`proto/message_id.txt` 变为 201 行,新增 `196..200` 共 5 条 `ClientPlayerJubaozhai*` / `TradeAdminSeedListing`;`cpp/generated/grpc_client/trade/`、`generated/code/proto/tip/trade_error_tip.proto` 未跟踪;`go/client_rpc_router/generated/pb/game/route_table.go`、`cpp/generated/grpc_client/grpc_init_client.cpp` 已修改);组队批 4 要改的 `robot/main.go`、`robot/config/config.go` 也被修改。
> - **组队批 3 要改的 scene 文件也有他人改动**:`cpp/libs/services/scene/battle/system/player_battle.cpp`(属性加点会话)、`cpp/libs/services/scene/scene.vcxproj{,.filters}`。本文对 `player_battle.cpp` 引用的是**工作区当前行号**,提交后可能漂移。
> - 每批开工前都要重新 `git status`,批 0 的协调要求见 §I.2。

---

## 与 D-2 / D7 的关系

| 条目 | 原文(出处) | 本设计 | 说明 |
|---|---|---|---|
| D-2 team 归属 | team 随 match 进程,`Global = $true`;`node_util.cpp` 的两个 switch 不改(port-decisions.md:35、:55) | **完全保留** | team 不新增进程、端口、镜像或 manifest(`tools/scripts/k8s_deploy.ps1:944` 的 match 条目已经是 `Global = $true`)。路由服的 `ZoneScopedNodeTypes` 不加 Team(默认只有 Login,见 `go/client_rpc_router/internal/config/config.go:44`),TeamNodeService 走全局随机选实例。**2026-10-12 修订**:D-2 的 team 行原文只写"随 match",没有走 D-2 自己"按数据归属定"的判据,已改为按数据论证(权威数据在全服单实例 SharedRedis、`zone_id` 是数据维度、`AllowCrossZone` 可产生跨区队伍);D-2 的 team 行与 D7 同出一源,不是两条独立依据 |
| D7 同进程、协议独立 | `go/match` 内 `internal/team`,独立 `proto/team/team.proto` + `NODE_TEAM` + 第二次节点注册(port-feasibility.md:235、:252) | **保留** | 第二次注册改用 `shared/noderegistry.RegisterAfterListening`,见 §A.3。**2026-10-12**:同进程的现行理由已改写(原"原子事务"一条被 DV-1/DV-3 推翻),见文末 W.2 |
| D7 "独立 message_id 段" | 同上 | **修订**(DV-5) | 只能做到"独立 service、独立消息号"。数值由发号器从空闲号里挑(HEAD 最大号 195;工作区因 trade 未提交的生成已到 200),同一次生成里其他域也会抢号，**具体数值一律以重新生成后的 `message_id.txt` 为准** |
| D7 `BeginTeamMatch` 不作 RPC | 同上 | **保留** | 由进程内的 `logic.TeamBattleStarter` 实现 |
| D7 "覆盖 `team:{id}` + 每成员 `match:ticket` + `match:queue` 的原子事务" | 同上 | **修订**(DV-1、DV-3) | 物理上做不到，理由见 §0。改成两个原子域:队伍域在 SharedRedis 用一条 Lua;票据域做逐人 CAS 并带补偿。v1 整队开战不进队列 |
| D7 "`JoinQueueRequest` 加 `team_id`,`party_member_ids` 标 deprecated" | 同上 | **修订**(DV-4) | 不加 `team_id`,只把 `party_member_ids` 标成 deprecated。整队开战的唯一入口是 `ClientPlayerTeam.StartTeamMatch` |
| D7 验收"14 个 RPC 经 gate 可达""scene 读到 `team:<id>` 后 `aoi.cpp:27-28` 队伍跟随触发"(port-feasibility.md:167) | 同上 | **修订** | v1 是 12 个请求 RPC 加 3 个推送。`aoi.cpp:24-37` 是队友 AOI 优先级，真正的跟随逻辑在 `player_scene.cpp:265-279` |
| cross-zone-matchmaking.md D2"match 对 SharedRedis 只读"(:91) | — | **加例外**(DV-2) | 只允许 match 进程内的 team 模块写 `team:*` 四类 key,match 原有代码仍然只读。**2026-10-12 更正**:"原有代码仍然只读"不完全准确 —— matcher 启动时与周期 sweep 的 `migrateLegacyQueues`(`go/match/internal/logic/matcher.go`)会在 SharedRedis 上 SCAN + RPOP 改造前实例写下的旧格式队列,搬进 MatchRedis;写的是 match 自己的旧 key,不碰跨运行时契约 key |

### 评委分歧的裁决

两位评委选的胜出方案不同。评委 0 选方案 0:权威数据放 MatchRedis 的 `{mq}` slot,队伍票据进队列装箱。评委 1 选方案 1:权威数据放 SharedRedis,整队开战走即时 gather。

**本文以方案 1 为骨架**,同时逐条修掉两位评委指出的致命缺陷，并把方案 0、方案 2 里最好的点嫁接进来。评委 0 反对 SharedRedis 的核心理由是"共享库 allkeys-lfu 按 key 淘汰，会打破一人一队"。我核实后的结论如下:

1. 按部署形态看，淘汰风险**反而在 MatchRedis 更大**:
   - K8s 的 SharedRedis 启动参数只有 `redis-server --appendonly yes`,没有设 maxmemory,等于不淘汰(`deploy/k8s/manifests/infra/redis.yaml:29-33`)。
   - K8s 的 MatchRedis 集群是 `maxmemory 512mb` + `maxmemory-policy volatile-lru`(`deploy/k8s/manifests/infra/redis-match-cluster.yaml:27-28`),**带 TTL 的 key 会被淘汰**。方案 0 的队伍 key 全都带 TTL。
   - 本地 docker 的共享库是 `maxmemory 8gb` + `allkeys-lfu`(`deploy/docker-compose.yml:230-231`),只影响开发环境。而且共享库里没有 TTL 的 `player:session:*` 本来就依赖"不淘汰"这个前提(`go/match/internal/logic/keys.go:29-32` 的注释对 MatchRedis 评分也有同样的提醒)。
2. 本设计把"单个 key 丢失"当成必须能自愈的故障来设计，不假设"永不丢失"。具体见 §C.5/§C.6:索引缺失时在 Lua 里重建，记录与索引矛盾时由 Go 侧修复;scene 读到投影缺失时回查记录，记录还在才视为"未知"，记录也不在就按无队处理(§F.2)。
3. 评委 0 在合成建议第 2 条里也同意:v1 先上"不补位整队开战(即时 gather)",补位装箱留到后面。两位评委在整队开战这一点上一致。

因此:评委 1 的骨架加上评委 0 的正确性要求(epoch 排序、投影缺失时区分"未知/无队"、AOI 降级、冻结解除后补跟随、跨节点边界),再加上方案 2 的运维项(MessageLimiter、合服 preflight、POD_IP、Timeout)。

---

## 0. 结论先行：偏离已有决策的 7 处(附硬证据)

| # | 偏离 | 本设计做法 | 硬证据(均已核实) |
|---|---|---|---|
| **DV-1** | D7"一条 Lua 覆盖 team + 成员票据 + 队列" | 拆成两个原子域:① 队伍域:SharedRedis(单实例)里一条 Lua 同时改权威记录、scene 投影、玩家索引和邀请反查索引;② 票据域:开战锁 + 逐人 `createTicketIfAbsent` + 失败时 CAS 删票 | 票据 key `match:ticket:%d` 不带 hash tag(`go/match/internal/logic/keys.go:17`、`:119-121`),队列 key 带 `{mq}`(`keys.go:13-16,24-27`),MatchRedis 是 `Type: cluster`(`go/match/etc/match_service.yaml:23-25`),Lua 跨 slot 会报 CROSSSLOT。scene 用 hiredis `GetZoneRedis()` 执行 `GET team:%llu`(`cpp/libs/services/scene/player/system/player_scene.cpp:272-278`),C++ 没有集群客户端(`go/match/internal/svc/servicecontext.go:40-43`),所以 `team:<id>` 只能放 SharedRedis |
| **DV-2** | D2"match 对 SharedRedis 只读" | 只允许 team 模块写 `team:rec:*`、`team:<id>`、`team:player:*`、`team:invite:*` 四类 key | `keys.go:34-38`、`servicecontext.go:37-44`、`match_service.yaml:9-15` 都写着"只读";scene 只能读 SharedRedis(同上) |
| **DV-3** | D7 整队"进 `match:queue`" | v1 整队开战**不进队列**，复用 PVE_SOLO 的"即时开战":成员票据直接写成 matched 态，然后调 gather,失败时全员删票。matcher、pickGroup、队列元素格式都不改。补位装箱放 v2(§E.6) | 队列元素按十进制 player_id 解析(`go/match/internal/logic/matcher.go:405`),解析失败 `playerId==0` 就当场删除(`matcher.go:438-441`),滚动升级窗口里旧实例会删掉队伍元素。PVE_SOLO 先例:`joinqueuelogic.go:169-187`。`requeueOnFail=false` 时全员 `deleteTicketIfOwned`(`gather.go:123-126`) |
| **DV-4** | D7 `JoinQueueRequest` 加 `team_id` | 不加。整队入口改为 `ClientPlayerTeam.StartTeamMatch` | 旧实例收到组队字段只打一行日志，照单人入队(`joinqueuelogic.go:57-61`)。路由服从 MatchNodeService 实例池随机选(`go/client_rpc_router/internal/logic/forwardlogic.go:198-200`),升级窗口内请求会被旧实例静默吞掉。TeamNodeService 只有新二进制才会注册，天然避开旧实例 |
| **DV-5** | D7"独立 message_id 数值段" | 放弃"数值段"的说法 | 发号器(`tools/proto_generator/protogen/internal/generator/cpp/service_register_info.go`)的真实行为(2026-09-15 读码核实，修正摸底里"最大号+1"的说法):① `MaxMessageId` = **本次解析到的方法总数**(`:69`);② 旧号只按"本次解析到的方法名"保留(`:173-185`),新方法从 `[0, MaxMessageId)` 的空闲号里取，取号顺序来自 Go map 迭代，**同批新方法之间的号序是随机的**(`:188-201`);③ `WriteMessageIdFile` 只写本次解析到的方法(`:148-166`),**没解析到的域的旧号会从 `message_id.txt` 里消失，空出来的号会被别的新方法拿走**。HEAD 是 196 行(最大号 195),工作区 trade 已生成到 200(未提交) |
| **DV-6** | 生产环境的场景跟随范围 | **只在同 zone、同 scene 节点内跟随**。跨节点、跨 zone 一律跳过，只记指标 | scene_manager 在 `AllowUnsafeCrossNodeHandoff=false` 时拒绝跨节点交接(`go/scene_manager/internal/logic/enterscenelogic.go:333-345`),该配置默认 false(`go/scene_manager/internal/config/config.go:19`),只有本地 yaml 设成 true(`go/scene_manager/etc/scene_manager_service.yaml:40`)。**2026-09-18 补(合并后复核)**:跨 zone 传送阶段 1(`1f2bdd01c`)把这道闸改成了**有条件**放行 —— 源 scene 为当前 `owner_epoch` 写出 `player:{id}:handoff` 落盘标记即可跨节点交接(`enterscenelogic.go` 的 `crossNodeHandoff` → `requireHandoffCommitted`)。跟随请求永远不写这种标记,仍会被 `ErrHandoffPending` 挡回,DV-6 的结论不变;但**兜底不再是无条件拒绝**,第一道闸只剩 C++ `CheckFollowLeader` 里的同 zone / 同节点守卫,改那两条守卫时不能再指望 scene_manager 兜住。**2026-11-10 修订(取消"同节点"这一半)**:队长在本 zone 别的节点上时照样跟 —— 跟随请求拿到 18 后按同一个目标起服务器发起的同 zone 交接(冻结 → 存盘 → 写落盘标记 → 重发,与玩家自己换图到别的节点同一条链),在线的随 gate 路由过去,离线托管的改发托管落点;同节点守卫删掉,同 zone 守卫保留(跨 zone 仍不跟)。见 [team-follow-server-trail.md](team-follow-server-trail.md) §3.7 |
| **DV-7** | 队伍"版本号" | 客户端视图按 `(membership_epoch, version)` 排序。`version` 是记录每次提交严格 +1;`membership_epoch` 按玩家维度计，只在该玩家的 team_id 变化时递增，并且在同一条 Lua 里用 Redis 自身时钟起种 | 客户端 `TeamUiState.Complete` 目前无条件覆盖快照(`E:\work\mmorpg-client\Assets\Scripts\Game\Team\TeamUiState.cs:129-138`),推送又是至多一次投递(`go/match/internal/logic/push.go:48-50`),会乱序 |

**v1 不做(YAGNI，全部列入 §J)**:陌生人补位、招募列表、准备确认、暂离/归队、跟随走位、离线成员自动移出、跨节点跟随、昵称、战斗站位槽位、队伍落 MySQL、撤回申请、`request_id` 幂等存储(改用天然幂等语义，见 §D.6)。

---

## A. 总体架构

### A.1 组件图

```mermaid
flowchart LR
  subgraph Client[Unity 客户端 · 本次不改]
    UI[TeamUiState / TeamWindow]
  end
  subgraph Gate[C++ gate · GATE_CLIENT_RPC_ROUTER=1]
    G1[限流 TryConsumeRequestQuota → IsClientMessageId 白名单 → PROTOCOL_GRPC → HandleRouterForward]
  end
  subgraph Router[go/client_rpc_router]
    R1[route_table: ClientPlayerTeam* → TeamNodeService<br/>PickRandom 全局池]
  end
  subgraph MatchProc[go/match 进程 · 同一 zrpc :50500]
    MS[MatchService 既有]
    TS[ClientPlayerTeam<br/>internal/team]
    TB[logic.TeamBattleStarter<br/>internal/logic/team_battle.go]
    GA[runGather 既有]
    REG1[etcd MatchNodeService.rpc 既有]
    REG2[etcd TeamNodeService.rpc 第二次注册]
  end
  subgraph Shared[SharedRedis · 全服单实例 D12]
    K1[team:rec:tid  hash ver+pb 权威]
    K2[team:tid  TeamInfo pb 投影]
    K3[team:player:pid  hash tid+epoch]
    K4[team:invite:pid  zset 邀请反查]
    KX[player:session / location / battle:lock / PlayerAllData 只读]
  end
  subgraph MatchRedis[MatchRedis · 可集群]
    T1[match:ticket:pid 既有 + team_id 字段]
  end
  DS[data_service BatchGetPlayerHomeZone]
  subgraph Kafka
    GC[gate-cmd_gN]
    SC[scene-cmd_gN]
  end
  subgraph Scene[C++ scene]
    PT[PlayerTeamSystem<br/>TeamId 组件 / 同节点跟随 / AOI]
  end

  UI -->|ClientPlayerTeam*| G1 --> R1 --> TS
  TS -->|一条 Lua 原子提交| K1 & K2 & K3 & K4
  TS -->|读| KX
  TS -->|申请/邀请/审批/接受时| DS
  TS -->|StartTeamMatch| TB -->|开战锁 = 一次提交| K1
  TB -->|逐人 createTicketIfAbsent| T1
  TB --> GA -->|PrepareBattle gRPC| Scene
  TS -->|NotifyTeamSnapshot/Invite/Event| GC --> Gate --> UI
  TS -->|PlayerTeamRefreshEvent 信号| SC --> PT
  PT -->|HMGET team:player / GET team:tid / GET leader location| Shared
```

### A.2 各组件职责

- **team 模块**(`go/match/internal/team`)是队伍成员关系的唯一真值，负责规则判定、原子提交、视图构建、推送，并通知 scene 刷新。它不 import `logic` 包。
- **`logic.TeamBattleStarter`**(`go/match/internal/logic/team_battle.go`)把"一个队伍"变成"一组 matched 票据 + 一次 gather"。它属于票据领域代码，所以放在 `logic` 包。team 这边只定义 `BattleStarter` 接口,`logic.TeamBattleStarter` 实现它，由 `match_service.go` 注入;两个包互不 import(2026-10-12 按代码更正：原文写的"依赖方向是 `logic → team`"与落码不符，实际是 `team → 接口 ← logic`,R.3 已记;由 `go/match/team_logic_layering_test.go` 守住)。
- **`playercontract` 叶子包**(`go/match/internal/playercontract`,批 1 新增)。team 需要读会话、位置、战斗锁并推送，而这些函数现在全在 `package logic` 里且未导出:`battleLockKey` / `getPlayerLocationKey` / `playerSessionKey`(`go/match/internal/logic/keys.go:134-150`)、`loadPlayerLocation`(`location.go:17`)、`loadPlayerSession` / `isSessionOnline` / `pushToPlayer`(`push.go:26-83`)。team 引用不到，反向 import 又会成环;在 team 里手抄 key 拼法则违反 §11.2 DRY(契约 key 出现第二份真相)。所以把这些"跨运行时契约 key 的拼法 + 读取 + 推送封装"迁进叶子包，导出为 `SessionKey` / `LocationKey` / `BattleLockKey` / `LoadSession` / `LoadLocation` / `IsSessionOnline` / `IsBattleLocked` / `PushToPlayer`。logic 里原函数保留为一行转调，行为不变，调用点不用改。
- **依赖图**(2026-10-12 按代码更正):`team → {svc, metrics, playercontract, pkg/ctxkeys}`;`logic → playercontract`;`playercontract → {svc, proto, shared/kafkautil}`。team 与 logic 互不 import,只经 `team.BattleStarter` 相接，由 `main()` 装配。`playercontract` 不 import `logic` 和 `team`。
- **scene** 只做消费方。它自己读 SharedRedis 来刷新 TeamId;Kafka 事件只是"去刷新一下"的信号，不带权威数据。
- **gate / 路由服**:C++ 源码一行不改，只需重新生成并重编(gate 白名单 `client_message_processor.cpp:883`,路由表 `route_table.go`)。

### A.3 进程装配(改 `go/match/match_service.go`)

现状：主流程先 `noderegistry.Register(MatchNodeService)`(`match_service.go:116-128`),再阻塞在 `s.Start()`(`:158`);服务端在 `:102-108` 注册，拦截器链在 `:109-112`。

改后:
1. 在 `zrpc.MustNewServer` 回调里追加 `teampb.RegisterClientPlayerTeamServer(grpcServer, team.NewServer(...))`。`sessionInterceptor`(`:165-188`)对同一个 server 上的所有 service 都生效。
2. **先起 gRPC,再注册**:照 chat 的写法(`go/chat/chat.go:94-101`),把 `s.Start()` 放到后台 goroutine,主 goroutine 等 `serveDone`。现状是 MatchNodeService 在 `s.Start()` 之前就注册(`match_service.go:116-128` 早于 `:158`),路由服可能在端口 accept 之前就选中它。
3. **两个服务都在端口可连之后才注册，顺序固定**:
   - 先注册 TeamNodeService:`shared/noderegistry.RegisterAfterListening`(`go/shared/noderegistry/registry.go:246`),它先探端口，连不上就拒绝注册(`:241-260`)。参数照 `chat.go:103-114`:
     - `Spec{Prefix: base.ENodeType_name[int32(base.ENodeType_TeamNodeService)] + ".rpc", NodeType: 10, ZoneId: c.ZoneId, LeaseTTL: c.LeaseTTL, BuildValue: nodeInfoValueBuilder(...), OnReclaimFailed: noderegistry.ReallocateNewID}`
     - `TeamNodeService = 10` 见 `proto/common/base/node.proto:15`。
     - node_id 不派生任何持久身份，所以失租换号是安全的。
   - 再注册 MatchNodeService:继续用 match 自己的 `internal/noderegistry.Register`。上一步已经确认端口可连，这里不另写探测;也不迁到 shared registry,避免顺手改变 match 的 node_id 失租语义。
   - 两者的 host 都换成 `advertisedHost(host)`。`advertisedHost` 照抄 `go/chat/chat.go:236-250`,优先读 POD_IP。〔2026-12-24:各服务的副本都删了,统一用 `noderegistry.AdvertisedHost`〕这一步修掉 K8s 上把 `0.0.0.0` 原样注册进 NodeInfo 的问题(`match_service.go:116`、`:191-199`;K8s 模板 `ListenOn: 0.0.0.0:50500`,见 `tools/scripts/k8s_deploy.ps1:1904`)。
4. **注册失败的退出路径**:任一注册失败，先对已经成功的注册调 `Close()`(撤销租约，发现 key 立刻消失),再 `s.Stop()`、`logx.Close()`、`os.Exit(1)`。**不用 `logx.Must`**:它直接 `os.Exit`,defer 不执行，已写入的发现 key 要等 `LeaseTTL`(`match_service.yaml` 为 60s)才消失，这段时间路由服会持续把请求打到已退出的进程。HEAD 版 chat 就是这个写法(`git show HEAD:go/chat/chat.go` 第 122 行 `logx.Must`);工作区版 chat(未提交)已改成返回 error 并由 `lifecycle.Shutdown` 收尾(`go/chat/chat.go:190-196`),match 照"返回 error + 先 Close 已成功注册"的思路写，不照抄 HEAD 版。
5. (2026-10-30 起 match 没有这段了,见 §C.3 的更正)snowflake 失租时的 fence/exit 逻辑(`:147-156`)保持不变，只在 `os.Exit(1)` 之前补上两个注册的 `Close()`,理由同上。
6. `deploy/k8s/manifests/go-svc/match.yaml` 目前的 env 只有 `GOLANG_PROTOBUF_REGISTRATION_CONFLICT`(`:64-66`),需要照 `deploy/k8s/manifests/go-svc/chat.yaml:75` 加上 `POD_IP`。
7. **match 的 zrpc `Timeout` 保持 5000,不改**。zrpc 服务端 Timeout 对同一个 server 上的所有 service 生效(`match_service.go:102-112`)。既有的 `MatchService.WatchBattle` 是一串同步 RPC:`stopWatchingIfAny`(`watchbattlelogic.go:98`)→ `addObserver`(`:180`),复查冲突时还有 `removeObserver`(`:198`),每段 3s(`spectate.go:34-35`),最坏已超过 4s。改成 4000 会把它截断成"battle 侧观战已绑定、客户端收到失败"。team 改为**自己控制请求预算**:
   - `team.server` 每个方法入口执行 `ctx, cancel := context.WithTimeout(ctx, teamRPCBudget)`,`teamRPCBudget = 3500ms`,保证赶在路由服 `ForwardTimeoutMs=5000`(`go/client_rpc_router/etc/*.yaml:32`)之前把 in-band 结果回去;
   - team 内的 Redis 和 data_service 调用一律用 Ctx 版本(go-zero `EvalCtx` / `HgetCtx` / `MgetCtx`,`core/stores/redis/redis.go:414`、`:750`、`:1148`);
   - S_COMMIT 前检查 `ctx.Err()`(§C.5 Mutate 第 3 步);
   - 补偿动作(删票、EndMatch、推送、scene 通知)用 `context.Background()` 加自身超时，不继承请求 ctx。
   - go-zero 超时拦截器到期后只是向上返回 DeadlineExceeded,handler goroutine 会继续跑完(`zrpc/internal/serverinterceptors/timeoutinterceptor.go:40-72`)。所以"迟到执行"必须靠 `expected_team_id` 和 ctx 检查兜住(§D.6),不能指望超时本身中止写入。
   - 没选 go-zero 的 `MethodTimeouts`(`zrpc/config.go:52`):要给 12 个方法各写一条，yaml 和 K8s 模板各重复一份。
   - 既有 MatchService 的"`Timeout` 5000 == `ForwardTimeoutMs` 5000"问题登记为 J-28 ⑤,不在本次处理。

   > **2026-10-14 更正**:第 7 条「保持 5000」已推翻,`go/match/etc/match_service.yaml` 改为 `Timeout: 4000`([client-request-ordering.md](./client-request-ordering.md) O10 / §5,J-28 ⑤ 随之关闭)。原理由不成立:WatchBattle 的三段子调用都用 `context.Background()` 加各自 3s 超时(`spectate.go:332,343`),不受 handler 超时约束,5000 本来就没兜住。最坏约 9s 时,路由服在 5s 先回超时,链路随后仍把观战绑上,正是「battle 侧已绑定、客户端收到失败」。gate 改为按会话单飞之后,这种晚落地还会让同一会话的后续请求乱序。改法:客户端请求路径上的写一律用请求 ctx,其中 `addObserver` 的截止时间也从请求 ctx 派生,过了截止就不再发出绑定;清退类的 `removeObserver` 属于补偿,仍用独立 ctx。team 自己的 3500ms 预算不变,仍小于 4000。

### A.4 分批路线(详见 §I.2)

批 0 契约与生成 → 批 1 名册核心 → 批 2 不补位整队开战 → 批 3 scene 同节点跟随与 AOI → 批 4 冒烟与收尾。补位装箱(v2)不在本次范围内。

---

## B. proto 契约

### B.1 `proto/team/team.proto`(新增)

- 包名用 `teampb`,和 chat 的 `chatpb`、guild 的 `guildpb` 保持一致，也避开客户端已有的 `MmorpgClient.Game.Team` 命名空间(`TeamUiState.cs:5`)。
- 生成器映射节点类型的顺序是:先试 `ClientPlayerTeamNodeService`(不存在)→ 再试 `TeampbNodeService`(不存在)→ 最后按目录名 `team` 得到 `TeamNodeService`(`tools/proto_generator/protogen/internal/model.go:167-183`)。第 3 步的 `path.Base` 会去掉结尾斜杠，chat(包 `chatpb`、目录 `chat/`)已经据此得到 `ENodeType_ChatNodeService`(`go/client_rpc_router/generated/pb/game/route_table.go:39`),所以 team 必定得到 `TeamNodeService`。
- 文件级显式写 `option cc_generic_services = false;`(照 `proto/chat/chat.proto:9`、`proto/trade/jubaozhai.proto:9`)。它和 `proto_gen.yaml` 的 `domain_meta.team.rpc.type: grpc` 分工不同，两项都必须保持:
  - **gate 侧协议号不看这个选项**。`internal/generator/cpp/service_register_info.go:331` 的两个分支都用 `GetProtocol`(`:216`)→ `internal/utils/proto.go:42` `HasGrpcService` 取协议号，判断的是 `domain_meta[team].rpc.type == "grpc"`;gate 按这个协议号分流 TCP / gRPC(`cpp/nodes/gate/handler/rpc/client_message_processor.cpp:900-915`)。`rpc.type` 还决定 C++ gRPC 桩(`internal/generator/cpp/gen.go:39`)和 `go/*/generated/pb/game/message_id.go`(`internal/message_id.go:195`)是否生成。把 `rpc.type` 改成 `rpc` 才会让 gate 走 TCP 分支。
  - `cc_generic_services=false`(未设置时同为 false,见 `internal/model.go:77-85`)决定两件事：注册表生成 gRPC sender(`SendXxx`)而不是 muduo `XxxImpl` handler(`service_register_info.go:331`);路由服路由表收录这个服务(`internal/route_table.go:57`)。误加 true 不会把 team 变成 TCP 服务，只会让注册形状、路由表和协议号对不上。显式写出是为了防止误加 true。
- service 名必须带 `ClientPlayer`,Unity/robot 生成器才会收录(`internal/generator/unity/unity_client_handler.go:185`、`internal/generator/go/robot_case.go:138`)。
- 消息名避开客户端的 `TeamSnapshot` / `TeamRole`,统一叫 `TeamView` / `TeamMemberView`。
- 请求体不带 player_id,身份一律从 session 取，缺 session 就拒绝。

```proto
syntax = "proto3";
package teampb;

import "proto/db/proto_option.proto";
import "proto/common/base/empty.proto";
import "proto/common/base/tip.proto";

option go_package = "team";
option cc_generic_services = false;           // gRPC(非 muduo TCP),照 proto/chat/chat.proto:9
option (OptionFileDefaultNode) = NODE_TEAM;   // proto/db/proto_option.proto:30

// 客户端协议:gate(路由服模式) → client_rpc_router → TeamNodeService(go/match 进程)。
// 设计文档 docs/design/team-system.md。推送写成返回 Empty 的 rpc 以获得消息号
// (照 proto/match/match_service.proto:32-33),服务端实现为空操作。
service ClientPlayerTeam {
  option (OptionIsClientProtocolService) = true;

  rpc CreateTeam(CreateTeamRequest) returns (TeamResponse) {}
  rpc GetMyTeam(GetMyTeamRequest) returns (TeamResponse) {}
  rpc ApplyJoinTeam(ApplyJoinTeamRequest) returns (TeamResponse) {}
  rpc HandleApplication(HandleApplicationRequest) returns (TeamResponse) {}
  rpc InviteToTeam(InviteToTeamRequest) returns (TeamResponse) {}
  rpc RespondInvite(RespondInviteRequest) returns (TeamResponse) {}
  rpc ListMyInvites(ListMyInvitesRequest) returns (ListMyInvitesResponse) {}
  rpc LeaveTeam(LeaveTeamRequest) returns (TeamResponse) {}
  rpc KickMember(KickMemberRequest) returns (TeamResponse) {}
  rpc TransferLeader(TransferLeaderRequest) returns (TeamResponse) {}
  rpc DisbandTeam(DisbandTeamRequest) returns (TeamResponse) {}
  rpc StartTeamMatch(StartTeamMatchRequest) returns (TeamResponse) {}

  // ---- S2C 推送占位 ----
  rpc NotifyTeamSnapshot(TeamSnapshotS2C) returns (Empty) {}
  rpc NotifyTeamInvite(TeamInviteS2C) returns (Empty) {}
  rpc NotifyTeamEvent(TeamEventS2C) returns (Empty) {}
}

// ---------------- 请求 ----------------
message CreateTeamRequest {}
message GetMyTeamRequest {
  bool notify_online = 1;   // 进游戏后第一次拉取填 true:服务端把当前视图推给其他在线队员(在线态刷新)
}
// expected_team_id = 客户端当前 TeamSnapshot.TeamId。服务端只在"调用者当前所在队伍 == expected_team_id"时操作,
// 重试也绑定这个队伍、绝不换队;为 0 或不一致时不写任何东西,回 4013 并带调用者当前视图
// (LeaveTeam 例外:回成功,见 §D.6)。作用:超时后迟到执行的旧请求不能误伤调用者后来加入的新队伍。
message ApplyJoinTeamRequest     { uint64 target_player_id = 1; }  // 申请加入"该玩家所在的队伍"
message HandleApplicationRequest { uint64 applicant_id = 1; bool approve = 2; uint64 expected_team_id = 3; }
message InviteToTeamRequest      { uint64 target_player_id = 1; uint64 expected_team_id = 2; }
message RespondInviteRequest     { uint64 team_id = 1; bool accept = 2; }   // team_id 本身已绑定队伍
message ListMyInvitesRequest {}
message LeaveTeamRequest         { uint64 expected_team_id = 1; }
message KickMemberRequest        { uint64 target_player_id = 1; uint64 expected_team_id = 2; }
message TransferLeaderRequest    { uint64 target_player_id = 1; uint64 expected_team_id = 2; }
message DisbandTeamRequest       { uint64 expected_team_id = 1; }
message StartTeamMatchRequest    { uint32 battle_config_id = 1; uint64 expected_team_id = 2; }  // DungeonTable id;模式固定 PVE_TEAM

// ---------------- 回包 / 显示层视图(§11.6:在线态只出现在这里) ----------------
message TeamResponse {
  TipInfoMessage error_message = 1;  // id=0 成功;非 0 时 team 仍可能携带调用者当前视图(取自调用者自己的同一次 S_READ,照常按 §H.3 应用)
  TeamView team = 2;                 // 调用者视角;无队伍时 team_id=0
}

message ListMyInvitesResponse {
  TipInfoMessage error_message = 1;
  repeated TeamIncomingInviteView invites = 2;
  uint64 server_time_ms = 3;
}

enum TeamMatchState {
  TEAM_MATCH_STATE_IDLE = 0;
  TEAM_MATCH_STATE_STARTING = 1;     // 开战锁有效:gather 在途,名单冻结
}

message TeamMemberView {
  uint64 player_id = 1;
  string name = 2;          // 仓库暂无昵称,恒为 ""(§G.2)
  uint32 level = 3;         // 尽力而为,0 = 未知
  uint32 class_id = 4;      // 尽力而为,0 = 未知
  uint32 gender = 5;        // v1 恒 0(性别只在账号 blob);客户端头像因此不可推导,见 §H.4
  bool is_leader = 6;
  bool is_online = 7;       // 读时由 player:session 算,仅 SESSION_STATE_ONLINE 为 true
  bool in_battle = 8;       // 读时由 battle:lock 算(咨询性)
  uint32 zone_id = 9;       // 玩家 home zone
  uint32 join_seq = 10;     // 显式顺序(§11.6);members 已按它升序,但客户端不得依赖下标
}

message TeamApplicationView {
  TeamMemberView player = 1;
  uint64 applied_at_ms = 2;
  uint64 expire_at_ms = 3;
}

message TeamOutgoingInviteView {     // 队长看到的"已发出邀请"
  TeamMemberView invitee = 1;
  uint64 expire_at_ms = 2;
}

message TeamIncomingInviteView {     // 被邀请人看到的"收到的邀请"
  uint64 team_id = 1;
  TeamMemberView inviter = 2;
  uint64 leader_id = 3;
  uint32 member_count = 4;
  uint32 zone_id = 5;
  uint64 expire_at_ms = 6;
}

message TeamView {
  uint64 team_id = 1;                 // 0 = 无队伍
  uint64 leader_id = 2;
  uint32 capacity = 3;                // 恒 5
  uint32 zone_id = 4;                 // 建队者 home zone
  uint64 version = 5;                 // 队伍记录版本,每次提交严格 +1;无队伍时 0
  uint64 membership_epoch = 6;        // 接收者本人的成员关系版本(§C.4);排序键 (membership_epoch, version)
  TeamMatchState match_state = 7;
  repeated TeamMemberView members = 8;
  repeated TeamApplicationView applications = 9;          // 只下发给队长
  repeated TeamOutgoingInviteView pending_invites = 10;   // 只下发给队长
  uint32 application_count = 11;      // 所有成员可见
  uint64 server_time_ms = 12;         // 倒计时基准(SharedRedis TIME,§C.4),避免客户端时钟偏差
}

enum TeamChangeReason {
  TEAM_CHANGE_REASON_UNSPECIFIED = 0;
  TEAM_CHANGE_REASON_CREATED = 1;
  TEAM_CHANGE_REASON_MEMBER_JOINED = 2;
  TEAM_CHANGE_REASON_MEMBER_LEFT = 3;
  TEAM_CHANGE_REASON_MEMBER_KICKED = 4;           // 被踢者收到 team_id=0 的视图
  TEAM_CHANGE_REASON_LEADER_TRANSFERRED = 5;
  TEAM_CHANGE_REASON_LEADER_OFFLINE_TRANSFERRED = 6;
  TEAM_CHANGE_REASON_DISBANDED = 7;               // 全员收到 team_id=0 的视图
  TEAM_CHANGE_REASON_APPLICATION_CHANGED = 8;     // 申请增减(队长)
  TEAM_CHANGE_REASON_INVITE_CHANGED = 9;          // 邀请增减/被拒(队长)
  TEAM_CHANGE_REASON_MEMBER_ONLINE = 10;          // 在线态刷新,version 不变
  TEAM_CHANGE_REASON_MATCH_STARTED = 11;
  TEAM_CHANGE_REASON_MATCH_ENDED = 12;            // 开战成功;客户端随后收到既有 BattleStartS2C
  TEAM_CHANGE_REASON_MATCH_FAILED = 13;           // tip 字段带原因
  TEAM_CHANGE_REASON_HEALED = 14;                 // 服务端自愈(索引/记录矛盾修复)
}

message TeamSnapshotS2C {
  TeamView team = 1;
  TeamChangeReason reason = 2;
  uint64 actor_id = 3;         // 触发者(加入者/离队者/被踢者/新队长…),0 = 系统
  TipInfoMessage tip = 4;      // 可选:MATCH_FAILED 的原因码(parameters[0] 可能是出问题的 player_id)
}

message TeamInviteS2C {
  TeamIncomingInviteView invite = 1;
  uint64 server_time_ms = 2;
}

enum TeamEventType {
  TEAM_EVENT_TYPE_UNSPECIFIED = 0;
  TEAM_EVENT_TYPE_APPLICATION_REJECTED = 1;  // 发给被拒申请人(他不在队里,收不到视图)
  TEAM_EVENT_TYPE_INVITE_REVOKED = 2;        // 发给被邀请人:队伍解散/满员导致邀请失效
}

// 轻量提示:只给"没有视图可推"的接收者,不带状态,客户端只弹 toast。
message TeamEventS2C {
  TeamEventType type = 1;
  uint64 team_id = 2;
  uint64 actor_id = 3;
}

// ---------------- 存储记录(Redis 值,不下发客户端) ----------------
// 实例层:只描述"队伍是谁、成员是谁";不含在线态、站位、槽位(AGENTS §11.6)。
// 版本号存 team:rec 的 hash 字段 ver,不在 pb 里重复。
message TeamRecord {
  uint64 team_id = 1;
  uint64 leader_id = 2;
  uint32 zone_id = 3;
  uint64 created_at_ms = 4;
  repeated TeamMemberRecord members = 5;          // 集合语义,顺序看 join_seq
  repeated TeamApplicationRecord applications = 6;
  repeated TeamInviteRecord invites = 7;
  uint32 next_join_seq = 8;
  string match_lock_token = 9;                    // 非空 = 开战锁持有者(uuid)
  uint64 match_lock_expire_at_ms = 10;            // 过期视为无锁(SharedRedis TIME 口径,§C.4)
  repeated uint64 match_lock_roster = 11;         // 集合语义:加锁时的开战名单;锁有效期间必等于 members 的 player_id 集合
}
message TeamMemberRecord      { uint64 player_id = 1; uint32 zone_id = 2; uint64 joined_at_ms = 3; uint32 join_seq = 4; }
message TeamApplicationRecord { uint64 player_id = 1; uint32 zone_id = 2; uint64 applied_at_ms = 3; uint64 expire_at_ms = 4; }
message TeamInviteRecord      { uint64 invitee_id = 1; uint64 inviter_id = 2; uint32 zone_id = 3; uint64 invited_at_ms = 4; uint64 expire_at_ms = 5; }
```

字段类型遵守 AGENTS §4:player_id、team_id 和所有 `*_ms` 用 uint64;zone_id、join_seq 用 uint32;所有枚举首值为 0。

### B.2 `proto/common/event/team_event.proto`(新增，发往 scene 的信号)

```proto
syntax = "proto3";
option go_package = "common/event";

// team(match 进程)→ scene:某玩家的组队成员关系可能变了,请自己重读 SharedRedis。
// 载荷不携带权威数据:乱序、重复、丢失都安全(下次进场会再拉,§F.2)。
// Kafka:topic = scene-cmd_g<N>,partition = scene_node_id % P,key = player_id(AGENTS §7 #3);
// SceneCommand{DispatchEvent, player_id, target_scene_id = scene_node_id, target_instance_id = 目标 uuid, event_id}。
message PlayerTeamRefreshEvent {
  uint64 player_id = 1;
}
```

- `proto/common/event/` 在生成器配置里登记为 `logic_event`(`tools/proto_generator/protogen/etc/proto_gen.yaml:172`、`:216`),会生成 scene 侧的 `cpp/nodes/scene/handler/event/team_event_handler.{h,cpp}`(目录见 `proto_gen.yaml:79-80`)。
- 事件号由生成器发，预计是 48,当前 `proto/event_id.txt` 最大号 47。Go 侧常量形如 `game.PlayerTeamRefreshEventEventId`,参考 `go/match/generated/pb/game/event_id.go:45` 的 `BattleSettlementEventEventId`。
- 字段定义见 `proto/contracts/kafka/scene_command.proto:8-19`。

### B.3 `proto/common/component/team_comp.proto`(修改)

```proto
message TeamId
{
  uint64 team_id = 1;
  uint64 membership_epoch = 2;   // 新增:scene 仅当 incoming epoch 更大时才改组件(§F.2)
}

// Redis team:<team_id> 的投影值(scene 读,team 服务在同一条 Lua 里写)。
// members 是集合语义,scene 不得依赖顺序(AGENTS §11.6)。
message TeamInfo
{
  uint64 team_id = 1;
  uint64 leader_id = 2;
  repeated uint64 members = 3;
}
```

现状:`TeamId{team_id=1}`、`TeamInfo{team_id, leader_id, repeated members}`(`team_comp.proto:6-16`)。新增 2 号字段不影响 `aoi.cpp:27-31` 和 `aoi_system_test.cpp:431-434` 只用 `team_id` 的写法。

### B.4 `proto/match/match_service.proto`(修改)

```proto
message JoinQueueRequest {
  uint64 player_id = 1;
  MatchMode mode = 2;
  uint32 map_config_id = 3;
  // 从未生效(joinqueuelogic.go:57-61);整队开战走 ClientPlayerTeam.StartTeamMatch(docs/design/team-system.md DV-4)
  repeated uint64 party_member_ids = 4 [deprecated = true];
  uint32 zone_id = 5;
  uint32 battle_config_id = 6;
}
```

现状:`party_member_ids = 4` 在 `match_service.proto:68`。这次只加注释和 option,线上兼容。**不加** `team_id`。

### B.5 生成器配置(`tools/proto_generator/protogen/etc/proto_gen.yaml`)

- 照 `domain_meta.match` 块的写法在 `domain_meta` 下加 `team:`:`source: "{{proto_dir}}team/"`,`rpc.type: grpc`;go 输出 proto/handler/grpc;cpp 输出 proto 和 grpc。(工作区里 trade 会话在 `:420-432` 插入了 `trade:` 块，其后的行号都后移了 14 行，所以这里不写行号。)
- `"team/"` 已经在 `path_lists`(`:184`)和 `proto_dirs`(`:226`)里，不用加。
- **漏加 `domain_meta.team` 的后果**:生成器只遍历 `domain_meta[].source` 收集 .proto(`internal/prototools/descriptor.go:73-115`),team.proto 根本不会被解析，没有消息号，也没有路由表条目。客户端发来的包在 gate 被 `IsClientMessageId` 拒掉并计入非法包，超过 `GATE_ILLEGAL_PACKET_THRESHOLD` 直接断开连接(`cpp/nodes/gate/handler/rpc/client_message_processor.cpp:880-893`),现象是"未知 message_id / 被踢下线"。它**不会**"走 TCP":没被解析的 proto 根本没有消息号，包在进入任何 TCP / gRPC 分支之前就被 gate 当非法包拒掉。(gate 侧协议号本身由 `domain_meta.<域>.rpc.type` 决定，不由 `cc_generic_services` 决定，见 §B.1。)
- `enable_unity_client: true`(`:243`)会改写 `../mmorpg-client/Assets/Scripts/Net/Generated/`(`:29-31`)。**Gemini 必须用关闭这个开关的配置副本来生成**(§I.6)。
  - Unity 生成器没有按域的开关(`internal/generator/unity/unity_client_handler.go` 收录所有名字带 `ClientPlayer` 且标了 `OptionIsClientProtocolService` 的服务，并整体重写 `HandlerRegistry.cs`)。team 块进了默认 yaml 之后，**任何**使用默认配置的 proto 生成都会往客户端仓写 15 个 `ClientPlayerTeam*Handler.cs` 并重写 `HandlerRegistry.cs`。这包括 `dev.bat proto`,也包括 `dev.bat gen`:`gen` = `export` + `proto`,后者固定用默认的 `proto_gen.yaml`(`dev.bat` 的 `:gen` / `:proto` 段)。客户端 `tools/gen_proto.ps1` 收录 team.proto(§H.1)之前，这些 handler 引用的 `Teampb.*` 不存在，客户端报 CS0246 编不过。
  - 因此：只改 `Tip.xlsx` / `MessageLimiter.xlsx` 时只跑 `dev.bat export`(proto 生成器不读 MessageLimiter);proto 生成一律 `dev_tools.ps1 -Command proto-gen-run -ConfigPath <enable_unity_client: false 的副本>`;合并回主工作区的门禁见 R.4 ⑧ 末尾。
  - **不要**为了规避而把 team 块移出默认 yaml(DV-5:没解析到的域会丢号——team 的 15 个号会从 `message_id.txt` 消失，空出的号被别的新方法拿走);也不要在默认 yaml 里关掉 `enable_unity_client`(其他域的客户端 handler 会失去同步)。
- 副作用:每个 grpc 域**必定**生成 `go/<目录名>/generated/pb/game/`。`internal/message_id.go:190-206` 按 `filepath.Base(meta.Source)` 拼目录,`:99-107` 用 `MkdirAll` 建目录，现有 chat/match/guild 等 9 个目录都是这样来的。所以一定会多出 `go/team/generated/pb/game/`,本设计接受它，并在文档注明"不是独立服务"(J-15)。
- **编辑冲突**:trade 会话也在改这个文件(未提交)。先后顺序按 §I.2 批 0 前置条件协调。

---

## C. 存储

### C.1 key 全表

| key | 类型 | 内容 | TTL | 所在库 | 读者 | 写者 |
|---|---|---|---|---|---|---|
| `team:rec:<team_id>` | hash | `ver`(十进制 uint64,严格 +1)、`pb`(TeamRecord 字节) | `TeamIdleTTL` 24h,每次提交或触碰续期 | **SharedRedis** | team | team(只通过 Lua) |
| `team:<team_id>` | string | `TeamInfo` pb(team_comp.proto:11-16) | 同上，在同一条 Lua 里写 | **SharedRedis** | C++ scene(`player_scene.cpp:278` 的 key 格式是既有契约，不带花括号) | team(同一条 Lua) |
| `team:player:<player_id>` | hash | `tid`(十进制，无队伍为 `"0"`)、`epoch`(十进制) | 24h,每次提交续期;**离队后不删除，只把 tid 置 0**,保留 epoch | **SharedRedis** | team、C++ scene | team(只通过 Lua) |
| `team:invite:<player_id>` | zset | member=team_id,score=expire_at_ms | 每次 ZADD 后 `EXPIRE 3600` | **SharedRedis** | team(ListMyInvites) | team(提交 Lua 写;ListMyInvites 用 S_INVITE_LIST 剔除过期项、S_INVITE_PRUNE 条件删除，见 §C.5) |
| `match:ticket:<player_id>` | hash | 既有字段(`queue.go:246-257`)加上 **`team_id`**(新增，只用于观测) | 既有:matched 用 `matchedTicketTTLFor(n)`(`queue.go:327-338`),ready 60s | MatchRedis | match | match |
| `player:session:{<id>}` / `player:{<id>}:location` / `battle:lock:{<id>}` | 既有 | 既有 | 既有 | SharedRedis | team、match、scene | 各既有写者 |
| `<PlayerAllData 全名>:<id>` | string | `PlayerAllData` pb(key 拼法见 `go/login/internal/logic/clientplayerlogin/player_class_backfill.go:26-27`) | 既有 | SharedRedis(login 的 `RedisClient` 本地是 127.0.0.1:6379,`go/login/etc/login.yaml:29-30`,与 match 的 `Redis` 同址) | team(只取展示字段，尽力而为) | login/db |

**不新增**:扫描器用的集合、招募索引、幂等键。申请和邀请的正文都存在 `TeamRecord` 里(每队上限各 10 条);`team:invite:<pid>` 只是反查索引。

### C.2 为什么权威数据放 SharedRedis(DV-1/DV-2)

1. **scene 只能读 SharedRedis**,投影 `team:<id>` 必须放在这里(`player_scene.cpp:91-97`、`:272-278`)。
2. **单实例可以用一条 Lua 同时改记录、投影、索引**,投影和权威不会脱节。不需要方案 0 那一套"跨实例投影 CAS + 墓碑 + 修复"。
3. **淘汰风险按部署形态比较，结论见上文"评委分歧的裁决"**:K8s 的 SharedRedis 不淘汰，而 K8s 的 MatchRedis 会淘汰带 TTL 的 key。
4. **容量**:1 万队 × 约 2KB ≈ 20MB,写 QPS 在百级，和共享库现有的会话、位置 key 同一量级。
5. **代价**:
   - 打破 D2 的"只读"约定，需要在 `cross-zone-matchmaking.md` 的 D2 和 `keys.go` 的头注释里各写一条例外。
   - 这条 Lua 同时操作多个 key,如果将来 SharedRedis 集群化，要么全部加 hash tag,要么拆分。需要登记进 `cross-zone-matchmaking.md` §10.0 的"共享库禁止集群化清单"(J-25)。
   - 队伍不落 MySQL。共享库如果丢数据，队伍会全部消失，玩家重新组队即可。队伍本身就是会话级数据，这个代价可以接受。

### C.3 team_id 发号

> 2026-10-30 更正:team_id、battle_id、challenge_id 已从 snowflake 迁到号段(biz_tag = battle),match 不再申领 snowflake 槽位,也没有失租强退。下面关于槽位和 fence 的描述是当时的实现,现状见 [总体方案 §6.4](player-data-tidb-scaling-plan.md) 与 `go/match/internal/svc/battle_id.go`。发号失败仍是 CreateTeam 回 `kTeamInternal`,不许用 0 顶替。

- 复用 `svcCtx.BattleIDGen.Generate()`(`go/match/internal/svc/servicecontext.go:57-61`)。它的槽位按 snowflakealloc 的 kind=`"match"` 独立申领(`:103-113`),与 NodeInfo 的 node_id 解耦。
- **AGENTS §7 #1(SnowFlake 节点隔离)**:team_id 只由 match 进程生产，与 battle_id、challenge_id 共用同一个生成器，同一个生成器发出的号不会重复。第二次注册 TeamNodeService 不涉及 snowflake 槽位。
- 失租被 fence 后 `Generate` 返回错误,CreateTeam 回 `kTeamInternal`,不许用 0 顶替(照 `gather.go:133-135`)。
- 同批把 `servicecontext.go:57-61` 的注释更新为"battle_id / challenge_id / team_id"。

### C.4 版本与 epoch(DV-7)

- **`ver`**:队伍记录每次提交严格 +1,首次提交从 1 开始。触碰续期(S_TOUCH)不改 ver。
- **`epoch`**:玩家维度，只在该玩家的 `tid` 变化时递增。取值规则:
  - key 存在时，新 epoch = 旧 epoch + 1;
  - key 缺失时(24h 过期或被淘汰)用 Redis 自身时钟 `TIME` 起种，新 epoch = 当前毫秒数 **+ 1**(S_COMMIT 的 `setIdx` 与 S_HEAL_ORPHAN 同口径)。Redis 7.2 默认 effects replication,脚本里可以调 `TIME`;本地是 `redis:latest`,K8s 是 `redis:7.2`(`deploy/docker-compose.yml:218`、`deploy/k8s/manifests/infra/redis.yaml:29`)。
  - SharedRedis 是单实例，时钟只有一个，不存在多个 Go 实例之间的时钟偏差问题。
  - **索引缺失时读路径回报的 epoch**(2026-09-16 评审修订):S_READ 读到 key 不存在(24h 整队空闲过期、被淘汰、从未组过队)时，回报的 epoch 取 Redis 当前毫秒数 `nowMs`,**只读不写**;空视图的 `membership_epoch` 就用它。
    - 它大于 key 消失前发出的任何 epoch:旧 epoch = 起种毫秒数 + tid 变更次数，变更次数远小于起种以来经过的毫秒数(整队过期时至少 24h)。所以客户端按 §H.3 会接受这份空视图。原来回 `"0"`,客户端一律丢弃，界面卡在已不存在的队伍上。
    - 它严格小于之后(含同一毫秒)的任何起种值:起种 = `nowMs + 1`,Redis 串行执行脚本，起种时刻不早于这次读。所以不会出现"epoch 相等、team_id 不同"而触发 §H.3 的冲突判定反复重拉。
    - S_READ_MEMBERS 仍回 `"0"`:它只给 `tid == 本队` 的成员推送，这些成员的 key 必然存在。
    - 残余假设：key 在起种后极短时间内(毫秒数小于期间的 tid 变更次数)被淘汰。SharedRedis 要求不淘汰(J-13),不单独处理。
- **客户端排序键** `(membership_epoch, version)`:
  - epoch 解决跨队乱序。例如"加入 B 队"的推送先到,"被 A 队踢出"的推送后到，后者 epoch 更小，会被丢弃。
  - version 解决同队内乱序。
  - 空视图(team_id=0)的 version 为 0,epoch 为本人最新值。
  - **前提**:排序键只有在 `(epoch, team_id, version)` 出自同一次原子读时才成立。服务端保证：提交后的推送用 S_COMMIT 返回的 epoch;不经提交的推送(`GetMyTeam{notify_online}`)用 S_READ_MEMBERS;失败回包里的视图用调用者自己的 S_READ。任何视图都不许把"某一时刻读到的记录"和"另一时刻读到的 epoch"拼在一起。
  - 由此得到一条客户端冲突判定：对同一个接收者,epoch 相等则 team_id 必然相等。所以 `incoming.epoch == cur.epoch` 但 team_id 不同，说明其中一方来源不一致，丢弃这条并重新 GetMyTeam(§H.3)。
- **唯一时钟源**:epoch 起种、申请和邀请的 `expire_at_ms`、`applied_at_ms` / `invited_at_ms` / `joined_at_ms`、开战锁 `match_lock_expire_at_ms`、视图 `server_time_ms`,**全部取 SharedRedis 的 `TIME`**(S_READ、S_COMMIT、S_INVITE_LIST 都返回 nowMs;`rules.Apply` 的 now 就是它)。match 是全服多实例，各实例的 Go 墙钟有偏差：偏快的实例会提前认为开战锁已过期，在 gather 途中放行离队、踢人、解散。所以不能用 Go 墙钟写或比较跨进程的绝对截止时间(AGENTS §11.3)。进程内的超时预算照常用单调时钟。
- **Lua 数字精度**:毫秒时间戳是 13 位，写回时用 `string.format("%.0f", e)`,避免 Lua 默认的 `%.14g` 在 14 位以上丢精度。

### C.5 Lua 脚本(`go/match/internal/team/scripts.go`)

Go 侧统一走"先读、在 Go 里算规则、再用 Lua 按 CAS 写"的模式，与 match 现有写法一致(`queue.go:106-123`、`:396-404`)。

**S_COMMIT(唯一的写脚本)**

```lua
-- KEYS[1]=team:rec:<tid>  KEYS[2]=team:<tid>
-- 其后依次:nJ 个新加入成员的 team:player:<pid>
--          nK 个保留成员的 team:player:<pid>
--          nL 个移出成员的 team:player:<pid>
--          nIA 个新增/刷新邀请的 team:invite:<pid>
--          nID 个删除邀请的 team:invite:<pid>(Go 侧保证 ID ∩ IA = ∅,见下文 Mutate 第 3 步)
-- ARGV[1]=expectedVer:"new" = 建队专用,记录必须不存在;其余操作必须是现有记录的十进制 ver(≥1)
-- ARGV[2]=recPb(""=解散:删 K1/K2)  ARGV[3]=projPb  ARGV[4]=ttlSec  ARGV[5]=tid
-- ARGV[6..10]=nJ,nK,nL,nIA,nID   ARGV[11..10+nIA]=每个新增邀请的 expire_at_ms
-- ARGV[11+nIA]=每个被邀请人的待处理邀请上限(10)
-- 返回 {1,newVer,epoch_1..epoch_(nJ+nK+nL)} | {0} 版本冲突或记录已不存在 | {-1,i} 新成员已在他队
--      | {-2,i} 保留成员索引与记录矛盾 | {-3,i} 第 i 个被邀请人的待处理邀请已达上限
local cur = redis.call("HGET", KEYS[1], "ver")
if ARGV[1] == "new" then
  if cur then return {0} end
elseif (not cur) or cur ~= ARGV[1] then
  return {0}          -- 非建队操作遇到"记录已删除"一律冲突,绝不把已解散的队伍复活
end
local tid = ARGV[5]
local ttl = tonumber(ARGV[4])
local nJ, nK, nL = tonumber(ARGV[6]), tonumber(ARGV[7]), tonumber(ARGV[8])
local nIA, nID = tonumber(ARGV[9]), tonumber(ARGV[10])
local inviteCap = tonumber(ARGV[11 + nIA])
local t = redis.call("TIME")
local nowms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
-- 先判后写:任何拒绝分支都不产生写入(判定段只用 HGET / ZSCORE / ZCOUNT 只读命令)
for i = 1, nJ do
  local v = redis.call("HGET", KEYS[2 + i], "tid")
  if v and v ~= "0" and v ~= tid then return {-1, i} end
end
for i = 1, nK do
  local v = redis.call("HGET", KEYS[2 + nJ + i], "tid")
  if v and v ~= tid then return {-2, i} end    -- 缺失(nil)允许,下面重建
end
local base = 2 + nJ + nK + nL
for i = 1, nIA do                                -- 被邀请人上限与提交同一原子操作(替代 pre 阶段的 ZCARD)
  local key = KEYS[base + i]
  if not redis.call("ZSCORE", key, tid) then     -- 已有本队条目 = 刷新,不占新名额
    if redis.call("ZCOUNT", key, "(" .. string.format("%.0f", nowms), "+inf") >= inviteCap then
      return {-3, i}
    end
  end
end
local function setIdx(key, v)
  local old = redis.call("HGET", key, "tid")
  local e = tonumber(redis.call("HGET", key, "epoch") or "0")
  if old ~= v then
    if e == 0 then e = nowms + 1 else e = e + 1 end   -- +1:严格大于同一毫秒内 S_READ 对缺失索引回报的 nowMs(§C.4)
    redis.call("HSET", key, "tid", v, "epoch", string.format("%.0f", e))
  end
  redis.call("EXPIRE", key, ttl)
  return string.format("%.0f", e)
end
local out = {1, 0}
local newVer = (tonumber(cur) or 0) + 1
out[2] = string.format("%.0f", newVer)
if ARGV[2] == "" then
  redis.call("DEL", KEYS[1], KEYS[2])
else
  redis.call("HSET", KEYS[1], "ver", out[2], "pb", ARGV[2])
  redis.call("EXPIRE", KEYS[1], ttl)
  redis.call("SET", KEYS[2], ARGV[3], "EX", ttl)
end
for i = 1, nJ + nK do out[#out + 1] = setIdx(KEYS[2 + i], tid) end
for i = 1, nL do
  local key = KEYS[2 + nJ + nK + i]
  if redis.call("HGET", key, "tid") == tid then
    out[#out + 1] = setIdx(key, "0")
  else
    out[#out + 1] = redis.call("HGET", key, "epoch") or "0"
  end
end
-- 先删后加:即使 Go 侧漏了 ID := ID \ IA,同一个人也不会出现"刚 ZADD 就被 ZREM"(过期后重邀同一人)
for i = 1, nID do redis.call("ZREM", KEYS[base + nIA + i], tid) end
for i = 1, nIA do
  redis.call("ZADD", KEYS[base + i], ARGV[10 + i], tid)
  redis.call("EXPIRE", KEYS[base + i], 3600)
end
return out
```

**S_READ(一致性读，带 Redis 时钟)**

```lua
-- KEYS[1]=team:player:<pid>  KEYS[2]=team:rec:<t>
-- 返回 {tidNow, epoch, ver, pb, recTTL, nowMs}(nowMs 用字符串返回,避免 Lua 数字转换)
-- 索引缺失:tidNow = "",epoch = nowMs(只读不写,口径见 §C.4)
local t = redis.call("TIME")
local nowStr = string.format("%.0f", tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000))
local tidNow = redis.call("HGET", KEYS[1], "tid") or ""
local epoch = redis.call("HGET", KEYS[1], "epoch") or nowStr
local r = redis.call("HMGET", KEYS[2], "ver", "pb")
return {tidNow, epoch, r[1] or "", r[2] or "", redis.call("TTL", KEYS[2]), nowStr}
```

t 的来源分三种模式(由 Go 侧 `store` 决定，调用方不拼装):
- **绑定调用者队伍**(`bindCaller(pid, expectedTid)`,用于带 `expected_team_id` 的写 RPC):t = expectedTid。`expectedTid == 0` 或 `tidNow ≠ expectedTid` 时**不写任何东西**,返回"未绑定"(见 Mutate 第 1 步)。重试也只读这个 t,绝不换队。
- **绑定目标队伍**(`bindTarget(pid, tid)`,用于 RespondInvite 的 `team_id`、ApplyJoinTeam 在 pre 阶段读到的目标 tid):t = tid;`tidNow` 只交给规则判断"调用者是否已在别的队"。
- **自由读**(GetMyTeam、CreateTeam 预检、失败回包里的调用者视图):Go 先 `HGET team:player:<pid> tid` 得到预读值 t,再执行脚本;返回的 `tidNow ≠ t` 时重试，最多 3 次，保证调用者的 epoch 和记录的 ver 出自同一次原子读。

**S_READ_MEMBERS(给其他队员构建不经提交的视图)**

```lua
-- KEYS[1]=team:rec:<tid>  KEYS[2..]=Go 按上一次读到的成员表传入的 team:player:<m>
-- 返回 {ver, pb, nowMs, tid_1, epoch_1, tid_2, epoch_2, ...}
local r = redis.call("HMGET", KEYS[1], "ver", "pb")
local t = redis.call("TIME")
local out = {r[1] or "", r[2] or "", string.format("%.0f", tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000))}
for i = 2, #KEYS do
  out[#out + 1] = redis.call("HGET", KEYS[i], "tid") or ""
  out[#out + 1] = redis.call("HGET", KEYS[i], "epoch") or "0"
end
return out
```
- Go 解析 pb 后核对"记录里的成员集合 == 传入的 key 集合",不等就用新成员表重读，最多 3 次，仍不等就放弃这次推送(记 `team_push_total{kind="members_changed"}`)。
- **只给 `tid_i == 本队 tid` 的成员推送**,使用这次读到的 `epoch_i`;tid 不等的成员(已离队、索引缺失)不推，交给他们自己的拉取自愈。
- 用于 `GetMyTeam{notify_online}` 推给其他在线队员，以及任何"不是由 S_COMMIT 返回 epoch"的推送。

**S_INVITE_LIST / S_INVITE_PRUNE(ListMyInvites 专用，单 key)**

```lua
-- S_INVITE_LIST:KEYS[1]=team:invite:<pid>;返回 {nowMs, tid_1, score_1, ...}
local t = redis.call("TIME")
local nowms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
redis.call("ZREMRANGEBYSCORE", KEYS[1], "-inf", string.format("%.0f", nowms))
local out = {string.format("%.0f", nowms)}
local z = redis.call("ZRANGE", KEYS[1], 0, -1, "WITHSCORES")
for i = 1, #z do out[#out + 1] = z[i] end
return out

-- S_INVITE_PRUNE:KEYS[1]=team:invite:<pid>  ARGV[1]=tid  ARGV[2]=S_INVITE_LIST 看到的 score 原字符串
-- 只有 score 没变(期间没有被重邀刷新)才删,避免删掉队长刚写入的新索引项
local s = redis.call("ZSCORE", KEYS[1], ARGV[1])
if s and s == ARGV[2] then redis.call("ZREM", KEYS[1], ARGV[1]) return 1 end
return 0
```

**S_TOUCH(续期，不改 ver)**:`KEYS=[K1,K2,成员 K3...]`,`ARGV=[expectedVer, ttl]`。ver 一致才对所有 key 执行 EXPIRE。GetMyTeam 发现记录 TTL < 12h 时调用。

**S_HEAL_ORPHAN(孤儿索引)**:`KEYS=[team:player:<pid>, team:rec:<tid>]`,`ARGV=[tid, ttl]`。条件是记录不存在且索引 tid 等于 ARGV tid,满足时把 tid 置 0、epoch+1(epoch 缺失时按 `TIME` 毫秒数 + 1 起种，与 S_COMMIT 同口径),返回 1;否则返回 0。

**Go 侧 `store.Mutate(ctx, bind, op)` 循环**(建队走 `expectedVer="new"`;StartTeamMatch 的加锁与 EndMatch **不走**这个重算循环，见 §E.1):
1. 按 `bind` 执行 S_READ(模式见上)。
   - **未绑定**(bindCaller 且 `tidNow ≠ expectedTid`):不写，返回 `errNotBound`。server 层回 4013(LeaveTeam 回成功，见 §D.6),视图取调用者自己的一次"自由读"。
   - **记录不存在**(`ver == ""`):非建队操作**一律不进入 S_COMMIT**。bindCaller 且 `tidNow == tid` → S_HEAL_ORPHAN 并通知该玩家的 scene(§F.3),回 4013 + 空视图(LeaveTeam 回成功 + 空视图，与 §D.6 一致);bindTarget → 回 4013(RespondInvite 顺手 S_INVITE_PRUNE)。
   - 再按 slot 分组 `MGET player:session:{<成员>}` 取在线态，供惰性转让队长(§D.7)使用。
2. 调纯函数 `rules.Apply(op, rec, nowMs, sessions, cfg)`,`nowMs` 就是 S_READ 返回的 Redis 时钟(§C.4 唯一时钟源),得到新记录、成员增减集、邀请增减集，或者一个 tip 错误。这一步没有 I/O,可以表驱动单测。
3. 整理提交集合并提交:
   - **`ID := ID \ IA`**。清理过期邀请时被清掉的被邀请人进入 ID;同一次操作又重邀此人时他进入 IA,两者去重后只留在 IA。
   - `expectedVer` 固定为本轮 S_READ 读到的 ver。
   - **`ctx.Err() != nil` 时放弃提交**,回 `kTeamStateChanged`。这挡住"请求已超时、handler 仍在跑"的大部分迟到写入;检查与 EVAL 之间仍有微小窗口，真正兜底的是第 1 步的绑定校验。
   - 序列化记录和投影后执行 S_COMMIT,按返回值处理:
     - `{1,…}`:成功，返回的 epoch 用于构建推送视图。
     - `{0}`:回到第 1 步(重新做绑定校验，所以重试不会换队、也不会在已删除的记录上重建),最多 3 次;全部失败回 `kTeamStateChanged`。
     - `{-1,i}`:第 i 个新成员已经在别的队，回 `kTeamMemberInTeam`,parameters[0] 填该成员 pid。
     - `{-2,i}`:保留成员的索引指向别的队伍，说明索引曾被淘汰、玩家又加入了别的队。Go 生成一次"把该成员从本队移除"的修复提交(推送原因 `HEALED`,通知该成员的 scene),然后重算原操作。
       - **多人错位要级联**(2026-09-16 评审修订):Lua 只回报第一个错位下标。修复提交自身再返回 `{-2,j}` 时，把修复决策的 `Kept[j-1]` 并入待移出集合，按 `RepairRemoveMembers` 基于**同一份原记录**、在**同一个 expectedVer** 上重新生成修复再提交(被拒的修复没有写入,ver 不变);`Left` 始终相对原记录计算，推送与 scene 信号不漏人。每轮至少多移出一人,Capacity 轮内必然收敛。只修第一个就回原操作会重读到同一 ver、同一个第一错位者，活锁到 `TeamStateChanged`。Mutate、开战锁钉版本提交、EndMatch 共用这一实现(`store.repairIndexMismatch`)。
     - `{-3,i}`:第 i 个被邀请人待处理邀请已满，回 `kTeamInviteLimit`。
4. 提交成功后异步推送、通知 scene(§G.3),并记录指标。

### C.6 单 key 丢失时怎么自愈

| 丢失的 key | 表现 | 自愈 |
|---|---|---|
| `team:player:<pid>`(在队) | Go 与 scene 口径一致：该玩家"没有队伍"(scene 的 HMGET 得到两个 NIL 元素，按 tid=0 移除组件，§F.2) | 本队下一次提交时，在 Lua 里用 `setIdx` 重建;玩家期间如果建了或加入了别的队，本队提交会返回 `{-2}`,由 Go 移除该成员。同一队多名成员错位时，修复按 `RepairRemoveMembers` 在同一 expectedVer 上级联移出全部错位者(Mutate、开战锁钉版本提交、EndMatch 同口径，见 §C.5 Mutate 第 3 步) |
| `team:rec:<tid>` | 索引指向不存在的记录 | GetMyTeam 或任何读路径遇到时调 S_HEAL_ORPHAN,视图回到 team_id=0,并通知该玩家的 scene 刷新(§F.3) |
| `team:<tid>`(投影) | scene 读到 nil | scene 回查 `EXISTS team:rec:<tid>`:记录在 → 视为"未知"，不清组件，也不跟随，team 下一次提交或触碰时重写投影;记录不在 → 按 tid=0 处理(§F.2) |
| `team:invite:<pid>` | ListMyInvites 少了条目 | 被邀请人丢失的只是列表，邀请正文仍在记录里;队长重发邀请即可恢复 |
| 队伍 24h 空闲整体过期(K1/K2/K3 同批到期) | Go 视为无队;没有任何提交，因此不发 scene 事件。客户端侧：GetMyTeam 与未绑定回包(LeaveTeam / DisbandTeam 等)的空视图 epoch 取 S_READ 回报的 `nowMs`,大于客户端手里的旧 epoch,按 §H.3 会被接受，界面不会卡在旧队伍(§C.4) | 在线实体的 TeamId 残留到它下一次进场刷新(HMGET 全 NIL → 移除组件)。残留期间只影响 AOI 淘汰优先级;投影已不在，不会触发跟随。接受 |

部署要求:SharedRedis 必须保持"不淘汰"(K8s 现状满足),见 J-13。

---

## D. 规则与每个 RPC

### D.1 常量与配置

| 项 | 值 | 形态 |
|---|---|---|
| 队伍容量 | 5 | `team.Capacity = 5`。`logic` 包里加测试断言它等于 `kMaxBattleTeamSize`(`gather.go:33`),team 不 import logic |
| 申请 TTL / 每队上限 | 120s / 10 条，满了淘汰最早一条，不报错 | 代码常量 |
| 邀请 TTL / 每队上限 | 60s / 10 条，满了淘汰最早一条 | 代码常量 |
| 每个被邀请人的待处理邀请上限 | 10 | 代码常量，由 S_COMMIT 在同一原子操作里判定(`{-3,i}`),超过回 `kTeamInviteLimit`;pre 阶段不再做 ZCARD 预检 |
| 队伍空闲 TTL | 24h,剩余不足 12h 时触碰续期 | 代码常量 |
| 提交重试 | 3 次 | 代码常量 |
| **`Team.AllowCrossZone`** | **默认 false** | yaml `Team: { AllowCrossZone: false }`;Go 用 `json:",default=false"`。直接构造 Config 的测试取零值 false,与缺省一致 |
| home zone 查询超时 | 1500ms | 与 guild 同值(`go/guild/internal/logic/home_zone.go` 的 `DefaultHomeZoneLookupTimeout`) |
| `DataServiceRpc` | `zrpc.RpcClientConf`,etcd Key `dataservice.rpc`,**`NonBlock: true`**,`Timeout: 1500` | 结构照 `go/guild/internal/config/config.go:34-39`,yaml 照 `go/guild/etc/guild.yaml:63-72`(带 `NonBlock: true`);K8s 模板照 `k8s_deploy.ps1:1783-1789`(login)或 `:2083-2089` 的 `DataServiceRpc` 段，值用 `Get-AuthoritativeScalar` 从 yaml 读。**必须 NonBlock**:客户端在 `svc.NewServiceContext`(`match_service.go:44`)里构造，早于注册和 `s.Start()`;阻塞建连会让"data_service 没起 / etcd 里没有 dataservice.rpc"直接拖垮整个 match(排队、切磋、观战全部不可用)。调用失败时组队 fail-closed 回 `kTeamInternal` |
| 限流 | gate 的 MessageLimiter 默认每 1 秒 3 次(`cpp/libs/engine/core/message_limiter/message_limiter.h:15-16`),按 message_id 查表覆盖(`message_limiter.cpp:21-26`) | 批 0 在 `data/MessageLimiter.xlsx` 里给 15 个 team 消息号配额度，建议每 1 秒 5 次，写操作 3 次(J-19)。team 服务内不另做限频 |

### D.2 身份
- `team.server.callerOf(ctx)` 从 `ctxkeys.GetSessionDetails(ctx)`(`go/match/internal/pkg/ctxkeys`)取身份。session 缺失或 `player_id=0` 时，回 `TeamResponse{error_message: kTeamPlayerId}`,**fail-closed**。
- match 的会话只由在线域入口准入 `roleidentity.EntryInterceptor` 放进 ctx([gate-online-identity.md](./gate-online-identity.md) §9.2):客户端方法不带会话、会话头没有 gate 验签原件、或原件缺角色 / 原修订 / 账号,都在进 handler 之前被拒。`authoritativePlayerID` 只在没有会话(内部调用)时用请求体里的 id,有会话就只认会话(2026-11-05,[client-request-ordering.md](./client-request-ordering.md) §7.2 第 9 条)。team 的请求体里没有 player_id,本来就没有这条退路。
- 客户端调用 `Notify*` 方法：服务端实现为空操作，直接返回 Empty,不产生任何副作用。

### D.3 home zone 与 AllowCrossZone
- **查询**:`team.HomeZoneLookup` 接口，风格照 guild `home_zone.go` 的 `HomeZoneLookup`。实现读全局库 `player_route.home_zone`(`team.AuthorityHomeZone`),一次最多查 2 个 id。2026-10-30 起不再调 `BatchGetPlayerHomeZone`:它回的是解析后的最终区,而记录要写原始区(别名合服,[总体方案 §7.1](./player-data-tidb-scaling-plan.md))。
  - 返回 map 里**缺某个 id,视为未映射**,回 `kTeamHomeZoneUnknown`。
  - 读库出错回 `kTeamInternal`。
  - 查不到 zone 时，不论开关是否打开都 **fail-closed**,因为 zone_id 必须写进记录。
- 成员 zone 在入队时写进记录;队伍 zone 取建队者的 home zone。记录里是原始区,合服不改写,给客户端的视图解析成最终区。
- **校验点**(仅 `AllowCrossZone=false` 时):ApplyJoinTeam、HandleApplication(approve)、InviteToTeam、RespondInvite(accept)。对方 zone 与 `rec.zone_id` 两边解析到最终区再比,不一致回 `kTeamCrossZoneDenied`。
  - 审批、接受时用申请或邀请记录里存的 zone 再核一次，所以开关中途改成 false 也能拦住。
- 开关从 true 改回 false 时，已有的跨区成员保留，只拦新增。
- 开关靠 yaml 加滚动重启切换。混跑窗口里各实例判定可能不一致，窗口有界(J-13a)。

### D.4 错误码(Tip.xlsx 的 `//team_error` 组，只能由导表器发号)

现状:`data/tip/Tip.xlsx` 第 96 行是组头 `//team_error base=4000 width=1000`,第 97–114 行共 18 个码，**B 列文案和 C 列 fault 全部为空**。第 115 行开始是 `//mission_error`。生成物:`generated/code/proto/tip/team_error_tip.proto:9-48`、`go/shared/generated/tip/segments.go:33`(Lo 4000 / Hi 4017 / Count 18)。A 列码名没有 `k` 前缀，比如 `TeamMembersFull`,生成后的枚举是 `kTeamMembersFull`。

**复用已有码(补文案，不改名)**:

| 码 | A 列 | 本设计用途 | B 列文案 |
|---|---|---|---|
| 4001 | TeamPlayerId | 缺 session、目标 id 为 0、对自己申请或邀请 | 目标玩家无效 |
| 4002 | TeamMembersFull | 申请、同意、接受邀请、邀请、开战时队伍已满 | 队伍已满 |
| 4003 | TeamMemberInTeam | 建队时自己已在队;申请、同意、邀请、接受时自己或对方已在队 | 已在队伍中 |
| 4004 | TeamMemberNotInTeam | 踢人或转让的目标不在本队(修正旧实现误用 4013) | 该玩家不在队伍中 |
| 4005 | TeamKickSelf | 踢自己 | 不能请离自己 |
| 4006 | TeamKickNotLeader | 非队长踢人 | 只有队长可以请离队员 |
| 4007 | TeamAppointSelf | 转让给自己 | 不能转让给自己 |
| 4008 | TeamAppointLeaderNotLeader | 非队长转让(修正旧实现误用 4007) | 只有队长可以转让队长 |
| 4011 | TeamNotInApplicantList | 审批的申请不存在或已过期 | 该申请已失效 |
| 4013 | TeamHasNotTeamId | 自己或目标没有队伍、队伍已解散 | 队伍不存在或已解散 |
| 4014 | TeamDismissNotLeader | 非队长解散 | 只有队长可以解散队伍 |
| 4017 | TeamPlayerNotFound | 邀请目标不在线 | 对方不在线 |
| 4000/4009/4010/4012/4015/4016 | — | 本期不用 | 文案填"(保留)",避免客户端显示空白 |

**新增**(在同组第 114 行之后加行，码值以导表器实际发号为准，预计从 4018 起):

| A 列 | 用途 | fault | B 列文案 |
|---|---|---|---|
| TeamNotLeader | 非队长审批、邀请、开战 | 空 | 只有队长可以执行此操作 |
| TeamHomeZoneUnknown | 查不到 home zone | 空 | 角色区服信息异常，请重新登录 |
| TeamCrossZoneDenied | 跨区组队被禁止 | 空 | 不能与其他区服的玩家组队 |
| TeamInviteNotFound | 邀请不存在或已过期 | 空 | 邀请已失效 |
| TeamInviteLimit | 被邀请人待处理的邀请过多 | 空 | 对方待处理的邀请过多，请稍后再试 |
| TeamInMatch | 开战锁有效期间变更名单 | 空 | 队伍正在进入战斗，请稍候 |
| TeamMemberOffline | 开战或转让时队员不在线(`parameters[0]` = player_id) | 空 | 有队员不在线 |
| TeamMemberInBattle | 开战时队员在战斗中(`parameters[0]`) | 空 | 有队员正在战斗中 |
| TeamMemberNotReady | 开战时队员在排队、不在场景或票据冲突(`parameters[0]`) | 空 | 有队员暂时无法开战 |
| TeamDungeonNotOpen | 该副本没有配置组队人数 | 空 | 该副本未开放组队 |
| TeamSizeExceeded | 队伍人数超过副本上限 | 空 | 队伍人数超过该副本上限 |
| TeamStateChanged | 提交重试耗尽 | 空 | 队伍状态已变化，请重试 |
| TeamInternal | Redis、data_service、发号故障 | **1** | 服务器繁忙，请稍后再试 |

- Go 侧:`go/match/internal/team/errors.go`,写成 `ErrX = uint32(table.TeamError_kTeamX)`。
- 护栏测试照抄 `go/match/internal/constants/errors_test.go` 的 `TestTipCodesStayInMatchSegmentAndAreRecognized`(`:51`)、`TestTipCodesAreUnique`(`:64`)、`TestNoHandWrittenTipCodes`(`:74`),前缀改为 `TeamError_`,域改为 `team`。
- 这些码**不能**放进 match 的 `errors.go`,否则段校验会失败。故障分类由 fault 列生成(AGENTS §7 #5),不许在服务里手写故障集合。

### D.5 每个 RPC 的校验、提交与副作用

记号:
- **pre**:Lua 之前的纯校验和外部查询，只做一次。
- **rule**:`rules.Apply` 在记录上判定，每次重试都会重算。
- **commit**:S_COMMIT 的 J/K/L/IA/ID 集合。
- **推送**:提交成功后异步执行。
- **scene**:给 tid 发生变化的玩家发 `PlayerTeamRefreshEvent`。

所有 rule 执行前都会先清理过期的申请和邀请(以 S_READ 返回的 Redis 时钟判过期;被清掉的邀请人进入 ID,同一次又重邀的人按 `ID := ID \ IA` 只留在 IA),并做一次惰性转让队长检查(§D.7)。

**队伍绑定**(防"迟到执行"误伤新队伍，§D.6):
- 带 `expected_team_id` 的写 RPC(HandleApplication、InviteToTeam、LeaveTeam、KickMember、TransferLeader、DisbandTeam、StartTeamMatch)一律 `bindCaller(caller, expected_team_id)`:调用者当前队伍 ≠ expected 时不写，回 4013 + 调用者当前视图(LeaveTeam 回成功)。
- RespondInvite 用 `bindTarget(caller, team_id)`;ApplyJoinTeam 用 `bindTarget(caller, pre 阶段读到的目标 tid)`;CreateTeam 用 `expectedVer="new"`;GetMyTeam 是自由读。

| RPC | pre | rule(按顺序) | commit | 推送 | scene |
|---|---|---|---|---|---|
| **CreateTeam** | callerOf;S_READ 发现 caller 已在队 → 4003 并带当前视图;查 home zone;`Generate()` 发 team_id | 新记录:leader=caller,members=[caller,seq=1] | expectedVer="new"(建队专用哨兵，§C.5);J=[caller] | 无(回包即视图) | caller |
| **GetMyTeam** | callerOf;S_READ(自由读);没有 tid → 视图 team_id=0,带本人 epoch;记录缺失 → S_HEAL_ORPHAN 后同样返回空视图 | 清理过期项、惰性转让队长 | 有变化才提交;没变化但 TTL<12h 时执行 S_TOUCH | 有变化：全员 `LEADER_OFFLINE_TRANSFERRED` 或 `APPLICATION_CHANGED`;`notify_online=true` 时用 **S_READ_MEMBERS** 给 `tid==本队` 的其他在线队员推当前视图(`MEMBER_ONLINE`,version 不变，每人用这次读到的 epoch) | S_HEAL_ORPHAN 成功时通知 caller |
| **ApplyJoinTeam** | 目标 ≠ 自己，否则 4001;自己已在队 → 4003;读目标的 tid,为 0 → 4013;查自己 zone;跨区校验 | 队满 → 4002;已申请过就刷新 expire,否则追加;超过 10 条淘汰最早一条 | K=全体成员 | 队长:`APPLICATION_CHANGED` | 无 |
| **HandleApplication** | callerOf;bindCaller(expected_team_id) | 非队长 → TeamNotLeader;拒绝：删除申请(申请不存在也算成功，幂等)。同意：申请人已是本队成员 → 成功(幂等);申请不存在或过期 → 4011;开战锁有效 → TeamInMatch;队满 → 4002;按申请记录里的 zone 跨区复核;加入成员(seq=next_join_seq++)并删除申请 | 同意：J=[申请人]、K=原成员;拒绝:K=全体成员 | 同意：全员(含新人)`MEMBER_JOINED`;拒绝：队长收视图 `APPLICATION_CHANGED`,申请人收 `NotifyTeamEvent(APPLICATION_REJECTED)` | 同意：新人 |
| **InviteToTeam** | 目标 ≠ 自己;目标 session 不是 ONLINE → 4017;目标已在队 → 4003;查目标 zone;跨区校验;bindCaller(expected_team_id) | 非队长 → TeamNotLeader;队满 → 4002;已邀请过就刷新，否则追加;超过 10 条淘汰最早一条(被淘汰的放进 ID 集合) | K=全体成员;IA=[目标];ID=[被淘汰者、过期被清者] \ IA;被邀请人上限在 S_COMMIT 内判(`{-3}` → TeamInviteLimit) | 被邀请人:`NotifyTeamInvite`;队长看回包 | 无 |
| **RespondInvite** | callerOf;bindTarget(team_id),记录不存在 → 4013,顺手 S_INVITE_PRUNE 自己的反查索引项 | 找不到给自己的邀请或已过期 → TeamInviteNotFound(拒绝时不报错，幂等);caller 已是本队成员且 accept → 成功(幂等);拒绝：删除邀请。接受：开战锁 → TeamInMatch;队满 → 4002;跨区复核;加入成员并删除邀请 | 接受:J=[caller]、K=原成员、ID=[caller];拒绝:K=全体、ID=[caller] | 拒绝：队长 `INVITE_CHANGED`;接受：全员 `MEMBER_JOINED` | 接受:caller |
| **ListMyInvites** | callerOf;S_INVITE_LIST(Redis 时钟剔除过期项并列出 tid+score);逐个读记录，确认邀请还在;不在就 S_INVITE_PRUNE(只在 score 未变时删，不会误删队长刚重邀写入的新项) | — | 无 | 无 | 无 |
| **LeaveTeam** | callerOf;bindCaller(expected_team_id):调用者当前队伍 ≠ expected(含无队)→ 成功、不写、带调用者当前视图(幂等条件是"expected 队伍里已经没有我") | 开战锁 → TeamInMatch;移出 caller;没有剩余成员 → 解散(记录置空，全部邀请放进 ID);caller 是队长 → 转给**在线且 join_seq 最小**的成员，没有在线成员就取 join_seq 最小的 | K=剩余成员;L=[caller];解散时 recPb="" | 剩余成员:`MEMBER_LEFT`(若换了队长，从视图可见);被解散导致邀请失效的被邀请人:`NotifyTeamEvent(INVITE_REVOKED)` | caller |
| **KickMember** | callerOf;bindCaller(expected_team_id) | 非队长 → 4006;踢自己 → 4005;目标不在队 → 4004(带视图);开战锁 → TeamInMatch | K=剩余成员;L=[target] | 剩余成员 `MEMBER_KICKED`;被踢者收到空视图 `MEMBER_KICKED` | target |
| **TransferLeader** | callerOf;bindCaller(expected_team_id) | 目标已经是队长 → 成功(幂等);非队长 → 4008;转给自己 → 4007;目标不在队 → 4004;目标 session 不是 ONLINE → TeamMemberOffline;开战锁 → TeamInMatch | K=全体成员 | 全员 `LEADER_TRANSFERRED` | 无(TeamId 没变;跟随读投影里的 leader_id) |
| **DisbandTeam** | callerOf;bindCaller(expected_team_id):当前队伍 ≠ expected → 4013,带调用者当前视图 | 非队长 → 4014;开战锁 → TeamInMatch | recPb="";L=全体成员;ID=全部被邀请人 | 全员收到空视图 `DISBANDED`;被邀请人 `INVITE_REVOKED` | 全体成员 |
| **StartTeamMatch** | 见 §E(bindCaller;不走 Mutate 重算循环) | 见 §E | 开战锁提交(expectedVer 钉死在第 1 步) | 全员 `MATCH_STARTED`,之后 `MATCH_ENDED` 或 `MATCH_FAILED` | 无 |

补充规则:
- 队员可以继续单人调用 `MatchService.JoinQueue`,本期不拦(J-8)。开战前的预检会发现队员有排队票据并拒绝(§E.1)。
- 战斗中(持有 battle:lock)的名单变更**不拦截**。只有开战锁有效期间拒绝(J-9)。
- 没有队伍时邀请**不会自动建队**,客户端要先调 CreateTeam。
- 谁能邀请:只有队长(J-7)。

### D.6 重试安全(不存 request_id)

gRPC 回包按 message_id 先进先出匹配(`E:\work\mmorpg-client\Assets\Scripts\Game\GameClient.cs:1155-1166`),超时后客户端可能重发。本设计让每个 RPC 的"重复执行"天然无害:

| RPC | 第二次执行的结果 |
|---|---|
| CreateTeam | 4003 + 当前视图。客户端规则：带 4003 且 `team.leader_id==自己` 视为成功 |
| ApplyJoinTeam / InviteToTeam | 刷新过期时间，返回成功 |
| HandleApplication(同意) / RespondInvite(接受) | 对方或自己已经是本队成员 → 返回成功并带视图 |
| HandleApplication(拒绝) / RespondInvite(拒绝) | 申请或邀请不存在 → 返回成功 |
| LeaveTeam | expected 队伍里已经没有我 → 返回成功并带当前视图 |
| TransferLeader | 目标已经是队长 → 返回成功 |
| KickMember | 4004 + 视图(目标已不在队，结果一致) |
| DisbandTeam | 4013 + 当前视图 |
| StartTeamMatch | 开战锁有效 → TeamInMatch + 视图(`match_state=STARTING`),客户端视为进行中 |

**迟到执行**(不是"紧接着重放"，而是"旧请求在状态变化之后才执行"):go-zero 超时拦截器到期后只向上返回 DeadlineExceeded,handler goroutine 继续跑完(`zrpc/internal/serverinterceptors/timeoutinterceptor.go:40-72`);路由服按 `ForwardTimeoutMs` 回错(`go/client_rpc_router/internal/logic/forwardlogic.go:165`);客户端 15s 后移除 pending 并允许发下一个请求(`GameClient.cs:1088-1100`)。于是"玩家在 A 队点离队 → Redis 抖动 handler 挂住 → 客户端收到错误 → 玩家接受 B 队邀请(另一实例立即完成)→ 旧 handler 恢复"是真实路径。如果写请求不带队伍、每次临时读"调用者当前 tid",旧 handler 的重试会读到 B,把玩家从 B 移出，并且以"幂等成功"的名义。本设计的防线:
1. 写请求带 `expected_team_id`,`store` 把整个 Mutate(含重试)绑定到这个 tid,调用者已不在该队就不写(§C.5 第 1 步);
2. S_COMMIT 前检查 `ctx.Err()`,deadline 已过就放弃;
3. 补偿动作用独立 context,不受 1、2 影响(§A.3 第 7 条)。

| 迟到的旧请求 | 状态变化 | 结果 |
|---|---|---|
| LeaveTeam(expected=A) | 玩家已加入 B | 绑定失败 → 成功、不写，回 B 的视图 |
| DisbandTeam(expected=A) | 玩家已新建 B | 绑定失败 → 4013 + B 的视图，B 不受影响 |
| StartTeamMatch(expected=A) | 玩家已在 B 当队长 | 绑定失败 → 4013,不给 B 开战 |
| KickMember(expected=A, X) | X 被踢后又被重新批准入 A | 绑定成功(仍是 A)→ X 再次被踢。这是"队长在 A 队对 X 发出的踢人意图"被兑现，版本号和客户端视图都能看出来，接受 |

### D.7 队长离线惰性转让
- **判定**:队长的 `player:session:{<id>}` **不存在**。session 不存在只可能是正常登出(MarkOffline 删 key)或租约到期(`go/player_locator/internal/logic/leasemonitor.go` 删 key 后通知 gate)。断线等重连期间状态是 `SESSION_STATE_DISCONNECTING`(`proto/player_locator/player_locator.proto:26-31`),key 还在，不算离线。所以 player_locator 的 30s 重连宽限天然就是转让宽限。
- **触发时机**:任何 `store.Mutate` 的 rule 阶段，以及 GetMyTeam、StartTeamMatch。**没有后台扫描器**(J-10)。
- **新队长**:在线成员中 join_seq 最小的。没有在线成员就不转。
- **离线队员**:v1 不自动移出，一直留在队里，直到被队长踢出或者队伍空闲 24h 过期(J-10)。

---

## E. 整队开战(v1:不补位，即时开战)

### E.1 调用链(`go/match/internal/logic/team_battle.go`)

> **2026-10-12 注**:下面是设计稿形态。落码后编排实际在 team 包(`team/service.go` 的 `StartTeamMatch` → `store.CommitMatchLock` → `launchMatch` → `finishMatch` / `store.EndMatch`),`logic.TeamBattleStarter` 只实现票据域端口(`BattleStarter`),见 R.3、§A.2。`store.EndMatch` 现签名多一个 `lockTTL` 参数(第 4 步)。以代码为准。

```
ClientPlayerTeam.StartTeamMatch(battle_config_id, expected_team_id)
 └ team.server: callerOf → service.StartTeamMatch → starter.Start(ctx, caller, expectedTid, configId)
    第 1–6 步算"一轮"。第 6 步加锁冲突时整轮从第 1 步重来(重新读记录、重排 roster、重新预检),
    最多 3 轮且不超出 teamRPCBudget,否则回 TeamStateChanged。**不复用 Mutate 的"只重算规则"循环**:
    那种循环会在新名单上加锁,却按旧 roster 建票,破坏"整队不可拆分"。
    1. S_READ(bindCaller(caller, expectedTid)):未绑定 → 4013 + 当前视图;记录缺失 → 4013;
       记下 ver0 和 nowMs(Redis 时钟,§C.4)
    2. rules:惰性队长转让(若真的产生变化,先按 Mutate 提交转让,再整轮重来);
       caller 非队长 → TeamNotLeader;开战锁有效(用 nowMs 判)→ TeamInMatch
    3. required := Config.PveTeamSizeFor(configId)(go/match/internal/config/config.go:163),
       为 0 → TeamDungeonNotOpen;取 min(required, kMaxBattleTeamSize)(照 joinqueuelogic.go:68-81);
       len(members) > required → TeamSizeExceeded(人数少于 required 允许开战,J-5)
    4. roster := 队长在前,其余按 join_seq 升序(显式字段,§11.6)
    5. 逐成员只读预检(fail-closed,任一失败返回并在 parameters[0] 填 pid):
       - loadPlayerSession 非 ONLINE → TeamMemberOffline(push.go:26-44)
       - isPlayerBattleLocked 为真或出错 → TeamMemberInBattle(queue.go:206-212)
       - loadPlayerLocation 为空 → TeamMemberNotReady
       - loadTicket 存在 → 调抽出来的 healOrphanTicket(原 JoinQueueLogic.healOrphanQueuedTicket,
         joinqueuelogic.go:225-260,改成包级函数供两处共用),自愈后仍存在 → TeamMemberNotReady
    6. 开战锁提交(S_COMMIT,**expectedVer = ver0 钉死**,K=roster):在第 1 步读到的记录上写
       match_lock_token=uuid、match_lock_roster = roster 的 player_id 集合、
       match_lock_expire_at_ms = nowMs + (matchedTicketTTLFor(n) + compensationTicketTTLFor(n) + 10)s
       (queue.go:327-338、:342-344;5 人 = 48 + 25 + 10 = 83s)
       (2026-09-29 更正:matched TTL 公式加了 gatherCreateStageWorst 项(观战记录先写 + D82 换节点重试),
        现行位置 queue.go:342、:367-380(matchedTicketTTLFor)、:382-386(compensationTicketTTLFor),
        **5 人 = 66 + 25 + 10 = 101s**;公式见 cross-zone-matchmaking.md D5 更正、logic/team_battle.go:60-66)
       (2026-10-31 更正:观战记录键已删,**5 人 = 53 + 25 + 10 = 88s**;下文故障表里的 101s、66s 按此读)
       - Go 序列化前防御性断言 set(roster) == set(rec.members);真正的保证是 ver CAS:
         预检期间任何名单变化(LeaveTeam、队外被邀请人自己 RespondInvite 接受)都会让 ver+1
       - {0} → 整轮重来;{-2} → 按 Mutate 规则修复后整轮重来;{1} → 推全员 MATCH_STARTED(match_state=STARTING)
       - 锁有效期间 rules 拒绝一切改名单操作,所以 match_lock_roster 在锁期间恒等于 members
       - **结果未知的补偿**(2026-09-16 评审修订):报错和"未提交"都可能已落锁。EVAL 可能已执行只是回复丢失;
         go-redis 对断连 / 读超时会重发同一条 EVAL,第一次已落锁时第二次回 {0}。
         · 提交报错 → 回 TeamInternal,后台按 token 执行 EndMatch(false)。只有清锁提交成功才推送(外加修复提交);
           锁没写入时读到 token 不符即停止,不写也不推,不会凭空推一条从没开始过的 MATCH_FAILED。
         · 返回未提交(Retry)→ 整轮重来之前先用请求 ctx 执行一轮 ReleaseMatchLockOnce:token 不符 / 记录不存在 /
           锁已过期 → 只读不写(常见情形:预检期间真有别的提交);锁在 → 钉版本清锁并推 MATCH_FAILED,下一轮不会被
           自己的锁挡成 TeamInMatch;同步确认不了(故障、冲突或修复)→ 转后台补偿。
    7. 逐人 createTicketIfAbsent(queue.go:246-263):state=matched,mode=PVE_TEAM,config,
       zone_id=location.zone_id,team_id=tid,TTL=matchedTicketTTLFor(n)。
       **名单只用锁内的 match_lock_roster**;每人的 ticket id 事先生成并记下。
       任一人返回 false 或出错 → 回滚集合 = 返回 true 的成员 ∪ 返回 err 的成员(Eval 超时、断连、集群重试
       都可能已在服务端写入,结果未知),逐个按本次 ticket id deleteTicketIfOwned(queue.go:499-508,CAS,
       返回 false 的成员持有的是别人的票,不在集合里)
       → EndMatch(token, false, TeamMemberNotReady(pid)) → 回 TeamMemberNotReady
       推给全员(含发起人)的 MATCH_FAILED 快照带 tip = TeamMemberNotReady,parameters[0] = 出问题的成员
       (实现为 CommitResult.PushTip,只随推送下发,不落存储;没有清锁提交走兜底推送时同样带上)
       补偿动作(删票、EndMatch)一律用 context.Background() 加自身超时,不继承 RPC ctx
    8. safego.Go("match.gather.pve_team", func() {
          ok := runTeamGatherFn(svcCtx, configId, lockRoster, tickets)
          // 默认实现 RunTeamGather:照 RunChallengeGather(gather.go:90-93)新增导出函数,
          // 内部 runGather(svcCtx, PVE_TEAM, configId, lockRoster, requeueOnFail=false, withTickets=true, tickets),返回 bool
          store.EndMatch(tid, token, ok)   // gather 失败拿不到具体原因:MATCH_FAILED 快照的 tip 留空
       })
    9. 回 TeamResponse{team(match_state=STARTING)}
```

`EndMatch(tid, token, ok, tip)`:**专用循环，不复用 Mutate 的 3 次上限**。锁期间允许队外玩家申请、被邀请，每次都让 ver+1,数量不受本队控制;3 次就放弃会让锁白挂到 101s(2026-09-29 更正,原 83s)、全员停在 STARTING。
1. S_READ(bindTarget 本队)得到 ver、记录、nowMs。
2. 记录不存在、`match_lock_token ≠ token`(已被清或已重新加锁)、或 `nowMs ≥ match_lock_expire_at_ms`(锁已自然过期)→ 停止，不写。
3. 否则清空锁的三个字段，按 `expectedVer=ver` 提交。`{1}` → 推 `MATCH_ENDED` 或 `MATCH_FAILED`,结束;`{0}` → 退避(50ms 起翻倍，上限 1s,±20% 抖动)后回第 1 步。
4. 截止时间就是锁的 `match_lock_expire_at_ms`(每轮用 S_READ 的 nowMs 比较);另设进程内单调时钟上限兜底:2026-10-12 起由这把锁的锁时长推出(`team/store.go` `endMatchDeadline(lockTTL)` = 锁时长 + 一轮超时 2s + 最大退避 1.2s),`StartTeamMatch` 加锁时算一次锁时长，传给所有清锁路径。此前写死 110s(2026-09-29 由 90s 更正),只靠注释与 5 人锁 101s 对齐,`MatchedTicketTTLSeconds` 配到 76 及以上即失守。Redis 调用用 `context.Background()` 加单次超时。
5. 因第 2 步或截止而没有提交时，仍尽力给 lockRoster 推一次当前视图(match_state 按锁是否有效算)和结果原因，保证客户端不停在 STARTING。

没选"只 CAS 锁字段、不要求整条记录 ver 一致的专用 Lua":锁字段在 pb 里，Lua 解不了 pb,要把锁挪成 hash 字段，改动面更大。

### E.2 为什么这样满足"不可拆分、同场开战"
- **一次 gather、一个 battle_id**:roster 整组进入 `runGather`(`gather.go:95-258`),不经过 matcher 弹组。
- **失败时整队出局**:`requeueOnFail=false` 时对**全员** `deleteTicketIfOwned`,不回队列(`gather.go:123-126`)。
- **D4"每人至多一张在途票"仍然成立**:成员票照常存在，所以 WatchBattle 的互斥(`watchbattlelogic.go:58-64`)和 GetQueueStatus(`getqueuestatuslogic.go:54-60`)都不用改。
- **观战清退和跨 zone 定位沿用 gather 现有能力**:`gather.go:159-161`,以及 `preparePlayer` 按 location 的 (zone, node) 定位(`:263-290`)。开了 AllowCrossZone 的跨区队伍同样能开战，匹配池本来就是全局的(D1)。
- **分队**:PVE 模式全员 team_index=0(`gather.go:497-509`)。站位按快照到达顺序，也就是 roster 顺序。这偏离 §11.6,记为 J-20。

### E.3 原子范围与崩溃窗口

| 窗口 | 残留 | 自愈 |
|---|---|---|
| 第 6 步开战锁 EVAL 结果未知(回复超时 / 断连;go-redis 重发同一条 EVAL) | 可能已落锁，也可能没有 | 报错 → 后台按 token EndMatch(false);未提交 → 重来前按 token 同步确认一轮，确认不了转后台(§E.1 第 6 步)。可接受窗口缩小为：补偿前**进程崩溃**(锁 101s 过期;2026-09-29 更正,原 83s);以及迟到的 EVAL 恰好在补偿读之后才执行的极窄时序(同上) |
| 第 6 步提交后、第 7 步建票前崩溃 | 开战锁 | 锁 101s(2026-09-29 更正,原 83s)后过期，视为无锁 |
| 第 7 步建了一部分票后崩溃 | 部分 matched 票 + 锁 | 票 66s 后 TTL 过期，锁 101s 过期(2026-09-29 更正,原票 48s / 锁 83s)。在此之前队员单人 JoinQueue 会回 AlreadyQueued,因为 matched 态不自愈(`joinqueuelogic.go:238-239`) |
| 第 7 步某人建票返回 err(超时、断连、集群重试) | 该成员可能已有 matched 票(结果未知) | 回滚集合包含它，按本次 ticket id CAS 删;删票本身也失败时，票靠 TTL(5 人 66s;2026-09-29 更正,原 48s)过期，期间该成员单排回 AlreadyQueued |
| gather 途中崩溃 | matched 票 + 锁 + scene 可能已冻结 | 票靠 TTL;scene 按 `prepare_deadline_ms` 解冻(`gather.go:147-154`);锁 101s 过期(2026-09-29 更正,原 83s) |
| gather 完成、EndMatch 之前崩溃 | 锁 | 101s 过期(2026-09-29 更正,原 83s);成功的战斗照常进行 |
| gather 途中有队员下线 | — | `preparePlayer` 读不到位置 → `no_location` → 整组删票(`gather.go:167-178`)→ `MATCH_FAILED` |

### E.4 名单变更、离线、战斗结束
- **开战锁有效期间**:离队、踢人、转让、解散、同意申请、接受邀请都回 `TeamInMatch`。申请和邀请本身不改名单，照常允许。
- **战斗期间**(锁已释放):名单可以改。战斗和队伍解耦，结算照常走 battle → scene。
- **战斗结束**:没有队伍状态需要回收。ready 票 60s 过期，或者下次 JoinQueue 时自愈(`joinqueuelogic.go:226-237`)。
- **`MatchService.CancelQueue`**:成员票是 matched 态，按既有语义"取消太迟"返回成功(`cancelqueuelogic.go:59-63`),不用改。v1 **不提供**取消整队开战的操作，与 PVE_SOLO 一致。

### E.5 match 侧改动点(最小集)

| 文件 | 改动 |
|---|---|
| `go/match/internal/logic/team_battle.go`(新) | §E.1 第 1–9 步，外加 `var runTeamGatherFn` 测试缝 |
| `go/match/internal/logic/gather.go` | 新增 `RunTeamGather(...) bool`(照 `:90-93`)。`runGather` 本体不改 |
| `go/match/internal/logic/queue.go` | `queueTicket` 加 `TeamId uint64`;`createTicketIfAbsent` 多写 `team_id` 字段(`:246-263`);`loadTicket` 解析该字段(`:215-240`)。只增字段，不改语义 |
| `go/match/internal/logic/joinqueuelogic.go` | 把 `healOrphanQueuedTicket` 抽成包级函数，原方法改为调用它，行为不变 |
| matcher.go / pickGroup / 队列 Lua / cancelqueuelogic.go | **不改** |

### E.6 v2 预留：补位装箱(本次不实现，只定方向)

> **2026-10-13 更新**:补位已落地,权威设计见 [team-backfill-matching.md](team-backfill-matching.md)。
> 实际方案与下面当时定的方向不同:队伍**不**作为一个元素进队列,而是每名成员各占一个 player_id 元素、
> 票据上用同一个 `party_id` 绑定(队列三类 key 与全部 Lua 的格式不变);「匹配中」不写进队伍记录,由排队票据承载;
> 没有 `MatchQueueFillEnabled` 这个开关(改用 `Team.FillQueueDisabled`,match 仍须整批替换)。下面五条保留作历史记录。

"整队 + 陌生人补位"需要队伍作为一个元素进入 PVE_TEAM 队列。启用前必须满足:
1. 配置 `MatchQueueFillEnabled` 开关，所有 match 实例升级完成后再打开。原因是旧实例会把非数字元素删掉(`matcher.go:438-441`)。
2. 队伍票据用 `match:{mq}:tticket:<tid>`,与队列同 slot,和 index/queue/rank 放进同一条 Lua。
3. `pickGroup` 改成按权重"刚好装满"的装箱算法，带回溯和去重;任一队员无效，整队作废;gather 失败时"本队 ABORT、陌生人回队首"。
4. 清扫器用 `LPOS` 检测"队伍状态是 queued,但元素已不在队列"的情况。
5. 需要 redis-cluster 冒烟来验证 CROSSSLOT,因为 miniredis 测不出来。

---

## F. 场景跟随(C++ scene)

### F.1 语义(v1)

1. **非队长成员进入任何场景**(登录、重连、同节点换场景)时刷新 TeamId。如果队长在**同 zone、同 scene 节点**的另一个场景，就请 SceneManager 把自己切过去。这是现有行为，本次补上节点和 zone 守卫。
2. **队长进入场景**时，对**本节点上**的其他成员逐个执行"刷新并跟随"。这是新增的"队长换场景拉队员"。
3. **组队服务发起的变更**(入队、离队、被踢、解散)只刷新 TeamId,**入队时不立即拉人**(J-12)。 *(2026-10-09 修订:入队即跟随并归队到队长身边,见文末「组队跟随 v1.1」。)*
4. **不跟随的情况**:
   - 战斗中(既有逻辑，见 `player_scene.cpp:127-134`,`PlayerBattleSystem::IsInBattle` 在 `player_battle.h:91`);
   - 队长和自己不在同一 zone(新增守卫，修掉 `player_scene.cpp:175-176` 写死本 zone 的问题);
   - **队长和自己不在同一 scene 节点**(新增守卫，理由见 DV-6);
   - 投影里没有自己，或投影缺失。
5. 保留现有行为：成员自己去了同节点的别的场景，下次进场会被拉回队长所在场景(J-12)。
6. **战斗冻结解除后补检查**:战斗中跳过的那次跟随，在 `InBattleComp` 被摘掉的**所有**路径上补一次(结算、取消、备战作废、战斗作废、重建撤销、重复结算销账),见 §F.2。

### F.2 TeamId 写入与清除的时机

> 本节前半保留原 Redis 投影方案的历史。现行成员读取与跟随见本节末「第一批 C++ 跟随协程」。

| 时机 | 触发 | 动作 |
|---|---|---|
| 登录、重连、跨节点加载、同节点换场景 | `PlayerLifecycleSystem::EnterScene` 第 3 步 `HandleEnterScene` 之后(`player_lifecycle.cpp:407-408`);s2s 路径 `cpp/nodes/scene/handler/rpc/player/s2s_player_scene_handler.cpp:23` 调完 `HandleEnterScene` 之后(守护段内)补调 | 调 `PlayerTeamSystem::OnEnteredScene(player)`;删掉 `HandleEnterScene` 第 5 步(`player_scene.cpp:265-279`)。**不放在 `HandleEnterScene` 里**:它开头的幂等早退(`player_scene.cpp:195-202`,玩家已在目标场景)在第 5 步之前就 return。30s 宽限期内同场景重连走 scene_manager 的 samePlacement 分支(`enterscenelogic.go:348-363`)→ gate → 已在线实体(`scene_handler.cpp:160-163`)→ `EnterScene` → 早退，放在第 5 步就会漏刷新 |
| 入队、离队、被踢、解散、自愈 | team 发 `PlayerTeamRefreshEvent`(§F.3) | 生成的 `TeamEventHandler` 在守护段内调 `PlayerTeamSystem::OnRefreshEvent(event)`:`tlsEcs.GetPlayer(playerId)`(`cpp/libs/engine/thread_context/ecs_context.h:37`)找本地实体，找不到就丢弃;找到就 `RefreshMembership` |
| 队长换场景 | 队长 `OnEnteredScene` 读到 `leader_id==self` | 本节点成员实体逐个执行 `RefreshAndFollow(m)`,不再扇出 |
| 转让队长 | 不发事件 | TeamId 不变，下次进场读投影拿到新队长 |
| 战斗冻结解除 | `PlayerBattleSystem` 内**所有摘 `InBattleComp` 的位置**统一改走新的匿名命名空间辅助函数 `RemoveInBattleComp(player)`(与 `ClearBattleFreeze` 同处),仅在确实摘掉组件(`remove` 返回 1)时回调。覆盖位置(工作区行号，文件有他人未提交修改):`ClearBattleFreeze`(`player_battle.cpp:364-367`,覆盖取消 `:750`、按锁应用 `:1285`、在线结算 `:1295`、战斗作废 reaper `:1540`)、登录重建被撤销 `:295`、重复结算已应用分支 `:1148`、离线挂起结算防御性摘除 `:1321`、备战到期 reaper `:1532` | `PlayerTeamSystem::OnBattleFreezeCleared(player)` → `RefreshAndFollow`。**不挂在 `BattleSettlementEventHandler` 守护段**(`battle_event_handler.cpp:18-26`):gather 失败、备战作废根本没有结算事件;battle_id 不匹配时 `ApplySettlement` 直接丢弃事件(`player_battle.cpp:1229-1237`),挂在事件处理器上会在"冻结没解除"时也去跟随;无 `InBattleComp` 分支又是异步查锁后才应用(`:1240-1297`)。结算事件里玩家 id 是 `settlement().player_id()`(`proto/battle/battle_data.proto:179-181`),本方案不再需要它 |
| 下线 | 实体销毁 | 组件随实体消失，不需要写任何东西(TeamId 不持久化) |

**`PlayerTeamSystem`**(新增 `cpp/libs/services/scene/player/system/player_team.{h,cpp}`):

**多跳回调的通用规则**:每一跳 hiredis 回调都在发出命令前捕获 `playerId`,回调里先用 `valid(player) && GuidForLog(player)==playerId` 重新核对(照 `player_battle.cpp:1417-1421` 的写法),不满足就丢弃。**不许复用 `ParsePlayerRedisReply`**:它只判 `valid`(`player_scene.cpp:51`),实体槽位复用后会让另一个玩家去跟随;它还只认 `REDIS_REPLY_NIL`(`:47`),对 HMGET/MGET 的数组回复判不出"key 不存在"。

- `RefreshMembership(player, then)`
  1. Redis 未就绪时打 WARN 并返回;先捕获 `playerId = GuidForLog(player)`。
  2. `HMGET team:player:%llu tid epoch`,回调先按上面的通用规则核对实体。
  3. **三态判定**(纯函数 `ParseTeamIndexReply(reply)`,逐个元素先判 type 再读 `str`):
     - `reply == nullptr`、`REDIS_REPLY_ERROR`、或不是 2 元素数组 → **未知**:不改组件，也不继续;
     - `REDIS_REPLY_ARRAY` 且两个元素都是 `REDIS_REPLY_NIL`(key 不存在：离队后 24h 过期、队伍整体过期或被淘汰)→ **无队**:`ApplyMembership(player, 0, 0, keyMissing=true)` 移除组件并做 AOI 降级，与 Go 侧 §C.6"索引缺失即无队"口径一致;
     - 元素是 STRING → 解析十进制 tid、epoch,`ApplyMembership(player, tid, epoch, false)`。
     之后调 `then(player, tid)`。
- `ApplyMembership(player, tid, epoch, keyMissing)`
  - `keyMissing` 时无条件按 tid=0 处理(旧 epoch 已无从比较;key 重建时 epoch 用 Redis TIME 毫秒数 + 1 起种，必然大于旧值，所以不会回退)。
  - 已有组件且 `epoch <= comp.membership_epoch` 时忽略。
  - 否则：记下 oldTid;`tid≠0` 就 emplace_or_replace `TeamId`,`tid=0` 就 remove。这条路径由事件驱动，不在 per-tick 路径上，符合 AGENTS §7 #5。
  - oldTid≠tid 时执行 `RefreshTeammateAoi(player, oldTid, tid)`(§F.4)。
  - 纯判定抽成 `ShouldApplyMembership(curEpoch, hasComp, incomingEpoch, keyMissing)`,方便单测。
- `OnEnteredScene(player)`:`RefreshMembership(player, then=[](p,tid){ tid≠0 → LoadTeamInfo(p, tid, allowFanout=true) })`。
- `RefreshAndFollow(player)`:同上，但 `allowFanout=false`。
- `LoadTeamInfo(player, tid, allowFanout)`
  - `GET team:%llu`,解析 `TeamInfo`。解析失败或回复错误 → 未知并返回。
  - 回复是 NIL(投影缺失)→ 再发一跳 `EXISTS team:rec:%llu`:返回 1 → 记录还在，投影只是丢了，视为未知并返回;返回 0 → 记录也不在，按 `ApplyMembership(player, 0, 0, keyMissing=true)` 处理;回复错误 → 未知。
  - 校验 `team_id` 一致、members 含自己，否则返回。
  - `leader_id==self` 且 `allowFanout`:对 members 中每个 `m≠self`,查本地实体，存在就 `RefreshAndFollow(m)`,不在本节点就跳过(DV-6)。
  - `leader_id≠self`:`CheckFollowLeader(player, leader_id)`。
- `CheckFollowLeader(player, leaderId)`:把现有 `OnGetLeaderLocation`(`player_scene.cpp:100-183`)迁移过来并加守卫:
  - `IsInBattle` → 跳过;
  - **会话仍然活着才跟随**:`PlayerSessionSnapshotComp` 存在、`SessionMap()[snapshot.gate_session_id()] == playerId`(照 `player_lifecycle.cpp:290-301` 的判法)、实体没有 `UnregisterPlayer` 标记;否则跳过。队长扇出时，断线宽限期内仍绑在旧 session 上的成员实体不会拿旧 `gate_session_id` 去请求 SceneManager(否则会改写离线玩家的 location,还会产生一次无效的 gate 路由);
  - **两跳读两个 key**:先 `GET battle:lock:{%llu}`(self),再 `GET player:{%llu}:location`(leaderId)。两把键属于不同玩家、不同 slot,不能放进一条 MGET(2026-10-31,[玩家态 Redis 集群化](redis-player-store-cluster.md) §5.3)。`battle:lock:{<self>}` 存在或读失败 → fail-closed 跳过(与 `IsInBattle` 取或)。原因：登录时新实体的 `InBattleComp` 由 `PlayerBattleSystem::OnPlayerEnterScene` 异步重建(`player_lifecycle.cpp:431`,先 GET 挂起结算 `player_battle.cpp:1425-1438`,再在 EVAL 回调里 emplace `:965-976`,共 2 跳),组队链(`:408` 先发出)现在是 3 跳才走到 `IsInBattle`,只是碰巧晚于冻结重建;以后任一方合并跳数，战斗在途的玩家重登就会被拉去队长场景。直接读锁不依赖这种巧合;
  - `loc.zone_id() != GetZoneId()` → 跳过，记指标 `cross_zone`;
  - `loc.node_id() != std::to_string(GetNodeInfo().node_id())` → 跳过，记指标 `cross_node`。`PlayerLocation.node_id` 是 string(`proto/scene_manager/storage.proto:10`、`:19`),值来自 `scene:<id>:node`(`enterscenelogic.go:611-612`),scene_manager 按 `strconv.FormatUint(..., 10)` 写十进制(`load_reporter.go:136`);
  - 场景相同或 `scene_id==0` → 返回;
  - 否则沿用 `:136-178` 的会话、gate、SceneManager 请求组装，`set_zone_id(loc.zone_id())`。
  - SceneManager 拒绝时只记日志，队员留在原场景。

**防止循环**:只有队长**自己进场**时才扇出;扇出触发的 `RefreshAndFollow` 一律不再扇出。成员被拉到队长的场景后，自己的 `HandleEnterScene` → `OnEnteredScene` 发现和队长同场景就停止。

**收敛性**(提交 → 读 location → 发事件):team 的投影写入时刻早于它读成员 location 的时刻。成员在别处加载时，加载晚于 location 写入(scene_manager 先写 location,见 `enterscenelogic.go:417-426`),也就晚于投影写入，所以拉取一定能看到新投影。事件丢失不影响正确性，只影响 TeamId 的及时性。*(2026-12-11 修订:这个「及时性」原先没有上限,丢了就旧到下一次进场;现在由重试与定期对账收敛,见本节末「组队读什么时候再读」)*

#### C++ 协程工具链核实与标准 task 迁移（2026-11-05）

第一批只涉及 `CheckFollowLeader` 到 `ReadLeaderLocationForFollow` 的两次异步 Redis GET。最初因两套工具链缺标准执行库而暂缓，随后先以仓库锁定的 Boost.Cobalt 实施，并于 2026-12-23 统一迁为纯 header-only `boost::asio::awaitable<T>`（对外经 `loop_async::Task<T>` 别名暴露，已移除 Boost.Cobalt 源码编译与镜像接线）。以下工具链门禁留给日后迁移 C++26 标准 `std::execution::task` 时使用。

- Windows 的 VS 2026 `v145` 工程已用 `/std:c++latest`。实测默认 MSVC 14.51 和本机已有的 14.52 都缺 `std::execution::task` 与 `schedule`、`connect`、`start`、`get_stop_token`。Linux 固定 Debug SDK 的 GCC 13.4.0 / libstdc++ 13 在 C++23 下同样缺这些接口，也不识别 `-std=c++26`。两边的 `std::stop_source`、`std::stop_callback` 编译和运行探针均通过。[C++ 工作草案](https://eel.is/c++draft/exec.task) · [MSVC STL 实现跟踪](https://github.com/microsoft/STL/issues/4768)
- [ ] **TODO（C++26 发布后）**：Windows 和 Linux 的正式工具链都支持 `std::execution::task` 后，把节点协程任务沿 `loop_async::Task<T>` / `LoopTaskScope` / `AwaitCallback` 迁移到标准 `task`。先实际编译并运行接入 muduo EventLoop 的探针，验证同 loop 启动与恢复、等待期间 loop 可推进、回包顺序及本地取消。迁移后重跑跟随、镜像进场、角色授权、交接、战斗锁、会话释放、存盘/认领、疏散改派、etcd 注册、号段、创建许可、PVE 慢脑，以及 AOI 与 Redis 回归。持久排空必须区分本地停止与远端写入终态。

#### 第一批 C++ 跟随协程

成员读取使用当前的 SQL 权威接缝。Scene 从 `TeamNodeService.rpc` 发现 Match 同端口提供的 `TeamAuthority`，核对原入场身份及签名后才发起跟随。该连接属于启动弱依赖。本地配置与 K8s `node-config` 都登记此前缀。启用 K8s 网络策略时，Match 的 gRPC 口允许三类 Scene 工作负载发起此调用。

`CheckFollowLeader` 仍是发起一次检查的入口。Scene 的 `SceneTaskScope` 在所属 loop 启动 `loop_async::Task<void>`（当前为 `boost::asio::awaitable<void>`），由 `FollowLeaderAsync` 顺序读取本人战斗锁和队长位置。两个玩家键分属各自 slot，只有第一跳明确收到 NIL 才发第二跳。每次完成后核对原实体句柄和 `player_id`，第二次完成后重查战斗、交接、换图在途和会话。跨等待只携带身份值及已取得的自有结果。队伍 SQL 权威查询、签名、入场身份、成员应用规则仍由原入口处理。

GET 继续调用 `tlsPlayerRedis.command`。结果区分字符串（含空串）、NIL、Redis 错误、未接纳、空回复和本地停止，另保留意外回复类型供战斗锁守卫诊断。借用的 `redisReply` 在回调返回前按长度复制，Redis 层沿用现有重试、背压及关闭规则。提交中重入的结果暂存到提交返回后再交付，正常回包在同一个 Redis 回调栈恢复。停机取消本地等待，已发出的命令仍由 Redis 层收尾。迟到回复只持等待状态的弱引用。执行与停机见 [Scene 线程模型](scene-node-threading-model.md)。

同场景仍调用 `RegroupToLeader`。不同场景从当前会话组装 `RequestSceneChange`，沿用 Gate 实例、`playerRequested=false`、在途登记、关联号及失败清理，`request_id` 继续留空。Java 0.1.0-SNAPSHOT 保持原先的本地队长查询与本地换图，未新增客户端或双端行为差异。

#### 组队读什么时候再读(2026-12-11;未编译、未测试)

**问题**。scene 手里的 `TeamId` 是组队权威(match 的 SQL)的本地缓存,只靠 `PlayerTeamRefreshEvent` 催着刷新。这个事件只发一次,
丢在哪一段都没人补发:

| 丢在哪一段 | 例子 |
|---|---|
| 提交之后、发出之前 | match 进程在事务提交与写 Kafka 之间崩溃;`refreshScene` 读不到玩家位置、找不到目标 scene 节点、写 Kafka 失败或超过 3 秒预算 —— 都只记日志和指标 |
| 收到之前 | 玩家正在换节点,事件发到了旧节点,旧节点找不到人就丢弃 |
| 收到之后 | scene 回头去读权威时挑不到 match 节点、调用失败、权威回「这一次读不到」 |

丢一次,缓存就停在旧值,直到玩家下一次进场。这期间,已经离队、被踢、队伍解散的人跨区传送每次都被拒(`kZoneTravelInTeam`),
同队免费代打按旧队伍判,队友视野和跟随也按旧队伍。同日早些时候先补过一版「最多重试 5 次、用尽放弃」,只管得住最后一段,
而且用尽之后照样停在旧值,所以当天就换成了下面的做法。

**做法**。事件只当提示,缓存对不对由 scene 自己反复去核对。规则三条(`player_team.cpp` 的 `MembershipReadScheduleComp`):

1. **没读成就再读,不放弃**:间隔 1、2、4、8、16 秒,之后一直 30 秒。
2. **读成了,隔 5 分钟再对一次账**,按玩家号错开最多 59 秒。进场、组队事件、声明跟随触发的读,读成了也从头计时,常走动的玩家几乎走不到这一步。
3. ~~**按缓存的队伍拒绝了玩家,当场就对一次账**(`RequestZoneTravel` → `ReconcileMembership`):这一次照拒,玩家再点就按新的成员关系判。
   读的频率由 gate 的按消息限流兜住(默认每秒 3 次)。~~
   *(2026-12-18 作废:跨区传送不再按缓存判,每次先读权威,见下一小节「按成员关系放行或定价:先读权威再派发」;`ReconcileMembership` 已删除。)*

**一次读怎么收尾**。完成回调只有两个出口:能用就结清、排下一次对账;用不了就排重试。所以玩家在本节点期间总有一次读排着或在途,链条不会断。
「用不了」包括:挑不到节点、请求签不了名、调用失败、回复的摘要或签名不对、带内 `retry`、回复自相矛盾(没有队伍却带着队伍记录、记录缺字段、
名单里没有本人或队长、同一个 epoch 给出两支队伍)、比已经应用的快照还旧。改之前只有挑不到节点、调用失败、带内 `retry` 三种会再读,其余都是静默返回。
只有一种情形不再读:入场资格已经换代或撤掉。新一代资格激活后会再走 `OnEnteredScene`,那里会重新读。

**两个容易写错的地方**:

- **只有更晚发出的读才能结清。** 每次读带一个本线程单调递增的发出序号。反例:事件 1 的读在途,事件 2 的读挑不到节点、没读成;
  随后事件 1 的读成功了,但它看到的权威不含事件 2 的变化。这时撤掉重试,缓存就停在旧值。
- **结清时要把没做成的事接过来。** 进场触发的读本来还要带人跟随(队长还要扇出)。它没读成,接着一次「只对账」的读成了:
  只按对账往下走,跟随就丢了。所以排程里记着没读成的读里要求最高的那一步,由结清它们的那次读补做,只补一次。

**水平扩展**。排程只是玩家实体上的一个运行时组件,不存盘、没有协调者,加 scene 节点就是把玩家分摊开;match 侧这条读不留状态,
任何副本都能答,按 CPU 加减副本。错开用玩家号取模,不用随机数,同一批进场的人不会同时去读。压力按在线人数算得出来:
每名玩家约 330 秒一次,一万人在线约 30 次/秒,每次是一个按玩家号走索引的短事务,加一次向 data_service 核验入场资格。
组队服务整体不可用时,每名玩家最多 30 秒试一次;日志只在连续第 1、2、4、8……次没读成时各记一行,第 8 次(约一分半)起是 WARN。对账纠正了缓存时记一行
`metric=team_membership_corrected_by_reconcile`,组队事件丢得多不多看它。

**否决的做法**:

- 在 match 侧加发件箱(同事务写表,另起投递):只补得了「提交之后、发出之前」这一段,后两段还得靠 scene 自己重读;既然 scene 反正要能自己核对,多一张表和一条投递链没有多换来什么。
- ~~跨区传送前同步问一次权威:传送从此依赖 match 在线;「在队伍里不能跨区」是玩法约束,不涉及资产,不值得。
  Java 版是每次现读、读不到回 3027;两版的返回码相同,差别只在丢了事件之后的第一次点击。~~
  *(2026-12-18 改为采纳:负责人要求放行与定价按权威此刻的值判,不留窗口;做法见下一小节,C++ 与 Java 从此同为每次现读、读不到回 3027。)*
- 周期缩到 1 分钟:一万人在线从约 30 次/秒涨到约 167 次/秒,只换来极少数丢了事件的人早几分钟更新。上面那行日志多起来时,先查事件丢在哪一段,再考虑缩周期。
- 重试若干次后放弃:见上面的问题一段。

~~**还剩的窗口**。事件丢了、玩家又什么都没做时,缓存最多旧约 6 分钟。这段时间里刚离队的人还能享受同队免费代打,刚入队的人跨区传送拦不住;
两件事都不产生重复的资产,也不致双主,所以不再为它们加同步读。~~
*(2026-12-18 已消除:这两件事不再看缓存,见下一小节。缓存最多旧约 6 分钟仍然成立,但只影响跟随和队友视野。)*

**验证**(未编译、未运行):`cpp/tests/cross_zone_test/player_team_follow_test.cpp` 的 `PlayerTeamMembershipRead*`。用进程内的假组队权威走真实的
gRPC 与签名核验:八种用不了的回答都不动缓存并再读;没有新触发时重试自己读回来;
结清的先后与补做只发生一次。退避与错开的秒数是纯函数,直接断言。(原有一条「跨区传送被拒一次之后缓存改对」的用例随规则第 3 条作废,2026-12-18 换成下一小节的用例。)

#### 按成员关系放行或定价:先读权威再派发(2026-12-18;未编译、未测试)

**需求分析**。有两类客户端请求,结果取决于「此刻谁和谁同队」:

- 放行:在队伍里不能跨区传送(`TravelToZone`)。
- 定价:宗师开了「同队免费」时,队友找他代打装备、代制典籍不收手工费;摊位列表和打造预览要把这件事显示出来。

到 12-11 为止,这两类都按 scene 缓存的 `TeamId` 判。缓存有三处不准,上一小节的重试与对账只管得了第一处:

| 不准在哪 | 后果 |
|---|---|
| 自己的入队 / 离队事件丢了,最长约 6 分钟后才对上账 | 刚入队的人能跨区;刚离队的人还能免费,宗师白干 |
| 别人入队、离队不通知自己(刷新事件只发给 `TeamId` 变了的人) | 只能拿两个人的 `TeamId` 比,比不出「他刚离开我的队」:离队那一方的事件丢了,这边照样判同队 |
| 比 `TeamId` 要两个人的实体都在同一个 scene 节点上 | 多节点部署时,同队的两个人不在一个节点,免费不生效:加节点会让玩法规则失效 |

另有一处和缓存无关、但出在同一条链上:提交请求里不带价格。买家看到「免费」或 50 银两,点下去的时候宗师刚调了价或者刚离队,
服务器按新价扣,买家付了一笔没同意过的钱。别的购买(挂机月卡、背包扩容、方案槽位)都带 `expected_price`,这里漏了。

要达到的结果四条:判断用权威此刻的值;读不到权威就不放行、不免费;买家不会付超过自己看到的价;scene 加节点不改变结果。

**设计分析**。做法五件事。

1. **入口先读再派发。** 客户端消息进 scene 只有一个入口(`SceneHandler::ProcessClientPlayerMessage`)。结果取决于队伍名单的请求走到派发那一步时,
   不调 handler,先发一次 `ReadMembership`;读完(成不成都)从头再走一遍入口,这一遍才调 handler。等读的时候应答由 `RpcDoneCallback` 接管,
   scene 的 loop 照常处理别的消息。哪些请求要读,登记在 `cpp/nodes/scene/handler/rpc/player/player_team_roster_gate.h`:

   | 请求 | 什么时候读 | 名单用在哪 |
   |---|---|---|
   | `TravelToZone` | 每次 | 在队伍里就拒绝 |
   | `ListCraftProxyStalls` | 每次 | 给每个摊位标「你可以免费」 |
   | `PreviewEquipmentCraft` | 点名了代打宗师 | 预览报出免费之后的价 |
   | `CommitEquipmentCraft` | 点名了代打宗师 | 按名单定价、扣费 |
   | `CraftSkillBook` | 点名了代制宗师 | 按名单定价、扣费 |

2. **名单只活在这一次 handler 调用里。** 读到的名单装进 `TeamRosterForRequest`(栈上的作用域对象,`team_roster_for_request.h`),handler 返回就没了。
   它不是实体上的组件。handler 问它两件事:这名玩家此刻在不在队伍里;某个玩家是不是他此刻的队友。没装名单时两个问题都答「不知道 / 不是」。
   实体上的 `TeamId` 还在,只给跟随和队友视野用。
3. **只读买家一个人的记录就能判同队。** `ReadMembership` 回的是整支队伍的记录(队长和全部成员,最多 5 人)。名单里有宗师就是同队,
   不需要宗师的实体在本节点,也不用再读宗师那一份。
4. **买家带上愿付的上限。** `CommitEquipmentCraftRequest`、`CraftSkillBookRequest` 各加一个字段 `max_proxy_fee_gold`,客户端填自己看到的报价
   (装备填预览的 `proxy_fee_gold`,典籍填摊位列表里的价,同队免费填 0)。服务器此刻要收的比它高就拒绝(`kEquipProxyFeeChanged`),什么都不扣;比它低照实际收。
5. **等读有时限。** 有请求在等的读最多等 1500 毫秒(`kRosterReadForRequestDeadline`),到时按没读成处理。后台的读不用这个时限。

没读成(组队服务不可用、超时、回复核对不过)时,入口照常调 handler,只是不装名单:

| 请求 | 没读成时的结果 |
|---|---|
| `TravelToZone` | 拒绝,回 `kZoneTravelTargetBusy`(和 Java 版同码 3027) |
| `ListCraftProxyStalls`、`PreviewEquipmentCraft` | 不标免费,按摊位标价显示 |
| `CommitEquipmentCraft`、`CraftSkillBook` | 按摊位标价算;买家的愿付上限够就成交,不够(他看到的是免费)就拒绝 |

第三行的意思是:组队服务不可用时,找宗师代打照样能做,只是没有同队优惠;原本看到免费的买家不会被悄悄收费。

**思想分析**。几个取舍和各自的理由。

- **等待放在入口,handler 不动。** handler 仍然一口气同步做完,所以请求号台账不用加「处理中」状态(`client_request_ledger.h`),打造、制书的扣料扣费一行不用改成异步。
  同一个键的重发要么在 gate 排在后面,要么各自读完再逐条执行,后执行的按重放作答。
- **缺省是拒绝。** 名单不在就不放行、不免费。将来谁写了一个用名单的 handler 却忘了在入口登记,功能直接不通,测试马上发现;不会悄悄退回按旧数据放行。
- **过时的名单没有地方放。** 名单是请求级数据,不进 registry([组件规则](ecs-component-access-rules.md)「哪些数据进入 registry」)。
  名单缓存在实体上,迟早有人拿它做判断;现在想拿也拿不到。
- **价格的确认由买家带来,服务器不记。** 服务器不保存「上次给他报的是多少」,所以预览在一个节点、提交在另一个节点(中间换了节点)也成立,scene 仍然可以随意加减。
- **便宜了照收,贵了才拒。** 买家同意的是「最多付这么多」。宗师降价、两人刚组上队,没有理由让买家再点一次。
- **读不到权威时,不依赖它的事照常做。** 所以没读成不是整条拒绝,而是不给优惠。只有跨区传送本身就由成员关系决定放不放,才整条拒绝。

没有采用的做法:

| 做法 | 为什么不用 |
|---|---|
| 看缓存「够不够新」,比如 1 秒内读过就算数 | 拿时间窗口当一致性,窗口内的变化照样漏;窗口该多大也说不出道理 |
| 借用交接时的「稍后重投」:先让 gate 等一下,读完等它重投 | gate 重投是 200 毫秒一拍,每条这类请求平白慢 0.2 到 0.45 秒;重投到达时名单已经是零点几秒前的,又回到上一条的时间窗口 |
| 入队、离队时给全队发刷新事件,让每个人的缓存都新 | 事件还是会丢;收到事件的非队长会走一遍跟随,旧客户端可能被瞬移到队长脚下,改了跟随的语义 |
| 显示用缓存,只有扣费时现读 | 最常见的流程就不对:买家先建队、宗师后加入,宗师入队的事件不发给买家,买家打开列表看不到「免费」 |
| 把玩家 handler 的接口改成可以晚回包 | 要改生成器和全部 handler 的签名,幂等台账要加「处理中」;只为五个请求不值得 |
| match 入队时反查「这个人是不是正在跨区」,两边各设标记再查对方 | 跨两个服务、两种存储的双向栅栏;而「在队伍里的人一定在本区」本来就不是不变量(漏洞分析第 1 条) |
| 读不到权威时放行、照免费 | 组队服务一抖动规则就失效;宗师的钱按一份没核对过的名单免掉 |

**漏洞分析**。逐条想过的缺口和结论。

1. **读完到执行之间的间隙。** 应用名单和执行 handler 在同一个回调里同步完成,中间不让出线程;间隙只剩 match 读库到 scene 收到回复这一段,几毫秒。
   这几毫秒里成员关系变了,判断用的是变之前的值:恰好这时入队的人能跨区走,恰好这时离队的人这一单还免费。
   - 跨区那一边不产生新的状态。match 入队只按归属区校验(§D.3),人在别的区做客时本来就能加入本区的队伍(跨区传送设计 CZ-6),
     跟随遇到不在同一区的队长只记一条指标。「在队伍里的人一定在本区」从来不是不变量;这条规则管的是「在队伍里时别走」,按点击那一刻的权威判就够了。
   - 免费那一边:他几毫秒前确实是队友。
2. **重发遇上读不到权威。** 首次执行成功、回包丢了,客户端带原键重发,这次权威读不到。入口照常调 handler,handler 先查台账,按第一次的结果重放,
   不会把一笔已经成交的单说成没成交。没读成时入口不自己写拒绝、而是交给 handler,就是为了这个。
3. **扣着的请求连累别的请求。** gate 的场景 lane 对请求-响应消息单飞:这条没回包,同一会话后面的请求排着,每条最多排 2000 毫秒(`kMaxSceneLaneWait`),
   超了回 1003。读的时限 1500 毫秒比它小,排着的请求不会因为前面在读而超时。两个常量的注释互相指着,改一个要看另一个。移动等单向消息不排队,照常处理。
4. **等读的时候玩家状态变了**(换了会话、开始退出、开始交接、功能被热关停)。读完是从头走入口,这些闸全部重判;交接在途时照旧让 gate 重投到新节点,
   新节点再读一次。gate 到 scene 的连接断了就不执行:应答送不回去,这条请求算没收到。
5. **宗师这边的条款是另一份缓存。** 手工费和「同队免费」开关,宗师在本节点时读他的实体,不在时读共享目录(5 秒一刷)。宗师刚涨价、刚关掉免费而目录还没刷到,
   买家按旧条款成交:这是摊位目录本来的语义,报价有效到目录刷新。反过来,目录已经是新价而买家看的是旧价,由愿付上限挡住。
   *(2026-12-19 修订:上面「5 秒一刷」只在宗师那次写目录确实写成了的时候成立。复核时查到写目录是发了就不管,丢一次,别的节点就一直按旧条款成交,
   没有时限。当天已修:写入要等 Redis 确认,没确认的每拍重发,宗师在线时每次整表读回还按实体对账,见
   [craft-proxy-offline-and-support-enhance.md](craft-proxy-offline-and-support-enhance.md) 第 7 节。修完之后才是真的最长一个刷新周期。)*
6. **反复点,把组队服务读垮。** 这五种请求每条读一次。同一会话同时只有一条在途(gate 单飞),频率由 gate 的按消息限流兜住;读是按玩家号走索引的点查。
   客户端只在打开界面、切页、手动刷新时拉摊位列表,不轮询。
7. **回复被伪造、重放、乱序。** 这次读和后台的读是同一段代码(`ApplyMembershipReply`):请求和回复都带签名,回复绑定请求摘要,比已应用的快照旧的不用。
   「比已应用的旧」一律按没读成处理,包括两次读的回复到达顺序反了、其实更新的那份已经应用的情形。这种情形要两次读之间名单恰好变了才会出现,
   按没读成只是这一下不给优惠,所以没有为它再加一套「谁先发出」的判定。
   交给 handler 的名单只在回复说「在队伍里」(`team_id` 不为 0)时才取成员,和写进 `TeamId` 的是同一个字段:
   回复说不在队伍里却夹带了成员,名单照样是空的(2026-12-19 复核时补)。
8. **名单串到别人的请求上。** 作用域对象记着是哪名玩家的名单,对不上就答「不知道」;handler 是同步的,它返回时名单已经析构。
   入口第二遍是重新按会话找玩家实体的,所以只把名单装给读它的那个实体:等读的这一会儿会话万一换了人,别人的名单不会被装上。

**水平扩展**。scene:名单不落在实体上,判同队不要求对方在本节点,任何节点都能独自判,加节点不改变结果(之前恰恰相反)。
match:`ReadMembership` 不留状态,任何副本都能答,按 CPU 加减副本。读的压力按操作算、不按在线人数算:只有这五种请求触发,每次一个点查。

**步骤分析与执行步骤**。

| 步骤 | 文件 |
|---|---|
| 名单的作用域对象 | `cpp/libs/services/scene/player/system/team_roster_for_request.h`(新) |
| 为请求读名单:回话恰好一次、短时限;完成回调拆成 `ApplyMembershipReply` | `player_team.{h,cpp}`(新增 `ReadRosterForRequest`,删掉 `ReconcileMembership`) |
| 哪些请求要读 | `cpp/nodes/scene/handler/rpc/player/player_team_roster_gate.h`(新) |
| 入口:正文搬成 `DispatchClientPlayerMessage`,新增 `HoldForTeamRosterRead`(2026-12-21 改名 `HoldForReadsBeforeDispatch`:代工请求在读完名单之后还要现读摊位目录,见 [craft-proxy-offline-and-support-enhance.md](craft-proxy-offline-and-support-enhance.md) §8) | `cpp/nodes/scene/handler/rpc/scene_handler.cpp` |
| 跨区传送按名单判 | `player_lifecycle.cpp` 的 `RequestZoneTravel` |
| 代打定价按名单判、核对愿付上限 | `player_craft.cpp`、`player_equipment_v1.cpp`(两份 `ShareActiveTeam` 删掉) |
| 协议 | `proto/scene/player_bag.proto`(`CommitEquipmentCraftRequest.max_proxy_fee_gold = 5`)、`proto/scene/player_skill.proto`(`CraftSkillBookRequest.max_proxy_fee_gold = 7`) |
| 提示码与文案 | `tools/scripts/craft_proxy_fee_changed_tip_xlsx_patch.py`,已写入 `Tip.xlsx`(`EquipProxyFeeChanged`)、`TipText.xlsx`、`UiText_Game.xlsx`(`GAME_PLAYERFEATURES_0186`) |
| 客户端 | `PlayerFeaturesClient.Crafting.cs`、`SkillCraftClient.cs`(下单带愿付上限,被拒后重拉摊位列表)、`PlayerFeaturesClient.cs` 与 `SkillBookMapper.cs`(新码的文案)、`SkillCraftWindow.cs` |
| 单测 | `player_team_follow_test.cpp`、`player_handoff_gate_test.cpp`、`player_craft_quality_test.cpp`;客户端 `SkillCraftClientTests.cs`、`EquipmentCraftClientTests.cs` |
| 冒烟(2026-12-19 补) | `robot/team_smoke_scenario.go` 新增 S5b,`robot/travel_smoke_wire.go` 加一个取空回包的小函数 |

协议和配表都改了:先生成(导表、proto、客户端同步)再编译。
生成、编译、单测、联机的步骤见 `docs/PROGRESS.md` 2026-12-18 这一条。跨区传送从此要求 scene 连得上组队服务(match)并配了场景签名密钥,否则一律回 3027,冒烟环境要带上 match。

**谁来验、什么时候验、红了怎么办**(2026-12-19 补)。入口的两遍派发(`HoldForTeamRosterRead`,2026-12-21 改名 `HoldForReadsBeforeDispatch`)在节点层,没有单测宿主(节点层入口历来如此),
所以它由冒烟门禁 `tools/scripts/smoke_gate.ps1` 的两个场景从两头守着,每次过门禁都会跑到,不靠人记得去点:

| 检查 | 守的是什么 | 红了说明什么 |
|---|---|---|
| `team_smoke` 的 S5b(本次新增):队员在队伍里点跨区传送 | 扣住请求 → 读权威 → 再派发 → 按名单拒绝,回 `ZoneTravelInTeam` | 回「目标区服繁忙」= scene 没读到组队权威(连不上 match、签名密钥没配、读超时);一直没回包 = 接管了应答却没回,看 scene 的 `cpp_node_rpc_server_reply_anomalies_total{kind="abandoned"}` |
| `travel_smoke`(原有):不在队伍里的人跨区往返 | 同一条路的放行分支:读到「不在队伍里」之后照常交接 | 同步被拒且码是「组队中」或「繁忙」= 名单读错或没读到 |
| `cross_zone_test` 的 `PlayerTeamMembershipReadTest.Roster*`、`TeamRosterForRequestTest.*`、`PlayerTeamRosterGate.*`,`bag_test` 的 `PlayerCraftQualityTest.V5TeamFreeProxy*` | 读名单回话恰好一次与短时限、名单作用域、哪些请求要读、按名单定价与愿付上限 | 对应那一层的逻辑改坏了 |

找宗师代打、代制经过入口的那一段和跨区传送是同一段代码,没有另配冒烟场景(要先把一个机器人练成宗师);定价本身由上表最后一行的单测守着。
2026-12-21 修订:这句话对代工请求不再完全成立。代工请求读完名单之后多了一步「现读摊位目录」再派发
([craft-proxy-offline-and-support-enhance.md](craft-proxy-offline-and-support-enhance.md) §8),这一步跨区传送的冒烟走不到。
它能单测的部分都有单测(`PlayerTeamRosterGate.ProxyCraftRequestsNameTheMasterWhoseStallIsReadFirst`、
`PlayerCraftQualityTest.ProxyOrderForAbsentMaster*`、`PlayerCraftQualityTest.ProxyStallReadForRequest*`)。入口把它们接起来的那一段,
同日补了冒烟场景 `craft-proxy-smoke`(`robot/craft_proxy_smoke_scenario.go`,已进门禁的运行清单)来守:一个机器人用 GM 发的材料亲自制书到宗师档再开摊,
另一个找他代制,其中宗师下线之后的那几单走的就是「读名单 → 读目录 → 再派发」。上面「没有另配冒烟场景」一句到此作废。
场景测不到的(宗师在同区另一个 scene 节点上改价)与验证办法写在那份设计稿的 §8.4 第 6 条与 §8.6。
读缓存队伍号的地方,12-19 全仓搜过一遍,只剩跟随(`team_follow_system.cpp`)和队友视野(`aoi.cpp`、`player_team_aoi.cpp`)两处,都不涉及放行和钱。

**Java 版**。跨区传送本来就是每次现读。同队免费只认买家一侧现读的名单、愿付上限这两件未做,记在 Java 仓 `PARITY.md`。

### F.3 Go 侧发送 `PlayerTeamRefreshEvent`
1. 只发给 tid 发生变化的玩家:J、L 集合，解散时为全员;另外 S_HEAL_ORPHAN 成功的玩家(GetMyTeam 或 Mutate 发现记录已过期)、`{-2}` 修复提交里被移出的成员也发。
2. `playercontract.LoadLocation`(§A.2),为空就跳过(玩家不在场景，下次进场会拉取)。
3. 用新增的 `SceneNodes.EntryOf(zone, nodeId)` 取 `NodeEntry{NodeId, NodeUuid}`(`go/match/internal/discovery/node_watcher.go:41-49`;现在只有 `EndpointOf`,见 `:239`)。uuid 为空时**不发**,只记指标。这是 AGENTS §7 #2 防僵尸要求的 fail-closed。
4. `kafkacmd.SceneCommandMessage(nodeId, key=player_id, value=SceneCommand{...})`(`go/shared/kafkacmd/command_topic.go:223-235`),复用 match 已有的 Kafka writer。writer 自带 `CommandPartitionBalancer`,会遵守指定分区(`servicecontext.go:133-151`)。
5. event_id 用生成的常量，不要照 `leasemonitor.go:218-220` 那样手写。

### F.4 AOI 队友优先
- **改之前的状态**(设计时写的,行号也是当时的):只在进入视野时判定(`cpp/libs/services/scene/spatial/system/aoi.cpp:24-37`、`:112`、`:119`)。`AddAoiEntity` 对已有条目只升不降(`interest.cpp:87-95`)。`UpgradePriority` 在生产代码里没人调(`interest.cpp:145-160`)。没有从 kTeammate 降级的接口，`UnpinAoiEntity` 只处理 pinned(`interest.cpp:131-143`)。
- **生效条件**:双方都有 TeamId,且 team_id 非 0 并相等。它**只影响容量满时的淘汰顺序，不保证可见**(`interest.cpp:97-114`)。
- **新增 `InterestSystem::DowngradePriority(watcher, target, from, to)`**:条目当前优先级等于 `from` 时才改成 `to`,不影响 kPinned。声明加在 `interest.h`,测试 mock `cpp/tests/aoi_test/interest_system_mock.cpp` 同步实现〔这份 mock 2026-12-22 已删〕。
- **`RefreshTeammateAoi(player)`**(2026-12-25 改成按关注关系找人;此前取 player 当前格及六个邻格里的全部实体):
  - **按已有的关注关系找人**,写法同 `aoi.cpp` 的 `DropDistantSpatialSources`。两张索引各管一个方向，**两个方向分别修正**:
    - 我关注的(`AoiListComp(player)` 的每个条目 o):同队 → `UpgradePriority(player, o, kTeammate)`;不同队且标签是 kTeammate → `DowngradePriority(player, o, kTeammate, kNormal)`;
    - 关注我的(反向索引 `AoiWatchersComp(player)` 的每个观察者 o):同上，方向相反。
  - **为什么不能只看自己的兴趣表**。兴趣条目可能不对称：对方表里有我、我表里没有对方(容量满被淘汰，或 `CanSee` 单向)。只有 tid 变化的我会收到事件，若只遍历我的表，对方表中关于我的条目就永远得不到修正(入队时停在 kNormal,离队后残留 kTeammate,直到离开视野)。
  - **为什么不能按格子找**。距离超过 100 m 才出视野，本格加六个邻格只保证覆盖 50 m(`spatial/constants/view.h`)。相距 50～100 m、仍互相可见的两人可能已在七格之外：一人在 (40, 0),另一人从 (80, 0) 走到 (120, 0),相距 80 m,格子距离是 2,邻格只到 1。按格子找会漏掉他们，之后走近也补不上(`TryAddSpatialSource` 遇到已有的空间来源直接返回),要出了视野再进来才对。结果是满表时新队友被当成普通人挤掉，已经离队的人还占着队友优先。
  - 某一侧条目不存在就什么都不做，下次进入视野时 `DetermineAoiPriority` 会按当前 TeamId 判定。

### F.5 scene 侧不改的部分
- `PrepareBattle` / `BuildBattleSnapshot` 不改:`team_index` 由 match 改写(`player_battle.cpp:543-544`)。
- `kActorStateTeamFollow` / `kActorActionJoinFollow`(`actor_state.h:6`、`:13`)v1 不启用，暂离放 v1.1(J-12)。

---

## G. 在线态、展示信息与推送

### G.1 在线态
- **唯一真值**:`player:session:{<id>}`,只有 `SESSION_STATE_ONLINE` 算在线(`push.go:41-44`)。
- **不写进记录**(§11.6)。每次构建视图时，对成员和申请人批量 `MGET`;MGET 出错时整批按离线处理并记日志，照 guild online_status_resolver 的做法。
- **刷新时机**:
  1. 每次构建视图;
  2. 队员进游戏后调 `GetMyTeam{notify_online:true}`;
  3. 客户端面板打开期间每 30s 调一次 `GetMyTeam`。
- **不做离线主动推送**:player_locator 的租约到期事件只发给 gate(`leasemonitor.go:218-244`),没有业务服务可订阅的上下线事件。v2 可以让 player_locator 补发 presence 事件(J-27)。
- `in_battle`:按 slot 分组批量 MGET `battle:lock:{<id>}`,是咨询性判断。

### G.2 展示信息

| 字段 | v1 来源 |
|---|---|
| name | 恒为 `""`。scene 快照明写没有昵称组件(`player_battle.cpp:442-443`) |
| level、class_id | 构建视图时 MGET `PlayerAllData` 缓存，取等级组件和 `PlayerUint32Comp.class`(读法照 `player_class_backfill.go:26-41`)。**尽力而为**:缺失或解析失败填 0。玩家在线时等级会滞后到下次存盘。blob 体积待核实(J-11) |
| gender | 恒为 0。性别只在账号 blob(`proto/common/base/user_accounts.proto:10`),`PlayerAllData` 里没有性别组件 |
| SchoolName、CharacterId | 服务端不下发。门派名客户端只按 ClassId 推导(`TeamWindow.cs:347-348`),不受 gender 影响;**头像推导要求 `Gender == 1 或 2`**(`TeamWindow.cs:283-284`),v1 gender 恒 0,头像推导不出来(§H.4、J-29) |
| zone_id、join_seq | 记录 |

一次提交只构建一份"成员展示缓存",所有接收者复用。

### G.3 推送策略：整份视图 + 排序键，丢包靠拉取自愈
- **每个写 RPC 的回包都带调用者的最新视图**,客户端不需要再刷新一次，比 GuildClient 少一个往返。
- **推送**:提交成功后 `safego.Go` 异步推，整批总预算 3s。视图按接收者各生成一份:队长的带申请和发出的邀请，每个人带自己的 epoch。epoch 来源:提交后的推送用 S_COMMIT 返回值;不经提交的推送用 S_READ_MEMBERS,并且只推给 `tid == 本队` 的成员(§C.5)。**禁止**用 A 时刻读到的记录和 B 时刻单独读到的 epoch 拼视图。逐人调 `kafkautil.PushToPlayer`(`go/shared/kafkautil/gate_push.go:50`,空 `GateInstanceID` 会被拒，见 `:57`)。推送失败只记日志和指标，不影响 RPC 结果。
- **投递语义**:至多一次，玩家不在线就不推(`push.go:57-60`)。客户端靠 GetMyTeam 或 ListMyInvites 拉取自愈。
- **消息号**:`ClientPlayerTeamNotifyTeamSnapshotMessageId` 等，由生成器分配，代码只引用常量。
- **指标**(低基数，禁止把 player_id 作为 label):
  - `team_rpc_total{method,outcome}`
  - `team_commit_retry_total{op}`
  - `team_heal_total{kind}`
  - `team_push_total{kind,outcome}`
  - `team_scene_refresh_total{outcome}`
  - `team_match_total{outcome}`
  - `team_cross_zone_allowed`(gauge,观察开关混跑)

---

## H. 客户端接入契约(交给 ChatGPT)

> 本节是契约，服务端本次**不改**客户端仓。数值型消息号必须从服务端重新生成后的 `proto/message_id.txt` 读取，**禁止手写数字**(同一次生成里其他域也可能占号，具体数值只以重新生成后的文件为准)。
>
> **发布硬约束**:客户端组队功能必须在服务端 gate(以及路由服、match)**全量升级之后**才能对玩家可用。gate 不认识的 message_id 会被计为非法包，超过 `GATE_ILLEGAL_PACKET_THRESHOLD` 直接 `forceClose`(`cpp/nodes/gate/handler/rpc/client_message_processor.cpp:880-893`),而且不回包(客户端只会等到 15s 超时)。后果不是"组队不可用",而是**玩家被踢下线**;面板打开期间每 30s 一次的 GetMyTeam 会让它必然发生。客户端二选一:① 服务端全量升级后再发版;② 灰度：进游戏先调一次 `GetMyTeam{}`,超时或拿到外层 `ErrorMessage` 就停用组队入口，本次会话**不再发送任何** team 消息。

### H.1 生成工具(客户端仓，由 ChatGPT 修改)
- `tools/gen_proto.ps1` 的 `$files` 列表(`:36-39` 附近，guild 就是这么加的):加入 `proto/team/team.proto` 和 `generated/code/proto/tip/team_error_tip.proto`。team.proto 依赖的 `proto/db/proto_option.proto` 已在列表中(`gen_proto.ps1:53`)。
- `tools/gen_messageids.ps1` 的 `$whitelist`(`:30-33` 起，match 条目在 `:95-101`):加入 15 个 `<Service><Method>` 键。

| message_id 键(服务端 message_id.txt) | 方向 | 请求 → 回包 |
|---|---|---|
| ClientPlayerTeamCreateTeam | C→S | CreateTeamRequest → TeamResponse |
| ClientPlayerTeamGetMyTeam | C→S | GetMyTeamRequest → TeamResponse |
| ClientPlayerTeamApplyJoinTeam | C→S | ApplyJoinTeamRequest → TeamResponse |
| ClientPlayerTeamHandleApplication | C→S | HandleApplicationRequest → TeamResponse |
| ClientPlayerTeamInviteToTeam | C→S | InviteToTeamRequest → TeamResponse |
| ClientPlayerTeamRespondInvite | C→S | RespondInviteRequest → TeamResponse |
| ClientPlayerTeamListMyInvites | C→S | ListMyInvitesRequest → ListMyInvitesResponse |
| ClientPlayerTeamLeaveTeam | C→S | LeaveTeamRequest → TeamResponse |
| ClientPlayerTeamKickMember | C→S | KickMemberRequest → TeamResponse |
| ClientPlayerTeamTransferLeader | C→S | TransferLeaderRequest → TeamResponse |
| ClientPlayerTeamDisbandTeam | C→S | DisbandTeamRequest → TeamResponse |
| ClientPlayerTeamStartTeamMatch | C→S | StartTeamMatchRequest → TeamResponse |
| ClientPlayerTeamNotifyTeamSnapshot | **S→C 推送** | TeamSnapshotS2C |
| ClientPlayerTeamNotifyTeamInvite | **S→C 推送** | TeamInviteS2C |
| ClientPlayerTeamNotifyTeamEvent | **S→C 推送** | TeamEventS2C |

- 推送用 `GameClient.OnNotify(messageId, handler)` 注册(`GameClient.cs:273`)。它是覆盖语义，同一个 id 只能挂一个处理器，由 Team 适配器统一持有。

### H.2 调用顺序
1. 进游戏或重连成功后：先注册 3 个推送处理器，再调 `GetMyTeam{notify_online:true}` 和 `ListMyInvites`。
2. 打开面板时调 `GetMyTeam{}`,对应 `TeamUiRoot.RefreshRequested`(`TeamUiRoot.cs:26`);面板打开期间每 30s 调一次。
3. 队长审批:`HandleApplication{applicant_id, approve}`,对应 `TeamUiRoot.DecisionRequested`(`:27`)和 `TeamUiState.BeginDecision`(`TeamUiState.cs:117-127`)。
4. 需要 ChatGPT 在 TeamUiState 里补的入口：建队、按玩家 id 申请(点场景里的玩家)、邀请、邀请弹窗的接受和拒绝(用 `invite.team_id`)、邀请列表、离队、踢人、转让、解散、开战。
5. **同一时间只允许一个 team 请求在途，单飞守卫放在 Team 传输适配器层**,以 `GameClient.Call` 协程是否结束(onResp / onError 回调已到达)为准，**不以 UI 的 `IsBusy` 为准**。原因是 gRPC 回包按 message_id 先进先出匹配(`GameClient.cs:1072-1074` 入列、`:1157-1166` 取首条),而现有 `TeamUiState` 守不住单飞:
   - `SetSnapshot`(推送入口)无条件 `InvalidatePending`(`TeamUiState.cs:99-107`、`:169-175`),推送一到 `IsBusy` 立刻变 false。调用者自己也在推送收件人里(§D.5),推送走 Kafka,和 gRPC 回包先后不定，所以这会频繁发生;
   - `RequestTimeoutSeconds = 10f`(`TeamUiState.cs:47`)短于 `GameClient.Call` 的 15s 截止(`GameClient.cs:1088`)。UI 超时后允许重发，旧请求的 FIFO 条目还在，下一个回包会派给旧回调。
   传输层超时后参照 `GuildClient.RequiresReconnect`(`GuildClient.cs:23`)的做法。
   所有带 `expected_team_id` 的请求填当前 `TeamSnapshot.TeamId`;回 4013 时按回包里的视图刷新。
6. 开战：队长调 `StartTeamMatch{battle_config_id}` → 全员收到 `NotifyTeamSnapshot(MATCH_STARTED, match_state=STARTING)` → 成功时收到**既有**的 `BattleStartS2C`,再收到 `MATCH_ENDED`;失败时收到 `MATCH_FAILED`,原因在 `tip` 字段。

### H.3 快照应用规则(必须实现)
- 在 `TeamSnapshot` 上新增 `Version`、`MembershipEpoch`、`ZoneId`、`MatchState`、`ApplicationCount`、`PendingInvites`;在 `TeamRole` 上新增 `JoinSeq`、`ZoneId`、`InBattle`。
- **接受条件**:`incoming.epoch > cur.epoch`,或者 `incoming.epoch == cur.epoch && incoming.version >= cur.version`。
  - 版本相等时也接受，用于刷新在线态等显示字段。代价是一条迟到的同版本推送可能把在线图标暂时刷旧，由 30s 拉取兜底。
- **冲突判定**:`incoming.epoch == cur.epoch` 但 `incoming.team_id != cur.team_id` → 丢弃这条，并立即调一次 `GetMyTeam{}`(§C.4:对同一个接收者,epoch 相等则 team_id 必然相等)。
- **推送走独立路径**:按上面的规则应用快照，**不得修改 pending / generation**。不能复用现在的 `SetSnapshot → InvalidatePending`(`TeamUiState.cs:99-107`)。
- **回包也走这条规则**:即使 generation 已失配，也先按同一规则尝试应用快照，再结束 pending。回包比已经应用的推送旧时，只结束 pending,不覆盖快照。现状 `Complete` 在 `MatchesPending` 失败时直接丢弃(`TeamUiState.cs:129-131`),成功时无条件覆盖(`:132-138`),都要改。
- `RequestTimeoutSeconds` 调到 ≥ 15s;或者 UI 超时后，等 `GameClient.Call` 的 `onError("rpc timeout")` 到达才放开单飞。
- 回包 `error_message.id != 0` 但 `team` 非空时，同样按规则应用视图。
- `team_id == 0` 表示无队：清空成员和申请，保留 epoch。
- 换角色或断线时 `Reset`(`TeamUiState.cs:82-89`)会清零，重连后第一次 GetMyTeam 必定被接受。

### H.4 字段映射

| 客户端字段 | 服务端字段 | 说明 |
|---|---|---|
| `TeamSnapshot.TeamId` / `LeaderId` | `TeamView.team_id` / `leader_id` | team_id=0 表示无队 |
| `TeamSnapshot.LocalPlayerId` | 不下发 | 客户端填自己的 PlayerId |
| `TeamSnapshot.Capacity` | `capacity` | 恒为 5 |
| `TeamSnapshot.Members` | `members` | 已按 join_seq 升序;需要排序时按 `JoinSeq` 排，不依赖下标 |
| `TeamSnapshot.Applications` | `applications[].player` | 只有队长非空;`expire_at_ms - server_time_ms` 可用来倒计时 |
| `TeamSnapshot.Approved` | 不下发 | 这一页不渲染(`TeamWindow.cs:96`) |
| `TeamRole.PlayerId` / `Level` / `ClassId` / `Gender` | 同名字段 | Level=0 显示"等级待同步"(`TeamWindow.cs:346`);**v1 gender 恒 0** |
| `TeamRole.Name` | `name` | 恒为 "",显示"无名道友"(`TeamWindow.cs:345`) |
| `TeamRole.SchoolName` | 不下发 | 客户端按 ClassId 推导(`TeamWindow.cs:347-348`),v1 可用 |
| `TeamRole.CharacterId`(头像) | 不下发 | **v1 推导不出来**:`TeamWindow.cs:283-284` 要求 `Gender == 1 或 2` 才调 `ResolveRole`,gender 恒 0 时会一直显示"待同步"(`:294`)。需要 ChatGPT 放宽条件:`Gender == 0` 时按 ClassId 取默认性别立绘，或保持占位。服务端补性别见 J-29 |
| 写请求的 `expected_team_id` | `TeamSnapshot.TeamId` | 客户端当前快照里的队伍 id(§B.1、§D.6) |
| `TeamRole.IsLeader` | `is_leader` | |
| `TeamRole.IsOnline` | `is_online` | 客户端默认 true(`TeamUiState.cs:25`),必须用服务端值覆盖 |
| 邀请弹窗与邀请列表 | `TeamInviteS2C.invite` / `ListMyInvitesResponse.invites` | 倒计时用 `expire_at_ms - server_time_ms` |

### H.5 按钮权限(服务端会复核，客户端只负责置灰)

| 角色 | 可用操作 |
|---|---|
| 队长 | 同意/拒绝申请、邀请、踢人、转让、解散、开始战斗 |
| 任意成员 | 离队 |
| 无队玩家 | 建队、申请、接受/拒绝邀请、查看邀请列表 |
| `match_state == STARTING` 时 | 置灰所有会改名单的按钮，以及"开始战斗" |

### H.6 错误处理
- **外层** `MessageContent.ErrorMessage` 非 0:路由服或 gate 层的错误(服务不可用、非法消息、限流)。会走 `GameClient` 的 onError(`GameClient.cs:1063-1066`)。提示"组队服务暂不可用"并调 `SetUnavailable`。
- **内层** `TeamResponse.error_message.id` 非 0:业务拒绝。按 §D.4 的码查中文;`TeamMemberOffline` / `TeamMemberInBattle` / `TeamMemberNotReady` 的 `parameters[0]` 是出问题的队员 player_id,可以在成员列表里高亮这个人。
- 文案需要客户端手抄 §D.4 的两张表(沿用 `AttributeClient.cs` 的做法)。码值以导表器实际发号为准，从 `team_error_tip.proto` 读取。
- `NotifyTeamEvent`:`APPLICATION_REJECTED` 提示"对方拒绝了你的申请";`INVITE_REVOKED` 从邀请列表里移除 `team_id` 对应的项。

---

## I. 文件改动清单、分批、测试与 Gemini 验证

### I.1 分批与文件清单(生成物不计;每批 ≤30 个，每批开工前要用户授权)

**批 0:契约、表与工程登记(不改行为)。手写 19 个**

| # | 路径 | 新/改 | 内容 |
|---|---|---|---|
| 1 | `proto/team/team.proto` | 新 | §B.1 |
| 2 | `proto/common/event/team_event.proto` | 新 | §B.2 |
| 3 | `proto/common/component/team_comp.proto` | 改 | §B.3 |
| 4 | `proto/match/match_service.proto` | 改 | §B.4 |
| 5 | `tools/proto_generator/protogen/etc/proto_gen.yaml` | 改 | 加 `domain_meta.team`(§B.5) |
| 6 | `data/tip/Tip.xlsx` | 改 | team_error 补文案，加 13 个新码(§D.4) |
| 7 | `data/MessageLimiter.xlsx` | 改 | 15 个 team 消息号的额度(数值要在 proto 生成之后填) |
| 8 | `cpp/generated/proto/proto.vcxproj` | 改 | 登记 `team\team.pb.cc`、`team\team.grpc.pb.cc` 和头文件(照 chat `:34-35`、`:142-143`),以及 `common\event\team_event.pb.*`(照 `:33` 的 `common\event\battle_event.pb.cc` 或 `:79-89` 的 common\event 段) |
| 9 | `cpp/generated/proto/proto.vcxproj.filters` | 改 | 同上 |
| 10 | `cpp/generated/proto/CMakeLists.txt` | 改 | 同上(chat 照 `:35-36`,common/event 照 `:80-89`) |
| 11 | `cpp/generated/grpc_client/grpc_client.vcxproj` | 改 | **必做**:照 chat `:24`、`:40` 登记 `team\team_grpc_client.{cpp,h}`。生成器给每个 gRPC service 都出 C++ grpc_client:guild 在 domain_meta 里只配了 go outputs,照样有 `grpc_client/guild/` 并登记在 `:31`、`:48`,`grpc_init_client.cpp` 也声明了 `guildpb::InitGuildGrpcNode`。漏登记会在 gate/scene 链接时报 `teampb::InitTeamGrpcNode` 等符号未定义 |
| 12 | `cpp/generated/grpc_client/CMakeLists.txt` | 改 | **必做**,照 chat `:39` / guild `:46` |
| 13 | `cpp/nodes/scene/scene.vcxproj` | 改 | 登记生成的 `handler\event\team_event_handler.{cpp,h}`(照 `:204`、`:249`) |
| 14 | `cpp/nodes/scene/scene.vcxproj.filters` | 改 | 同上 |
| 15 | `cpp/nodes/scene/CMakeLists.txt` | 改 | 同上(照 `:53-62`) |
| 16 | `docs/design/cross-zone-matchmaking.md` | 改 | D2 加 team 写 `team:*` 的例外;§10.0 共享库禁止集群化清单加 S_COMMIT |
| 17 | `docs/design/xuanming-port-feasibility-20260902.md` | 改 | D7 修订注记(DV-1/3/4/5)与验收条款修订。⚠ 该文件有他人未提交修改，需要协调 |
| 18 | `PROGRESS.md` | 改 | 追加 |
| 19 | `docs/design/team-system.md` | 改 | 批 0 验证记录 |

生成物(不计数):`proto/message_id.txt`、`proto/event_id.txt`、`go/proto/team/*`、`go/*/generated/pb/game/{message_id,event_id}.go`(可能包括新的 `go/team/generated/`)、`go/client_rpc_router/generated/pb/game/route_table.go`、`cpp/generated/rpc/service_metadata/rpc_event_registry.{h,cpp}`、`cpp/generated/proto/team/*`、`cpp/nodes/scene/handler/event/{team_event_handler.*,event_handler.cpp}`、`generated/code/proto/tip/team_error_tip.proto`、`go/shared/generated/pb/table/team_error_tip.pb.go`、`go/shared/generated/tip/{segments,faults}.go`、`robot/generated/pb/game/message_id.go`、`robot/logic/handler/client_player_team_*.go`、`robot/vendor/**`。

**批 1:名册核心(Go)。手写 29 个**

| # | 路径 | 新/改 |
|---|---|---|
| 1–11 | `go/match/internal/team/{keys.go, scripts.go, store.go, rules.go, view.go, presence.go, homezone.go, notify.go, service.go, server.go, errors.go}` | 新 |
| 12–15 | `go/match/internal/team/{rules_test.go, store_test.go, service_test.go, errors_test.go}` | 新 |
| 16–17 | `go/match/internal/playercontract/{playercontract.go, playercontract_test.go}` | 新(§A.2 叶子包：契约 key 拼法、LoadSession/LoadLocation/IsSessionOnline/IsBattleLocked/PushToPlayer) |
| 18 | `go/match/internal/logic/keys.go` | 改(`battleLockKey` / `getPlayerLocationKey` / `playerSessionKey` 改为转调 playercontract;头注释写 SharedRedis 的 team 例外) |
| 19 | `go/match/internal/logic/location.go` | 改(`loadPlayerLocation` 转调，行为不变) |
| 20 | `go/match/internal/logic/push.go` | 改(`loadPlayerSession` / `isSessionOnline` / `pushToPlayer` 转调) |
| 21 | `go/match/internal/logic/queue.go` | 改(`isPlayerBattleLocked`(`:206`)转调) |
| 22 | `go/match/match_service.go` | 改(§A.3) |
| 23 | `go/match/etc/match_service.yaml` | 改(`Team`、`DataServiceRpc{NonBlock: true, Timeout: 1500}`;**`Timeout` 保持 5000 不改**,见 §A.3 第 7 条)〔2026-10-14 更正:已改为 4000,见 §A.3 第 7 条后的更正注〕 |
| 24 | `go/match/internal/config/config.go` | 改(`Team` 子结构、`DataServiceRpc`) |
| 25 | `go/match/internal/svc/servicecontext.go` | 改(data_service 客户端、BattleIDGen 注释) |
| 26 | `go/match/internal/discovery/node_watcher.go` | 改(`EntryOf`) |
| 27 | `go/match/internal/metrics/metrics.go` | 改(§G.3 指标) |
| 28 | `tools/scripts/k8s_deploy.ps1` | 改。① match 读值段(`:1391-1401`)加 `Team.AllowCrossZone`、`DataServiceRpc.*`(含 `NonBlock`)的 `Get-AuthoritativeScalar`;② match ConfigMap 模板(`:1901-1946`)加对应段;③ `PveTeamSizeByConfigId` 现在只渲染键 `"1"`(`:1401` 读 `PveTeamSizeByConfigId.1`,模板 `:1942-1943`),改成从 yaml 整段读取渲染;若脚本只能读标量，至少在模板旁注释"新增 config id 必须同步改模板"。否则 yaml 新增的 config id 在 K8s 上一律 `TeamDungeonNotOpen`(`config.go:163-178` 未配置返回 0),本地冒烟发现不了。⚠ 该文件有他人未提交修改 |
| 29 | `deploy/k8s/manifests/go-svc/match.yaml` | 改(注入 POD_IP) |

**批 2:不补位整队开战。手写 9 个**

| # | 路径 | 新/改 |
|---|---|---|
| 1 | `go/match/internal/logic/team_battle.go` | 新 |
| 2 | `go/match/internal/logic/team_battle_test.go` | 新 |
| 3 | `go/match/internal/logic/gather.go` | 改(`RunTeamGather`) |
| 4 | `go/match/internal/logic/queue.go` | 改(`team_id` 字段) |
| 5 | `go/match/internal/logic/joinqueuelogic.go` | 改(抽出 heal 函数) |
| 6 | `go/match/internal/team/service.go` | 改(接上 StartTeamMatch、EndMatch) |
| 7 | `go/match/internal/team/rules.go` | 改(开战锁规则) |
| 8 | `go/match/internal/team/store.go` | 改(开战锁"整轮重来"的提交入口、EndMatch 专用循环) |
| 9 | `go/match/match_service.go` | 改(注入 starter) |

**批 3:scene 同节点跟随与 AOI。手写 20 个(含删除 4 个)**

| # | 路径 | 新/改/删 |
|---|---|---|
| 1–2 | `cpp/libs/services/scene/player/system/player_team.{h,cpp}` | 新 |
| 3–4 | `cpp/libs/services/scene/player/system/player_scene.{h,cpp}` | 改(删除第 5 步和 `OnGetTeamInfo` / `OnGetLeaderLocation`,逻辑迁走) |
| 5 | `cpp/libs/services/scene/player/system/player_lifecycle.cpp` | 改(`EnterScene` 第 3 步之后调 `OnEnteredScene`,§F.2) |
| 6 | `cpp/nodes/scene/handler/rpc/player/s2s_player_scene_handler.cpp` | 改(只改守护段:`HandleEnterScene` 之后调 `OnEnteredScene`) |
| 7 | `cpp/libs/services/scene/battle/system/player_battle.cpp` | 改(`RemoveInBattleComp` 辅助函数，所有摘组件处改走它并回调 `OnBattleFreezeCleared`)。⚠ 有他人未提交修改 |
| 8–9 | `cpp/libs/services/scene/spatial/system/interest.{h,cpp}` | 改(`DowngradePriority`) |
| 10 | `cpp/nodes/scene/handler/event/team_event_handler.cpp` | 改(只改守护段) |
| 11–13 | `cpp/libs/services/scene/{scene.vcxproj, scene.vcxproj.filters, CMakeLists.txt}` | 改(登记 player_team,照 `scene.vcxproj:59`、`:117` 和 `CMakeLists.txt:92`)。⚠ vcxproj 两个文件有他人未提交修改 |
| 14 | `cpp/tests/aoi_test/aoi_system_test.cpp` | 改 |
| 15 | `cpp/tests/aoi_test/interest_system_mock.cpp` | 改 |
| 16–19 | `cpp/tests/team_test/{team.sln, team.vcxproj, team.vcxproj.filters, teamlist_test.cpp}` | 删(J-17) |
| 20 | `tools/scripts/run_cpp_tests.ps1` | 改(`:38-42` 死工程注释去掉 team_test) |

`battle_event_handler.cpp` **不改**(冻结解除回调改挂在 `PlayerBattleSystem` 内，§F.2)。

**批 4:冒烟与收尾。手写 7 个**

| # | 路径 | 新/改 |
|---|---|---|
| 1 | `robot/team_smoke_scenario.go` | 新(照 `robot/guild_smoke_scenario.go`) |
| 2 | `robot/etc/team_smoke.yaml` | 新(照 `robot/etc/guild_smoke.yaml` 的文件头格式) |
| 3 | `robot/main.go` | 改(加 `team-smoke` 分派)。⚠ guild/trade 会话有未提交修改，行号以开工时为准 |
| 4 | `robot/config/config.go` | 改(`TeamSmokeConfig`;mode 白名单)。⚠ 同上 |
| 5 | `tools/merge_zone/preflight.go` | 改(新增 P7:源区玩家没有 `team:player:*` 索引指向活队伍，照 `:250-258` 的 P6) |
| 6 | `PROGRESS.md` | 改 |
| 7 | `docs/design/team-system.md` | 改(验证记录) |

**合计手写约 84 个文件**(批 0/1/2/3/4 = 19/29/9/20/7;新 25,改 55,删 4),超过 AGENTS §10.2 的 30 文件阈值，所以分 5 批，逐批授权，每批都不超过 30。

### I.2 批次顺序与完成标准

| 批 | 前置 | 完成标准(由 Gemini 执行) |
|---|---|---|
| 0 | ① 用户拍板 §J;② **先完成 J-28 ④**(恢复 Agones 块),否则批 0 regen 后的问题会被误认为组队引入;③ **与 trade 会话协调生成顺序(J-30)**:执行 `git status data/tip/Tip.xlsx tools/proto_generator/protogen/etc/proto_gen.yaml proto/trade proto/message_id.txt proto/event_id.txt cpp/generated/grpc_client generated/code/proto/tip go/client_rpc_router/generated cpp/libs/services/scene/scene.vcxproj docs/design/xuanming-port-feasibility-20260902.md`,确认没有他人未提交改动。**必须等 trade 先导表、生成并提交再开工**。原因:trade 已在工作区生成(message_id 196..200 未提交);生成器只写本次解析到的方法(见 DV-5),若用"HEAD 版 proto_gen.yaml + team 块"之类不含 trade 块的配置生成，会把 trade 的 5 条号从 `message_id.txt`、路由表、各 `message_id.go` 里抹掉，还可能把 196..200 发给 team,与 trade 已生成的 go/robot 代码撞号。**禁止**用缺 trade 块的配置生成，也不许移动他人的 `proto/trade/`。Tip.xlsx 是二进制，无法合并，只能串行编辑 | 导表通过;proto 生成通过，客户端仓 `Assets/Scripts/Net/Generated` 的 `git status` 在生成前后不变(口径见 §I.6 第 2 步);`proto/message_id.txt` 新增行中 `ClientPlayerTeam*` **恰好 15 条**,其余新增行都属于事先登记过的域(不写死起始号);路由表里 15 个 `ClientPlayerTeam*` 条目都是 `NodeType: base.ENodeType_TeamNodeService`、`ClientProtocol: true`;`grep -n AcquireCreatePermitBlocking cpp/nodes/scene/handler/grpc/scene_node_service.cpp` 命中;proto/rpc/grpc_client/table/gate/scene 编译通过 |
| 1 | 批 0 | `go/match` 的 go vet 和 go test 全绿;本地启动后 etcd 出现 `TeamNodeService.rpc/zone/<z>/node_type/10/...`;客户端调用 GetMyTeam 返回 `team_id=0`;停掉 data_service 后 match 仍能正常启动，CreateTeam 回 `TeamInternal`;`battle_smoke` 的观战回归通过(match `Timeout` 未改，证明 WatchBattle 不受影响) |
| 2 | 批 1 | go test 全绿;`battle_smoke` 回归通过 |
| 3 | 批 1(事件生产者);`player_battle.cpp`、`scene.vcxproj{,.filters}` 的他人改动已提交或已协调 | scene 编译通过;`aoi_test` 全绿 |
| 4 | 批 2、3;`robot/main.go`、`robot/config/config.go` 的他人改动已提交或已协调 | 两种 `AllowCrossZone` 形态的 team_smoke 都输出 `TEAM_SMOKE_OK`;battle_smoke、battle_smoke_cross_zone、guild_smoke 回归通过 |

发布顺序：路由服 → gate → match(含 team)→ scene → **客户端最后发**(`tools/scripts/go_svc_image.ps1:85`:"改 proto 后路由服先、gate 后")。gate 必须先认识新消息号(`client_message_processor.cpp:880-893`),否则客户端发出的 team 消息会被当成非法包，玩家被踢下线(§H 发布硬约束)。

### I.3 Go 单测(miniredis)

team 的 key 全在单实例上，票据也只用单 key 脚本，所以"miniredis 测不出 CROSSSLOT"这个盲区对本设计不构成问题。

| # | 文件 | 用例 | 断言要点 |
|---|---|---|---|
| 1 | rules_test.go | 表驱动覆盖 §D.5 每一行的每个拒绝分支 | 返回码正确;纯函数，没有 I/O |
| 2 | rules_test.go | `AllowCrossZone` true/false 两组;开关中途改 false 时审批被拦 | 跨区码 |
| 3 | rules_test.go | 队长离队转给在线且 join_seq 最小的成员;全员离线时的处理;最后一人离队解散;惰性转让 | leader_id |
| 4 | rules_test.go | 申请和邀请的 FIFO 淘汰、重复刷新、过期清理 | 集合内容 |
| 5 | rules_test.go | §D.6 重试安全表逐行验证 | 第二次调用的返回值 |
| 6 | store_test.go | S_COMMIT:版本冲突返回 `{0}`;`{-1,i}`、`{-2,i}` 分支 | 拒绝分支前后 `mr.Dump()` 完全一致，没有任何写入 |
| 7 | store_test.go | epoch:存在时 +1;key 缺失时按 TIME 毫秒数 + 1 起种;离队后 tid 置 0 且 epoch 保留;13 位数字不丢精度;索引缺失时读路径回报 nowMs、同一毫秒内起种严格更大、整队过期后空视图被接受(`TestEpochSemantics`、`TestMissingIndexEpochIsMonotonic`) | 数值 |
| 8 | store_test.go | 投影字节能被 `TeamInfo` 反序列化(钉住 scene 契约);解散后 K1、K2 被删 | pb |
| 9 | store_test.go | 自愈:删掉成员索引后下次提交重建;索引指向他队返回 `{-2}` 并由 Go 修复;孤儿索引 S_HEAL_ORPHAN | 状态 |
| 10 | store_test.go | S_TOUCH 不改 ver;`mr.FastForward` 过期(照 `ticket_cas_test.go`) | TTL |
| 11 | store_test.go | 并发不变量模糊测试:20 goroutine × 2000 次随机操作，20 名玩家 | 结束时满足:每人至多一队;记录成员集合与索引一致;ver 和 epoch 单调;邀请反查索引 ⊇ 记录中未过期的邀请;**过程中发出的每个视图，其 epoch 与"该接收者 tid == view.team_id"出自同一次原子读**(桩记录每次推送时同源读到的 tid) |
| 12 | service_test.go | 假的 HomeZoneLookup:缺 id → `TeamHomeZoneUnknown`,返回错误 → `TeamInternal` | 码 |
| 13 | service_test.go | 缺 session 回 4001;客户端调 `Notify*` 没有副作用 | — |
| 14 | service_test.go | 推送和 scene 通知的桩(包级变量 `pushFn`、`sceneRefreshFn`,照 `matcher.go:55-57` 的 `runGatherFn`) | 收件人集合、reason、只有队长能看到申请、各人的 epoch、只给 tid 变化的人发 scene 事件、uuid 为空时不发 |
| 15 | service_test.go | 3 次冲突耗尽回 `TeamStateChanged` | — |
| 16 | errors_test.go | 照抄 match 的 3 条护栏 | 前缀 `TeamError_`,域 `team` |
| 17 | team_battle_test.go | 复用 `newTestSvcCtx` / `setPlayerLocation`(`crosszone_test.go`)。场景:非队长;副本未配置;人数超限;成员离线、在战斗、不在场景、已有 queued 票(自愈后仍在队列);第 4 人建票失败 | 前 3 张票被 CAS 删除，锁已释放 |
| 18 | team_battle_test.go | `runTeamGatherFn` 桩 | roster 顺序是队长在前再按 join_seq;票据带 team_id;TTL 等于 `matchedTicketTTLFor(n)`;gather 返回 true/false 后锁被清除，推送 ENDED/FAILED;锁过期后能再次开战;并发两次开战只有一次拿到锁;`team.Capacity == kMaxBattleTeamSize` |
| 19 | store_test.go | 建队哨兵 `expectedVer="new"`;Disband 与 RespondInvite(accept)交错:accept 第一次提交返回 `{0}`,重读发现记录已删 | `team:rec`、`team:<tid>` 不会被重建;回 4013;非建队操作带不存在的记录进入 S_COMMIT 一律 `{0}` |
| 20 | store_test.go | 过期后重邀同一人(清理进 ID、重邀进 IA) | 提交后 `team:invite:<pid>` 含 tid;Go 侧 `ID \ IA` 去重;Lua 先 ZREM 后 ZADD(故意传入重叠集合也不丢索引) |
| 21 | store_test.go | 被邀请人上限:11 个队伍并发邀请同一人 | 恰好 10 次成功，其余 `{-3}` → TeamInviteLimit;拒绝分支 `mr.Dump()` 不变 |
| 22 | store_test.go | 时钟:rules 用 S_READ 返回的 nowMs(miniredis `SetTime`),Go 墙钟设成偏快/偏慢 | 申请/邀请过期、开战锁有效性只随 Redis 时钟变化 |
| 23 | service_test.go | ListMyInvites:S_INVITE_LIST 之后、S_INVITE_PRUNE 之前插入一次重邀 | 新索引项保留(score 已变，不删) |
| 24 | service_test.go | 迟到执行:LeaveTeam(expected=A) 停在 S_READ 之后(测试缝 `afterReadHook`),另一 goroutine 让玩家加入 B,再恢复 | 玩家仍在 B;第一次调用回成功且无写入;DisbandTeam、StartTeamMatch 同样验证不误伤 B |
| 25 | service_test.go | ctx 已过期时进入提交 | 不执行 S_COMMIT,`mr.Dump()` 不变，回 TeamStateChanged |
| 26 | service_test.go | GetMyTeam{notify_online}:S_READ_MEMBERS 读到某成员 tid ≠ 本队 | 不给他推;其余人的视图 epoch 取自同一次读 |
| 27 | service_test.go | HomeZoneLookup 桩模拟 data_service 不可用(NonBlock 客户端返回 Unavailable) | CreateTeam 回 TeamInternal;`svc.NewServiceContext` 不阻塞 |
| 28 | team_battle_test.go | 第 5 步与第 6 步之间插入 LeaveTeam 或被邀请人 RespondInvite(accept)(测试缝 `afterPreflightHook`) | 本轮加锁 `{0}` → 整轮重来;不给已离队者建票;新加入者也经过预检;锁内 `match_lock_roster == members` |
| 29 | team_battle_test.go | 第 k 人 `createTicketIfAbsent` 返回 err 但票已写入(桩);请求 ctx 已取消 | 回滚删掉该票(CAS 按 ticket id);补偿用独立 ctx 仍成功;锁被清除 |
| 30 | team_battle_test.go | EndMatch 期间用申请/邀请制造连续 5 次以上 ver 冲突;另测 token 不匹配、锁已过期 | 前者最终清锁并推 ENDED/FAILED;后两者停止且不写 |
| 31 | store_test.go | `TestMissingIndexEpochIsMonotonic`(2026-09-16 评审补):同毫秒先读后起种;整队 `FastForward` 25h 后 ReadFree 与 NotBound 回包;过期后同毫秒重新建队;epoch 缺失的孤儿索引自愈 | 空视图 epoch 被 §H.3 接受;起种 = nowMs+1 严格更大;读路径不写;`TestConcurrentInvariantsFuzz` 终态补"索引从未写入"分支 |
| 32 | service_test.go | `TestExpiredTeamEmptyViewIsAcceptedByClient`:整队过期后 GetMyTeam / LeaveTeam / DisbandTeam 的回包 | 三条回包的空视图都被客户端接受;不写任何 `team:` key、不推送、不发 scene 信号 |
| 33 | store_test.go、rules_test.go | `TestSelfHealing` 两个双错位子测试(Mutate 一次移出两人后原操作照常提交;CommitMatchLock 修复后重来加锁、EndMatch 修复后立即重读并清锁);`TestRepairRemoveMember` 补多人移出 / 全员移出即解散 / id 全不在记录 | 修复提交 `Left` 含两名错位者、`Kept` 只剩队长;修复后不退避;EndMatch 结局 `Released`、锁已清 |
| 34 | team_battle_test.go | `TestStartTeamMatchSettlesUnconfirmedLock`(测试缝 `beforeCommitEvalHook`):报错但已落锁;报错且未写入;EVAL 重发第二次回 {0} | 前者清锁推 MATCH_FAILED、ver+2、可立即重试;中者 `mr.Dump()` 不变、无推送、无退避;后者整轮重来、ver+4、先 FAILED 后 ENDED |
| 35 | team_battle_test.go | 建票失败 / gather 结果的 MATCH_FAILED、MATCH_ENDED 快照 tip | 建票失败 `tip.id == TeamMemberNotReady`、`parameters == ["104"]`;gather 结果 tip 为 nil |
| 36 | logic/push_test.go、playercontract_test.go | `TestPushToPlayerRecordsKafkaPushMetric`、`TestPushToPlayerDoesNotRecordKafkaPushMetric` | `match_kafka_push_total` 只由 logic 包装记(离线 / 会话损坏各 +1 error);playercontract 不记 |

### I.4 C++ gtest(`cpp/tests/aoi_test`)

| 用例 | 断言 |
|---|---|
| 已经互相可见的两人之后才入队 | `RefreshTeammateAoi` 之后双向都是 kTeammate(现有用例 `aoi_system_test.cpp:424-442` 只覆盖"先同队再进视野") |
| 离队 | 双向降为 kNormal;kPinned 条目不受影响 |
| 换队 | 旧队友降级，新队友升级 |
| 只有对方可见我(我的兴趣表已满、对方表里有我)时入队，再离队 | 对方表中关于我的条目先升到 kTeammate,再降回 kNormal(§F.4 双向遍历) |
| 两人先互相可见，再走到七格之外、仍没超过离开半径，然后换队、离队 | 双向先升到 kTeammate,再降回 kNormal(§F.4 按关注关系找人，不按格子找) |
| `ShouldApplyMembership` 纯函数 | 乱序、相等、没有组件、key 缺失(强制按 tid=0 清除)四种情况 |
| `ParseTeamIndexReply` 纯函数(手工构造 `redisReply`) | nullptr / ERROR / 非 2 元素数组 → 未知;两个 NIL 元素 → 无队;STRING 元素 → 解析 tid、epoch;不对 NIL 元素读 `str` |

RefreshMembership 和 CheckFollowLeader 的回调链依赖 hiredis 异步回调，除上面的纯函数外不写 gtest,由 robot 端到端覆盖。

### I.5 robot 冒烟(`robot/etc/team_smoke.yaml`,mode `team-smoke`)

- **账号**:robot_9301(A)、9302(B)、9303(D)在 zone_a 建角;9304(C)在 zone_b 建角。已核实不与现有冒烟账号 9001/9002/9005/9006/9101/9102/9201-9203 冲突。
- **前置**(写进 yaml 文件头):
  - gate 以路由模式启动(`start_game.ps1:20` 默认 `-GateRouterMode '1'`);
  - 路由服、data_service、match 已换新二进制;
  - Tip 和 MessageLimiter 已导出并重启 gate;
  - **zone_a 只有 1 个 scene 节点，或者 A、B 被分到同一节点**(DV-6)。

| 步骤 | 内容 |
|---|---|
| S0 | 预备：四个账号各自离队或解散，保证可以重复运行 |
| S1 | A 建队 → B 申请 → A 同意;B 收到 `MEMBER_JOINED`;A 和 B 看到的 version 递增 |
| S2 | 重放 HandleApplication(同意)→ 成功，状态只变化一次(§D.6) |
| S3 | A 邀请 D → D 调 ListMyInvites 能看到 → D 拒绝(A 收到 `INVITE_CHANGED`)→ A 再次邀请 → D 接受 |
| S4 | A 踢 D:D 收到空视图，epoch 变大;A 转让给 B,B 再转回给 A |
| S5 | D 申请 A 的队伍，A 拒绝 → D 收到 `NotifyTeamEvent(APPLICATION_REJECTED)` |
| S5b(2026-12-19 新增，未运行) | 队员 B 在队伍里点跨区传送 → 同步回 `ZoneTravelInTeam`,B 留在原地。scene 先读组队权威再判(§F.2 末「按成员关系放行或定价」);回的是「目标区服繁忙」说明 scene 没读到组队权威 |
| S6 | 跟随:A 切换到同节点的另一张地图(robot 用哪个换图消息待核实，参照近期"同节点换图路由"的提交)→ B 在 10s 内收到 `EnterSceneS2C`,scene_id 与 A 相同 |
| S7 | 整队开战:A 调 `StartTeamMatch(1)` → A、B 收到 `MATCH_STARTED` 和同一个 `battle_id` 的 `BattleStartS2C`(复用 battle-smoke 的等待和自动战斗辅助)→ 再收到 `MATCH_ENDED` |
| S8 | 确定性拒绝:B 正在战斗时 A 发起开战 → `TeamMemberInBattle`,`parameters[0]` 是 B |
| S9 | A 解散 |
| X1(`expect_cross_zone_allowed: false`) | C 申请 A 的队伍 → `TeamCrossZoneDenied`;A 邀请 C → 同样被拒 |
| X2(match 改 `Team.AllowCrossZone: true` 并重启后，`expect_cross_zone_allowed: true`) | C 申请 → A 同意，视图里 C 的 zone_id 是 zone_b;A 切图时 C 不跟随;A+C 整队开战成功(跨 zone gather) |

判定：退出码 0 且日志有 `TEAM_SMOKE_OK team_id=…`;失败时输出 `TEAM_SMOKE_FAIL step=… reason=…` 并以 1 退出。

### I.6 交给 Gemini 的验证命令(按顺序串行;C++ MSBuild 必须 `/m:1`)

**0. 环境**
- 按记忆 `xuanming-build-toolchain` 执行 `buildenv.ps1`(`E:\work\tools` 从 09-07 起已清空，路径以记忆为准)。
- docker infra 已启动。

**1. 导表(批 0)**
```
cd E:\work\xuanming-server-mmo
dev.bat export
py tools/data_table_exporter/tools/verify_schema_parity.py
cd tools/data_table_exporter && py -m pytest -q
```
- 只导表。**不要**用 `dev.bat gen`:它 = `export` + 默认配置的 proto 生成，会改写客户端仓(§B.5)。proto 生成只在第 2 步用副本做。
- 导表的 csharp deploy 会往 `mmorpg-client/Assets/Scripts/Table/Generated` 写产物(`tools/data_table_exporter/exporter_config.yaml` 的 csharp `deploy`,既有行为)。它不在第 2 步 `Net/Generated` 核对范围内，交付时如实列出改了哪些文件。

通过标准:
- `go/shared/generated/tip/segments.go` 中 team 段 Count=31、Hi≈4030;
- `generated/code/proto/tip/team_error_tip.proto` 出现新枚举;
- `go/shared/generated/tip/faults.go` 包含 `TeamInternal`。

**2. proto 生成(批 0,禁止改客户端仓)**
- 先按 §I.2 批 0 前置③与 trade 会话确认生成顺序。
- 配置副本：trade 提交之后，复制工作区的 `tools/proto_generator/protogen/etc/proto_gen.yaml`(必须含 `domain_meta.trade` 以及仓库里其他所有已有域),加 team 块(本分支已把 team 块写进默认 yaml,合并后的底本里已经有，不要重复添加),把 `enable_unity_client` 改成 `false`,副本放 scratch。**不许**以 `git show HEAD:...` 作底或删掉任何域块(DV-5:没解析到的域会丢号)。
- 生成前先记下 `git -C E:\work\mmorpg-client status --porcelain -- Assets/Scripts/Net/Generated` 的输出(客户端仓可能有他人未提交改动，所以不要求整个仓 status 为空)。
- 执行 `pwsh tools/scripts/dev_tools.ps1 -Command proto-gen-run -ConfigPath <副本绝对路径>`(参数定义见 `dev_tools.ps1:6`、`:280-284`)。
- 核对:
  - `git -C E:\work\mmorpg-client status --porcelain -- Assets/Scripts/Net/Generated` 与生成前记下的输出完全相同(`Table/Generated` 受第 1 步导表影响，不纳入判定);
  - `proto/message_id.txt` 新增行中 `ClientPlayerTeam*` 恰好 15 条(12 个请求 + 3 个 `Notify*`),其余新增行都属于事先登记过的域;**没有任何旧行消失或改号**(`git diff proto/message_id.txt` 只有 `+` 行);15 个号之间的先后顺序是随机的，客户端和代码只引用常量名;`proto/event_id.txt` 新增 `PlayerTeamRefreshEvent`;
  - `route_table.go` 条目如 §I.2 所述;
  - `rpc_event_registry.h` 里 `kMaxRpcMethodCount == 最大号 + 1`;
  - **Agones 块正向断言**:`grep -n AcquireCreatePermitBlocking cpp/nodes/scene/handler/grpc/scene_node_service.cpp` 必须命中，不命中即判失败。只看 `git diff` 查不出问题：该块已在 commit `6c4021ae5`(2026-09-02)被删掉，HEAD 里没有任何调用点(见 J-28 ④);
    (2026-10-16 更正:该函数 2026-09-29 已改名为 `AcquireAllocationPermitBlocking`;grpc-muduo-transport 第 4 批起 Agones 块在守护段 `grpc.CreateScene.guard` 里、改用异步许可。今后此断言改为 `grep -n AcquireAllocationPermitAsync cpp/nodes/scene/handler/grpc/scene_node_service.cpp` 必须命中,且 `AcquireAllocationPermitBlocking` 不得命中,见 grpc-muduo-transport.md §15.14 第 3 步。本文其余处的同名断言是历史执行记录,不再改写。)
  - `go/team/generated/pb/game/` 与 `cpp/generated/grpc_client/team/team_grpc_client.{h,cpp}` 已生成(两者必定生成，见 §B.5、§I.1 批 0 第 11 项),后者已登记进 grpc_client 工程。
- 然后把 15 个消息号的额度填进 `data/MessageLimiter.xlsx`,再执行一次 `dev.bat export`(MessageLimiter 只需导表，proto 生成器不读它;**不要**用 `dev.bat gen`,理由同第 1 步)。之后如需重跑 proto 生成，仍用同一份副本执行 `proto-gen-run -ConfigPath <副本>`。

**3. C++(批 0、批 3)**
- 按顺序对下列工程执行 `msbuild <工程> /m:1 /p:Configuration=Release /p:Platform=x64`(rpc 与 gate 的工程路径待 Gemini 按 sln 核实):
  1. `cpp/generated/proto/proto.vcxproj`
  2. `cpp/generated/table/table.vcxproj`
  3. rpc 工程
  4. `cpp/generated/grpc_client/grpc_client.vcxproj`
  5. `cpp/libs/services/scene/scene.vcxproj`
  6. `cpp/nodes/scene/scene.vcxproj`
  7. gate 工程
  8. `cpp/tests/aoi_test/aoi_test.vcxproj`
- 然后执行 `pwsh tools/scripts/run_cpp_tests.ps1 -Filter aoi_test`。

**4. Go(批 1、批 2)**
```
cd go/match && go vet ./... && go test ./... -count=1
cd go/client_rpc_router && go test ./... -count=1
cd tools/merge_zone && go test ./... -count=1        (批 4)
cd robot && go mod vendor && go build ./...
```

**5. 端到端(批 4)**
- 执行 `pwsh tools/scripts/start_game.ps1`(默认路由模式)。
- 在 `robot/` 下执行 `.\robot.exe -c etc/team_smoke.yaml`,形态 `expect_cross_zone_allowed: false`。
- 双 zone 用 `pwsh tools/scripts/dev_tools.ps1 -Command dev-start-zones`(父 shell 先设 `GATE_CLIENT_RPC_ROUTER=1`)。
- 把 match yaml 改成 `Team.AllowCrossZone: true`,**重启所有 match 实例**,以 `expect_cross_zone_allowed: true` 再跑一次。
- 回归:`etc/battle_smoke.yaml`、`etc/battle_smoke_cross_zone.yaml`、`etc/guild_smoke.yaml`。

**6. 失败时保留**
- match 日志里含 `[team]`、`[gather]` 的行;
- scene 日志里含 `PlayerTeam`、`Follow` 的行;
- robot 的 `TEAM_SMOKE_FAIL` 行;
- `/metrics` 中 `team_*`、`match_*` 的快照;
- 路由服中 `ClientPlayerTeam` 相关的日志。

---

## J. 风险与需要用户拍板的事项(附推荐)

| # | 事项 | 选项 | **推荐** |
|---|---|---|---|
| J-1 | **整队开战形态**(DV-3) | a) v1 不补位即时开战，不进队列;b) 队伍作为元素进 PVE_TEAM 队列，和陌生人拼单(需要装箱、滚动升级开关、LPOS 清扫，见 §E.6) | **a**,b 放 v2。问道类组队副本以整队为主;b 会牵动 D3/D5 的全部 Lua,还有滚动升级风险(`matcher.go:438-441`) |
| J-2 | **权威存储与 D2 例外**(DV-1/2) | a) SharedRedis 一条 Lua(本方案);b) MatchRedis `{mq}` + 跨实例投影 | **a**。K8s 上 SharedRedis 不淘汰、MatchRedis 是 volatile-lru(§C.2);a 没有投影修复链 |
| J-3 | **JoinQueueRequest 不加 team_id**(DV-4) | 不加 / 加 | **不加**,整队入口只有 StartTeamMatch |
| J-4 | **生产跟随只限同 zone、同 scene 节点**(DV-6) | 接受 / 先做持久化交接屏障 | **接受**,交接屏障另立项;冒烟限定单节点 |
| J-5 | 队伍人数少于副本配置人数时 | 允许开战 / 拒绝 | **允许**(先例:PVE_SOLO 1 人开战) |
| J-6 | PVE_TEAM 人数来源 | 沿用 yaml `PveTeamSizeByConfigId`(本地只配了 `"1": 3`,见 `match_service.yaml:85-86`)/ Go 侧读 `DungeonTable.max_team_size`(`generated/tables/dungeon.json` 里是 5/5/10,Go 目前没有表访问) | **v1 沿用 yaml**,并记录与表不一致;Go 查表另立项(backlog P2-05)。是否把 `"1"` 改成 5 需要拍板，会影响 battle_smoke 的陌生人凑单人数。**注意 K8s 模板只渲染键 `"1"`**(`k8s_deploy.ps1:1401`、`:1942-1943`),新增 config id 必须同步改模板(批 1 第 28 项) |
| J-7 | 谁能邀请 | 仅队长 / 任意队员 | **仅队长** |
| J-8 | 队员能否单人排队 | v1 不拦(开战预检会拒)/ JoinQueue 读 team 索引拦截 | **v1 不拦** |
| J-9 | 战斗中能否变更名单 | 只在开战锁期间拒绝 / 持有 battle:lock 时一律拒绝 | **只在开战锁期间拒绝**。战斗基于快照，与名单解耦 |
| J-10 | 离线处理 | v1 只在 session 消失时惰性转让队长 / v1.1 清扫器(队员离线 300s 移出、单人队 1800s 解散，需要选主和 ver CAS) | **v1 只做惰性转让**;离线队员留在队里，直到被踢或 24h 过期 |
| J-11 | 展示信息 | 读 PlayerAllData(尽力而为)/ 全部填 0 / scene 写 `player:brief:<id>` | **v1 读 PlayerAllData**;如果压测发现 blob p99 超过 64KB,退回全部填 0;昵称功能上线时一起做 brief |
| J-12 | 跟随体验 | 入队是否立即拉人;成员自己换图后被拉回;暂离和归队(`kActorStateTeamFollow` + tip 10000,动作状态表需要重填) | v1:**入队不拉人，保留被拉回，暂离放 v1.1** |
| J-13 | SharedRedis 淘汰策略 | 要求 noeviction(K8s 现状满足)/ 接受本地 allkeys-lfu | **生产要求不淘汰**,并写进运维文档;本地 8GB allkeys-lfu 接受 |
| J-13a | AllowCrossZone 切换 | yaml 加滚动重启 / Redis 运行时开关 | **yaml**,混跑窗口影响有界，用 `team_cross_zone_allowed` gauge 观察 |
| J-14 | 超时预算;match 和 team 注册使用 POD_IP | a) match `Timeout` 保持 5000,team 方法入口自设 3500ms 预算;b) `Timeout` 改 4000(会截断既有 WatchBattle 同步链，最坏 >4s);c) 保持 5000 并把路由服 `ForwardTimeoutMs` 提到 6000(连带路由服 `Timeout` 须 >6000) | **a,POD_IP 放进批 1 一起修**。a 只动 team 自己的代码，不改变 MatchService 的超时行为，也不动路由服;MatchService 既有的"5000 == ForwardTimeoutMs"问题登记为 J-28 ⑤ |
| J-15 | 生成器多生成 `go/team/generated/` | 接受 / 改生成器跳过 | **接受**并注明;改生成器等于动工具链 |
| J-16 | 生成器会改写客户端仓 | 用关闭 Unity 生成的配置副本 | **必须用副本** |
| J-17 | `cpp/tests/team_test` 死工程(backlog D-15) | 删除 / 重写 | **删除**,用例改由 Go 的 `rules_test.go` 覆盖 |
| J-18 | 合服 | preflight 加 P7 / 合服时清空 `team:*` | **P7**,运维手册写明合服前解散队伍，或等待 24h |
| J-19 | MessageLimiter 额度 | 默认每秒 3 次 / 按消息配 | **按消息配**:查询类每秒 5 次，写操作每秒 3 次 |
| J-20 | 战斗站位偏离 §11.6 | v1 按 roster 顺序 / 在 CreateBattle 里显式传槽位 | **v1 按顺序并记录偏离**,显式槽位放 v2 |
| J-21 | message_id 不是独立数值段(DV-5) | 接受 | **接受**,修订 D7 文字 |
| J-22 | 撤回申请 CancelApplication、我的申请列表 | v1 / v1.1 | **v1.1**(申请 120s 自动过期) |
| J-23 | 手写约 84 个文件(§I.1),超过 30 个的阈值 | 分 5 批逐批授权 | **分批**,批 0 通过后再确认批 1 |
| J-24 | port-feasibility / port-decisions 有他人未提交修改 | 协调后再写 D7 注记 | **批 0 前协调** |
| J-25 | S_COMMIT 同时操作多个 key,SharedRedis 以后集群化会受阻 | 登记进禁止集群化清单 | **登记** |
| J-26 | 推送至多一次投递 | 客户端靠拉取自愈(§H.2、§H.3) | **接受** |
| J-27 | 在线态延迟(靠拉取刷新) | v2 由 player_locator 补发 presence 事件 | **v1 接受**,v2 立项 |
| J-28 | 另开任务，不混进组队批次 | ① `s2s_player_scene_handler.cpp:23` 把 scene_id 当实体句柄;② `validate` 和入队失败回滚里的无条件 `deleteTicket`(`joinqueuelogic.go:199-201`、`queue.go:491-496`);③ match 的 `Etcd.Key: matchservice.rpc` 与"全局服务 Key 留空"的口径不一致(`match_service.yaml:7`,port-decisions.md:312);**④ Agones 建场景许可缺失**:commit `6c4021ae5` 删掉了 gRPC `CreateScene` 包装函数里、守护段之外的 `AcquireCreatePermitBlocking` 块(20 行),现在 `scene_node_service.cpp:18-65` 的 `HandleCreateScene` 不申请许可，全仓只剩声明/定义和单测(`agones_scene_lifecycle.h:134`、`.cpp:214`),`scene_handler.cpp:732-733` 的注释仍声称 gRPC 路径用阻塞版本。从 `git show 6c4021ae5^:cpp/nodes/scene/handler/grpc/scene_node_service.cpp` 恢复，并挪进守护段或生成器模板，彻底消除 regen 吞代码;**⑤** MatchService 的 zrpc `Timeout` 5000 与路由服 `ForwardTimeoutMs` 5000 相等，服务端截止与路由服截止赛跑 | ①②③⑤ **各自单独立项**;**④ 必须在组队批 0 regen 之前完成**,否则会被误认为组队引入的回归 |
| J-29 | 队伍视图的性别/头像 | a) v1 gender 恒 0,客户端放宽头像条件(按 ClassId 取默认性别立绘或占位);b) 服务端补性别：性别只在账号 blob(`user_accounts.proto:10`),需要在 J-11 的 `player:brief:<id>` 方案里一起做 | **a**。b 牵动 login/账号数据链路，与昵称一起做 |
| J-30 | 与 trade(聚宝斋)会话的生成顺序 | a) 等 trade 提交(它已在工作区导表并生成，message_id 196..200),再开组队批 0;b) ~~组队先生成，用 HEAD 版 proto_gen.yaml 副本~~ **已排除**:生成器只写本次解析到的方法(DV-5),会抹掉 trade 的号并可能把 196..200 发给 team;c) 组队基于含 trade 块的工作区配置生成，把 trade 未提交产物一并带进组队提交 | **a**。b 会撞号;c 会把他人半成品混进组队提交;Tip.xlsx 是二进制不能合并。代价只是等待 |

### 仍待核实的断言汇总
2026-09-15 已定论并写入正文、从本清单删除：生成器对 `team/` 的节点映射(`TeamNodeService`,§B.1);必定生成 `go/team/generated/` 与 `cpp/generated/grpc_client/team/*`(§B.5、§I.1);common event 的 vcxproj 登记位置(§I.1 批 0 第 8 项);scene 查玩家实体用 `tlsEcs.GetPlayer(playerId)`;`BattleSettlementEvent` 的玩家字段是 `settlement().player_id()`;`location.node_id` 是十进制字符串(§F.2);客户端 `gen_proto.ps1` 已含 `proto_option.proto`(§H.1);match 指标文件是 `go/match/internal/metrics/metrics.go`。

仍待核实:
- `PlayerAllData` blob 的体积(J-11)。
- robot 同节点换图用哪条消息(§I.5 S6)。
- rpc 和 gate 的 vcxproj 路径(§I.6 第 3 步)。
- `Get-AuthoritativeScalar` 能否整段读取 yaml map(§I.1 批 1 第 28 项)。

---

## 评审处理记录(2026-09-15)

三路对抗评审(并发 C / 集成 I / scene 生命周期 S)共 27 条。每条都打开代码或工作区核实过。行号取自 2026-09-15 工作区;`player_battle.cpp`、`k8s_deploy.ps1` 等文件有他人未提交修改，行号可能漂移。

| # | 严重度 | 发现(摘要) | 结论 | 理由与核实证据 | 文档修订位置 |
|---|---|---|---|---|---|
| C-1 | major | StartTeamMatch 预检用旧名单，加锁走 Mutate 重算，名单可能与建票不一致 | **采纳** | Mutate `{0}` 后重读并重算规则;RespondInvite(accept)由被邀请人发起，不经队长。竞态成立 | §E.1(第 1–6 步整轮重来，`ver0` 钉死，`match_lock_roster`,set 断言，第 7/8 步只用锁内名单);§B.1 `TeamRecord.match_lock_roster`;§I.3 #28 |
| C-2 | major | 写请求不带 team_id,迟到执行会误伤新队伍 | **采纳** | `go-zero@v1.10.0/zrpc/internal/serverinterceptors/timeoutinterceptor.go:40-72` handler 在独立 goroutine,`ctx.Done()` 后直接返回;`GameClient.cs:1088` 15s 后放开 | §B.1 `expected_team_id`;§C.5 `bindCaller/bindTarget`、提交前 `ctx.Err()`;§D.5 队伍绑定;§D.6 迟到执行表;§A.3 第 7 条;§I.3 #24、#25。KickMember 在"仍是 A 队"时迟到兑现，接受并写明 |
| C-3 | major | 不经提交的视图的 epoch 与记录不同源，客户端按 (epoch,version) 误判 | **采纳** | S_READ 只返回 KEYS[1] 一人的 tid/epoch;`notify_online` 推给他人时拿不到同源 epoch | §C.4 前提与冲突判定;§C.5 新增 S_READ_MEMBERS;§G.3;§H.3 冲突规则;§I.3 #11、#26 |
| C-4 | minor | expectedVer="0" 兼作"必须不存在",非建队重试会复活已解散队伍 | **采纳** | 原 Lua 在 `ARGV[1]=="0"` 且 cur 为 nil 时放行 | §C.5 哨兵改 `"new"`,非建队遇记录缺失一律 `{0}`;Mutate 第 1 步记录缺失不进 S_COMMIT;§D.5 CreateTeam 行(本轮顺手修掉残留的 `expectedVer=0`);§I.3 #19 |
| C-5 | minor | S_COMMIT 先 ZADD 后 ZREM,过期后重邀同一人会丢反查索引 | **采纳** | 过期清理进 ID、重邀进 IA,两集合可重叠 | §C.5 Go 侧 `ID := ID \ IA`,Lua 先 ZREM 后 ZADD(双保险);§D.5 前言;§I.3 #20 |
| C-6 | minor | ListMyInvites 读后删会误删新索引;ZCARD 上限预检非原子 | **采纳** | 两处都是 Lua 外"先读后写" | §C.5 新增 S_INVITE_LIST / S_INVITE_PRUNE(score 不变才删);上限移入 S_COMMIT(`{-3,i}`);§D.1;§D.5 InviteToTeam / ListMyInvites 行;§I.3 #21、#23 |
| C-7 | minor | EndMatch 复用 3 次重试，锁期间申请/邀请持续 ver+1 会饿死 | **采纳** | 锁期间允许申请与邀请(§E.4) | §E.1 EndMatch 专用循环(token 不符 / 锁过期即停，退避+抖动，截止 = 锁过期时刻，另设 110s 单调上限(2026-09-29 更正,原 90s;2026-10-12 起改为由锁时长推出:锁时长 + 2s + 1.2s,见 §E.1 EndMatch 第 4 步 / W.4));§I.3 #30。未选"只 CAS 锁字段的 Lua":锁字段在 pb 里，Lua 解不了 pb,要改存储形态 |
| C-8 | minor | 过期时间用各实例 Go 墙钟，违背 §11.3 | **采纳** | match 全服多实例，偏快实例会提前放行名单变更 | §C.4 "唯一时钟源"= SharedRedis `TIME`;S_READ/S_COMMIT/S_INVITE_LIST 返回 nowMs;§B.1 字段注释;§I.3 #22 |
| C-9 | minor | 建票报错(结果未知)的成员不回滚;补偿继承 RPC ctx 会失败 | **采纳** | `queue.go:246-263` 出错时是否已写入未知;`joinqueuelogic.go:238-239` matched 态不自愈 | §E.1 第 7 步回滚集合含"返回 err 的成员"、按本次 ticket id CAS 删，补偿用独立 ctx;§E.3 新行;§A.3 第 7 条;§I.3 #29 |
| I-1 | major | team 不 import logic,却要用 logic 未导出的契约 key/读取/推送函数 | **采纳** | `logic/keys.go:134-150`、`location.go:17`、`push.go:26/42/51`、`queue.go:206` 全部小写未导出 | §A.2 新增叶子包 `go/match/internal/playercontract`(不叫 sharedkeys,因为除 key 外还有读取和推送封装)与依赖图;§F.3;§I.1 批 1 #16–21 |
| I-2 | major | 文首说 Tip.xlsx 无改动不实;trade 会话正改批 0 生成源 | **采纳** | openpyxl 只读:工作区第 208 行 `//trade_error base=20000`、第 214 行 `attribute_error`,team 段 96–114 未变;`git diff proto_gen.yaml` +14 行 trade 块。**本轮复核发现 trade 已完成生成**(message_id 196..200 未提交) | 文首工作区注意;§I.2 批 0 前置③;§B.5 编辑冲突;DV-5、D7 行、§H 删掉具体号;§I.1 批 4 ⚠;J-30 |
| I-3 | minor | 漏 domain_meta 的后果写成"走 TCP",实为没消息号、gate 踢人 | **采纳** | `prototools/descriptor.go:73-115` 只遍历 DomainMeta source;`cpp/service_register_info.go:331` 由 `CcGenericServices()` 决定生成 handler 还是 sender(2026-09-17 更正:gate 侧协议号不由它决定，而由 `domain_meta.<域>.rpc.type` 决定，见 §B.1);`model.go:77-85` 未设为 false;gate `client_message_processor.cpp:883-893` forceClose | §B.5 后果改写;§B.1 显式 `option cc_generic_services = false;`;§I.6 第 2 步核对 15 条 |
| I-4 | minor | grpc_client 登记写成"如果生成了",实际必定生成 | **采纳** | guild 只配 go outputs,仍有 `grpc_client.vcxproj:31/:48`、`CMakeLists.txt:46`、`grpc_init_client.cpp:283 guildpb::InitGuildGrpcNode`;trade 同样只配 go outputs,也生成了 `cpp/generated/grpc_client/trade/` | §I.1 批 0 #11、#12 改必做;§B.1 节点类型定论;"仍待核实"清单删去已定论项 |
| I-5 | minor | match 新增 data_service 客户端未要求 NonBlock,会成为启动硬依赖 | **采纳** | `go/guild/etc/guild.yaml` `DataServiceRpc.NonBlock: true`;`match_service.go:44` `svc.NewServiceContext` 早于注册和 Start | §D.1 `DataServiceRpc` 行;§I.1 批 1 #23、#28;§I.2 批 1 完成标准;§I.3 #27 |
| I-6 | minor | Timeout 5000→4000 会截断既有 WatchBattle 同步链 | **采纳**(方案与评审两选项不同) | `match_service.go:102` 同一 zrpc server;`spectate.go:34-35` add/remove 各 3s | §A.3 第 7 条改为**保持 5000**,team 方法入口自设 3500ms 预算;J-14 列三选项推荐 a;§I.2 批 1 加 battle_smoke 观战回归。未选"路由服提到 6000":波及所有经路由服的服务;未选"WatchBattle 裁剪超时":超出组队范围 |
| I-7 | minor | MatchNodeService 端口监听前注册;`logx.Must` 退出不 Close 租约 | **采纳** | `match_service.go:116-128` 注册早于 `:158 s.Start()`;HEAD 版 `chat.go` 用 `logx.Must` | §A.3 第 2–5 条:先 `go s.Start()`,TeamNodeService 用 `RegisterAfterListening` 探端口后再注册 MatchNodeService;失败先 Close 已成功注册再退出。MatchNodeService 不迁 shared registry,避免改变 node_id 失租语义 |
| I-8 | minor | K8s 模板行号不符;`PveTeamSizeByConfigId` 只渲染键 "1" | **采纳** | `k8s_deploy.ps1:1392` Timeout、`:1401` `PveTeamSizeByConfigId.1`、`:1904` ListenOn、`:1942-1943` 模板只有 `"1"`、`:1789`/`:2089` NonBlock | §D.1 行号;§A.3 第 3 条行号;§I.1 批 1 #28;J-6 注意事项;待核实清单加 `Get-AuthoritativeScalar` 能否读整段 |
| I-9 | minor | 客户端先于 gate 升级会被当非法包踢下线，契约没写 | **采纳** | `client_message_processor.cpp:883-893`;面板 30s 轮询必然触发 | §H 顶部"发布硬约束";§I.2 发布顺序末尾"客户端最后发" |
| S-1 | major | HMGET 缺 key 返回两个 NIL 的数组，scene 判"未知"错误，TeamId 残留 | **采纳** | `player_scene.cpp:47` 只判 `REDIS_REPLY_NIL`;`aoi.cpp:27-33` 同 team_id 即 kTeammate | §F.2 三态 `ParseTeamIndexReply`、`ApplyMembership(keyMissing)`、LoadTeamInfo 投影缺失时 `EXISTS team:rec` 回查;§F.3 自愈/修复也发事件;§C.6 表;§I.4 用例。队伍 24h 整体过期没有任何提交，仍不发事件，残留到下次进场，只影响 AOI 淘汰顺序，接受并写明 |
| S-2 | major | 客户端 TeamUiState 守不住单飞，FIFO 回包会错配 | **采纳** | `TeamUiState.cs:47` 10f、`:99-107` SetSnapshot→InvalidatePending、`:129-131`;`GameClient.cs:1072-1074` 入列、`:1088` 15s、`:1157-1166` 取首条 | §H.2 第 5 条(单飞放传输适配器层);§H.3(推送独立路径不动 pending、回包也按排序规则、超时 ≥15s) |
| S-3 | major | regen 后看 git diff 查不出 Agones 块缺失，块早已被删 | **采纳** | `git show 6c4021ae5` 删除 `AcquireCreatePermitBlocking` 调用;全仓只剩 `agones_scene_lifecycle.h:134`、`.cpp:214`;`scene_handler.cpp:732-733` 注释过时 | §I.6 第 2 步改正向 grep 断言;§I.2 批 0 前置②;J-28 ④(批 0 前单独修复) |
| S-4 | minor | trade 改 proto_gen.yaml 未生成，批 0 会混入他人产物、判据失真 | **采纳**(与 I-2 合并) | 同 I-2;本轮复核 trade 已生成未提交 | 同 I-2;另见下方"本轮自查"第 1 条 |
| S-5 | minor | 跟随补检查挂在结算事件上，不覆盖取消/作废/reaper,丢弃事件时误触发 | **采纳** | `player_battle.cpp` 摘 InBattleComp 处:`:295`、`:366`(ClearBattleFreeze 内，调用点 `:750/:1285/:1295/:1540`)、`:1148`、`:1321`、`:1532`;`:1229-1237` battle_id 不匹配直接丢弃。评审给的 `:1328` 在工作区是 `:1321`(行号漂移) | §F.1 第 6 条;§F.2 "战斗冻结解除"行(`RemoveInBattleComp` 统一回调);§I.1 批 3 #7,`battle_event_handler.cpp` 不改;待核实清单删两项 |
| S-6 | minor | 登录时"战斗中不跟随"碰巧依赖 hiredis 跳数 | **采纳** | `player_lifecycle.cpp:408` 先 HandleEnterScene、`:431` 后 OnPlayerEnterScene;`player_battle.cpp:1417-1431` GET 挂起结算 → RestoreBattleFreezeOnLogin,`:976` 在 EVAL 回调里 emplace | §F.2 `CheckFollowLeader` 一跳 `MGET location + battle:lock:{<self>}`,锁存在或读失败 fail-closed |
| S-7 | minor | 幂等早退跳过第 5 步;扇出不排除宽限期旧会话;多跳回调只判 valid | **采纳** | `player_scene.cpp:195-202` 早退在第 5 步之前、`:51` 只判 valid;`player_lifecycle.cpp:290-301` 已有 SessionMap 活会话判法;`enterscenelogic.go` samePlacement 重连 | §F.2 调用点移到 `EnterScene` 第 3 步之后 + s2s 补调;多跳回调通用规则(`valid && GuidForLog==playerId`);CheckFollowLeader 会话校验 |
| S-8 | minor | RefreshTeammateAoi 只遍历自己的兴趣表，不对称条目得不到修正 | **采纳** | `interest.cpp:105-114` 满容量淘汰;`:145-160` UpgradePriority 找不到条目直接 return;`aoi.cpp:111-121` 两个方向分别判 CanSee | §F.4 按当前格+邻格遍历〔2026-12-25 改为按已有的关注关系找〕、双向修正、新增 `DowngradePriority`;§I.4 不对称用例 |
| S-9 | minor | v1 gender 恒 0,客户端头像推导要求 Gender 1/2,永远"待同步" | **采纳** | `TeamWindow.cs:283-284` 条件、`:294` 待同步、`:347-348` 门派只看 ClassId | §G.2;§H.4 头像行;§B.1 字段注释;J-29(推荐 a:客户端放宽条件) |

**统计**:27 条全部采纳，驳回 0。I-6 与 C-7 采纳的是问题本身，修复方案与评审建议不完全相同，理由已写在表中。

**本轮自查追加(不在 27 条内)**:
1. **发号器行为与 DV-5 原描述不符**。读 `service_register_info.go:69/:148-166/:170-213` 得知：没解析到的域会从 `message_id.txt` 丢号，新方法从空闲号里随机取。因此 I.2 原先的退路"HEAD 版 proto_gen.yaml 副本"会抹掉 trade 已生成的 196..200 并造成撞号。已修订 DV-5、D7 行、§I.2 批 0 前置③(必须等 trade 提交)、§I.6 第 2 步(禁止缺域配置，核对无旧行消失)、J-30(排除 b)。
2. §D.5 CreateTeam 行残留 `expectedVer=0`,已改 `"new"`;J-23 文件数"约 76"与 §I.1 合计 84 不一致，已改;§C.5 Mutate 第 1 步记录缺失时补 LeaveTeam 回成功，与 §D.6 口径一致。

---

## 实现记录(2026-09-15,worktree feature/team-system,未编译)

> **位置与状态**(2026-09-17 更新):worktree `E:\work\xuanming-server-mmo-team3`,分支 `feature/team-system-v3`,**基于 `2a2b793f8`**(= 当时主工作区 `main` 的 HEAD,R.4 ⑧ 的"合到主工作区当前 HEAD"已经做完,合并冲突 2 处:`PROGRESS.md`、`go/match/match_service.go` 的 `showVersion` 与组队注册常量并存,均已手工解决)。**已导表、已生成、已按生成名对齐;仍未提交、未合并回主工作区、未编译、未测试**(AGENTS §10.1)——生成与导表的实际结果见文末「生成记录(2026-09-17)」。
>
> **本 worktree 的特殊约束**:`third_party/` 各子模块目录是**空的**(不能 junction:子模块 `.git` 文件指向相对路径会让本 worktree 的 git 整体报错,已实测)。因此 C++ 编译前必须先补齐 third_party(见文末「给 Gemini 的验证清单」第 0 步);proto 生成时 `proto_gen.yaml` 的 `grpc_dir` / `protobuf_dir` 要在配置副本里改成主工作区绝对路径。
>
> 迁移链:首版 `E:\work\xuanming-server-mmo-team`(分支 `feature/team-system`,基于 `8487d5e1f`)→ `-team2`(分支 `feature/team-system-v2`,基于 `4069f33b0`)→ `-team3`(当前)。下文"本 worktree 基点 `8487d5e1f`"「主工作区 HEAD 是 `4069f33b0`」等核对记录保留作历史;R.4 ⑧ 的冲突热点在 v2/v3 迁移时已逐条合好。
>
> **已做的静态检查**(不能代替编译):
> - 全部 37 个新增/修改的 Go 文件跑过 `gofmt -l -e`,无语法错误、无格式差异;
> - `k8s_deploy.ps1` 用 PowerShell AST 解析(0 错误);yaml 用 PyYAML、vcxproj 用 `[xml]` 解析;
> - 收尾阶段人工逐文件交叉核对(相当于人肉编译):import 路径与包名、类型/函数/方法签名、接口实现完整性、未使用变量与导入、Lua KEYS/ARGV 与 Go 调用、配置字段与 yaml 键、测试辅助函数是否存在、C++ include 与声明/定义、vcxproj/CMake 登记与文件名、Go 投影格式与 C++ 解析、event 名、robot 与服务端协议字段。核出 1 处跨模块不一致并已修(见 R.3 "收尾"),其余一致。
>
> **主工作区已前进**(2026-09-16 只读核对):主工作区 HEAD 是 `4069f33b0`,比本 worktree 的基点多 7 个提交。其中 trade 已导表、生成并提交(`proto/message_id.txt` +5、`Tip.xlsx`/`MessageLimiter.xlsx` 已改、`proto/trade/*` 已入库),J-30 的前置条件看起来已满足;`scene_node_service.cpp` 已恢复 `AcquireCreatePermitBlocking`(`:180`),J-28 ④ 看起来已完成。**regen 之前必须先把本分支合到主工作区当前 HEAD 之上**(合并热点见 R.4 ⑧),不许在 `8487d5e1f` 基点上生成。

### R.1 已落码文件清单(按批)

**批 0 · 契约与工程登记(14 个)**

| 路径 | 新/改 | 摘要 |
|---|---|---|
| `proto/team/team.proto` | 新 | §B.1 全量:`ClientPlayerTeam`(12 个请求 + 3 个 Notify*)、26 个 message、3 个 enum |
| `proto/common/event/team_event.proto` | 新 | `PlayerTeamRefreshEvent{player_id}` |
| `proto/common/component/team_comp.proto` | 改 | `TeamId.membership_epoch = 2` |
| `proto/match/match_service.proto` | 改 | `party_member_ids` 标 `[deprecated = true]` |
| `tools/proto_generator/protogen/etc/proto_gen.yaml` | 改 | `domain_meta` 末尾加 team 块 |
| `cpp/generated/proto/{proto.vcxproj, proto.vcxproj.filters, CMakeLists.txt}` | 改 | 登记 `team/team.{pb,grpc.pb}.*`、`common/event/team_event.pb.*` |
| `cpp/generated/grpc_client/{grpc_client.vcxproj, CMakeLists.txt}` | 改 | 登记 `team/team_grpc_client.{cpp,h}` |
| `cpp/nodes/scene/{scene.vcxproj, scene.vcxproj.filters, CMakeLists.txt}` | 改 | 登记 `handler/event/team_event_handler.{cpp,h}` |
| `docs/design/cross-zone-matchmaking.md` | 改 | D2 的 team 例外;§4.2 指针;§10.0 禁止集群化清单加 S_COMMIT/S_TOUCH/S_HEAL_ORPHAN/S_READ_MEMBERS |

未做(被其他会话占用或必须在生成后做):`data/tip/Tip.xlsx`、`data/MessageLimiter.xlsx`、`docs/design/xuanming-port-feasibility-20260902.md` 的 D7 修订注记。见 R.4。

**批 1 · 名册核心 + match 基建(30 个)**

| 路径 | 新/改 |
|---|---|
| `go/match/internal/team/{errors.go, keys.go, scripts.go, rules.go, store.go, homezone.go, presence.go, view.go, notify.go, service.go, server.go}` | 新 |
| `go/match/internal/team/{rules_test.go, store_test.go, service_test.go, errors_test.go}` | 新 |
| `go/match/internal/playercontract/{playercontract.go, playercontract_test.go}` | 新 |
| `go/match/internal/logic/{keys.go, location.go, push.go, queue.go}` | 改(转调 playercontract) |
| `go/match/internal/{config/config.go, svc/servicecontext.go, discovery/node_watcher.go, metrics/metrics.go}` | 改 |
| `go/match/etc/match_service.yaml` | 改(`"1": 5`、`Team`、`DataServiceRpc`) |
| `go/match/match_service.go` | 改(§A.3 装配,收尾阶段完成) |
| `go/match/match_service_test.go` | 新(收尾阶段:NodeInfo 契约、advertisedHost) |
| `tools/scripts/k8s_deploy.ps1` | 改 |
| `deploy/k8s/manifests/go-svc/match.yaml` | 改(POD_IP) |

**批 2 · 不补位整队开战(8 项;其中 `team/{service,rules,store}.go` 与批 1 是同一批文件,`match_service.go`、`logic/queue.go` 的改动已算在批 1,净增 5 个文件)**

| 路径 | 新/改 |
|---|---|
| `go/match/internal/logic/{team_battle.go, team_battle_test.go}` | 新 |
| `go/match/internal/logic/{gather.go, joinqueuelogic.go}` | 改 |
| `go/match/internal/team/{service.go, rules.go, store.go}` | 改 |
| `go/match/internal/team/team_battle_test.go` | 新(清单外,见 R.3) |

**批 3 · scene 同节点跟随与 AOI(22 个,含删除 4 个)**

| 路径 | 新/改/删 |
|---|---|
| `cpp/libs/services/scene/player/system/{player_team.h, player_team.cpp, player_team_aoi.cpp}` | 新(`player_team_aoi.cpp` 在清单外,见 R.3) |
| `cpp/nodes/scene/handler/event/team_event_handler.{h,cpp}` | 新(预置生成物,业务只写在守护段) |
| `cpp/libs/services/scene/player/system/{player_scene.h, player_scene.cpp, player_lifecycle.cpp}` | 改 |
| `cpp/nodes/scene/handler/rpc/player/s2s_player_scene_handler.cpp` | 改(守护段) |
| `cpp/libs/services/scene/battle/system/player_battle.cpp` | 改(`RemoveInBattleComp`) |
| `cpp/libs/services/scene/spatial/system/interest.{h,cpp}` | 改(`DowngradePriority`) |
| `cpp/tests/aoi_test/{aoi_system_test.cpp, interest_system_mock.cpp}` | 改 |
| `cpp/libs/services/scene/{scene.vcxproj, scene.vcxproj.filters, CMakeLists.txt}` | 改 |
| `cpp/tests/team_test/{team.sln, team.vcxproj, team.vcxproj.filters, teamlist_test.cpp}` | 删(J-17,普通删除,未 `git rm`) |
| `tools/scripts/run_cpp_tests.ps1` | 改 |

**批 4 · 冒烟与收尾(8 个)**

| 路径 | 新/改 |
|---|---|
| `robot/{team_smoke_scenario.go, etc/team_smoke.yaml}` | 新 |
| `robot/{main.go, config/config.go}` | 改 |
| `tools/merge_zone/{preflight.go, integration_test.go}` | 改(P7) |
| `docs/design/team-system.md`(本节)、`PROGRESS.md` | 改 |

合计手写 79 个文件(批 0/1/2/3/4 = 14/30/5/22/8,含删除 4 个)。生成物一个都没有落盘。

### R.2 生成前置引用清单(regen 之前编不过的符号,已去重)

代码已经按生成器的命名规则提前引用下列符号。生成后如果**名字对不上,改引用方,不许手改生成物**。

| # | 符号 | 预期来自 | 引用方 |
|---|---|---|---|
| 1 | Go `teampb "proto/team"`(包名 `team`):26 个 message、3 个 enum(`TeamMatchState_TEAM_MATCH_STATE_*`、`TeamChangeReason_TEAM_CHANGE_REASON_*`、`TeamEventType_TEAM_EVENT_TYPE_*`)、`ClientPlayerTeamServer` / `UnimplementedClientPlayerTeamServer` / `RegisterClientPlayerTeamServer` | `go/proto/team/team.pb.go`、`team_grpc.pb.go` | `go/match/internal/team/*`、`go/match/match_service.go`、`robot/team_smoke_scenario.go` |
| 2 | Go `event.PlayerTeamRefreshEvent`;C++ `::PlayerTeamRefreshEvent` | `go/proto/common/event/team_event.pb.go`;`cpp/generated/proto/common/event/team_event.pb.{h,cc}` | `team/notify.go`、`service_test.go`;`player_team.cpp`、`team_event_handler.{h,cpp}` |
| 3 | C++ `::TeamId::membership_epoch()` / `set_membership_epoch()` | `cpp/generated/proto/common/component/team_comp.pb.h` | `player_team.cpp` |
| 4 | `game.PlayerTeamRefreshEventEventId`(Go);C++ 同名常量 + `DispatchSceneKafkaCommand` 的白名单 case | `proto/event_id.txt` → `go/match/generated/pb/game/event_id.go`;`cpp/generated/rpc/service_metadata/common_event_team_event_event_id.h` 与 `cpp/nodes/scene/handler/event/scene_kafka_command_router.cpp` | `team/notify.go`、`service_test.go`;scene Kafka 命令路由 |
| 5 | `game.ClientPlayerTeam{CreateTeam,GetMyTeam,ApplyJoinTeam,HandleApplication,InviteToTeam,RespondInvite,ListMyInvites,LeaveTeam,KickMember,TransferLeader,DisbandTeam,StartTeamMatch,NotifyTeamSnapshot,NotifyTeamInvite,NotifyTeamEvent}MessageId`(15 个,数值由发号器定) | `proto/message_id.txt` → `go/match/generated/pb/game/message_id.go`、`robot/generated/pb/game/message_id.go`、`go/client_rpc_router/generated/pb/game/{message_id,route_table}.go`、`cpp/generated/rpc/service_metadata/team_service_metadata.h`(另会多出 `go/team/generated/`,J-15) | `team/{notify,service}.go`、测试;`robot/team_smoke_scenario.go`;MessageLimiter 额度 |
| 6 | `table.TeamError_kTeam{NotLeader,HomeZoneUnknown,CrossZoneDenied,InviteNotFound,InviteLimit,InMatch,MemberOffline,MemberInBattle,MemberNotReady,DungeonNotOpen,SizeExceeded,StateChanged,Internal}`;`tip.Segments` 的 team 段 Hi/Count;`tip.Faults` 含 TeamInternal | `Tip.xlsx` 加 13 行 → `go/shared/generated/pb/table/team_error_tip.pb.go`、`go/shared/generated/tip/{segments,faults}.go`(robot 还要 `go mod vendor`) | `team/errors.go`、`errors_test.go`、`server.go`(`serverbase.TipVerdict`);`robot/team_smoke_scenario.go` |
| 7 | C++ `cpp/generated/proto/team/team.{pb,grpc.pb}.{h,cc}` | proto 生成 | 已登记进 proto 工程(文件不存在前 proto 工程编不过) |
| 8 | C++ `cpp/generated/grpc_client/team/team_grpc_client.{h,cpp}`(`teampb::InitTeamGrpcNode` 等)+ `grpc_init_client.cpp` 改写 | protogen grpc_client | 已登记进 grpc_client 工程;gate / scene 链接 |
| 9 | `event_handler.cpp` 里 `TeamEventHandler::Register()/UnRegister()` 的调用与 `#include "team_event_handler.h"` | protogen 按 `proto/common/event/` 重新生成 | regen 前事件处理器不会被注册;`team_event_handler.{h,cpp}` 已按模板预置,regen 时保留守护段 |
| 10 | `robot/logic/handler/client_player_team_*.go`(15 个)与 `message_body_handler.go` 分发条目;`robot/vendor/proto/team` | protogen robot 生成 + `go mod vendor` | robot 整包编译 |

已在收尾阶段落地、不再是前置引用的:`logic.NewTeamBattleStarter` 注入 `team.NewService`、`advertisedHost` 读 POD_IP(都在 `match_service.go`)。

### R.3 偏离清单(相对本文正文)

**契约(批 0)**
- team 块放在 `domain_meta` 末尾,与 trade 块不在同一段文本;`team.proto` 用多行排版(字段号、类型与 §B.1 逐条一致)。
- `cross-zone-matchmaking.md` 另改了 §4.2 一行,否则与 D2 例外自相矛盾;§10.0 除 S_COMMIT 外还登记了 S_TOUCH / S_HEAL_ORPHAN / S_READ_MEMBERS。

**存储与规则(批 1 核心)**
- S_COMMIT 对 L(移出成员):索引 tid 等于本队**或索引缺失**时置 `"0"`;成功返回改为 `{1, newVer, tidAfter_i, epoch_i, ...}` 成对返回。`CommitResult.Indexes` 带 `(TeamId, Epoch)`,服务层只给 `TeamId` 与视图一致的人推送。否则会把别队的 epoch 配上 team_id=0 的空视图(违反 §C.4)。
- S_COMMIT 写新邀请前先 `ZREMRANGEBYSCORE -inf now` 清掉该被邀请人的过期反查项。
- S_TOUCH 的 ARGV 多了 `projPb`、`tid`:投影缺失时重写;成员索引只在仍指向本队时续期。
- TransferLeader 判定顺序:转给自己(4007)放在"目标已是队长"之前,否则 4007 永远走不到;另补 `target=0 → 4001`。
- FIFO 淘汰不会淘汰本次刚追加的那一条(同一毫秒并列时)。
- 规则层额外的防御:zone=0 → HomeZoneUnknown;Create 遇到已有记录 → Internal;LeaveTeam 在"索引指向本队但记录里没有我"时提交 `L=[caller]` 修复索引并回成功。
- 解散时同时清空申请;`RevokedInvitees` 只含未过期邀请的被邀请人。TeamEventType 注释里的"满员导致邀请失效"**未实现**(满员接受邀请回 4002)。
- 惰性转让在开战锁有效期间照常执行(§D.7 未排除)。

**服务层(批 1)**
- `MutateResult` 加 `Conflicts` 字段,服务层据此记 `team_commit_retry_total`。
- **快照推送不发给 RPC 调用者本人**(§D.5 多处写"全员(含新人)"、§E.1 写"全员 MATCH_STARTED")。调用者的回包就是同一次提交构建的视图;回包丢失时靠 GetMyTeam 自愈(J-26 口径)。建队仍不推。
- 规则拒绝或 Unchanged 的回包视图,直接复用 Mutate 最后一轮 S_READ(调用者 tid 为 0 或正好指向被读的队伍时);其余情况走 ReadFree。
- GetMyTeam 在两次读之间索引变了(NotBound / RecordMissing)回成功 + 当前视图,不回 4013。
- 测试缝:`beforeInvitePruneHook` 紧挨 PruneInvite 之前(§I.3 #23 写的是 S_INVITE_LIST 之后);另加 `asyncFn`(测试里同步执行)。
- ListMyInvites 读任一条邀请记录失败 → 整个 RPC 回 Internal;RespondInvite 的 team_id=0 直接回 4013 不读 Redis。
- notify_online 推送前先按展示缓存筛掉离线成员;展示用的 MGET 失败只把对应字段置缺省值。
- `errors_test.go` 多一条 `TestInternalIsTheOnlyFault`。

**整队开战(批 2)**
- **编排位置改到 team 包**:§A.2 / §E.1 原定 `logic/team_battle.go` 编排第 1–9 步和 EndMatch(`logic → team`)。实际 logic 不能 import team(team 依赖 proto/team 生成物,import 会让 logic 在 regen 前连带编不过),所以编排在 `team/service.go StartTeamMatch` + `store.go CommitMatchLock/EndMatch` + `rules.go LockMatch/ReleaseMatchLock`;`logic.TeamBattleStarter` 只实现 5 个方法的票据域端口 `team.BattleStarter`(签名只用内建类型)。依赖方向:`team → BattleStarter 接口 ← logic`,`match_service.go` 注入时编译期保证接口一致。
- 清单外新增 `team/team_battle_test.go`(需要 team 包内未导出的测试缝)。`team.Capacity == kMaxBattleTeamSize` 改为两边测试各自钉住字面量 5。
- 预检的会话 / 战斗锁 / 位置在 team 里经 playercontract 读,只有票据自愈经端口调 `logic.healOrphanTicket`;读会话 / 读位置出错回 Internal(设计未写)。
- 建票失败时 EndMatch **异步**执行(设计写的是先 EndMatch 再回包;EndMatch 最长 110s(2026-09-29 更正,原 90s;2026-10-12 起最长为锁时长 + 3.2s,5 人默认 104.2s,见 W.4),同步会击穿 3500ms 预算)。回包视图可能仍是 STARTING,随后到达的 MATCH_FAILED 版本更高。
- EndMatch 未提交时的兜底推送对象 = S_READ_MEMBERS 读到的 `tid==本队` 的成员(不是字面 lockRoster),保证 epoch 同源。
- EndMatch 每轮一个 2s 独立 ctx;Redis 故障与版本冲突一样退避重试,直到 110s(2026-09-29 更正,原 90s;2026-10-12 起直到锁时长 + 3.2s,见 W.4)。
- `RepairRemoveMember` 移除成员时同步从 `match_lock_roster` 去掉他,保持锁期间 roster == members。
- `TicketBlocked` / `healOrphanTicket` 沿用 JoinQueue 的无 ctx Redis 调用,只在入口查 ctx(偏离 §A.3 第 7 条"一律 Ctx 版本");建票与回滚用 `EvalCtx`。
- 只有整队票写 `team_id` 字段;单人票字段集不变。`TeamSizeFor` 复用 `matcher.requiredPlayers`。
- **MATCH_ENDED 的语义**是"gather 开局成功、开战锁释放",在 CreateBattle 成功后立即推送,不是战斗结算完毕。

**match 基建与装配(批 1)**
- `logic.pushToPlayer` 的 5s 预算现在同时覆盖读会话、序列化和 Kafka 写(原来只覆盖 Kafka 写);其余转调传 `context.Background()`,与 go-zero 无 ctx 版本等价。
- `playercontract` 多导出 `ParseSession`(presence 用 MGET 批量解析,避免抄第二份)。
- `svc.NewDataServiceClient` 遇到 `NonBlock=false` 强制改成 true 并记 Error;抽成导出函数便于单测。
- `k8s_deploy.ps1` 用已有的 `Get-AuthoritativeYamlBlock` 整块搬运 `PveTeamSizeByConfigId`(`Get-AuthoritativeScalar` 只能读标量)。
- `config.Team` 故意不标 optional(整段缺席时 go-zero 才会递归填 default)。
- 指标用 Subsystem `team`,实际名字就是 `team_rpc_total` 等。
- `discovery.EndpointOf` 改为委托新增的 `EntryOf`,错误文案逐字保留。
- `match_service.go`:
  - 用的是 **HEAD 里已跟踪的 `shared/noderegistry`**(`8487d5e1f` 已含 `go/shared/noderegistry/registry.go`,不是从主工作区抄的未跟踪文件);TeamNodeService 用 `RegisterAfterListening` + `ReallocateNewID`,MatchNodeService 仍用 `internal/noderegistry.Register`,两者都用 `advertisedHost`(POD_IP 优先)。
  - 拦截器链顺序**不变**(sessionInterceptor → grpcstats),作用于同一 server 上的两个 service;没有加 serverbase 拦截器,team 在 `server.go` 自己记 `team_rpc_total`。
  - 退出顺序:`regs.Close()`(两份注册)→ 等 gRPC 排空(≤5s)→ 停后台循环 → `svcCtx.Stop()` → `s.Stop()`。`logx.Close` 放最后,前面的错误日志不丢;chat 是先 `s.Stop()` 再 `svcCtx.Stop()`。
  - 注册失败:`registerNodes` 已 Close 成功的那一份 → `svcCtx.Stop()` → `s.Stop()` → `os.Exit(1)`(设计只写了 Close → Stop → logx.Close;多出的 `svcCtx.Stop()` 用来释放 snowflake worker 租约、刷 Kafka)。
  - snowflake 失租:Fence → `regs.Close()` → `svcCtx.Stop()` → `logx.Close()` → `os.Exit(1)`。失租监听仍在注册完成之后才启动(与改造前同序);注册期间若失租,监听一启动就会立即触发。
  - 新增 `match_service_test.go`(清单外):钉住 TeamNodeService 的 NodeInfo protojson 字段,以及 advertisedHost 的三个分支。

**scene(批 3)**
- `team_event_handler.{h,cpp}` 是按 `event_handler.{h,cpp}.tmpl` 逐行预置的"生成物":批 0 已登记进工程,文件不存在的话 scene 工程编不过。业务代码只写在两个守护段里。
- 多拆出 `player_team_aoi.cpp`,纯函数在头文件内联:`aoi_test.vcxproj` 链接 scene.lib 但不链接 battle.lib,同一个 .obj 会连带拉进 `PlayerBattleSystem` 报 LNK2019。
- `RefreshTeammateAoi` 签名改为 `(player)`。
- `ClearBattleFreeze`、重复结算分支、`ApplyPendingSettlement` 三处改成**先发条件删锁、再摘组件**:摘组件会同步触发跟随链,跟随链读 `battle:lock` fail-closed,删锁命令先进 hiredis 管道,才不依赖回调跳数。
- 投影缺失 + `EXISTS team:rec = 0` 时,只有组件 tid 仍等于本次查询的 tid 才清除;MGET 回调里再核一次 IsInBattle 与活会话。
- `team_follow_skipped` 等指标当时只打结构化日志。原文「scene 没有 Prometheus 端点」不成立:C++ 节点设了 `MMORPG_METRICS_PORT` 就有 /metrics 出口。2026-11-27 起同一组 `metric=team_follow_*` 事件按 [infra-reconnect-overview.md](infra-reconnect-overview.md) §1.8「业务计数同样导出」接进这个出口:`scene_team_follow_events_total{event,reason}` 与 `scene_team_follow_attached_total{placement}`,日志一行不动。取值、拆族理由与单测见 [team-follow-server-trail.md](team-follow-server-trail.md) §10。
- `player_battle.cpp` 行号以 `8487d5e1f` 为准,共改 5 处摘组件点,HEAD 里已没有直接 `remove<InBattleComp>` 的地方。

**robot 与合服(批 4)**
- 不复用 `gameobject.Player` 的 WaitBattleStart/WaitBattleEnd,也不开战斗直连:那两组信号是 `sync.Once` 一次性广播,同一会话多场战斗会读到旧信号。战斗消息全程经 gate 中继。
  - **(2026-09-29 更正,已被 turn-based §22 D73 取代)** gate 两种路由模式都不再中继战斗(D66),直连是战斗唯一通路。team-smoke 仍不复用那几组一次性信号,但**每场都建战斗直连**:按 `battle_id` 在大厅推送里找 `NotifyBattleAssigned`(`robot/team_smoke_scenario.go:893-900`),用 `dialBattleDirect` 建直连(`:903`,不走依赖一次性信号的 `openBattleDirectConn`),`SetAutoBattle` 只在直连上发(`:917-921`),直连推送并入同一份 pushes 列表(文件头说明 `:33-37`)。未编译、未运行,待 Gemini 验证。
- S2 只断言成员集合与 join_seq,version 只记日志;S6 / X2 的换图目标从候选列表 `follow_scene_config_ids` 里挑;新增 `cross_zone` 开关;S7/S8/X2 对"上一场结算未落地"的过渡态有界重试(20s)。
- J-6 原文"会影响 battle_smoke 的陌生人凑单人数"**不成立**:battle_smoke 用 PVE_SOLO,cross_zone 用 1V1,全仓 robot 没有 PVE_TEAM 调用方;`rating_match_test.go:222` 自己注入 `{"1": 3}`。`"1"` 已按拍板改为 5。
- merge_zone 没有 miniredis 依赖,P7 只能放在 `merge_integration` build tag 的集成测试里,默认 `go test` 不覆盖。

**收尾阶段交叉核对的修正**
- **robot S7 / X2 等发起人收 MATCH_STARTED 会必然超时**:服务端不给 RPC 调用者推快照(见上"服务层"),而 `teamSmokeTeamBattle` 原来对全体 fighters(含队长)等 `MATCH_STARTED`。已改为队长以回包 `match_state=STARTING` 为准、只等其他队员的推送(`robot/team_smoke_scenario.go`、`robot/etc/team_smoke.yaml` 文件头同步)。MATCH_ENDED / MATCH_FAILED 仍推给全员(含队长)。
- `team/keys.go` 头注释登记两处镜像(C++ `player_team.cpp` 的 `kTeam*KeyFmt`、`tools/merge_zone/preflight.go` 的 P7 key 函数)。

**2026-09-16 评审修复(team-system-review,正文已同步修订)**
- **S_READ 缺失索引的 epoch 口径**:索引缺失时回报 Redis `nowMs`(原 `"0"`),只读不写;S_COMMIT `setIdx` 与 S_HEAL_ORPHAN 在 epoch 缺失时起种改为 `nowms + 1`(原 `nowms`);S_READ_MEMBERS 保持 `"0"`。`Snapshot.PlayerEpoch` 注释同步。见 §C.4、§C.5、§F.2。
- **`RepairRemoveMembers` 级联修复**:`rules.go` 新增一次移出多人的修复决策(`RepairRemoveMember` 改为单元素包装;`Left` 相对原记录;锁内名单同步去掉这些人;`Actor` = 第一个实际移出者);`store.go` 新增 `repairIndexMismatch` 供 Mutate 与 `commitPinned` 共用，修复提交自身 `{-2,j}` 时并入 `fix.Kept[j-1]`、同一 expectedVer 重来，下标越界或 Capacity 轮不收敛返回 error。删掉 Mutate 里"下一轮会再触发修复"的分支。见 §C.5 Mutate 第 3 步、§C.6。
- **StartTeamMatch 开战锁未知结果补偿**:提交报错 → `releaseLockInBackground`(后台 `EndMatch(false)`,只有清锁提交成功才推送);返回 Retry → `settleUnconfirmedLock` 用请求 ctx 执行一轮新增的 `Store.ReleaseMatchLockOnce`,确认不了转后台。`endMatchRound` 的 ctx 改由调用方传入,`EndMatch` 每轮自建 2s ctx(行为等价)。新测试缝 `beforeCommitEvalHook`(`store.go`,生产恒为 nil),用来确定性制造"脚本已执行但回复丢失"与"同一条 EVAL 执行两次"。见 §E.1 第 6 步、§E.3。
- **MATCH_FAILED 带原因 tip**:`CommitResult.PushTip`(只随推送下发，存储层不填不读);`finishMatch` / `pushMatchView` 增加 tip 参数。建票失败传 `TeamMemberNotReady(failed)`,gather 结果传 nil。见 §E.1 第 7、8 步。
- **推送指标口径**:`playercontract.PushToPlayer` 不再记 `match_kafka_push_total`(包不再 import metrics);`logic.pushToPlayer` 包装恢复记 ok / error(不在线也算 error,与抽包前一致);team 只记 `team_push_total`(离线记 offline)。`metrics.KafkaPushValue` 只供单测读回。
- **生成器门禁与注释**:`proto_gen.yaml` team 块注释加"客户端门禁";`team.proto` 头注释改正为"gate 协议号由 `domain_meta.team.rpc.type` 决定,`cc_generic_services=false` 决定注册形状与路由表"。见 §B.1、§B.5、§I.6、R.4。
- 新增测试见 §I.3 #31–#36;新文件 `go/match/internal/logic/push_test.go`(未跟踪，合并时要 `git add`)。

**正文勘误(以此为准)**
- §I.5 S6 "robot 用哪个换图消息待核实"已定论:`SceneSceneClientPlayer.EnterScene(EnterSceneC2SRequest.scene_info.scene_config_id)`,链路 scene `player_scene_handler.cpp` → SceneManager.EnterScene → gate `gate_scene_route::ApplyRoute`(`cd918f4f8`)→ EnterSceneS2C,与 `login_test_scenarios.go testSceneSwitch` 相同。
- "仍待核实"清单里的"`Get-AuthoritativeScalar` 能否整段读 yaml map"已了结:不能,改用 `Get-AuthoritativeYamlBlock`。
- §I.1 批 1 #28 的行号以 `8487d5e1f` 为准:读值段 `:1384-1402`,match 模板 `:1838-1883`。
- §I.1 批 3 文件清单加 `player_team_aoi.cpp`;§E.5 的测试文件清单加 `team/team_battle_test.go`。
- 仍待核实:`PlayerAllData` blob 体积(J-11);rpc 与 gate 的 vcxproj 路径(§I.6 第 3 步)。

### R.4 待 regen / 导表 / 合并时才能做的事项

> **2026-09-17 状态**:① ② ③ ⑧ **已完成**,④ **已完成(有一处偏离,见该节)**,⑤ **部分完成**(C++ 侧已确认,`go mod vendor` 未跑),⑥ ⑦ **未完成**。逐条实测数据见文末「生成记录(2026-09-17)」。下文各节保留原计划文字,只在标题后加状态标记。
>
> **2026-09-18 状态(收口轮)**:① ② ③ ④ ⑤ ⑥ ⑧ **已完成**,⑦ **仍未执行(一条都没跑)**。本轮补完的是 ⑤ 的 `go mod vendor` 与 ⑥ 的 D7 注记,逐条结果见各节的 2026-09-18 标记与文末「收口记录(2026-09-18)」。**本轮全程未编译、未测试。**

**① 前置(按顺序)——已完成**
1. 先满足 ⑧ 末尾的「客户端合并门禁」,再把本分支合到主工作区当前 HEAD 之上(热点见 ⑧),重跑一遍 `gofmt -l -e` 与本节 R.2 的名字核对。
2. 确认主工作区 `git status` 里没有他人未提交的生成源改动(`Tip.xlsx`、`MessageLimiter.xlsx`、`proto_gen.yaml`、`proto/message_id.txt`、`proto/event_id.txt`、`tools/proto_generator/**`)。2026-09-16 只读核对:前 5 项干净,trade 已提交;但 `tools/proto_generator/protogen/internal/code_parser.go` 有未提交修改(见 ⑧ 表后)。
3. 正向确认 `grep -n AcquireCreatePermitBlocking cpp/nodes/scene/handler/grpc/scene_node_service.cpp` 命中(J-28 ④)。

**② `data/tip/Tip.xlsx`(`//team_error` 组,base=4000)——已完成**(实际号段 4018..4030,见生成记录 §GR.1;18 个既有码的 B 列文案 2026-09-18 补完,见 §GR.9)
- 12 个复用码补 B 列文案(见 §D.4 "复用已有码"表);4000 / 4009 / 4010 / 4012 / 4015 / 4016 填"(保留)"。**2026-09-18 已补**:`tip_text.json` 的 4000..4030 共 31 条全部非空。
- 在第 114 行之后新增 13 行(A 列不带 `k` 前缀):

| A 列 | B 列文案 | fault |
|---|---|---|
| TeamNotLeader | 只有队长可以执行此操作 | |
| TeamHomeZoneUnknown | 角色区服信息异常，请重新登录 | |
| TeamCrossZoneDenied | 不能与其他区服的玩家组队 | |
| TeamInviteNotFound | 邀请已失效 | |
| TeamInviteLimit | 对方待处理的邀请过多，请稍后再试 | |
| TeamInMatch | 队伍正在进入战斗，请稍候 | |
| TeamMemberOffline | 有队员不在线 | |
| TeamMemberInBattle | 有队员正在战斗中 | |
| TeamMemberNotReady | 有队员暂时无法开战 | |
| TeamDungeonNotOpen | 该副本未开放组队 | |
| TeamSizeExceeded | 队伍人数超过该副本上限 | |
| TeamStateChanged | 队伍状态已变化，请重试 | |
| TeamInternal | 服务器繁忙，请稍后再试 | **1** |

- 导表后核对:`segments.go` team 段 Count=31;`faults.go` 含 TeamInternal;`team_error_tip.pb.go` 出现 13 个新枚举,名字与 R.2 #6 一致。

**③ proto 生成——已完成**(实际号段 201..215、event 48,见生成记录 §GR.2 / §GR.3)
- 配置副本:以合并后主工作区的 `proto_gen.yaml`(含 trade 及所有已有域)为底,`enable_unity_client: false`,放 scratch;生成前先记下 `git -C E:\work\mmorpg-client status --porcelain -- Assets/Scripts/Net/Generated` 的输出;再执行 `pwsh tools/scripts/dev_tools.ps1 -Command proto-gen-run -ConfigPath <副本>`。
- 核对:`git -C E:\work\mmorpg-client status --porcelain -- Assets/Scripts/Net/Generated` 与生成前记下的输出完全相同(客户端仓可能有他人未提交改动;导表写 `Table/Generated` 属预期，不纳入判定，口径同 §I.6 第 2 步);`proto/message_id.txt` 只有 `+` 行,`ClientPlayerTeam*` 恰好 15 条,旧行没有消失或改号;`event_id.txt` 新增 `PlayerTeamRefreshEvent`;`route_table.go` 15 条都是 `NodeType: base.ENodeType_TeamNodeService`、`ClientProtocol: true`;R.2 #7–#10 的文件都已生成,且文件名与工程登记一致(不一致就改登记)。

**④ `data/MessageLimiter.xlsx`**(拿到 15 个号之后)**——已完成,但有一处偏离:3 个 `Notify*` 号最终没进表**(理由见下方"实际落表"),共落 12 行
- 查询类每秒 5 次:`ClientPlayerTeamGetMyTeam`、`ClientPlayerTeamListMyInvites`。
- 写操作每秒 3 次:CreateTeam、ApplyJoinTeam、HandleApplication、InviteToTeam、RespondInvite、LeaveTeam、KickMember、TransferLeader、DisbandTeam、StartTeamMatch。
- `Notify*` 3 个是下行推送,客户端不应发送。建议也按每秒 3 次配,防止客户端误调刷量。
- 填完再跑一次 `dev.bat export`(**不是** `dev.bat gen`:`gen` 会带上默认配置的 proto 生成、改写客户端仓，见 §B.5;proto 生成器不读 MessageLimiter),并重启 gate。之后如需重跑 proto 生成，仍用 ③ 的副本。

**实际落表(2026-09-17)**:12 行,`generated/tables/messagelimiter.json` 由 34 行变 46 行。
- `(max_requests, time_window, tip_message)` = `(5, 1, 1000)`:205 `ListMyInvites`、207 `GetMyTeam`;
- `(3, 1, 1000)`:201 `InviteToTeam`、202 `KickMember`、204 `RespondInvite`、206 `ApplyJoinTeam`、208 `HandleApplication`、209 `DisbandTeam`、210 `LeaveTeam`、211 `StartTeamMatch`、212 `TransferLeader`、214 `CreateTeam`。
- **偏离**:203 / 213 / 215 三个 `Notify*` 号**没有**按本节"建议也按每秒 3 次配"落表。依据是全表现有 34 行与 `message_id.txt` 里 30 个 `Notify*` 号的交集为空(170、184 等一个都没配),即"下行推送不进限流表"是仓库既有惯例,单给 team 开口子会与其余域不一致。**后果**:客户端若误发这三个号,gate 走默认档(每 messageId 各自 3 次 / 1 秒),与建议值恰好相同,因此与设计意图无实质差异。若评审坚持显式落表,补 3 行再跑一次 `dev.bat export` 即可,不影响任何代码。

**⑤ 生成之后的代码侧——已完成(2026-09-18 补完 `go mod vendor`)**
- ✅ **已完成(2026-09-18)**:`cd robot && go mod vendor`(`GOPROXY=https://goproxy.cn,direct`、`GOTOOLCHAIN=local`、go1.26.5 工具链),退出码 0、零输出、无网络报错。`robot/go.mod` 与 `robot/go.sum` **未变**,改动严格限制在 `robot/vendor` 内:4 改 2 增,vendor 文件总数 1220 → 1222。
  - 新增 `vendor/proto/team/team.pb.go`、`vendor/proto/team/team_grpc.pb.go`;`vendor/modules.txt` 的 `# proto v0.0.0 => ../go/proto` 段净增 **1 行** `proto/team`(排在 `proto/scene` 与 `proto/trade` 之间),该文件本轮唯一改动就是这一行。
  - `vendor/shared/generated/pb/table/team_error_tip.pb.go` 已刷新:`kTeam` 符号出现次数 **76 → 128**,32 个枚举名与源文件完全一致;`TeamError_kTeamNotLeader = 4018`、`kTeamCrossZoneDenied = 4020`、**`kTeamInternal = 4030`** 均可见(本项原定的通过标准就是 `kTeamInternal=4030` 可见,此前停在 `kTeamPlayerNotFound = 4017`)。
  - 另有 2 个文件被顺带刷新,经 diff 确认都属组队特性自身:`vendor/proto/common/component/team_comp.pb.go`(新增 `TeamId.membership_epoch = 2`,§B.3 / §F.2)、`vendor/proto/match/match_service.pb.go`(只多一行 DV-4 注释)。**无第三方域被混入**。
  - 5 个 vendor 生成物与 `go/proto`、`go/shared` 下的同名源生成物**逐字节相同**(`diff -q` 无差异),AGENTS §3「生成物不手改」成立。
  - **原清单里"`vendor/shared/generated/tip/{segments.go,faults.go}` 也已更新"这一条前提有误,做不到也不该做**:robot 全仓(排除 vendor)只 import `shared/generated/pb/table` 与 `shared/generated/table`,**不** import `shared/generated/tip`;`go mod vendor` 按 import 图裁剪,因此 `vendor/shared/generated/tip/` 目录不存在也不会出现,`modules.txt` 的 shared 段同样只列那两个包。tip 的内容正确性由源仓保证:`go/shared/generated/tip/segments.go:33` 的 team 段是 `Lo:4000, Hi:4030, Count:31`,`faults.go:56` 有 `{Code: 4030, Group: "team_error", Name: "TeamInternal"}`。
  - ⚠ **仍未验证**:本轮**没有**跑 ⑦ 第 4 步的 `cd robot && go build ./...`。vendor 是否真的补齐,只有那条命令能判定,不能据本条声称 robot 编得过。
  - **原状(2026-09-17 记录,现已解决,保留作历史)**:`robot/vendor/proto/` 下只有 battle / chat / common / db / guild / login / match / scene / trade,**没有 team**;`vendor/modules.txt` 的 `# proto v0.0.0 => ../go/proto` 段里 `proto/team` 命中 0 次;`robot/vendor/shared/generated/pb/table/team_error_tip.pb.go` 仍停在 `TeamError_kTeamPlayerNotFound = 4017`。**这是 robot 整包编译的硬前置**:不跑 vendor,`team_smoke_scenario.go` 对 `proto/team` 与 `kTeam{HomeZoneUnknown,CrossZoneDenied,InMatch,MemberInBattle,MemberNotReady}` 的引用一律编不过。
- ✅ **已确认**:`message_body_handler.go` 已有 15 条 `ClientPlayerTeam*` 分发(由生成器写入);`cpp/nodes/scene/handler/event/event_handler.cpp:35` 有 `TeamEventHandler::Register()`、`:54` 有 `TeamEventHandler::UnRegister()`(生成器本次 +3 行);`team_event_handler.cpp` 守护段内的业务代码逐字节原样保留(运行前后整文件 MD5 相同)。

**⑥ 文档——已完成(2026-09-18)**
- `docs/design/xuanming-port-feasibility-20260902.md` 的 D7 修订注记(DV-1/3/4/5、验收条款),J-24。2026-09-17 复核:该文件里 `DV-1` / `DV-5` 均无命中,注记仍未写。
- **2026-09-18 已补**:该文件文首追加一行「2026-09-18 修订提示(D7 team ↔ match)」,文末追加 `## 12. D7(team ↔ match)落地修订注记(2026-09-18)`。§12 写清三件事:① **落点**——team 实际落在 `go/match/internal/team`(同进程、同镜像、协议独立,`ENodeType_TeamNodeService` + `RegisterAfterListening` 第二次注册,新增进程 / 端口 / 镜像 / manifest 数为 0);② **逐条修订**——按 DV-1..DV-7 对照 D7 原文(`:167` 验收条款、`:233`、`:250`、`:400`),把"独立 message_id 段"(DV-5)、"一条 Lua 覆盖 team + 票据 + 队列"(DV-1/DV-3)、"`JoinQueueRequest` 加 `team_id`"(DV-4)、"14 个 RPC"与"`aoi.cpp:27-28` 触发跟随"这几条逐条改正,并补上 D7 原文未覆盖的 DV-2 / DV-6 / DV-7;③ **状态**——显式写明"**已实现、已合并进 `main`(`66c546e70`)、未编译、未测试**",并列出仍欠的账(未编译未测试、发布顺序硬约束、客户端 UI 为零)。只追加,未改该文件其余任何段落。

**⑦ Gemini 验证顺序——仍未执行(2026-09-18 复核:5 步一条都没跑)**(命令细节见各批 handoff、§I.6 与文末「给 Gemini 的验证清单(2026-09-17 收口版)」)
1. regen 之前就能跑的:`cd go/match && go vet ./internal/playercontract/... ./internal/logic/... ./internal/svc/... ./internal/config/... ./internal/discovery/... ./internal/metrics/... && go test` 同一组包 `-count=1`(不依赖 team 生成物);`cd tools/merge_zone && go vet ./... && go test ./... -count=1`。
2. 导表 + 生成之后:`cd go/match && go vet ./... && go test ./... -count=1`(team 包、`match_service_test.go` 都在内;`TestConcurrentInvariantsFuzz` 可能要几十秒到两分钟,带 `-race` 要加 `-timeout`)。
3. C++ 串行 `/m:1`:proto → table → rpc → grpc_client → libs/services/scene → nodes/scene → gate → aoi_test → bag_test → cross_zone_test;`run_cpp_tests.ps1 -Filter aoi_test`。重点看 `party_member_ids` 标 deprecated 后是否在开了 TreatWarningAsError 的工程里触发 C4996,以及 bag_test 是否因 `player_battle.obj → player_team.obj` 报 LNK2019(缺 grpc_client.lib)。
4. `cd robot && go build ./...`;`cd tools/merge_zone && go test -tags merge_integration ./... -count=1`。
5. 端到端:本地起服后 etcd 应出现 `TeamNodeService.rpc/zone/<z>/node_type/10/node_id/<n>` 与 `MatchNodeService.rpc/...`;停掉 data_service 后 match 仍能启动、CreateTeam 回 TeamInternal;`robot.exe -c etc/team_smoke.yaml` 两种 AllowCrossZone 形态都输出 `TEAM_SMOKE_OK`;回归 battle_smoke、battle_smoke_cross_zone、guild_smoke。

**2026-09-18 补充(收口轮复核)**:
- 上面 5 步**一条都没跑**。截至本轮,组队从头到尾**没有任何编译、单测、冒烟或联机验证**。
- 第 3 / 第 4 步之前多一道**前置**:跨 zone 传送阶段 1(`1f2bdd01c`)给 `proto/scene_manager/storage.proto` 加的 `PlayerLocation.owner_epoch` 与 `EnterSceneResponse.player_id` **尚未 regen**(`go/proto/scene_manager/storage.pb.go` 无 `OwnerEpoch`、`cpp/generated/proto/scene_manager/storage.pb.h` 里 `owner_epoch` 零命中),`go/scene_manager` 与 C++ scene 在 regen 之前都编不过。**必须先 regen 再跑本清单**,否则会把跨 zone 的编译失败误记成组队引入。
- 第 3 步的 Linux 侧对应命令(`build_linux.sh`)同样必要:2026-09-18 给 `cpp/libs/services/scene/CMakeLists.txt` 补了 `battle/system/player_battle.cpp`(Windows 侧 `scene.vcxproj:116` 一直有,CMake 缺 → Linux 下 scene 静态库缺 `PlayerBattleSystem::IsInBattle`,而 `player_team.cpp:337/:375` 要用它),这条补丁**只做了静态核对,未编译验证**。
- 第 5 步的两种 `AllowCrossZone` 形态、battle / guild 回归,都还没人跑。

**⑧ 合并回主工作区的冲突热点——已完成**(下表是 2026-09-16 对 `4069f33b0` 的核对,保留作历史。2026-09-17 已把本分支迁到 `-team3` / `feature/team-system-v3`,基于主工作区当时的 HEAD `2a2b793f8`,迁移时实际冲突只有 2 处:`PROGRESS.md`、`go/match/match_service.go` 的 `showVersion` 与组队注册常量并存,均已手工解决。下表其余行的处理方式在 v2→v3 迁移中已逐条落实)

| 文件 | 主工作区那边的改动 | 本分支的改动 | 处理 |
|---|---|---|---|
| `tools/scripts/k8s_deploy.ps1` | 已提交 +367 行,另有**未提交**修改 | match 读值段换成 `$matchPveTeamSizeBlock` 等 4 个变量;match 模板整块渲染并加 Team / DataServiceRpc 段 | 等对方提交后手工合;合完 grep 确认没有 `$matchPveTeamSizeConfig1` 残留,重跑 AST 解析和 `tools/scripts/tests/k8s_deploy_contract.tests.ps1` |
| `robot/main.go` | 同一位置插入了 `trade-smoke` 分派 | 同一位置插入 `team-smoke` 分派 | 两段都保留 |
| `robot/config/config.go` | 加了 `TradeSmokeConfig`、mode 白名单加 `trade-smoke` | 加 `TeamSmokeConfig`、白名单加 `team-smoke` | 两边都保留,白名单与报错文案合成一行 |
| `cpp/libs/services/scene/battle/system/player_battle.cpp` | 删了 `#include "player/system/attribute_unit_migration.h"` 和两处法力单位换算 | 在那行 include 之后加 `#include "player/system/player_team.h"`;另有 5 处摘组件点 | include 冲突:保留 player_team.h、去掉 attribute_unit_migration.h;其余不同段 |
| `cpp/libs/services/scene/scene.vcxproj{,.filters}` | 删了 `attribute_unit_migration.h` 的 ClInclude | 加 player_team.h / .cpp / _aoi.cpp | 不同行,一般可自动合 |
| `cpp/generated/proto/{proto.vcxproj,.filters,CMakeLists.txt}`、`cpp/generated/grpc_client/{grpc_client.vcxproj,CMakeLists.txt}` | trade 生成物登记 | team 生成物登记 | 相邻行,手工保留两边 |
| `tools/proto_generator/protogen/etc/proto_gen.yaml` | 加了 trade 块(`guild` 与 `friend` 之间,主工作区 `:424`) | team 块在文件末尾(`match` 块之后) | 不同段 |
| `tools/merge_zone/integration_test.go` | +366 行 | P7 两个用例 | 视 diff 手工合 |
| `PROGRESS.md` | +275 行 | 末尾追加一条 | 两边都保留(只追加) |
| `docs/design/team-system.md` | 主工作区 HEAD 已入库,内容与本分支改动前逐字节相同 | 文首状态行 + 本节 | 直接用本分支版本 |
| `cpp/tests/team_test/*` | — | 删除 | 合并时用 `git rm` 登记 |

其余本分支改过的文件,主工作区自 `8487d5e1f` 以来都没有改动:`go/match/**` 只有生成物 `generated/pb/game/message_id.go`(trade +5)变了;`go/shared/noderegistry` 没变;`cpp/libs/services/scene/player/system/` 下变的是 `attribute_unit_migration.h`(删除)、`player_attribute.cpp`、`player_database_loader.cpp`,都不是本分支的文件;`cpp/nodes/scene/handler/` 下变的只有 `grpc/scene_node_service.{cpp,h}`(Agones 许可恢复,另有未提交修改)。

另注意:主工作区有**未提交**的生成器源码修改(`tools/proto_generator/protogen/internal/code_parser.go`、`code_parser_test.go`)。regen 前要确认它已提交,或者确认它不影响本次生成,否则生成结果里可能混入他人半成品的行为变化。

**客户端合并门禁**:team 块在默认 `proto_gen.yaml` 里(必须在，见 §B.5 / DV-5)。本分支合入主工作区后，任何会话用默认配置跑 `dev.bat proto` 或 `dev.bat gen`,都会往 `mmorpg-client/Assets/Scripts/Net/Generated/Handlers` 写 15 个 `ClientPlayerTeam*Handler.cs` 并重写 `HandlerRegistry.cs`。客户端没有 `Teampb.*` 类型时会 CS0246 编不过。二选一:
- 合入前先让客户端侧落地 §H.1:`tools/gen_proto.ps1` 的 `$files` 加上 `proto/team/team.proto` 与 `generated/code/proto/tip/team_error_tip.proto`,并生成对应 C#;
- 做不到就在合并说明和 PROGRESS.md 条目里显式写明：客户端收录 team.proto 之前，任何人不得用默认配置跑 `dev.bat proto` / `dev.bat gen`,proto 生成一律用 `enable_unity_client: false` 的副本。`proto_gen.yaml` 的 team 块注释里已经写了同样的警告。

### R.5 未解决问题

1. **全部未编译**。R.2 的生成物名字靠读生成器模板和同类生成物推断,生成后可能要改引用方;C++ 没有任何语法检查工具可用。
2. **跨节点 / 登录时序的跟随正确性只能靠端到端验证**:队长换图时 `player:{<id>}:location` 是否已被 scene_manager 写成新场景,决定队员的 MGET 读到的是新 scene_id 还是旧的;`HasLiveSession` 新守卫是否会误伤正常在线队员。都要等 team_smoke S6 实测。
3. **StartTeamMatch 的预检不是全 ctx 化**:`TicketBlocked` 的票据读取与自愈用无 ctx 的 MatchRedis 调用,Redis 卡顿时可能超出 3500ms 预算。改它会触及 JoinQueue 共用路径,本次没动。预检逐成员串行,5 人约 20 次 Redis 往返,未压测。
4. **EndMatch 与进程退出**:match 退出(包括 snowflake 失租强退)时不等后台 EndMatch,开战锁只能靠自然过期(5 人 101s;2026-09-29 更正,原 83s);110s 截止(2026-09-29 更正,原 90s;2026-10-12 起为锁时长 + 3.2s 截止,见 W.4)或持续故障时同样如此。这期间队伍显示 STARTING、回 TeamInMatch。
5. **会话批量读失败时的错误码有误导性**:SessionLoader 整批失败时全员是 SessionUnknown,TransferLeader 回 TeamMemberOffline,实际是 Redis 故障。修正要在规则层区分 Unknown(核心层范围)。
6. **展示信息的 SharedRedis 负载**:每次提交会批量 MGET 三组 key(会话、战斗锁、PlayerAllData blob);blob 体积(J-11)与 K8s 上是否同实例都未核实,不同实例时 level/class 恒为 0(不影响正确性)。GetMyTeam 每次都跑一轮 Refresh Mutate。
7. **本地多 zone 的 data_service 配对**:`go_services.ps1` 把 `DataServiceRpc.Etcd.Key` 派生为 `dataservice.rpc.z<N>`,某个 zone 只起 match 不起 data_service 时,路由到该实例的组队请求一律 TeamInternal。
8. **robot 冒烟的时序假设**:S8 依赖 BattleStart 到达时 `battle:lock` 已写入、B 的单人对局在 A 请求到达前没有超时自动结束;X2 的"C 不跟随"是 8s 负向窗口。
9. **J-6 与表不一致仍在**:yaml `"1": 5` 与 `dungeon.json` 对齐了,其余 config id 仍无配置(K8s 同步搬运),Go 查表另立项(P2-05)。
10. `party_member_ids` 标 deprecated 后,客户端 C# 生成代码重新生成时会带 `[Obsolete]`;Go 侧 `joinqueuelogic.go:58` 仍读它,staticcheck 会报 SA1019(go vet 不报)。

---

## 评审记录(2026-09-16,team-system-review)

> 对象:worktree `E:\work\xuanming-server-mmo-team2`(分支 `feature/team-system-v2`,基于 `4069f33b0`)的暂存改动(79 个手写文件)。流程是多维度查找 → 逐条对照代码独立核实(确认 / 驳回)→ 按区修复 → 跨区遗留收口与编译器式终检。全程只读 / 只写本 worktree;没有执行 go build / test / vet、msbuild、cmake、proto 生成或导表(AGENTS §10.1)。**修复同样未编译、未测试，待 Gemini 验证。**

### 查找维度与核实结果

进入核实的候选发现共 13 条：**确认 8 条，驳回 5 条**。

| 维度 | 条数 | 确认 | 驳回 |
|---|---|---|---|
| Go 组队存储 / Lua / 规则 / 服务(`go/match/internal/team`) | 7 | 5 | 2 |
| match 其余(`logic` / `playercontract` / `metrics`) | 1 | 1 | 0 |
| proto / 生成器配置 / 设计文档 | 2 | 2 | 0 |
| C++ scene 跟随链 | 1 | 0 | 1 |
| 工程登记与仓库卫生(`.gitignore`、`cpp/generated/proto/CMakeLists.txt`) | 2 | 0 | 2 |

### 确认发现与处置(全部已修，无跳过)

| # | 发现 | 触发与后果 | 处置 |
|---|---|---|---|
| 1 | 索引 key 缺失时 S_READ 回 epoch `"0"`,空视图被客户端按 §H.3 丢弃 | 整队 24h 空闲过期后，GetMyTeam、LeaveTeam、DisbandTeam 等回包的空视图 epoch=0,小于客户端手里的旧 epoch,界面永远卡在已不存在的队伍上 | **已修**(与 #3 合并):S_READ 先取 TIME,缺失时回 `nowMs`,只读不写。见 §C.4、R.3 |
| 2 | 同一队 ≥2 名成员索引错位时 `{-2}` 修复活锁 | Lua 只回报第一个错位下标，修复提交自身又 `{-2}`;Mutate 重读得到同一 ver、同一个第一错位者，直到回 `TeamStateChanged`。队伍所有写操作与开战、EndMatch 都卡死 | **已修**:`RepairRemoveMembers` + `store.repairIndexMismatch`,在同一 expectedVer 上级联移出，没有用链式单人修复(那样 `Left` 会漏人)。见 §C.5、§C.6 |
| 3 | 起种值等于同毫秒读路径回报值 | #1 的修法若起种仍为 `nowms`,同一毫秒"先读空视图、再建队"会得到 epoch 相等、team_id 不同的两份视图，触发 §H.3 冲突判定，客户端反复重拉 | **已修**:S_COMMIT `setIdx` 与 S_HEAL_ORPHAN 起种改为 `nowms + 1` |
| 4 | 开战锁提交结果未知时不补偿 | EVAL 已执行但回复超时 / 断连，或 go-redis 重发同一条 EVAL(第二次回 `{0}`):锁白挂到自然过期(5 人 101s;2026-09-29 更正,原 83s),期间全队名单操作回 `TeamInMatch`;重发情形下本次请求还会被自己的锁挡掉 | **已修**:报错 → 后台按 token `EndMatch(false)`;Retry → 同步 `ReleaseMatchLockOnce` 一轮，确认不了转后台。新测试缝 `beforeCommitEvalHook`。见 §E.1 第 6 步、§E.3 |
| 5 | 建票失败推给队员的 MATCH_FAILED 不带原因 tip | 队员只看到"开战失败"，不知道是谁、为什么;与 §E.1 第 7 步 `EndMatch(token,false,TeamMemberNotReady(pid))` 不一致 | **已修**:`CommitResult.PushTip`,建票失败带 `TeamMemberNotReady` + 出问题的成员，gather 结果不带 |
| 6 | 组队推送被计入 `match_kafka_push_total`,离线队友被记为 error | `playercontract.PushToPlayer` 内部记挑战链路指标，team 直接调用它：组队推送混进挑战链路指标，队员离线还被记为 error,挑战推送的 ok / error 比例失真 | **已修**:playercontract 不再记指标;`logic.pushToPlayer` 包装按抽包前口径记;team 只记 `team_push_total` |
| 7 | 默认配置跑 `dev.bat proto` / `dev.bat gen` 会往客户端仓写 `ClientPlayerTeam*` C# 桩，客户端 CS0246 | team 块已在默认 `proto_gen.yaml`,Unity 生成器没有按域开关，客户端 `gen_proto.ps1` 还没收录 team.proto | **已修(文档 / 注释门禁)**:`proto_gen.yaml` team 块注释、§B.5、§I.6、R.4 ①/③/④/⑧、PROGRESS.md 加"客户端合并门禁";只改表时改用 `dev.bat export`;客户端核对口径收窄到 `Assets/Scripts/Net/Generated`。team 块与 `enable_unity_client` 按 DV-5 保持不动 |
| 8 | `team.proto` 注释误写"TCP 还是 gRPC 只由 `cc_generic_services` 决定" | 误导后人以为改 `rpc.type` 无害、改 `cc_generic_services` 会变 TCP;实际 gate 协议号由 `domain_meta.team.rpc.type` 决定 | **已修**:`team.proto` 头注释、§B.1、§B.5、评审处理记录 I-3 行更正 |

### 驳回的发现(摘要)

- **被邀请人上限可被突破到 11**(`scripts.go` 刷新判定不看过期):驳回。所有写 `team:invite:<pid>` 的路径都先 `ZREMRANGEBYSCORE -inf now`,按归纳，任一时刻有效项 ≤ 10,发现假设的初始状态不可达。
- **KickMember / HandleApplication 目标 id 为 0 不回 4001**:驳回。§D.5 逐 RPC 契约没有这一步;player_id 不会为 0,不写不推，无错误行为。
- **备战作废路径补跟随被 `battle:lock` fail-closed 挡掉**:驳回。锁保留 60s 是为迟到确认重建冻结，此时跳过跟随正是 §F.2 要求;"下次进场再补"是设计既定兜底。
- **没有忽略 `go/team/generated/`**:驳回。`go/battle/generated` 已有入库先例，J-15 已接受;不属于任何 module,无错误行为。
- **trade `*.grpc.pb.*` 缺失、`grpc_cpp_plugin` 缺失只记 Warn**:驳回。trade 缺口是基点遗留，不是本分支引入;team 的漏生成由 R.4 ③ 的文件核对兜住。作为提醒保留在下方未决事项。

### 编译器式终检(2026-09-17)

- 范围：上述修复触及的 17 个代码文件(15 个 Go,含未跟踪的 `logic/push_test.go`;`team.proto`;`proto_gen.yaml`)及其直接调用方(`finishMatch`、`pushMatchView`、`EndMatch`、`endMatchRound`、`commitPinned`、`RepairRemoveMember(s)`、`logic.pushToPlayer`、`playercontract.PushToPlayer`、`team.pushFn`)。
- 逐项核对：import 与使用(`store.go` 新增 `base`、`logic/push.go` 新增 `metrics`、playercontract 去掉 `metrics` 后无残留引用、测试新增 `time` / `errors`);签名变更的全部调用点(含 `TestEndMatchStopsWithoutWriting`);`ruleCtx` 去掉 `op` 后 `removeMember` / `markOp` / `finish` 不读 `op`;测试辅助(`newSplitSvcCtx`、`corruptProto`、`newTestSvcCtx`、`playerSessionKey`、`counterVecValue`、`clientAccepts`、`setRedisMs`、`findApplication`、`battleHarness` 字段)都存在;测试包名一致，无 import 环(metrics 不 import playercontract);Lua 的 KEYS / ARGV 个数与 Go 解析长度未变(S_READ 仍 6 元素);既有用例在新增确认读之后期望不变:`TestStartTeamMatchConcurrentOnlyOneLocks`、`TestStartTeamMatchRestartsRoundWhenRosterChanges` 的 Retry 轮确认读到的是别人的 token 或无锁，只读即返回，不写、不推、不排后台任务;唯一设置 `afterMatchReadHook` 的 `TestEndMatchRetriesThroughConflicts` 加锁一次成功，不走确认读。
- 全部 38 个改动的 Go 文件 `gofmt -l -e` 无输出。
- 终检**没有发现新的编译级或语义问题**，本轮未再改代码，只补了文档。

### 仍未决事项

1. **全部未编译、未测试**(含本轮修复)。验证重点见 R.4 ⑦ 与下方。
2. **客户端合并门禁**(mmorpg-client 仓，本仓库不能改):由客户端侧按 §H.1 把 `proto/team/team.proto` 与 `generated/code/proto/tip/team_error_tip.proto` 加进 `tools/gen_proto.ps1` 的 `$files` 并生成 C#;做到之前任何人不得用默认 `proto_gen.yaml` 跑 `dev.bat proto` / `dev.bat gen`。
3. **主工作区已前进**:`main` 在 `2a2b793f8`(比基点 `4069f33b0` 多 4 个提交),与本分支重叠 `player_battle.cpp`、`go/match/match_service.go`、`tools/scripts/k8s_deploy.ps1`、`PROGRESS.md`。regen 前先合并。
4. **暂存状态**:评审修复在工作区未暂存;`go/match/internal/logic/push_test.go` 未跟踪。合并 / 提交时要一起 `git add`,否则会丢测试。
5. **开战锁补偿的残余窗口**:补偿前进程崩溃(锁靠 101s 过期;2026-09-29 更正,原 83s);迟到的 EVAL 恰好在补偿读之后才被 Redis 执行(连接已判坏但请求已在服务端缓冲)。都靠锁自然过期，不再加代码。
6. **EVAL 重发已落锁时的客户端观感**:会先收到一条 MATCH_FAILED(tip 为空)、随后 MATCH_STARTED 与 MATCH_ENDED。按 `(epoch, version)` 排序最终状态正确，但 UI 若对 MATCH_FAILED 弹失败提示会闪一下。交给客户端契约(§H)决定是否只在本地处于 STARTING 时提示。
7. **生成前置**:本机 `grpc_cpp_plugin` 不在 PATH 时 protogen 只记 Warn,不生成 `*.grpc.pb.*`(基点里 trade 已缺)。regen 前先确认插件可用，否则 proto 工程编不过时不要误判为组队问题。
8. R.5 的 1–10 仍然有效。

---

## 生成记录(2026-09-17,worktree feature/team-system-v3,仍未编译)

> **范围**:R.4 的 ①②③④⑧ 与 ⑤ 的 C++ 半边。全程只写 `E:\work\xuanming-server-mmo-team3`,没有执行 `go build` / `go test` / `go vet` / `msbuild` / `cmake` / `dev.bat proto` / `dev.bat gen`(AGENTS §10.1),因此**下面所有结论都是静态核对与生成器自身的退出码,不等于编译通过**。

### GR.1 Tip 错误码:13 个新码的实际数值

`data/tip/Tip.xlsx` 的 `//team_error` 组(`base=4000 width=1000`)在 `kTeamPlayerNotFound = 4017` 之后**连续追加 13 行**,号段 **4018..4030**,全部落在 4000..4999 段内:

| 枚举名(生成物里带 `k` 前缀) | 码 | fault |
|---|---|---|
| `kTeamNotLeader` | 4018 | |
| `kTeamHomeZoneUnknown` | 4019 | |
| `kTeamCrossZoneDenied` | 4020 | |
| `kTeamInviteNotFound` | 4021 | |
| `kTeamInviteLimit` | 4022 | |
| `kTeamInMatch` | 4023 | |
| `kTeamMemberOffline` | 4024 | |
| `kTeamMemberInBattle` | 4025 | |
| `kTeamMemberNotReady` | 4026 | |
| `kTeamDungeonNotOpen` | 4027 | |
| `kTeamSizeExceeded` | 4028 | |
| `kTeamStateChanged` | 4029 | |
| `kTeamInternal` | 4030 | **1** |

- `go/shared/generated/tip/segments.go:33` = `{Domain: "team", Group: "team_error", Base: 4000, Width: 1000, Lo: 4000, Hi: 4030, Count: 31}`(改动前 `Hi: 4017, Count: 18`;18 + 13 = 31)。
- `go/shared/generated/tip/faults.go:56` = `{Code: 4030, Group: "team_error", Name: "TeamInternal"}`,该文件本次 diff 为 **+1 / −0**,team 组只有这一条故障码。
- `go/match/internal/team/errors.go` 里 25 个 `table.TeamError_k*` 引用,逐一在 `go/shared/generated/pb/table/team_error_tip.pb.go` 中按 `<名字> TeamError = <数>` 正则匹配,**缺失列表为空**。
- Tip.xlsx 只在 team 段末尾追加:组头行仍是 96,下一组头 `mission_error` 由 115 变 128,`max_row` 248 → 261(+13);把新表去掉第 115–127 行后与改动前逐行三列值完全相等。13 行 B 列文案全部非空,C 列只有 `TeamInternal` 填 1。

### GR.2 15 个消息号:常量名与数值

`proto/message_id.txt` 由 201 行变 216 行,**只有 `+` 行、没有 `-` 行**(`git diff --numstat` = `15  0`)。号与常量名的对应关系由生成器分配,顺序随机,代码与客户端只引用常量名:

| 号 | 常量名 | 类型 |
|---|---|---|
| 201 | `ClientPlayerTeamInviteToTeam` | 请求 |
| 202 | `ClientPlayerTeamKickMember` | 请求 |
| 203 | `ClientPlayerTeamNotifyTeamEvent` | **下行推送** |
| 204 | `ClientPlayerTeamRespondInvite` | 请求 |
| 205 | `ClientPlayerTeamListMyInvites` | 请求 |
| 206 | `ClientPlayerTeamApplyJoinTeam` | 请求 |
| 207 | `ClientPlayerTeamGetMyTeam` | 请求 |
| 208 | `ClientPlayerTeamHandleApplication` | 请求 |
| 209 | `ClientPlayerTeamDisbandTeam` | 请求 |
| 210 | `ClientPlayerTeamLeaveTeam` | 请求 |
| 211 | `ClientPlayerTeamStartTeamMatch` | 请求 |
| 212 | `ClientPlayerTeamTransferLeader` | 请求 |
| 213 | `ClientPlayerTeamNotifyTeamSnapshot` | **下行推送** |
| 214 | `ClientPlayerTeamCreateTeam` | 请求 |
| 215 | `ClientPlayerTeamNotifyTeamInvite` | **下行推送** |

合计 12 个请求 + 3 个 `Notify*`,与 §H 的客户端契约一致。除这 15 行外 `message_id.txt` 无任何新增,号与名两侧都无重复。

### GR.3 Event id

`proto/event_id.txt` 新增唯一一行 `48=PlayerTeamRefreshEvent`(`git diff --numstat` = `1  0`)。各服务 `generated/pb/game/event_id.go` 同步出现 `const PlayerTeamRefreshEventEventId = 48`(例:`go/match/generated/pb/game/event_id.go:51`)。

`PlayerTeamRefreshEvent` 在全局命名空间(`team_event.proto` 无 `package`),由生成的 `scene_kafka_command_router.cpp` 中 `DispatchSceneKafkaCommand` 白名单解包后直接调用 `TeamEventHandler`。

### GR.4 生成护栏核对(逐条 pass / fail)

§I.6 第 2 步与 R.4 ③ 列的护栏,加上本轮额外加的红线,逐条结果:

| # | 护栏 | 结果 | 证据 |
|---|---|---|---|
| 1 | **客户端仓 `mmorpg-client` 零改动**(硬红线) | **pass** | 导表与生成各跑一轮,前后 `git -C E:\work\mmorpg-client status --porcelain` 均为 **0 行 / 0 字节**;HEAD 仍 `5d2486e9d`;`Assets/Scripts/Net/Generated/HandlerRegistry.cs` 最后写入时间仍是 2026-09-15 12:05:32;生成器日志中 `mmorpg-client` 出现 **0 次**,`unityGen.UnityClientHandlerGenerator` 耗时 0s(`enable_unity_client: false` 生效)。导表侧另做了只读 md5 预检:`generated/code/csharp` + `generated/code/proto/csharp` 共 68 个文件与客户端仓对应文件「0 个缺失、0 个内容不同」,而 `core/file_utils.py:60` 的 `md5_copy_file` 只在内容不同时才 `shutil.copyfile`,故一次写入都没发生 |
| 2 | **主工作区 `E:\work\xuanming-server-mmo` 未被写入** | **pass** | 配置副本 `output_root=E:/work/xuanming-server-mmo-team3/`;日志中出现主工作区路径 30 次,全部是 protoc 的 `--proto_path=.../protobuf/src/`(只读 include);按运行时间窗扫主工作区 `third_party/grpc` 全树,被修改文件数 = **0**;主工作区不存在 `go\proto\team` 与 `cpp\generated\proto\team`,其 `proto\message_id.txt` 最后写入时间仍是 2026-09-15 12:05:32 |
| 3 | `message_id.txt` 只有 `+` 行,没有旧号消失或改号 | **pass** | `git diff --numstat` 与 `git diff HEAD --numstat` 均为 `15  0`;`git diff -U0` 过滤 `^-[^-]` 无输出 |
| 4 | 新增行里 `ClientPlayerTeam*` 恰好 15 条,无其他域新增 | **pass** | 15 个 `+` 行全部形如 `2xx=ClientPlayerTeam*`,明细见 §GR.2 |
| 5 | `event_id.txt` 新增 `PlayerTeamRefreshEvent` | **pass** | 见 §GR.3 |
| 6 | `route_table.go` 15 条都是 `TeamNodeService` + `ClientProtocol: true` | **pass** | `go/client_rpc_router/generated/pb/game/route_table.go:51-65` 共 15 行,每行都含 `NodeType: base.ENodeType_TeamNodeService` 与 `ClientProtocol: true`,`FullMethod` = `/teampb.ClientPlayerTeam/<Method>`;该文件 numstat = `15  0`,旧路由条目一条没动 |
| 7 | `kMaxRpcMethodCount == 最大号 + 1` | **pass** | `cpp/generated/rpc/service_metadata/rpc_event_registry.h:28` = `216`,`message_id.txt` 最大号 215 → 216 = 215 + 1;`rpc_event_registry.cpp:245` 的 `static_assert(kMaxRpcMethodCount == 216)` 同步更新。顺带 `kMaxEventCount` 48 → **49**,event 最大号 48 → 49 = 48 + 1 |
| 8 | **Agones 块正向断言**(J-28 ④) | **pass** | `grep -n AcquireCreatePermitBlocking cpp/nodes/scene/handler/grpc/scene_node_service.cpp` 命中 `:180`;且该文件运行前后 MD5 均为 `BF031B9560CD98E83E038533643912FA`,整文件未被生成器改写 |
| 9 | **守护段内业务代码原样保留** | **pass** | `cpp/nodes/scene/handler/event/team_event_handler.cpp` 运行前后 MD5 均为 `5830080B3A038735505D59C8CB2B2568`(逐字节相同);守护段内仍是 `#include "player/system/player_team.h"` 与 `PlayerTeamSystem::OnRefreshEvent(event);` 及中文注释。生成器只改了同目录的注册文件 `event_handler.cpp`(+3 行) |
| 10 | **配置副本含全部域**(DV-5:未解析的域不会丢号) | **pass** | PyYAML 解析:原配置与副本 `domain_meta` 均 **18 个域**且集合完全相同(battle, chat, client_rpc_router, common, contracts, data_service, db, etcd, friend, gate, guild, login, match, scene, scene_manager, slg, team, trade);team 与 trade 两块逐字段相等;raw 文本 diff 恰好 **3 减 3 加**(只改了 `grpc_dir` / `protobuf_dir` / `enable_unity_client`),其余 top-level 键结构全等 |
| 11 | 生成物齐全,gRPC 桩不缺 | **pass** | 见 §GR.5。`grpc_cpp_plugin` 本轮在 PATH 里,R.5 #7 的风险没有发生 |
| 12 | 生成器正常结束,无 error / fatal | **pass** | `EXITCODE=0`;616 行日志中 `"level":"error"` / `fatal` / `panic` 均 0 条;末尾有 `Total execution time elapsed:70.8335774` 与 `Generation complete` |
| 13 | 导表器正常结束 | **pass** | 日志末尾 `core.orchestrator: Deploy: 10 OK, 0 failed` 与 `===== Data Table Exporter: DONE =====`;按 §2.4 契约,任一编译 / 部署失败都会非 0 退出且不打印 DONE。27 条 WARNING 全是既有问题(GlobalVariable 5 列 owner 空、79 个 tip 码缺中文文案),与 team 无关 |
| 14 | 没有改动 / 删除其他域的既有号 | **pass** | `message_id.txt` / `event_id.txt` / `route_table.go` / 所有 `message_id.go` / `event_id.go` 的 numstat 删除列全为 0。有删除行的文件只有两类:① tip 导表产物(`team_error_tip.*`、`segments.go`、`tip_enum_ids.json` 等),② 本特性自己已暂存的源 proto 带出来的重生成——`match_service.pb.{cc,h}` 全部差异仅为 `party_member_ids` 加 `[deprecated = true]`(字段号 4 保留未复用),`team_comp.pb.*` 为新增 `membership_epoch`。基线 95 个 status 条目运行后 0 个消失 |
| 15 | 团队仓无任务范围外的改动、无临时文件残留 | **pass** | 配置副本与所有脚本都在 scratchpad,仓内无残留;`tools/generated/temp` 被 `tools/.gitignore:6` 忽略 |
| 16 | 手写 Go 文件 gofmt 干净 | **pass** | 见 §GR.8 |

**16 条全 pass,没有 fail 项。** 唯一的偏离是 R.4 ④ 记的 `Notify*` 三个号未落 MessageLimiter 表(那是设计建议,不是护栏)。

### GR.5 生成物清单

**新增(未跟踪,36 个文件)**

- Go:`go/proto/team/team.pb.go`(73 271 B)、`go/proto/team/team_grpc.pb.go`(29 232 B)、`go/proto/common/event/team_event.pb.go`;`go/team/generated/pb/game/{message_id.go, event_id.go}`。
- C++ proto:`cpp/generated/proto/team/team.pb.{cc,h}`(493 072 B / 401 533 B)、`cpp/generated/proto/team/team.grpc.pb.{cc,h}`(48 533 B / 163 889 B)、`cpp/generated/proto/common/event/team_event.pb.{cc,h}`。
- C++ gRPC client:`cpp/generated/grpc_client/team/team_grpc_client.{cpp,h}`(52 107 B / 19 069 B)。
- C++ service metadata:`cpp/generated/rpc/service_metadata/{team_service_metadata.h, common_event_team_event_event_id.h}`。
- 中间 proto:`generated/proto/{_unified,db,login}/proto/team/team.proto`,以及同三处的 `proto/common/event/team_event.proto`。
- robot:`robot/logic/handler/client_player_team_*.go` **恰好 15 个**。

**修改**

- 各服务 `generated/pb/game/message_id.go` 各含 15 个 `ClientPlayerTeam` 常量:`go/{battle, client_rpc_router, data_service, friend, guild, login, match, scene_manager}` 与 `robot`;对应 `event_id.go` 各加 `PlayerTeamRefreshEventEventId = 48`。
- `go/client_rpc_router/generated/pb/game/route_table.go`(+15)。
- `cpp/generated/rpc/service_metadata/rpc_event_registry.{h,cpp}`(两个上限常量 + `static_assert`)。
- `cpp/generated/grpc_client/grpc_init_client.cpp`(+18,team 客户端初始化)。
- `cpp/nodes/scene/handler/event/event_handler.cpp`(+3,注册 / 注销 `TeamEventHandler`)。
- `robot/logic/handler/message_body_handler.go`(+15 条分发)。
- tip 产物:`generated/code/proto/tip/team_error_tip.proto`、`generated/code/proto/{cpp,java,python}/...`、`cpp/generated/table/proto/tip/team_error_tip.pb.{cc,h}`、`go/shared/generated/pb/table/team_error_tip.pb.go`、`go/shared/generated/tip/{segments.go, faults.go}`、`java/config_node/.../TeamErrorTip.java`、`generated/tables/tip_text.json`、`tools/data_table_exporter/state/**`。
- 表产物:`generated/tables/{messagelimiter.json, messagelimiter.pb, manifest.json}`。

`cpp/generated/table/` 下的 `team_error_tip.pb.{cc,h}` 是**修改**而非新增,且早已登记进 `cpp/generated/table/CMakeLists.txt:119`、`table.vcxproj:141/:230`、`table.vcxproj.filters:141/:488`,无需补登记。

### GR.6 MessageLimiter 额度

`data/MessageLimiter.xlsx` 追加 **12 行**,`generated/tables/messagelimiter.json` 由 34 行变 46 行,`.pb` 用 `messagelimiter_table_pb2` 解码同为 46 行,两者一致。

| `(max_requests, time_window, tip_message)` | 消息号 |
|---|---|
| `(5, 1, 1000)` | 205 `ListMyInvites`、207 `GetMyTeam` |
| `(3, 1, 1000)` | 201 `InviteToTeam`、202 `KickMember`、204 `RespondInvite`、206 `ApplyJoinTeam`、208 `HandleApplication`、209 `DisbandTeam`、210 `LeaveTeam`、211 `StartTeamMatch`、212 `TransferLeader`、214 `CreateTeam` |

**3 个 `Notify*`(203 / 213 / 215)没有进表**,理由与后果见 R.4 ④ 的「实际落表」小节。只加数据行不动 schema,因此没有任何 cpp / go / java 表代码或 C# 产物被改。

### GR.7 本轮为对齐生成名改过的手写文件

共 **3 个**,全部是注释或工程登记,没有改任何逻辑:

1. `cpp/generated/grpc_client/grpc_client.vcxproj.filters` —— 补 2 条 team 登记(`<ClCompile Include="team\team_grpc_client.cpp" />`、`<ClInclude Include="team\team_grpc_client.h" />`)。`CMakeLists.txt` 与 `grpc_client.vcxproj` 里 team 本来就有,只差 filters。
2. `cpp/libs/services/scene/player/system/player_team.cpp:26-27` —— 把「以下生成产物当前尚未生成,批 0 proto 重生成后出现」的占位注释,改成描述实际结果的注释(`PlayerTeamRefreshEvent` 全局命名空间、`event_id=48`、分发路径)。
3. `go/match/internal/team/errors.go:40` —— 把「新增码(Tip.xlsx //team_error 组待加)」改成「本期新增码(已在 Tip.xlsx //team_error 组发号,4018..4030)」。

**没有出现「生成名与手写侧对不上」的情况**:R.2 列的全部前置符号名,生成物里逐字一致,因此不需要按 AGENTS §3 改手写侧引用。

`robot/team_smoke_scenario.go` 在本轮期间也被改了一行注释(账号段说明拆分 + 补 trade-smoke 段),但**不是本轮产出**——文件 mtime 比本轮唯一一次编辑晚 15 秒,是并行会话写的,按 AGENTS §10.2 未回滚、未触碰。

### GR.8 gofmt

本轮改过的 **82 个 Go 文件**跑 `gofmt -l -e`,报出 2 个:

- `go/shared/generated/tip/segments.go` —— `gofmt -d` 显示唯一差异是「文件末尾缺换行」;
- `robot/logic/handler/message_body_handler.go` —— `messageHandlers` map 对齐与 import 分组(要重排 `base "proto/common/base"` 并重新对齐约 100 行 map 条目)。

两个都是**生成产物**,且把 `HEAD` 版本导出后跑同样命令**同样被报出**,即改动前就如此,属生成器既有行为。按 AGENTS §3(生成物不手改)**未修**。**全部手写 Go 文件均通过 gofmt。**

若要根治,应改生成器模板(`tools/proto_generator/**` 与导表器的 tip 模板),属独立任务。同目录的 `robot/{data_stress.go, http_login.go, login.go, metrics/stats.go}` 也是基线 gofmt-dirty,本轮未改动它们。

### GR.9 补记(2026-09-18):18 个既有 team 码补文案

生成工作流把 R.4 ② 的「12 个复用码文案 + 6 个保留码」列为未完成(授权只覆盖追加 13 行),本轮补完:

- **改动**:`data/tip/Tip.xlsx` 的 `//team_error` 段第 97–114 行(4000..4017)B 列,原本全空,现全部填上。脚本只在「段内 + B 列为空」时写入,`skipped(已有文案)` 为空 ⇒ 没有覆盖任何已有文案;13 个新码(4018..4030)不在改动范围。
- **文案口径**:12 个被 `go/match/internal/team/errors.go` 引用的码给玩家可读文案(例:4001 玩家 ID 无效、4002 队伍人数已满、4005 不能把自己踢出队伍、4007 只有队长可以踢人、4013 你还没有队伍、4017 找不到该玩家);6 个全仓无引用点的填「(保留)」(4000 / 4009 / 4010 / 4012 / 4015 / 4016)。
- **导表**:用**临时配置副本** `tools/data_table_exporter/exporter_config.local.yaml`(把 `csharp.deploy` 改成 `[]`)跑 `py -3 tools/data_table_exporter/run.py`,退出码 0、`Deploy: 10 OK, 0 failed`;跑完即删该副本。**原因**:仓内默认 `exporter_config.yaml` 的 `csharp.deploy` 指向 `mmorpg-client/Assets/Scripts/Table/Generated`,直接用它跑会写客户端仓。
- **核对**:`generated/tables/tip_text.json` 的 4000..4030 共 31 条全部非空;`git -C E:\work\mmorpg-client status --porcelain` 为空(客户端仓 0 改动);worktree 改动计数仍是 167。
- **未变**:MessageLimiter 与 proto 生成本轮都没再跑(只改文案不影响号段)。

---

## 给 Gemini 的验证清单(2026-09-17 收口版)

> 取代 §I.6 里「在主工作区跑」的假设:本特性现在活在**隔离 worktree** 里,环境前置与原来不同。**全程未编译、未测试**,以下每一步都是首次执行。

### 第 0 步:环境与 worktree 前置(必读,不做后面全废)

1. **工作目录是 `E:\work\xuanming-server-mmo-team3`,不是主工作区 `E:\work\xuanming-server-mmo`。** 分支 `feature/team-system-v3`,基于 `2a2b793f8`。主工作区有 7 个并行会话在用且每小时自动提交,**不要在那里编译本特性**。
2. **本 worktree 的 `third_party/` 各子模块目录是空的**,C++ 编译前必须补齐:

   ```
   git -C E:\work\xuanming-server-mmo-team3 submodule update --init --recursive
   ```

   (或由 Gemini 自行决定如何补齐 third_party。注意**不能用 junction 指向主工作区**:子模块的 `.git` 文件写的是相对路径,junction 会让本 worktree 的 git 整体报错,已实测。)补齐之前 `cmake` / `msbuild` 必然找不到 grpc / protobuf 头。
3. 按记忆 `xuanming-build-toolchain` 执行 `buildenv.ps1`(`E:\work\tools` 从 09-07 起已清空,路径以记忆为准);docker infra 已启动。
4. **导表与 proto 生成本轮已做完,不要重跑**(重跑会再次分配号或触碰客户端仓)。如确需重跑,必须用 `enable_unity_client: false`、且 `grpc_dir` / `protobuf_dir` 指向主工作区绝对路径的配置副本(本 worktree 的 `third_party` 是空的)。

### 第 1 步:robot vendor(本轮没跑,Go 编译的硬前置)

```
cd E:\work\xuanming-server-mmo-team3\robot
go mod vendor
```

通过标准:`vendor/proto/team/` 出现;`vendor/modules.txt` 的 `# proto v0.0.0 => ../go/proto` 段里出现 `proto/team`;`vendor/shared/generated/pb/table/team_error_tip.pb.go` 里 `kTeamInternal = 4030` 可见(现在还停在 `kTeamPlayerNotFound = 4017`)。

不跑这一步,`robot/team_smoke_scenario.go` 对 `proto/team` 与 `kTeam{HomeZoneUnknown, CrossZoneDenied, InMatch, MemberInBattle, MemberNotReady}` 的引用**一定编不过**。

### 第 2 步:Go

```
# 2.1 先跑不依赖 team 生成物的包,快速暴露基础问题
cd E:\work\xuanming-server-mmo-team3\go\match
go vet ./internal/playercontract/... ./internal/logic/... ./internal/metrics/...
go test ./internal/playercontract/... ./internal/logic/... ./internal/metrics/... -count=1

# 2.2 全量(team 包、match_service_test.go 都在内)
go vet ./...
go test ./... -count=1

# 2.3 fuzz 用例带竞态检测单独跑(耗时,必须给 timeout)
go test ./internal/team/... -race -run TestConcurrentInvariantsFuzz -count=1 -timeout 10m

# 2.4 其余模块
cd E:\work\xuanming-server-mmo-team3\go\client_rpc_router && go test ./... -count=1
cd E:\work\xuanming-server-mmo-team3\tools\merge_zone && go vet ./... && go test ./... -count=1
cd E:\work\xuanming-server-mmo-team3\tools\merge_zone && go test -tags merge_integration ./... -count=1
cd E:\work\xuanming-server-mmo-team3\robot && go build ./...
```

预期风险点:`TestConcurrentInvariantsFuzz` 可能要几十秒到两分钟,带 `-race` 更久;`joinqueuelogic.go:58` 仍读已 deprecate 的 `party_member_ids`,`staticcheck` 会报 SA1019(`go vet` 不报,不是错误)。

### 第 3 步:C++(串行 `/m:1`,并发会报假的 C1041 / LNK1104)

按下列顺序执行 `msbuild <工程> /m:1 /p:Configuration=Release /p:Platform=x64`(rpc 与 gate 的工程路径请按 sln 核实):

1. `cpp/generated/proto/proto.vcxproj`
2. `cpp/generated/table/table.vcxproj`
3. rpc 工程
4. `cpp/generated/grpc_client/grpc_client.vcxproj`
5. `cpp/libs/services/scene/scene.vcxproj`
6. `cpp/nodes/scene/scene.vcxproj`
7. gate 工程
8. `cpp/tests/aoi_test/aoi_test.vcxproj`
9. bag_test 工程

然后:`pwsh tools/scripts/run_cpp_tests.ps1 -Filter aoi_test`。

重点观察:

- `party_member_ids` 标 deprecated 后,开了 `TreatWarningAsError` 的工程是否触发 **C4996**;
- bag_test 是否因 `player_battle.obj → player_team.obj` 报 **LNK2019**(缺 `grpc_client.lib`);
- **Linux / CMake 侧另有一个已知缺口**:`cpp/libs/services/scene/CMakeLists.txt` 的 `SOURCE_FILES` 里没有 `battle/system/player_battle.cpp`(而 `scene.vcxproj:115` 有),`player_team.cpp` 依赖 `PlayerBattleSystem::IsInBattle`,所以 CMake 侧 scene 静态库会缺符号。**Windows MSBuild 不受影响**,只在跑 `build_linux.sh` 时才会炸。

### 第 4 步:端到端

```
pwsh tools\scripts\start_game.ps1                       # 默认路由模式
cd robot && .\robot.exe -c etc\team_smoke.yaml          # 形态一:expect_cross_zone_allowed: false
```

- 双 zone:`pwsh tools\scripts\dev_tools.ps1 -Command dev-start-zones`(父 shell 先设 `GATE_CLIENT_RPC_ROUTER=1`)。
- **形态二**:把 match yaml 改成 `Team.AllowCrossZone: true`,**重启所有 match 实例**,以 `expect_cross_zone_allowed: true` 再跑一次。两种形态都要跑。
- 通过标准:两种形态都输出 `TEAM_SMOKE_OK`;etcd 里应出现 `TeamNodeService.rpc/zone/<z>/node_type/10/node_id/<n>` 与 `MatchNodeService.rpc/...`;停掉 data_service 后 match 仍能启动、CreateTeam 回 `TeamInternal`(4030)。
- **回归**:`etc\battle_smoke.yaml`、`etc\battle_smoke_cross_zone.yaml`、`etc\guild_smoke.yaml` 三个都要跑,确认组队没有破坏既有链路。

### 第 5 步:失败时保留哪些日志

- match 日志里含 `[team]`、`[gather]` 的行;
- scene 日志里含 `PlayerTeam`、`Follow` 的行;
- robot 的 `TEAM_SMOKE_FAIL` 行,以及它前后各 20 行上下文;
- `/metrics` 中 `team_*`、`match_*` 的快照;
- 路由服中含 `ClientPlayerTeam` 的日志;
- C++ 编译失败时:完整 msbuild 输出里**前 3 个** error(`C` 开头或 `LNK` 开头)及其所在文件行,不要只贴最后一条;
- Go 测试失败时:把 `-run` 缩小到失败用例后带 `-v` 重跑一次,附完整输出;
- 导表 / 生成若需重跑并失败:保留生成器日志末尾 50 行与 `EXITCODE`。

### 第 6 步:本清单不覆盖、需要另行决策的既有缺口

这些都**不是本特性引入的**,本轮按 AGENTS §10.2(不夹带任务外改动)未动,列出供决策:

1. `cpp/generated/rpc/rpc.vcxproj{,.filters}` 少登记 14 个 `service_metadata` 头,其中 2 个是本批新生成的(`common_event_team_event_event_id.h`、`team_service_metadata.h`),另 12 个是既有缺口。全是 `ClInclude`,**不参与编译**,只影响解决方案资源管理器显示。建议单独立项一次补齐 14 条,而不是只补 team 的 2 条。
2. `cpp/generated/proto/proto.vcxproj` 少登记 16 个非 team 文件、`.filters` 少登记 40 个。其中 **`trade\trade_table.grpc.pb.cc` 是唯一一个会影响编译的 `.cc` 缺口**,其余都是 `.h`。team 相关无任何缺口。
3. `cpp/generated/grpc_client/grpc_client.vcxproj.filters` 仍缺 battle / client_rpc_router / match 的 8 条(`vcxproj` 里都有)。只影响 IDE 显示。
4. **`cpp/tests/aoi_test/aoi_test.vcxproj` 的 ItemGroup 里只有 `aoi_system_test.cpp`**,同目录的 `interest_system_mock.cpp` 与 `mock_view.cpp`(2026-12-22 已删) **没有登记、不会被编译**(`git show HEAD` 版本同样如此,是既有状态)。但本批改动包含 `interest_system_mock.cpp`(§F.4 要求 mock 同步实现 `DowngradePriority`)。**结论:那份 mock 的改动目前是死代码**,aoi_test 实际链接的是 `scene.lib` 里的真实 `interest.cpp`。**不能简单加进 vcxproj** —— mock 与 `interest.obj` 会双重定义 `InterestSystem::*` 导致 LNK2005。需要测试负责人决定:保持现状(把 mock 当历史遗留),还是改造链接方式。
5. `cpp/generated/rpc/service_metadata/team_service_metadata.h` 的 15 个 `#define ClientPlayerTeam*Method ::ClientPlayerTeam_Stub::descriptor()->method(N)` 引用了 `::ClientPlayerTeam_Stub`,但 `team.proto` 有 `package teampb` 且 `option cc_generic_services = false`,`team.pb.h` 里根本没有这个符号(grep 零命中)。`chat_service_metadata.h` 与 `chat.proto` 是完全相同的组合,说明是**生成器既有行为**;因为是宏、目前无人展开,不会编译报错。将来 C++ 侧要用这些 Method 宏,必须先修生成器模板。
6. `robot/logic/handler/message_body_handler.go` 与 `go/shared/generated/tip/segments.go` 不满足 gofmt(见 §GR.8),是生成器既有行为,未手改。
7. `cpp/libs/services/scene/battle/system/player_battle.cpp:58-59` 仍有「以下生成产物当前尚未生成」的过期注释,但 `:60-67` 的 battle 生成物早已存在。属 battle / 属性加点会话的遗留,未动。
8. `go/match/internal/logic/team_battle.go:21`、`team_battle_test.go:40`、`go/match/internal/team/service.go:42` 的注释里还留着「regen 前编不过」的措辞。regen 已做完,现在读起来是过去式;但这些话在解释 team 与 logic 之间为什么走接口而不是直接 import 的**分层理由**(依然有效),改写有丢失设计依据的风险,未动。纯注释,零风险,评审要统一措辞可随时改。
9. **并行写入**:本轮期间 `go/match/internal/team/errors.go` 与 `robot/team_smoke_scenario.go` 的 git 状态从 `A ` 变成 `AM`,其中 `team_smoke_scenario.go` 的改动不是本工作流写的。若确认有第三方会话在写 `E:\work\xuanming-server-mmo-team3`,打补丁前要先确认,否则补丁会含非本任务改动。

---

## 合并后语义复核(2026-09-18,组队 × 跨 zone 传送阶段 1)

组队(`7af8342ad`)与跨 zone 传送阶段 1(`1f2bdd01c`)改了同一批"场景进出"文件,git 只保证文本合得上。
本节记录逐条语义核对结论。**本轮没有任何编译与测试**,结论全部来自读码。

### 核对结论

| # | 核对点 | 结论 |
|---|---|---|
| 1 | `player_lifecycle.cpp` 里 `PlayerTeamSystem::OnEnteredScene` 与归属/换手门的先后 | **顺序正确**。归属写在第 0.5 步(`:407-434`,`PlayerHomeZoneComp` / `PlayerOwnerEpochComp` 取 max),`OnEnteredScene` 在第 3.5 步(`:506`),跟随链拿到的永远是本次路由的 epoch。目标场景取不到时第 2 步 fail-closed 直接 return(`:490-496`),不会在"没进场景"的状态下触发跟随 |
| 2 | 跟随会不会把"刚交接出去"的玩家又拉回来 | **原实现有洞,已修**(见下)。`CheckFollowLeader` 只看 `IsInBattle` / `HasLiveSession` / `battle:lock`,而 `PlayerFrozenComp`(player_migrate 在途)与 `PlayerTravelHandoffComp`(传送交接已发起)都刻意保留实体与 gate 会话,三道守卫全都看不出来。*(2026-09-20 标注:本条写于阶段 3 之前;player_migrate 搬数据链随后已整条删除,`PlayerFrozenComp` 现在只由 `StartTravelHandoff` 与 `PlayerTravelHandoffComp` 成对挂上,不再有「player_migrate 在途」这种状态。守卫的修法不受影响)* |
| 3 | `player_scene.cpp` 删掉的旧第 5 步 | **无重复、无抵消**。`1f2bdd01c` 与其前的 WIP 提交都没碰 `player_scene.{h,cpp}`(`git log -- ` 该文件的上一条改动是 `cd918f4f8`,早于合并基)。`OnGetTeamInfo` / `OnGetLeaderLocation` 全仓零残留引用 |
| 4 | `player_battle.cpp` 的 `RemoveInBattleComp` 统一入口 | **已覆盖全部路径,无遗漏**。全仓 `remove<InBattleComp>` 只剩 `RemoveInBattleComp` 内部一处,5 个调用点(登录重建撤销 `:319`、`ClearBattleFreeze` `:392`、重复结算 `:1427`、离线挂起结算 `:1608`、备战到期 reaper `:1818`)全部走它;本轮 main 在同一函数里的改动(条件删锁、按 battle_id 条件摘)与组队改动是**叠加**关系,顺序刻意是"先发条件删锁、再摘组件",跟随链读 `battle:lock` 才不会读到删锁前的状态 |
| 5 | `PlayerTeamRefreshEvent` 与"等待落点"位置 | **fail-closed,正确**。跨 zone 放行后 `player:{id}:location` 会变成 `{zone=目标, node_id="", scene_id=0}`(`changesceneutil.go` `placePlayerLocation` 的唯一空 node 来源),`refreshScene` 走 `SceneNodes.EntryOf(zone, "")` 必然查不到节点,按 AGENTS §7 #2 不发信号,不会误投到 node 0 |
| 6 | DV-6 的前提 | **仍成立,但依据换了**,见 §决策表 DV-6 的 2026-09-18 补注 |
| 7 | 组队的 zone 规则 vs 访客 | **不冲突**。组队按 `home_zone`(`team/homezone.go`,2026-10-30 起读全局库 `player_route`),跟随按 `location.zone_id`;访客(人在目标 zone、home 仍是原 zone)队伍不散,但跟随会按 `reason=cross_zone` 跳过 —— 与 CZ-6"组队按 team D.3"、DV-6 一致 |
| 8 | `scene_manager_service.proto` 本轮新增字段 | **无号段冲突**。跨 zone 只加了 `EnterSceneResponse.player_id = 4`(该 message 原有 1-3),组队一个字段都没碰这个文件;组队的新号全在 `proto/team/team.proto`、`team_comp.proto`、`team_event.proto`、`message_id.txt`、`event_id.txt`。复核当时工作区里还有另一会话未提交的 `storage.proto` `PlayerLocation.pending_scene_conf_id = 6`,同样与组队无交集(C++ 侧 `player_team.cpp` 只读该 message 的 zone / node / scene 字段,加字段向后兼容) |

### 本轮所做的修改(手写代码,未编译)

1. `cpp/libs/services/scene/player/system/player_team.cpp` —— 新增匿名命名空间辅助 `IsOwnershipInFlight(player)`(`PlayerFrozenComp` 或 `PlayerTravelHandoffComp` 任一存在即真),在 `CheckFollowLeader` 的**入口**与 **MGET 回调内**各加一道守卫,跳过时记 `metric=team_follow_skipped reason=ownership_in_flight`。
   理由:交接发起后本节点状态已落盘且**不得再写**(`SavePlayerToRedis` 会直接跳过),此时再替他发一次 `EnterScene`,scene_manager 会按"同物理节点落点"处理 —— 不过换手门、不铸 epoch、直接改写 `location`(`enterscenelogic.go` 的 `samePhysicalNode` 分支),与在途交接互相覆盖;应答还会被 `scene_manager_response_handler.cpp` 当成传送应答喂给 `HandleTravelEnterSceneReply`。
   *(2026-09-28 补注,未编译、未测试:后半句的前提已被 EnterScene 应答关联号推翻(提交 4e409c5c3)—— 应答现在由 `PlayerLifecycleSystem::DispatchEnterSceneReply` 按 correlation_id 分发,跟随的应答不会再被当成传送应答。这道闸仍然必需,理由只剩前半句:要挡住的是这次同节点重落本身把在途交接覆盖掉(`player_team.cpp` `IsOwnershipInFlight` 上方注释已同步改写)。另注:跟随在交接发起**之前**已发出、其进场路由在交接发起**之后**才到的情形,这道闸挡不住,见下方「未修、需要决策的」第一条的 2026-09-28 补注残余 ②。)*
   这与仓库既有约定一致:`buff.cpp` / `skill.cpp` / `afk.cpp` / 属性同步都按 `PlayerFrozenComp` 拦写,组队是唯一漏掉的新业务路径。
   刻意**不**拦 `RefreshMembership`:`TeamId` 是纯运行时组件(不入 `PlayerAllData`),交接失败解冻后还要接着用;拦掉只会让解冻后的成员关系变陈旧。
2. `go/match/internal/team/service.go` —— `preflightMatch` 在 `loc == nil` 之后补一条:`loc.GetNodeId() == ""`(等待落点)按 `ErrMemberNotReady` 拒绝。
   理由:该状态下没有任何 scene 节点持有玩家,`gather.go` 的 `preparePlayer` 必然在 `EndpointOf(zone, "")` 上失败;早拒能省掉一轮"建开战锁 → 建票 → gather 失败 → 补偿删锁"。

> **2026-10-17 契约勘误**：`scene_manager_response_handler.cpp` 已删除；EnterScene 应答经完成闭包捕获的 playerId / requestTag 认领后交 `PlayerLifecycleSystem::DispatchEnterSceneReply`，不再由旧适配器按响应 player_id 寻找等待者。此处的发送侧冻结闸仍保留。

### 未修、需要决策的

- **EnterScene 应答没有相关性标识**:`scene_manager_response_handler.cpp` 只能靠 `resp.player_id()` 把应答对回玩家,于是同一玩家在传送在途期间收到的**任何**一条 EnterScene 应答(跟随、紧急疏散、镜像副本建好后的自动进场)都会被 `HandleTravelEnterSceneReply` 当成传送应答。方向是安全的(会走 `ResolveTravelOutcome` 核实 epoch,最坏是白撤回一次交接、玩家留在源节点),但会造成"传送莫名失败"。上面的守卫已消除组队这一侧的同期来源,残留窗口是"跟随请求先发、传送后起、应答后到"。彻底修需要在 `EnterSceneRequest/Response` 上加一个回显的 correlation id(proto 改动 + regen),属产品/接口决策,未动。
  *(2026-09-28 补注:**已由关联号解决,未编译、未测试**。`EnterSceneRequest.correlation_id = 10` / `EnterSceneResponse.correlation_id = 6`,scene_manager 只原样回显(不复用 `request_id`);scene 内所有 EnterScene 都经 `SendCorrelatedEnterScene` 带非 0 号发出,应答由 `PlayerLifecycleSystem::DispatchEnterSceneReply` 按号分发,号与等待者对不上的一律丢弃,不再进 `HandleTravelEnterSceneReply`。组队跟随改走 `RequestSceneChange(..., playerRequested = false)`,行为不变(被拒只记日志、不弹 tip、不进传送裁决)。上面"跟随请求先发、传送后起、应答后到"里**应答被当成传送应答**的这一半随之关闭。仍有两条残余:① 应答串号只剩旧版 scene_manager 不回显(号为 0)的滚动升级窗口,此时退回按 player_id 对号的旧行为(计入 `reply_uncorrelated`);② 同一场景还有一条**不带号**的证据路径 —— 进场路由:`player_lifecycle.cpp` `EnterScene` 第 3.2 步只要同 zone 交接在途、交接没指定场景实例(`sceneId == 0`)、路由带来的 owner_epoch 非 0 且与路由到达前相同,就以 `travel_outcome::Evidence::kSucceeded` 调 `ResolveTravelOutcome`,不看 correlation_id。所以同节点跟随或换图的路由(走 Kafka → gate,常晚于 gRPC 应答)若在同 zone 交接发起后才到,仍会撤掉标记、静默解冻,这次传送作废(不回档,玩家留在本节点;跨 zone 传送不走这一步)。根治要让进场路由(`RoutePlayerEvent` / `PlayerEnterGameNodeRequest`)带关联号,需改 Kafka / gate 契约,本轮不做。提交 9da27f9a4 + 4e409c5c3 + 935ec83b1,详见 `cross-zone-scene-travel.md` 的「EnterScene 应答关联号」一节(按标题引用,不写死节号;该节随设计文档更新落地,落地后再核对一次标题)。)*
- **生成物滞后**:`proto/scene_manager/storage.proto` 的 `PlayerLocation.owner_epoch`、`EnterSceneResponse.player_id` 都还没 regen(`go/proto/scene_manager/storage.pb.go` 无 `OwnerEpoch`,`cpp/generated/proto/scene_manager/storage.pb.h` 无 `owner_epoch`)。这是 `1f2bdd01c` 自己写明的"未 regen"状态,不是合并引入的;但 scene_manager 与 scene 在 regen 之前都编不过,组队的验证清单要排在 regen 之后。

> **2026-10-17 契约勘误**：补注中的残余①已由每次调用捕获关联号消除：旧版 SM 不回显也用捕获值精确认领，不再走生产的 player_id 退路，也不因此计 `reply_uncorrelated`。残余②涉及路由事件证据，不能据此勘误宣称已解决。

---

## 收口记录(2026-09-18,主工作区 `main`,未编译未测试)

> **对象**:主工作区 `E:\work\xuanming-server-mmo`,分支 `main`。**组队的合并点 `66c546e70` 已经是 `origin/main`**,组队代码(`proto/team`、`go/match/internal/team`、`internal/playercontract`、`cpp/.../player_team.cpp`、`robot/team_smoke_scenario.go`、本文档)早已在主干 —— 本轮不存在"合并到 main"这个动作,做的是把原本留给 Gemini 的、**不需要编译**的尾巴收掉。⚠ 收口期间有并行会话的"每小时自动保存"提交把**本地** `main` 推到了 `66c546e70` 之后(这些提交**尚未推送**,且把本轮 A / B 两项的文件连同别的会话的在制品一起卷了进去);本轮自己**没有**执行任何 `git commit` / `git push`。
> **本轮全程未编译、未测试。** 只执行了:`gofmt -l -e`、`go mod vendor`(依赖同步)、`protoc` 与客户端两个 PowerShell 生成脚本(代码生成)、`git` 只读命令、XML / YAML 解析校验。**没有**跑 `go build` / `go test` / `go vet` / `msbuild` / `cmake` / `dev.bat proto` / `dev.bat gen`,也**没有**提交或推送。
> **并发提醒**:收口期间主工作区与客户端仓都有其他会话在并发写入(帮会二期、跨 zone 传送阶段 2、导表器、Qdao 立绘)。本轮四项只动自己负责的文件,一律未回滚、未整理别人的改动;统一提交时**不要**用 `git add -A`,按路径精确暂存。

### A. robot vendor 同步(R.4 ⑤)

在 `robot/` 下用 go1.26.5 工具链跑 `go mod vendor`(`GOPROXY=https://goproxy.cn,direct`、`GOTOOLCHAIN=local`),退出码 0、零输出。改动严格限制在 `robot/vendor` 内:**4 改 2 增**,vendor 文件总数 1220 → 1222,`robot/go.mod` 与 `robot/go.sum` 未变。新增 `vendor/proto/team/{team.pb.go,team_grpc.pb.go}`;`vendor/modules.txt` 净增 1 行 `proto/team`;`vendor/shared/generated/pb/table/team_error_tip.pb.go` 刷新后 `kTeam` 符号 76 → 128 处、32 个枚举名与源文件一致、**`TeamError_kTeamInternal = 4030` 可见**(R.4 ⑤ 原定的通过标准)。另外两个被顺带刷新的文件(`team_comp.pb.go` 的 `membership_epoch`、`match_service.pb.go` 的 DV-4 注释)经 diff 确认都属组队自身,无第三方域混入。5 个 vendor 生成物与 `go/proto` / `go/shared` 下的源生成物逐字节相同。**一处清单勘误**:R.4 ⑤ 原写的"`vendor/shared/generated/tip/{segments.go,faults.go}` 也已更新"是前提有误 —— robot 不 import `shared/generated/tip`,`go mod vendor` 按 import 图裁剪,该目录不存在也不会出现;tip 的内容正确性由源仓保证(`segments.go:33` team 段 `Count=31`、`faults.go:56` 有 `TeamInternal`)。**vendor 是否真的补齐,只有 `cd robot && go build ./...` 能判定,本轮没跑。**

### B. C++ 工程登记补齐

四件事,全部只补登记、不改业务代码:

1. **补 Linux CMake 的真实缺口**:`cpp/libs/services/scene/CMakeLists.txt` 的 `SOURCE_FILES` 加入 `battle/system/player_battle.cpp`。依据:`scene.vcxproj:116` 一直有这条 `ClCompile` 且无 `ExcludedFromBuild`,而改动前 CMakeLists 里 `player_battle` 零命中;`player_team.cpp:16` include 了 `battle/system/player_battle.h`,`:337` / `:375` 调用 `PlayerBattleSystem::IsInBattle`,该符号唯一定义在 `battle/system/player_battle.cpp:593` —— CMake 不编它,Linux 下 scene 静态库就缺符号。**补完只做了静态核对,没有跑 `build_linux.sh`。** 补完后 `scene.vcxproj` ↔ CMakeLists 的差集只剩 4 个**非本批**的既有缺口(`player_feature_snapshot.cpp`、`player_mission.cpp`、`mission_marshal.cpp`、`player_activity_schedule.cpp`),按任务边界只报告未补。
2. **补 proto 工程的 `.cc` 缺口**:`cpp/generated/proto/trade/trade_table.grpc.pb.cc` 磁盘上存在(903 字节)却未登记,已补进 `proto.vcxproj`、`proto.vcxproj.filters` 与 `cpp/generated/proto/CMakeLists.txt`。**对本文档 §「给 Gemini 的验证清单」第 6 步第 2 条的一处修正**:该条称这是"唯一一个会影响编译的 `.cc` 缺口",实测不成立 —— `trade_table.proto` 没有 service,生成出来的 `namespace trade` 是空的,编译产物不含符号,漏登记不会造成链接缺符号。仍补上了,理由改为"保持生成树与工程文件一致"。
3. **补 rpc 的两条 team `ClInclude`**:`cpp/generated/rpc/rpc.vcxproj{,.filters}` 各加 `service_metadata\common_event_team_event_event_id.h` 与 `service_metadata\team_service_metadata.h`(保持块内字母序)。补后 `vcxproj` 与 `.filters` 的 `ClInclude` 各 39 条、无重复;剩余 **12 个既有缺口**按任务边界未动(与本文档「第 6 步」第 1 条记的"14 个,其中 2 个是本批新生成"完全对上)。这些都只影响 IDE 显示,不参与编译。
4. **固化 aoi_test mock 的结论**(只加注释,不改工程文件):`aoi_test.vcxproj` 只编译 `aoi_system_test.cpp` 一个 `.cpp`,同目录的 `interest_system_mock.cpp`、`mock_view.cpp`(2026-12-22 已删) **不参与编译**,而工程 `AdditionalDependencies` 链接 `scene.lib`。mock 里定义的 8 个 `InterestSystem` 成员与 `spatial/system/interest.cpp` 的 8 个同名同签名,把 mock 加进工程必然 **LNK2005**。**结论**:§F.4 要求同步实现 `DowngradePriority` 的那份 mock 目前是**死代码**;`aoi_system_test.cpp:747-900` 新增的 5 个 `AoiTeammateRefreshTest` 用例跑的是 `interest.cpp` + `player_team_aoi.cpp` 的**真实实现**,覆盖有效。已把这段写进 `interest_system_mock.cpp` 顶部注释。

所有改过的 XML 都用 `[xml]` 解析验证合法、XPath 复核无重复条目,并字节级复核 BOM 与行尾未变。**一处既有问题未动**:`proto.vcxproj` 有一条失效登记 `proto\guild\guild_db.pb.cc`,磁盘上无此文件(Windows 上编 proto 工程会 C1083),既有问题、与组队无关,修它需要决策(跑生成 or 删登记)。

### C. 客户端协议管道(解除"客户端合并门禁")

只动协议管道,**UI 一行没碰**。`E:\work\mmorpg-client`:

- `tools/gen_proto.ps1` 的 `$files` 收录 `proto/team/team.proto` 与 `generated/code/proto/tip/team_error_tip.proto`;`tools/gen_messageids.ps1` 的 `$whitelist` 按 §H.1 补 15 条 team 映射(**数值不写死**,由 `proto/message_id.txt` 现场读)。
- 跑两个脚本,生成 `Assets/Scripts/Proto/Generated/Team.cs`(`namespace Teampb`,26 个 message + 3 个 enum)与 `TeamErrorTip.cs`;`Assets/Scripts/Net/MessageIds.cs` 从 86 条变 101 条,15 条 team 常量全部命中、无 missing 警告、无撞名。实测号段:`InviteToTeam=201, KickMember=202, NotifyTeamEvent=203, RespondInvite=204, ListMyInvites=205, ApplyJoinTeam=206, GetMyTeam=207, HandleApplication=208, DisbandTeam=209, LeaveTeam=210, StartTeamMatch=211, TransferLeader=212, NotifyTeamSnapshot=213, CreateTeam=214, NotifyTeamInvite=215`。
- **门禁确实解除**:核对服务端 Unity 生成器的 `protoPackageToCSharpNamespace`(`tools/proto_generator/protogen/internal/generator/unity/unity_client_handler.go`),它按 protoc 默认规则把 `package teampb` 映射成 `Teampb`,与本次产物一致。注意此刻 `Net/Generated/Handlers` 里**还没有** team handler(本轮没跑服务端 proto 生成,也不该跑),它们会在下次有人用默认配置跑生成时出现。
- **踩到并处理掉一个坑**:重生成会把主工作区里**别的会话未提交**的 `proto/guild/guild.proto`(帮会二期,+158/-18)编进客户端 `Guild.cs`(第一次跑出来 +5541 行)。已用 `git show HEAD:proto/guild/guild.proto` 建 overlay 重生成,证明客户端原 `Guild.cs` 与**已提交**的 `guild.proto` 逐字节一致,并把干净产物写回 —— `Guild.cs` 最终无改动。
- `MatchService.cs` 的改动是组队引入的 `party_member_ids` 弃用(加 `[Obsolete]`,已确认客户端零处引用 `PartyMemberIds`,不会 CS0612);`Message.cs`、`PlayerBattle.cs` 的改动来自**已提交**的服务端 proto,是客户端此前欠的重生成,非本轮引入。`Team.cs.meta` / `TeamErrorTip.cs.meta` 是按仓库既有格式**手写**的(两行:`fileFormatVersion: 2` + guid),不是 Unity 生成;要让 Unity 自己发 guid,删掉重开工程即可。
- 客户端仓当前在分支 `codex/guild-team-roster-v12`,工作区有 150+ 个别的会话的 Qdao 立绘改动,**未提交**。提交请按路径精确 add:`tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`Assets/Scripts/Net/MessageIds.cs`、`Assets/Scripts/Proto/Generated/{Team.cs,Team.cs.meta,TeamErrorTip.cs,TeamErrorTip.cs.meta,MatchService.cs,Message.cs,PlayerBattle.cs}`。

### D. 合并后语义复核与两处修复

组队(`7af8342ad`)与跨 zone 传送阶段 1(`1f2bdd01c`)改了同一批场景进出文件,逐条核对 8 个交叉点,结论与修复见上一节「合并后语义复核(2026-09-18,组队 × 跨 zone 传送阶段 1)」。摘要:发现并修了 2 处,都是 fail-closed 方向、不改任何正常路径 —— ① C++ `player_team.cpp` 的跟随链原本没有按 `PlayerFrozenComp` / `PlayerTravelHandoffComp` 拦截,会把正在跨 zone 交接的玩家重新落回本节点;② Go `go/match/internal/team/service.go` 的整队开战预检把跨 zone"等待落点"(`location.node_id` 为空)当成已在场景,会走完建锁建票后死在 gather,现已按 `ErrMemberNotReady` 早拒。DV-6 的依据也按跨 zone 阶段 1 之后的真实闸口语义更新了。**两处修改都是静态核对后的手写代码,未编译、未测试。**

### 仍然必须由人跑的验证(按顺序;本轮一条都没跑)

0. **前置 regen**:`proto/scene_manager/storage.proto` 的 `PlayerLocation.owner_epoch`(及并行会话在加的 `pending_scene_conf_id`)、`EnterSceneResponse.player_id` 还没 regen,`go/scene_manager` 与 C++ scene 在 regen 之前都编不过。**不先 regen,下面所有编译失败都会被误记成组队引入。**
1. **C++ 串行 `/m:1`**:`proto → table → rpc → grpc_client → libs/services/scene → nodes/scene → gate → aoi_test → bag_test → cross_zone_test`,再 `run_cpp_tests.ps1 -Filter aoi_test`。重点看:`party_member_ids` 标 deprecated 后在开了 TreatWarningAsError 的工程里是否触发 **C4996**;bag_test 是否因 `player_battle.obj → player_team.obj` 报 **LNK2019**(缺 `grpc_client.lib`);本轮 D 项给 `player_team.cpp` 新增的 include(`player/comp/player_frozen_comp.h`、`player/comp/player_ownership_comp.h`)是否真能编过。
2. **Linux 侧 `build_linux.sh`**:验证 B.1 补的 `battle/system/player_battle.cpp` 是否真的解掉了 `PlayerBattleSystem::IsInBattle` 的缺符号。
3. **Go 测试**:`cd go/match && go vet ./... && go test ./... -count=1`(team 包与 `match_service_test.go` 都在内;`TestConcurrentInvariantsFuzz` 可能几十秒到两分钟,带 `-race` 要加 `-timeout`);`cd tools/merge_zone && go vet ./... && go test ./... -count=1`,以及 `-tags merge_integration` 那一轮。
4. **robot 整包**:`cd robot && go build ./...` —— 这是 A 项 vendor 同步是否真的补齐的**唯一判据**。
5. **robot team-smoke 两种跨区形态**:`robot.exe -c etc/team_smoke.yaml`,`AllowCrossZone` 两种取值都要输出 `TEAM_SMOKE_OK`;同时核对 etcd 里出现 `TeamNodeService.rpc/zone/<z>/node_type/10/node_id/<n>` 与 `MatchNodeService.rpc/...`,以及"停掉 data_service 后 match 仍能启动、`CreateTeam` 回 `TeamInternal`"。
6. **回归**:`battle_smoke`、`battle_smoke_cross_zone`、`guild_smoke`。组队改了 `player_battle.cpp` 的摘组件路径与 `match` 的装配,battle / guild 必须回归。
7. **客户端编译体检**:Unity(或离线 Roslyn csc 路子)确认 `Team.cs` / `TeamErrorTip.cs` / `MessageIds.cs` 编得过;并注意**发布顺序硬约束** —— 客户端组队功能必须等服务端 gate / 路由服 / match 全量升级后才能开放,否则旧 gate 不认识 201..215 会按非法包 `forceClose`,玩家被踢下线。

### 本轮未做、需要决策的

- **EnterScene 应答没有相关性标识**(D 项已记入上一节"未修、需要决策的"):彻底修需要在 `EnterSceneRequest/Response` 加一个原样回显的 correlation id(proto 改动 + regen + 三处调用点),属接口决策。
  *(2026-09-28 补注:**已落码,未编译、未测试**,待 Gemini 验证 —— 提交 9da27f9a4 + 4e409c5c3 + 935ec83b1,`EnterSceneRequest.correlation_id = 10` / `EnterSceneResponse.correlation_id = 6`。落码内容与仍有的两条残余(旧版 scene_manager 滚动窗口;进场路由第 3.2 步的证据不带号)见上一节「未修、需要决策的」第一条的 2026-09-28 补注。)*
- **单人排队路径有与组队同形的缺口**:`JoinQueue` / `gather` 对"等待落点"(`location.node_id` 为空)也没有早拒,只会在 `gather.go:289` 的 `EndpointOf(zone, "")` 上失败。与组队无关,建议单独立项。
- **既有工程登记缺口**(B 项只报告未补):`proto.vcxproj` 的失效登记 `proto\guild\guild_db.pb.cc`;`cpp/generated/proto/CMakeLists.txt` 相对 `proto.vcxproj` 仍缺 18 个 `.cc`;`cpp/libs/services/scene/CMakeLists.txt` 仍缺 4 个 Windows 侧在编的 `.cpp`;`rpc.vcxproj{,.filters}` 仍有 12 个 `ClInclude` 缺口;`scene.vcxproj.filters` 没有 `battle\system\player_battle.cpp` 条目(纯 IDE 显示)。
- **客户端 UI 整块**(§H.2–§H.5):Team 传输适配器、单飞守卫、按 `(membership_epoch, version)` 应用快照(DV-7)、`TeamUiState.Complete` 的覆盖语义修正、`RequestTimeoutSeconds` 提到 ≥15s、错误码文案 —— 全部未做。

---

## 组队跟随 v1.1:入队即跟随、归队、走路跟随(2026-10-09 落码;2026-10-13 已编译并联机验证,见 V.7)

> 用户要求(附问道手游录像):「进队伍应该跟随到队长场景;移动的时候跟随队长」。
> 录像里是 5 人队:队长点地走,4 名队员在身后排成一路纵队,沿队长走过的路一个跟一个,队长停队员也停。
> 本节修订 §F.1 第 3 条与 J-12(原结论「入队不拉人、跟随走位放 v1.1」)。正文其余部分不变。

### V.1 动手前核实到的三个事实(都是既有缺口,不是本轮引入)

| # | 事实 | 证据 | 后果 |
|---|---|---|---|
| 1 | **别的玩家在客户端上不会动。** 服务端从不发送 `ActorMoveS2C`(133) / `ActorMoveListS2C`(135);移动只置 `ActorBaseAttributesS2C`(66)的 Transform / Velocity 脏位,且不带 `entity_id`(只有战斗状态那条路会置 `kEntityIdFieldNumber`)。客户端只注册了 133 / 135 的处理器,没有 66 的 proto 类也没有处理器 | `player_movement_handler.cpp`(改动前)三个 handler 只调 `ApplyReportedLocation` / `ApplyReportedVelocity`;`actor_attribute_calculator.cpp:78-83`;客户端 `GameClient.cs` `OnNotify(MessageIds.NotifyActorMove…)`、`Assets/Scripts/Proto/Generated/` 无 `PlayerStateAttributeSync.cs` | 队员客户端看不到队长在走,任何「跟着走」都无从谈起 |
| 2 | **可见性只在跨六边形格时重新评估。** `AoiSystem::UpdateGridState` 在 `hex_distance(previous, current) == 0` 时直接返回;进格时用 `CanSee`(半径 `kMaxViewRadius = 10`)判一次,之后同格内不再判 | `aoi.cpp` `UpdateGridState` / `HandleEntityVisibility`;`spatial/constants/view.h` | 两人同在一个格子(边长 20)里却相距 10 以上时互相不可见,之后走到脸贴脸也建立不了可见性;同格瞬移同理。**2026-11-10 已修(未编译)**:改为任一方位置变化后按距离重判,进 ≤ 10 m、出 > 20 m,见 [AOI 单向关注](aoi-directed-interest.md)「空间关注的评估时机」 |
| 3 | **同图换线保留坐标。** `HandleEnterScene` 只在换地图时落到出生点,同图不同线沿用原坐标 | `player_scene.cpp` `mapChanged` | 既有的跟随换线之后,队员仍站在自己原来的位置,不在队长身边 |

### V.2 结论

1. **入队即跟随**(J-12 修订):`PlayerTeamSystem::OnRefreshEvent` 从 `kRefreshOnly` 改为 `kFollowLeader`。刷新信号只发给 TeamId 变了的人(`notify.go` `publish`:`Joined ∪ Left ∪ healed`),被移出者刷新后 TeamId 为 0、建队者是队长,真正被带走的只有新加入的队员。不扇出。Go 侧不改。
2. **归队**:`CheckFollowLeader` 全部守卫通过后,队长在别的场景 → 既有的 EnterScene 跟随;**已在同一场景实例** → 新增 `RegroupToLeader`:两人互相不在对方 `AoiListComp` 里,或水平距离 > `kTeamRegroupDistance`(24),就把队员瞬移到队长的 Transform 位置。纯判定 `ShouldRegroup(distance, mutuallyVisible)` 在头文件内联,有单测。
   - 取 24 的理由:5 人纵队最长 4 × 3 = 12,留足余量,队形内的落后不触发;且小于 `kMaxViewRadius`(50)。2026-11-19 随间距(1.4 → 3)与视野(10 → 50)放大从 8 调到 24。
   - 「互相不可见必须瞬移」是事实 2 的直接推论:不瞬移就永远看不见队长。
   - **兴趣表只有在双方都已被 `AoiSystem::Update` 放进格子(有 `Hex`)之后才算数。** 任一方刚进场 / 刚被瞬移、还没轮到下一次 Update 时表是空的,那是「还没评估」不是「看不见」,此时只看距离:相距 ≤ 24(小于格子尺寸 50)的两个人必在同格或邻格,后进格的一方做首次进场评估时会把双向可见性一起建好。不这样区分,进场链(三跳 Redis 回调通常早于首次 Update)每次都会瞬移,一次瞬移之后紧跟的第二次检查还会重复瞬移。
   - 落在队长脚下(那是刚被导航裁决过的合法点);排成一列是客户端的事。
3. **同场景瞬移原语** `MovementSystem::TeleportWithinScene(entity, location, rotation, reason)`(`spatial/system/movement.{h,cpp}`)。`TeleportS2C` 在协议里早就有,服务端此前没有任何发送点。做四件事:
   - 写 Transform、清零 Velocity(否则 `Update` 会从新位置按旧速度继续积分);
   - 挂 `TeleportSettleComp`(新增 `spatial/comp/teleport_settle_comp.h`,运行时状态,不落盘):移动是客户端上报、服务器只做导航射线裁决,瞬移发出时客户端可能还有按旧位置发的 MoveStart / MoveSync / MoveStop 在路上,照常裁决会把人沿直线拉回旧位置。挂着组件期间,离瞬移目标超过 `kTeleportSettleRadius`(3)的上报整条丢弃;第一条落在目标附近的上报即视为客户端已落位,摘除组件;`kTeleportSettleTimeoutMs`(3000,单调时钟)之后仍在远处上报则放弃等待、照常相信客户端(与瞬移前的信任模型一致,不会把人卡死);期间换了场景则直接作废。没有定时器,判定都发生在下一条上报到达时。判定是纯函数 `JudgeReportAfterTeleport`,有单测;
   - 实体是玩家时给它自己的客户端发 `TeleportS2C`,`reason = 5`(`kTeleportReasonTeamRegroup`;proto 注释目前只列到 4,下次重生成该 proto 时把注释补上,取值本身不需要改 proto);
   - `AoiSystem::ResetEntityVisibility(entity)`(见下)。
4. **`AoiSystem::ResetEntityVisibility`**(`aoi.{h,cpp}`):把同场景瞬移当作「离开旧位置、重新进场」。立刻:自己的非 `kPinned` 条目全部摘掉并通知自己的客户端销毁;旧格及邻格里看着它的观察者摘掉并收到销毁(对方钉住的不动);移出格子、摘掉 `Hex`。下一次 `AoiSystem::Update`:没有 `Hex` 的实体走「首次进场」分支,在新位置重建双向可见性。当时**没有去改事实 2 本身**(给 Update 加同格重评估影响所有玩家的每帧开销,不在那一轮范围);2026-11-10 已按位移重判修掉,瞬移仍走本条的重置,理由见 `aoi.h` `ResetEntityVisibility` 注释。
5. **移动广播** `MovementSystem::BroadcastMove(entity)`:把实体此刻的权威 Transform / Velocity 发成 `ActorMoveS2C`(`move_state` 0/1)。
   - **接收者 = 正在显示 entity 的玩家**:AOI 反向索引 `AoiWatchersComp` 里可见、且有网关会话的观察者([AOI 单向关注](aoi-directed-interest.md))。关注是单向的,接收与否只看对方是否关注并显示我,与我的兴趣表无关;隐身期间没有侦测授权的观察者不在名单里。查反向索引不扫 7 格,每条移动上报的代价与观察者数成正比。属性同步(`ActorStateAttributeSyncSystem`)用同一份名单。
   - **调用点**:MoveStart / MoveSync / MoveStop 裁决之后;以及服务器自己把速度清零的三处 —— 战斗 / 归属冻结中收到 MoveStop、`MovementSystem::Update` 撞墙清速、`PlayerLifecycleSystem::StopMotionForExit`(走着掉线)。后一类不广播的话,观察者会按最后一次上报的速度一直外推下去(客户端另有 1 秒外推上限兜底,见 V.4)。
   - **量**:客户端移动中每 0.25s 一条 MoveSync,急转弯时立即补一条(客户端自己限在约 8 条 / 秒以内;gate 对 132 的限流是每窗口 20 条),即每个移动中的玩家约 4~8 次 / 秒 × 互相可见的人数(兴趣表有容量上限)。66 那一路原样保留,没有动。
6. **走路跟随**:2026-11-06 起分两种客户端。
   - **声明了跟随的新客户端由服务器驱动**([team-follow-server-trail.md](team-follow-server-trail.md)):scene 每 tick 把队长位置记成轨迹,
     队员站在轨迹上离队长 槽位 × 3 米(间距,2026-11-19 由 1.4 改定)的点,全队同速同起停;客户端不再上报队员的移动,只显示服务器广播。
     改的原因:客户端各自跟随时,路人看到的每名队员各带一段自己的网络延迟,队形在行进中参差、起停不齐,
     折返等情形只能在每个客户端里各修一遍(V.7、V.8);服务器驱动后所有人看到同一份队形,且不需要寻路(不用 dtCrowd)。
   - **旧客户端保持原样**(`mmorpg-client` 同名分支,见 V.4):队员的客户端自己把本地角色走到「沿队长轨迹往回数 槽位 × 1.4」的点上,照常上报移动,服务端照常裁决。

### V.3 服务端改动文件(9 个,全部手写,未编译)

| 文件 | 改动 |
|---|---|
| `cpp/libs/services/scene/spatial/system/movement.h` / `.cpp` | `BroadcastMove`、`TeleportWithinScene`、`ShouldDropReportAfterTeleport`、纯函数 `JudgeReportAfterTeleport`、常量;`Update` 撞墙清速后补一条广播 |
| `cpp/libs/services/scene/spatial/comp/teleport_settle_comp.h` | 新增(仅头文件,不需要登记进工程;想在 IDE 里看到可自行加 `ClInclude`) |
| `cpp/libs/services/scene/spatial/system/aoi.h` / `.cpp` | `ResetEntityVisibility` |
| `cpp/libs/services/scene/player/system/player_team.h` / `.cpp` | `OnRefreshEvent` 改 `kFollowLeader`;同场景分支调 `RegroupToLeader`;`ShouldRegroup`、`kTeamRegroupDistance` |
| `cpp/libs/services/scene/player/system/player_lifecycle.cpp` | `StopMotionForExit` 清速后补一条广播(+1 个 include,共 3 行) |
| `cpp/nodes/scene/handler/rpc/player/player_movement_handler.cpp` | 三个 handler 加 `ShouldDropReportAfterTeleport` 与 `BroadcastMove`;战斗 / 冻结中的 MoveStop 也广播(都在守护段内) |
| `cpp/tests/aoi_test/aoi_system_test.cpp` | 新增 10 条:`ResetEntityVisibility` 4 条(同格瞬移后重建 / 远距离瞬移后摘除 / 双向保留 kPinned / 首次 Update 之前调用无害)、`TeamRegroupRuleTest` 3 条、`TeleportReportVerdictTest` 3 条 |

没有改 proto、没有新消息号、没有新 tip、没有新 .cpp(工程文件与 CMakeLists 不用动)。Go、robot 不改:robot 对 130 / 133 已有空处理器,`team_smoke` 里没有「入队后不许收到 EnterSceneS2C」的断言(只有 X2 跨 zone 的负向窗口,跨 zone 仍然不跟)。

### V.4 客户端(`mmorpg-client`,分支 `feat/team-follow`)

| 文件 | 职责 |
|---|---|
| `Assets/Scripts/Game/Team/TeamFollowTrail.cs` | 队长轨迹(折线):每 0.5 记一个点;按弧长取点、把位置投影到轨迹。队首回退时的「收回末端」只在队长站定时做、且一次最多 1.5(停步后显示位置被拉回停点);队长带着速度往回走是真掉头,轨迹折成发夹原样留着 —— 收掉的话槽位会一直落在队首前方,队员被赶着跑在队长前面。纯几何 |
| `Assets/Scripts/Game/Team/TeamFollowPlanner.cs` | 槽位(非队长成员按 `JoinSeq` 升序,同号按玩家编号,1..4)与每帧指令:`Hold` / `Steer`(沿轨迹前视 0.8 取转向点,直角处内切约 0.28,小于点击寻路的路径净空 0.35)/ `Route`(偏离轨迹 > 2 时寻路去槽位)。起停滞回:行走中 0.15 内停,站定后超过 0.6 才重新起步。落后超过 0.3 时移速 ×1.1(9.9,低于服务端 `kMaxTrustedClientSpeed` = 10) |
| `Assets/Scripts/Game/Team/TeamFollowDriver.cs` | 每帧:算槽位 → 在 `ActorWorld` 里按 `PlayerId` 找队长 → 记轨迹(首次 / 队长跳变 / 暂离或战斗回来后队长已挪动时,在队长背后铺一段可走的直线尾巴重起)→ 规划 → 驱动控制器。槽位落在不可走格子里时统一换成最近可走点;直线被掩码挡住后 0.75 秒内改寻路;寻路失败 2 秒后再试。看不到队长、暂离、战斗画面亮着、队伍视图未知时归还控制权 |
| `Assets/Scripts/World/Tianyong/TianyongPlayerController.cs` | 跟随接管:`SetFollowControlled` / `FollowSteer` / `FollowRoute` / `FollowHold`。接管期间玩家自己的点击 / 键盘不驱动角色(只触发提示),界面占着键盘时照走;每一步仍过本地行走掩码、仍照常上报。`MoveInDirection` 加 `speedScale` / `maxDistance` 两个默认参数,默认值下步长计算与原行为等价 |
| `Assets/Scripts/UI/Ugui/Team/TeamFollowUiRoot.cs` | 宿主(自动生成的常驻对象):持有驱动并每帧驱动它;组队入口右侧的开关按钮:跟随中显示「暂离」、暂离中显示「归队」、看不到队长时显示「寻找队长」(不可点)。队伍状态只读 `TeamUiRoot.Instance.Client`,`TeamUiRoot.cs` 没有改 |
| `Assets/Scripts/World/ActorWorld.cs` | 三处让远端角色看起来对的修正,见下 |

`ActorWorld` 与控制器里另有几处与跟随规则无关、但直接决定观感的修正(对所有远端角色生效;这些路径此前从未真正跑过,因为服务端不发 133):

- **远端插值**:收到样本后两端一起按权威速度外推,只把「收到样本时的误差」在 0.15s 内收掉。旧实现先朝过期的上报点插值、之后才外推,行走中恒定落后 速度 × 0.15 = 1.35(一个槽位)。加了可注入的 `Clock` 与 `Tick(float)` 供测试驱动。
- **外推上限 1 秒**:超过 1 秒没有新样本就停止外推。走着掉线 / 被服务端冻结而「停步」消息没到时,不会一直直线跑下去。
- **角色不做物理障碍**:`SpawnActor` 禁用图元自带的碰撞体。否则远端玩家的盒子会挡住本地 `CharacterController`(被服务端放到队长脚下的队员一开始就在队长的盒子里;两个队员分到同一个落点时会互相顶着原地踏步)。可走性由客户端掩码与服务端导航决定,两者都不认其它角色。
- **转向立即上报**:行进方向相对上一次上报转过约 20° 以上时立刻补发一条 MoveSync(两次之间至少 0.12s)。远端按最后一次上报的速度外推,拐弯不上报的话别人屏幕上会先直着冲出最多 0.25s × 9 = 2.25 再被拉回,跟随的队员会照着这条错误的显示轨迹走。

其它约定:

- **暂离是纯本地状态**:服务端不知道。暂离中的队员换图时照样被队长带走、照样可能被归队瞬移(例如单人打完一场战斗),只是到了之后不排队。确认换队 / 离队时复位;断线重连、跨区重定向期间队伍视图暂时拿不到不算换队。服务端意义上的暂离(`kActorStateTeamFollow`)仍未做。
- **看不到队长就不跟**:队长的角色不在本机 `ActorWorld` 里时(跨节点没被拉过来、走散到视野外),队员恢复自由移动。走散后没有自动归队 —— 归队只在入队、进场、战斗冻结解除、队长换场景这几个时机触发。行进中掉队但仍在视野内的,沿轨迹追(轨迹保留 80)。
- 每个客户端只驱动自己的角色;别的队员在本机上的位置来自他们各自的移动广播。

### V.5 已知边界与没做的

- **跨节点 / 跨 zone 仍不跟**(DV-6 不变)。
- **事实 2 没有根治**:只对「归队瞬移」这一条路径做了可见性重建。两个不同队的玩家同格相距 10 以上再走近,仍然互相看不见。
- **被钉住(kPinned)的观察者**收不到被瞬移者的销毁 / 重建;移动广播只发给互相可见的玩家,所以被瞬移者在那些客户端上会停在瞬移前的位置,直到双方重新互相可见。目前没有任何玩法钉住玩家。
- **兴趣表不对称时的移动广播**:2026-11-05 起移动与属性按反向索引投递,对方能看见我、而我的表因容量已满没收下对方时,对方照样收到我的移动(V.2 第 5 条)。
- **入队后立刻开战**:入队触发的换场景在途(`IsSceneChangeBusy`)时队长点开战,名单里有人正在换图。真人操作到不了这么快,robot `team_smoke` 的开战步骤排在跟随步骤之后;需要联机时留意 `StartTeamMatch` 的预检与 gather 是否报成员未就绪。
- **移动广播的量**:每个移动中的玩家每秒约 4~8 条 × 互相可见的人数。压测前先评估;要减可以改成只在起步 / 停步 / 转向时发(协议注释的原意),代价是远端外推误差变大。
- **瞬移落点在客户端掩码上不可走**(两边导航数据不一致时):客户端会自己挪到最近可走点并回报;这条若离目标超过 3,会在 3 秒超时前被当成过期丢弃,之后恢复。
- **服务端没有「归队 / 召集」协议**:走散后要靠上面那几个时机。要做需要新消息号(regen)。
- **Java 版(AGENTS §12)**:未做(本机没有 Java 仓库)。需要同步的客户端可见行为:① 移动上报后(以及服务器自己让玩家停下时)向互相可见的玩家广播 `ActorMoveS2C`(133);② 入队后把队员带到队长所在场景并发 `TeleportS2C`(130,reason = 5)落到队长身边;③ 瞬移后丢弃过期移动上报。协议本身没有变化。登记 `PARITY.md` 待做。

### V.6 给 Gemini 的验证清单(按顺序;C++ MSBuild 串行 `/m:1`)

工作目录:本工作树根目录(`third_party` 子模块为空,先 `git submodule update --init --recursive`,或把本分支合到主工作区后在主工作区编)。

1. **编译**(`msbuild <工程> /m:1 /p:Configuration=Debug /p:Platform=x64`,依次;**必须 Debug** —— `aoi_test.vcxproj` 只有 Debug|x64 配了链接库,`scene.vcxproj` 也只有 Debug|x64 把产物输出到 `lib/`):
   `cpp/libs/services/scene/scene.vcxproj` → `cpp/nodes/scene/scene.vcxproj` → `cpp/tests/aoi_test/aoi_test.vcxproj`。
   本轮没有改 proto / 生成物,前面的 proto / table / rpc / grpc_client 工程按平时的增量即可。
   通过标准:三个工程 0 error。重点看:
   - `movement.cpp` 新增的 include(`network/client_message_sender.h`、`rpc/service_metadata/player_movement_service_metadata.h`、`modules/scene/comp/scene_comp.h`、`spatial/comp/scene_node_scene_comp.h`、`spatial/system/aoi.h`、`time/system/time.h`、`proto/common/component/player_network_comp.pb.h`)在 `libs/services/scene` 工程的包含目录下是否都解析得到;
   - `emplace_or_replace<TeleportSettleComp>(entity)`(无参、聚合体带默认成员初值)在本仓库的 entt 版本下是否能编;不能的话改成 `emplace_or_replace<TeleportSettleComp>(entity, TeleportSettleComp{})`;
   - 其它链接 `scene.lib` 并拉进 `player_team.obj` 的测试工程(`cross_zone_test`、`bag_test`、`currency_test`)是否因 `player_team.obj → movement.obj → aoi.obj` 多出未解析符号(预期不会:它们链接的库集合相同)。
2. **单测**:`pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter aoi_test`(不带 `-Build` 只会跑旧的 exe)。
   通过标准:全部通过,其中新增 `AoiVisibilityTest.ResetEntityVisibility*`(4)、`TeamRegroupRuleTest.*`(3)、`TeleportReportVerdictTest.*`(3)。
3. **联机**(需要重编后的 `scene.exe` 与主干客户端合入 `feat/team-follow` 后重新出包):
   - 两个号 A、B 进主城(通常会分到不同的线)。A 建队邀请 B,B 接受。
     期望:B 立刻换到 A 所在的线并出现在 A 脚下,随后自己走到 A 身后。scene 日志有 `Requesting scene change to follow leader` 与 `metric=team_regroup`。
   - A 点地走一段、拐弯、停下。期望:两端都能看到对方在走(此前远端角色不会动);B 在 A 身后约 1.4 处沿 A 的路跟着,A 停 B 停。
   - A 走出去再原路走回来:B 应当先继续走到折返点附近再掉头跟上,不应跑到 A 的前面。
   - B 点「暂离」后自己走,再点「归队」回到队列。
   - A 换地图:B 跟过去并落在 A 身边。
   - A 走着的时候直接关掉 A 的客户端:B 屏幕上的 A 应在 1 秒内停下,不会一直跑。
   - 回归:`robot.exe -c etc\team_smoke.yaml`、`etc\battle_smoke.yaml`、`tools\run_move_test.ps1`(客户端仓,移动裁决没有被瞬移守卫误伤:合法道路 0 次回拉)。
4. **失败时保留**:msbuild 输出里前 3 个 `C` / `LNK` 开头的 error 及文件行;scene 日志里含 `PlayerTeam`、`teleport`、`move corrected` 的行;两端客户端日志里含 `[move]`、`[scene]` 的行。

### V.7 2026-10-13 编译、单测与联机验证(Claude 执行;用户当面授权「编译并修到能跑」,AGENTS §10.1 的例外)

证据目录:`E:\work\output\team-follow-20261010\claude-build\`(逐工程 msbuild 日志、robot 日志、播放器日志与截图)。

1. **编译**(主仓,源码 `07f9ec3ca9`,Debug|x64,串行 `/m:1`,`/p:PostBuildEventUseInBuild=false`):两批共 25 个工程全部 exit 0、0 error
   (`run1` 第 0–8 个;`run2` 16 个:third_party、muduo、proto_helpers、config、infra、thread_context、session、libs/services/gate、三个节点、五个测试工程)。
   - 第一批链 `nodes/scene` 时报 14 个 `agones::*` 未解析:工程清单只列了节点和业务库,`infra.lib` 等引擎库还是旧产物。补上库工程重编即过,**不是代码问题**;
     以后照 V.6 编时把 `libs/engine/*` 一并列进去。
   - V.6 第 1 步点名的三处都没出问题:新增 include 全部解析;`emplace_or_replace<TeleportSettleComp>(entity)` 无参形式能编;
     `cross_zone_test` / `bag_test` / `currency_test` 链接正常。
2. **单测**:`aoi_test` 62 / 62,其中新增的 10 条(`ResetEntityVisibility*` 4、`TeamRegroupRuleTest` 3、`TeleportReportVerdictTest` 3)逐条确认在通过之列。
3. **起栈**(一区,正式启动器 `tools/scripts/start_game.ps1`;Go 11 个服务、Java 网关同批重编):robot `login-test` 23 / 23;
   `team_smoke`(`cross_zone: false`)`TEAM_SMOKE_OK`。scene 日志里入队当刻即有 `Requesting scene change to follow leader`(V.2 第 1 条生效)。
4. **新增 robot 模式 `team-follow-smoke`**(`robot/team_follow_smoke_scenario.go`、`robot/etc/team_follow_smoke.yaml`,`main.go` / `config/config.go` 各加一个分支;
   修订 V.3「robot 不改」—— 既有模式没有动)。账号 `robot_9305` / `robot_9306`。两种形态:
   - **服务端形态**(缺省):队长走开 16 → 队员入队 → 断言队员收到 `TeleportS2C(reason=5)` 且落点在队长 1 以内 → 双方互相收到对方的 `ActorCreate`
     → 双向 `ActorMoveS2C`(起步 `move_state=1`、停步 `0`)。连跑 5 遍全过,每遍都是两人不同线(先换线再瞬移)。
     scene 日志对应 `metric=team_regroup … distance=16 mutually_visible=1 visibility_evaluated=0`。
   - **真实客户端形态**(`team_follow_smoke.client_follower: true`):机器人 B 入队后下线(离线队员留在队里),真实播放器用 `DevAutoPilot`
     (`-zone 1 -account robot_9306`,参数经环境变量 `MMORPG_AUTOPILOT_ARGS` 传)登录同一账号;机器人 A 当队长,按客户端的节拍
     (移速 9、每 250ms 一条 MoveSync、停步时立刻 MoveStop)走 6 段,从客户端的移动广播里断言它每段都跟着走、队长停下后它也停下、
     停在队长**身后** 0.5~3.0 处。外层编排脚本在证据目录的会话 scratchpad 里(未入库),做法已写进 yaml 文件头。
     - 客户端登录后先进自己的线、被带到队长的线、再被归队瞬移到 16 之外的队长脚下,播放器日志有 `[move] teleport … reason=5`:V.2 第 2、3 条在真实客户端上成立。
     - 直线、拐弯、停步:队员稳定停在队长身后 1.2~1.7(设计值 1.4)。
     - **抓到一个客户端缺陷**:队长沿原路折返(向北走一段、原路走回、再拐弯)时,队员约一半的概率在原地来回踱步、再也跟不上
       (连跑 6 遍 3 遍;机器人记下的上报是 `v=-9.9` / `+9.9` 交替)。根因在客户端 `TeamFollowTrail.DistanceBehindHead`:每帧在整条轨迹上找最近的一段,
       去程与回程在几何上重叠、显示位置又有厘米级摆动,选中的段在两趟之间来回跳,两趟行进方向相反。服务端无关。
       修复在客户端仓(队员带「游标」记住自己走到轨迹的哪儿,只在附近往前找;见客户端 `Docs/team-ui.md` 2026-10-13 一节),
       修复后的出包与复验结果另起一条记在 `docs/PROGRESS.md`。
     - 机器人队长第一版在停步前空了 0.8 秒不上报,观察者把它外推成「冲过头再拉回」,队员因此停在队长前面 —— 那是测试脚本不像真实客户端,已改;
       顺带说明 V.4「停步回拉」那一支确实在起作用(回拉量超过 1.5 的上限时就会留下折返)。
5. **观感:2026-11-19 负责人定,间距 3 米(原 1.4;同日先放大到 3 倍即 4.2,随后改定 3 米),玩家视野放大到 5 倍(10 → 50)**
   ("跟随的时候间距太小")。1.4 时队员与队长的贴图叠住一半以上(当时 1 个世界单位约 12 像素,间距只有 17 像素)。连带改的常量:
   - 整列 4 × 3 = 12,在视野半径 50 之内,队员之间不靠显式关注就互相看得见,`AoiFollowKind::kTeam` 继续不用。
   - 归队阈值 `kTeamRegroupDistance` 8 → 24(整列 12 再留足余量),加入时最长走路
     `kTeamFollowMaxApproachPath` 16 → 48(仍取归队阈值的两倍)。
   - 视野放大要求格子不小于视野半径,`kAoiHexSize` 20 → 50,见 [AOI 单向关注](aoi-directed-interest.md)「空间关注的评估时机」。
   - `kTeamFollowMaxLag`(24)不用改:它量的是每名队员落后自己槽位多少,与整列多长无关。
   - 两条编译期断言照旧守着(`player_team.cpp` 顶部:整列不超过归队阈值、归队阈值小于视野半径)。跟随由服务器驱动,
     客户端没有自己的间距常量,不用改客户端;贴图仍按脚底先后排序(`QdaoBoySpriteAnimator.WorldSortingOrder`)。
   - 11-12 那次"先保留 1.4、等美术定比例"的定案由这次取代;新角色的地面比例(`game_scale_ground_anchor_pending`)校准后若还要调,
     仍只改 `kTeamFollowSpacing`,断言会提示连带的阈值。
6. **仍然没有运行证据**:3 人以上的纵队;跨节点;战斗冻结解除后的归队;走着掉线后 1 秒内停下;`cross_zone: true` 的 team_smoke 两种形态;带 `--gtest_shuffle` 的 aoi_test。
7. **Java 版(AGENTS §12)**:待做。本机 `D:\luyuan\xuanming-server-mmo` 不存在,`PARITY.md` 未登记;需要对齐的客户端可见行为仍是 V.5 末条列的三项。

### V.8 2026-10-15 / 16 客户端跟随算法第二到第四轮修复与复验(Claude;只改客户端,服务端没动)

V.7 第 4 条的第一轮修复(游标)上真机后,真实客户端连跑 8 遍里还有 2 遍「队员走到折返点附近站住不跟」。离线把机器人队长的走法与
一个更刁钻的随机走法(八个方向、30% 原路折返、段长 2~15、停顿 0 / 0.3~1 / 2.5 秒、帧间隔随机且偶尔卡顿 0.1~0.3 秒、显示位置摆动
2~8 厘米、停步冲过头 0~2、四名队员)各扫 2 万组随机种子,逐个定位并在客户端修掉:

| 卡法 | 机制 | 修法(`mmorpg-client`) |
|---|---|---|
| 折返点前站住 | 转向点取「沿轨迹往前 0.8」,轨迹在前面折回来时,那一点绕过折返点正好落回脚下(离折返点约 0.4 处是不动点) | `TeamFollowPlanner.FoldShortcut`:沿轨迹要走的路比直线长出 0.4 以上,就把游标直接挪到折过来那一段上自己脚下 |
| 往回退时同样站住 | 站得比槽位靠前、沿轨迹往回退时,后视点绕过折返点落回脚下(后排队员在队长短距离掉头后常见) | 同一条规则两个方向都处理 |
| 两趟之间来回 | 已经转到回程上的人,被厘米级偏差判回去程;去程的转向点朝折返点、回程的朝队长,两帧一个来回 | `CursorBackSlack`:游标每帧最多后退「人实际挪动的距离 + 0.1」 |
| 后排队员越过槽位 | 队长短距离掉头后,折过来的轨迹上槽位旁边就站着队长;游标往前跳过头,被当成「站到了队长脚下」再往回退 | 游标往前跳最远到自己的槽位 |
| 停得离队长太近(第四轮) | 停步消息晚到,队长的显示位置冲过头(真机量到 1.6)再被拉回;旧的停步回拉逐点收、上限 1.5,收不干净,末端留一截假路被算进距离 | `TeamFollowTrail` 停步回拉改为「在末端 3 以内找队长的投影,离队长不超过 0.3 就剪到那里」,回拉额度只在队长重新走起来时恢复 |

- 证据:客户端纯逻辑测试 50 / 50(新增两条固定种子的逐帧模拟:联机验收的走法、随机走法;停步回拉两条);两种走法各 2 万组随机种子、
  冲过头 0~0.5 与 0~2 两档,共 8 万组 0 失败;每条规则各做一次「故意改坏」,都被至少一条用例抓到。
- 真机复验(机器人队长 + 真实客户端队员,每遍 6 段):第一轮包 8 遍 6 过;第二、三轮包(`followfix3`)8 遍 7 过,唯一一遍就是上表最后一行,
  靠包里新加的诊断日志(环境变量 `MMORPG_FOLLOW_TRACE=1`,播放器日志 `[follow]` 前缀)定位;第四轮修复**只有离线证据**,最终包
  `E:\work-archive-20261015\builds\wuxing-client-20261016-follow-final\client\` 没有再上真机连跑(用户 10-16 说冒烟他自己来)。
- 复验用的服务端:`E:\work-archive-20261015\runtime-team-follow-07f9ec3ca9`(07f9ec3ca9 源码 + 10-13 编出的那批程序;双击 `start-server.cmd`)。
  主仓之后的提交改了启动脚本与 `bin/etc` 配置,和那批程序不再同批,所以没在主仓起栈;运行目录里补了一个空 git 仓库,只为让启动器取到版本戳。
  10-16 00:20 那次「能登录、进不了场景、顶号不踢」就是 runbook 第 20 条的节点坏状态,停三个 C++ 节点后重跑启动器即恢复。
- 10-15 夜里 `E:\work` 被别的任务整理,出包快照、旧包与证据都挪到了 `E:\work-archive-20261015`(`output\team-follow-20261010\claude-build\` 下)。

### V.9 2026-10-16 归队瞬移:点「归队」/ 跟随中看不到队长时,服务端把人带到队长身边(Claude)

**问题**:用户问「归队的时候,队员在同一个场景的别处,是不是得直接传送到队长旁边」。改前只有三处会把同场景的队员瞬移到队长脚下:
入队(组队服务的刷新信号)、自己进场(登录 / 换图)、战斗冻结解除。客户端的「暂离 / 归队」是纯本地开关,服务端不知道 ——
暂离后走远(出了视野)再点「归队」,按钮变成灰的「寻找队长」,人就停在原地;跟随中被挡住掉队、走出视野,同样没人拉。

**方案**:`GetMyTeamRequest` 加 `bool regroup = 2`(不占消息号)。组队服务收到 `regroup` 且调用者在队里、不是队长时,
给他所在的 scene 发一次 `PlayerTeamRefreshEvent`(与入队同一条信号);scene 收到后走既有的 `CheckFollowLeader` →
`RegroupToLeader`,**C++ 一行没改**,规则也不变:同一场景实例里互相看不见或相距超过 8 → 瞬移到队长脚下;队长在本节点的另一个场景 → 换过去;
跨节点 / 跨 zone / 战斗中 / 换图在途 → 不动。

- 为什么不新加一个 RPC:新消息号要全量 proto-gen,gate / scene 按消息号建 `gRpcMethodRegistry`,所有 C++ 节点都得重编;
  `GetMyTeam` 已有 `notify_online` 这种「读 + 副作用开关」的先例,归队请求本身是幂等的(离得近不动、离得远至多瞬移一次)。
- 旧 gate 收到带新字段的请求时 `ParseFromString` 保留未知字段并原样转发(proto3 C++),所以 10-13 那批 C++ 程序不用重编;
  不认识这个字段的组队服务按普通 `GetMyTeam` 处理,只是不归队。
- 频率:客户端合并进静默 `GetMyTeam`(TeamClient 的单飞 / 0.4 秒间隔 / 每 2.5 秒 5 次的本地窗口),gate 的 MessageLimiter 再兜一层。

**客户端**(`mmorpg-client`):
- `TeamClient.RequestRegroup()`:排一次带 `regroup` 的静默拉取;限流(1008)或回包不带视图时随重拉再带一次;队长自己 / 不在队里是空操作;会话重置时丢掉。
- `TeamRegroupPolicy`(纯逻辑):点「归队」立刻请求(1 秒内连点只算一次);跟随中看不到队长、本地角色已就绪且队长在线时,
  先等 1.5 秒(进场 / 瞬移后的视野重建、队长在视野边缘进出都在这段时间里自己恢复),仍看不到就请求,之后每 5 秒再请求一次。
- `TeamFollowDriver` 每帧问一次策略,要请求时发 `RegroupRequested`,`TeamFollowUiRoot` 交给 `TeamClient.RequestRegroup`。
- 看不到队长时按钮从灰的「寻找队长」改成可点的「暂离」:会自动请求归队之后,想自己走的人得能先点暂离。

**验证**:
- Go:`go/match/internal/team` 全部单测通过(新增 `TestGetMyTeamRegroupSignalsOnlyTheCallingMember`、`TestGetMyTeamRegroupWithoutLocationSendsNothing`),vet / gofmt 干净;
  运行目录(07f9ec3ca9 源码 + 本补丁)同一个包的单测也全过。
- robot `team-follow-smoke` 新增 F6:B 在 A 身边请求归队 → 2 秒内不瞬移;B 自己走开 16 → 不请求就没有瞬移;请求归队 → 收到 TeleportS2C(reason=5)、落点就是 A 的位置。
  在运行目录栈上连跑 5 遍全过,scene 日志每遍两条 `metric=team_regroup`(入队一次、F6 一次,`distance=16`)。
- 客户端:Unity EditMode(出包快照工程)`TeamRegroupPolicyTests` 6 条 + `TeamClientTests`(含新增 5 条)+ 跟随规划 / 轨迹,共 94 条 0 失败。
- 生成物是 protoc 窄面重生成(Go / C++ / robot vendor / 客户端 C#),先用改前的 proto 生成一遍,与仓里现有产物逐字节一致后才换。
- 新客户端包(`E:\work-archive-20261015\builds\wuxing-client-20261016-follow-regroup\client\`,含 V.8 第四轮修复 + 本节)上真实客户端跟随验收
  (机器人队长 + 真实客户端队员,每遍 6 段)连跑 4 遍全过,24 段停下时离队长 1.26~1.87、0 异常 —— V.8 第四轮修复由此也有了真机证据。
  期间出包把物理内存压满后栈进过一次 runbook 第 20 条的节点坏状态(gate 反复「Node already registered」、机器人进不了场景),停三个 C++ 节点后重跑启动器恢复。
- **没做**:真实客户端里点「暂离 → 走远 → 归队」与「跟随中走散自动归队」没有自动化联机验收(交给用户冒烟);C++ 没有重编(没改)。
- Java 版(AGENTS §12):待做。这是客户端契约变化(`GetMyTeamRequest` 新字段),Java 版的 GetMyTeam 要同批支持;不支持时客户端照常工作,只是不归队。

---

## 定案理由复核与扩展路径(2026-10-12)

> 来源:2026-10-12 的一次只读架构评审(四路取证 + 三视角评审 + 逐条反驳核验)。本节修订定案理由，补扩展与拆分预案，**不改变 v1 的结论**;行为上只改了 EndMatch 的进程内兜底上限(故障路径的活性:默认配置下比原 110s 更早放弃，但始终 ≥ 锁时长),外加一条包边界测试，见 W.4。**未编译、未测试，待 Gemini 验证**。

### W.1 结论

- **领域**:team 属于社交/会话域(组队/大厅),与匹配平级;match 只消费开战锁内的名单快照。这与业界一致：组队服务持有队伍状态，匹配器只收代表整队的票据快照，成员变化删票重建(Open Match、FlexMatch、PlayFab、Xbox SmartMatch、Nakama)。
- **部署**:寄宿在 match 进程，属于"模块化单体"。当前规模下可接受(Nakama 是同进程先例);大平台多分进程,Java 版也已拆成独立 `game-team`(Java 仓 PARITY 有意差异 M1 / M20,按 AGENTS §12 属服务端内部实现差异)。
- **与标准的差异**:v1 用"开战锁有效期内拒绝改名单"代替"撤票",前提是即时 gather、不进队列(默认配置下锁最长 101s)。v2 补位装箱让队伍进队列时，必须回到"整队一张票、成员一变即撤票"。

### W.2 D7 / D-2 理由复核

| D7 的理由 / 设计 | 复核结果 |
|---|---|
| 不能内嵌的硬理由"go-zero redis 无 WATCH"被证伪 | 成立，但只证明"能内嵌",不证明"该内嵌" |
| 新 module 数 11 → ≤9 | 成立(运维收益) |
| `BeginTeamMatch` 做成覆盖队伍 + 票据 + 队列的一个原子事务 | **不成立**(DV-1、DV-3):队伍 key 必须在 SharedRedis(C++ hiredis 只读非集群),票据在 MatchRedis 集群,v1 也不进队列。实际是"队伍域一条 Lua + 票据域逐人 CAS + 补偿",与独立服务所需的 saga 同形 |
| `JoinQueueRequest` 加 `team_id`、独立消息号段、go-redis 直连 | 均未落地(DV-4、DV-5;team 用 go-zero redis + Lua) |

同进程的**现行理由**(以此为准):

1. 少一条"结果未知"的跨进程边：gather 结果在进程内直接交给 `finishMatch` 清锁并推送,team 与 match 同生共死。拆开后要补调用方生成票号、退票接口、逐跳预算、锁时长回传，仍会留下"先报失败、实际已开局"的窗口(Java 版 M20 残余风险)。
2. 少一个部署单元;共用 BattleIDGen、会话拦截器、`playercontract`。
3. 分协议(独立 `ClientPlayerTeam` service + `TeamNodeService` 注册)保证可撤回：将来拆分时客户端、gate、路由服都不用改。

**已知代价**:共用 zrpc `Timeout=5000`(team 自设 3500ms 预算);TeamNodeService 注册失败、雪花失租、OOM(单 Pod 256Mi)会连带重启匹配与在途开局;发版、扩缩容绑定;改 `AllowCrossZone` 要重启全部 match;match"对 SharedRedis 只读"开了例外(DV-2;另见文首「与 D-2 / D7 的关系」表 cross-zone-matchmaking D2 一行的 2026-10-12 更正:matcher 旧队列迁移也写 SharedRedis)。

**D-2**:team 行改为按数据归属论证(权威数据在全服单实例 SharedRedis、`zone_id` 是数据维度不是部署维度、`AllowCrossZone=true` 时同一队伍跨 zone),`Global=$true` 与"寄宿在 match"无关，将来拆出独立服务 D-2 也不用改。D-2 的 team 行与 D7 同出一源，本文开头的关系表不再把两者当作两条独立依据。

### W.3 扩展路径

1. **计算层已水平扩展**:team 没有进程内状态(权威数据在 Redis,`displayCache` 只活一次请求);路由服随机选 TeamNodeService 实例;match 本身无状态多实例(`deploy/k8s/manifests/go-svc/match.yaml` `replicas: 2`,matcher 每个队列一把 SETNX 锁、不选主)。加 match 副本就是加 team 实例。scene 读队伍数据是事件驱动(进场 / 刷新信号 / 战斗冻结解除),不是每帧读。
2. **独立扩缩容**:同进程做不到(team 随在线人数、matcher 随排队人数)。先用"同镜像分角色部署":team 角色只注册 TeamNodeService、不起 matcher 与结果消费者;match 角色只注册 MatchNodeService。`BattleStarter` 依赖 MatchRedis(票据)、SharedRedis(玩家位置)、BattleIDGen(battle_id)与 scene / battle 节点发现，team 角色同一份 `ServiceContext` 本来就持有这些，整队开战仍是进程内调用，不引入跨进程"结果未知"。**未实现**,需 `main` 加角色开关 + 一份 manifest。
3. **存储才是上限**:SharedRedis 单实例，提交 Lua 同时改队伍记录、投影、多名成员的玩家索引与邀请索引(J-25 禁止集群化),C++ scene 用 hiredis 直读。拆进程不改变这个上限。压测证明不够时要重设存储，候选方向:`AllowCrossZone=false` 时按 zone 分片;或队伍记录按 team_id 加 hash tag 作唯一权威、玩家索引降为可修复的派生索引(§C.6 已有雏形)并改 scene 的读取方式。两者都与拆不拆进程无关。
4. **次序**:先压测(team QPS、SharedRedis ops / CPU、match Pod 内存与 GC,按 AGENTS §6 由 Gemini 执行)→ 计算层瓶颈且与 match 扩容比例明显分化 → 分角色部署;存储瓶颈 → 存储分片设计;只有出现 W.5 的信号才拆独立服务。

### W.4 本次加的护栏(未编译)

- EndMatch 进程内兜底上限不再写死 110s,改为 `endMatchDeadline(lockTTL)`(`go/match/internal/team/store.go`):`StartTeamMatch` 加锁时算一次锁时长，加锁与所有清锁路径(`finishMatch` / `releaseLockInBackground` / `settleUnconfirmedLock`)共用。错配的后果是活性降级(锁多挂到自然过期),不是数据不一致;回归测试 `TestEndMatchDeadlineFollowsLockTTL`(锁 155s 时旧值会提前约 45s 放弃)。
  - **行为变化(接受)**:小队伍的上限变短(2 人锁 74s → 上限 77.2s,原 110s)。锁过期后 EndMatch 本来就只会读到 `EndMatchLockExpired`、不写，清锁无损失;差别只在 `finishMatch` 没清成锁时那次 `pushMatchView` 补推 —— 旧版在锁过期后、110s 前 Redis 恢复还能推到非 STARTING 视图，新版锁过期后 3.2s 内没恢复就不再为补推重试，交给客户端拉取自愈(§G.3)。
  - **不覆盖 Redis 时钟跳变**:锁是否过期按 Redis 时钟判，兜底上限按本地单调时钟计，3.2s 余量只覆盖一轮超时加最大退避。SharedRedis 若发生主从切换到时钟偏慢的节点、且回跳超过余量，EndMatch 可能在 Redis 认为锁仍有效时放弃 —— 仍只影响活性(锁按 Redis 时钟自然过期)。
- `go/match/team_logic_layering_test.go`:断言 `internal/team` 与 `internal/logic` 互不 import(含测试文件)。只拦直接 import;目前没有经中间包的间接路径(两包依赖的 svc / metrics / playercontract 等都不反向引用它们)。
- 仍靠两边测试各钉字面量对齐的隐式耦合:`team.Capacity == logic.kMaxBattleTeamSize == 5`;票据 `team_id` 字段的数据契约。

### W.5 拆分触发信号与预案

任一信号出现、且有指标或事故证据时立项(属架构决策，需用户拍板):

- v2 补位装箱立项(队伍票长期排队、成员一变即撤票,team ↔ match 从一次性调用变成长期同步);
- team 的资源占用、发版频率或扩缩容维度与 match 明显分化;
- team 引发事故，连带匹配、观战或帮会活动开局不可用;
- team 的消费方扩展到 chat / guild 等，成为社交枢纽;
- 需要与 MatchService 不同的 zrpc Timeout / 限流 / 熔断;
- SharedRedis 集群化(J-25)提上日程。

预案要点:`BattleStarter` 改为 MatchInternal RPC,接口形状参照 Java 版 `MatchTeamService`(check / createTickets / releaseTickets / runGather);ticket id 由 team 生成作幂等键;开战锁时长与人数上限由 match 在 check 回包下发(单一事实源);gather 结果回传方式(Kafka 事件 vs 长挂 RPC)待决;team_id 的发号 kind 需拍板(倾向硬切新 kind,灰度期禁止两种进程同时发 team_id,AGENTS §7.1);发布顺序：先发带新内部方法、仍内嵌 team 的 match → 起独立 team → 发去掉 team 的 match;同步更新 Java 仓 `PARITY.md`。

### W.6 跨区组队现状

- `Team.AllowCrossZone` 默认 false(`go/match/etc/match_service.yaml`)。打开后(改 yaml + 重启全部 match):组队、视图、整队开战支持跨区(匹配池全局,gather 按成员位置定位 zone / node);场景跟随**不**支持(DV-6 只在同 zone、同 scene 节点);在线目录邀请只列同区玩家(PROGRESS 2026-09-28)。
- 跨区形态的 robot team-smoke 至今没有运行证据。

### W.7 验证现状

- Go:PROGRESS 2026-10-10 记录 `go/match` 在 `21d5b25120` 之上 build / vet / test 通过(工作树 `E:\work\xuanming-server-mmo-wt-pvematch`,本机不存在该路径，该提交在本仓也不可达，未留日志),所以 xuanming-port-feasibility §12.3"全部未编译、未测试"对当时的 Go 部分已过期。**该证据早于 10-12 本次改动,当前工作区的 `go/match` 未编译**。
- 没有运行证据:C++ `player_team.cpp`(10-10 主干 scene 因装备生成前置缺失报 110 errors)、robot team-smoke 两种形态、带 `-race` 的并发 fuzz、K8s 上 TeamNodeService 可达性。
- 未核验的旁支风险:K8s MatchRedis 为 `volatile-lru`(`deploy/k8s/manifests/infra/redis-match-cluster.yaml`),内存紧张时可能淘汰带 TTL 的 matched 票。

## 全球SQL权威与整队补位（2026-10-21，源码实现中，未生成/编译/测试）

用户明确要求所有非战斗逻辑全球同服、多副本水平扩展、强一致，Redis历史快照不得恢复队长、名单、邀请或开战授权。本节替代上文SharedRedis作为组队唯一真源及全球模式不支持补位的旧结论；旧Redis适配仅用于显式旧兼容模式，不导入全球SQL。

全球模式复用现有`Store.Mutate/ReadFree/ReadMembers/CommitMatchLock/EndMatch`接缝与`Apply`纯规则，实际持久化进入同一TiDB事务域。`team_authority`永存私有原件、version与解散墓碑；`team_membership`永存离队后的`team_id=0`和递增epoch。邀请、申请索引在名册事务内同步，原账号/owner_revision只放服务端`TeamAuthorityData`，不进入TeamView或公开昵称。读路径采用显式REPEATABLE READ一致快照；索引指向缺记录或缺成员是完整性故障，不依据缓存缺失删成员、重建队伍或重置epoch。

建队、申请、审批、邀请、应答、离队、踢人、转让、解散的客户端请求新增稳定UUID `request_id`。首次业务结果与`team_action_receipt`同事务提交，键为原actor+UUID两段整数，绑定原owner、操作种类与确定性请求原字节；重投不能刷新邀请TTL、重新发team_id或把旧成功变成新操作。原响应持久核心不保存在线/战斗显示态，回包时重新装饰。StartTeamMatch沿用已有UUID，由原launch承担永久意图与终态，不以gate调用序号替代玩家意图。

**回给客户端的结果以提交为准（2026-12-22 修，未编译、未运行）。** 原来事务里一写好回执，就把它记成「已完成的结果」；`COMMIT` 失败时，上层看到有结果就照样回成功：客户端以为进了队，库里什么都没有。现在回执先放在 `MutateResult` 里，`mutateOnce` 等 `COMMIT` 成功了才交出去。提交失败按错误回，客户端拿同一个 `request_id` 再来：已经落库的回原结果，没落库的重做一遍。结局未知也走这条路，不用猜。用例 `TestTeamTiDBUncommittedMutationLeavesNoReceipt`（真库）。通用规则写在[断线重连总览](infra-reconnect-overview.md) §1.11「新写会整笔重跑的事务」。

会写队伍zone原件、名册或launch的完整事务先预读全参与者`player_route(home_zone,rev)`，按`(home_zone,pid%64)`去重并排序，以中性ODKU确保既有`zone_merge_fence`片，再同序加锁、拒绝仍有效或畸形围栏，随后按`(route_shard,player_id)`锁原route并核home/rev/frozen，最后才按uint64升序锁全部原角色P。缺route、目录换主、角色冻结、路由冻结或不可写均拒绝；不得持P后追加fence或参与者。所有新增申请/邀请使用新意图的原actor与锁内新对端，消费旧consent必须核双方原件，不能从当前目录替旧owner补权。

`team_launch`既是直接开战原件，也是补位队伍的完整queue unit。它保存原actor、UUID、原Team版本、队长/显式join_seq名单、token、原owner、显式roster_order及稳定个人票、原Start请求、zones和SQL入队时间。提交允许当前Team版本大于等于原版本，但必须逐项核队长、完整名册、join_seq、原owner及token；仅申请/邀请变化不使有效队伍永久饿死。形成中或结果UNKNOWN的token为持久锁（`match_lock_expire_at_ms=0`），不能按旧TTL释放成员。

完整队伍与全员SQL queued票同事务可见。队伍票固定入队时签名profile，网络探测允许刷新独立profile，不能单独改其中一名队员的queued票；任一原测量过期即整单安全撤队，重新探测后由新的Start UUID入队。机房投影`team_launch_region`、`match_ticket_region`已于2026-11-05随按池撮合退役（[global-match-hierarchical-pools.md](global-match-hierarchical-pools.md) §6）：撮合按池直接读`team_launch`的池索引与单排票的池索引，整队可放置的机房由撮合按全员都在硬延迟内、取成员中最大RTT现算，只有全员首选同一机房才有共同本区；单排页只读`team_id=0`的票，整队成员不会被单排候选拆走。

全球PVE_TEAM由一个装箱流程统一处理单排size1和完整队伍size2..5。单排、队伍分别用索引keyset公平锚点，每轮合并至多32个实际尝试项；region/lane/size资格在SQL LIMIT前过滤，每size桶至多5个unit，用最多5人的精确装箱，复杂度与内存由32锚点、16机房、5个size桶和容量5约束，不逐锚点扫描全队列。轮次预算3秒，本区阶段至多1秒，余下时间只对本区完整尝试过的锚点扩区；单个未知/无解项也推进调度游标，后续完整轮次重访。跨区必须逐人等满原等待；该围栏与失败是否重排是两件独立规则。首轮候选投影以固定高水位有界修复完成后才开放跨区，新入队不会无限延长尾界。

`Team.AllowCrossZone=false`约束最终组成的完整队伍，全员必须同一角色home；不能把两支各自同home、相互home不同的小队组合成跨home队伍。两种region投影均保存原home，并提供带home等值前缀的本区/跨机房索引，资格在LIMIT之前过滤；允许跨home时继续使用无home索引。完整混合unit只有显式允许跨home时投影home=0，缺原home始终报错。home与物理机房是两种维度：同home仍须逐人满足硬延迟及跨机房等待。初次launch、直接满队成局和补位提交均用永久launch.zones及已锁SQL player_route.home_zone复核，不能从当前home替旧原件补权。已有跨home名册可以保留，false下不能据此新开跨home对局。该规则在同SQL策略指纹准入后固定，变更须停全部副本受控调整，禁止滚动混用不同策略。

成局事务遵守完整route/fence前缀、全P、观战占用、全Team、原launch、全票、formation的锁序，原名单/owner/profile/等待在提交点再次核验，全员一次占用，任一条件失败全部回滚。名册或队长变化在同事务撤销queued原unit；已成局不拆队。成员主动撤队竞争同一Team/launch/全票事务，旧请求或旧票不能取消新unit。

保留参战前自动退出观战：首次Start在完整原P下捕获原watch列表、将这些原op置取消中，与已授权Team/launch原件同事务提交；重试与后台只发送这些固定原op/实例/截止的Remove。只有原Remove关闭正证明落永久history，才进入整队队列或直接成局，不使用Redis标记和TTL猜测关闭。有退出待办时，不足队伍也先持prepared名册锁；`team_launch_role`让新Watch不能穿过退出确认到queued提交的间隙。后来新watch不会被旧Start重新捕获或清退，旧Start取消后原退出清理仍可沿原op收尾。

同一互斥契约覆盖单排与活动/挑战直接开战：单排原Join与Direct原件首次提交时预占非空state0票，保存原owner、profile、UUID和观战退出对象。非空0不是空占位，所有入场预检与NativeFence都继续视为占用；明确原退出关闭后才原票完成，过期也必须先封原退出才能取消预占。Direct另固定整份formation/原ticket组，接受挑战先进入已接受待退出4，完成占票与formation时才进入2，安全终止为5；拒战3不能翻为接受。单排和Direct后台各自使用固定高水位、keyset页8、两个在途许可及3秒预算，旧UNKNOWN继续游标，持续新输入不延长本轮尾界。

prepared、queued、forming和idle维护各自独立预算与keyset游标（2026-12-13 起没有「已建房」这一轮，原因见本段后半）。prepared只沿持久原件恢复；UNKNOWN保留；真实formation 4或5才解名册锁。完整补位unit在原formation明确5后，同事务核全员原票、owner、profile有效性，整单恢复queued、交集候选与SQL当前时刻加1秒的not_before；保留原UUID、原票、profile和最早enqueue，不能逐人拆队。原测量已过期则整单关闭，直接满队开战失败仍关闭，混合局单排沿普通规则重排。formation 4（建房成功）时，解名册锁的同一事务把launch及玩家反查索引直接关成5，之后挡住每名成员的只有他自己的票（2026-12-13 修订。原文是「已建房还须等全部原ready票被真实结算/原房间证明的终态CAS释放，才能将launch及玩家反查索引一起4→5，队伍解散后仍能沿原launch收尾」；等齐全员结算会让一名不再上线的队友永远挡住其他人，分析见 [cross-zone-matchmaking.md](cross-zone-matchmaking.md) 文末「2026-12-13：建房成功就关整队单，上一局的票当场释放」）。24小时idle到期经同P、Team和成员墓碑事务解散；持久形成锁不按idle时间清除。

场景读取经内部`TeamAuthority.ReadMembership`，使用完整已登记SQL `RoleAdmissionIdentity`与scene HMAC，禁止客户端metadata；同P核owner_revision、原generation/instance未closed和完整身份（含E），响应签名绑定原请求摘要。它不拼造缺gate UUID/incarnation的客户端会话，也不接受Redis成员缓存作授权。

本批新增回归源码覆盖原UUID ACK未知后重放、离队重启墓碑、旧邀请换主拒绝、并发接受唯一成员、3+2整队占用与跨区逐人等待、UNKNOWN持久锁、成员整单撤队与迟到旧请求、merge围栏/route冻结、场景原admission与签名响应、精确装箱/硬延迟/过期，以及其它home早候选超过LIMIT时仍可找到合法晚单排/整队、最终跨home提交拒绝和排队后route变化拒绝。尚未运行；正式proto生成、Go/Java/C++编译、真实TiDB并发验收及双区联机证据由后续集中验收产生。
