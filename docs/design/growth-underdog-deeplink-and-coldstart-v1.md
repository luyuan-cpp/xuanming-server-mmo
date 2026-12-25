# 拉新与防流失三大产品小闭环技术设计（V1）：以弱胜强 A+C · 小游戏分享直达 · 冷启动防鬼服

> **日期**：2026-12-25  
> **状态**：设计定稿并进入 C++/Go 权威服务端与 Unity 客户端全链路实现（Java / Python 对账记入 `PARITY.md` 与增量队列）  
> **上位红线**：[project-vision.md](../planning/project-vision.md) · [battle-underdog-counterplay-and-solutions-v1.md](../planning/battle-underdog-counterplay-and-solutions-v1.md) · [core-gameplay-loop.md](../planning/core-gameplay-loop.md) · [trial-journal-v3-wild-bosses-vows-replay-share.md](../planning/trial-journal-v3-wild-bosses-vows-replay-share.md)  
> **客户端配对设计**：同级客户端仓 `Docs/design/growth-underdog-deeplink-and-coldstart-v1.md`

---

## 一、需求分析

围绕《五行奇谈》首发获客与新手次留，在不硬扩庞大新系统、不触碰七条策划与合规红线的前提下，将现役基建打通为三个自闭环的产品钩子：

1. **闭环一：「以弱胜强」方案 A + C 核心落地**
   - **保新手不秒退（PVE 侧）**：
     - 首领战败结算页输出精准**「破招诊断书」**（定位慢蓄力重劈未防御化劲、回春护卫抬血 `≥ 15%` 未断脉反噬、灵障护盾未破引爆强法、连续被控零净化四大真实死因；并修复直接从主城首领面板开战 `journal_entry_id == 0` 时未填充 `trial_facts` 导致诊断缺失的断层）。
     - 首领试炼志支持 3 档自愿压面板**「束修破境（85% / 70% / 55%）」**与每关内置 **Top 5《全服最低修为破关录像榜》**（展示破关修为对比、支持一键看回放与一键套用本人已拥有的阵法/赛季印/出战灵宠）。
   - **促老手主动晒单（PVP 侧）**：
     - 正式真养成 PVP（`PVP_TEAM` / `1V1` / `3V3` / `5V5` / `天墉生死状` / `真养成切磋`）中，胜方平均入场修为低于败方 **≥ 12%** 时，结算优先授予战术徽记 **`BATTLE_HIGHLIGHT_UNDERDOG_REVERSAL = 6`（「以弱胜强 · 跨 XX% 修为反杀」）**；
     - 论剑「问道名局」新增**「以弱胜强神局」**榜单（当季 Top 10 穿满 8 槽、携宠、非逃跑/非投降、打满 `≥ 4` 回合的跨修为反杀真局，钉住 `match_battle_report.ref_count` 供全服观摩与抄配招）。
2. **闭环二：微信 / 抖音小游戏分享直达参数（DeepLink Query）与通用战报/约战口令**
   - 补齐**通用战报分享帖 `#BR:<share_id>#`**（覆盖论剑反杀、生死状、1V1 切磋及常规试炼回放，14 天有效期、每人最多 10 张 FIFO、`ref_count + 1` 钉住正文，不破坏 `BR-9` 未分享私密战报边界；同时为 `MATCH_MODE_PVP_CHALLENGE` 与 `MATCH_MODE_1V1` 开启战报录制）。
   - 补齐**开放式 1V1 好友切磋邀请票 `#DUEL:<challenge_id>#`**（复用 `match_challenge_invitation`，支持 `target_player_id = 0` 生成 10 分钟有效期的待认领切磋票，微信/抖音好友点卡片进游后原子绑定首位应战者立即开打）。
   - 客户端打通微信/抖音小游戏 `getLaunchOptionsSync().query`、`onShow`、`shareAppMessage`、`setClipboardData`（严格**先判 `tt` 再判 `wx`**，零物质返利诱导文案），支持 `?share=tjc|br|duel&id=<uint64>` 冷热启动直达对局或回放。
3. **闭环三：冷启动严防“鬼服体感”**
   - 核验常驻排位与技能克隆默认仅开放 `1V1` + `3V3`（客户端旧面板同步按 `AllowedTeamSizes` 收口防误投关闭档位）；
   - 修复 `go/match` `GetQueueStatus` 此前仅在 `PVP_TEAM` / `SKILL_CLONE` 下发 `wait_prompt_seconds = 120` 的缺口，将 `POLARITY_5V5` 与多人 `PVE_TEAM`（`team_size > 1`）等排队模式一并纳入 120 秒「继续等待 / 取消并去单人试炼」引导；
   - `go/match` 目录加载 `Dungeon.scene_id`，客户端从试炼志卷四跨图传送前往三境明雷（`9000 / 34 / 30`）时保留所选誓约与束修档位并在抵达后衔接一键开战。

### 上位红线五问准入自检

1. **普通零氪 / 反「上班」**：0 每日签到、0 限时排班、0 体力或次数限制；束修破境、最低修为榜与分享直达完全免费且随时可玩可停。
2. **个人开发者收入**：0 新增可交易材料产出，不改动 95:5 经济总账；多流派克制与公开名局观摩自然提升玩家对流派槽位、制书提速与角色/特效外观的直购意愿。
3. **物价与长期循环**：所有榜单与分享均为纯荣誉/策略复盘，0 额外 Elo 加减分、0 银两或材料发放，杜绝刷分刷料。
4. **防骗与资产安全**：分享参数仅承载纯数字永久 ID（`card_id` / `share_id` / `challenge_id`），不含外链或自由文本；一键套用配招仅调用现役权威装备/阵法/赛季印/召唤接口校验本人真实持有权。
5. **商店与小游戏过审安全**：分享标题仅描述客观战局/切磋邀请，严禁任何「分享领奖励/点一下」诱导词；不收集额外隐私，严守 `BR-9` 未公开战报隔离。

---

## 二、设计分析

### 2.1 客观入场修为标尺（`entry_power_score`）与「束修破境」

1. **纯函数修为标尺（`cpp/libs/services/battle/system/underdog_power_rules.h`）**
   - 输入：`level`、人物有效三维（`max_health`、`max(physical_attack, magic_attack)`、`defense`、`speed`）与战斗副属性、首发出战灵宠三维（无宠誓约计 0）、以及 `restraint_tier`（`0..3`）。
   - **防脱装裸奔夹取底线（Anti-Strip Floor）**：
     - 定义同等级白板满槽基准分 `MinBaselinePowerForLevel(level)`；人物面板折算分低于该等级底线时按底线夹取。高阶玩家若想在 PVE 压低入场修为冲击《最低修为解法录》，必须光明正大勾选公开的**「束修印」**等比压制全属性，脱装备裸奔无法降低计分。
   - **束修三档（`TrialRestraintTier`：`0`=常规 100%，`1`=一重 85%，`2`=二重 70%，`3`=三重 55%）**：
     - 仅允许 `PVE_SOLO / PVE_TEAM` 且 `IsBossTrialKind(boss_trial_kind)` 且关联试炼志关卡携带（越界或 PVP 携带一律 fail-closed 拒绝）。
     - `TurnBattleEngine::Initialize` 在生成玩家与灵宠战斗单位时，将人物与灵宠 `max_health / health / physical_attack / magic_attack / defense` 按 `85% / 70% / 55%` 整数折算（至少保留 1；**速度不变**以保留配速解控博弈），`entry_power_score` 同步按同比例折算。
   - **8 部位满装标记**：`PlayerBattleSystem::BuildBattleSnapshot` 统计 `equiploadout::kFormalSlots`（槽位 `3..10`）实际穿戴件数写入 `BattlePlayerSnapshot.worn_formal_equip_count = 39`，供 PVP 逆鳞反杀榜防假赛校验。

### 2.2 PVE 战败「破招诊断书」与全入口事实覆盖

1. **全首领试炼入口填充 `trial_facts`**：
   - `TurnBattleEngine::BuildSettlement` 原先仅在 `trial_context.journal_entry_id != 0` 时填充 `trial_facts`；现扩展为 **`journal_entry_id != 0 || IsBossTrialKind(bossTrialKind)`** 均输出完整首领机制统计，确保新手从主城首领面板直入战败也能拿到精准破招诊断。
2. **新增 4 项精确败因事实字段（`BattleTrialJournalFacts` `30..35`）**：
   - `uint32 restraint_tier = 30;`
   - `uint32 entry_power_score = 31;`
   - `uint64 boss_max_health = 32;`（供精确判定回春护卫累计回血 `boss_guard_heal_total * 100 >= boss_max_health * 15` 且 `heal_interrupt_backlash_count == 0`）
   - `bool died_to_unparried_cleave = 33;`（本局有友方单位在未防御且无护盾状态下被首领慢速重劈直接击倒）
   - `bool hit_by_unbroken_barrier_blast = 34;`（灵障首领蓄盾期护盾未被击碎而放出强法重击命中己方）
   - `uint32 ally_controlled_turns = 35;`（己方因眩晕/冰冻/封灵/睡眠累计损失行动回合数，配合零净化/抗控触发给出尾速解控诊断）

### 2.3 《全服最低修为破关录像榜》（`match_trial_underdog_solution`）

1. **权威存储（`proto/match/match_authority.proto` + `go/match/internal/authority/trial_underdog_solution.go`）**：
   - 表 `match_trial_underdog_solution`，主键 `(journal_entry_id, player_id)`，二级索引 `(journal_entry_id, entry_power_score, total_rounds, achieved_ms)` 与 `(battle_id)`、`(player_id)`。
   - **写入时机**：在 `completion.go` 终局同一 SQL 事务内调用 `recordTrialUnderdogSolutionTx`：
     - 准入条件：`mode == MATCH_MODE_PVE_SOLO`、玩家获胜未逃跑、`journal_entry_id != 0`、`entry_power_score > 0` 且本局成功保存了战报回放（`reportWrite.saved`）。
     - 同一 `(journal_entry_id, player_id)` 仅当新成绩更优（`entry_power_score` 更低，或同分且 `total_rounds` 更少）时替换；随后锁定该关卡全部行（最多 6 行），按 `(entry_power_score ASC, total_rounds ASC, achieved_ms ASC, battle_id ASC)` 截留 **Top 5**，超出淘汰行与被同人覆盖的旧 `battle_id` 统一经 `adjustBattleReportRefCountsTx` 原子 `-1`，新入榜 `battle_id` 原子 `+1`。
   - **查询与鉴权**：
     - 新增 `MatchService.ListTrialUnderdogSolutions(journal_entry_id)` 返回 Top 5 `TrialUnderdogSolutionView`。
     - `BattleReport()` 增加 `isTrialUnderdogReplayAllowed(ctx, battleID)` 放行在榜 `battle_id`；`role_fence_purge.go` 删角收尾清理在榜角色的 `player_name`。

### 2.4 PVP「以弱胜强 · 逆鳞反杀」金印与问道名局双榜

1. **引擎结算判定（`TurnBattleEngine`）**：
   - 在真养成 PVP 模式（`!UsesFreePreset()` 且双方均为真人阵营）统计两队入场平均 `entry_power_score`。
   - 若本方获胜、未投降未逃跑，且敌方平均修为 `oppAvg > selfAvg`，计算反杀跨度百分比 `deficitPct = (oppAvg - selfAvg) * 100 / oppAvg`。
   - 当 `deficitPct >= 12` 时：`ComputeHighlightKind` 最高优先级返回 **`BATTLE_HIGHLIGHT_UNDERDOG_REVERSAL = 6`**，并将 `entry_power_score`、`opponent_avg_power_score`、`underdog_deficit_pct`、`worn_formal_equip_count` 写入 `BattleSettlementData`（`59..62`）与 `PlayerBattleResult`（`56..58`）。
2. **论剑「以弱胜强神局」榜（`match_ranked_underdog_battle`）**：
   - 在 `ranked.go` 结算合流链路维护当季 **Top 10** 跨修为反杀名局（主键 `(season_id, battle_id)`，索引 `(season_id, underdog_deficit_pct, winner_rating_centi)` 与 `(player_id)`）。
   - **防假赛四重硬门禁**：① 正式论剑胜局且 `underdog_deficit_pct >= 12`；② 胜方代表玩家 `worn_formal_equip_count >= 8` 且 `starter_pet_table_id != 0`；③ `total_rounds >= 4` 且败方无人中途逃跑/投降；④ `match_battle_report` 正文存在（入榜 `ref_count + 1`，挤出 Top 10 或赛季换季时 `ref_count - 1`）。
   - 随 `GetRankedProfileResponse.underdog_battles = 15` 一并下发客户端（复用 5 秒内存缓存），并在 `BattleReport()` 放行公开回放。

### 2.5 通用战报分享帖 `#BR:`、开放 1V1 切磋票 `#DUEL:` 与小游戏 DeepLink

1. **开启 1V1 与切磋战报录制**：`go/match/internal/logic/battle_replay_policy.go` 将 `MATCH_MODE_PVP_CHALLENGE` 与 `MATCH_MODE_1V1` 纳入 `recordReplayFor`。
2. **通用战报分享帖（`match_shared_battle_report`）**：
   - `MatchService.CreateBattleShareCard(battle_id)` → 校验调用者本人 `match_player_battle_report` 存在该局且 `match_battle_report` 正文存在；同一 `(owner_player_id, battle_id)` 未过期幂等复用；新签发 14 天 TTL、单人上限 10 张 FIFO、`ref_count + 1`。
   - `MatchService.GetBattleShareCard(share_id)` / `GetSharedBattleReplay(share_id)` → 任意登录玩家凭未过期 `share_id` 直接读取摘要与回放外壳（不放开裸 `battle_id` 遍历，严守 `BR-9`）。
3. **开放式 1V1 切磋邀请票（零新表，扩展 `match_challenge_invitation`）**：
   - `ChallengePlayerRequest` 新增 `bool open_share_ticket = 4;`：当 `open_share_ticket == true` 时允许 `target_player_id == 0`，有效期设为 **10 分钟（600,000 ms）**，同一发起者旧的未认领开放票自动作废换新。
   - 新增 `MatchService.GetChallengeInvite(challenge_id)` 供点开卡片的好友预览发起者昵称与自定义切磋规则；好友确认后调用既有 `RespondChallenge(challenge_id, accept=true)`，服务端在 `lockActor` 锁序下原子将 `target_player_id = 0` CAS 绑定为 `responder`（禁止本人接自己的票），校验发起者在线空闲后立即拉起 1V1 切磋对局。
4. **客户端小游戏桥与 DeepLink 路由器（策略 + 协调器模式）**：
   - `MmorpgMiniGame.jslib` 新增 `MmorpgMiniGame_GetLaunchQuery`、`MmorpgMiniGame_RegisterOnShowQuery`、`MmorpgMiniGame_ShareAppMessage`、`MmorpgMiniGame_SetClipboardData`（严格先判 `tt` 再判 `wx`）。
   - 纯 C# `MiniGameDeepLinkModels` 统一编解码 `share=tjc|br|duel&id=<id>` 与聊天/剪贴板口令 `#TJC:<id>#` / `#BR:<id>#` / `#DUEL:<id>#`。
   - `MiniGameDeepLinkCoordinator` 挂载于 `AppBootstrap`：未进城前缓存 `PendingIntent`，监听 `GameClient.OnSceneEntered` 进城后自动派发；已在城内触发 `onShow` 时主线程即时派发。

### 2.6 冷启动防鬼服收口

1. `go/match/internal/logic/getqueuestatuslogic.go`：对所有需凑真人的排队模式（`PVP_TEAM`、`SKILL_CLONE`、`POLARITY_5V5`、`1V1`、`5V5` 及 `PVE_TEAM` 且 `team_size > 1`）统一返回 `WaitPromptSeconds = ActiveRanked().WaitPromptSeconds()`（默认 120 秒）。
2. `go/match/internal/catalog/catalog.go`：`DungeonRow` 补读 `Dungeon.scene_id`。
3. 客户端：`RankedLobbyPanel` 与 `BattleQueuePanel` 对齐 `AllowedTeamSizes`（默认仅 `[1, 3]` 可选）与 120 秒转单人试炼按钮；`TrialJournalUiRoot` 跨图传送三境明雷时缓存 `(entryId, targetSceneId, vowMask, restraintTier)`，抵达目标野外图后在 `CityTravelUiRoot` 顶栏保留配置并提示一键开战。

---

## 三、思想分析

1. **最小完整改动（Ponytail / KISS）**：开放式 1V1 切磋直接复用 `match_challenge_invitation` 的 `target_player_id = 0` CAS 认领，省去整套新房间表与状态机；战报引用计数统一走现役 `adjustBattleReportRefCountsTx`，零重复淘汰逻辑。
2. **设计模式显式选型**：客户端小游戏分享与剪贴板采用**适配器模式（Adapter）**屏蔽 `tt` / `wx` / WebGL 浏览器 / 原生 App 四种宿主差异；DeepLink 派发采用**命令/路由器模式**将“冷启动挂起意图”与“进城后执行动作”解耦，杜绝未登录完成时盲发 RPC。
3. **单一真相与确定性**：`entry_power_score` 与束修折算收口在唯一纯头文件 `underdog_power_rules.h`，C++ `Scene` 与 `TurnBattleEngine` 共用同一份公式，无第二套估算口径。

---

## 四、漏洞分析与权威防线

| 潜在漏洞 / 边界场景 | 权威防线（Fail-Closed） |
|---|---|
| 高等级玩家脱掉装备裸奔霸占 PVE《最低修为破关榜》 | `entry_power_score` 按角色当前等级满槽白板基准 `MinBaselinePowerForLevel(level)` 保底夹取；压面板只能通过公开的 `restraint_tier (85%/70%/55%)` 全属性等比折算 |
| PVP 双方约定脱装/秒投刷「以弱胜强神局」榜 | 强制校验胜方 `worn_formal_equip_count >= 8`、携首发出战宠、`total_rounds >= 4` 且败方 `!fled && !surrendered`；且徽记 0 Elo / 0 材料收益 |
| 榜单或分享帖无限累积撑爆 `match_battle_report` | PVE 解法榜每关硬锁 Top 5、论剑反杀榜每季硬锁 Top 10、个人战报分享帖硬锁 10 张 FIFO + 14 天 TTL；一切替换/淘汰同事务递减 `ref_count` |
| 攻击者枚举 `battle_id` 偷看他人未分享私密战报 | `GetBattleReport` 维持 `BR-9` 仅放行参战者及在榜公开名局；个人分享必须凭 63 位打散永久 ID `share_id` 调 `GetSharedBattleReplay` |
| 开放式 1V1 切磋票被发起者自己点击，或多人同时点击抢单 | `RespondChallenge` 强校验 `responder != challenger_player_id`，并在事务行锁内 CAS 绑定首个应战者，后续点击者明确收到已失效/已开战提示 |
| 注销/删角后榜单残留旧角色名 | `role_fence_purge.go` 同步清理 `match_trial_underdog_solution`、`match_ranked_underdog_battle` 与 `match_shared_battle_report` |
| 小游戏分享文案触发微信/抖音诱导分享封禁 | 分享文案全部入 `UiText_Game.xlsx` 受控管理，仅含战局/约战事实描述，零奖励诱导词，并通过合规禁用词扫描单测 |

---

## 五、步骤分析与执行步骤

1. **步骤 1（协议与本地化配表）**：增量扩展 `battle_data.proto`、`player_battle.proto`、`player_battle_result_comp.proto`、`team.proto`、`match_authority.proto`、`match_service.proto`；编写幂等脚本向 `UiText_Game.xlsx` 追加中英双语文案；运行导表与 `proto-gen-run`。
2. **步骤 2（C++ 战斗引擎与场景快照）**：新增 `underdog_power_rules.h`；在 `player_battle.cpp` 写入 `worn_formal_equip_count` 并透传束修与反杀结算字段；在 `turn_battle_engine.{h,cpp}` 实现束修折算、全入口首领败因事实采集与 `BATTLE_HIGHLIGHT_UNDERDOG_REVERSAL` 评定；补齐 C++ 引擎单测与静态预检。
3. **步骤 3（Go Match 权威榜单、分享帖、开放切磋与冷启动排队）**：注册新表至 `schema.go`、`table_placement.go`、`role_fence_purge.go`；实现 `trial_underdog_solution.go`、`shared_battle_report.go`、`ranked.go` 反杀神局榜、`challenge.go` 开放切磋票、`battle_replay_policy.go` 切磋录回放与 `getqueuestatuslogic.go` 120s 提示；跑通 Go 单测与格式/完整性检查。
4. **步骤 4（Unity 客户端同步与 UI/小游戏桥落地）**：同步协议与配表；扩展 `MmorpgMiniGame.jslib` + `MiniGameShareBridge` + `MiniGameDeepLinkModels` / `MiniGameDeepLinkCoordinator`；升级结算破招诊断、试炼志束修与最低修为榜、论剑反杀金印与神局页签、切磋坊一键发约战卡、聊天口令解析及野外明雷跳图续战；补齐 EditMode 单测并通过 `client_compile_check.ps1`。
5. **步骤 5（对账登记与回归核验）**：在 `docs/PROGRESS.md` 与 Java 仓 `PARITY.md` 登记双服状态，汇总编译与单测真实运行证据。
