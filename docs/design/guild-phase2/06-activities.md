> ## 决策覆盖(2026-09-17,效力高于本节正文与 90 清单)
>
> **U1 = 本节默认**(个人次数按游戏日;帮会级进度按活动档期),正文不改。
>
> **U2 = 阵亡也得奖**,正文按"阵亡不得奖"写,以下替换:
>
> 1. §6.29 第 4 步(与 part8 同名小节)的候选集合改为 `candidates = team_index == 0 的玩家 − fled_player_ids`,**不再减 `dead_player_ids`**;§6.17.3、§6.20 同步。
> 2. `BattleResultEvent.dead_player_ids = 11` 与 C++ 回显**保留**(用于统计与日后回退),只是不参与过滤;B6b-srv1 的实现不变。
> 3. 测试口径改为:`TestTrialCandidates` 期望"team 0 − 逃跑"(阵亡者仍在候选,升序去重);T13 改为"逃跑不在候选、阵亡在候选";§6.44 冒烟断言同步。
> 4. 其余过滤条件不变:结算时已不在帮、当日次数已满的仍然不发。

> ## 落码状态(2026-10-08)
>
> **B6b-srv2(同道历练的 guild 侧)已落码,未编译、未 proto-gen、未跑测试,待 Gemini 验证。**
> 第 7、8 部分(§6.22–§6.35)写于死锁修复之前,与代码不同的地方都就地加了"2026-10-08 落码修正";§6.40、§6.41、§6.45、§6.46、§6.49 同样各有一段。
> 冲突时的效力顺序不变:README §2 / §3 > 上面的决策覆盖 > 92-handoff §12.2 / §12.4 > 90-consistency > 本文件正文;落码修正与代码注释优先于它所在小节的正文。
> 运维要点(结果消费卡住、毒消息、EXPIRED 局、待入队积压、人工补发、部署顺序)在 §6.35a;验证命令在 §6.46 的 B6b-srv2。
>
> **2026-10-08 评审修复(同样未编译、未跑测试)**,三处,细节在所指小节的落码修正里:
> 1. 结果消费卡住时的**影响面订正**:停的是那个 guild 副本分到的**全部分区**,不是"只卡所在分区"(消费是单协程串行的;消费行为没改,订正的是代码注释与重调日志的文案、§6.28 第 8 点、§6.34 T6 / T16、§6.35a 场景一与告警、§6.49 第 33 项,并补一条钉住现状的用例)。
> 2. 结算入口加**终态预读**:对局行已是 SETTLED 就直接销账回 Duplicate,排在构建奖励、发号、合服闸门之前(§6.29 第 10 点)。它让 §6.35a 的"做法 A"对几乎所有原因都有效,battle 的重发副本也不再能重新卡住消费;"做法 B"按"同一局至多 31 份副本"重写。巡检器按记录结算时逐局兜 panic(§6.33 第 8 点)。
> 3. `MatchRpc.Timeout` 的启动校验下限从"大于 0"提到 **300ms**(§6.22 第 3 点):更小的值历练显示开放、每次开战必回服务繁忙。

# S6 帮会活动(B6a/B6b)
> 本节由 11 个分部合并而成(原分部名保留在小标题里),另附对抗评审处理记录。

<!-- s6_activities_part1.md -->

# S6 帮会活动(批次 B6a 元宵灯会 / 中秋团圆,B6b 同道历练)— 第 1 部分:结论、现状、配表、规则函数

> 状态:设计稿(2026-09-16 按对抗评审修订,修订记录见 `s6_activities_review.md`),未落码、未编译,待 Gemini 验证。遵守 `00_contract.md`;行号是 2026-09-16 的核对值。并行会话(组队、聚宝斋、聊天、属性)正在改同一个工作树,落码前按函数名重新定位。
> 依赖:B1(库与锁序)、B2(推送 `GuildNotifier`/`l.notify`、合服闸门、`GuildRule` 表、客户端 `RefreshQueued`/`DrainQueued`)、B4a/B4b(资产通道)、B5(`guild_member.contribution_*`、`guild.funds`、`guild_asset_op`/`guild_daily_counter` 表、`assetop.Loop`、`withSyncDelivery`、`go/shared/gameday`)。
> **开工前须用户拍板两件事**(第 11 部分 U1、U2):"当期"的含义;历练阵亡者是否得奖。本稿按推荐默认写。

## 6.0 结论(先读这段)

- **一句话**:三个活动都是 go/guild 里的 RPC,玩家只在帮会界面点按钮,不需要地图交互(用户决策 3)。开放与否由配表 `GuildActivity` 决定。
- **两种周期**(类比:个人打卡按"天",帮会集体目标按"这一届活动"):
  1. **个人次数**一律按**游戏日**(`gameday.DayKey`,UTC+8 每天 05:00 重置)。
  2. **帮会进度**(灯会点灯数、团圆锁存、资金只发一次)按**档期**:`GuildPeriodKey(row, now)` = 该行 `start_at_ms` 那天的 DayKey;`0/0` 常开行(仅开发)退化为当天 DayKey。历练的"每日计资金胜场上限"仍按游戏日。见 U1。
- **元宵灯会** `LightGuildLantern`:成员每游戏日点灯 `daily_limit` 次(默认 1),每次立即得 `personal_contribution` 帮贡。全帮本档期点灯人次达到 `guild_threshold` 时,帮会**本档期只得一次** `guild_funds`。
- **中秋团圆** `ClaimGuildReunion`:领奖那一刻批量查帮会成员在线状态,数"在线且入帮满 N 小时"的人数。达到阈值后本档期进度**锁存**,之后每人每游戏日领一次(帮贡 + 物品),不必再凑人。
- **同道历练**:改为**邀请确认制**(评审阻断项)。
  1. `StartGuildTrial` 只建一个 Redis 待确认房间(TTL 30s),推送给被选中的人;
  2. 每个被邀请人调新增的 `RespondGuildTrialInvite{lobby_id, accept}`;任何人拒绝或超时,房间解散;
  3. 全员同意的那次调用里,guild 复核后调 match 内部服务 `MatchInternal.StartActivityBattle`,拿到 battle_id 并登记 `guild_trial_battle`;
  4. 结果:~~battle 先把带活动上下文的 `BattleResultEvent` 落到 SharedRedis `battle:activity_result:{battle_id}` 再发 Kafka,未销账就重发;guild 消费组 `guild-trial` 结算后删键销账~~ **2026-10-30 更正:battle 把终局提交 match SQL,match 的发件箱投 Kafka(至少一次);guild 消费组 `guild-trial` 结算,不再有结果记录要销账**;guild 巡检器读 match 的 `match_battle_completion` 兜底"事件丢失"。
- **奖励三类**:
  1. 帮贡:更新 `guild_member`,与计数同一事务;
  2. 帮会资金:更新 `guild.funds`,同一事务;
  3. 物品:`reward_id` → `AssetBundle`,同一事务插 `guild_asset_op`(kind=ACTIVITY_REWARD、流 GUILD_CREDIT、`deadline_ms=0` 永不中止)。**背包满保持 PENDING,腾出空间后自动到账**;历练结算时某人待发行已满 16 条,物品转存 `guild_trial_reward_owed`,由后台循环等有空位再入队,**绝不跳过**。
- **防刷**:
  1. 个人计数挂在玩家上,键 `(player_id, 3, activity_id, DayKey)`,换帮不重置;
  2. 三个活动都要求"入帮满 `GuildRule.activity_join_min_hours` 小时",团圆只数满足该条件的在线成员;
  3. 历练逃跑者、(默认)阵亡者不得奖;
  4. 历练必须被邀请人亲自同意;每个发起人两次建房至少间隔 `trial_invite_cooldown_seconds`;每人同时只能在一个有效房间里。
- **与组队会话的关系**:不复用 `StartTeamMatch`(以队伍为单位、gather 异步不回 battle_id、尚未落码)。组队落码后,可让"队长发起、名单取当前队伍"直接走本 RPC(第 5 部分 6.15)。

## 6.1 已核验的现状

| 事实 | 出处 |
|---|---|
| guild 已加载全部配表,可读 Reward/Dungeon 的 Go 绑定 | `go/guild/internal/svc/servicecontext.go:43`;`go/shared/generated/table/reward_table.go:88` |
| guild 全局 Redis 是单节点 `*redis.Client`;另有 `PlayerLocatorRedisClient`(会话、位置、`battle:lock` 所在的 SharedRedis) | `servicecontext.go:24-25`;`go/match/internal/config/config.go:19` |
| `OnlineStatusResolver.BatchResolve` 只返回在线者,MGET 出错时吞错当全离线 | `go/guild/internal/logic/online_status_resolver.go:25-74` |
| `DefaultHomeZoneLookupTimeout = 1500ms` | `go/guild/internal/logic/home_zone.go:28` |
| 客户端任何传输错误都置 `RequiresReconnect`,须重登才能再用帮会界面 | `mmorpg-client/Assets/Scripts/Game/Guild/GuildClient.cs:199-206` |
| `Request` 在 Busy 时直接 return;`Toggle` 先 `Show()` 再 `Refresh()` | `GuildClient.cs:189`;`GuildUiRoot.cs:102-113` |
| match 无方法白名单,`MatchService` 整体是客户端协议;`sessionInterceptor` 不校验调用方 | `proto/match/match_service.proto:17-18`;`go/match/match_service.go:169-190` |
| 内部服务分文件、不标客户端选项的先例 | `proto/trade/trade_admin.proto:13-18,43-45` |
| gather 第 1 步生成 battle_id;先 `stopWatchingIfAny` 再逐人 PrepareBattle 冻结 | `go/match/internal/logic/gather.go:130-136,160-166,212-221` |
| battle `SendBattleResultEvent` 发送失败只打 LOG_ERROR;个人结算走 R07 发件箱(先落 Redis、后投递、未销账重投) | `cpp/nodes/battle/logic/battle_room_manager.cpp:287-296,1056-1061,1406-1600` |
| 引擎只给"未逃跑且存活"的 team 0 玩家发经验金币;`BattleSettlementData` 有 `is_dead`、`fled` | `cpp/libs/services/battle/system/turn_battle_engine.cpp:1369-1370,1388-1389` |
| `BattleResultEvent` 字段 1–8;topic `match-results`,key=battle_id | `proto/contracts/kafka/match_event.proto` |
| 消费者模板:EnsureTopics、`CommitInterval: 0`、`FirstOffset`;保留 7 天 | `go/match/internal/kafka/result_consumer.go:47-117` |
| 本地 `go_services.ps1 -Zone N` 只给**带双引号**的 `GroupID: "…"` 加 `_zN` | `tools/scripts/go_services.ps1:381-388` |
| 导表 FK 列值 0 / -1 / 空视为"无引用"跳过 | `tools/data_table_exporter/core/foreign_key.py:13` |
| 内部调用 HMAC 验签先例 `callerauth`(login 私有包,他服不可 import) | `go/login/internal/logic/pkg/callerauth/` |
| 客户端活动页是 `RenderUnavailable` 占位;`Page` 属性、`Modal()`/`CloseModal()` 可复用 | `GuildWindow.cs:86-93,133-134,288,363-381` |

## 6.2 配表

### 6.2.1 `data/schema/guildactivity_table.proto`(新建)

```proto
syntax = "proto3";

// GuildActivity 表的权威 schema。源表 data/GuildActivity.xlsx。设计:docs/design/guild-phase2.md §6。
// 时间为 UTC Unix 毫秒,开放区间 [start_at_ms, end_at_ms);两者都为 0 = 常开(仅供开发,上线前填真实档期)。
// 个人次数按游戏日;帮会进度按档期(start_at_ms 当天的游戏日键)。同 type 的启用行时间窗不得重叠。

package mmorpg.cfgtable.v1;

import "cfg_options.proto";

message GuildActivityTable {
  option (cfg_sheet)       = "GuildActivity";
  option (cfg_source_file) = "GuildActivity.xlsx";
  option (cfg_primary_key) = "id";

  uint32 id = 1;
  string name = 2;                 // 界面显示名
  uint32 type = 3;                 // 1 元宵灯会 / 2 中秋团圆 / 3 同道历练
  bool enabled = 4;                // false = 关闭(界面显示"未开放")
  uint64 start_at_ms = 5;
  uint64 end_at_ms = 6;
  uint32 min_guild_level = 7;      // 帮会等级下限(GuildLevel.id)
  uint64 personal_contribution = 8;// 每次参与(点灯 / 领奖 / 历练胜利)个人所得帮贡
  uint64 guild_funds = 9;          // 灯会、团圆 = 本档期达阈值时发一次;历练 = 每个计资金的胜场发一次
  uint32 guild_threshold = 10;     // 灯会:本档期点灯人次阈值;团圆:同时在线人数阈值(0 = 用 GuildRule 兜底);历练:每游戏日计资金胜场上限
  uint32 reward_id = 11 [(cfg_fk) = "Reward"];   // 物品奖励,0 = 无
  uint32 dungeon_id = 12 [(cfg_fk) = "Dungeon"]; // 仅历练:DungeonTable id(= battle_config_id);其它填 0
  uint32 team_size_min = 13;       // 仅历练:含发起人的人数范围;其它填 0
  uint32 team_size_max = 14;
  uint32 daily_limit = 15;         // 每人每游戏日可参与(得奖)次数
}
```

### 6.2.2 默认行 `data/GuildActivity.xlsx`(开发值:常开,阈值按 4 个 robot 能达成来取)

| id | name | type | enabled | start_at_ms | end_at_ms | min_guild_level | personal_contribution | guild_funds | guild_threshold | reward_id | dungeon_id | team_size_min | team_size_max | daily_limit |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | 元宵灯会 | 1 | TRUE | 0 | 0 | 1 | 20 | 500 | 3 | 0 | 0 | 0 | 0 | 1 |
| 2 | 中秋团圆 | 2 | TRUE | 0 | 0 | 1 | 30 | 0 | 3 | 1 | 0 | 0 | 0 | 1 |
| 3 | 同道历练 | 3 | TRUE | 0 | 0 | 1 | 50 | 300 | 3 | 2 | 1 | 2 | 5 | 2 |

- 团圆 `guild_funds=0`:用户决策 3 只给团圆设个人奖;代码支持填正数。
- **上线前改值清单**(写进 guild-phase2.md,本批不改):start/end 填节庆档期;灯会阈值 20、团圆阈值 10;`activity_join_min_hours` 24;资金数额与 B5 `GuildLevel.upgrade_cost_funds` 一起定。

### 6.2.3 `GuildRule` 追加三列(契约偏差 1、2)

`data/schema/guildrule_table.proto` 在末尾依次追加(字段号顺延):

| 列 | 类型 | 默认行 id=1 | 注释 / 校验 |
|---|---|---|---|
| `activity_join_min_hours` | uint32 | **0**(开发值) | 参与活动、计入团圆在线人数所需最短入帮时长;≤ 720 |
| `trial_invite_ttl_seconds` | uint32 | **30** | 历练邀请房间有效期;10–120 |
| `trial_invite_cooldown_seconds` | uint32 | **10** | 同一发起人两次成功建房的最小间隔;0–600 |

契约列 `reunion_min_online_members` 默认 **3**;B2 已建表且值不同时以 B2 为准。

### 6.2.4 guild 启动期校验(fail-closed)

`go/guild/internal/activity/config.go`:`func ValidateTables() error` 取表后调纯函数 `validateRows(rows []*pb.GuildActivityTable, rule *pb.GuildRuleTable) error`;在 `guild.go` 的 `svc.NewServiceContext` 之后调用,出错 `logx.Must`,拒绝启动。错误信息必须含表名与行 id。检查项:

1. `GuildRule` 行 id=1 存在,三列在 6.2.3 范围内。
2. 每行:`type ∈ {1,2,3}`,`name` 非空,`daily_limit ≥ 1`;`start_at_ms`、`end_at_ms` 同为 0 或 `end > start`,且二者 ≤ `math.MaxInt64`。
3. `reward_id != 0`:Reward 行存在,`BuildRewardBundle` 非空、每项 `count ≥ 1`、物品种类 ≤ 16(S4 Credit 上限)。
4. type 1:`guild_threshold ≥ 1`,`dungeon_id`、`team_size_*` 为 0。
5. type 2:`guild_threshold` 与 `reunion_min_online_members` 至少一个 ≥ 1。
6. type 3:`dungeon_id != 0` 且 Dungeon 行存在;`2 ≤ team_size_min ≤ team_size_max ≤ 5`;`guild_threshold ≥ 1`。
7. **同 type 且 enabled 的行,时间窗 `[start,end)` 两两不重叠**;`0/0` 视为全时段,与同类型任何其它启用行都算重叠。

## 6.3 规则纯函数(`go/guild/internal/activity/rules.go`,不依赖 DB/Redis)

```go
type State uint8 // 与 proto GuildActivityState 数值一致
const ( StateDisabled State = 1; StateUpcoming State = 2; StateOpen State = 3; StateEnded State = 4 )

func StateOf(row *pb.GuildActivityTable, nowMs uint64) State
//   !enabled → Disabled;start==0&&end==0 → Open;now<start → Upcoming;now>=end → Ended;否则 Open

func DayKey(now time.Time) uint32 { return gameday.DayKey(now) }            // 个人次数键
func GuildPeriodKey(row *pb.GuildActivityTable, now time.Time) uint32
//   type==3 → gameday.DayKey(now)(每日计资金胜场上限)
//   start==0&&end==0 → gameday.DayKey(now)
//   否则 → gameday.DayKey(time.UnixMilli(int64(row.StartAtMs)))
//   (U1 若选"期=游戏日":函数体改为恒 return gameday.DayKey(now),其余代码不动)
func NextResetMs(now time.Time) uint64 { return uint64(gameday.NextDailyReset(now).UnixMilli()) } // 复用 B5,不新增 API

func SelectVisible(rows []*pb.GuildActivityTable, nowMs uint64) []*pb.GuildActivityTable
//   type 1..3 各取一行:Open 中 id 最小;否则 Upcoming 中 start 最小;否则 id 最小;该类型无行则跳过
func PickForWrite(rows []*pb.GuildActivityTable, typ uint32, reqID uint32, nowMs uint64) (*pb.GuildActivityTable, bool)
//   = SelectVisible 给该 type 选出的行;行不存在、id != reqID、或状态不是 Open → false(写 RPC 回 NotOpen)

func JoinedLongEnough(joinTimeMs uint64, nowMs uint64, minHours uint32) bool
//   minHours==0 → true;joinTimeMs==0 → false;joinTimeMs+minHours*3_600_000 <= nowMs

func ReunionThreshold(row *pb.GuildActivityTable, rule *pb.GuildRuleTable) uint32
func BuildRewardBundle(rewardID uint32) (*assetpb.AssetBundle, error)
//   0 → (nil,nil);行不存在 → error;按 item_id 合并 count(跳过 0),升序输出;合并为空 → (nil,nil);单项超 uint32 → error
func RewardItems(b *assetpb.AssetBundle) []*pb.GuildRewardItem   // 视图用,转 GuildRewardItem

func BlockedTip(in BlockInput) uint32   // 按固定优先级返回第一个不满足项;0 = 可参与
type BlockInput struct {
    State State; GuildLevel, MinLevel uint32; Joined bool
    Used, DailyLimit uint32
    Type uint32; ThresholdReached bool; Progress, Threshold uint32
}
//   State!=Open → ActivityNotOpen;GuildLevel<MinLevel → ActivityLevelTooLow;!Joined → ActivityJoinTooRecent;
//   Used>=DailyLimit → ActivityAlreadyClaimed;Type==2 && !ThresholdReached && Progress<Threshold → ThresholdNotReached;否则 0
```

**时钟**:`now` 取 guild 进程墙钟,一次请求只取一次。多实例 NTP 偏差 ≤1s 时,只是 05:00 重置早晚不到 1 秒;同一 DayKey 的上限不变。
**历练跨日**:结算用**确认开战时**写进上下文的 `period_key`/`guild_period_key`,不用结算时刻。

<!-- s6_activities_part2.md -->

# S6 帮会活动 — 第 2 部分:协议 `guild.proto` 与表 `guild_db.proto`

## 6.4 `proto/guild/guild.proto` 追加(B6a 一次加齐五个 RPC)

message id 由 proto-gen 顺延分配。五个 RPC 在 B6a **一起**加入,客户端、网关、MessageLimiter 只需处理一次;`StartGuildTrial`、`RespondGuildTrialInvite` 在 B6b 落地前固定回 `kGuildActivityNotOpen`(第 3 部分 6.6 末尾)。**不 import `asset_op.proto`**:奖励物品用本文件自定义的 `GuildRewardItem`,避免把内部资产通道 schema 带进客户端包。

```proto
enum GuildActivityType {
  GUILD_ACTIVITY_TYPE_UNSPECIFIED = 0;
  GUILD_ACTIVITY_TYPE_LANTERN = 1;   // 元宵灯会
  GUILD_ACTIVITY_TYPE_REUNION = 2;   // 中秋团圆
  GUILD_ACTIVITY_TYPE_TRIAL = 3;     // 同道历练
}

enum GuildActivityState {
  GUILD_ACTIVITY_STATE_UNSPECIFIED = 0;
  GUILD_ACTIVITY_STATE_DISABLED = 1;
  GUILD_ACTIVITY_STATE_UPCOMING = 2;
  GUILD_ACTIVITY_STATE_OPEN = 3;
  GUILD_ACTIVITY_STATE_ENDED = 4;
}

enum GuildTrialLobbyState {
  GUILD_TRIAL_LOBBY_STATE_UNSPECIFIED = 0;
  GUILD_TRIAL_LOBBY_STATE_PENDING = 1;     // 等待被邀请人确认
  GUILD_TRIAL_LOBBY_STATE_LAUNCHING = 2;   // 全员已同意,正在开战(≤5s)
  GUILD_TRIAL_LOBBY_STATE_LAUNCHED = 3;    // 已开战,battle_id 有效
  GUILD_TRIAL_LOBBY_STATE_ENDED = 4;       // 已解散(拒绝 / 超时 / 开战失败),原因见 end_tip_id
}

message GuildRewardItem {
  uint32 item_id = 1;
  uint32 count = 2;
}

message GuildTrialLobbyView {
  uint64 lobby_id = 1;
  uint64 initiator_player_id = 2;
  repeated uint64 member_player_ids = 3;     // 含发起人,发起人在首位
  repeated uint64 accepted_player_ids = 4;   // 已同意者(发起人建房即同意)
  GuildTrialLobbyState state = 5;            // 服务端已按 expire/launch 截止时刻折算成有效状态
  uint64 expire_at_ms = 6;                   // PENDING 截止时刻
  uint64 battle_id = 7;                      // LAUNCHED 时非 0
  uint32 end_tip_id = 8;                     // ENDED 原因:GuildTrialInviteDeclined / GuildTrialInviteExpired / GuildTrialTeamInvalid / GuildTrialServiceBusy / GuildActivityAlreadyClaimed / GuildActivityNotOpen
  repeated string end_parameters = 9;        // 原因 tip 的参数
}

message GuildActivityView {
  uint32 activity_id = 1;
  GuildActivityType type = 2;
  string name = 3;
  GuildActivityState state = 4;
  uint64 start_at_ms = 5;              // 0/0 = 常开
  uint64 end_at_ms = 6;
  uint32 min_guild_level = 7;
  uint32 period_key = 8;               // 当前游戏日 YYYYMMDD(个人次数键)
  uint64 next_reset_ms = 9;            // 下一次 05:00(UTC+8)
  uint64 server_time_ms = 10;
  uint64 personal_contribution = 11;
  uint64 guild_funds = 12;
  uint32 guild_threshold = 13;         // 团圆为生效值(已套 GuildRule 兜底);历练为每日计资金胜场上限
  repeated GuildRewardItem reward_items = 14;
  uint32 daily_limit = 15;
  uint32 my_used_count = 16;           // 本人本游戏日已参与(得奖)次数
  uint32 progress = 17;                // 灯会:本档期点灯人次;团圆:锁存前为当前合格在线人数,锁存后为 0;历练:今日已计资金胜场
  bool threshold_reached = 18;         // 灯会 / 团圆:本档期已达阈值(已锁存)
  bool funds_granted = 19;             // 灯会 / 团圆:本档期资金已发
  uint32 blocked_tip_id = 20;          // 0 = 本人现在可参与(不含在线、战斗等瞬时条件)
  uint32 dungeon_id = 21;
  uint32 team_size_min = 22;
  uint32 team_size_max = 23;
  uint64 my_trial_battle_id = 24;      // 本人当前 battle:lock 指向的、仍为 STARTED 的历练对局;0 = 无
  uint32 my_pending_reward_count = 25; // 本人本活动仍在发放中的物品奖励数(PENDING op 行 + 待入队行)
  uint32 my_pending_reason_tip_id = 26;// 最早一条 PENDING 行的 last_reason(27001 背包满等);0 = 正常排队
  uint32 my_last_reward_reject_tip_id = 27; // 近 24h 最近一次永久拒绝(封禁 / 非法包)的原因;0 = 无
  uint32 join_min_hours = 28;
  uint32 guild_period_key = 29;        // 帮会进度键(档期键;历练为游戏日)
  GuildTrialLobbyView trial_lobby = 30;// 仅历练:本人所在、属于本活动的房间;无则不填
}

message GetGuildActivitiesRequest {}
message GetGuildActivitiesResponse {
  TipInfoMessage error_message = 1;
  repeated GuildActivityView activities = 2;   // 每种类型至多一条,按 type 升序
}
message LightGuildLanternRequest  { uint32 activity_id = 1; }
message LightGuildLanternResponse { TipInfoMessage error_message = 1; GuildActivityView activity = 2; }
message ClaimGuildReunionRequest  { uint32 activity_id = 1; }
message ClaimGuildReunionResponse { TipInfoMessage error_message = 1; GuildActivityView activity = 2; }
// 建邀请房间(不直接开战);member_player_ids 须含发起人
message StartGuildTrialRequest    { uint32 activity_id = 1; repeated uint64 member_player_ids = 2; }
message StartGuildTrialResponse   { TipInfoMessage error_message = 1; GuildActivityView activity = 2; }
// 被邀请人同意 / 拒绝;发起人 accept=false = 取消房间
message RespondGuildTrialInviteRequest  { uint64 lobby_id = 1; bool accept = 2; }
message RespondGuildTrialInviteResponse { TipInfoMessage error_message = 1; GuildActivityView activity = 2; }

// service GuildService 内追加:
  rpc GetGuildActivities(GetGuildActivitiesRequest) returns (GetGuildActivitiesResponse) {}
  rpc LightGuildLantern(LightGuildLanternRequest) returns (LightGuildLanternResponse) {}
  rpc ClaimGuildReunion(ClaimGuildReunionRequest) returns (ClaimGuildReunionResponse) {}
  rpc StartGuildTrial(StartGuildTrialRequest) returns (StartGuildTrialResponse) {}
  rpc RespondGuildTrialInvite(RespondGuildTrialInviteRequest) returns (RespondGuildTrialInviteResponse) {}
```

- 请求体**不带** player_id,身份一律 `callerOf(ctx, 0)`;无会话 → gRPC **`PermissionDenied`**(与 S5 统一,契约偏差 19)。
- `go/guild/internal/session/session.go` 的 `ClientMethods` 追加五个 `pb.GuildService_*_FullMethodName`;`session_test` 的"每个方法要么在白名单、要么在排除清单"断言随之更新,`NotifyGuildChanged` 仍在排除清单。
- `go/guild/internal/server/guild_server.go` 每个 RPC 一行委托。
- 写 RPC 成功只回活动视图;帮贡、资金变了由客户端排队拉 GuildInfo(第 9 部分)。

## 6.5 `proto/guild/guild_db.proto` 追加(S1 修订后由 S6 自行定义)

写法照 S1 §5(`OptionTableName`/`OptionPrimaryKey`/`OptionIndex`、TiDB 三项、`Record` 后缀、枚举值带前缀);新表在 `go/guild/internal/data/tables.go` 的 `Tables()` 追加。**B6a** 加 `GuildActivityProgressRecord`;**B6b** 加其余两张表与两个枚举。

```proto
// ---- B6a ----
message GuildActivityProgressRecord {
  option(OptionTableName) = "guild_activity_progress";
  option(OptionPrimaryKey) = "guild_id,activity_id,period_key";
  option(OptionTiDBNonclusteredPK) = true;
  option(OptionTiDBShardRowIDBits) = 4;
  option(OptionTiDBPreSplitRegions) = 4;

  uint64 guild_id = 1;
  uint32 activity_id = 2;
  uint32 period_key = 3;             // 帮会期键:activity.GuildPeriodKey
  uint32 progress_count = 4;         // 灯会:点灯人次;历练:已计资金胜场;团圆不用(恒 0)
  uint64 threshold_reached_ms = 5;   // 0 = 未达;非 0 = 首次达成时刻(锁存)
  uint32 funds_granted = 6;          // 0/1:本期资金已发
  uint64 updated_ms = 7;
  // 追加区:从 8 起。
}

// ---- B6b ----
enum GuildTrialBattleState {
  GUILD_TRIAL_BATTLE_STATE_UNSPECIFIED = 0;
  GUILD_TRIAL_BATTLE_STATE_STARTED = 1;   // 已开战、未结算
  GUILD_TRIAL_BATTLE_STATE_SETTLED = 2;   // 已结算(终态;幂等闸门)
  GUILD_TRIAL_BATTLE_STATE_EXPIRED = 3;   // 巡检判定无结果(gather 失败 / 战斗作废);迟到的结果仍可把它结算成 SETTLED
}

enum GuildTrialSettleResult {
  GUILD_TRIAL_SETTLE_RESULT_UNSPECIFIED = 0;
  GUILD_TRIAL_SETTLE_RESULT_WIN = 1;
  GUILD_TRIAL_SETTLE_RESULT_LOSS = 2;          // 失败 / 平局
  GUILD_TRIAL_SETTLE_RESULT_GUILD_GONE = 3;
  GUILD_TRIAL_SETTLE_RESULT_CONFIG_MISSING = 4;// 活动行被删或类型不符,不发奖
  GUILD_TRIAL_SETTLE_RESULT_POISON = 5;        // 确定性失败(溢出 / 奖励包构建失败),不发奖,人工审计
}

message GuildTrialBattleRecord {
  option(OptionTableName) = "guild_trial_battle";
  option(OptionPrimaryKey) = "battle_id";
  option(OptionIndex) = "guild_id;state,created_ms";  // idx_0 = 解散清理;idx_1 = 巡检扫超时 STARTED
  option(OptionTiDBNonclusteredPK) = true;
  option(OptionTiDBShardRowIDBits) = 4;
  option(OptionTiDBPreSplitRegions) = 4;

  uint64 battle_id = 1;              // match 雪花 id
  uint64 guild_id = 2;
  uint32 activity_id = 3;
  uint32 period_key = 4;             // 开战时游戏日(个人次数)
  uint32 guild_period_key = 5;       // 开战时帮会期键
  uint64 initiator_player_id = 6;
  GuildTrialBattleState state = 7;
  GuildTrialSettleResult settle_result = 8;
  uint32 rewarded_count = 9;         // 得帮贡人数(审计)
  uint64 created_ms = 10;
  uint64 settled_ms = 11;
  // 追加区:从 12 起。
}

// 历练结算时该玩家 GUILD_CREDIT 流未决行已满(assetop.ErrTooManyPending),物品先记在这里,
// 由 OwedRewardLoop 等窗口有空位再转成 guild_asset_op 行(同事务删本行)。锁序位置 10(契约偏差 15)。
message GuildTrialRewardOwedRecord {
  option(OptionTableName) = "guild_trial_reward_owed";
  option(OptionPrimaryKey) = "player_id,battle_id";
  option(OptionIndex) = "created_ms";
  option(OptionTiDBNonclusteredPK) = true;
  option(OptionTiDBShardRowIDBits) = 4;
  option(OptionTiDBPreSplitRegions) = 4;

  uint64 player_id = 1;
  uint64 battle_id = 2;
  uint64 guild_id = 3;               // 仅审计;解散不删(物品属于玩家)
  uint32 activity_id = 4;
  uint32 period_key = 5;             // 转入 op 行的 period_key
  bytes payload = 6;                 // 序列化 AssetBundle
  uint32 attempts = 7;               // 因窗口仍满而跳过的次数(诊断)
  uint64 created_ms = 8;
  // 追加区:从 9 起。
}
```

**全库锁序追加**:位置 10 = `guild_trial_reward_owed`(S1 §2.1 表只有 9 行)。

**多玩家结算的同表交错**:历练结算按 player_id 升序对每人依次锁 `guild_player_op_seq`(5)→`guild_asset_op`(6),形成 `(player_id, 表位置)` 的全序,而不是严格"先锁完全部 5 再锁 6"。不会成环:单人事务只锁自己的 5→6;多人事务都按 player_id 升序;重投 worker 只锁单个 op 行(S1 规则 6)。写进 S1 规则 2 的注释(契约偏差 21)。

**开发库**:新增表 schemamigrate 自动建;若改已有表的索引,按 S1 §6.4 删库重建(未上线)。

<!-- s6_activities_part3.md -->

# S6 帮会活动 — 第 3 部分:依赖注入与时间预算、公共前置、查询视图、奖励入队、错误映射

## 6.6 依赖注入与时间预算(`go/guild/internal/logic/activity_logic.go`)

照 B5 `EnableEconomy` 的注入方式,不改 `NewGuildLogic` 签名:

```go
type ActivityDeps struct {
    Repo          *data.ActivityRepo
    Lobby         *data.TrialLobbyRepo           // B6b;B6a 为 nil
    Loop          *assetop.Loop                  // B5 注入的同一个 Loop
    OpIDs         IDMinter                       // biz_tag=guild_asset_op;nil → 带物品奖励的写 RPC 回 kGuildIdGenUnavailable
    Notifier      GuildNotifier                  // B2
    LocatorRedis  *redis.Client                  // svcCtx.PlayerLocatorRedisClient(读 battle:lock、结果记录)
    Match         matchpb.MatchInternalClient    // B6b;nil = 历练不可用
    Now           func() time.Time
    SyncBudget    time.Duration                  // 2500ms,同 B5
    HandlerBudget time.Duration                  // 3500ms,同 B5:从进入 handler 起算
    MatchBudget   time.Duration                  // 1500ms(= MatchRpc.Timeout)
}
func (l *GuildLogic) EnableActivities(d ActivityDeps)   // guild.go 在 EnableEconomy 之后调用一次
// 2026-09-28 落码修正:以 90 Y-02 为准,实际是函数式选项 logic.WithActivities(d ActivityDeps),
// 依赖存在 GuildLogic.activities 字段上,在 guild.go 装配;不存在 EnableActivities 方法,也没有包级表。
```

**预算规则**(每个写 RPC 进入时 `start := d.Now()`):

| 调用 | 预算 | 不足时 |
|---|---|---|
| 提交后同步投递 `Loop.ProcessOne` | `b := min(SyncBudget, HandlerBudget − since(start))` | `b < 300ms` → 不调,计 `guild_asset_sync_skipped_total{kind="activity"}`,行 10s 后由重投循环领取 |
| 调 match `StartActivityBattle` | `b := min(MatchBudget, HandlerBudget − since(start) − 500ms)` | `b < 300ms` → 不调,回 `kGuildTrialServiceBusy`,房间转 ENDED |

同步投递写法与 B5 完全相同:`_, _ = d.Loop.ProcessOne(withSyncDelivery(ctx, b), op)`,错误只打日志,结局以回读为准;`withSyncDelivery` 的标记让 Finalize 不再推送。单测用注入时钟覆盖两个分支(第 10 部分)。

## 6.7 公共前置 `activityPrelude`

```go
type activityActor struct {
    playerID uint64
    zoneID   uint32
    guild    *data.GuildData   // 缓存读,只用于视图与预检;写事务内以 MySQL 行为准
    member   data.MemberData
}
func (l *GuildLogic) activityPrelude(ctx context.Context, write bool) (*activityActor, *base.TipInfoMessage, error)
```

1. `c := callerOf(ctx, 0)`;`c.playerID == 0` → `status.Error(codes.PermissionDenied, "missing session")`。
2. `zone, tip, err := l.clientZone(ctx, pid)`:tip 非空直接回;err 非空 → 返回 err。
3. `gid := repo.GetPlayerGuildID`;`gid == 0` → `ErrNotInGuild`。
4. `g := repo.GetGuild`;`g == nil || !visibleIn(g, zone)` → `ErrNotInGuild`(与 `GetPlayerGuild` 同口径,`guild_logic.go:283,298`)。
5. 在 `g.Members` 找 pid,找不到 → `ErrNotInGuild`。
6. `write` 为真:B2 合服闸门(`kGuildZoneMerging`,读失败按封锁),入参 `g.ZoneID`。

**B6a 桩**:`StartGuildTrial`、`RespondGuildTrialInvite` 在 prelude(write=true)通过后直接回 `kGuildActivityNotOpen`,计 `result="not_open"`;`BuildView` 对 type 3 强制 `state=DISABLED`、`blocked_tip_id=kGuildActivityNotOpen`。B6b 删除桩,但在 `d.Match == nil || d.Lobby == nil` 时保留同样的强制。

## 6.8 查询 `GetGuildActivities`

一次请求内 `now` 只取一次。**只读路径的 Redis 读失败一律降级**(字段填 0 / 不填,打 WARN),MySQL 失败返回 err。

1. `a := activityPrelude(ctx, false)`。
2. `rows := activity.SelectVisible(allRows, nowMs)`;`day := DayKey(now)`;每行 `gpk[id] := GuildPeriodKey(row, now)`。
3. 个人计数(PK 前缀):
   `SELECT ref_id, used_count FROM guild_daily_counter WHERE player_id=? AND counter_kind=3 AND period_key=? AND ref_id IN (…)`
4. 帮会进度(每行一个 PK 点查条件,至多 3 组):
   `SELECT activity_id, period_key, progress_count, threshold_reached_ms, funds_granted FROM guild_activity_progress WHERE guild_id=? AND ((activity_id=? AND period_key=?) OR …)`
5. 团圆行 Open 且未锁存:`eligible` = `g.Members` 中 `JoinedLongEnough` 者,`BatchResolve`(宽松版)数在线人数作 `progress`。
6. 历练行(B6b):
   - `v, err := LocatorRedis.Get("battle:lock:{pid}")`:值解析为 uint64 且非 0 → `SELECT state FROM guild_trial_battle WHERE battle_id=?`;state=STARTED → `my_trial_battle_id = v`。锁不在、行不在、非 STARTED → 0。
   - 房间:`Lobby.LoadForPlayer(ctx, pid, nowMs)`(第 7 部分 6.20.4);`lobby.GuildID == gid && lobby.ActivityID == row.Id` 才填 `trial_lobby`。
7. 待发物品(两条都走 `idx_guild_asset_op_2 (player_id,stream,stream_epoch,status,seq)` —— 原文写的 `_3` 与四列列序按 90 清单 X-02 订正;查询按 part2 §3 带 `stream_epoch`):
   ```sql
   -- 7a 待发:至多 16 行
   SELECT ref_id, last_reason FROM guild_asset_op
    WHERE player_id=? AND stream=2 AND status=?P AND kind=?K ORDER BY seq;
   -- 7b 最近永久拒绝:取 4 行后在内存里按 kind=?K 且 next_attempt_ms >= now−86_400_000 过滤
   SELECT ref_id, kind, reason_tip_id, next_attempt_ms FROM guild_asset_op
    WHERE player_id=? AND stream=2 AND status=?R ORDER BY seq DESC LIMIT 4;
   -- 7c 历练待入队(B6b,PK 前缀)
   SELECT activity_id, COUNT(*) FROM guild_trial_reward_owed WHERE player_id=? GROUP BY activity_id;
   ```
   `?P/?R/?K` 绑定 `assetop.StatusPending`、`assetop.StatusRejected`、`GUILD_ASSET_OP_KIND_ACTIVITY_REWARD`,不写字面量。按 ref_id(=activity_id):`my_pending_reward_count` = 7a 行数 + 7c 计数;`my_pending_reason_tip_id` = 7a 中 seq 最小那行的 `last_reason`;`my_last_reward_reject_tip_id` = 7b 过滤后第一行的 `reason_tip_id`(Finalize 把 `next_attempt_ms` 写成终结时刻,S5 §5.6)。
8. 每行 `activity.BuildView(row, inputs)`:`threshold_reached = threshold_reached_ms != 0`;灯会与历练 `progress = progress_count`;`blocked_tip_id = BlockedTip(...)`;`reward_items = RewardItems(BuildRewardBundle(row.RewardId))`。

新增 `OnlineStatusResolver.BatchResolveStrict(ctx, ids) (map[uint64]bool, error)`:与 `BatchResolve` 相同,但 MGET 出错返回 error。**写路径(团圆领奖、历练建房与开战)必须用 Strict**;原函数不改。返回 map 只含在线者,所以 `len(map)` 就是在线人数。

## 6.9 奖励打包与入 outbox(灯会、团圆、历练结算、待入队循环共用)

`go/guild/internal/data/activity_repo.go`:

```go
type activityReward struct {
    Bundle       *assetpb.AssetBundle // nil = 无物品
    OpID         uint64               // Bundle 非 nil 时事务前由 OpIDs 取得
    Contribution uint64
}
// 事务内:AllocateSeq → B5 的 outbox 插入函数。返回 assetop.ErrTooManyPending 时**不写任何行**,调用方决定如何处理。
func (r *ActivityRepo) enqueueActivityRewardTx(ctx context.Context, tx *sql.Tx, guildID, playerID uint64,
    activityID, dayKey uint32, rw activityReward, nowMs uint64) error
```

| 列 | 值 |
|---|---|
| op_id / correlation | rw.OpID |
| player_id / guild_id | 调用参数 |
| stream | `ASSET_OP_STREAM_GUILD_CREDIT`(2) |
| seq | `assetop.AllocateSeq(ctx, tx, seqTables, playerID, GUILD_CREDIT, assetop.DefaultLimits)` |
| kind | `GUILD_ASSET_OP_KIND_ACTIVITY_REWARD` |
| status | `assetop.StatusPending` |
| tx_type | `TX_GUILD_ACTIVITY_REWARD` |
| payload | `proto.Marshal(rw.Bundle)`(失败 → 返回 `errActivityPoison` 包装的错误) |
| ref_id / period_key / ref_count | activityID / dayKey / 0 |
| contribution_delta / funds_delta | **0 / 0**(帮贡、资金已在入队事务里记完;Finalize 对 ACTIVITY_REWARD **不做对侧账**,只改状态并推 `DELIVERY_DONE`) |
| deadline_ms | **0**(永不中止) |
| lease_token / lease_until_ms / next_attempt_ms | 按 S4 §4.19:提交令牌 / now+10000 / now+10000 |

- `EnsureSeqRow(ctx, db, seqTables, playerID, GUILD_CREDIT)` 必须在**事务外**、BEGIN 前调用(autocommit)。
- `ErrTooManyPending` 的处理:**灯会、团圆**整事务回滚,回 `kGuildAssetPending`(玩家稍后重试,什么都没提交);**历练结算**把该人的物品写 `guild_trial_reward_owed`(第 8 部分),**绝不跳过**。
- 背包满:scene 回 `RETRY + kAssetBagFull`,行保持 PENDING 并写 `last_reason=27001`,腾出空间后下次重投自动到账(S4 §4.10)。**REJECTED 只出现在封禁、非法包等永久拒绝**。

## 6.10 错误映射(写 RPC 通用)

| 条件 | 返回 |
|---|---|
| 无会话身份 | gRPC `PermissionDenied` |
| 归属区未知 / 不在帮 / 帮不在本区 | 既有 `kGuildHomeZoneUnknown` / `kGuildNotInGuild` |
| 合服中或闸门不可读 | `kGuildZoneMerging` |
| `PickForWrite` 失败(id 不存在、类型不符、不是该类型当前选中行、未开放) | `kGuildActivityNotOpen` |
| 帮会等级不足 | `kGuildActivityLevelTooLow`,parameters=[min_level] |
| 入帮未满 N 小时 | `kGuildActivityJoinTooRecent`,parameters=[N] |
| 今日次数已满 | `kGuildActivityAlreadyClaimed` |
| 团圆人数不足且未锁存 | `kGuildActivityThresholdNotReached`,parameters=[online, threshold] |
| GUILD_CREDIT 未决行过多(单人 RPC) | `kGuildAssetPending` |
| 号段不可用(带物品时) | B5 的 `kGuildIdGenUnavailable` |
| 历练名单不合法 | `kGuildTrialTeamInvalid`,parameters=[reason, player_id](第 7 部分) |
| 历练建房冷却中 | `kGuildTrialInviteCooldown`,parameters=[剩余秒数] |
| 房间不存在 / 已过期 / 已结束 / 调用者不在名单 | `kGuildTrialInviteExpired` |
| match 不可用、超时、gRPC 出错、回 INTERNAL、剩余预算不足 | `kGuildTrialServiceBusy`(Tip.xlsx fault 列填 1,仍计故障指标) |
| guild 自身 MySQL / Redis 故障;死锁重试仍失败 | `return nil, err` |

`constants.go` 追加并在 `constants_test.go` 的 `tipCodes()` 登记(前批已加则跳过):`ErrZoneMerging`、`ErrAssetPending`、`ErrActivityNotOpen`、`ErrActivityAlreadyClaimed`、`ErrActivityThresholdNotReached`、`ErrTrialTeamInvalid`、`ErrActivityLevelTooLow`、`ErrActivityJoinTooRecent`、`ErrTrialInviteExpired`、`ErrTrialInviteDeclined`、`ErrTrialInviteCooldown`、`ErrTrialServiceBusy`,均写成 `uint32(table.GuildError_kGuild…)`。

**事务重试**:活动事务用 `withActivityTxRetry(ctx, fn)`:MySQL 1213 / 1205 时整事务重来,最多 2 次,间隔 20ms、60ms;`errRetryTx`(历练结算 e 步)同样重来,最多 3 次。判定 `errors.As(err, &*mysql.MySQLError)` 取 Number。B2 的 `withTxRetry` 只重试 1213 一次,活动事务不用它。

<!-- s6_activities_part4.md -->

# S6 帮会活动 — 第 4 部分:元宵灯会、中秋团圆(B6a)的事务、崩溃窗口、清理、指标

## 6.11 `LightGuildLantern`

### 6.11.1 预检(不加锁,只为快速失败;权威判定在事务内)

1. `start := d.Now()`;`a, tip, err := l.activityPrelude(ctx, true)`。
2. `row, ok := activity.PickForWrite(rows, 1, req.ActivityId, nowMs)`;`!ok` → `kGuildActivityNotOpen`。
3. `a.guild.Level < row.MinGuildLevel` → `kGuildActivityLevelTooLow`。
4. `!JoinedLongEnough(a.member.JoinTimeMs, nowMs, rule.ActivityJoinMinHours)` → `kGuildActivityJoinTooRecent`。
5. `day := DayKey(now)`;`gpk := GuildPeriodKey(row, now)`;已用次数 ≥ `row.DailyLimit` → `kGuildActivityAlreadyClaimed`。
6. `bundle, err := BuildRewardBundle(row.RewardId)`;出错 → 返回 err(启动期已校验)。
7. bundle 非空:`EnsureSeqRow`(autocommit),再 `opID := d.OpIDs.Next(ctx)`;`OpIDs == nil` → `kGuildIdGenUnavailable`;其它失败 → 返回 err。

### 6.11.2 事务 `repo.LightLanternTx(ctx, in LanternTxInput) (LanternTxResult, error)`

锁序:guild → guild_member → guild_player_op_seq → guild_asset_op → guild_daily_counter → guild_activity_progress。

```sql
-- a. 帮会行(之后对 guild 的 UPDATE 不再新增锁)
SELECT level, zone_id FROM guild WHERE guild_id=? FOR UPDATE;
--    无行 → kGuildNotInGuild;level < min_guild_level → kGuildActivityLevelTooLow

-- b. 成员行
SELECT join_time_ms FROM guild_member WHERE guild_id=? AND player_id=? FOR UPDATE;
--    无行 → kGuildNotInGuild;join_time_ms 复核 → kGuildActivityJoinTooRecent

-- c. bundle 非空:enqueueActivityRewardTx(AllocateSeq + 插 op 行)
--    ErrTooManyPending → 回滚,kGuildAssetPending

-- d. 每日计数(带上限的 upsert;赋值从左到右求值,updated_ms 必须写在前面)
INSERT INTO guild_daily_counter (player_id, counter_kind, ref_id, period_key, used_count, updated_ms)
VALUES (?, 3, ?, ?, 1, ?)
ON DUPLICATE KEY UPDATE
  updated_ms = IF(used_count < ?, ?, updated_ms),
  used_count = IF(used_count < ?, used_count + 1, used_count);
--    参数:pid, activity_id, day, now, daily_limit, now, daily_limit
--    RowsAffected:1 新插入;2 已累加;0 已达上限 → 回滚,kGuildActivityAlreadyClaimed

-- e. 帮会进度(period_key = gpk)
INSERT INTO guild_activity_progress (guild_id, activity_id, period_key, progress_count, threshold_reached_ms, funds_granted, updated_ms)
VALUES (?, ?, ?, 1, 0, 0, ?)
ON DUPLICATE KEY UPDATE progress_count = progress_count + 1, updated_ms = ?;
SELECT progress_count, threshold_reached_ms, funds_granted
  FROM guild_activity_progress WHERE guild_id=? AND activity_id=? AND period_key=? FOR UPDATE;

-- f. 阈值与资金(本档期各只发生一次)
--    reachedNow = progress_count >= guild_threshold AND threshold_reached_ms = 0
UPDATE guild_activity_progress SET threshold_reached_ms=? WHERE guild_id=? AND activity_id=? AND period_key=?;  -- 仅 reachedNow
--    grantFunds = progress_count >= guild_threshold AND funds_granted = 0 AND guild_funds > 0
UPDATE guild SET funds = funds + ? WHERE guild_id=? AND funds <= ?;   -- 第 3 参数 = MaxUint64 − guild_funds;RowsAffected 0 → 溢出
UPDATE guild_activity_progress SET funds_granted=1 WHERE guild_id=? AND activity_id=? AND period_key=?;

-- g. 个人帮贡(personal_contribution > 0)
UPDATE guild_member
   SET contribution_total = contribution_total + ?, contribution_balance = contribution_balance + ?
 WHERE guild_id=? AND player_id=? AND contribution_total <= ? AND contribution_balance <= ?;
--    后两参数 = MaxUint64 − delta;RowsAffected 0 → 溢出
COMMIT;
```

- 上限在 Go 里用 `math.MaxUint64 - delta` 算好再绑定,避免 MySQL unsigned 减法 out of range。溢出返回 `errActivityPoison`(单人 RPC 下就是 err → gRPC 故障;实际不可达)。
- DSN **不得**开 `clientFoundRows=true`(否则 d 步"值未变"会回 1)。`config.Validate` 断言 DSN query 不含它。
- `LanternTxResult{OpID uint64; Enqueued, ReachedNow, FundsGranted bool}`。
- 1213/1205 整事务重试(6.10),**沿用同一个 opID**:上一次已回滚,op 行不存在。

### 6.11.3 提交后

1. `repo.invalidateGuildCache(ctx, gid)`;失败只打日志,由缓存代次 Lua 兜底。
2. `Enqueued` → 按 6.6 预算同步 `ProcessOne`。
3. `ReachedNow` → `l.notify(ACTIVITY_CHANGED, gid, pid, 0, membersExcept(a.guild, pid))`。**不达阈值不推**(每盏灯都推会放大 N×M)。
4. 按 6.8 重建本行视图并返回(只对本行执行 3、4、7 步)。
5. 指标:`guild_activity_action_total{type="lantern",action="light",result}`;`FundsGranted` → `guild_activity_funds_granted_total{type="lantern"}`。

## 6.12 `ClaimGuildReunion`

### 6.12.1 预检

1–7 同 6.11.1,类型为 2。之后:
8. `threshold := ReunionThreshold(row, rule)`。
9. 读本档期进度行;`latched := threshold_reached_ms != 0`。
10. `!latched`:`eligible` = `a.guild.Members` 中 `JoinedLongEnough` 的 id;`onl, err := BatchResolveStrict(ctx, eligible)`,err → 返回 err;`online := len(onl)`;`observed := online >= threshold`;`!observed` → `kGuildActivityThresholdNotReached`,parameters=[online, threshold]。
11. 缓存成员表最多落后一个代次;人数只用来开门,事务内不重数(C11)。

### 6.12.2 事务 `repo.ClaimReunionTx`

a、b、c、d 同灯会。e、f 改为:

```sql
-- e. 进度行保底存在,再加锁读(period_key = gpk)
INSERT INTO guild_activity_progress (guild_id, activity_id, period_key, progress_count, threshold_reached_ms, funds_granted, updated_ms)
VALUES (?, ?, ?, 0, 0, 0, ?) ON DUPLICATE KEY UPDATE updated_ms = ?;
SELECT threshold_reached_ms, funds_granted FROM guild_activity_progress
 WHERE guild_id=? AND activity_id=? AND period_key=? FOR UPDATE;
--    threshold_reached_ms = 0:observed → UPDATE … SET threshold_reached_ms=?,reachedNow=true;
--                             !observed → 回滚,kGuildActivityThresholdNotReached
-- f. guild_funds > 0 且 funds_granted = 0 → 与灯会 f 步相同的两条 UPDATE
```

g 同灯会。提交后同 6.11.3;指标 `type="reunion",action="claim"`。

**防刷要点**(写进 guild-phase2.md):在线人数只数入帮满 N 小时的成员;计数挂在玩家上,退帮换帮当天仍算已领;锁存只在有人成功领取时写;团圆默认不发资金。

## 6.13 崩溃与并发窗口(B6a)

| # | 场景 | 结果 |
|---|---|---|
| C1 | 提交前崩溃或出错 | 计数、进度、帮贡、资金、op 行、seq 一起回滚;可重试 ✓ |
| C2 | 提交后、`ProcessOne` 前崩溃 | op 行 PENDING,租约 10s 后重投循环投递 ✓ |
| C3 | 提交后同步投递耗时过长 | 预算 `min(2500, 3500−已用)`,不足 300ms 不投;RPC 必在 guild Timeout 4000 内返回,客户端不会因超时进入 `RequiresReconnect` ✓ |
| C4 | 响应仍丢失(网络) | 客户端重连后拉视图,`my_used_count=1`;再点回 AlreadyClaimed ✓ |
| C5 | 投递时玩家下线或换节点 | NOT_HERE → 退避重投,上线后到账;`deadline_ms=0` 不中止 ✓ |
| C6 | 背包满 | scene 回 RETRY,行保持 PENDING、`last_reason=27001`;视图"背包已满,腾出空间后自动发放";腾出后自动到账 ✓ |
| C7 | 永久拒绝(物品或货币被封禁、非法包) | REJECTED,不补发、帮贡不回收;视图显示原因。v1 接受(契约偏差 5) |
| C8 | 推送丢失 | 切到活动页或点刷新时拉取 ✓ |
| C9 | 同帮两人在两个实例上同时点灯 | guild 行锁串行;`funds_granted` 同锁下判定,资金只发一次 ✓ |
| C10 | 同一玩家并发两次 | 第二个事务等 guild 行锁;拿到后 d 步 RowsAffected=0 → 回滚(含 seq)→ AlreadyClaimed ✓ |
| C11 | 团圆:数人数后、提交前有人下线 | 以数人数时刻为准,锁存;语义"曾经同时在线" ✓ |
| C12 | 跨 05:00 | 个人次数换新一天;帮会进度按档期不变(常开行按天) ✓ |
| C13 | 预检后被踢或帮会解散 | 事务内成员行或帮会行不存在 → NotInGuild,回滚 ✓ |
| C14 | 数据服务回档玩家 | 帮贡与计数不回滚(同 S4 C10:接受 + 审计);已 APPLIED 物品被回档抹掉的不补发 |
| C15 | 客户端伪造同类型另一行的 activity_id | `PickForWrite` 只接受该类型当前选中行 → NotOpen;配表又禁止同类型启用行重叠 ✓ |

## 6.14 解散与清理

- `guild_repo.go` 的 `deleteGuildFromMySQL`(`:529` 起)在删成员行之后、提交之前追加 `DELETE FROM guild_activity_progress WHERE guild_id=?`(B6a);B6b 再追加 `DELETE FROM guild_trial_battle WHERE guild_id=?`(走 idx_0)。顺序符合锁序。
- `guild_daily_counter` **不删**(按玩家计,删了可"解散重建再领")。
- ACTIVITY_REWARD 的 op 行、`guild_trial_reward_owed` 行**不动**:物品属于玩家,解散后照常投递。
- 旧进度行由写出新一期的那笔事务顺手清(2026-12-22):同一活动、期键更小、8 天没人写过,一次最多 10 行。理由与锁见 92-handoff §12.2 末尾。
- 历练行 v1 不清理(≤ 胜场数行);v1.1 按 `period_key` 清 90 天前的行。op 行清理归 B5 §5.22。(2026-12-22 修订:现在清了。结束满 101 天后,以大厅为单位,把大厅、开局原件、名单、对局行整组删掉,不按 `period_key`;为什么是 101 天、为什么整组删,见[横向扩展设计](../horizontal-scale-logical-db.md) §8.7「只增不减的表要有保留期」。)
- merge_zone 不需要新步骤:这些表不带 zone 列,zone 跟 `guild` 行走。

## 6.15 指标(`go/guild/internal/logic/activity_metrics.go`,promauto,**不带 player_id / guild_id 标签**)

| 指标 | 标签 |
|---|---|
| `guild_activity_action_total` | `type`(lantern/reunion/trial)、`action`(light/claim/invite/respond/launch/settle)、`result`(ok/not_open/level_low/join_recent/claimed/threshold/asset_pending/team_invalid/cooldown/expired/declined/service_busy/merging/not_in_guild/error) |
| `guild_activity_reward_total` | `type`、`result`(enqueued/no_items/owed) |
| `guild_activity_funds_granted_total` | `type` |
| `guild_activity_tx_retry_total` | `type` |
| `guild_asset_sync_skipped_total{kind="activity"}` | 复用 B5 指标,新增 kind 值 |

<!-- s6_activities_part5.md -->

# S6 帮会活动 — 第 5 部分:同道历练(B6b)的跨服务协议与 match 侧

## 6.16 为什么新增内部 RPC,而不复用组队的 `StartTeamMatch`

| 需求 | `StartTeamMatch`(team-system.md §E.1) | 本方案 `MatchInternal.StartActivityBattle` |
|---|---|---|
| 名单来源 | Redis 队伍记录(队长发起) | guild 邀请房间里**全员已同意**的同帮成员 |
| 同步拿到 battle_id | 否(异步 gather 才生成) | 是:先生成并同步返回,guild 才能登记 `guild_trial_battle` |
| 携带活动上下文 | 否 | 是:`BattleActivityContext` 透传到结果事件 |
| 落码状态 | 只有设计 | 本批落码 |

两者共用 matched 票、`runGather` 管线与补偿矩阵。组队落码后若要"整队打历练":客户端仍调 `GuildService.StartGuildTrial`,名单取当前队伍,邀请/同意流程不变(队员已在组队时同意过的,v1.1 可免确认)。**不要**让客户端或组队服务直接调 `MatchInternal`。

## 6.17 协议

### 6.17.1 `proto/battle/battle_data.proto` 文件末尾追加(该文件有他人未提交修改,只追加)

```proto
// ---- 活动对局上下文:match 透传给 battle,battle 原样回显进 BattleResultEvent;battle/scene 不解释 ----
// 设计:docs/design/guild-phase2.md §6(帮会同道历练)。
enum eBattleActivityKind {
  BATTLE_ACTIVITY_KIND_NONE = 0;
  BATTLE_ACTIVITY_KIND_GUILD_TRIAL = 1;   // go/guild 消费 match-results 结算
}

message BattleActivityContext {
  eBattleActivityKind kind = 1;
  uint64 guild_id = 2;
  uint32 activity_id = 3;           // GuildActivity.id
  uint32 period_key = 4;            // 确认开战时的游戏日 YYYYMMDD(个人次数)
  uint64 initiator_player_id = 5;
  uint32 guild_period_key = 6;      // 确认开战时的帮会期键(每日计资金胜场上限)
}
```

### 6.17.2 `proto/battle/battle_node.proto` 的 `CreateBattleRequest` 追加

```proto
  BattleActivityContext activity_context = 9;  // 可空;kind != NONE 时 battle 回显并走持久化结果通道(6.19)
```

### 6.17.3 `proto/contracts/kafka/match_event.proto` 的 `BattleResultEvent` 追加

```proto
  BattleActivityContext activity_context = 9;   // 开局时的活动上下文;普通对局不填
  repeated uint64 fled_player_ids = 10;         // 结算时 fled=true 的玩家,升序去重
  repeated uint64 dead_player_ids = 11;         // 结算时 is_dead=true 的玩家,升序去重(U2)
```

文件头注释"battle -> match"补成"battle -> match(评分)/ guild(同道历练结算,消费组 guild-trial;带上下文的事件另有 SharedRedis 持久记录,见 guild-phase2 §6)"。

### 6.17.4 新建 `proto/match/match_internal.proto`

```proto
syntax = "proto3";
package match;
option go_package = "match/match";

import "proto/db/proto_option.proto";
import "proto/battle/battle_data.proto";

option cc_generic_services = false;
option (OptionFileDefaultNode) = NODE_MATCH;

// match 内部服务(docs/design/guild-phase2.md §6 同道历练),照 proto/trade/trade_admin.proto 的隔离做法:
//   - 刻意不标 OptionIsClientProtocolService,与 match_service.proto 分文件:gate IsClientMessageId 不收,
//     路由服对 ClientProtocol=false 回信封拒绝;
//   - match 会话拦截器对"带会话 metadata 调 MatchInternal.*"回 PermissionDenied;
//   - 部署层只放行 guild 访问 match gRPC 端口(见契约偏差 13);
//   - 客户端 tools/gen_proto.ps1 不列本文件。

enum ActivityBattleReject {
  ACTIVITY_BATTLE_REJECT_NONE = 0;
  ACTIVITY_BATTLE_REJECT_INVALID_ARGUMENT = 1;   // 人数越界 / 重复或 0 id / 上下文缺失 / 发起人不在首位
  ACTIVITY_BATTLE_REJECT_MEMBER_OFFLINE = 2;
  ACTIVITY_BATTLE_REJECT_MEMBER_IN_BATTLE = 3;
  ACTIVITY_BATTLE_REJECT_MEMBER_NOT_READY = 4;   // 无场景位置 / 有在途票据 / 建票失败
  ACTIVITY_BATTLE_REJECT_INTERNAL = 5;           // 发号失败 / Redis 故障
}

message StartActivityBattleRequest {
  uint32 battle_config_id = 1;                 // DungeonTable id
  repeated uint64 member_player_ids = 2;       // 站位顺序,发起人在首位;1..5 人、不重复
  BattleActivityContext activity_context = 3;  // kind 必须非 NONE
}

message StartActivityBattleResponse {
  ActivityBattleReject reject = 1;
  uint64 offender_player_id = 2;   // reject 为 2/3/4 时非 0
  uint64 battle_id = 3;            // reject == NONE 时非 0;此时 gather 已异步启动
}

service MatchInternal {
  rpc StartActivityBattle(StartActivityBattleRequest) returns (StartActivityBattleResponse);
}
```

- proto-gen 的 match 域源目录是整个 `proto/match/`(`proto_gen.yaml:485-496`),新文件自动编译并分配 message id(TradeAdmin 先例 id 199)。
- 生成物登记:proto-gen 后 `git diff` 看 `cpp/generated/proto/{proto.vcxproj,.filters,CMakeLists.txt}`、`cpp/generated/grpc_client/{grpc_client.vcxproj,.filters,CMakeLists.txt}`、`cpp/generated/rpc/rpc.vcxproj` 是否出现 `match_internal`;缺哪处照同文件 `trade_admin` 行手补。顺带核对 `grpc_client/CMakeLists.txt` 缺 `match_service_grpc_client` 是否既有缺口(Linux 链接时确认)。

## 6.18 match 侧实现

### 6.18.1 `go/match/internal/logic/gather.go`(只加包装,`runGather` 签名与行为不变)

```go
// gatherOptions:活动开局的附加参数。零值 = 原有行为。
type gatherOptions struct {
    presetBattleID  uint64                          // 非 0:调用方已生成 battle_id
    activityContext *battlepb.BattleActivityContext // 非空:原样放进 CreateBattleRequest.activity_context
}

func runGather(svcCtx *svc.ServiceContext, mode matchpb.MatchMode, battleConfigId uint32,
    members []uint64, requeueOnFail bool, withTickets bool, tickets map[uint64]string) bool {
    return runGatherWithOptions(svcCtx, mode, battleConfigId, members, requeueOnFail, withTickets, tickets, gatherOptions{})
}

// runGatherWithOptions = 原 runGather 函数体,只改两处:
//   ① 第 1 步:battleId := opts.presetBattleID;为 0 才调 svcCtx.BattleIDGen.Generate()(失败分支不变)
//   ② 第 4 步 CreateBattleRequest 追加 ActivityContext: opts.activityContext
func runGatherWithOptions(..., opts gatherOptions) bool

// RunActivityGather:活动开局,与 RunChallengeGather 同级;失败时全员删票、不回队列。
func RunActivityGather(svcCtx *svc.ServiceContext, battleConfigId uint32, members []uint64,
    tickets map[uint64]string, battleID uint64, actx *battlepb.BattleActivityContext) bool {
    return runGatherWithOptions(svcCtx, matchpb.MatchMode_MATCH_MODE_PVE_TEAM, battleConfigId, members,
        false, true, tickets, gatherOptions{presetBattleID: battleID, activityContext: actx})
}
```

### 6.18.2 新建 `go/match/internal/logic/activitybattlelogic.go`

```go
var runActivityGatherFn = RunActivityGather // 测试缝,照 matcher.go 的 runGatherFn
type StartActivityBattleLogic struct { ctx context.Context; svcCtx *svc.ServiceContext; logx.Logger }
func NewStartActivityBattleLogic(ctx context.Context, svcCtx *svc.ServiceContext) *StartActivityBattleLogic
func (l *StartActivityBattleLogic) StartActivityBattle(in *matchpb.StartActivityBattleRequest) (*matchpb.StartActivityBattleResponse, error)
```

1. **防御**:ctx 里有会话详情 → `status.Error(codes.PermissionDenied, …)`。
2. **参数校验**,任一不满足 → `INVALID_ARGUMENT`:`1 ≤ len(members) ≤ kMaxBattleTeamSize`,id 非 0 且不重复;`battle_config_id != 0`;`actx != nil`、`kind != NONE`、`guild_id`/`activity_id`/`period_key`/`guild_period_key` 非 0;`actx.initiator_player_id == members[0]`。
3. **逐成员只读预检**(按名单顺序,第一个失败即返回,offender=该 pid):
   - `loadPlayerSession`:出错 → INTERNAL;`!isSessionOnline` → MEMBER_OFFLINE;
   - `isPlayerBattleLocked`:出错 → INTERNAL;真 → MEMBER_IN_BATTLE;
   - `loadPlayerLocation`:出错 → INTERNAL;nil → MEMBER_NOT_READY;记 `loc.ZoneId`;
   - `loadTicket`:出错 → INTERNAL;非 nil 时 `NewJoinQueueLogic(l.ctx, l.svcCtx).healOrphanQueuedTicket(pid, t)`,出错 → INTERNAL,未自愈 → MEMBER_NOT_READY。
4. `battleID, err := l.svcCtx.BattleIDGen.Generate()`;出错 → INTERNAL,不得用 0 顶替。
5. **逐人建 matched 票**:`queueTicket{Ticket: uuid.New().String(), Mode: int32(MATCH_MODE_PVE_TEAM), Config: cfg, EnqueuedAtMs: nowMs(), ZoneId: zone, State: ticketStateMatched}`(QueueKey 留空,同 PVE_SOLO);`createTicketIfAbsent(svcCtx, pid, t, matchedTicketTTLFor(svcCtx, uint32(n)))`。返回 false 或出错进入回滚:回滚集合 = 返回 true 的成员 ∪ 返回 err 的成员,对每人按本次 ticket id `deleteTicketIfOwned`(`context.Background()` 语义);之后 false → MEMBER_NOT_READY,err → INTERNAL。
6. `actxCopy := proto.Clone(actx)`;`safego.Go("match.gather.activity", func(){ ok := runActivityGatherFn(svcCtx, cfg, members, tickets, battleID, actxCopy); metrics.ObserveActivityBattle(kindName, gatherResult(ok)) })`。
7. 返回 `{battle_id: battleID}`,计 `ObserveActivityBattle(kindName, "started")`。

- **时间预算**:每人 4 次 Redis 读 + 1 次 Lua 写,5 人约 25 次往返,本地 <50ms;guild 侧预算见第 3 部分 6.6。
- **崩溃窗口**:第 5 步中途崩溃,已建票按 matched TTL 自愈,无人被冻结;第 6 步之后崩溃按 gather 补偿矩阵(`gather.go:147-154`)。guild 拿不到响应 → 房间 ENDED(ServiceBusy),玩家重试时碰到在途票得 NOT_READY,TTL 过后恢复。

### 6.18.3 注册、拦截与鉴权

- 新建 `go/match/internal/server/matchinternalserver.go`:`type MatchInternalServer struct{ svcCtx *svc.ServiceContext; matchpb.UnimplementedMatchInternalServer }`,唯一方法委托 `logic.NewStartActivityBattleLogic(ctx, s.svcCtx).StartActivityBattle(in)`。
- `go/match/match_service.go:102` 注册闭包里 `RegisterMatchServiceServer` 之后加 `matchpb.RegisterMatchInternalServer(grpcServer, server.NewMatchInternalServer(svcCtx))`。
- `sessionInterceptor`(`:169`)开头加:`strings.HasPrefix(info.FullMethod, "/"+matchpb.MatchInternal_ServiceDesc.ServiceName+"/")` 且 metadata 带 `x-session-detail-bin` → `status.Error(codes.PermissionDenied, "internal method")`。
- **鉴权边界(v1)**:match 现有所有 gRPC 方法对内网调用方都不验签(请求体 player_id 直接信任),`match-results` topic 也可被内网任意生产者写入,MatchInternal 与之处于同一信任边界。v1 在部署层收口:K8s NetworkPolicy 只允许 gate 路由服与 guild 的 Pod 访问 match gRPC 端口(guild 目前无 manifest,随 D-14 遗留项一起补);v1.1 把 `login/internal/logic/pkg/callerauth` 提到 `go/shared/callerauth`,MatchInternal 要求 `x-caller-id=guild` 签名。写进契约偏差 13。
- `go/match/internal/metrics/metrics.go` 追加 `match_activity_battle_total{kind,result}`,result ∈ started/invalid/offline/in_battle/not_ready/internal/gather_ok/gather_failed;`func ObserveActivityBattle(kind, result string)`。

<!-- s6_activities_part6.md -->

# S6 帮会活动 — 第 6 部分:battle 节点(C++)回显与活动结果持久化通道

## 6.19 为什么要持久化

> **2026-10-30 更正(未编译,待 Gemini 验证)**:`battle:activity_result:*` 整条通道已删除,本节到 §6.20 以及后文所有「结果记录」「销账」「battle 每 10s 重发」都按历史设计读。现在的做法:battle 把终局提交 match SQL(`CommitBattleOutcome`),match 的发件箱投 Kafka,投递至少一次,重复由 guild 的幂等闸门回 Duplicate;巡检器读 `<MatchAuthoritySchema>.match_battle_completion`,`decision=1`(COMPLETE)时取 `raw_payload` 结算,`decision=2`(ABORT)或没有行都算没有结果,走原来的超时语义;SQL 读失败下一轮再来。见 `go/guild/internal/data/trial_result_record.go`。

现状 `SendBattleResultEvent`(`battle_room_manager.cpp:287-296`)发送失败只打日志;battle 进程在 librdkafka 缓冲 flush 前崩溃,事件同样丢失。普通对局丢一条只影响评分;历练丢一条就是**一整局的帮贡、资金、物品永久丢失**,`guild_trial_battle` 永远停在 STARTED。个人结算已有 R07 发件箱(先落 Redis、后投递、未销账重投,`:1406-1600`),活动结果照同一纪律做,但销账方是 guild。

**通道契约**(跨语言,C++ 头文件与 Go 常量各写一份并互相引用注释):

| 项 | 值 |
|---|---|
| 键 | `battle:activity_result:{battle_id}`(十进制) |
| 值 | `BattleResultEvent` 序列化字节(含 `activity_context`) |
| 存储 | battle 的 `tlsRedis.GetZoneRedis()`,即 R07 `battle:settlement:pending:*` 所在实例;注释称 SharedRedis。**必须**与 guild 的 `PlayerLocatorRedis` 为同一实例、同一 DB(Gemini 验证第 B6b-srv1 步 0 核对,不同则停下) |
| TTL | 604800 秒(7 天,与 R07 `kPendingSettlementTtlSec`、Kafka 保留期一致) |
| 写入方 | battle,只在 `activity_context.kind != NONE` 时写;写成功后才发 Kafka |
| 销账方 | guild:该 battle 进入任何终态(SETTLED 各结果、bad_context 含 battle_id)后 `DEL` |
| 重发 | battle 每 10s `EXISTS`,仍在则按原 payload 重发 Kafka,最多 30 次;用尽后留记录给 guild 巡检器 |

## 6.20 C++ 改动

### 6.20.1 新建 header-only `cpp/libs/services/battle/system/battle_result_activity.h`

```cpp
#pragma once
#include <algorithm>
#include <cstdint>
#include <vector>
#include "proto/battle/battle_data.pb.h"
#include "proto/contracts/kafka/match_event.pb.h"

namespace turnbattle
{
// 活动结果持久记录键(与 go/guild/internal/data/trial_result_record.go 的 activityResultKey 一致)。
inline constexpr char kActivityResultKeyFmt[] = "battle:activity_result:%llu";
inline constexpr uint32_t kActivityResultTtlSec = 604800;
inline constexpr uint32_t kActivityResultRetryIntervalSec = 10;
inline constexpr uint32_t kActivityResultRetryMaxAttempts = 30;

inline void SortUnique(std::vector<uint64_t> &ids)
{
    std::sort(ids.begin(), ids.end());
    ids.erase(std::unique(ids.begin(), ids.end()), ids.end());
}

// 把开局时的活动上下文、逃跑与阵亡名单写进对局结果(docs/design/guild-phase2.md §6 同道历练)。
// kind==NONE:不写 activity_context;两份名单总是写,升序去重。
inline void FillBattleResultActivityFields(const ::BattleActivityContext &activity,
                                           std::vector<uint64_t> fledPlayerIds,
                                           std::vector<uint64_t> deadPlayerIds,
                                           contracts::kafka::BattleResultEvent &out)
{
    if (activity.kind() != ::BATTLE_ACTIVITY_KIND_NONE)
    {
        *out.mutable_activity_context() = activity;
    }
    SortUnique(fledPlayerIds);
    SortUnique(deadPlayerIds);
    for (const auto id : fledPlayerIds) { out.add_fled_player_ids(id); }
    for (const auto id : deadPlayerIds) { out.add_dead_player_ids(id); }
}

enum class ActivityResultRetryAction { kDone, kResend, kExhausted };

// 判定顺序不能换:已销账 > 次数用尽 > 重发。
inline ActivityResultRetryAction ClassifyActivityResultRetry(bool recordExists, uint32_t attemptsSoFar,
                                                             uint32_t maxAttempts)
{
    if (!recordExists) { return ActivityResultRetryAction::kDone; }
    if (attemptsSoFar >= maxAttempts) { return ActivityResultRetryAction::kExhausted; }
    return ActivityResultRetryAction::kResend;
}
} // namespace turnbattle
```

### 6.20.2 `cpp/nodes/battle/logic/battle_room_manager.h`

1. `BattleRoom`(`:156-158` 开局参数副本处)追加 `::BattleActivityContext activityContext;`。
2. `BattleRoomManager` 私有区追加:
   ```cpp
   struct PendingActivityResult { std::string payload; uint32_t attempts = 0; };
   std::unordered_map<uint64_t, PendingActivityResult> activityResultOutbox_;   // key = battle_id
   // 定时器成员与 settlementRetryTimer_ 同类型
   void DispatchActivityResultDurably(const contracts::kafka::BattleResultEvent &result);
   void RetryPendingActivityResults();
   void StopActivityResultRetryTimerIfIdle();
   ```
   (以及同类型定时器成员 `activityResultRetryTimer_`。)

### 6.20.3 `cpp/nodes/battle/logic/battle_room_manager.cpp`

1. `:518-519` 之后:`room->activityContext = request.activity_context();`。
2. `FinishBattle`(`:1029` 起):
   - 循环外声明 `std::vector<uint64_t> fledPlayerIds, deadPlayerIds;`;
   - 循环里 `playersByTeam[...]` 一行之后:`if (settlement.fled()) fledPlayerIds.push_back(playerId); if (settlement.is_dead()) deadPlayerIds.push_back(playerId);`;
   - `result.set_finished_at_ms(...)`(`:1087`)之后:
     ```cpp
     turnbattle::FillBattleResultActivityFields(room.activityContext, std::move(fledPlayerIds),
                                                std::move(deadPlayerIds), result);
     if (result.has_activity_context()) { DispatchActivityResultDurably(result); }
     else { SendBattleResultEvent(result); }
     ```
3. `DispatchActivityResultDurably`:
   - `SerializeToString` 失败 → `LOG_ERROR metric=battle_activity_result_serialize_failed`,return(不可恢复,guild 巡检器会把该局判 EXPIRED 并告警)。
   - `!RedisReady()` → `LOG_ERROR metric=battle_activity_result_not_durable battle_id=…`,`SendBattleResultEvent(result)` 一次,return。
   - 否则 `tlsRedis.GetZoneRedis()->command(cb, "SET battle:activity_result:%llu %b EX %u", battleId, payload.data(), payload.size(), turnbattle::kActivityResultTtlSec)`;回调:回复为空或 `REDIS_REPLY_ERROR` → 同上 not_durable 日志并发一次;成功 → `SendBattleResultEvent(result)`,`activityResultOutbox_[battleId] = {payload, 0}`,定时器未启动则 `RunEvery(kActivityResultRetryIntervalSec, [this]{ RetryPendingActivityResults(); })`。
4. `RetryPendingActivityResults`:`RedisReady()` 为假本轮跳过(WARN);先抄出 key 列表,再逐个 `EXISTS battle:activity_result:%llu`,回调里重新 find 条目(可能已被摘):
   - `recordExists = reply && reply->type == REDIS_REPLY_INTEGER && reply->integer == 1`;回复出错按"存在"处理(宁可多发);
   - `kDone` → erase,`LOG_INFO` 已销账;`kResend` → `++attempts`,按原 payload `KafkaProducer::Instance().send(kMatchResultsTopic, payload, std::to_string(battleId))`,`LOG_WARN metric=battle_activity_result_resend`;`kExhausted` → `LOG_ERROR metric=battle_activity_result_undelivered`,erase(记录留在 Redis,由 guild 巡检器兜底);
   - 每次 erase 后 `StopActivityResultRetryTimerIfIdle()`。
5. `DestroyBattle` / `AbortAllRooms` 不产生结果,不写记录(对局作废,guild 巡检器判 EXPIRED)。

scene 不需要任何改动:活动奖励不走 scene 结算,scene 照常发 PVE 金币与击杀进度。

## 6.21 崩溃窗口(battle 侧)

| # | 场景 | 结果 |
|---|---|---|
| R1 | 战斗进行中 battle 崩溃 | 无结果、无记录;scene 按 deadline 解冻;guild 巡检器 3600s 后判 EXPIRED(没有奖励,也没有人得到本局个人奖励,口径一致) ✓ |
| R2 | 写记录前崩溃(FinishBattle 与 SET 回调之间) | 同 R1。窗口是一次 Redis 往返 ✓(接受) |
| R3 | 写记录后、Kafka flush 前崩溃 | 记录在;guild 巡检器 420s 后从记录直接结算 ✓ |
| R4 | Kafka 投递失败 | 10s 后重发,最多 30 次;之后巡检器兜底 ✓ |
| R5 | guild 已结算但 DEL 失败 | battle 继续重发 → guild h 步 duplicate → 再 DEL;最坏 TTL 7 天自然过期 ✓ |
| R6 | Redis 不可用 | 降级为只发一次(与改造前一致),打 `battle_activity_result_not_durable`,须告警 |

**2026-10-23 更正(第二轮审计 r2-guild#1;本表写于 launch 占用引入之前)**:全球形态下 R1、R2 的「巡检器 3600s 后判 EXPIRED」已不是终局。2026-10-21 起开战前先持久 `guild_trial_launch` 原件与参与者 ACTIVE 占用(本文末「私有历练大厅的全服 SQL 权威」),而 EXPIRED 允许迟到结果,不能清占位。现在的口径:

- 全球局一律走终局协议 v1(cross-zone-matchmaking.md §13.6「2026-10-23 修复」):battle 打完先把含全员个人结算的原件交 match `CommitBattleOutcome`,match 一个 SQL 事务写 COMPLETE 与两个发件箱,活动结果由 match 发件箱补发,battle 不再写 `battle:activity_result:*` 记录,R3–R6 只剩旧协议意义。
- R1(战斗中 battle 崩溃、或停机 `AbortAllRooms` 作废)与 R2 的出口:match 在权威截止(不晚于成局后 300s)之后与 COMPLETE 争同一主键,原子提交 SQL ABORT(formation 4→5、原票置 4);帮会 launch 恢复器按每条原件的检查时刻(见下方「2026-11-05 修复」,开局窗口过后才开始、按退避拉长)重放原 Start 的签名取消,拿到 formation=5 / ABORT 回执后,`FinishCancelledTrialLaunch` 同事务终结 launch、参与者与大厅占位(大厅 ENDED 带结束原因),帮会还在时对局行记 SETTLED/LOSS。截止前的 formation=4、RPC 超时、EXPIRED、帮会解散都不释放。释放规则只在 `data.TrialCancelReceiptIsTerminal` 一处。
- 停机前一刻已打完、还没拿到 SQL 决定的局,battle 在停机排空窗口内再提交一轮(有界 15s),拿到 COMPLETE 即照常结算;没拿到的按 R1 处理。
- 巡检 3600s 判 EXPIRED 保留为 guild 本地标记,不碰 launch;到那时仍占用,说明 match 不可达或成局停在 UNKNOWN,保持占用是 fail-closed。

**2026-11-05 修复(r2-guild#1 评审:launch 恢复器的调度、坏行、解散与作废出口)**。修复前恢复器有四个问题:每个副本每 10s 从头扫全部 state 1/2 的原件,刚 Prepare、Start 还在路上的原件也立刻重放取消 —— match 先写下取消墓碑(或关掉直连待办),随后到达的合法 Start 被拒成「服务繁忙」,副本越多越常见;页里一行解不开就整页报错、游标不前进,它后面的原件永远轮不到;帮会已解散而战斗还在进行时,登记对局回 `ErrGuildGone`,每轮报错并 Hold 排空证明,拖住所有帮会;作废释放写 LOSS 的语句绕开对局行闸门,大厅写成 ENDED 却没有结束原因、也不推送。现在的做法(`data/trial_launch_repo.go`「恢复器的到期认领」、`logic/trial_launch.go`):

- **检查时刻 + 单行认领**。`guild_trial_launch` 加两列 `next_check_ms`(SQL 时钟毫秒)、`check_attempts`,索引 `(state, next_check_ms)`(2026-12-22 起前面加了片号列 `work_shard`,`guild_trial_battle` 的巡检索引同样;理由见[逻辑库水平扩展](../horizontal-scale-logical-db.md) §8.7「其余几张照此办理」)。Prepare 写首次检查时刻 = max(大厅 `launch_deadline_ms`, Prepare 提交时刻) + `data.TrialRecoveryGrace`(30s,与占用租约余量 `trialOccupancyMargin` 同值)。许可只在开局窗口里用:末人同意的那次请求在同一份请求预算(Timeout−500ms)里 Prepare、发 Start,单次 Start ≤ 2s,窗口 5s;再过 30s,实时路径一定已经放弃这次 Start,取消不会与它竞争。宽限只为「Start 结局未知」而留:实时路径拿到 match 的确定答复而没开成时立即把检查提前到现在(见下方「复审修复」第 1 条)。恢复器只取 `state IN(1,2) AND next_check_ms <= SQL 现在` 的行,逐行用读到的检查时刻做自动提交的 CAS,改成「SQL 现在 + 退避间隔」并 `check_attempts+1`;CAS 成功的副本才重放这一条的取消。时间一律取 SQL 时钟,不用各副本墙钟。
- **吞吐随副本数增长、截止前少空转**。多副本认领不同的行,同一条同一时刻只有一个副本在查;一轮 5s 预算内一页页认领,不再每轮封顶 20 条。每页只认领剩余预算查得完的条数(按单条上限 2s 算,封顶 20 条),每条开查之前再核一次剩余预算(见「复审修复」第 2 条)。间隔第 n 次认领为 10s×2ⁿ、封顶 2 分钟,加至多 1/5 抖动:成局中途失败、发房前中止的局头几次检查就拿到终态;开局成功的局在 match 截止(备战租约 + 模板战斗时长)之前不可能 ABORT,检查从「每副本每 10s 一次」降到「全体副本合计至多每 2 分钟一次」。代价:ABORT 提交之后最多再晚约 2.4 分钟释放。认领只决定谁、何时去查,不参与正确性:释放仍只凭权威回执,重放幂等,两个副本万一同时查同一条也只释放一次。state=2 与 state=1 同一调度,登记对局不改检查时刻。
- **坏行跳过**。解不开的行(摘要不符、名单越界、状态与 battle_id 矛盾)同样被认领、推到 2 分钟后,request_id 单独报出,打 ERROR、计 `guild_trial_launch_recovery_total{result="undecodable"}`,不算失败、不 Hold;行原样保留等人工处理(核对与人工终结见 §6.35a 场景五),它后面的原件照常轮到。
- **帮会已解散**。非终态回执下登记对局或推进大厅回 `ErrGuildGone` 时按「没有可登记的东西」处理(与实时路径 `recordTrialLaunched` 同一口径),返回成功、不 Hold;占用只等权威终态(结算 / 标毒的帮会已解散分支,或截止后的 SQL ABORT)。
- **作废出口**。写 LOSS 改走与结算、标毒、巡检同一个写入口(`settleCancelledTrialBattle` = `readTrialGate` + `writeTrialBattleState`):核 guild_id(别帮的行拒绝、不释放)、拒绝已 SETTLED 的行,STARTED / EXPIRED → SETTLED/LOSS,缺行补一行 SETTLED/LOSS;帮会已解散时不碰对局行,解散后留下的 EXPIRED 历史行保持原样。大厅 ENDED 写结束原因 `trialCancelledLobbyEndTip`,提交后给名单推一次 ACTIVITY_CHANGED(与 `launchTrial` 结尾一致)。结束原因暂用已有的 `kGuildTrialServiceBusy`;开局后战斗作废的专用码待 Tip.xlsx 发号(`kGuildTrialBattleAborted`),发号后只改这一个常量。
- **运维**。`guild_trial_launch_recovery_total{result}`:`released` / `waiting` / `error` / `undecodable`,另有不按原件计的 `claim_error`(一次到期扫描或认领失败)。`undecodable` 增长说明有原件行坏了,处置见 §6.35a 场景五;`error` 持续增长说明 match 取消入口不可达或回执矛盾;`claim_error` 持续增长说明 guild 库不可用。
- **残余**。① 退避不知道 match 的真实截止:开局成功的长局在截止前仍有少量检查(1 小时的局全体副本合计约 30 次),ABORT 之后最多晚一个封顶间隔才释放。要按截止精确调度,需 match 在取消回执里带「最早可提交 ABORT 的时刻」(`CancelActivityBattleResponse` 追加字段 + match `direct_cancel.go` 填写,两个时钟都是 SQL 时钟),本批只改 guild,未做。② `schemamigrate` 对已有表只补列、不补普通索引:已建过 `guild_trial_launch` 的开发库要么清库重建(项目未上线,可清),要么手工补 `(state, next_check_ms)` 索引,否则到期扫描退化为扫全部在途行。存量行 `next_check_ms=0` 视为立即到期,同样清库即可。③ 首次检查要等「开局截止 + 30s」的只剩 Start 结局未知的局 —— match 调用返回传输错误或超时、回成功却没给 battle_id —— 以及 guild 在 Prepare 与 Start 之间崩溃、Prepare 提交结果未知、提前检查那一条写失败的局:它们的占用与大厅 LAUNCHING 要挂约 35~45s(开局截止后 30s,再加至多一个恢复循环间隔)才释放,修复前约 10s,这是不与在途 Start 竞争的代价。match 同步拒绝(离线、在战斗中、未就绪、请求非法、INTERNAL 等任一拒绝码)和预算不足根本没发 Start 的局不在此列,至多一个恢复循环间隔(默认 10s)就释放(「复审修复」第 1 条)。

**2026-11-05 复审修复(r2-guild#1 复审:开局失败的释放时延、轮预算尾部、认领失败、宽限守卫)**。上面的初版调度让所有原件一律等「开局截止 + 30s」,而最常见的开局失败 —— match 同步回业务拒绝 —— 走 `endTrialLobby → endPendingLobby` 时看到 launch 原件就回 `ErrWriteConflict`,大厅停在 LAUNCHING,`requireTrialEntryFree` 拒绝名单上所有人建房或同意,要等约 35~45s 才由恢复器释放(修复前不超过约 10s)。同批复核还发现三处:多页认领后最后一条的取消 RPC 会被轮预算截断成「结局未知」并 Hold(粘性,直到重启);认领本身失败什么都没发出,却也返回错误并 Hold;宽限是否盖住开局预算没有机械守卫(旧断言两边是同一个常量)。现在:

1. **确定答复立即到期**(`logic/activity_trial.go` 的 `startTrialAtMatch`、`data.ActivityRepo.ExpediteTrialLaunchCheck`)。`callTrialMatch` 多报一个 `startSettled`:根本没发 Start(预算不足),或 match 同步作答(成功,或任一拒绝码,含 INTERNAL —— match 已处理完这次请求,它自己的提交结果未知时取消会读到同一份意图)。没开成且 `startSettled` 时,实时路径用独立预算(不继承请求的取消)执行一条自动提交的 `UPDATE guild_trial_launch SET next_check_ms=<SQL 现在> WHERE request_id=? AND state=1 AND battle_id=0 AND check_attempts=0 AND next_check_ms><SQL 现在>`,下一轮任一副本就认领、重放签名取消、凭零 battle 的取消墓碑释放。调用返回传输错误或超时、回成功却没给 battle_id 时 match 那边可能还在处理,不提前。这条写只改调度、不参与释放判定:判断错了(match 回拒绝却其实开了局)取消回执也不是终态,原件照常按退避等结果,不丢数据;写失败只打日志,退回宽限。它只对从未认领的 state1 原件生效、只往前提,重复调用与已登记 / 已终结的原件影响 0 行。
2. **轮预算尾部不制造「结局未知」**(`logic/trial_launch.go` 的 `round`)。每页只认领剩余预算查得完的条数(`trialLaunchChecksWithin`:剩余预算 / 单条上限 2s,封顶 20),每条开查之前再核一次,不够一条就结束本轮,什么都没发出,不算失败;开查之后这一条用自己的 2s 上限,不被轮预算截断。因认领本身耗时而认领了没查的原件多计一次认领、等下一次检查时刻(间隔长一档),不还原调度 —— 有了前一道核对,这种情形只在认领语句本身很慢时出现。
3. **认领失败不 Hold**。到期扫描或 CAS 出错时,出错之前已认领的部分照常查,其余没发出任何东西:只打 ERROR、计 `guild_trial_launch_recovery_total{result="claim_error"}`,返回值不并入它。`round` 返回非 nil 只剩一种含义:有原件的取消或释放结局未知。
4. **宽限的机械守卫**。`trialRecoveryGrace` 改为导出的 `data.TrialRecoveryGrace`,logic 单测断言它大于开局窗口 + `config.MaxRpcTimeoutMs` + `config.MaxMatchRpcTimeoutMs` + 10s(各 tidb-server 本地时钟差与 match 提交晚于传播截止的余量),任何一项调大到盖不住就变红。
5. **生产装配可测**。恢复器的装配收进 `newTrialLaunchRecovery`(`StartTrialBackground` 调它),单测经它跑一轮,漏装释放后推送就变红。
6. **运维**。坏行的核对与人工终结见 §6.35a 场景五,告警规则补进同节「部署与告警」。

残余(复审):① 业务拒绝的具体原因(2026-11-11 已修,未编译):有 launch 原件时实时路径写不了大厅的结束原因(`endPendingLobby` 拒绝),原先只有最后同意的人看到真正原因,大厅释放时写的是 `trialCancelledLobbyEndTip`(`kGuildTrialServiceBusy`)。现在实时路径拿到 match 的确定拒绝时先经 `RecordTrialLaunchEndReason` 把回给发起人的 tip id 与参数记在 launch 原件上(`GuildTrialLaunchRecord.realtime_end_tip`,字段 11,`base.TipInfoMessage` 确定性原字节;只写一次、只对没登记对局的 state1 原件写),再提前检查(`logic/trial_launch.go` 的 `handOffFailedTrialStart`,两步共用一份独立预算);恢复器凭零 battle 的取消墓碑释放时(`FinishCancelledTrialLaunch` → `cancelledTrialLobbyEnd`)用它关大厅,名单上所有人看到同一个原因。只影响展示,不参与释放判定:记录失败、原字节坏时退回默认原因。默认原因按回执分两个(`cancelledTrialLobbyEnd`):零 battle 的取消墓碑(开战没成)写 `kGuildTrialServiceBusy`;回执带对局(开局后 SQL ABORT、发房前中止)写新码 `kGuildTrialBattleAborted`「本次历练战斗已作废，结果不计」(2026-11-11 在 `Tip.xlsx` 帮会段末尾追加,fault 留空;此前同样写「服务繁忙」,与事实不符)。回归 `data/trial_launch_end_reason_tidb_test.go`、`logic/trial_launch_recovery_test.go` 的 `TestStartTrialAtMatchExpeditesOnlySettledFailures`(先记原因再提前检查)、`data/activity_repo_static_test.go`(新写语句只改展示列)。② 同一原因,有 launch 原件时 `endTrialLobby` 每次都失败并打一条 ERROR「大厅未结束…保留原launch/占位等待终局证明」,这条在业务拒绝时属预期,不代表故障,排障时不要按它告警。③ Prepare 返回错误(含 guild 库抖动导致的提交结果未知)时实时路径不提前检查:这时 Start 没有发出,提前本身是安全的,但这是库故障路径、库多半也写不进这一条,没做,原件按宽限处理。

回归:`data/trial_launch_claim_test.go`(首次检查时刻、退避与抖动,纯函数)、`data/trial_launch_claim_tidb_test.go`(窗口内认领不到、到期只被认领一次、state=2 同一调度、终结后不再认领、坏行跳过;复审追加:提前检查只让从未认领的 state1 原件立即到期且只往前提、CAS 拿过期观察值或原件已终结时影响 0 行)、`data/trial_launch_abort_tidb_test.go`(EXPIRED / 发房前中止 / 别帮对局行 / 解散后 EXPIRED 历史行、大厅结束原因;复审追加:从未登记的发房前中止补写 SETTLED/LOSS)、`data/activity_repo_static_test.go`(复审追加:两条调度写只改调度列、带状态复核)、`logic/trial_launch_recovery_test.go`(只查认领到的原件、坏行不挡后面、解散不报错、释放后推送、一轮多页;复审追加:业务拒绝与预算不足提前检查而结局未知与开局成功不提前、认领失败不报错、剩余预算不够一条就不认领、页大小按预算截断、宽限盖住开局预算、生产装配释放后推送)。未编译、未运行,待 Gemini 带 `GUILD_ROLE_TEST_DSN`、`GUILD_ROLE_REQUIRE_TIDB=1` 验证。

<!-- s6_activities_part7.md -->

# S6 帮会活动 — 第 7 部分:同道历练(B6b)guild 侧配置、邀请房间、确认开战

## 6.22 配置(`go/guild/internal/config/config.go` + `etc/guild.yaml`)

```go
// Config 追加
MatchRpc zrpc.RpcClientConf `json:"MatchRpc,optional"` // 没配 → 历练视为未开放,启动打一行 Info
Activity ActivityConf       `json:"Activity,optional"`

type ActivityConf struct {
    TrialResultOverdueSeconds uint32          `json:",default=420"`  // match BattleMaxDurationSeconds 300 + 120:超过仍 STARTED 即巡检
    TrialAbandonSeconds       uint32          `json:",default=3600"` // 超过且无持久记录 → EXPIRED
    TrialSweepIntervalSeconds uint32          `json:",default=60"`
    OwedLoopIntervalSeconds   uint32          `json:",default=10"`
    TrialResult               TrialResultConf `json:",optional"`
}
type TrialResultConf struct {
    Enabled    bool   `json:",default=true"`
    Topic      string `json:",default=match-results"`
    Partitions int32  `json:",default=3"`          // 必须与 match ResultTopicPartitions 相同
    GroupID    string `json:",default=guild-trial"`
}
// TrialResultActive:Enabled 且 Kafka.Brokers 非空。为假时历练视为未开放(没有结算就不许开战)。
func (c Config) TrialResultActive() bool
```

`Validate` 追加:配了 `MatchRpc.Etcd.Key` 时 `0 < MatchRpc.Timeout ≤ 2000`;`TrialResultOverdueSeconds ≥ 60`;`TrialAbandonSeconds ≥ TrialResultOverdueSeconds + 600`(battle 重发窗口 300s 之外再留余量);`10 ≤ TrialSweepIntervalSeconds ≤ 600`;`1 ≤ OwedLoopIntervalSeconds ≤ 60`;`Enabled` 时 `Topic`、`GroupID` 非空、`Partitions ≥ 1`。**Brokers 为空不拒绝启动**:`guild.go` 在 `Enabled && !TrialResultActive()` 时打 WARN"历练结果消费未启用,同道历练关闭"。

yaml 追加:

```yaml
# 同道历练开战:调 match 内部服务 MatchInternal.StartActivityBattle(docs/design/guild-phase2.md §6)。
# 本地 go_services.ps1 -Zone N 会把 Key 改成 matchservice.rpc.zN,guild 只连该 zone 的 match;匹配池全局共享,不影响功能。
# NonBlock:match 没起时 guild 照常起服,开战回 GuildTrialServiceBusy。
MatchRpc:
  Etcd:
    Hosts:
      - 127.0.0.1:2379
    Key: matchservice.rpc
  Timeout: 1500
  NonBlock: true
  Middlewares:
    Breaker: false

Activity:
  TrialResultOverdueSeconds: 420
  TrialAbandonSeconds: 3600
  TrialSweepIntervalSeconds: 60
  OwedLoopIntervalSeconds: 10
  TrialResult:
    Enabled: true
    Topic: match-results
    Partitions: 3
    # 刻意不加引号:go_services.ps1 -Zone 只给带引号的 GroupID 加 _zN(go_services.ps1:381-388)。
    # guild 是全局服务、match-results 是全局 topic,本地多个 guild 进程必须同组分摊分区,而不是各组各跑一遍结算。
    GroupID: guild-trial
```

`svc.ServiceContext` 追加 `MatchInternal matchpb.MatchInternalClient`:`MatchRpc.Etcd.Key` 非空时 `zrpc.MustNewClient(c.MatchRpc)` → `matchpb.NewMatchInternalClient(cli.Conn())`,否则 nil。`guild.go` 组装 `ActivityDeps` 时:`Match = svcCtx.MatchInternal`(`!TrialResultActive()` 时置 nil)、`Lobby = data.NewTrialLobbyRepo(svcCtx.RedisClient)`。

> **2026-10-08 落码修正(B6b-srv2;已落码,未编译、未 proto-gen、未跑测试)**:本节正文与代码不同的地方,以代码为准。
>
> 1. **`TrialResult.Enabled` 没有 `default=true`**,是 `json:",optional"`:只有 yaml 里显式写了 `Enabled: true` 才消费。
>    原因:一个 optional 的配置段整块缺失时,go-zero 不回填段内的 default。写成 `default=true` 会出现"段写了但漏了 Enabled → 开;段整个没写 → 关"这种看配置猜不出来的分叉。
> 2. **整段 `Activity` 缺失时四个秒数是 0**,代码只经 `ActivityConf` 的四个方法读(`TrialResultOverdue()` / `TrialAbandon()` / `TrialSweepInterval()` / `OwedLoopInterval()`),0 回落到默认值 420 / 3600 / 60 / 10。后台循环在历练关着时也要跑,不能因为少抄一段配置就起不来。
> 3. **`Validate` 的三处收紧**:
>    - `MatchRpc.Timeout` 只在 MatchRpc 配了任何目标时校验(`Config.MatchRpcConfigured()`,整段缺失时 Timeout 本来就是 0);
>    - 合法区间是 **`[300, 2000]`**,不是正文的 `0 < Timeout ≤ 2000`(2026-10-08 评审修复)。下限 `config.MinMatchRpcTimeoutMs = 300` 镜像 logic 的 `minMatchBudget`:给 match 的预算 = `min(Timeout, 请求剩余 − 500ms)`,不足 300ms 就不调 match(§6.26 落码修正第 4 点)。Timeout 配成 1–299 时预算恒不够 —— 进程能起、历练显示开放、能建房能同意,而每一次开战都回 `GuildTrialServiceBusy`,启动期没有任何提示。这种"半开"现在拒绝启动。两个常量由 `logic/activity_trial_test.go` 的 `TestTrialMinMatchBudgetMirrorsConfig` 守住相等(config 不能 import logic);
>    - `TrialAbandonSeconds` 另加上限 604800(7 天,即结果记录与 Kafka 的保留期)。
> 4. **建 match 客户端时代码里强制 `NonBlock`**,不看 yaml 写没写(`svc.initMatchInternalClient`):match 是弱依赖,它没起不能拖住 guild 起服。
> 5. **`guild.go` 的装配**(`ActivityDeps` 的历练字段):
>
>    | 字段 | 取值 | 说明 |
>    |---|---|---|
>    | `Lobby` | `data.NewTrialLobbyRepo(svcCtx.RedisClient)` | 无条件建 |
>    | `Results` | `data.NewTrialResultRecords(svcCtx.PlayerLocatorRedisClient)` | 无条件建;结算销账与巡检器都要用 |
>    | `BattleLocks` | `svcCtx.PlayerLocatorRedisClient` | 视图读 `battle:lock:{player_id}` |
>    | `Match` | `svcCtx.MatchInternal`,仅当 `TrialResultActive()` 且配了 MatchRpc;否则 nil 接口 | **历练开不开只看它**:没有结算就不许开战 |
>    | `MatchBudget` | `MatchRpc.Timeout` 毫秒 | 0 时 logic 取 1500ms(只在没配 MatchRpc 时为 0;配了就已被 `Validate` 限在 [300, 2000]) |
>
>    没有 `HandlerBudget`:预算一律从 ctx 的截止时间倒推(§6.26 的落码修正)。
> 6. **历练因配置而关闭时,启动日志打一行原因**(`guild.go` 的 `logTrialClosedReason`):`Enabled: true` 而 `Kafka.Brokers` 为空、或配了 MatchRpc 而没开 `Enabled`,打 ERROR(go-zero logx 没有 WARN 级);没配 MatchRpc(不论结果消费开没开)打 INFO。历练开着时不打。
>    **结果消费者与后台循环的启动条件和"历练开不开"是两回事**:消费者只看 `TrialResultActive()`(不看 MatchRpc),两个后台循环无条件启动 —— 关掉历练之后,关之前开打的对局与待入队物品仍要处理完。
> 7. yaml 注释里的 `docs/design/guild-phase2.md §6` 不存在,实际就是本文件;`go/guild/etc/guild.yaml` 的注释已照本文件写。

## 6.23 邀请房间 `go/guild/internal/data/trial_lobby_repo.go`

guild 全局 Redis(`RedisClient`,单节点 `*redis.Client`,`servicecontext.go:24`)。Lua 内按 id 拼接其它房间键只在单节点成立;迁 Redis Cluster 时须改两段式(写进文件头注释)。

| 键 | 类型 | TTL | 内容 |
|---|---|---|---|
| `guild:trial:lobby:seq` | STRING | 无 | INCR 发 lobby_id |
| `guild:trial:lobby:{lobby_id}` | HASH | ttl+60s | `gid` `aid` `init` `roster`(逗号分隔,发起人首位)`acc`(位图,bit i ↔ roster[i])`state`(1..4,数值同 `GuildTrialLobbyState`)`exp` `ldl`(开战截止)`bid` `etip` `epar`(`\x1f` 分隔)`created` |
| `guild:trial:lobby:of:{player_id}` | STRING | ttl+60s | 该玩家最近所在房间 id |
| `guild:trial:cooldown:{initiator}` | STRING | cooldown | 建房冷却 |

```go
type TrialLobby struct {
    LobbyID, GuildID, InitiatorID, ExpireAtMs, LaunchDeadlineMs, BattleID, CreatedMs uint64
    ActivityID, State, EndTipID uint32
    Roster []uint64; AcceptedMask uint32; EndParams []string
}
func (r *TrialLobbyRepo) Create(ctx context.Context, lb TrialLobby, ttl, cooldown time.Duration, nowMs uint64) (code int, arg int64, err error)
func (r *TrialLobbyRepo) Load(ctx context.Context, lobbyID uint64) (*TrialLobby, error)          // 原样,不折算
func (r *TrialLobbyRepo) LoadForPlayer(ctx context.Context, pid, nowMs uint64) (*TrialLobby, error) // 折算有效状态
func (r *TrialLobbyRepo) Respond(ctx context.Context, lobbyID, pid uint64, accept bool, nowMs, launchWindowMs uint64, declineTip uint32) (code int, arg int64, err error)
func (r *TrialLobbyRepo) Finish(ctx context.Context, lobbyID uint64, from, to uint32, battleID uint64, endTip uint32, endParams []string) (bool, error)
```

**CREATE**(KEYS[1]=房间,KEYS[2]=冷却键,KEYS[3..]=名单各人的 of 键;ARGV[1]=now、[2]=lobby_id、[3]=房间 TTL ms、[4]=冷却 ms、[5..]=HSET 字段值对):

```lua
local now = tonumber(ARGV[1])
local cd = redis.call('PTTL', KEYS[2])
if cd > 0 then return {-5, cd} end
if redis.call('EXISTS', KEYS[1]) == 1 then return {-6, 0} end   -- seq 回卷撞 id:调用方重新 INCR 一次
for i = 3, #KEYS do
  local other = redis.call('GET', KEYS[i])
  if other then
    local h = redis.call('HMGET', 'guild:trial:lobby:' .. other, 'state', 'exp', 'ldl')
    local st = tonumber(h[1] or '0')
    if (st == 1 and now < tonumber(h[2])) or (st == 2 and now < tonumber(h[3])) then return {-1, i - 3} end
  end
end
redis.call('HSET', KEYS[1], unpack(ARGV, 5))
redis.call('PEXPIRE', KEYS[1], ARGV[3])
for i = 3, #KEYS do redis.call('SET', KEYS[i], ARGV[2], 'PX', ARGV[3]) end
if tonumber(ARGV[4]) > 0 then redis.call('SET', KEYS[2], '1', 'PX', ARGV[4]) end
return {1, 0}
```
初始字段:`acc=1`(发起人已同意)、`state=1`、`exp=now+ttl`、`ldl=0`、`bid=0`、`etip=0`、`epar=""`、`created=now`。

**RESPOND**(KEYS[1]=房间;ARGV[1]=pid、[2]=accept 0/1、[3]=now、[4]=开战窗口 ms、[5]=拒绝 tip):

```lua
local h = redis.call('HMGET', KEYS[1], 'state', 'exp', 'roster', 'acc')
if not h[1] then return {0, 0} end
local now = tonumber(ARGV[3]); local idx = -1; local n = 0
for id in string.gmatch(h[3], '[^,]+') do if id == ARGV[1] then idx = n end; n = n + 1 end
if idx < 0 then return {-2, 0} end
local acc = tonumber(h[4]); local bit = 2 ^ idx; local mine = math.floor(acc / bit) % 2
if tonumber(h[1]) ~= 1 then return {-3, mine} end
if now >= tonumber(h[2]) then return {-4, 0} end
if ARGV[2] == '0' then
  redis.call('HSET', KEYS[1], 'state', 4, 'etip', ARGV[5], 'epar', ARGV[1]); return {3, 0}
end
if mine == 0 then acc = acc + bit; redis.call('HSET', KEYS[1], 'acc', acc) end
if acc == 2 ^ n - 1 then
  redis.call('HSET', KEYS[1], 'state', 2, 'ldl', now + tonumber(ARGV[4])); return {2, 0}
end
return {1, 0}
```

**FINISH**:`HGET state` 不等于 ARGV from → 0;否则 `HSET state to bid etip epar` → 1。

**有效状态折算**(`LoadForPlayer`):`GET of` → `HGETALL`;缺失 → nil;`state=1 && now ≥ exp` → 视为 4、`etip=kGuildTrialInviteExpired`;`state=2 && now ≥ ldl` → 视为 4、`etip=kGuildTrialServiceBusy`。

> **2026-10-08 落码修正(B6b-srv2;`go/guild/internal/data/trial_lobby_repo.go`)**:键、三段脚本的语义、状态折算与正文一致;**Go 接口的形状不同**,logic 不再看脚本返回码。
>
> | 方法 | 实际签名与返回 |
> |---|---|
> | `Create` | `Create(ctx, TrialLobbyCreate{GuildID, ActivityID, Roster, TTL, Cooldown, NowMs}) (TrialLobbyCreateResult, error)`。自己 INCR 发号,撞号(-6)时重发一次。`Status` ∈ `Created` / `Cooldown`(带 `CooldownRemaining`)/ `MemberBusy`(带 `BusyPlayerID`) |
> | `Respond` | `Respond(ctx, lobbyID, playerID, accept, nowMs, launchWindow) (TrialLobbyRespondResult, error)`。`Status` ∈ `Gone` / `NotPending`(带 `AlreadyAccepted`)/ `Accepted` / `Launch` / `Declined`;拒绝的 tip 由 repo 填,调用方不再传 |
> | `Finish` | from / to 的类型是 `pb.GuildTrialLobbyState` |
> | `Load` / `LoadForPlayer` | 返回 `*TrialLobby`;另有 `TrialLobby.EffectiveAt` / `Accepted` / `Has`。房间内容损坏时回错误,不当成"不存在" |
> | `AcquireSweepLease`(新增) | 巡检器的多副本租约,键 `guild:trial:sweep:lease`,值 = 持有者标识(节点 uuid) |
>
> 另:玩家 id、房间 id 在 Lua 里一律按**字符串**比较与存取(Lua 的 number 是 double,存不下 64 位雪花 id)。

## 6.24 `StartGuildTrial`(建房)

1. `start := d.Now()`;`activityPrelude(ctx, true)`。`row, ok := PickForWrite(rows, 3, req.ActivityId, nowMs)`;`!ok || d.Match == nil || d.Lobby == nil` → `kGuildActivityNotOpen`。
2. 帮会等级不足 → `LevelTooLow`;发起人入帮未满 → `JoinTooRecent`。
3. `roster, reason, offender := normalizeTrialRoster(pid, req.MemberPlayerIds, row.TeamSizeMin, row.TeamSizeMax)`:含 0 或重复 → `duplicate`(offender = 重复 id 或 0);不含发起人 → `initiator_missing`;人数越界 → `size`。合法时发起人移到首位,其余保持原相对顺序。不合法 → `kGuildTrialTeamInvalid` [reason, offender]。
4. 缓存成员表逐人:不在帮 → `not_member`;入帮未满 → `join_recent`。
5. 发起人本游戏日 `used_count ≥ daily_limit` → `kGuildActivityAlreadyClaimed`(次数用完的其他成员可随队,结算时无奖励,界面提示)。
6. `onl, err := BatchResolveStrict(roster)`:err → 返回 err;有人不在线 → `offline`。
7. 权威成员核对(非锁定读)`SELECT player_id FROM guild_member WHERE guild_id=? AND player_id IN (…)`,缺人 → `not_member`。
8. `id := INCR guild:trial:lobby:seq`;`Create(ttl=rule.TrialInviteTtlSeconds, cooldown=rule.TrialInviteCooldownSeconds)`:
   - `-5` → `kGuildTrialInviteCooldown`,parameters=[ceil(arg/1000)];
   - `-1` → `kGuildTrialTeamInvalid` [`busy`, roster[arg]];
   - `-6` → 重新 INCR 再试一次,仍 -6 → 返回 err;
   - Redis 出错 → 返回 err。
9. 对每个被邀请人 `l.notify(ACTIVITY_CHANGED, gid, pid, invitee, []uint64{invitee})`(target=被邀请人,客户端据此弹邀请)。
10. 计 `action="invite",result="ok"`,返回视图(含 `trial_lobby`)。

名单校验失败都发生在建房之前,**不消耗冷却**。reason 全集:`duplicate`、`initiator_missing`、`size`、`not_member`、`join_recent`、`offline`、`busy`、`in_battle`、`not_ready`、`invalid`。

## 6.25 `RespondGuildTrialInvite`(同意 / 拒绝 / 发起人取消)

1. `start := d.Now()`;`activityPrelude(ctx, true)`;`d.Match == nil || d.Lobby == nil` → NotOpen。
2. `lb := Lobby.Load(req.LobbyId)`;nil 或 `lb.GuildID != gid` → `kGuildTrialInviteExpired`。
3. `code, arg := Lobby.Respond(…, launchWindowMs=5000, declineTip=kGuildTrialInviteDeclined)`:

| code | 含义 | 处理 |
|---|---|---|
| 0 / -2 / -4 | 房间不存在 / 不在名单 / 已过期 | `kGuildTrialInviteExpired` |
| -3 | 已不是 PENDING | `arg==1`(本人早已同意)→ 成功回视图;否则 `kGuildTrialInviteExpired` |
| 3 | 已拒绝(发起人则为取消) | 推 ACTIVITY_CHANGED 给名单其余人(target 0);成功回视图;`result="declined"` |
| 1 | 已同意,等其他人 | 推 ACTIVITY_CHANGED 给名单其余人(target 0);成功回视图 |
| 2 | 全员同意,本调用负责开战 | 执行 6.26 |

## 6.26 确认开战 `launchTrial(ctx, a, lb, start)`

`end(tip, params)` = `Lobby.Finish(id, 2, 4, 0, tip, params)` + 推 ACTIVITY_CHANGED 给名单其余人 + 本 RPC 回 `error_message = tip` **且同时回重建的视图**(房间已是 ENDED,客户端先应用视图再显示原因);计 `action="launch"`、result 取原因。

1. `row := activity.Row(lb.ActivityID)`;`PickForWrite(rows, 3, lb.ActivityID, nowMs)` 失败 → `end(kGuildActivityNotOpen)`。
2. `BatchResolveStrict(roster)`:err → `end(kGuildTrialServiceBusy)` 后返回 err;有人不在线 → `end(kGuildTrialTeamInvalid, [offline, pid])`。
3. MySQL 成员核对(同 6.24 第 7 步):缺人 → `end(…, [not_member, pid])`;MySQL 出错 → `end(ServiceBusy)` 后返回 err。
4. 发起人本游戏日次数已满 → `end(kGuildActivityAlreadyClaimed)`。
5. `mb := min(MatchBudget, HandlerBudget − since(start) − 500ms)`;`mb < 300ms` → `end(kGuildTrialServiceBusy)`。
6. `actx := &battlepb.BattleActivityContext{Kind: GUILD_TRIAL, GuildId: gid, ActivityId: row.Id, PeriodKey: DayKey(now), InitiatorPlayerId: lb.InitiatorID, GuildPeriodKey: GuildPeriodKey(row, now)}`(以**开战时刻**为准)。
7. `resp, err := d.Match.StartActivityBattle(ctxWithTimeout(mb), {BattleConfigId: row.DungeonId, MemberPlayerIds: roster, ActivityContext: actx})`:
   - err、超时、`INTERNAL` → `end(kGuildTrialServiceBusy)`;
   - `INVALID_ARGUMENT` → ERROR 日志,`end(kGuildTrialTeamInvalid, [invalid, 0])`;
   - `MEMBER_OFFLINE / IN_BATTLE / NOT_READY` → `end(kGuildTrialTeamInvalid, [offline|in_battle|not_ready, offender])`。
8. 登记 `repo.RegisterTrialBattle`(autocommit 单行):
   ```sql
   INSERT INTO guild_trial_battle (battle_id, guild_id, activity_id, period_key, guild_period_key, initiator_player_id,
                                   state, settle_result, rewarded_count, created_ms, settled_ms)
   VALUES (?, ?, ?, ?, ?, ?, ?STARTED, 0, 0, ?, 0)
   ON DUPLICATE KEY UPDATE battle_id = battle_id;
   ```
   失败只打 ERROR、计 `guild_trial_register_fail_total`,**仍成功**:战斗已开始,结算 h 步补登记。
9. `Lobby.Finish(id, 2, 3, battleID, 0, nil)`;失败只 WARN(视图 5s 后显示 ServiceBusy,纯展示偏差,参战者已收到 `BattleStartS2C`)。
10. 推 ACTIVITY_CHANGED 给名单其余人;计 `action="launch",result="ok"`;返回视图。

> **2026-10-08 落码修正(B6b-srv2;§6.24–§6.26 合并说明,代码在 `go/guild/internal/logic/activity_trial.go`)**:
>
> 1. **建房的判定次序**:公共前置 → 依赖是否齐全 → 合服闸门 → 公共预检(活动开放 / 帮会等级 / 发起人入帮时长 / **发起人今日次数**)→ 名单规范化 → 权威核对名单 → 物品通道 → 建房。与 §6.24 相比有三处不同:
>    - 发起人今日次数排到名单校验**之前**(沿用 B6a 的 `precheckActivity`,不另写一份预检);
>    - 新增**合服闸门**:帮会所在 zone 正在合服(或闸门读不到)时不许建房,回 `GuildZoneMerging`。这里按缓存快照的 zone 判,只是前置闸;权威的闸门在结算事务里;
>    - 新增**物品通道检查**:历练配了物品奖励,而资产通道关闭(回 `GuildAssetPending`)或发号器未接线(回 `GuildIdGenUnavailable`)时,建房之前就拒绝。放这一局开打,打赢之后物品发不出去。
> 2. **名单核对只认 MySQL,且先判成员、再判在线**(§6.24 第 4、6、7 步合成一步 `verifyTrialRoster`,建房与开战复核共用):
>    - 不用缓存成员表:它可能落后一个代次,刚入帮的人会被误拒、刚被踢的人会被放行;
>    - 先判帮会归属:否则任何人都能把陌生玩家的 id 塞进名单,靠返回的"不在线"来探测他在不在线。
>    - 名单规范化的判定次序:人数超上限 → 含 0 或重复 → 不含发起人 → 人数不足。
> 3. **同意之前查一次合服闸门**(它可能就是凑齐开战的那一票);拒绝、取消不查,让房间能被主动解散。房间不存在、属于别的帮、本人不在名单,一律回 `GuildTrialInviteExpired`(分得更细会泄露别人的房间状态)。
> 4. **调 match 的预算** = `min(MatchRpc.Timeout, 请求剩余时间 − 500ms)`,不足 300ms 不调、房间以 `GuildTrialServiceBusy` 结束。也就是"剩余不足 800ms 不调"。§6.26 第 5 步的 `HandlerBudget − since(start)` 作废(没有 HandlerBudget)。`MatchRpc.Timeout` 本身不许小于这个 300ms(启动校验,§6.22 落码修正第 3 点),所以"不调"只可能来自请求剩余时间不够,不会来自配置。
> 5. **登记不是自动提交的 upsert**(§6.26 第 8 步的 SQL 作废),是一个短事务:锁帮会行 → 普通读对局行 → 缺行才插(`RegisterTrialBattle`)。原因见 92-handoff §12.2 的 B6b 落码修正:对局表的每个写者都要先持有该帮的帮会行锁。帮会恰好在这一刻被解散不算登记失败。
> 6. **开战成功之后的两步用独立预算**:登记对局、把房间写成 LAUNCHED 共用一个 2s 预算,**不继承请求的取消与截止**。开战已是事实,客户端此刻断开或请求预算耗尽,都不该让这一局少一行登记。
> 7. 开战复核里读"发起人今日次数"失败时按 0 次处理:这一步只为不让明知没次数的人白开一局,权威判定在结算事务。
> 8. 指标多一个 `action="launch"`,与 `respond` 分开计(§6.35 的落码修正)。

## 6.27 崩溃与并发窗口(房间)

| # | 场景 | 结果 |
|---|---|---|
| L1 | 建房后、推送前崩溃 / 推送丢失 | 被邀请人打开活动页即看到邀请;30s 后自然过期 ✓ |
| L2 | 最后两人几乎同时同意 | Lua 原子;只有一个调用拿到 2 负责开战,另一个拿到 1 或 -3(已同意)→ 成功 ✓ |
| L3 | LAUNCHING 后、调 match 前崩溃 | 5s 后折算 ENDED(ServiceBusy);成员可重新建房 ✓ |
| L4 | match 已返回、登记与 Finish 前崩溃 | 战斗照常;结算 h 步补登记 ✓;房间展示为 ServiceBusy(偏差,接受) |
| L5 | 被邀请人同意后下线 / 进别的战斗 / 被踢 | 开战复核或 match 预检拒绝 → ENDED,原因带人名 ✓ |
| L6 | 骚扰:反复邀请同一人 | 每人同时只在一个有效房间;发起人建房冷却 10s;被邀请人可拒绝;写限流 5/s ✓ |
| L7 | guild 全局 Redis 故障 | 建房 / 响应返回 err;视图不填 `trial_lobby` ✓ |
| L8 | Redis 被清空 | 房间全失效,seq 回卷由 -6 分支兜住 ✓ |

> **2026-10-08 落码修正(B6b-srv2)**:上表补一行,并订正 L4。
>
> | # | 场景 | 结果 |
> |---|---|---|
> | L4(订正) | match 已返回、登记与 Finish 前崩溃,或登记失败 | 战斗照常;结果到达时结算补登记 ✓。**在结果到达之前巡检器看不见这一局**(巡检只扫登记行);登记失败计 `guild_trial_register_fail_total` |
> | L9(新增) | 调 match 超时,guild 判为开战失败(房间 ENDED / ServiceBusy),而 match 其实已经建票开战 | 没有登记行;结果事件到达时结算补登记并照常发奖 ✓。结果事件若同时丢失,这一局只能靠 battle 的重发(10s × 30 次)送达,巡检器兜不到 —— 已知缺口,接受(需要 match 超时与 Kafka 丢事件同时发生) |
>
> LAUNCHING 的窗口 5s(`trialLaunchWindow`)必须大于整请求业务预算(3.5s):拿到开战权的那次请求还没走完,房间不能先被折算成"开战失败"。

<!-- s6_activities_part8.md -->

# S6 帮会活动 — 第 8 部分:同道历练(B6b)结果消费、结算事务、待入队循环、巡检器

## 6.28 结果消费者 `go/guild/internal/kafka/trial_result_consumer.go`

```go
type TrialSettleOutcome uint8 // Settled / Duplicate / GuildGone / BadContext / ContextMismatch / Poison / Skipped
type TrialResultHandler func(ctx context.Context, ev *kafkapb.BattleResultEvent) (TrialSettleOutcome, error)
type trialReader interface {
    FetchMessage(ctx context.Context) (kafka.Message, error)
    CommitMessages(ctx context.Context, msgs ...kafka.Message) error
}
func StartTrialResultConsumer(ctx context.Context, brokers []string, cfg config.TrialResultConf, handle TrialResultHandler) error
func runTrialResultConsumer(ctx context.Context, r trialReader, handle TrialResultHandler)   // 可测
```

结构照 `go/match/internal/kafka/result_consumer.go:55-117`:`EnsureTopics`(RetentionMs 7×24×3600×1000,与 match 一致)、`StartOffset: FirstOffset`、`CommitInterval: 0`,在 `safego.Go("guild.kafka.trial_results")` 中运行。每条消息:

1. 拉取失败:退避 1s 重拉。
2. 反序列化失败:ERROR,计 `decode_error`,提交后继续。
3. `ev.ActivityContext == nil` 或 `Kind != GUILD_TRIAL`:直接提交,不计数。
4. 否则循环调 handler:
   - 返回 nil error → 提交 offset;
   - 返回**暂时性**错误(MySQL 驱动错误、1213/1205 重试耗尽、Redis 错误、号段不可用)→ 按 1s、2s、4s… 退避(上限 30s)重调,不提交;ctx 结束则退出不提交;
   - handler 内部已把**确定性**错误(`errActivityPoison`)转成 Poison 终态并返回 nil error,消费者照常提交。

启动:`guild.go` 装配 `logic.WithActivities` 之后(2026-09-28 落码修正,原文写 `EnableActivities`)、`TrialResultActive()` 为真时启动;首次失败(Kafka 未就绪)照 `match_service.go:78-98` 每 30s 重试,不拒绝启动。

> **2026-10-08 落码修正(B6b-srv2;`go/guild/internal/kafka/trial_result_consumer.go` + `go/guild/guild.go`)**:消费语义与正文一致(逐条同步提交、暂时性失败不提交并按 1s、2s、4s … 封顶 30s 退避、不设次数上限),接口形状与几处细节不同。
>
> **接口(以代码为准)**:
>
> ```go
> type TrialResultConsumerConfig struct { Brokers []string; Topic, GroupID string; Partitions int32 }
> // nil = 有了定论,提交位点;error = 暂时性失败,不提交,退避后带同一条消息重调。
> type TrialResultHandler func(ctx context.Context, ev *kafkapb.BattleResultEvent) error
> type TrialResultCounters struct { DecodeError, HandlerRetry func() }
> func NewTrialResultConsumer(cfg TrialResultConsumerConfig, handle TrialResultHandler, counters TrialResultCounters) (*TrialResultConsumer, error)
> func (c *TrialResultConsumer) Run(ctx context.Context)   // 阻塞到 ctx 结束
> ```
>
> 1. **不 import `internal/logic` 与 `internal/config`**(写法同 match 的结果消费者):`svc` 已经 import 了本包,再从这里指回 logic,logic 就永远不能依赖 svc。结算入口与两个计数出口由 `guild.go` 以回调注入;`TrialSettleOutcome` 定义在 logic 包(§6.29),消费者不看它,只看 error。
> 2. **销账不在消费者里**。删 SharedRedis 的 `battle:activity_result:{battle_id}`、幂等闸门、毒消息标记都在 `SettleTrialResult` 里(只有一处权威)。消费者只决定"提交位点"还是"退避重调",不碰 MySQL 和 Redis。
> 3. **消费者先过滤**:`activity_context` 为空、或 `kind != GUILD_TRIAL` 的结果直接提交,不调 handler(与正文第 3 步相同)。上下文残缺但 kind 是历练的仍交给 handler,由它判成"上下文不可用"并销账。
> 4. **`Run` 是阻塞的,由 `guild.go` 放进 `safego.Go("guild.kafka.trial_results")`**,并返回一个 stop:取消 ctx 并等 goroutine 退出。stop 排在 `svcCtx.Stop`(关 MySQL / Redis)之前执行,也排在资产通道的 stop 之前(结算的同步投递用的是那条 Loop)。正文的 `StartTrialResultConsumer(...) error` 没有"等它退出"这一步。
> 5. **确保 topic 失败的 30s 重试放在消费者内部**(`waitForTopic`),不在 `guild.go`。"[GuildTrial] Trial result consumer started topic=… group=…"这一行在**真正连上 Kafka、建好 reader 时**才打;`guild.go` 起 goroutine 时另打一行"历练结果消费已安排"。Kafka 没起时只会看到后者与每 30s 一条 ERROR。
> 6. **纵深防御三条**(正文没有):
>    - 单次调 handler 带 30s 上限(`trialResultHandleTimeout`):某个依赖把调用挂住时,到点按一次暂时性失败处理,留下日志与计数,而不是一个不出声的、永远停住的消费者;
>    - handler 的 panic 只算一次暂时性失败(`safego.Run`),消费 goroutine 不死。否则 reader 关闭 → 重平衡 → 别的副本接手同一条消息 → 同样 panic,最后全服没有消费者;
>    - 确保 topic 的调用(sarama 管理连接,不接受 ctx)放在单独的协程里,ctx 结束时把它丢下,不拖住进程退出。
> 7. **拉取出错只在自己的 ctx 结束时退出**。reader 回 `io.EOF`(被关闭)时退出并打 ERROR;其余错误(含 ctx 未结束时的 `context.Canceled`)一律 1s 后重拉。match 的写法在后一种情况下会直接退出,这里没有照搬。
> 8. **为什么不设重试次数上限**(与 AGENTS §11.3 的偏离,代码头注释有同样的说明):跳过一条消息 = 这一局的帮贡、资金、物品永久不发。
>    **代价(2026-10-08 评审修复,订正影响面)**:停下来的是**这个 guild 副本的整个历练结果消费,不只是那条消息所在的分区**。消费是单协程串行的 —— `consume` 是唯一取消息的循环,重调就发生在这个协程里;kafka-go 的消费组 reader 把本进程分到的全部分区汇进同一个 `FetchMessage`,卡住期间一条也不再取。所以:
>    - 只有一个 guild 副本时(当前的实际部署形态,它独占 3 个分区),一条卡住的结果让**全服**的历练结算都停在 Kafka 这条路上;多副本时是该副本名下的那几个分区。reader 的心跳在它自己的协程里照常发,不会触发重平衡把分区让给别的副本。
>    - 这段时间里,**已登记**的对局由巡检器在登记 420s 之后从结果记录兜底结算(另一个协程,同一个 `SettleTrialResult`),比平时晚几分钟到账;**没有登记行**的对局(§6.27 L4 / L9)只能等消费恢复。不丢奖。
>    - battle 对每一局未销账的结果每 10s 重发一次、至多 30 次,这些副本在消费恢复后各走一遍 Duplicate。
>    - **为什么不按分区隔离(v1 的取舍)**:topic 的 key 是 battle_id,分区与 zone / 帮会没有对应关系。最现实的长时间卡住是某个 zone 合服,它的在途对局散在每个分区上,隔离换不来"别的 zone 不受影响";而 kafka-go 的消费组 reader 不能按分区暂停,要隔离就得在进程内无上限地缓存被卡分区的后续消息。v1 接受这个影响面,靠巡检器兜底与 §6.35a 场景一的人工出口。
>    - `trial_result_consumer_test.go` 的 `TestTrialConsumer_RetryingMessageHoldsBackOtherPartitions` 把这个现状钉住:改成按分区隔离时要先改这里与 §6.35a。
> 9. **逐条同步提交对无关消息也成立**:match-results 里的普通对局每条都要一次提交往返。这是照搬 match 的写法,好处是"消费组 lag = 0"是可信的验收判据;吞吐未经测量,新消费组首次从头消费 7 天存量时会慢(§6.34 T12)。

## 6.29 结算 `GuildLogic.SettleTrialResult(ctx, ev) (TrialSettleOutcome, error)`

消费者与巡检器共用。

1. `actx := ev.ActivityContext`;`battle_id`、`guild_id`、`activity_id`、`period_key`、`guild_period_key` 任一为 0,或 `ev.MatchMode != PVE_TEAM` → ERROR,计 `bad_context`;`battle_id != 0` 时 `ackResult(battle_id)`;返回 `BadContext, nil`。
2. `row := activity.Row(actx.ActivityId)`;`cfgOK := row != nil && row.Type == 3`;为假 → ERROR,结果记 `CONFIG_MISSING`,不发奖。
3. `win := ev.Outcome == BATTLE_OUTCOME_SIDE_A_WIN`。
4. `candidates` = `team_index == 0` 的玩家 − `fled_player_ids` − `dead_player_ids`(U2 默认),去重升序。
5. `win && cfgOK`:`bundle, err := BuildRewardBundle(row.RewardId)`;err → `markPoison`(6.31)。bundle 非空时对每个候选人事务外 `EnsureSeqRow` 并取一个 opID;出错 → 返回暂时性 err(已取的 id 浪费,不影响正确性)。
6. `repo.SettleTrialBattleTx(ctx, in)`(6.30),`withActivityTxRetry` 含 `errRetryTx` 最多 3 次。返回 `errActivityPoison` → `markPoison`;其它 err → 返回暂时性 err。
7. 提交后(或 Duplicate / GuildGone / ContextMismatch):
   - `ackResult(battle_id)`:`LocatorRedis.Del("battle:activity_result:{battle_id}")`,失败只 WARN(battle 会重发,再走 Duplicate);
   - 有变更 → `invalidateGuildCache`;
   - 对每个入队 op 按 6.6 预算 `ProcessOne`(消费者无 RPC 截止,`HandlerBudget` 从 handler 开始算);
   - 推送:`FundsGranted` → ACTIVITY_CHANGED 给全帮在线成员;否则只给 `team_index==0` 的参战者;
   - 计指标。

> **2026-10-08 落码修正(B6b-srv2;`logic/activity_trial.go` 的 `SettleTrialResult`)**:
>
> 1. **返回语义**(消费者与巡检器都按它办):`error == nil` → 这条结果处理完了,可以提交位点;`error != nil` → 暂时性失败,什么都没提交、没有销账,退避后重调。每次调用都重取"现在"。
> 2. **去向多一种 `Skipped`**:没有活动上下文、或不是 `GUILD_TRIAL` 的事件回 `(Skipped, nil)`,**不销账**(别的活动类型的结果记录不归 guild 删)。§6.40 的 `TestSettleFiltersEvents` 把这两种写成 `BadContext`,以这里为准。`BadContext` 只指"是历练,但上下文残缺或对局模式不是 PVE_TEAM"。
> 3. **候选集合按 U2**:team 0 的玩家 − 逃跑者,去重升序,阵亡者在内(第 4 步的"− dead_player_ids"作废)。id 为 0 的直接丢弃。
> 4. **不在事务外建 seq 行**(第 5 步的 `EnsureSeqRow` 作废):seq 行由结算事务在锁住成员行之后建。事务前只做两件事:为每位候选人发一个 op_id、生成一个租约令牌。
> 5. **不看资产通道开没开**:建房时已拒绝"通道关着还带物品"的历练;开战之后通道才被关掉的,指令行照插、保持 PENDING,通道重新打开后由重投循环投递。
> 6. **传合服闸门**(`Fence`):帮会所在 zone 正在合服时回暂时性错误,合服结束后照常结算。
> 7. **确定性失败的范围**比正文宽:仓储回 `ErrTrialInputInvalid`(候选人超过 16、配表 `daily_limit` 为 0 等)或 `ErrActivityPoison`(帮贡 / 资金溢出、**结果过旧**)、奖励包构建或序列化失败,都走毒消息(§6.31)。
> 8. **提交后的同步投递有合计上限**:全部物品指令合计 `SyncBudget + 1000ms`(约 3.5s),逐个顺序投,单个剩余不足 300ms 就不投、交给重投循环。不打 `withSyncDelivery` 标记(没有调用方拿着回包,终结时要照常推 `DELIVERY_DONE`)。
> 9. 推送的收件人:计了帮会资金 → 全帮成员;否则只给己方参战者。
> 10. **入口处先做一次终态预读**(2026-10-08 评审修复;`trialSettledBefore`,排在第 1 步的上下文校验之后、第 2 步之前):
>     用 `ActivityRepo.TrialBattle(battle_id)` 普通读对局行,**行已是 SETTLED 且 `guild_id` 与结果相符** → 直接销账、计 `duplicate`、回 `(Duplicate, nil)`,不构建奖励包、不发号、不开事务。
>     - **为什么不持锁也权威**:SETTLED 是不可变终态。写对局行的五条路径(登记 / 结算 / 标毒 / 判过期 / 解散)没有一条会改或删 SETTLED 行。读到别的状态(没有行、STARTED、EXPIRED、登记在别的帮名下)**不下结论**,照常往下走,由事务里持帮会行锁的闸门判。它是事务之外的自动提交读,不取任何锁,不改变 92-handoff §12.4 的取锁序列。
>     - **为什么要有**:原先唯一的幂等闸门在事务里,而且排在合服闸门之后;事务之前还有构建奖励包与发号。这三步任何一步持续失败,"把对局行手工写成终态"(§6.35a 做法 A)就救不了;battle 落在同一分区里的重发副本(至多 30 份,逐字节相同)也会一份接一份地以同样的原因重新卡住消费。预读之后,终态行对预读**之后**任何位置的失败都是出口,重复副本也不再烧号、不再抢帮会行锁、合服期间不再被闸门拦成暂时性失败。
>     - 预读本身读失败(库故障)按暂时性错误返回,不烧号、不销账。
>     - 帮会已解散而对局行是 SETTLED 的重复结果,现在计 `duplicate`(原先走到事务里计 `guild_gone`);两者都是"已有定论",只是指标取值不同。
>     - 用例:`TestSettleShortCircuitsAlreadySettledBattles`(发号器是坏的、事务一进就回"正在合服",终态行仍然让结果走掉)、`TestSettlePreReadOnlyTrustsSettledRows`。

## 6.30 事务 `SettleTrialBattleTx`(按全库锁序)

```sql
-- a. 帮会行
SELECT level FROM guild WHERE guild_id=? FOR UPDATE;
--    无行 → 回滚,走"帮会已解散"分支(见下)

-- 仅 win && cfgOK && len(candidates)>0 时执行 b–g:
-- b. 候选人成员行(升序)
SELECT player_id FROM guild_member WHERE guild_id=? AND player_id IN (…) ORDER BY player_id FOR UPDATE;
--    eligible = candidates ∩ 查到的行(战后退帮者无奖励)

-- c. 每日计数:非锁定读,只决定名单;权威判定在 e 步
SELECT player_id, used_count FROM guild_daily_counter
 WHERE counter_kind=3 AND ref_id=? AND period_key=? AND player_id IN (…);
--    rewarded = eligible 中 used_count < daily_limit 的人(无行视为 0);测试钩子 settleAfterCounterReadHook 在此

-- d. 物品(bundle 非空,按 player_id 升序逐人):enqueueActivityRewardTx
--    ErrTooManyPending → 该人记入 owedList(不写 op 行),继续下一人

-- e. 每人带上限的 upsert(SQL 同 6.11.2 d 步,period_key = actx.period_key)
--    任一 RowsAffected=0 → errRetryTx,整事务回滚重来(快照读可能落后,重试拿新快照)

-- f. 帮会资金(len(rewarded)>0 且 guild_funds>0;period_key = actx.guild_period_key)
INSERT INTO guild_activity_progress (guild_id, activity_id, period_key, progress_count, threshold_reached_ms, funds_granted, updated_ms)
VALUES (?, ?, ?, 0, 0, 0, ?) ON DUPLICATE KEY UPDATE updated_ms = ?;
SELECT progress_count FROM guild_activity_progress WHERE guild_id=? AND activity_id=? AND period_key=? FOR UPDATE;
--    progress_count < guild_threshold 时:
UPDATE guild SET funds = funds + ? WHERE guild_id=? AND funds <= ?;     -- RowsAffected 0 → errActivityPoison
UPDATE guild_activity_progress SET progress_count = progress_count + 1 WHERE guild_id=? AND activity_id=? AND period_key=?;

-- g. rewarded 每人帮贡 UPDATE(同 6.11.2 g 步;RowsAffected 0 → errActivityPoison)

-- h. 幂等闸门(无论输赢)
INSERT INTO guild_trial_battle (battle_id, guild_id, activity_id, period_key, guild_period_key, initiator_player_id,
                                state, settle_result, rewarded_count, created_ms, settled_ms)
VALUES (?, ?, ?, ?, ?, ?, ?STARTED, 0, 0, ?, 0) ON DUPLICATE KEY UPDATE battle_id = battle_id;
SELECT guild_id, state FROM guild_trial_battle WHERE battle_id=? FOR UPDATE;
--    state = SETTLED → ROLLBACK,Duplicate(前面所有奖励随之撤销)
--    guild_id ≠ actx.guild_id → ROLLBACK,ERROR,ContextMismatch(返回 nil)
--    state ∈ {STARTED, EXPIRED} → 继续(迟到的结果照常结算 EXPIRED 行)
UPDATE guild_trial_battle SET state=?SETTLED, settle_result=?, rewarded_count=?, settled_ms=? WHERE battle_id=?;

-- i. 待入队物品(owedList 非空;位置 10,在 h 之后)
INSERT INTO guild_trial_reward_owed (player_id, battle_id, guild_id, activity_id, period_key, payload, attempts, created_ms)
VALUES (?, ?, ?, ?, ?, ?, 0, ?);   -- 每人一行,升序;h 已保证首次结算,1062 视为暂时性 err
COMMIT;
```

- 幂等检查放最后是锁序要求;同帮结算先拿 guild 行锁彼此串行,重复消息代价只是一次多余事务。
- settle_result:win → WIN;非 win → LOSS;`!cfgOK` → CONFIG_MISSING(b–g、i 跳过)。
- `created_ms` 补插时取 `ev.finished_at_ms`,为 0 取 now。
- **"帮会已解散"分支**:单独事务只写一张表:
  ```sql
  INSERT INTO guild_trial_battle (battle_id, guild_id, activity_id, period_key, guild_period_key, initiator_player_id,
                                  state, settle_result, rewarded_count, created_ms, settled_ms)
  VALUES (?, ?, ?, ?, ?, ?, ?SETTLED, ?GUILD_GONE, 0, ?, ?)
  ON DUPLICATE KEY UPDATE settled_ms = IF(state = ?SETTLED, settled_ms, VALUES(settled_ms)),
                          settle_result = IF(state = ?SETTLED, settle_result, VALUES(settle_result)),
                          state = ?SETTLED;
  ```
  `state` 必须写在最后(前两列要读旧 state)。

> **2026-10-08 落码修正(B6b-srv2;`go/guild/internal/data/activity_repo.go` 的 `SettleTrialBattleTx`)**:**本节的 SQL 顺序已作废**,它写于死锁修复之前。权威的取锁序列与不成环论证在 `activity_repo.go` 文件头(第 7–11 条)、`tables.go` 的 `Tables()` 注释与 92-handoff §12.2 / §12.4 的 B6b 落码修正,这里只列与正文不同的结论。
>
> **实际顺序**(记号:G 帮会行、M 成员行、Q 玩家 seq 行、O 资产指令行、C 计数行、P 活动进度行、T 对局行、W 待入队行;表间全序 G < M < Q < O < C < P < T < W):
>
> ```
> G FOR UPDATE → 合服闸门 → [T 普通读:已结算 → Duplicate;属于别帮 → ContextMismatch]
> → M(候选人,player_id 升序逐行点锁;不在帮的跳过)
> → Q(合格者升序:缺行在事务内建,再点锁 —— 碰 O 之前锁完全部 Q)
> → [C 普通读:各人开战那个游戏日的已用次数,未满者得奖]
> → O(得奖者升序逐人插新行;未决已满 16 条的不插,记入待入队名单)
> → C(得奖者升序,带上限 upsert)→ P(upsert + 主键点锁读回)
> → 再写已持有的 G.funds / P 的胜场计数 / M 的帮贡
> → T(缺行则插入终态行;有行则主键点锁后点改)→ W(待入队名单升序插新行)
> ```
>
> | # | 与正文的不同 | 原因 |
> |---|---|---|
> | 1 | **幂等判定提到事务开头**,用普通读(正文 h 步放在最后) | 对局行的每个写者都先持该帮的 G 行锁,持着 G 之后的普通读就是权威的;重复的结果事件不必先把发奖做一遍再回滚 |
> | 2 | **先锁完全部 Q,再逐人插 O**(正文 d 步是"逐人 Q → O") | 严格守 Q < O 的全序,不依赖 `tables.go` 预先登记的"新插 O 行"例外(那条例外没有采用) |
> | 3 | **得奖名单在持有 Q 之后读计数来定**(正文 c 步在锁 Q 之前读) | 活动计数行的每个写者都先持同一把 Q,读到的值在提交前不会被别人改;upsert 再判"达上限"只在有人绕过 Q 时出现,那时回 `errRetryTx` 整事务重跑 |
> | 4 | **帮会已解散时什么都不写**(正文的"单表补插 SETTLED/GUILD_GONE"作废) | 没有 G 行就没有守卫;不持守卫的 upsert,消费者与巡检器同时处理同一局时在 TiDB 上会各持一半锁。`GUILD_TRIAL_SETTLE_RESULT_GUILD_GONE = 3` 保留不写,结果只进日志与指标 |
> | 5 | **新增"结果过旧"判定** → `ErrActivityPoison` | 结算写的是**开战日**的计数行。开战日的游戏日键 ≤ `DayKey(now − 8 天 + 1 小时)` 时,那一行可能已被计数行清理删掉,不能再写。只影响在 guild 这里滞留约 7 天以上的结果 |
> | 6 | 对局行缺行时用**普通 INSERT**,不是 upsert | 同帮没有第二个插入者;撞键只可能来自带着别的 guild_id 的事件,那要报出来 |
> | 7 | 待入队行(i 步)撞键不会出现 | 幂等闸门已保证是首次结算 |
> | 8 | 候选人上限 16(`maxTrialCandidates`),超过回 `ErrTrialInputInvalid` | 给事务大小封顶;历练队伍至多 5 人 |
>
> 结算事务的子预算是否够用**未经测量**:5 人满编约 50–60 条主键点语句,p99 要在真库回归里量。

## 6.31 毒消息 `markPoison(ctx, ev, cause)`

同上"已解散"分支的单表写法,`settle_result=?POISON`;成功后 `ackResult`,ERROR 日志带 battle_id、guild_id 与 cause,计 `poison`,返回 `(Poison, nil)`。单表写失败 → 返回暂时性 err(下轮再试)。确定性错误来源:资金或帮贡溢出、`BuildRewardBundle` 出错、`proto.Marshal` 出错。运维据日志人工补发(runbook 写明)。

> **2026-10-08 落码修正(B6b-srv2;`data.MarkTrialBattlePoison` + `logic.poisonTrialBattle`)**:
>
> 1. **标记是一个短事务**,不是单表 upsert:锁帮会行 → 普通读对局行 → 缺行则插入终态行、有行则主键点锁后点改成 `SETTLED / POISON`。理由同 §6.30 的第 4 条。
> 2. **标记有五种去向,都算"这一局不必再处理"**(销账、提交位点):
>
>    | 去向 | 含义 | 对外结果 |
>    |---|---|---|
>    | Done | 本次写成了 `SETTLED / POISON` | `poison`,ERROR 日志,**需人工核对** |
>    | Missing | 没有登记行,入参又不够补一行(巡检器只有 battle_id、guild_id) | `poison`,ERROR 日志,只能靠日志追 |
>    | AlreadySettled | 这一局其实早已结算,这次的"坏"只是一条重复消息的坏 | `duplicate`,什么都不用补 |
>    | GuildGone | 帮会已解散,不写任何行 | `guild_gone` |
>    | Mismatch | 登记在别的帮名下 | `context_mismatch` |
>
> 3. **确定性错误的来源**(比正文多三类):帮贡或资金相加溢出、奖励包构建失败、奖励包序列化失败、**结果过旧**(§6.30 第 5 条)、**输入畸形**(候选人超过 16、配表行 `daily_limit` 为 0 等)、巡检器读到的结果记录解不开或描述的不是这一局。
> 4. 标记本身遇到库故障或写冲突时回暂时性错误,不销账,调用方下一轮再来。
> 5. 排查与人工补发见 §6.35a。

## 6.32 待入队循环 `OwedRewardLoop`(`go/guild/internal/logic/trial_background.go`)

每个 guild 实例每 `OwedLoopIntervalSeconds`(10s)跑一轮:
1. `SELECT player_id, battle_id, activity_id, period_key, payload FROM guild_trial_reward_owed ORDER BY created_ms LIMIT 50`(idx_0)。
2. 每行:事务外 `EnsureSeqRow`、取 opID(失败本轮结束);事务:
   ```sql
   BEGIN;
   -- AllocateSeq(位置 5、6)→ ErrTooManyPending:ROLLBACK;autocommit UPDATE … SET attempts=attempts+1;计 still_full;下一行
   -- 插 op 行:同 6.9 各列,payload 原样,next_attempt_ms = now(重投循环立刻领取)
   DELETE FROM guild_trial_reward_owed WHERE player_id=? AND battle_id=?;   -- 位置 10;RowsAffected 0 → ROLLBACK(别的实例已转)
   COMMIT;
   ```
3. 计 `guild_trial_owed_total{result="converted|still_full|error"}`;每轮末 `guild_trial_owed_rows` gauge = `SELECT COUNT(*)`(上限 10000 行时只报 10000)。

> **2026-10-08 落码修正(B6b-srv2;`logic/trial_background.go` 的 `owedRewardLoop` + `data.ConvertOwedReward`)**:
>
> 1. **翻页读完,带游标轮转**:一页 50 行,一轮最多看 500 行;看不完时下一轮从游标处接着看,读到表尾回到表头。正文的"每轮只取最早 50 行"会让队头一批背包长期满着的玩家饿死排在后面的人。
> 2. **同一玩家本轮判过"仍满"后,他名下的其余行本轮不再尝试**(同一个窗口,结论相同,省掉注定回滚的事务)。
> 3. **不在事务外建 seq 行**(第 2 步的 `EnsureSeqRow` 作废):有待入队行就一定已有 seq 行。转换的取锁序列是 Q → 插 O → 完整主键点删 W。
> 4. **资产通道关闭或发号器未接线时整轮跳过**,计 `result="skipped"`,行原样留着(转了也没人投递 / 发不出号)。发号失败时本轮到此为止,游标停在这一行之前。
> 5. **去向多两种**:`gone`(别的副本刚转走,整体回滚)、`skipped`(上一条)。`still_full` 时待入队行的 `attempts` +1(尽力而为,只作诊断)。
> 6. 每个副本都跑这个循环,**靠幂等而不是互斥**:同一行的两个转换者先在 Q 上串行,后到者点删影响 0 行即整体回滚。
> 7. 历练关着时照常跑:关之前结算留下的待入队物品仍要处理完。

## 6.33 巡检器 `TrialSweeper`(同文件)

每 `TrialSweepIntervalSeconds`(60s);先 `SET guild:trial:sweep:lease <实例 id> NX PX 55000`(全局 Redis),抢不到本轮跳过。
1. `SELECT battle_id, guild_id, created_ms FROM guild_trial_battle WHERE state=?STARTED AND created_ms < ? ORDER BY created_ms LIMIT 50`(idx_1;参数 = now − Overdue×1000)。
2. 每行 `GET battle:activity_result:{battle_id}`(LocatorRedis):
   - Redis 出错 → WARN,本轮结束;
   - 有记录 → 反序列化(失败 → `markPoison`)→ `SettleTrialResult` → 计 `sweeper_recovered`;
   - 无记录且 `created_ms < now − Abandon×1000` → `UPDATE guild_trial_battle SET state=?EXPIRED, settled_ms=? WHERE battle_id=? AND state=?STARTED`,计 `sweeper_expired`;
   - 无记录但未到 Abandon → 计入本轮 overdue 数。
3. `guild_trial_result_overdue` gauge = 本轮 overdue 数。告警:>0 持续 10 分钟。

> **2026-10-08 落码修正(B6b-srv2;`logic/trial_background.go` 的 `trialSweepRound`)**:
>
> 1. **每轮最多看 200 条**(正文 50)。候选按登记时刻升序,排在最前面的往往是"gather 失败、永远等不来结果"的局,要等到判过期才离开候选;批量太小会把后面有结果记录可救的局挡住。每条候选只是一次 Redis GET。队头堆积超过 200 条无记录对局时,后面的仍要等它们过期 —— 已知局限。
> 2. **租约时长 = 巡检间隔 − 5s**(不短于间隔的一半),不是固定 55000ms:租约不主动释放,必须在下一轮开始前自然到期。租约只为省掉重复劳动,不承担正确性(结算与判过期各自在事务里复核)。
> 3. **没拿到租约的副本把自己的 `guild_trial_result_overdue` 置 0**;告警要取各副本的最大值。
> 4. **判过期是一个短事务**(`ExpireTrialBattle`):锁帮会行 → 普通读对局行 → 仍是 STARTED 才点锁后点改。帮会已解散时不写(解散已删掉它的在途行)。正文的自动提交 UPDATE 作废。
> 5. **结果记录解不开、或它描述的不是这一局**(battle_id 不符、不是历练上下文):标成 POISON 并销账。否则它会永远停在候选里(有记录就不会被判过期)。
> 6. 读结果记录出错时**本轮到此为止**(与正文相同):读不到不等于没有记录,不能据此判过期。
> 7. 首轮在 `[0, 间隔)` 内随机延迟,把多副本错开;单轮 panic 只丢那一轮。历练关着时照常跑。
> 8. **按结果记录结算某一局时再兜一层 panic**(2026-10-08 评审修复):那一局 panic 只丢那一局(本轮不算处理完,记录原样留着,下一轮再试),同一轮里排在它后面的候选照常结算、照常判过期。候选按登记时刻升序,出问题的局每轮都排在同一个位置;原先只有整轮一层兜底,它会把后面的候选每一轮都截断。计 `safego_panic_total{point="guild.trial_sweeper"}`(与整轮的兜底同一个点位),另打一条 ERROR `sweeper panicked while settling battle …`。用例 `TestTrialSweepSurvivesPanicInOneBattle`。

## 6.34 崩溃与并发窗口(结算)

| # | 场景 | 结果 |
|---|---|---|
| T1 | match 返回后、guild 登记前崩溃 | 结算 h 步补行 ✓ |
| T2 | gather 失败(换场景、掉线、prepare 失败) | 无结果;全员删票解冻;发起人无 battle:lock → 视图不显示"进行中",可立即重开 ✓;行 3600s 后 EXPIRED |
| T3 | battle 在记录写入后丢事件 | battle 重发;仍丢则巡检器从记录结算 ✓ |
| T4 | 结算提交后、提交 offset 前崩溃 | 重放 → h 步 Duplicate ✓ |
| T5 | 重平衡 / 巡检器与消费者同时结算同一局 | guild 行锁串行,后到者 Duplicate ✓ |
| T6 | MySQL 故障 | 暂时性错误退避重试,不提交 ✓;lag 告警 |
| T7 | 结算提交后、ProcessOne 前崩溃 | op PENDING,重投循环投递 ✓ |
| T8 | 某人待发行满 16 条 | 物品写 owed 表,循环有空位后入队,最终到账 ✓ |
| T9 | 确定性错误 | POISON 终态、提交 offset,分区不被卡住 ✓;人工补发 |
| T10 | 战后帮会解散 / 成员退帮 | GUILD_GONE / 无该人奖励 ✓ |
| T11 | guild 停机超过 7 天 | topic 与 Redis 记录都过期,不发奖;巡检器判 EXPIRED;runbook 注明 |
| T12 | 新消费组首次启动从头消费 | 普通对局跳过;带上下文未结算的是真实胜场,补发正确 ✓ |
| T13 | 逃跑 / 阵亡 | 不在候选 ✓(U2);挂机不逃跑且存活的仍算参战,v1 接受 |
| T14 | 跨 05:00 | 用上下文里开战时刻的键 ✓ |

> **2026-10-08 落码修正(B6b-srv2)**:上表按落码订正四行、补五行(T6 / T16 的影响面与 T19 是同日评审修复后的口径)。
>
> | # | 场景 | 结果 |
> |---|---|---|
> | T1(订正) | match 返回后、guild 登记前崩溃(或登记失败) | 结果到达时结算补登记 ✓;结果到达之前巡检器看不见这一局(§6.27 L4 / L9) |
> | T6(订正) | MySQL / Redis 故障、写冲突、**合服闸门**、**号段不可用** | 都是暂时性错误:不提交位点,按 1s … 30s 退避重调,不设次数上限。**这个 guild 副本分到的全部分区都停在这条消息上**(消费是单协程串行的;只有一个副本时就是全服),别的分区、别的 zone 的结果跟着等:已登记的对局由巡检器在登记 420s 后从结果记录兜底,没有登记行的只能等恢复(§6.28 落码修正第 8 点、§6.35a 场景一) |
> | T10(订正) | 战后帮会解散 / 成员退帮 | 解散事务同时删掉本帮全部 STARTED 对局行;结果到达时回 GuildGone,**不落行**,只计指标 `guild_gone`。退帮者无奖励 ✓ |
> | T13(订正) | 逃跑 / 阵亡 | 按 U2:逃跑不在候选,**阵亡在候选** ✓ |
> | T15(新增) | 结果在 guild 这里滞留约 7 天以上才被处理(例如分区卡了很久) | 开战日的计数行可能已被清理 → 判"结果过旧" → POISON,不发奖,转人工 |
> | T16(新增) | 结算代码对某条消息 panic | 只算一次暂时性失败,消费 goroutine 不死;**该副本的结果消费(它分到的全部分区)**停在这条消息上并持续报错(`safego_panic_total{point="guild.kafka.trial_results.handle"}`),影响面同 T6。巡检器按记录结算同一局时也会 panic,但只丢那一局、不挡同一轮里别的候选(§6.33 落码修正第 8 点)。出口见 §6.35a 场景一 |
> | T19(新增,2026-10-08 评审修复) | 同一局的结果在分区里有多份:battle 在销账之前每 10s 重发一次(至多 30 次,key = battle_id,同一分区) | 第一份结算之后,其余各份在结算入口的终态预读处回 Duplicate 并销账,不发号、不开事务、不过合服闸门(§6.29 落码修正第 10 点)✓。运维手工把对局行写成终态之后,卡住的那一份与它后面的全部副本同样从这里走掉 |
> | T17(新增) | guild 停机(进程退出)时正在结算 | 事务随 ctx 取消回滚,位点没有提交;重启后重放这条消息,由幂等闸门兜住 ✓ |
> | T18(新增) | 结算已提交、销账(DEL)前崩溃或 DEL 失败 | battle 继续重发 → Duplicate → 再销一次;最坏由 7 天 TTL 兜底 ✓ |

## 6.35 指标(B6b 追加)

| 指标 | 标签 / 说明 |
|---|---|
| `guild_trial_result_total` | `result` ∈ settled_win / settled_loss / duplicate / guild_gone / config_missing / bad_context / context_mismatch / poison / decode_error / handler_retry / sweeper_recovered / sweeper_expired |
| `guild_trial_result_lag_seconds` | 直方图 now − finished_at_ms,桶 0.1 0.5 1 5 30 120 600 |
| `guild_trial_result_overdue` | gauge |
| `guild_trial_owed_total{result}`、`guild_trial_owed_rows` | counter、gauge |
| `guild_trial_register_fail_total` | 无标签 |
| `guild_trial_launch_recovery_total{result}` | 2026-11-05 起:launch 恢复器逐条原件一次检查的去向,`released` / `waiting` / `error` / `undecodable`;另有不按原件计的 `claim_error`(一次到期扫描或认领失败,没发出任何取消)(见 §6.21「2026-11-05 修复」「复审修复」) |

> **2026-10-08 落码修正(B6b-srv2;`logic/activity_metrics.go`)**:指标用 go-zero `core/metric` 注册(不是 promauto),名字与正文相同,取值有增补。label 全部是写死的有限集合,不含 player_id / guild_id / activity_id。
>
> | 指标 | 实际取值 |
> |---|---|
> | `guild_trial_result_total{result}` | 正文 12 个取值不变。`decode_error`、`handler_retry` 由消费者经回调计(每次重调计一次);`sweeper_*` 由巡检器计;其余由 `SettleTrialResult` 计。不属于历练的结果(Skipped)不计数 |
> | `guild_trial_owed_total{result}` | `converted` / `still_full` / `gone` / `error` / `skipped`(多 `gone`、`skipped` 两种,见 §6.32 的落码修正) |
> | `guild_trial_result_overdue` | 只有持有巡检租约的副本报真实值,其余报 0;告警取各副本最大值 |
> | `guild_activity_action_total{type="trial",action,result}` | `action` ∈ `invite` / `respond` / `launch`;`result` 多 `team_invalid` / `cooldown` / `invite_expired` / `service_busy` / `declined` |
> | `guild_activity_reward_total{type="trial",result}` | `enqueued` / `no_items` / `owed`,历练按"人"计 |
> | `guild_activity_funds_granted_total{type="trial"}` | 每个计资金的胜场一次 |
> | `guild_tx_deadlock_total{op}` | `op` 多 `trial_settle` / `trial_register` / `trial_mark` / `trial_owed`。注意 `trial_settle` 在"读到的计数已过期、整事务重跑"时也会 +1,正常运行不触发,但告警分不清它和真死锁 |
> | `safego_panic_total{point}` | 历练相关点位:`guild.kafka.trial_results`、`guild.kafka.trial_results.handle`、`guild.kafka.trial_results.ensure_topic`、`guild.trial_owed_loop`、`guild.trial_sweeper`、`guild.trial_battle_lock_get` |

## 6.35a 运维要点(B6b-srv2,2026-10-08;原 §6.45 第 22 项)

> 原清单把这一段指到 `docs/design/guild-phase2.md`,那个文件不存在,落在这里。
> **本节的命令都未演练**(代码尚未编译、未跑过):首次使用前先在本地环境走一遍。口令不写进任何文件。

### 先看哪三样

| 看什么 | 怎么看 | 正常值 |
|---|---|---|
| 消费是否在跑 | guild 日志搜 `Trial result consumer started topic=match-results group=guild-trial`;`kafka-consumer-groups --bootstrap-server <broker> --describe --group guild-trial` | 有这一行;LAG = 0 |
| 结算去向 | 指标 `guild_trial_result_total{result}` | `settled_win` / `settled_loss` 随对局增长;`duplicate` 偶尔增长属正常(battle 在 guild 销账之前的重发);`poison`、`handler_retry`、`bad_context`、`context_mismatch`、`decode_error` 恒为 0 |
| 一局的状态 | `SELECT * FROM mmorpg_guild.guild_trial_battle WHERE battle_id = <id>;` | `state`:1 进行中 / 2 已结算 / 3 已判过期;`settle_result`:1 胜 / 2 负或平 / 4 配表缺行 / 5 毒消息(3 保留不写) |

结果记录在 match 的 SQL 库:`SELECT decision FROM mmorpg_match.match_battle_completion WHERE battle_id = <id>;`,1 = 打完有结果,2 = 中止,没有行 = battle 还没提交。(2026-10-30 更正:原来的 Redis 键 `battle:activity_result:<battle_id>` 已删除,这一节后面提到的键和重发都按历史记录读。)

### 场景一:结果消费卡住(`handler_retry` 持续上涨、LAG 上涨)

**含义**:某条历练结果的结算一直回暂时性错误。消费者不提交位点、不跳过(跳过 = 这一局的奖励永久不发),按 1s、2s、4s … 封顶 30s 一直重调。

**影响面(2026-10-08 评审修复,订正)**:停下来的是**这个 guild 副本的整个历练结果消费**,不只是日志里 `partition=` 的那个分区。消费是单协程串行的,卡住期间该副本分到的**全部分区**都不再前进(§6.28 落码修正第 8 点)。

- **只有一个 guild 副本时(当前的部署形态,它独占 3 个分区):全服的历练结果都不再从 Kafka 结算**,不是三分之一。多副本时是该副本名下的分区 —— `kafka-consumer-groups … --describe --group guild-trial` 里同一个 CONSUMER-ID 的各行 LAG 一起上涨。
- **已登记的对局**(绝大多数)由巡检器在登记 `TrialResultOverdueSeconds`(默认 420s)之后从结果记录兜底结算,玩家比平时晚几分钟到账;看 `guild_trial_result_total{result="sweeper_recovered"}` 是否在涨。**没有登记行的对局**(开战时登记失败、或 match 超时而实际已开战)只能等消费恢复。两种都不丢奖。
- 这期间 battle 日志里每一局的 `battle_activity_result_resend` 都会重发到 30 次,属于预期;消费恢复后这些副本各回一次 `duplicate`。
- 卡住的那一局自己若有登记行,巡检器在它登记满 420s 之后每轮也会从结果记录再试一次(多半同样失败);失败或 panic 只影响这一局,不挡同一轮里别的对局(§6.33 落码修正第 8 点)。

**第一步,看原因**。guild 日志搜 `Trial result processing failed`(2026-12-18 订正:日志已改英文,原写中文原文),每次重调一条 ERROR,带 `battle=`、`guild=`、`partition=`、`offset=` 与错误原文:

| 错误原文里有 | 原因 | 处理 |
|---|---|---|
| MySQL / Redis 的连接或超时错误、`write conflict`、`read trial battle … before settling` | 依赖故障或瞬时冲突 | 修依赖;恢复后自动继续,不需要人工干预 |
| `zone is merging` | 帮会所在 zone 正在合服(或合服闸门读不到),结算被闸门拦住 | 等合服结束。合服窗口内属于预期,但要知道**这期间别的 zone 的历练结算也在等**(见上面的影响面);建房与"同意"之前已有前置闸,尽量不让新对局开在窗口里。合服时间很长、不能等时按"第二步"做法 A 让这一局出局 |
| `mint asset op id` / `prepare reward ops` | data_service 的号段取不到 | 查 data_service;恢复后自动继续 |
| `not wired` | 装配错误(活动依赖没接上) | 修配置或代码后重启 guild;重启后自动继续,不需要跳过任何消息 |
| `handler panicked` | 结算代码对这条消息 panic(另有一条 `goroutine_panic` 日志带栈) | 代码缺陷,交开发;紧急时按"第二步"做法 A 让这一局出局 |
| 其它,且长时间不变 | 疑似这一局的数据有问题 | 交开发;紧急时按"第二步"做法 A 让这一局出局 |

**第二步,最后手段:让这一局出局**。只在确认"它不会自己好、而消费不能再等"时做。做之前记下日志里的 battle、guild、partition、offset。代价是这一局**不发任何奖励**,事后要人工补发。

- **做法 A(不停服,首选)**:把这一局的对局行手工写成终态。结算在校验完活动上下文之后、做任何别的事之前,先普通读这一行(§6.29 落码修正第 10 点),读到"已结算"即回 Duplicate、销账、提交位点,消费恢复;**排在它后面的同一局的重发副本(至多 30 份)同样在这一步走掉**,不会再卡。
  它对这次预读**之后**任何位置的失败都有效:上表的 `zone is merging`、`mint asset op id` / `prepare reward ops`、"其它",以及 `handler panicked`(构建奖励、发号、结算事务、提交后的任何一步 panic 都在预读之后;预读之前只有上下文字段的判空)。只有两种情况无效,都发生在预读之前或就是预读本身,而且都不该靠跳过解决:`not wired`(修装配后重启)与 `read trial battle … before settling`(库读不了,修库)。
  ```sql
  START TRANSACTION;
  -- 先锁帮会行:对局表的每个写者都要先持它(92-handoff §12.2)。
  -- 查不到这一行 = 帮会已解散。此时没有任何程序路径会再写这一局的行(它们都先锁帮会行,锁不到就不写),
  -- 可以不持帮会行锁直接做下面的 UPDATE / INSERT。
  SELECT guild_id FROM guild WHERE guild_id = <guild_id> FOR UPDATE;
  SELECT state, settle_result FROM guild_trial_battle WHERE battle_id = <battle_id>;
  -- 有行且 state <> 2:
  UPDATE guild_trial_battle SET state = 2, settle_result = 5, rewarded_count = 0, settled_ms = <当前毫秒时间戳>
   WHERE battle_id = <battle_id>;
  -- 没有行(这一局从未登记):补一行终态,各键取自日志或结果事件
  INSERT INTO guild_trial_battle (battle_id, guild_id, activity_id, period_key, guild_period_key, initiator_player_id,
                                  state, settle_result, rewarded_count, created_ms, settled_ms)
  VALUES (<battle_id>, <guild_id>, <activity_id>, <period_key>, <guild_period_key>, <initiator_player_id>, 2, 5, 0, <毫秒>, <毫秒>);
  COMMIT;
  ```
  提交之后等下一次重调(退避封顶 30s),日志出现 `Trial result processed successfully on attempt N`、`handler_retry` 不再上涨即恢复。这一局随后按"场景二"的毒消息处理(没有发任何奖励,需人工补发)。
- **做法 B(要把全部 guild 副本重启两次;只在做法 A 用不上时才考虑)**:把消费组的位点移过这一局。做法 A 用不上的只有上面那两种情况,而它们都该先修装配 / 修库,所以**正常情况下用不到做法 B**;它是给"预读之前的代码出了缺陷、修复版本一时上不了线"留的。
  **同一局的结果在分区里不止一条**(2026-10-08 评审修复,订正:原文写"前移一条、对任何原因都有效",不成立):battle 在结果记录被销账之前每 10s 按原字节重发一次、至多 30 次,key = battle_id,全部落在同一分区、夹在别的对局的结果之间。卡了 5 分钟以上时这一局共有 **31 条**(原始 1 条 + 重发 30 条);只把位点前移一条(`--shift-by 1`),消费者会在下一份副本上以同样的原因再卡住。要一次越过全部副本:
  1. 所有 guild 副本把 `Activity.TrialResult.Enabled` 改成 `false` 并重启(历练随之关闭,帮会其余功能照常);等十几秒,用 `--describe --group guild-trial` 确认该组已没有活跃成员(Kafka 只允许对没有活跃成员的消费组改位点);
  2. 确认这一局的重发已经结束:battle 日志里该 battle_id 的 `battle_activity_result_resend` 不再出现(对局结束约 5 分钟后);
  3. 找出该分区里这一局**最后一份副本**的 offset:
     `kafka-console-consumer --bootstrap-server <broker> --topic match-results --partition <partition> --offset <卡住的 offset> --property print.key=true --property print.offset=true --property print.value=false --timeout-ms 10000`
     输出里 key 等于这个 battle_id 的各行中最大的 offset 记作 L;同时把 [卡住的 offset, L] 之间出现的**别的 key** 抄下来(它们是会被连带跳过的对局);
  4. `kafka-consumer-groups --bootstrap-server <broker> --group guild-trial --topic match-results:<partition> --reset-offsets --to-offset <L + 1> --execute`;
  5. 改回 `Enabled: true` 并重启。
  **代价**:[卡住的 offset, L] 之间别的对局的结果被一并跳过。普通对局不受影响(guild 本来就只提交、不处理它们);其中的历练对局,有登记行的由巡检器在登记 420s 之后从结果记录兜底,没有登记行的要人工补发(对照第 3 步抄下的 key 逐个查 `guild_trial_battle`)。被跳过的这一局自己:有登记行的,巡检器之后每轮都会从结果记录再试一次(同样失败,但只丢它自己、**不挡同一轮里别的对局**),缺陷修好之后自动结算;没有登记行的只能人工补发。

### 场景二:毒消息(`guild_trial_result_total{result="poison"}` 增长)

**含义**:这一局的结算遇到确定性失败,重试多少次都一样。对局被标成 `state=2, settle_result=5`,**没有发任何奖励**,结果记录已销账、位点已提交,不会再自动处理。

**排查**:guild 日志搜 `POISON battle`(ERROR 级),末尾是原因;表里查
```sql
SELECT battle_id, guild_id, activity_id, period_key, initiator_player_id,
       FROM_UNIXTIME(created_ms / 1000) AS created_at, FROM_UNIXTIME(settled_ms / 1000) AS settled_at
  FROM guild_trial_battle WHERE state = 2 AND settle_result = 5 ORDER BY settled_ms DESC LIMIT 50;
```
日志写 `has no registered row to mark` 的局表里查不到(没有登记行可标),只能靠日志。

| 日志里的原因(按从上到下第一个匹配的算) | 说明 | 能否补发 |
|---|---|---|
| `too old to settle` | 结果过旧:它在 guild 这里滞留了约 7 天以上,开战日的次数记录可能已被清理 | 人工核对后补发 |
| `deterministic failure (overflow)`(且没有上一行的文字) | 帮贡或帮会资金相加溢出 uint64。配表有上限,正常不可达 | 先查数据为什么这么大 |
| `build reward bundle` | `GuildActivity.reward_id` 指向的奖励被改坏或删掉 | 修表后人工补发 |
| `marshal reward bundle` | 奖励包序列化失败(代码或数据缺陷) | 交开发 |
| `invalid input`(候选人超过 16、`daily_limit` 为 0 等) | 配表或 battle 回显的数据不合规 | 修正后人工补发 |
| `result record undecodable` / `result record describes battle` | 巡检器读到的结果记录是坏的 | 交开发 |

### 场景三:EXPIRED 局(`state = 3`)与 `guild_trial_result_overdue`

**含义**:这一局登记之后 `TrialAbandonSeconds`(默认 3600s)内既没等到结果事件,SharedRedis 上也没有结果记录,巡检器把它判为过期。**EXPIRED 不是终态**:迟到的结果事件仍会把它结算成 `state=2`。

**绝大多数是正常的**:全员同意之后、进战斗之前有人换场景 / 掉线 / 准备失败,战斗根本没开(§6.34 T2)。这种局不需要处理。

**需要追的三种情况**:

| 现象 | 可能原因 | 怎么确认 |
|---|---|---|
| `guild_trial_result_overdue` 明显高于平时 | 有对局的结果既没到 Kafka 也没落进 Redis。**注意这个数也包含"没打成"的局**:它们在登记后 420s 到 3600s 之间一直算在里面(巡检器分不清"没开打"与"结果丢了"),所以它平时就可能大于 0 | match 日志看该 battle_id 的 gather 是否失败;battle 日志搜该 battle_id;搜 `battle_activity_result_not_durable`(battle 写不进 Redis,降级为只发一次) |
| battle 日志里 `battle_activity_result_resend` **每一局**都重发满 30 次,guild 的 `duplicate` 计数按每局约 30 次增长;结果事件一旦丢失,对局直接 EXPIRED 而不是被巡检器救回 | guild 的 `PlayerLocatorRedis` 与 battle 的 zone Redis **不是同一实例同一 DB**:结算照常(走 Kafka),但 guild 销不掉账、巡检器也读不到记录;活动页的"进行中"也恒不显示 | 对比两边配置;已结算的局在 battle 的 Redis 上 `EXISTS battle:activity_result:<id>` 仍为 1 |
| 个别局 EXPIRED,而玩家说打赢了 | battle 节点在战斗中崩溃,或结果事件与结果记录都丢了 | battle 日志有没有这一局的结束记录 |

```sql
SELECT battle_id, guild_id, initiator_player_id,
       FROM_UNIXTIME(created_ms / 1000) AS created_at, FROM_UNIXTIME(settled_ms / 1000) AS expired_at
  FROM guild_trial_battle WHERE state = 3 ORDER BY created_ms DESC LIMIT 50;
```

巡检器是否在跑:guild 全局 Redis 上 `GET guild:trial:sweep:lease`,值是持有租约的节点 uuid(对照 guild 启动日志 `Guild node registered … uuid=`);该键 TTL 约为巡检间隔 − 5s。确认战斗确实打赢而结果丢失的,按下面的人工补发处理。

### 场景四:待入队物品积压(`guild_trial_owed_rows` 长期不降)

**含义**:结算时某位得奖者"已入队未到账"的物品指令已满 16 条(通常是背包一直满着),他的历练物品先记在 `guild_trial_reward_owed`,后台循环每 `OwedLoopIntervalSeconds`(默认 10s)试一次,有空位就转成正式的物品指令。**帮贡当场已发,只有物品晚到;不会跳过,也不需要人工补发。**

**排查**:看 `guild_trial_owed_total{result}` 哪个取值在涨。

| 取值在涨 | 原因 | 处理 |
|---|---|---|
| `still_full` | 这些玩家的未决指令一直满着 | 查下面两条 SQL;多半是背包满,玩家腾出空间后自动到账 |
| `skipped` | 资产通道关闭(`AssetOp.Enabled=false`)或 op_id 号段没接上 | 打开资产通道 / 修号段;循环在这之前不会转换任何一行 |
| `error` | 读表、发号或转换事务出错 | 看 guild 日志 `owed reward` 相关 ERROR |
| `converted` 在涨而行数不降 | 新的待入队行产生得比转换快 | 看是哪些玩家,同 `still_full` |

```sql
-- 谁在积压、积压了多久
SELECT player_id, COUNT(*) AS owed_rows, MAX(attempts) AS max_attempts,
       FROM_UNIXTIME(MIN(created_ms) / 1000) AS oldest
  FROM guild_trial_reward_owed GROUP BY player_id ORDER BY owed_rows DESC LIMIT 20;
-- 某位玩家挡在前面的未决指令(stream 2 = GUILD_CREDIT,status 1 = PENDING;kind 2 商店 / 3 活动发奖)
SELECT op_id, kind, attempts, last_outcome, last_reason, FROM_UNIXTIME(created_ms / 1000) AS created_at
  FROM guild_asset_op WHERE player_id = <player_id> AND stream = 2 AND status = 1 ORDER BY stream_epoch, seq;
```
未决指令本身卡住(scene 一直回 UNKNOWN)时按 92-handoff §12.8 的 `assetopfix` 处理;指令终结后窗口腾出空位,待入队行会被自动转走。**不要手工删 `guild_trial_reward_owed` 的行**:删了这份物品就真的没了。

### 场景五:launch 原件解不开(`guild_trial_launch_recovery_total{result="undecodable"}` 增长)

(2026-11-05 补,r2-guild#1 复审。**未演练**,首次使用前先在本地环境走一遍。)

**含义**:`guild_trial_launch` 里有一行在途原件(state 1/2)解不开 —— 摘要与原件字节对不上、名单越界或重复、账号非法、state 与 battle_id 矛盾(`data.decodeTrialLaunch`)。只可能来自手工误改、数据损坏,或日后收紧解码规则留下的历史行。恢复器每 2 分钟认领它一次,打一条 ERROR `[GuildTrial] launch original <id> is undecodable, skipped and kept for manual repair; its occupancy stays held` 并计数,不 Hold 排空、不挡别的原件(§6.21「2026-11-05 修复」)。**但这一行自己永远出不去**:重放签名取消要原件原字节,结算、标毒也核不上原件。

**影响面**:这一行名单上的角色在人工处理之前不能建历练房、不能同意邀请(`requireTrialEntryFree` 认 `guild_trial_launch_role` 的 ACTIVE 行),大厅停在 LAUNCHING / LAUNCHED。别的帮会、别的角色不受影响。match 侧的战斗入口占用有租约,到期自己放开,不用处理。

**核对**(只读,guild 库;`<request_id>` 取自 ERROR 日志,大厅号与它相同):

```sql
-- 1. 坏行本身。state 1 开局中 / 2 已登记对局;记下 battle_id。
SELECT request_id, battle_id, state, LENGTH(original_proto) AS original_bytes, HEX(request_digest) AS digest,
       FROM_UNIXTIME(created_ms / 1000) AS created_at, check_attempts, FROM_UNIXTIME(next_check_ms / 1000) AS next_check_at
  FROM guild_trial_launch WHERE request_id = <request_id>;
-- 2. 被它占着的角色。原件解不开时以这张表为名单;state 1 = ACTIVE。
SELECT player_id, account, owner_revision, state FROM guild_trial_launch_role WHERE request_id = <request_id>;
-- 3. 大厅与占位。大厅 state 1 待同意 / 2 开局中 / 3 已开局 / 4 已结束;记下 guild_id。
SELECT lobby_id, guild_id, state, battle_id, FROM_UNIXTIME(launch_deadline_ms / 1000) AS launch_deadline
  FROM guild_trial_lobby WHERE lobby_id = <request_id>;
SELECT player_id, lobby_id FROM guild_trial_lobby_slot WHERE lobby_id = <request_id>;
-- 4. battle_id ≠ 0 时这一局在 guild 的对局行:1 进行中 / 2 已结算 / 3 已判过期。
SELECT state, settle_result FROM guild_trial_battle WHERE battle_id = <battle_id>;
```

**确认 match 侧已终局**(只读 match 库;按 cross-zone-matchmaking.md §13.3,任何 match 表都不手改):

```sql
-- 活动开局意图:kind 2 = 活动,owner_id = 帮会,request_low = request_id。cancelled = 1 是取消墓碑;battle_id 是成局的局号。
SELECT battle_id, cancelled FROM match_direct_intent WHERE kind = 2 AND owner_id = <guild_id> AND request_high = 0 AND request_low = <request_id>;
-- 成局的局:formation state 5 = 已安全中止;completion decision 1 = COMPLETE / 2 = ABORT。
SELECT state FROM match_formation WHERE battle_id = <battle_id>;
SELECT decision, result_published FROM match_battle_completion WHERE battle_id = <battle_id>;
```

只有两种情形可以人工终结:没有意图行,或 `cancelled = 1` 且 `battle_id = 0`(从未成局);formation `state = 5` 且 completion 没有行或 `decision = 2`(作废)。`decision = 1`(COMPLETE)的局有结果、要发奖:**不要终结**,先和开发一起按下面「人工补发」处理结果,再终结占用。意图在、`cancelled = 0`、formation 还在 1~4:战斗还没终局,等。match 侧也卡在 UNKNOWN 时,先走 match 侧的处置(cross-zone-matchmaking.md §13.3;带审计的释放工具另批落地),等它给出终局再回来。

**人工终结**(guild 库,一个事务;动手前把上面几条查询的结果记进工单)。语句顺序与代码的锁序一致(占位 → launch → 角色);报死锁就整段重跑:

```sql
BEGIN;
UPDATE guild_trial_lobby_slot SET lobby_id = 0 WHERE lobby_id = <request_id>;
UPDATE guild_trial_launch SET state = 3, updated_ms = <now_ms> WHERE request_id = <request_id> AND state IN (1, 2);  -- 必须影响 1 行,否则 ROLLBACK
UPDATE guild_trial_launch_role SET state = 2 WHERE request_id = <request_id> AND state = 1;
COMMIT;
```

- **不要动 `guild_trial_lobby` 那一行**:`state` 列与 `view_proto` 里的状态必须一致,只改一边整行就读不出来(`lobbyView` 拒绝)。占位清掉之后这一行谁也找不到,停在 LAUNCHING / LAUNCHED 不影响任何人。写过开局原件的大厅 `due_ms = 0`,后台的到期清理也不会碰它(2026-12-22),留作排查证据。
- **不要删坏行**:state 3 之后恢复器不再认领它(只认领 state 1/2),`undecodable` 计数随之停涨;原字节留作排查证据。
- 对局行(第 4 条)若还是进行中,不用手改:巡检器到时判 EXPIRED。
- 事后核对:第 2 条全是 state 2;名单上的人能再建房;两分钟内 `undecodable` 不再增长。

### 人工补发

**现状:v1 没有补发工具,这是一条欠账。** 下面是补发时必须遵守的口径,动手的人是开发,不是运维手写 SQL。

1. **补给谁**:己方(team 0)参战者 − 逃跑者(阵亡者也算,U2)∩ 结算时仍在本帮 ∩ 开战那个游戏日的历练次数未满。参战名单以结果事件为准:Kafka `match-results`,key = battle_id,保留 7 天;battle 节点日志里同一 battle_id 的结算记录可以交叉核对。
2. **补多少**:按开战时的 `GuildActivity` 行。每人 `personal_contribution` 帮贡;物品按 `reward_id`;帮会资金 `guild_funds`,但同一帮同一游戏日计资金的胜场不超过 `guild_threshold`。
3. **怎么补**:
   - 首选**重放**:把对局行改回 `state=1`,再把原始结果事件重新送进结算(发回 Kafka,或等巡检器从 `match_battle_completion` 读,2026-10-30 起不再有 Redis 键可写回)。这样次数、上限、推送、物品通道全部走正常路径,幂等闸门保证只发一次。**重放工具未做**;在它做出来之前,这一步需要开发协助。结果已超过 7 天的无法重放。
   - 不能重放时由开发出一次性脚本:帮贡改 `guild_member.contribution_total / contribution_balance`、资金改 `guild.funds`,必须在同一事务里按"先帮会行、后成员行"的顺序加锁,提交后失效帮会缓存;物品必须走资产通道(插 `guild_asset_op` 行),不能直接改背包。
   - **不要**直接 `UPDATE` 这两张表了事:帮会缓存不会失效,界面上的数字要等缓存过期才变,而且绕过了取锁顺序。
4. 补发前后都在工单里记下 battle_id、名单、数额与依据。

### 关掉同道历练的正确方式

| 做法 | 玩家看到 | 已经开打的对局 |
|---|---|---|
| 改表:`GuildActivity` 历练行 `enabled = 0` 或调整档期(推荐) | 活动未开放 | 照常结算 |
| 删掉 guild 配置里的 `MatchRpc` 段并重启 | 活动未开放 | 照常结算(结果消费仍在跑) |
| 把 `Activity.TrialResult.Enabled` 改成 `false` 并重启 | 活动未开放 | **结果消费随之停止**,只能等巡检器在 420s 之后从结果记录兜底;不要用它来"关历练" |
| killswitch(etcd 写 `/mmorpg/killswitch/guildpb.GuildService/StartGuildTrial`) | 请求被短路 | 照常结算;只挡住新的发起,用于紧急止血 |

待入队物品循环与巡检器**无条件运行**,上面任何一种做法都不会让它们停下。

### 部署与告警

- **顺序:battle → match → 路由服与 gate → guild**。battle 必须先会"回显活动上下文 + 先落结果记录再发事件":match 新、battle 旧时,对局照常打完,但结果里没有上下文,guild 无从结算,玩家白打。match 先于 guild:guild 调不到 `StartActivityBattle` 时只是回"服务繁忙",无害。guild 最后:它一上线历练就对玩家开放。
- **Redis 同源**:guild 的 `PlayerLocatorRedis` 必须与 battle / scene 的 zone Redis 是同一实例同一 DB(K8s 的 SharedRedis)。指错不会报错,表现见场景三第二行。
- **topic 分区数**:guild 的 `Activity.TrialResult.Partitions` 必须等于 match 的 `ResultTopicPartitions`(默认都是 3)。不相等时消费者起不来,每 30s 一条 ERROR `[GuildTrial] Failed to ensure trial result topic …`,历练仍能开战、结果积在 topic 里。
- **消费组**:`guild-trial`,本地 `go_services.ps1 -Zone N` 也**不带** `_zN` 后缀(yaml 里这个值刻意不加引号)。多个 guild 副本同组分摊分区。
- **K8s**:guild 目前没有 manifest(D-14 遗留);补的时候 ConfigMap 要带 `MatchRpc` 与 `Activity` 两段,`Activity.TrialResult.Enabled: true` 必须显式写。
- **建议告警**(BK8s 落规则):
  - `increase(guild_trial_result_total{result="handler_retry"}[10m]) > 0`(结果消费卡住;影响面是那个副本分到的全部分区,单副本时是全服,见场景一 —— 级别按"全服历练结算延迟"定,不要按"三分之一"定);
  - `increase(guild_trial_result_total{result=~"poison|bad_context|context_mismatch|decode_error"}[1h]) > 0`;
  - `max(guild_trial_result_overdue)` 超过阈值持续 10 分钟。§6.33 写的阈值是 0,但"没打成"的局也会让它大于 0(见场景三),上线后按实际的开战失败率定阈值;
  - `max(guild_trial_owed_rows)` 持续上升超过 1 小时;
  - `increase(guild_trial_register_fail_total[10m]) > 0`;
  - `increase(guild_trial_launch_recovery_total{result="undecodable"}[10m]) > 0`(有 launch 原件行坏了,名单上的人被占着,处置见场景五;2026-11-05 补);
  - `increase(guild_trial_launch_recovery_total{result="claim_error"}[10m]) > 0` 持续 10 分钟(恢复器认领不了到期原件,开局失败与作废的局都释放不了,先查 guild 库;2026-11-05 补);
  - 消费组 `guild-trial` 的 lag 持续大于 0;
  - `increase(safego_panic_total{point=~"guild\\.kafka\\.trial_results.*|guild\\.trial_.*"}[10m]) > 0`。

<!-- s6_activities_part9.md -->

# S6 帮会活动 — 第 9 部分:客户端(mmorpg-client;B6a 三张卡 + 灯会/团圆,B6b 历练选人与邀请)

原则:服务端视图是唯一依据;推送只触发拉取;**遵守 B2 客户端纪律**(s2 §17):写方法成功后应用响应快照、不在回调里连发请求,需要重拉的一律置队列标志,由界面每帧 `DrainQueued` 发出。布局沿用 body 矩形 `GuildContent (556,214,1508,610)`,坐标左上原点、y 向下。

## 6.36 消息号与协议生成

- `tools/gen_messageids.ps1` 白名单(`:35-43` guild 段末尾,排在 B2、B5 行之后)追加五行:
  ```powershell
      "GuildServiceGetGuildActivities" = "GetGuildActivities"
      "GuildServiceLightGuildLantern" = "LightGuildLantern"
      "GuildServiceClaimGuildReunion" = "ClaimGuildReunion"
      "GuildServiceStartGuildTrial" = "StartGuildTrial"
      "GuildServiceRespondGuildTrialInvite" = "RespondGuildTrialInvite"
  ```
  然后重新生成 `Assets/Scripts/Net/MessageIds.cs`,不手改。
- `tools/gen_proto.ps1` **不改**:guild.proto 不再 import asset_op.proto;`match_internal.proto`、battle 新消息不进客户端。

## 6.37 `Assets/Scripts/Game/Guild/GuildClient.cs`

新增状态与方法(补 `using System.Linq; using System.Collections.Generic;`):

```csharp
public GetGuildActivitiesResponse Activities { get; private set; }   // null = 未加载
public bool ActivitiesQueued { get; private set; }                   // 需要重拉活动视图
public bool TrialInvitePending { get; private set; }                 // 收到定向邀请推送,界面应打开活动页
private string _pendingNotice;                                       // 写成功后,紧接着的 GetPlayerGuild 回包沿用这条提示

public void QueueActivities() { if (Info != null) { ActivitiesQueued = true; Changed?.Invoke(); } }
public void ConsumeTrialInvite() => TrialInvitePending = false;

public void RefreshActivities()
{
    if (Info == null) { Reject("加入帮会后可参与帮会活动。"); return; }
    bool queued = ActivitiesQueued; ActivitiesQueued = false; int before = _generation;
    Request(MessageIds.GetGuildActivities, new GetGuildActivitiesRequest(), GetGuildActivitiesResponse.Parser, r =>
    {
        if (!AcceptWrite(r.ErrorMessage)) return;
        Activities = r; Status = "帮会活动已更新";
    });
    if (_generation == before) ActivitiesQueued = queued;   // 被 Busy / 隔离挡掉:下一帧再发(同 B2 Refresh 写法)
}
public void LightLantern(uint id) => ActivityWrite(MessageIds.LightGuildLantern, new LightGuildLanternRequest { ActivityId = id },
    LightGuildLanternResponse.Parser, r => (r.ErrorMessage, r.Activity), "花灯已点亮，帮贡已到账。", true);
public void ClaimReunion(uint id) => ActivityWrite(MessageIds.ClaimGuildReunion, new ClaimGuildReunionRequest { ActivityId = id },
    ClaimGuildReunionResponse.Parser, r => (r.ErrorMessage, r.Activity), "团圆礼已领取，物品稍后到账。", true);
public void StartTrial(uint id, IReadOnlyList<ulong> members)   // B6b
{
    var view = FindActivity(id);
    if (view == null || members == null || members.Count == 0 || members[0] != PlayerId
        || members.Count < view.TeamSizeMin || members.Count > view.TeamSizeMax || members.Distinct().Count() != members.Count)
    { Reject("请选择符合人数要求的在线同道。"); return; }
    var req = new StartGuildTrialRequest { ActivityId = id }; req.MemberPlayerIds.AddRange(members);
    ActivityWrite(MessageIds.StartGuildTrial, req, StartGuildTrialResponse.Parser, r => (r.ErrorMessage, r.Activity),
        "邀请已发出，等待同道确认。", false);
}
public void RespondTrialInvite(ulong lobbyId, bool accept)       // B6b
{
    if (lobbyId == 0) { Reject("邀请已失效。"); return; }
    ActivityWrite(MessageIds.RespondGuildTrialInvite, new RespondGuildTrialInviteRequest { LobbyId = lobbyId, Accept = accept },
        RespondGuildTrialInviteResponse.Parser, r => (r.ErrorMessage, r.Activity), accept ? "已同意同道历练。" : "已婉拒同道历练。", false);
}
private void ActivityWrite<T>(uint id, IMessage req, MessageParser<T> parser,
    Func<T, (TipInfoMessage tip, GuildActivityView view)> pick, string notice, bool guildChanged) where T : IMessage<T>
{
    if (Info == null) { Reject("加入帮会后可参与帮会活动。"); return; }
    Request(id, req, parser, r =>
    {
        var (tip, view) = pick(r);
        ReplaceActivity(view);                       // 失败时服务端也可能回视图(历练开战失败),先应用
        if (!AcceptWrite(tip)) { ActivitiesQueued = true; return; }
        Status = notice;
        if (guildChanged) { _pendingNotice = notice; RefreshQueued = true; }   // 帮贡 / 资金变了:下一帧拉 GuildInfo
    });
}
private GuildActivityView FindActivity(uint id) => Activities?.Activities.FirstOrDefault(a => a.ActivityId == id);
private void ReplaceActivity(GuildActivityView view)
{
    if (Activities == null || view == null) return;
    for (int i = 0; i < Activities.Activities.Count; i++)
        if (Activities.Activities[i].ActivityId == view.ActivityId) { Activities.Activities[i] = view; return; }
}
public string MemberDisplayName(ulong id)
{
    var m = Info?.Members.FirstOrDefault(x => x.PlayerId == id);
    return m != null && !string.IsNullOrEmpty(m.Name) ? m.Name : "道友 · " + id;   // B3b 前回退
}
```

改动既有(B2 已改过的)方法:
- `RefreshQueued` 的 setter 在 B2 是 `private set`,本类内部可写,无需改可见性。
- `Refresh()` 成功分支 `Apply(...)` 之后:`if (_pendingNotice != null) { Status = _pendingNotice; _pendingNotice = null; }`。`KGuildNotInGuild` 分支追加 `Activities = null; ActivitiesQueued = false; TrialInvitePending = false; _pendingNotice = null;`。
- `Reset()` 追加同样四项清空。
- `DrainQueued(bool applicantsVisible)` 改为 `DrainQueued(bool applicantsVisible, bool activitiesVisible)`,在 `RefreshQueued` 分支之后插入:`if (ActivitiesQueued && activitiesVisible && Info != null) { RefreshActivities(); return; }`。
- `HandleGuildChanged` 的 `mine` 分支:`ApplicationReceived` 之后加 `else if (change.Kind == GuildChangeKind.ActivityChanged) { ActivitiesQueued = true; if (aboutMe) { TrialInvitePending = true; Status = "收到同道历练邀请。"; } }`(其余 kind 仍置 `RefreshQueued`)。
- `Accept()` 追加(参数辅助 `static string P(TipInfoMessage t, int i) => i < t.Parameters.Count ? t.Parameters[i] : ""`):

| 码 | Status 文案 |
|---|---|
| `KGuildActivityNotOpen` | 该活动暂未开放。 |
| `KGuildActivityAlreadyClaimed` | 今日已参与，明日 5:00 后再来。 |
| `KGuildActivityThresholdNotReached` | `$"同时在线的同道不足({P(t,0)}/{P(t,1)})，再等等大家吧。"` |
| `KGuildActivityLevelTooLow` | `$"帮会达到 {P(t,0)} 级后才能参与。"` |
| `KGuildActivityJoinTooRecent` | `$"入帮满 {P(t,0)} 小时后才能参与帮会活动。"` |
| `KGuildAssetPending`(B5 已加则跳过) | 上一份奖励仍在发放中，请稍后再试。 |
| `KGuildTrialTeamInvalid` | `TrialReason(P(t,0), P(t,1))` |
| `KGuildTrialInviteExpired` | 邀请已失效。 |
| `KGuildTrialInviteDeclined` | `TrialDeclined(P(t,0))` |
| `KGuildTrialInviteCooldown` | `$"发起太频繁，请 {P(t,0)} 秒后再试。"` |
| `KGuildTrialServiceBusy` | 历练服务繁忙，请稍后再试。 |

`TrialReason(reason, idText)`:`name = ulong.TryParse(idText, out var id) && id != 0 ? MemberDisplayName(id) : ""`;duplicate"队伍名单有重复或无效成员。";initiator_missing"发起人必须在队伍中。";size"队伍人数不符合要求。";not_member `name+" 不是本帮成员。"`;join_recent `name+" 入帮时间不足。"`;offline `name+" 当前不在线。"`;busy `name+" 正在响应其他历练邀请。"`;in_battle `name+" 正在战斗中。"`;not_ready `name+" 暂时无法入场(不在场景中或正在排队)。"`;其它"队伍信息无效，请刷新后重试。"。
`TrialDeclined(idText)`:id 等于当前视图房间发起人 → `name+" 取消了同道历练。"`,否则 `name+" 婉拒了同道历练邀请。"`。
`LobbyEndText(GuildTrialLobbyView lb)`:把 `end_tip_id`/`end_parameters` 构造成临时 `TipInfoMessage` 走上表同一映射(抽成 `static string TipText(TipInfoMessage)`,`Accept` 与它共用),不改 `Status`。
`AssetReasonText` 复用 B5(27001"背包已满，腾出空间后自动发放"等)。

## 6.38 `Assets/Scripts/UI/Ugui/Guild/GuildWindow.cs`

**事件与属性**:
```csharp
public event Action ActivitiesRequested;
public event Action<uint> LanternRequested, ReunionRequested;
public event Action<uint, IReadOnlyList<ulong>> TrialRequested;          // B6b
public event Action<ulong, bool> TrialInviteResponded;                    // B6b
public bool ShowingActivities => IsVisible && Page == GuildPage.Activities;
private ulong _inviteModalLobbyId;                                        // 已为该房间弹过邀请框
```

**入口**:
- `Show(page)` 的 `:92` 之后:`if (page == GuildPage.Activities && _client?.Info != null && _client.Activities == null) ActivitiesRequested?.Invoke();`(**不判 Busy**:只是排队,Toggle 的 Refresh 在途时下一帧自动发出)。
- 刷新按钮 `:75`:Ranking → `RankRequested`;Activities 且已入帮 → `ActivitiesRequested`;其余 → `RefreshRequested`。
- `Render()` 的 `:133-134` 改为 `case GuildPage.Activities: RenderActivities(); break;`。`RenderUnavailable` 保留。

**`RenderActivities()` 布局**(body 坐标):

| 元素 | 名字 | 矩形 (x,y,w,h) | 字号 / 颜色 |
|---|---|---|---|
| 标题 | — | (12,0,900,56) | 40 |
| 重置提示 | `GuildActivityReset` | (12,58,1450,44) | 26 Muted:`"每日 05:00 重置 · 距下次重置 {h} 小时 {m} 分"`(`next_reset_ms − server_time_ms`) |
| 卡片底板 ×3 | `GuildActivityPanel_{i}` | (x,112,484,462),x=i×512 | GuildField |
| 图标 | `GuildIcon_{lantern\|crest\|sword}` | (x+24,132,96) | 沿用现有精灵 |
| 名称 | `GuildActivityName_{i}` | (x+136,136,324,56) | 34 |
| 开放状态 | `GuildActivityState_{i}` | (x+136,192,324,40) | 24 Muted |
| 进度 | `GuildActivityProgress_{i}` | (x+30,250,424,40) | 27 |
| 奖励 | `GuildActivityReward_{i}` | (x+30,296,424,80) | 25 Muted,换行 |
| 我的状态 | `GuildActivityMine_{i}` | (x+30,380,424,72) | 25,换行 |
| 操作按钮 | `GuildActivityAction_{type}` | (x+66,470,352,64) | 28 |
| 页脚 | — | (14,582,1480,28) | 24 Muted:"活动奖励中的物品经背包发放，离线或背包满时稍后自动到账。" |

- 未入帮:标题 + `"加入帮会后可参与帮会活动。"`(12,166,1450,58)+ 按钮 `BrowseGuildsFromActivities`(12,240,350,76)→ `Show(GuildPage.Ranking)`。
- `Activities == null`:标题 + `"正在读取帮会活动…"`。
- 第 i 张卡对应 type=i+1;无视图时画底板加禁用按钮"暂无活动"。

**文案**(UTC+8,`MM-dd HH:mm`,`DateTimeOffset.FromUnixTimeMilliseconds(ms).ToOffset(TimeSpan.FromHours(8))`):
- 开放状态:Open 且 0/0 → "常开",否则 `"进行中 · 至 {end}"`;Upcoming `"{start} 开启"`;Ended"已结束";Disabled"未开放";`min_guild_level > Info.Level` 追加 `" · 需帮会 {n} 级"`。
- 进度:灯会 `"本期点灯 {progress} / {threshold}"`,资金已发追加 `" · 帮会资金已入库"`;团圆:已达 `"本期已团圆"`,否则 `"同时在线 {progress} / {threshold}"`;历练 `"今日资金胜场 {progress} / {threshold}"`。
- 奖励:`"帮贡 +{pc}"`;资金 >0 灯会/团圆拼 `" · 达成后帮会资金 +{gf}"`、历练拼 `" · 胜利帮会资金 +{gf}"`;有物品拼 `" · 物品 " + string.Join("、", items.Select(g => $"#{g.ItemId}×{g.Count}"))`。
- 我的状态:`"今日 {used} / {limit}"`;`pending>0` → `" · " + AssetReasonText(my_pending_reason_tip_id) + $"({pending})"`;`reject_tip!=0` → `" · 上次物品发放失败"`;历练另起一行:`my_trial_battle_id!=0` → "历练进行中";否则房间存在时 → PENDING `"等待同道确认 {accepted}/{members}"`、LAUNCHING"正在开战…"、LAUNCHED"历练已开启"、ENDED `LobbyEndText(lb)`。

**按钮**(`Busy` 时一律不可点):

| 类型 | 可参与(blocked_tip_id == 0) | 否则(不可点) |
|---|---|---|
| 灯会 | "点亮花灯" → `LanternRequested(id)` | AlreadyClaimed"今日已点灯";NotOpen"未开放";LevelTooLow"帮会等级不足";JoinTooRecent"入帮时间不足" |
| 团圆 | "领取团圆礼" → `ReunionRequested(id)` | ThresholdNotReached"人数未齐";AlreadyClaimed"今日已领取";其余同上 |
| 历练 | 按下表顺序取第一条 | AlreadyClaimed"今日次数已满";其余同上 |

历练按钮(B6b):① `my_trial_battle_id != 0` → "历练进行中"(不可点);② 房间 PENDING 且本人是发起人 → "取消邀请" → `TrialInviteResponded(lobby, false)`;③ 房间 PENDING、本人在名单未同意 → "响应邀请" → `ShowTrialInvite(view)`;④ 房间 PENDING/LAUNCHING 且本人已同意 → "等待同道"(不可点);⑤ 其它 → "组队历练" → `ShowTrialPicker(view)`。**被邀请的成员即使次数已满也能响应**:③④ 优先于 blocked_tip_id。

**`ShowTrialInvite(view)`**(B6b):`Render` 末尾若 `ShowingActivities`、历练视图房间 PENDING、本人在名单未同意、`lobby_id != _inviteModalLobbyId` 且当前无其它 modal,则自动调用并记下 `_inviteModalLobbyId`。`Modal("同道历练邀请", $"{MemberDisplayName(init)} 邀请你同往历练，{sec} 秒内有效。{(used>=limit ? "你今日次数已满，胜利不再得奖。" : "")}")`;`DeclineGuildTrial`(66,460,300,82)"婉拒" 与 `AcceptGuildTrial`(692,460,340,82)"同意":点击 `CloseModal()` 后触发 `TrialInviteResponded(lobby_id, accept)`。`sec = max(0, (expire_at_ms − server_time_ms)/1000)`。

**`ShowTrialPicker(view)`**(B6b):`Modal("同道历练", $"选择 {min-1}–{max-1} 位在线同道，对方同意后开战。")`;候选 = `Info.Members` 中 `Online && PlayerId != 自己`,按 PlayerId 升序;状态 `List<ulong> _trialSelected`(保持点选顺序)、`int _trialPage`;每页 6 人两列三行,`GuildTrialMember_{id}` (66+c×490, 250+r×66, 470, 58),已选前缀"✓ ",未选且已满 `max-1` 时忽略,切换后重画;无候选 `"暂无在线同道，邀请帮会成员上线后再来。"`(66,260,968,60);`GuildTrialPrevious`(390,470,130,60)、`GuildTrialNext`(540,470,130,60);`CancelGuildTrial`(66,460,300,82);`ConfirmGuildTrial`(692,460,340,82)"发出邀请":人数合法且不 Busy 可点,点击 `CloseModal()` 后触发 `TrialRequested(id, [自己]+_trialSelected)` 并清空。`Hide()`、`ResetSession()` 清 `_trialSelected`、`_trialPage`、`_inviteModalLobbyId`。

## 6.39 `Assets/Scripts/UI/Ugui/Guild/GuildUiRoot.cs`

- `:61-67` 之后:
  ```csharp
  _window.ActivitiesRequested += () => { if (_available) _client?.QueueActivities(); };
  _window.LanternRequested += id => { if (_available) _client?.LightLantern(id); };
  _window.ReunionRequested += id => { if (_available) _client?.ClaimReunion(id); };
  _window.TrialRequested += (id, m) => { if (_available) _client?.StartTrial(id, m); };           // B6b
  _window.TrialInviteResponded += (lobby, ok) => { if (_available) _client?.RespondTrialInvite(lobby, ok); }; // B6b
  ```
- `Update()` 中 B2 的 `DrainQueued` 调用改为 `_client?.DrainQueued(_window.ShowingApplications, _window.ShowingActivities);`,并在它**之前**加(B6b):
  ```csharp
  if (_client != null && _client.TrialInvitePending && !GameplayInputGate.IsKeyboardBlocked)
  {
      _client.ConsumeTrialInvite();
      if (!_window.IsVisible) { Team.TeamUiRoot.Instance?.HidePanel(); GameplayUiRoot.Instance?.HidePanel();
          CityTravelUiRoot.Instance?.HidePanel(); AttributeUiRoot.Instance?.HidePanel(); PetUiRoot.Instance?.HidePanel(); }
      if (!_window.ShowingActivities) _window.Show(GuildPage.Activities);
      _client.QueueActivities();
  }
  ```
  战斗中 `_available` 为假,邀请标志保留到战斗结束(届时多半已过期,视图显示"邀请已失效")。输入框聚焦时推迟弹出。
- 战斗入场复用既有链路:参战者收到 `BattleStartS2C`,由战斗 UI 接管。

<!-- s6_activities_part10.md -->

# S6 帮会活动 — 第 10 部分:测试(Go / C++ / Unity)与 robot 冒烟

## 6.40 Go 单元测试(不依赖外部服务)

### `go/guild/internal/activity/rules_test.go`(B6a)

`TestMain` 调 `table.LoadTables("../../../../generated/tables", false)`(相对路径落码时核对)。

| 用例 | 断言 |
|---|---|
| `TestStateOf` | enabled=false → Disabled;0/0 → Open;now<start → Upcoming;now==start → Open;now==end → Ended |
| `TestGuildPeriodKey` | 0/0 行 → DayKey(now);start=UTC+8 `2026-09-20 10:00` 的灯会行在 09-21、09-25 两个时刻 → 都是 20260920;同一时刻历练行 → DayKey(now);UTC+8 `09-21 04:59:59.999` 的 DayKey → 20260920 |
| `TestNextResetMs` | 等于 `gameday.NextDailyReset(now).UnixMilli()`(04:00 → 当天 05:00;05:00 → 次日 05:00) |
| `TestJoinedLongEnough` | minHours=0 恒真;恰好满为真;差 1ms 为假;joinTimeMs=0 为假 |
| `TestBuildRewardBundle` | 0 → nil;Reward 1(两槽 item 1×2)→ 单项 item 1×4;不存在 → error;全 0 → nil |
| `TestBlockedTipPriority` | NotOpen > LevelTooLow > JoinTooRecent > AlreadyClaimed > ThresholdNotReached;全满足 → 0;type≠2 忽略阈值 |
| `TestSelectVisibleAndPickForWrite` | 同类型 Open(id 5)+ Upcoming(id 2)→ 选 5;只有两行 Upcoming → start 小者;缺类型跳过;`PickForWrite(type 1, id 2)` 在选中 5 时 → false;选中行非 Open → false |
| `TestValidateRows` | 默认 3 行 → nil;逐条违规:type=4、daily_limit=0、end<start、type3 dungeon=0、team_size_max=6、type1 threshold=0、reward 不存在、**两行灯会时间窗重叠**、**0/0 行与另一启用灯会行并存**、`trial_invite_ttl_seconds=5` → 各自报错且信息含表名与 id;一行 enabled=false 的重叠 → nil |

### `go/guild/internal/logic/activity_logic_test.go`(B6a)+ `activity_trial_test.go`(B6b)

假 repo、假 Loop、miniredis、注入时钟:

| 用例 | 断言 |
|---|---|
| `TestActivityNoSessionPermissionDenied` | 五个 RPC 无会话 → `codes.PermissionDenied` |
| `TestLanternSyncBudget` | 时钟使 `HandlerBudget − 已用 < 300ms` → ProcessOne 未调、`guild_asset_sync_skipped_total{kind="activity"}` +1;余量充足 → 调用且 ctx 截止 ≤ 2500ms |
| `TestTrialStubsB6a`(B6a) | 预检通过后 Start/Respond 恒回 NotOpen;视图 type 3 为 DISABLED |
| `TestNormalizeTrialRoster` | 含 0 → duplicate;重复 → duplicate+该 id;不含 pid → initiator_missing;越界 → size;合法时 pid 到首位、其余保持相对顺序 |
| `TestLaunchMatchBudget` | 剩余预算 <800ms → 不调 match、回 ServiceBusy、房间 ENDED;match 桩返回 gRPC Unavailable / INTERNAL → ServiceBusy(**不是** gRPC 错误);OFFLINE+offender → TeamInvalid [offline, id] |
| `TestMyTrialBattleIDFromLock` | miniredis 有 `battle:lock:{pid}=77` 且假 repo 77 为 STARTED → 视图 77;锁不在 → 0;行为 SETTLED → 0 |
| `TestTrialCandidates` | team 0/1、逃跑、阵亡、重复 id → 只剩 team 0 未逃未亡者,升序去重 |
| `TestSettleFiltersEvents` | 无上下文、kind=NONE、guild_period_key=0、PVE_SOLO → BadContext,不调仓库;battle_id≠0 时 miniredis 结果键被删 |
| `TestSettlePoisonMarksAndAcks` | 仓库桩返回 `errActivityPoison` → 调 markPoison、删结果键、返回 (Poison, nil) |

### `go/guild/internal/data/trial_lobby_repo_test.go`(B6b,miniredis 跑 Lua)

1. 建房后 hash 字段、三把 of 键、冷却键 TTL 正确;同一发起人 10s 内再建 → -5 且剩余 ms>0。
2. 被邀请人已在另一 PENDING 未过期房间 → -1 与其下标;那个房间过期(推时钟)或 ENDED → 可建。
3. 同意顺序 B→C:B 回 1,C 回 2、state=2、ldl=now+5000;C 再调 → -3 arg=1。
4. B 拒绝 → 3、state=4、etip=Declined、epar=B;之后 C 同意 → -3 arg=0。
5. now ≥ exp → -4;不在名单 → -2;不存在 → 0。
6. `LoadForPlayer`:PENDING 过期折算 ENDED+Expired;LAUNCHING 超 ldl 折算 ENDED+ServiceBusy。
7. `Finish` from 不符 → false。
8. 预置同 id 房间 → Create 回 -6。

### `go/guild/internal/logic/trial_background_test.go`(B6b)

- 巡检器:假 repo 返回 3 行超时 STARTED;miniredis 只有第 1 行的结果记录 → 第 1 行调 Settle、第 2 行(created 超 Abandon)置 EXPIRED、第 3 行只计入 overdue gauge=1;租约键被别的值占用 → 本轮不查库。
- 待入队循环:假 AllocateSeq 第一次 ErrTooManyPending → 不删 owed、attempts+1;第二次成功 → 插 op 且删 owed。

### `go/guild/internal/kafka/trial_result_consumer_test.go`(B6b)

用假 `trialReader`:1 坏字节 → 提交、不调 handler;2 无上下文 → 提交、不调;3 handler 前两次暂时性 err、第三次 nil → 调 3 次、之后提交 1 次、期间不提交;4 handler 返回 (Poison, nil) → 提交;5 退避中 ctx 取消 → 退出不提交。

> **2026-10-08 落码修正(B6b-srv2;本小节 B6b 各测试文件的实际内容,全部未运行)**:
>
> - **`internal/kafka/trial_result_consumer_test.go`**(用例名前缀 `TestTrialConsumer_` / `TestNewTrialResultConsumer_`):上面五条都在,按落码后的接口改写 —— handler 只回 error,所以第 4 条是"handler 回 nil 即提交"(毒消息在 handler 内已转终态)。另加:
>   - 过滤:kind=NONE、空 payload 不调 handler;上下文残缺但 kind 是历练的仍交给 handler;key 与 battle_id 不一致只记日志。
>   - 退避:逐次翻倍、封顶 30s、不设次数上限;换一条消息从 1s 重新起算;handler 因 ctx 结束而回错不计重调。
>   - 影响面(2026-10-08 评审修复补):`TestTrialConsumer_RetryingMessageHoldsBackOtherPartitions` —— 一条消息在重调期间,另一个分区的消息一次都不被处理(钉住"单协程串行、停的是本副本全部分区"这个现状,§6.28 落码修正第 8 点)。
>   - 健壮性:handler panic 只算一次暂时性失败;每次调用带单次上限;提交失败不终止循环;拉取失败 1s 后重拉;reader 回 `io.EOF` 时退出。
>   - `Run`:先确保 topic(名字、分区数、7 天保留期)再建 reader;失败每 30s 重试(含 panic);等待期间或调用卡住时 ctx 结束即返回;退出前关闭 reader;**启动日志含 `Trial result consumer started topic=match-results group=guild-trial`**。
>   - 构造参数:nil handler、空 Brokers / Topic / GroupID、分区数 < 1 一律报错。
> - **`internal/logic/activity_trial_test.go`**:上表的口径有三处按落码改了。
>   - `TestTrialCandidates` 按 U2:只去掉逃跑者,阵亡者在候选里。
>   - `TestSettleFiltersEvents` 拆成两个:`TestSettleSkipsEventsThatAreNotGuildTrials`(无上下文、kind=NONE → **Skipped**,不销账)与 `TestSettleBadContextAcksWithoutTouchingRepo`(是历练但上下文残缺 / 对局模式不对 → BadContext,销账)。
>   - `TestLaunchMatchBudget` 拆成 `TestClampMatchBudget`、`TestMatchBudgetForDeadline`、`TestLaunchSkipsMatchWhenBudgetTooSmall`、`TestLaunchMatchFailuresBecomeTips`。
>   - `activity_logic_test.go` 里的 `TestTrialStubsB6a` 等用例名仍是"桩"口径,本批没有改名。
>   - 2026-10-08 评审修复补三条:`TestSettleShortCircuitsAlreadySettledBattles`(终态行让重复结果在入口处走掉,发号器坏着、事务回"正在合服"也不影响)、`TestSettlePreReadOnlyTrustsSettledRows`(STARTED / EXPIRED / 归属不符照常进事务;预读失败是暂时性错误)、`TestTrialMinMatchBudgetMirrorsConfig`(`config.MinMatchRpcTimeoutMs` 与 `minMatchBudget` 相等)。
> - **`internal/config/config_test.go`**:`TestMatchRpcTimeoutBounds` 的边界按 `[300, 2000]` 写(299、1、0、−1、2001 拒启;300、1500、2000 通过)。
> - **`internal/data/trial_lobby_repo_test.go`**:上面 8 条都在;结果记录(`trial_result_record.go`)与巡检租约的用例也放在这个文件末尾。
> - **`internal/logic/trial_background_test.go`**:巡检器与待入队循环按 §6.32 / §6.33 的落码修正写(游标轮转、通道关闭时跳过、读记录失败不判过期、坏记录标毒、取消即停)。2026-10-08 评审修复补 `TestTrialSweepSurvivesPanicInOneBattle`(按记录结算某一局时 panic,同一轮里后面的候选照常结算、照常判过期)。

### `go/match/internal/logic/activitybattlelogic_test.go`(B6b)

用 `newGatherSvcCtx(t)`(`gather_fingerprint_test.go:81`)、`stubGatherRPCs`,`runActivityGatherFn` 换成记录参数的桩:

| 用例 | 断言 |
|---|---|
| `TestStartActivityBattleValidates` | 0 人、6 人、重复、kind=NONE、guild_period_key=0、initiator≠首位 → INVALID_ARGUMENT;带会话 ctx → PermissionDenied;不写票 |
| `TestStartActivityBattleOfflineMember` | 第 2 人无 session → MEMBER_OFFLINE,offender=第 2 人,无票 |
| `TestStartActivityBattleLockedMember` | 写入 `battle:lock:{id}` → MEMBER_IN_BATTLE |
| `TestStartActivityBattleExistingTicket` | 第 3 人持 queued 票且在队列 → NOT_READY;第 1、2 人刚建的票已删 |
| `TestStartActivityBattleHappy` | battle_id≠0;3 人有 matched 票(PVE_TEAM,TTL=`matchedTicketTTLFor(3)`);桩收到同一 battleID、`proto.Equal(actx)`;改请求里的 actx 不影响桩副本 |
| `TestRunActivityGatherPassesPresetIDAndContext` | 真跑 gather:`createBattleFn` 收到 `BattleId == 预设值`、`ActivityContext` 相同;BattleIDGen 未调用 |
| 回归 | 既有 `TestGather*` 全部通过 |

match 根包 `match_service_internal_guard_test.go`:带 `x-session-detail-bin` 调 `/match.MatchInternal/StartActivityBattle` → PermissionDenied、handler 未调;不带 → 调用;`/match.MatchService/JoinQueue` 带 metadata → 放行。

## 6.41 Go 集成测试(MySQL)

`go/guild/internal/data/activity_repo_integration_test.go`,标签 `integration`,环境变量 `GUILD_IT_MYSQL_DSN`,用 B1 schemamigrate 测试建库助手建全部表。**不允许 SKIP 当作通过**。

| # | 用例 | 断言 |
|---|---|---|
| I1 | 灯会首次点灯 | 计数 1、进度 1、帮贡各 +20;无 op 行 |
| I2 | 同日第二次 | AlreadyClaimed;全部不变 |
| I3 | 阈值 3,4 人依次点灯 | 仅第 3 次 ReachedNow+FundsGranted;funds 恰 +500;第 4 次不加 |
| I3b | 档期行(start 设在"昨天"),第 1 游戏日 3 人点灯达阈值;推时钟到第 2 游戏日,同 3 人再点 | 第 2 天个人计数重新为 1、都成功;进度 6(同一 period_key);funds 仍只 +500 |
| I4 | 同一玩家 10 goroutine | 恰 1 成功,其余 AlreadyClaimed |
| I5 | 3 人各 2 goroutine | 进度 3,资金一次,每人计数 1 |
| I6 | 团圆 observed=false 未锁存 | ThresholdNotReached;回滚后进度行不存在 |
| I7 | 团圆 observed=true,之后另一人 observed=false | 两人都成功;`threshold_reached_ms` 保持首次值 |
| I7b | 档期行团圆第 1 天锁存;第 2 天 observed=false 领取 | 成功(锁存跨游戏日有效) |
| I8 | 带物品 | op kind=3、stream=2、tx_type、deadline_ms=0、contribution_delta=0、payload=item 1×4;seq 行 next_seq=2 |
| I9 | 预置 16 条 PENDING,点团圆 | AssetPending;计数、帮贡、seq 不变 |
| I10 | funds 已到上限 | errActivityPoison,全部回滚 |
| I11 | 先删成员行 | NotInGuild |
| I12 | 解散 | 进度与历练行被删;计数、op、owed 行保留 |
| I13(B6b) | 胜利:4 名候选,1 人已用满 | 3 人得帮贡与 op;funds +300;进度 1;历练行 SETTLED/WIN/rewarded_count=3 |
| I14(B6b) | 同一 battle 重放 | Duplicate;所有表与 I13 后逐字节相同 |
| I15(B6b) | 上限 3:连续 4 场胜 | 第 4 场帮贡照发、资金不加 |
| I16(B6b) | 失败 / 平局 | 仅历练行 SETTLED/LOSS |
| I17(B6b) | 帮会不存在 | 插 SETTLED/GUILD_GONE;重放仍 GuildGone 不报错 |
| I18(B6b) | 登记行 guild_id 与事件不同 | ContextMismatch,行不变 |
| I19(B6b) | 无登记行 | 补插并 SETTLED |
| I20(B6b) | 过期计数(钩子在读后插 used_count=2) | 第一轮 errRetryTx,第二轮该人无奖、其他人有 |
| I21(B6b) | 预置候选人 B 16 条 PENDING,胜利结算 | B 无 op 行、owed 表 1 行、帮贡照发;把 B 的 16 行改 APPLIED 后跑一轮 OwedRewardLoop → B 出现第 17 个 seq 的 op、owed 行删除 |
| I22(B6b) | 行为 EXPIRED,迟到结果到达 | 正常结算为 SETTLED/WIN |
| I23(B6b) | markPoison 于 STARTED 行、于 SETTLED 行 | 前者 SETTLED/POISON;后者不变 |
| I24(2026-12-22) | 预置 12 行满 8 天没人写过的旧期、1 行恰好 8 天的;点灯开新一期,同期再点,次日再点 | 第一次清掉最早 10 行;同期第二笔不清;次日清完;别的活动、别帮不动 |
| I25(2026-12-22) | 档期行隔 10 天再点,期间团圆开了新一期 | 进度累加为 2 |
| I26(B6b,2026-12-22) | 开战那天已计满 3 场;到还能结算的最后一毫秒,先结算一局新的,再来那天迟到的一局 | 迟到的一局帮贡照发、资金不加 |

> **2026-10-08 落码修正(B6b-srv2;I13–I23 的实际用例名都以 `TestActivityIT_Trial` 开头,全部未运行)**:
>
> - **环境变量是 `GUILD_IT_MYSQL_DSN`**(与本节开头一致)。`GUILD_TEST_MYSQL_DSN` 是同包另一组老用例读的变量,两者的关系见 §6.46 B6a-srv 的落码修正。
> - **I12 收窄**:解散只删本帮 `STARTED` 的对局行,`SETTLED` / `EXPIRED` 的历史行保留(`TestActivityIT_DisbandDeletesStartedTrialBattlesKeepsHistoryAndOwed`)。历史行随对局数线性增长,全删会让老帮会超出解散事务的 2.5s 预算而解散不掉。
> - **I17 改口径**:帮会不存在时**什么都不写**,回 GuildGone;重放仍是 GuildGone(`TestActivityIT_TrialGuildGoneWritesNothing`)。
> - **I20**:钩子名是 `trialAfterCounterReadHook`。
> - **新增**:
>   - 并发死锁回归 4 条:重复结算只成一次、结算对点灯与商店、结算对解散、两个副本同时转换同一待入队行。判据同 B6a,比对 InnoDB 的 LATEST DETECTED DEADLOCK 段。
>   - 表形状(`TestActivityIT_TrialTablesShape`):两张新表的主键与索引。
>   - 确定性失败整体回滚、成员资格与合服闸门、登记幂等、巡检与名单读。
> - **TiDB 下的无死锁结论只有静态推演**,MySQL 全绿不能当证据(92-handoff §12.6 第 7 步要把 DSN 指向 TiDB 重跑)。

## 6.42 C++ gtest(B6b)

新建 `cpp/tests/turn_battle_engine_test/battle_result_activity_test.cpp`,登记进同目录 vcxproj 与 `.filters`(**他人有未提交修改,只追加 `ClCompile` 一行**)。include 路径已含 `../../libs/services/battle/` 与 `../../generated/`(`turn_battle_engine_test.vcxproj:123`)。

```cpp
TEST(BattleResultActivity, NoneKindLeavesContextUnset)     // kind NONE → !has_activity_context();空名单 size 0
TEST(BattleResultActivity, GuildTrialContextEchoed)        // 6 个字段逐一相等
TEST(BattleResultActivity, FledAndDeadSortedDeduplicated)  // fled {9,3,9} → [3,9];dead {5,5} → [5]
TEST(BattleResultActivity, ClassifyRetryOrder)             // (false,99,30)→kDone;(true,30,30)→kExhausted;(true,0,30)→kResend
```

## 6.43 Unity EditMode(`Assets/Tests/EditMode/Guild/GuildUiTests.cs`)

- `UnsupportedActionsAreClearlyDisabled`(`:198`)删掉 `[TestCase(GuildPage.Activities)]`。
- `GuildClientTests`:
  1. `RefreshActivitiesStoresResponse`:调用 id 为 `GetGuildActivities`;回包后 `Activities.Activities.Count == 3`。
  2. `LanternWriteQueuesGuildRefreshKeepingNotice`:回包后第 1 条 `MyUsedCount==1`、`RefreshQueued==true`、**回调内未发第二个请求**;`DrainQueued(false,true)` 发 `GetPlayerGuild`,回包后 `Status == "花灯已点亮，帮贡已到账。"`。
  3. `ActivityPushWhileBusyDrainsNextFrame`:`Refresh` 在途(Busy)时收到 kind=12 推送 → `ActivitiesQueued==true`、未发请求;回包后 `DrainQueued(false,true)` → 发 `GetGuildActivities`。
  4. `ActivitiesRequestedWhileToggleRefreshInFlight`:`Refresh` 在途时 `QueueActivities()`,回包后 Drain → 发活动请求(页面不会卡在"正在读取")。
  5. `InvitePushSetsPending`:target=自己的 kind=12 → `TrialInvitePending==true`;target=0 → false。
  6. `[TestCase]` 11 个活动 tip 码 `ActivityTipsMapToReadableStatus`(含参数替换)。
  7. `StartTrialValidatesLocally`;8. `TrialTeamInvalidShowsMemberName`(["offline","42"]);9. `NotInGuildClearsActivitiesAndNotice`;10. `ResetClearsActivities`。
- `GuildWindowTests`:
  11. `ActivitiesPageQueuesLoadEvenWhenBusy`:Busy 时 Show(Activities) 仍触发 `ActivitiesRequested` 1 次。
  12. `ActivitiesPageRendersDataDrivenPanels`:3 条 Fixture → `GuildActivityAction_1..3` 存在,文本含 `"本期点灯 2 / 3"`。
  13. `LanternButtonDisabledAfterClaim`。
  14. `PendingRewardShowsBagFullReason`:`my_pending_reward_count=1`、reason 27001 → 我的状态含"背包已满"。
  15. `TrialPickerLimitsSelectionAndRaisesEvent`:max=3 点 3 人只选 2;确认后参数 `[self,a,b]`。
  16. `TrialInviteModalShownOnceAndResponds`:房间 PENDING、本人未同意 → 出现 `AcceptGuildTrial`;再 Render 不重复弹;点击 → `TrialInviteResponded(lobby,true)`。
  17. `TrialButtonStates`:五种按钮状态各一例(进行中 / 取消邀请 / 响应邀请 / 等待同道 / 组队历练)。
- Fixture:静态 `GuildClientTests.ActivitiesFixture()`;`Assets/Editor/Guild/GuildUiVerification.cs` 的 `Fixture()` 追加活动与一个 PENDING 房间,`CaptureAll` 自动截活动页。
- 命令:编辑器未锁时 batchmode `-runTests -testPlatform EditMode -testFilter "Guild"`(**不带 `-quit`**);锁定时先 Roslyn 离线编译体检。

## 6.44 robot 冒烟(`robot/guild_smoke_scenario.go` 新阶段 `activities`)

> 〔2026-12-25 修订〕三个活动自反「上班」整改起在 `GuildActivity` 表里停用(`docs/planning/anti-chore-remediation-v1.md` A2),本段开着必定红在 S1,
> `robot/etc/guild_smoke.yaml` 的 `activities`、`trial` 已改为 `false`。下文 S6、S11 断言的物品 1 来自旧奖励 1、2 号,两行已退役,活动的 `reward_id` 现在是 0。
> 重新启用活动时先改 `robot/guild_activity_smoke.go` 的期望常量,再打开开关;开关和表对不上时 `tools/scripts/tests/smoke_gate.tests.ps1`「帮会活动」会红。

- **账号**(写进契约 §6):B2 = `robot_9211–9213`,B5 = `robot_9214–9215`(**S5 须把默认值从 9217/9218 改为 9214/9215**),B6 = `robot_9216`(A,帮主)、`9217`(B)、`9218`(C)、`9219`(D)。头注释第 4 条补:这些账号首次必须在 zone_a 建角。
- **yaml** `robot/etc/guild_smoke.yaml` 追加 `activities: true`、`activity_accounts: [robot_9216, robot_9217, robot_9218, robot_9219]`、`trial: true`(B6a 阶段 false);字段加在 `robot/config/config.go` 的 guild smoke 结构。
- `guildSmokeIsGuildMessage`(`:567`)追加 5 个消息号;推送沿用 B2 的 `waitPush`。
- **前置**:默认配表、`activity_join_min_hours=0`;4 个账号登录进场,**各自先 `leaveAnyGuild`**(复用 B5 助手;帮主则解散);A 建帮(名带 nonce),B/C/D 申请、A 审批;记 `funds0` 与各人 `contribution_total0`。

| 步 | 操作 | 通过标准 |
|---|---|---|
| S1 | A `GetGuildActivities` | 3 条,type 1/2/3;B6a:灯会、团圆 OPEN,历练 DISABLED;B6b:三条 OPEN;灯会 `blocked_tip_id=0`;若 `my_used_count≥1` → `FAIL step=S1 reason=same-game-day-rerun` |
| S2 | A 点灯 | `my_used_count=1`、`progress=1`;GetPlayerGuild 帮贡 = 基线+20 |
| S3 | A 再点 | `kGuildActivityAlreadyClaimed` |
| S4 | B、C 各点一次 | C 回包 `progress=3`、`threshold_reached`、`funds_granted`;funds=funds0+500;5s 内 A 收到 kind=12(没收到只 WARN) |
| S5 | D 点灯 | 成功;funds 仍 funds0+500 |
| S6 | A 领团圆(4 人在线) | 帮贡 +30;10s 内轮询至 `my_pending_reward_count=0`;背包助手可用时 item 1 +4 |
| S7 | D 登出,B 领团圆 | 成功(已锁存) |
| S8 | D 重登;A 再领 | AlreadyClaimed |
| S9(B6b) | A `StartGuildTrial(3,[A,B,C])` | 回包 `trial_lobby.state=PENDING`、accepted=[A];5s 内 B、C 各收到 kind=12 且 target=自己(没收到只 WARN) |
| S10(B6b) | B `GetGuildActivities` 取 lobby_id → `RespondGuildTrialInvite(lobby,true)`;C 同样 | B 回包 PENDING 且 accepted 含 B;C 回包无错、`state=LAUNCHED`、`battle_id≠0`;A、B、C 20s 内收到 `NotifyBattleStart` 且 battle_id 相同;各自 `SetAutoBattle`(`battle_smoke_scenario.go:341`);都收到 `NotifyBattleEnd`,outcome=SIDE_A_WIN,且结算里三人 `is_dead=false`(否则 WARN 并跳过 S11 的该人断言) |
| S11(B6b) | 15s 内轮询 A 视图 | 历练 `progress=1`;A、B、C 帮贡各 +50;funds 再 +300;`my_trial_battle_id=0` |
| S12(B6b) | A `StartGuildTrial(3,[A,D])` → D `Respond(lobby,false)` | D 回包无错;A 视图房间 ENDED、`end_tip_id=kGuildTrialInviteDeclined`、parameters=[D] |
| S13(B6b) | D 登出;A `StartGuildTrial(3,[A,D])` | `kGuildTrialTeamInvalid` ["offline","<D>"](校验先于建房,不受 S12 冷却影响) |
| S14(B6b) | A `StartGuildTrial(3,[A])` | ["size","0"] |
| S15(B6b) | B `StartGuildTrial(3,[A,C])` | ["initiator_missing","0"] |

全部通过输出 `GUILD_SMOKE_ACTIVITIES_OK`;任一步失败输出 `GUILD_SMOKE_ACTIVITIES_FAIL step=Sx reason=…` 并非 0 退出。

**可重复性**:个人计数按游戏日;重跑前由 Gemini 只对这 4 个测试账号执行
`DELETE FROM mmorpg_guild.guild_daily_counter WHERE player_id IN (<4 个 id>) AND counter_kind=3 AND period_key=<今天>;`
(前置里的解散会删旧进度行)。冒烟脚本本身不碰数据库。

<!-- s6_activities_part11.md -->

# S6 帮会活动 — 第 11 部分:批次文件清单、Gemini 验证、会话协调、待拍板、契约偏差

## 6.45 批次拆分(每子批 ≤30 手改文件,开工前各自向用户申请授权)

生成物不计:`generated/**`、`go/*/generated/**`、`cpp/generated/proto|rpc/**`、`go/proto/**`、`MessageIds.cs`、客户端 Generated。

### B6a-srv(30)

| # | 文件 | 动作 |
|---|---|---|
| 1–2 | `data/schema/guildactivity_table.proto`、`data/GuildActivity.xlsx` | 新建(6.2.1、6.2.2) |
| 3–4 | `data/schema/guildrule_table.proto`、`data/GuildRule.xlsx` | 追加三列并填默认值(6.2.3) |
| 5 | `data/tip/Tip.xlsx` | `//guild_error` 追加 `GuildActivityJoinTooRecent`、`GuildTrialInviteExpired`、`GuildTrialInviteDeclined`、`GuildTrialInviteCooldown`、`GuildTrialServiceBusy`(fault=1);契约 §4 活动码若前批未加一并补 |
| 6 | `data/MessageLimiter.xlsx` | 拿到消息号后:GetGuildActivities 10/1s;其余四个 5/1s |
| 7 | `proto/guild/guild.proto` | 6.4 |
| 8 | `proto/guild/guild_db.proto` | `GuildActivityProgressRecord`(6.5) |
| 9–11 | `cpp/generated/table/{CMakeLists.txt,table.vcxproj,table.vcxproj.filters}` | 登记 guildactivity(照 petrule;核对 activityschedule 缺口是否已由 B5 补) |
| 12 | `go/guild/internal/data/tables.go` | `Tables()` 追加进度表 |
| 13–15 | `go/guild/internal/activity/{rules.go,config.go,rules_test.go}` | 新建 |
| 16–17 | `go/guild/internal/data/{activity_repo.go,activity_repo_integration_test.go}` | 新建(I1–I12) |
| 18 | `go/guild/internal/data/guild_repo.go` | 解散删进度行 |
| 19–21 | `go/guild/internal/logic/{activity_logic.go,activity_logic_test.go,activity_metrics.go}` | 新建 |
| 22 | `go/guild/internal/logic/online_status_resolver.go` | `BatchResolveStrict` |
| 23 | `go/guild/internal/server/guild_server.go` | 五个委托 |
| 24–25 | `go/guild/internal/session/{session.go,session_test.go}` | 白名单 |
| 26–27 | `go/guild/internal/constants/{constants.go,constants_test.go}` | tip 常量(含 B6b 用的四个,一次加齐) |
| 28 | `go/guild/guild.go` | `ValidateTables` + `logic.WithActivities`(原文 `EnableActivities`,按 90 Y-02 改为函数式选项) |
| 29–30 | `go/guild/internal/config/{config.go,config_test.go}` | DSN 不含 `clientFoundRows=true` |

(原稿的 `go/shared/gameday` 改动删除:复用 B5 的 `NextDailyReset`。)

### B6a-cli(11)

`mmorpg-client/tools/gen_messageids.ps1`;`Assets/Scripts/Game/Guild/GuildClient.cs`;`Assets/Scripts/UI/Ugui/Guild/GuildWindow.cs`;`Assets/Scripts/UI/Ugui/Guild/GuildUiRoot.cs`;`Assets/Tests/EditMode/Guild/GuildUiTests.cs`;`Assets/Editor/Guild/GuildUiVerification.cs`;`robot/guild_smoke_scenario.go`;`robot/etc/guild_smoke.yaml`;`robot/config/config.go`;`docs/design/guild-phase2.md` §6;`PROGRESS.md`。历练选人、邀请框、`StartTrial`/`RespondTrialInvite` 留到 B6b-cli。

### B6b-srv1:battle + match(17;另 ≤3 个生成目录工程登记)

| # | 文件 |
|---|---|
| 1–4 | `proto/battle/battle_data.proto`、`proto/battle/battle_node.proto`、`proto/contracts/kafka/match_event.proto`、`proto/match/match_internal.proto`(新建) |
| 5 | `cpp/libs/services/battle/system/battle_result_activity.h`(新建) |
| 6–7 | `cpp/nodes/battle/logic/battle_room_manager.{h,cpp}` |
| 8–10 | `cpp/tests/turn_battle_engine_test/battle_result_activity_test.cpp`(新建)、同目录 `.vcxproj`、`.vcxproj.filters` |
| 11–17 | `go/match/internal/logic/{gather.go,activitybattlelogic.go,activitybattlelogic_test.go}`、`go/match/internal/server/matchinternalserver.go`、`go/match/match_service.go`、`go/match/match_service_internal_guard_test.go`、`go/match/internal/metrics/metrics.go` |

### B6b-srv2:guild(22)

| # | 文件 |
|---|---|
| 1–2 | `proto/guild/guild_db.proto`(两表两枚举)、`go/guild/internal/data/tables.go` |
| 3–6 | `go/guild/internal/config/{config.go,config_test.go}`、`go/guild/etc/guild.yaml`、`go/guild/internal/svc/servicecontext.go` |
| 7–8 | `go/guild/internal/kafka/{trial_result_consumer.go,trial_result_consumer_test.go}` |
| 9–10 | `go/guild/internal/data/{trial_lobby_repo.go,trial_lobby_repo_test.go}` |
| 11–13 | `go/guild/internal/data/{activity_repo.go,activity_repo_integration_test.go(I13–I23),guild_repo.go}` |
| 14–17 | `go/guild/internal/logic/{activity_logic.go(去桩),activity_trial.go,activity_trial_test.go,activity_metrics.go}` |
| 18–19 | `go/guild/internal/logic/{trial_background.go,trial_background_test.go}` |
| 20 | `go/guild/guild.go`(消费者、巡检器、待入队循环) |
| 21–22 | `go/guild/internal/data/trial_result_record.go`(结果键常量与 ack)、`docs/design/guild-phase2.md`(§6 运维段:毒消息、EXPIRED 局、owed 积压的排查与人工补发) |

> **2026-10-08 落码修正(B6b-srv2 已落码;未编译、未 proto-gen、未跑测试)**:实际手改文件与上表的出入。
>
> | 上表 | 实际 |
> |---|---|
> | #13 `guild_repo.go`(解散删历练行) | 解散的改动落在 `guild_manage_repo.go` 的 `DisbandGuild`(删进度行之后、删帮会行之前调 `deleteGuildTrialBattles`,只删 STARTED 行),并在该文件的 op 固定集合里加 `trial_register` / `trial_mark` / `trial_owed`;`guild_repo.go` 只订正了一处注释 |
> | #22 `docs/design/guild-phase2.md` 的运维段 | 该文件不存在;运维段落在本文件 §6.35a |
> | (未列) | `go/guild/internal/data/activity_repo_static_test.go`(语句形状、源码取锁次序、入参校验的静态测试) |
> | (未列) | `go/guild/internal/data/guild_repo_test.go`、`go/guild/internal/logic/economy_flow_integration_test.go`(删表清单加两张新表) |
> | (未列) | `docs/design/guild-phase2/92-handoff.md`(§12.2 / §12.4 的 B6b 落码修正)与本文件各节的落码修正 |
>
> **没有改、但文字已过时的两处**(不在本批清单内):`go/guild/internal/logic/guild_logic.go` 里一处注释、`activity_logic_test.go` 里 `TestTrialStubsB6a` 等用例名,仍是"历练为桩"的口径。
>
> **生成物**:本批给 `proto/guild/guild_db.proto` 加了两表两枚举;`go/proto/guild`、`go/proto/match`(`match_internal`)、`go/proto/battle`、`go/proto/contracts/kafka` 的 Go 生成物要先跑 proto-gen 才有,在那之前 `go/guild` 编不过。

### B6b-cli(7)

`GuildClient.cs`、`GuildWindow.cs`、`GuildUiRoot.cs`、`GuildUiTests.cs`、`robot/guild_smoke_scenario.go`(S9–S15)、`robot/etc/guild_smoke.yaml`(`trial: true`)、`PROGRESS.md`。

## 6.46 Gemini 验证(串行,工作目录 `E:\work\xuanming-server-mmo`)

> 〔2026-12-08 更正:本文的 `E:\work\xuanming-server-mmo` 及其工作树 `E:\work\xuanming-server-mmo-guild` 都指本仓 `luyuan-cpp/xuanming-server-mmo` 当时的本机检出(AGENTS §9 按 GitHub 地址定位,不写死盘符)〕

### B6a-srv
0. 前置:加载 buildenv;`git status --short proto cpp/generated go/proto go/*/generated robot/generated data generated tools/data_table_exporter/state > pre-b6a-status.txt`,生成后逐项对比他人未提交产物未被覆盖;依赖核对(任一不满足即停):`rg -n "GUILD_ASSET_OP_KIND_ACTIVITY_REWARD" proto/guild/guild_db.proto`、`rg -n "TX_GUILD_ACTIVITY_REWARD" proto/common/rollback/transaction_log.proto`、`rg -n "func NextDailyReset" go/shared/gameday/gameday.go`、`rg -n "NotifyGuildChanged" proto/guild/guild.proto`、`rg -n "EnableEconomy|withSyncDelivery" go/guild/internal/logic`、`rg -n "DrainQueued" ../mmorpg-client/Assets/Scripts/Game/Guild/GuildClient.cs`。
1. 导表:`python tools/data_table_exporter/run.py tools/data_table_exporter/exporter_config.yaml`。通过:`generated/tables/guildactivity.json` 3 行;`go/shared/generated/table/guildactivity_table.go` 存在;tip 出现 5 个新码;`tip_enum_ids.json` 只有新增。(FK 列 0 值按"无引用"跳过,`foreign_key.py:13`,无需预案。)
2. proto-gen:过期则 `tools/proto_generator/protogen` 下 `go build -o proto-gen.exe ./cmd`;`pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run -UseBinary -ConfigPath tools/proto_generator/protogen/etc/proto_gen.yaml`。通过:`message_id.txt` 新增 5 个 `GuildService*`;gate `IsClientMessageId` 含这 5 个;路由表 5 项 `ClientProtocol: true`;记录 `kMaxRpcMethodCount` 变化;Agones 块确被改坏才恢复。
3. 回填 MessageLimiter 5 行,重跑第 1 步。
4. C++:MSBuild Debug x64 `/m:1` 编 `cpp/generated/table/table.vcxproj` 与 gate 工程,0 error;Linux CMake 构建 table 目标。
5. Go:`cd go/guild; go build ./...; go vet ./...; go test -count=1 ./internal/activity ./internal/logic ./internal/session ./internal/constants ./internal/config`;设 `$env:GUILD_IT_MYSQL_DSN` 后 `go test -tags=integration -count=1 -v -run "Activity|Lantern|Reunion|Disband" ./internal/data`,输出不得有 SKIP;`go build -o ../../bin/go_services/guild.exe .`;`cd go/client_rpc_router; go build -o ../../bin/go_services/client_rpc_router.exe .; go test -count=1 ./...`。
6. 部署顺序:路由服 → gate(重载 MessageLimiter)→ guild;启动日志无 `ValidateTables` 报错。

> **2026-09-28 落码修正(B6a-srv 已落码,未编译、未导表、未 proto-gen)**:第 5 步有两处要改。
>
> **(1)第 5 步只设了 `GUILD_IT_MYSQL_DSN`,不够。**
> 带上 `-tags=integration` 后,同一包里未打标签的老用例也会参与编译和匹配。`-run "Activity|Lantern|Reunion|Disband"` 除了 `activity_repo_integration_test.go` 的 `TestActivity*`,还会匹配这些读 `GUILD_TEST_MYSQL_DSN` 的老用例:
> - `TestDisbandGuild_*`、`TestGuildLockOrder_*Disband*`
> - `TestAccelerate_LeaveKickDisbandPullDeadlineToNow`
> - `TestFinalize_ActivityRewardOnlyCAS`
>
> 只设一个变量,这些用例会 SKIP,"不得有 SKIP"就无法满足。
> 另外,`TestDisbandPath_*`(`rank_zone_integration_test.go`)先读 `GUILD_IT_MYSQL_DSN`,没设时回落到 `etc/guild.yaml` 的 DSN;那个账号没有建库权限时同样会 SKIP。二选一:
>   - **两个都设**(推荐,解散路径的老回归一并覆盖):
>     ```
>     $env:GUILD_TEST_MYSQL_DSN = "<本地 dev 账号>@tcp(127.0.0.1:3306)/guild_test?parseTime=true&charset=utf8mb4"   # 库名只能 guild_test / guild_it_<pid>_<n>
>     $env:GUILD_IT_MYSQL_DSN   = "<有 CREATE/DROP DATABASE 与 PROCESS 权限的账号>@tcp(127.0.0.1:3306)/"
>     go test -tags=integration -p 1 -count=1 -v -run "Activity|Lantern|Reunion|Disband" ./internal/data
>     ```
>   - **或者收窄 `-run`**,只跑本批用例:`$env:GUILD_IT_MYSQL_DSN=…; go test -tags=integration -p 1 -count=1 -v -run TestActivity ./internal/data`。
>     这与 92-handoff §12.6 第 5b 步是同一条命令。
>
> 两种写法都要加 `-p 1`:并发用例用 InnoDB 的 LATEST DETECTED DEADLOCK 判死锁,别的包的并发测试会覆盖现场。
> 口令不写进任何文件。通过标准不变:全部 PASS,**不得出现 SKIP**。
>
> **(2)补上 90 Y-10 规定的 robot vendor 步骤**(B6a-srv 是必须 vendor 的批次)。放在第 3 步(回填 MessageLimiter 后重跑导表)之后、第 5 步之前,保证 vendor 拿到的是最终生成物:
> ```
> cd robot; go mod vendor; git status --short vendor
> ```
> 只允许出现本批 proto 与表生成物路径(预期在 `robot/vendor/proto/guild/` 与 `robot/vendor/shared/generated/` 下);`modules.txt` 如有变化要写明原因。**出现别的会话的路径就停下报告。**
>
> **其它与正文不同的落点**:
> - 解散删进度行落在 `guild_manage_repo.go` 的 `DisbandGuild`,位置在提前截止之后、删 guild 之前,做法是逐行点删(90 X-14 落码修正)。§6.45 第 18 项写的 `guild_repo.go` 作废。
> - 活动事务的锁序以 92-handoff §12.2 / §12.4 为准:P 接在 C 之后,并豁免第 6 条"先点锁再写"。
> - 现状与待办(MessageLimiter 回填、`gen_schema_index.py`、proto2mysql v0.2.0 同批迁移)见 92-handoff §13。

### B6a-cli
1. `mmorpg-client` 下 `pwsh tools/gen_messageids.ps1`,再跑 `client_compile_check.ps1`。
2. EditMode:`-runTests -testPlatform EditMode -testFilter "Guild"`(不带 `-quit`),`GuildClientTests`、`GuildWindowTests` 全过;编辑器锁定时 Roslyn 离线编译。
3. robot:`cd robot; go mod vendor; go build -mod=vendor -o robot.exe .; go vet -mod=vendor ./...`。
4. 冒烟:按本地开机 runbook 起全栈;执行 6.44 清理 SQL;`.\robot.exe -c etc/guild_smoke.yaml`(`trial: false`);须同时输出 `GUILD_SMOKE_OK` 与 `GUILD_SMOKE_ACTIVITIES_OK`;保留 robot 日志与 guild 日志 `guild_activity` 行。

### B6b-srv1
0. 前置同上;确认属性会话对 `battle_data.proto` 与其生成物的改动已提交或协调;**核对 Redis 同源**:battle 节点配置里 zone Redis 的 host/port/DB 与 `go/guild/etc/guild.yaml` 的 `PlayerLocatorRedis`(127.0.0.1:6379 DB 0)一致,不一致即停下报告。
1. proto-gen。通过:`go/proto/match/match_internal{.pb.go,_grpc.pb.go}` 存在;`cpp/generated/proto/match/match_internal.pb.cc` 已登记进 proto 工程与 CMake(否则照 trade_admin 手补);`rg -n "MatchInternal" cpp/nodes/gate` 不在 `IsClientMessageId`;路由表 `ClientProtocol: false`;battle、contracts/kafka 出现新字段。
2. C++:MSBuild `/m:1` 顺序 proto → grpc_client → battle lib → `cpp/nodes/battle/battle.vcxproj` → `turn_battle_engine_test`;`turn_battle_engine_test.exe --gtest_filter=BattleResultActivity*`,再全量回归;Linux CMake 构建 battle 节点。
3. match:`cd go/match; go build ./...; go vet ./...; go test -count=1 ./...`(重点 `ActivityBattle|Gather|InternalGuard`);`go build -o ../../bin/go_services/match.exe .`。

### B6b-srv2
1. `cd go/guild; go build ./...; go vet ./...; go test -count=1 ./internal/...`;集成 `-run "Trial|Owed|Poison"`,不得 SKIP。
2. 部署顺序:battle → match → 路由服与 gate → guild。guild 日志应有"Trial result consumer started topic=match-results group=guild-trial"(本地 `-Zone` 也**不带** `_zN` 后缀)。

> **2026-10-08 落码修正(B6b-srv2 已落码;以下命令全部未执行,由 Gemini 串行执行)**:上面两步按实际文件展开。
>
> **工作目录**:含本批改动的**完整检出**。落码所在的 worktree(`E:\work\xuanming-server-mmo-guild`,分支 `guild/phase2-finish`)是稀疏检出,缺 `go/schemamigrate`、`tools/scripts` 等,**不能直接在里面编 `go/guild`**;先把分支带进完整工作区。下文的相对路径都从仓库根算。
>
> **0. 前置(任一不满足即停)**
> - B6b-srv1 的 proto 已在:`rg -n "activity_context = 9" proto/contracts/kafka/match_event.proto`、`rg -n "rpc StartActivityBattle" proto/match/match_internal.proto` 各 1 行。
> - 本批的表已在:`rg -n "message GuildTrialBattleRecord|message GuildTrialRewardOwedRecord" proto/guild/guild_db.proto` 2 行。
> - **B6a-srv 的导表已跑完**(上文 B6a-srv 第 1–3 步)。落码时它还没跑:活动与历练的 tip 码只在 `data/tip/Tip.xlsx` 里,生成物里没有。判据:`rg -n "kGuildTrialServiceBusy" go/shared/generated/pb/table/guild_error_tip.pb.go` 有输出,且 `go/shared/generated/table/guildactivity_table.go` 存在。没有就先按 B6a-srv 第 1 步导表。
> - `git status --short proto go/proto cpp/generated robot/generated generated data > pre-b6b-srv2-status.txt`,生成后逐项对比,别人未提交的生成物不得被覆盖。
>
> **1. proto-gen**(命令同 B6a-srv 第 2 步)。通过标准:
> - `rg -n "GuildTrialBattleRecord|GuildTrialRewardOwedRecord|GuildTrialBattleState_|GuildTrialSettleResult_" go/proto/guild/guild_db.pb.go` 有输出;
> - `go/proto/match/match_internal.pb.go` 与 `match_internal_grpc.pb.go` 存在,含 `MatchInternalClient`、`ActivityBattleReject_`;
> - `rg -n "BattleActivityContext|EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_TRIAL" go/proto/battle` 有输出;
> - `rg -n "GetActivityContext|GetFledPlayerIds" go/proto/contracts/kafka` 有输出。
> - 对比 `pre-b6b-srv2-status.txt`:只多出本批与 B6b-srv1 的生成物。本批没有改 robot;robot 的 `go mod vendor` 留给 B6b-cli。
>
> **2. 格式与静态检查**(工作目录 `go/guild`)
> ```
> gofmt -l .            # 期望无输出。internal/data/guild_repo_test.go 在本批之前就有一处 gofmt 差异,若只列出它,记录后继续
> go build ./...
> go vet ./...
> go vet -tags integration ./...
> ```
> 通过标准:build 与 vet 零报错。
>
> **3. 单元测试**(不设任何 DSN;工作目录 `go/guild`)
> ```
> go test -count=1 ./internal/kafka ./internal/config ./internal/activity ./internal/constants ./internal/session ./internal/svc ./internal/server
> go test -count=1 ./internal/logic ./internal/data
> go test -count=1 .
> ```
> 通过标准:全部 PASS。重点看这几组确实跑了(`-v -run` 复核):`./internal/kafka` 的 `TestTrialConsumer_` 与 `TestNewTrialResultConsumer_`;`./internal/logic` 的 `Trial|Settle|Launch|Respond|Owed|Sweep`;`./internal/data` 的 `TrialLobby|TrialResultRecords|TrialSweepLease|TrialTx|TrialSettlePlan|TrialCounterPeriod|ActivityLockOrderInSource|TrialSeqGuards`。不设 DSN 时真库用例 SKIP 属于预期,**只在这一步**。
>
> **4. 真库集成测试**(MySQL ≥ 8.0.29,独占实例;工作目录 `go/guild`;口令不写进任何文件)
> ```
> $env:GUILD_IT_MYSQL_DSN = "<有 CREATE/DROP DATABASE 与 PROCESS 权限的账号>@tcp(127.0.0.1:3306)/"
> go test -tags=integration -p 1 -count=1 -v -run "TestActivityIT_" ./internal/data
> ```
> 通过标准:全部 PASS,**不得出现 SKIP**;历练相关的 `TestActivityIT_Trial*` 与 `TestActivityIT_DisbandDeletesStartedTrialBattlesKeepsHistoryAndOwed` 都在输出里;并发用例(`TestActivityIT_TrialConcurrent*`)没有报 LATEST DETECTED DEADLOCK。`-p 1` 不能省。
> 解散路径与经济流的老回归(读 `GUILD_TEST_MYSQL_DSN`)按 92-handoff §12.6 第 5 步另跑一遍:本批改了 `DisbandGuild` 与两份删表清单。
>
> **5. 出二进制**:`go build -o ../../bin/go_services/guild.exe .`(工作目录 `go/guild`)。
>
> **6. 起服验证**
> - **部署顺序:battle → match → 路由服与 gate → guild**(理由见 §6.35a"部署与告警")。
> - 核对 guild 的 `PlayerLocatorRedis` 与 battle 的 zone Redis 是同一实例同一 DB。
> - guild 启动日志应出现下面五行(Kafka、match 都已起;前四行按此顺序,第 5 行在连上 Kafka 之后):
>   1. `MatchInternal client created (nonblocking dial)`
>   2. `Guild activities wired (Lantern Festival / Mid-Autumn Reunion / Guild Trial): … trial_enabled=true (MatchRpc_configured=true result_consumer=true)`
>   3. `[GuildTrial] Background loops started: goroutine guild.trial_owed_loop … guild.trial_sweeper …`
>   4. `Trial result consumption scheduled: goroutine guild.kafka.trial_results topic=match-results group=guild-trial`
>   5. `Trial result consumer started topic=match-results group=guild-trial`(本地 `-Zone N` 也**不带** `_zN` 后缀)
> - 不应出现:`guild trial closed`(`Guild trial closed`)、`Failed to ensure trial result topic`、`goroutine_panic`。
> - `kafka-consumer-groups --bootstrap-server localhost:9092 --describe --group guild-trial` 能看到该组,追完存量后 LAG = 0。
> - 停服:Linux / 容器里发 SIGTERM,日志应有 `[GuildTrial] Trial result consumer stopped`,进程在数秒内退出。Windows 本地 Ctrl+C 是直接杀进程,看不到这一行,不作判据。
>
> **失败时保留**:失败用例名与断言、`-v` 输出、`SHOW ENGINE INNODB STATUS` 的 LATEST DETECTED DEADLOCK 段、`SELECT VERSION()`;起服失败保留 guild 启动日志全文。
>
> 端到端(建房 → 同意 → 开战 → 结算 → 销账)的冒烟在 B6b-cli 的 robot 阶段(S9–S15),不在本批。

### B6b-cli
1. 同 B6a-cli 1–3。
2. 冒烟 `trial: true`,S9–S15 通过;回归 `battle_smoke`(BATTLE_SMOKE_OK)与 features smoke。
3. `kafka-consumer-groups --bootstrap-server localhost:9092 --describe --group guild-trial` → LAG=0;`mmorpg_guild.guild_trial_battle` 中该 battle_id `state=2, settle_result=1`;SharedRedis `EXISTS battle:activity_result:<id>` → 0。
4. 故障注入(手工一次,验证持久化通道):S10 开战后、战斗结束前停 Kafka broker;战斗结束 60s 后再启动 Kafka。通过:battle 日志有 `battle_activity_result_resend`;8 分钟内(重发或巡检器兜底)该局 `state=2`,guild 日志有 `settled_win` 或 `sweeper_recovered`;SharedRedis 结果键已删除。

## 6.47 与并行会话的协调

- **组队会话**:`gather.go` 只新增 `gatherOptions`、`runGatherWithOptions`、`RunActivityGather`,`runGather` 签名与行为不变;`healOrphanQueuedTicket` 原样调用,若组队先抽成包级 `healOrphanTicket` 则改调它;活动票不设 `team_id`;`MatchInternal` 占一个消息号,proto-gen 与组队、交易会话串行。组队落码后"整队打历练"仍走 `StartGuildTrial`(6.16)。
- **属性会话**:`battle_data.proto` 只末尾追加;重生成的 `battle_data.pb.*` 与对方改动一起核对。
- **交易会话**:TRADE_* 流不受影响;`go/schemamigrate` 归交易会话。
- **聊天会话**:v1 无 GUILD 频道,活动通知不走聊天。
- **帮会其它批次**:B2 提供 `l.notify`、`RefreshQueued`/`DrainQueued`/`AcceptWrite`、`GuildRule` 表、合服闸门;B5 提供 outbox 插入、`EnableEconomy` 同款注入、`withSyncDelivery`、ACTIVITY_REWARD 的 Finalize 分支(只改状态并推 `DELIVERY_DONE`,不做对侧账)、`AssetReasonText`、`leaveAnyGuild`,并**改冒烟默认账号为 9214/9215**;B3b 提供 `GuildMember.name`。

## 6.48 待用户拍板(开工前)

- **U1 "当期 / 每期"指什么**。推荐(本稿默认):个人次数按游戏日;灯会点灯阈值、团圆锁存、灯会资金"每期一次"按**活动档期**;历练资金胜场上限按游戏日。另一选项"期 = 游戏日":只改 `GuildPeriodKey` 为恒返回 DayKey,删 I3b/I7b,界面"本期"改"今日",其余不变。开发配表 0/0 常开时两者行为相同,冒烟不受影响。
- **U2 历练阵亡者是否得奖**。推荐(本稿默认):与引擎发经验金币口径一致,**逃跑或阵亡都不得**帮贡与物品。另一选项"阵亡也算参与":`candidates` 不减 `dead_player_ids`,字段仍保留。

## 6.49 契约偏差(需主设计确认)

1. 新增 tip `GuildActivityJoinTooRecent` 与 `GuildRule.activity_join_min_hours`(开发 0,上线 24)。
2. **同道历练改为邀请确认制**:新增 RPC `RespondGuildTrialInvite{uint64 lobby_id; bool accept}`(进白名单、写限流 5/s)、视图 `GuildTrialLobbyView`、枚举 `GuildTrialLobbyState`、tip `GuildTrialInviteExpired/Declined/Cooldown`、`GuildRule.trial_invite_ttl_seconds`(30)与 `trial_invite_cooldown_seconds`(10);`StartGuildTrial` 语义由"开战"改为"建邀请房间"。原因:契约原写法允许任何成员把他人强拉进战斗。
3. 新增 match 内部服务 `MatchInternal.StartActivityBattle`;`BattleActivityContext`(含 `guild_period_key`)进 battle_data / battle_node / match_event;`BattleResultEvent` 追加 `fled_player_ids = 10`、`dead_player_ids = 11`。
4. 写 RPC 只回活动视图,客户端排队再拉 GuildInfo;如需一次往返可给响应加 `GuildInfo guild = 3`。
5. ACTIVITY_REWARD `deadline_ms=0`(永不中止),不同于契约"created + asset_op_deadline_seconds";背包满保持 PENDING 自动补发;仅永久拒绝(封禁、非法包)为 REJECTED,不补发、帮贡不回收。
6. 视图奖励物品用 `GuildRewardItem{item_id, count}`,guild.proto 不 import asset_op.proto。
7. `guild_activity_progress` 计数列命名 `progress_count`(S6 自定义表,灯会与历练共用)。
8. `GUILD_TRIAL_BATTLE_STATE_EXPIRED` 由巡检器写;EXPIRED 不是幂等终态,迟到结果仍可结算。
9. "当期"按 U1。
10. 历练发奖名单 = team 0 − 逃跑 − 阵亡(U2)− 结算时已不在帮 − 当日次数已满;发起人确认开战时须有剩余次数。
11. B6a、B6b 拆成 B6a-srv / B6a-cli / B6b-srv1 / B6b-srv2 / B6b-cli,各自授权。
12. Kafka 结果保留 7 天,SharedRedis 结果记录 TTL 7 天;guild 停机超过 7 天的胜场不补发。
13. guild 在 K8s 无 manifest(D-14 遗留),ConfigMap 须带 `MatchRpc`、`Activity`,`PlayerLocatorRedis` 必须指 SharedRedis;`MatchInternal` v1 只靠 NetworkPolicy 收口,v1.1 把 `callerauth` 提到 `go/shared` 后要求签名。
14. 活动事务依赖 DSN 不开 `clientFoundRows`,由 `config.Validate` 断言。
15. 新增第 10 张表 `guild_trial_reward_owed`,锁序位置 10(S1 §2.1 追加)。
16. 新增 tip `GuildTrialServiceBusy`(fault=1):match 不可用不回 gRPC 错误,避免客户端 `RequiresReconnect`。
17. 跨服务键契约 `battle:activity_result:{battle_id}`:battle 写、guild 删;要求 battle 的 zone Redis 与 guild `PlayerLocatorRedis` 同源。
18. robot 账号分配写进契约 §6:B2 9211–9213、B5 9214–9215、B6 9216–9219;S5 改默认值。
19. 无会话身份统一回 gRPC `PermissionDenied`(写进契约 §2)。
20. `GuildActivity` 同 type 启用行时间窗不得重叠;写 RPC 只接受该类型当前选中行。
21. 多玩家结算按 `(player_id, 表位置)` 全序交错锁 `guild_player_op_seq`/`guild_asset_op`,写进 S1 规则 2 注释。
22. 活动事务重试用 `withActivityTxRetry`(1213/1205 各最多 2 次),不同于 S1 规则 5 的 `withTxRetry`(1213 一次)。

> **2026-10-08 落码修正(B6b-srv2 落码后新增或订正的偏差;细节在所指小节的落码修正里)**:
>
> | # | 偏差 | 在哪 |
> |---|---|---|
> | 10(订正) | 历练发奖名单 = team 0 − 逃跑 − 结算时已不在帮 − 开战日次数已满;**阵亡者得奖**(U2) | 顶部决策覆盖、§6.29 |
> | 15(订正) | 两张新表的锁序位置是 9(T)与 10(W);`guild_trial_battle` 的 idx_0 是 `(guild_id, state)`,不是 `(guild_id)` | §6.30、`tables.go` |
> | 22(订正) | 活动与历练事务都走 `GuildRepo.inTx`(1213 / 9007 整事务重跑,1205 与子预算到期归一成写冲突),没有 `withActivityTxRetry` | `activity_repo.go` 文件头 |
> | 23 | `TrialResult.Enabled` 必须显式写才开;整段 `Activity` 缺失时节律取默认值、结果消费关闭 | §6.22 |
> | 24 | 没有 `HandlerBudget`:调 match 的预算从 ctx 截止时间倒推,剩余不足 800ms 不调 | §6.26 |
> | 25 | 建房与"同意"之前查合服闸门;带物品而资产通道关闭时建房前拒绝;名单核对只认 MySQL 且先判成员再判在线 | §6.26 |
> | 26 | 开战登记是短事务(先锁帮会行),不是自动提交 upsert;登记与改房间状态用不继承取消的 2s 独立预算 | §6.26 |
> | 27 | 结果消费者只回 error、不回去向;销账在 `SettleTrialResult` 里;不 import logic / config;单次调用 30s 上限、panic 折成暂时性失败 | §6.28 |
> | 28 | 不属于历练的结果回 Skipped 且不销账(正文归入 BadContext) | §6.29 |
> | 29 | 结算的取锁顺序重排:幂等判定提前到事务开头、先锁完全部 Q 再插 O;没有采用预登记的"新插 O 行"例外 | §6.30 |
> | 30 | 帮会已解散时结算、标毒、判过期都不落行;`GUILD_TRIAL_SETTLE_RESULT_GUILD_GONE = 3` 保留不写 | §6.30、§6.31 |
> | 31 | 解散只删本帮 STARTED 的对局行,历史行保留(v1 不清理 `guild_trial_battle`;2026-12-22 起满 101 天随整组清) | §6.41、`tables.go` |
> | 32 | 新增"结果过旧"判定:开战日 ≤ `DayKey(now − 8 天 + 1 小时)` 的结果判毒 | §6.30 |
> | 33 | 结算传合服闸门;合服期间到达的结果让**那个 guild 副本的整个结果消费**(它分到的全部分区,单副本时是全服)停在该消息上重试,其余对局靠巡检器兜底(2026-10-08 评审修复订正,原写"所在分区") | §6.28、§6.29、§6.35a |
> | 34 | 巡检每轮 200 条、租约 = 间隔 − 5s;待入队循环带游标轮转、单轮 500 行、通道关闭时跳过 | §6.32、§6.33 |
> | 35 | 运维段落在本文件 §6.35a(原写的 `docs/design/guild-phase2.md` 不存在);**人工补发与重放工具未做** | §6.35a |
> | 36 | 结算入口加一次不持锁的终态预读:对局行已是 SETTLED 即回 Duplicate 并销账,排在构建奖励、发号、合服闸门之前(2026-10-08 评审修复) | §6.29 第 10 点 |
> | 37 | `MatchRpc.Timeout` 的启动校验区间是 `[300, 2000]`,不是 `(0, 2000]`(2026-10-08 评审修复) | §6.22 第 3 点 |
> | 38 | 巡检器按结果记录结算时逐局兜 panic,不让一局的缺陷截断整轮(2026-10-08 评审修复) | §6.33 第 8 点 |

---

## 附录:对抗评审处理记录

# S6 帮会活动 — 评审处理记录(2026-09-16)

结论:19 条中 17 条采纳、2 条部分采纳、0 条驳回。修订后 S6 由原 8 部分改为 11 部分(`s6_activities_part1.md` … `part11.md`),章节号整体重排。另外自查补了 1 处评审未提的缺口(见末尾)。

| # | 级别 | 问题 | 处理 | 核验与落点 |
|---|---|---|---|---|
| 1 | 阻断 | 历练无同意环节,可强拉他人进战斗 | **已采纳** | 核实 `gather.go:160-166` 先停观战再逐人冻结;契约原文只说"组队打副本"。改为邀请确认制:`StartGuildTrial` 只建 Redis 房间(TTL 30s),新增 `RespondGuildTrialInvite{lobby_id, accept}`,全员同意的那次调用才调 match;另加每人同时一个有效房间、发起人建房冷却 10s、`busy` 原因。Lua 脚本、状态机、崩溃窗口 L1–L8 见 part7 §6.23–6.27;客户端邀请框见 part9;契约偏差 2 |
| 2 | 重要 | 结果事件至多一次,奖励可能永久丢失 | **已采纳** | 核实 `battle_room_manager.cpp:287-296` 失败只打日志,个人结算走 R07(`:1406-1600`)。R07 发件箱由 scene 销账,不能直接复用,改为同纪律的新通道:battle 先写 SharedRedis `battle:activity_result:{battle_id}`(7 天)再发 Kafka,每 10s 查键、仍在则重发(≤30 次);guild 结算进入终态后 DEL 销账;guild 巡检器扫超时 STARTED 行,有记录就直接结算,无记录超 3600s 置 EXPIRED 并有 overdue 告警。part6 §6.19–6.21、part8 §6.33;契约偏差 17 |
| 3 | 重要 | 待发满 16 条时跳过物品,违反 fail-closed | **已采纳**(方案 a) | 核实 `DefaultLimits.MaxPending=16`、商店同流。新增表 `guild_trial_reward_owed`(锁序位置 10),结算事务内写入;`OwedRewardLoop` 每 10s 等窗口有空位转成 op 行并同事务删除。单人 RPC 仍回 `GuildAssetPending`(未提交任何东西,可重试)。集成用例 I21。part2 §6.5、part8 §6.30 i 步与 §6.32;契约偏差 15 |
| 4 | 重要 | 背包满在 S6 被当成 REJECTED,与 S4/S5 的 RETRY 矛盾 | **已采纳** | 核实 S4 §4.10 背包满 = RETRY 不记账、S5 PENDING reason=27001。C6/C7 重写;视图加 `my_pending_reason_tip_id`(最早待发行的 `last_reason`),客户端复用 `AssetReasonText`;REJECTED 仅留给封禁 / 非法包。part3 §6.8–6.9、part4 §6.13、part9 |
| 5 | 重要 | 同步投递与调 match 未扣已用时间,可能超时触发重登 | **已采纳** | 核实 `home_zone.go:28` 1500ms、`GuildClient.cs:199-206`。复用 B5 的 `SyncBudget 2500 / HandlerBudget 3500` 与 `withSyncDelivery`,<300ms 不投;match 预算 `min(1500, 剩余−500)`,<300ms 回 ServiceBusy。单测 `TestLanternSyncBudget`、`TestLaunchMatchBudget`。part3 §6.6 |
| 6 | 重要 | "当期"被一律当游戏日 | **已采纳**(列为待拍板 U1,按推荐默认写) | 个人次数按游戏日;帮会进度按档期 `GuildPeriodKey`(start_at_ms 当天键,0/0 退化为当天);历练资金胜场上限按游戏日。`BattleActivityContext` 增 `guild_period_key`,视图增 `guild_period_key`,文案"本期";新增 I3b、I7b;另一选项只需改一个函数。part1 §6.0/§6.3、part11 §6.48 |
| 7 | 重要 | 客户端刷新做法与 B2 队列纪律冲突 | **已采纳** | 核实 s2 §17.2–17.4、`GuildUiRoot.cs:102-113`、`GuildClient.cs:189`。新增 `ActivitiesQueued`,并入 `DrainQueued(applicantsVisible, activitiesVisible)`;推送、写成功、首次进页都只置标志;写成功需要帮贡时置 `RefreshQueued` 并用 `_pendingNotice` 保留提示;NotInGuild 分支清 `_pendingNotice`。EditMode 用例 2–4、11。part9 §6.37–6.39 |
| 8 | 重要 | "进行中"按 created_ms 保留 420s,gather 失败后发起人被锁 7 分钟 | **已采纳** | 删除 `LoadMyStartedTrial` 时间窗查询;改为读 SharedRedis `battle:lock:{pid}`,锁值对应的历练行仍为 STARTED 才回填 `my_trial_battle_id`。T2 更新;单测 `TestMyTrialBattleIDFromLock`。part3 §6.8 第 6 步 |
| 9 | 重要 | robot 账号与 B5 重叠 | **已采纳**(部分需 S5 执行) | 核实 s5 §5.36 默认 9217/9218、s2 §24.1。定为 B2 9211–9213、B5 9214–9215、B6 9216–9219;活动前置先 `leaveAnyGuild`;头注释补 zone_a 建角要求。S5 默认值须由 S5 修订者改(本角色只能改 S6 文件)。part10 §6.44;契约偏差 18 |
| 10 | 次要 | 同类型多行同时开放可重复领奖 | **已采纳** | `validateRows` 加同 type 启用行时间窗不重叠(0/0 视为全时段);写 RPC 用 `PickForWrite` 只接受该类型当前选中行。C15、`TestValidateRows`、`TestSelectVisibleAndPickForWrite`。part1 §6.2.4/§6.3 |
| 11 | 次要 | 确定性错误会让分区永久卡住 | **已采纳** | handler 区分暂时性 / 确定性;确定性错误(溢出、奖励包构建失败、编码失败)单表写 `SETTLED + POISON`、销账、提交 offset;表增 `settle_result` 列。I23、消费者用例 4。part8 §6.28、§6.31 |
| 12 | 次要 | match 故障回 gRPC 错误导致客户端重登 | **已采纳** | 新增 tip `GuildTrialServiceBusy`(fault=1);match 出错、超时、INTERNAL、预算不足统一回它;gRPC 错误只留给 guild 自身 MySQL/Redis。part3 §6.10、part7 §6.26;契约偏差 16 |
| 13 | 次要 | 本地多 zone 时消费组被加 `_zN` 后缀 | **已采纳** | 核实 `go_services.ps1:381-388` 只匹配带引号的 GroupID。yaml 改为不带引号 `GroupID: guild-trial` 并写注释;验证只查 `guild-trial` 一个组。part7 §6.22、part11 §6.46。(评审引用的 `match_service.yaml:95-99` 实际无 GroupID 行,不影响结论) |
| 14 | 次要 | MatchInternal 调用方不验签 | **部分采纳** | 核实 `callerauth` 是 login 的 internal 包,他服不能 import;match 现有全部方法与 `match-results` topic 对内网同样不验签,属同一信任边界。v1:拦截器拒带会话 metadata + K8s NetworkPolicy 只放行 gate 路由服与 guild;v1.1 把 callerauth 提到 `go/shared` 后要求签名。未在本批做 HMAC:需要移包、密钥分发并改 guild 调用方,超出本批范围。part5 §6.18.3;契约偏差 13 |
| 15 | 次要 | 重复实现 NextReset | **已采纳** | 核实 s5 §5.13 已有 `NextDailyReset`。`activity.NextResetMs` 直接调用它;删 B6a 原第 11–12 项 gameday 改动与原偏差 2;B6a-srv 名额改给 `tables.go`。part1 §6.3、part11 §6.45 |
| 16 | 次要 | 视图引用 ItemGrant,把资产通道 schema 带进客户端 | **已采纳** | 定义 `GuildRewardItem{item_id, count}`;删 import 与客户端 `gen_proto.ps1` 改动。part2 §6.4、part9 §6.36;契约偏差 6 |
| 17 | 次要 | 待发查询用不上索引且可能漏算 | **已采纳** | 拆两条都走 `idx_guild_asset_op_3`:待发 `status=?P AND kind=?K ORDER BY seq`(≤16 行);拒绝 `status=?R ORDER BY seq DESC LIMIT 4` 后内存过滤 kind 与 24h(用 Finalize 写入的 `next_attempt_ms` 判龄,不依赖 created_ms);另加 owed 表 PK 前缀计数。part3 §6.8 第 7 步 |
| 18 | 次要 | 无会话错误码与 S5 不一致;Brokers 为空时 Validate 拒启与正文矛盾 | **已采纳** | 统一 `PermissionDenied`;`Validate` 不再因 Brokers 为空拒启,改 `TrialResultActive()`,为假时打 WARN 并把历练视为未开放(无结算不许开战)。part2 §6.4、part3 §6.7、part7 §6.22;契约偏差 19 |
| 19 | 次要 | 阵亡者也得奖,与引擎口径不一致 | **部分采纳**(列为待拍板 U2) | 核实 `turn_battle_engine.cpp:1388-1389` 只奖"未逃跑且存活"、`BattleSettlementData.is_dead` 存在。`BattleResultEvent` 追加 `dead_player_ids = 11`(C++ 回显),默认结算时排除阵亡者;若用户选"阵亡也算参与",只改候选过滤一行。part5 §6.17.3、part6 §6.20、part8 §6.29 第 4 步、part11 U2 |

## 自查补充(评审未提)

- **S6 缺表定义**:S1 修订(`s1_storage_part7.md:94,108`)已把 `guild_activity_progress`、`guild_trial_battle` 的列与索引交给 B6a/B6b 自行定义,原 S6 没写 message、批次清单也没列 `guild_db.proto`/`tables.go`。已在 part2 §6.5 补全三张表与两个枚举(含 `idx (state, created_ms)` 供巡检器),并把计数列定名 `progress_count`(关闭原偏差 7),批次清单补入。
- **导表 FK 预案删除**:核实 `foreign_key.py:13` 对 0 值跳过,原 Gemini 验证里"FK=0 报错则去掉 cfg_fk"的预案删去。
- **原偏差 6(outbox 状态数值)关闭**:S4 E1 与 S5 §5.6 已统一为 1 PENDING … 4 ABORTED,S6 SQL 一律绑定 `assetop.Status*` 常量。
- **多玩家结算的锁序交错**:按 `(player_id, 表位置)` 全序加锁并给出不成环理由(part2 §6.5 末尾;契约偏差 21)。

## 2026-10-16：全球历练结果topic的耐久启动门禁

本节覆盖正文中“Kafka首次不可用仍先开放历练、后台每30秒恢复”的全球模式行为。`MySQL.RequireTiDB=true` 且历练结果消费启用时，Guild在创建依赖、注册节点和开放RPC之前，同步核验结果topic的严格策略：显式至少三副本、每分区副本分配完整、`min.insync.replicas>=2`、禁止非同步副本选主。核验或配置失败即拒启，已有RF1不自动重分配，也不能由Guild先创建单副本topic后等待match修复。

启动门禁与后续消费者复用 `TrialResultConsumerConfig.TopicSpec()` 和 `shared/kafkautil` 的同一严格策略。副本下限直接写入TopicSpec，不依赖非法 `KAFKA_TOPIC_REPLICATION_FACTOR` 回落到1的兼容逻辑。只有显式dev/test旧MySQL模式保留原后台首次恢复路径；结果消费关闭时不创建结果topic。此项验证了装配策略与失败传播，尚未以真实三broker故障注入验证整个历练结算链。

## 2026-10-21：私有历练大厅的全服 SQL 权威

本节覆盖正文与附录中“Redis易失大厅、TTL自然解套、LAUNCHING过五秒视为结束”的旧规则。生产装配只调用 `NewSQLTrialLobbyRepo`，沿现有 `TrialLobbyRepo` 接口隐藏事务。旧 `NewTrialLobbyRepo` 只保留隔离Redis仓储夹具，不能与生产永久launch混搭；`trialAvailable` 显式拒绝这种组合。项目尚未上线，不把旧Redis快照、当前owner或空SQL表默认为可迁入的授权事实。

`guild_trial_lobby` 保存(2026-12-22 起,结束满 101 天整组清;此前是永久)正规PB `GuildTrialLobbyOriginal`、`GuildTrialLobbyConsents` 和公开 `GuildTrialLobbyView`。Original以独立 `initiator_player_id` 授权发起人，`roster` 是无符号升序的原player/account/revision集合；公开视图可适配发起人在首位，显示下标没有授权含义。Consents是正规wrapper，只有本人携原会话、同全P核当前仍等于固定邀请原owner时才能追加。重试不能替换或补抓当前owner，账号ABA也拒绝。账号只存在私有列，不发送到公开TrialLobby视图。

建房使用既有全局guild号源发唯一lobby ID，不再使用Redis INCR。创建、同意、拒绝、到期与准备开战均在完整角色P无符号升序前缀后取G、真实lobby与slot；同一P保护所有涉及该角色的跨域写，逐表复核不以远端预检替代提交。`guild_trial_lobby_slot(player_id)` 指向真实大厅；`lobby_id=0` 是永久已结清墓碑，cooldown只限制业务发起频率。只有实际大厅4=ENDED可重用，孤儿/未知状态和缺表均拒绝；Redis丢失不影响邀请、同意、启动、占位。

Guild显式配置 `MatchAuthoritySchema`，在同主TiDB连接池只读核Match票完整业务列与Team launch/role，缺失拒启；不从DSN猜schema、不在业务进程建跨域表。首次大厅、每次新同意、首次PREPARED提交同全P反查 `shared/matchentry.TicketOccupiedSQL`：state4或完整空state0才安全，TTL不放queued/pending0；Team只有父5且role5可通过，父4、孤儿、未知均挡；其它Trial必须launch3且role2。Match准入反向读取真实私有slot/lobby，只有核完整原launch及state2大厅才能使用己方精确例外。未接受挑战只是通知意向，真正接受会在同P反查占位。已有观战保留原gather语义，由Match首次direct意图同P捕获并驱逐固定旧op，Guild不复制另一份观战事实。

P之前使用 `shared/placement.LockRoleRoutes` 唯一路由前缀：SQL meta→完整成员涉及的 `(home_zone,player_id%64)` 围栏有序中性ODKU及锁→route聚簇键排序复核→全P，再进入G。角色schema同时是显式DS路由原件schema；启动 `CheckRoleRouteContract` 强读缺失/关闭拒绝，维护态、路由变化、frozen都在任何大厅写前拒绝。真库夹具通过AST读取DS `schema.go` 的五个正式nullable DDL常量，仅在随机自有库显式初始化meta与固定测试route，避免PB空string误造frozen，也不维护第二套DDL。

永久launch的 `request_id=lobby_id`。准备先锁真实state2大厅、完整原同意和全slot，再建PREPARED/ACTIVE，同一事务反核Match/Team；只有成功提交原件后才许可发送Start RPC。结果SETTLED/POISON或核签且绑定原Start的安全Cancel回复，使launch3、role2、lobby4和slot0同事务提交。EXPIRED、负答、超时、帮会解散都不提供取消证明，必须保留原件；解散不再直接释放state2 launch。恢复器只沿原Start规范名单/原独立发起人重放，已确认battle后也恢复大厅LAUNCHED。

解散后正常结束不能误把Match F4当结束证明：F4仍是READY，正常结果不必把它改成5。既有受信Kafka/结果记录消费者在任何Poison或销账之前，先核非0完成时间、真实终局outcome、原dungeon、完整activity上下文、team0严格等于永久原roster，逃跑/死亡集合只能为其子集。坏结果不销账、不清占位，等待完整原件或显式人工恢复；此校验不替代部署的Kafka/结果存储认证。G已不存在时，只消费这份绑定原件的真实终局，同完整P关闭launch/role/lobby/slot，不补造G/T、不发任何奖励；旧终局重复只能命中旧墓碑，不能清玩家此后新大厅的slot。

两个尚未许可远端Start的窗口另有明确终局：PENDING到期；全员同意state2后进程崩在Prepare之前。后台每轮按 `(state,lobby_id)` 索引各取四项、共八项keyset，单轮大厅预算两秒、失败也推进。(2026-12-22 修订:这样轮着看,没过期的也要一个个看过去,开着的房间越多,过期的那间等得越久,成员一直显示「正忙」。现在大厅带一列 `due_ms`,后台只读到期的,先到期的先收,一轮至多 32 个、预算五秒;写下开局原件的事务把它置 0,从此只由原件的终局来关。见[横向扩展设计](../horizontal-scale-logical-db.md) §8.7「只增不减的表要有保留期」。)只有同完整P/G/lobby锁内期限已到且永久 `guild_trial_launch` 确实无行，才能写lobby4/slot0永久取消墓碑；迟到Prepare同锁见4拒绝，因此无任何Start许可可越过墓碑。已有任何launch（包括未知状态）绝不走此路，不以缺Match票推断结束。

这种仅撤销未许可动作的方向使用当前完整P/route锁保护，但不要求当前owner仍等于旧邀请owner，否则历史owner变化可令过期待清理永远停住。它只按原lobbyID和固定原件证明无launch并CAS仍指向旧ID的slot，绝不覆盖新slot、不补抓新owner为旧consent授权。新同意、Prepare、LAUNCHED确认仍严格核固定旧owner，真实launch的终局仍须正证明。

回归源码在 `trial_lobby_sql_test.go` 与 `role_identity_tidb_test.go`：Redis丢失、公开视图不泄账号、原owner/ABA、末票幂等、UNKNOWN不按截止释放、Cancel同事务清占位、取消先于Prepare、Match先赢与末票后抢先、Team父4拒绝、相反名册并发P排序。真库夹具只接受显式数值loopback端口，实际强TiDB连接验证并创建随机自有库；本任务已核资源为 `127.0.0.1:24000`，不假定4000。此批仅源码与gofmt/差异静态检查，尚未生成、编译、运行测试或真实双副本联机；旧Redis单测不充当SQL并发证据。
