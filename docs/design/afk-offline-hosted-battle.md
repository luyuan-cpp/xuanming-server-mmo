# 挂机月卡离线托管参战（问道式离线托管）

> 2026-12-24 C++ / Go 本期已实现、单测通过（engine 590/590、battle 合约 63/63、match team/logic/playercontract 全绿），**未联机验收**；Java / Python 的对齐见 §3 第 6 条。
> 同日晚复核发现 scene 备战仍会拒绝没有大厅会话的人，托管队员实际进不了场；已改（§3 第 3 条），这一处**未编译、未跑单测**，上面的单测数字是改动之前别的窗口跑的。负责人口径：挂机月卡就是正常的月卡挂机，对标问道「离线托管」——
> 玩家开了月卡、关掉客户端，角色照样跟着队伍打怪，服务器全程替他自动出手，照常算参战、照常拿奖励。
> 上位文档：[afk-monthly-card.md](afk-monthly-card.md)（月卡基座）、[player-connection-lost-hold.md](player-connection-lost-hold.md) §4.1（离线托管）、
> [project-vision.md](../planning/project-vision.md)（七条红线）。

## 1. 现状（2026-12-23 读代码核对）

| 环节 | 现状 | 结果 |
|---|---|---|
| 匹配预检 | `go/match` 预检成员会话，`!IsSessionOnline` 一律 `MEMBER_OFFLINE`（`activitybattlelogic.go` `precheckMember`；全局池整队复核「全员在线」`global_pool_matcher.go` `checkGlobalTeamUnit`） | 队里有离线托管的队员，**整队开不了战** |
| scene 建快照 | `PlayerBattleSystem::PrepareBattle` 组快照先解析 gate 路由（`ResolveGateRoute`），没有活会话一律回 1006；进入保留时会话已摘，托管中的人也在内（2026-12-24 更正：原先写成「只看实体在不在，能过」，不对） | 预检放行了也建不出快照 |
| 战斗内自动 | `is_auto` 只活在本场战斗；跨场靠客户端记忆补发 `SetAutoBattle`（客户端 `BattleClient.AutoBattleLatched`） | 没客户端 = 手动：每回合等满 25 秒超时才默认出手，拖累队友 |
| 参战判定 | `DidPlayerParticipate` 要求 `entered_room`（至少一次直连握手 / GetBattleState）（`turn_battle_engine.cpp`） | 没客户端 = 不算参战，**拿不到奖励** |

## 2. 红线自检（project-vision.md）

| 红线 / 准入问 | 结论 |
|---|---|
| 红线 2「零操作收益不倒挂正常游玩」 | 通过：托管角色打的是**同一场、同一套结算规则**的战斗，出手是默认 AI（弱于手动），产出 ≤ 正常游玩；不做翻倍、不做离线额外收益、不做单人离线刷 |
| 红线 3 商业化「轻便利月卡（仅离线托管…，不绑搬砖门票）」 | 通过：离线托管正是月卡已写明的权益；不改成材料翻倍、不每日领灵石（afk-monthly-card.md 2026-11-25 口径） |
| 准入问 2/3「脚本多开刷可交易货源」 | 通过：战利材料 660 / 周 150 全绑定自用；每个托管号要单独花 300 灵石/30 天，月卡本身就是防多开门槛；托管角色不能自己开战，只能跟随在线队长 |
| 准入问 1「不像上班」 | 加分：上班族开月卡后不用守着屏幕也不掉队 |
| 准入问 5「过审」 | 无新 SDK / 外链 / 付费入口，月卡开通入口不变 |

## 3. 方案

1. **协议**：`BattlePlayerSnapshot` 加 `bool offline_hosted = 37;`（离线托管中的真人；开局即托管出手，照常结算）。
2. **match**：成员预检「在线」放宽为「在线，或离线托管中（会话断线等重连 + 挂机月卡有效）」。只放行**被在线队长带着的队员**（发起人自己必须在线）；放不放行只由 match 一处判定（`offlineHostedAllowed`），scene / battle 只认快照标记。
3. **scene**：`ResolveGateRoute` 对托管中的人（`PlayerLifecycleSystem::OfflineHostedIdentity`）放行，快照里的 gate 路由三项留空；`PrepareBattle` 按「没有会话号」标 `offline_hosted`，两者永远一致。普通断线保留仍回 1006，守旗阵抓拍仍只收在线本人。battle 建房只对 `offline_hosted` 放行空 gate 路由，并且不给他发大厅公告（[回合制战斗服务器](turn-based-battle-server.md) §23.5 末）。
4. **battle 引擎**：快照 `offline_hosted` 的玩家 → 开局 `is_auto = true`（连带有技能的灵宠），并计入 `enteredPlayers` + `explicitAutoPlayers`，参战判定照常通过。**不复用 `ai_controlled`**（它跳过个人结算）。中途重连的客户端看到 `is_auto=true`，可随时取消。
5. **战斗中途断线（2026-12-24 已实现）**：协议加 `BattlePlayerSnapshot.afk_hosting_until_ms = 38`。match 在成局备战时（`gather.go` `stampOfflineHosting`）对本场放行托管的战斗盖上挂机月卡到期时刻，不放行的战斗里 scene 说他托管中（预检后才断线），就在落开局原件之前按不在线让他出局、其余人回队（2026-12-24 晚改；原先只清标记照样开打，而他没有 gate 路由，battle 会拒绝整局建房）。battle 建房记下到期时刻；参战者直连断开（`DetachDirectConnection` → `HostDisconnectedPlayer`）且未到期就替他开自动，因此全员就绪时按挂机间隔重装回合 timer（不在断连回调里同步结算）。变阵期 / 已阵亡 / 已逃跑时引擎拒绝，不托管。首领战中途断线不托管（与首领不放行同口径）。
6. **Java / Python 服务端（2026-12-24 已对齐）**：协议字段 37/38、取消自动重装手动窗口、开局离线托管、中途断线托管、match 放行预检与成局盖章、scene 备战放行离线托管均已对齐，单测通过；差异（Java 手动窗口 6s、Java 无 DISCONNECTING 会话键改用等价判据、Python match 集群模式 Redis presence 未移植）见 Java 仓 `PARITY.md` 2026-12-24 条目。
   - 同日晚第 3 条改成「托管的人 gate 路由留空」、第 5 条改成「本场不许托管就让他出局」之后：**Python 都已跟上**（场景快照、战斗节点的建房校验与大厅公告、匹配侧），没跑 pytest；**Java** 的场景和战斗节点已跟上，匹配侧待做，`OfflineHostedRules.stamp` 现在只清标记、不让他出局。

## 4. 放行范围（负责人 2026-12-24 拍板）

| 战斗 | 离线托管参战 |
|---|---|
| PVE 组队（`MATCH_MODE_PVE_TEAM`：野外、副本）、帮会同道历练等 PVE 活动 | ✅ 放行 |
| 首领（Dungeon `boss_trial_kind != 0`：首领试炼、护卫救援、瑞兽迎春等） | ❌ 拒 |
| 一切 PVP（排位、切磋、帮战、锦标赛、生死擂、娱乐场） | ❌ 默认拒；match 配置 `Team.OfflineHostedPvp` 预留开关，后期人少时可开（开之前再评估排位积分公平） |

- 托管参战的材料额度（周 150 等）与在线玩家同口径计入。

## 5. 验证（实现后）

- match 单测：在线队长 + 离线托管队员可开战；队长离线 / 月卡过期队员仍 `MEMBER_OFFLINE`。
- scene 单测：托管中的人备战成功、gate 路由为空，月卡过期回 1006；守旗阵抓拍仍拒。battle 单测：只有托管的人可以缺 gate 路由，谁都不能缺 scene 路由。
- 引擎单测：`offline_hosted` 快照开局 `is_auto=true`、全员就绪按挂机节奏推进、`DidPlayerParticipate=true`、个人结算照写。
- 联机：队员开月卡后杀客户端，队长开 PVE 战斗，队员全程自动出手、战后背包/经验到账。
