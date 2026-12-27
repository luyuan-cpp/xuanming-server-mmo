# 新手四步非阻塞情景弱引导与路牌任务一键直达技术设计（V1）

> **日期**：2026-12-25  
> **状态**：设计定稿并进入客户端与本地化配表闭环落地（零新增服务端持久化表、零改动既有 RPC 协议，天然兼容 C++/Go、Java 21 与 Python 三套权威服务端）  
> **上位红线**：[project-vision.md](../planning/project-vision.md) · [core-gameplay-loop.md](../planning/core-gameplay-loop.md) · [mission-and-reward-content-v1.md](../planning/mission-and-reward-content-v1.md) · [growth-underdog-deeplink-and-coldstart-v1.md](growth-underdog-deeplink-and-coldstart-v1.md)  
> **客户端配对设计**：同级客户端仓 `Docs/design/starter-onboarding-weak-guide-v1.md`

---

## 一、需求分析

### 1.1 背景与真实流失断点

《五行奇谈》已具备新号进城自动获赠首宠「绛铃」、8 个一次性路牌任务（`Mission 18..25`，见 [mission-and-reward-content-v1.md](../planning/mission-and-reward-content-v1.md)）、首领公开预告与战败「破招诊断书」。但面向微信/抖音小游戏与 App 冷启动泛用户时，新角色前 5～10 分钟仍存在 **3 个典型秒退断点**：

1. **进城前 30 秒空窗**：首环任务 `18 初试身手` 默认未接取，新号首次进天墉城右侧任务栏为空；且已接取的路牌任务卡仅能查看详情，缺少「一键前往」对应玩法面板的直达能力。
2. **首战「人宠双指令 + 慢蓄力重劈反制」认知门槛**：
   - 泛用户首战第 1 回合常不知道“每回合人物选 1 招后还需再给灵宠选 1 招”；
   - 首次遇到破阵首领「慢蓄力重劈」公开预告时，容易忽略右下「一键化劲防御」反制入口，白吃重劈受挫。
3. **首胜后「待自选材料额度 → 打造并穿戴首把 1 级武器」断链**：
   - 首领试炼胜利发放的是「待自选材料份额」（普通胜 `+10`），而非成装直接入包；
   - 材料自选弹窗在阶段一（660 池）缺少「一键全选打造材料」快捷填充，且领完材料后到「打造页选 1 级武器 → 造出本体 → 穿戴上身」跨越多个页签，无人顺手指路时极易卡在半途。

### 1.2 核心边界：做什么 vs 严禁做什么

- ✅ **要做**：3～5 分钟走完「首战 → 识破重劈 → 领料 → 打造并穿戴首把 1 级武器」的 **4 步非阻塞情景弱引导** + **8 个路牌任务（`18..25`）一键直达**。
- ❌ **严禁做**：
  - 严禁全屏黑遮罩锁死屏幕、严禁强制红圈手指拦截自由点击、严禁冗长 NPC 剧情对话弹窗；
  - 严禁阻塞微信/抖音小游戏 `#DUEL:` / `#TJC:` / `#BR:` 分享冷热启动直达；
  - 严禁新增每日打卡、限时引导奖励或额外免费材料（保持终身 `660` 份首套材料总账分毫不改）。

### 1.3 上位红线五问准入自检（[project-vision.md](../planning/project-vision.md) §二）

1. **普通零氪 / 反「上班」**：0 每日签到、0 限时倒计时、0 强制锁屏；随时可关、隔周回来按权威进度无缝续接。**通过**。
2. **个人开发者收入**：0 额外材料或货币发放，更快帮新玩家体会回合破招与造装正反馈，提升首日留存与后续外观/流派槽转化基数。**通过**。
3. **物价与长期循环**：完全复用现役权威任务（`AcceptMission`）、材料自选（`ClaimEquipmentMaterialReward`）与打造穿戴（`CommitEquipmentCraft` / `EquipItem`）接口，不改 `660 / 周 150` 经济账。**通过**。
4. **防骗与资产安全**：不涉及玩家间交易、外链或自由输入文本。**通过**。
5. **商店与小游戏过审安全**：无诱导分享、无广告/支付入口变更，全部新增玩家可见文案走 `UiText_Game.xlsx` 中英双语导表并通过禁用词扫描门禁。**通过**。

---

## 二、设计分析

### 2.1 为什么不新增服务端存档表与新协议（跨三服零漂移）

| 维度 | 新增服务端 `tutorial_bits` 表/协议 | 复用现役权威快照推导 + 自动接首环 `AcceptMission(0, 18)`（采纳） |
|---|---|---|
| **跨设备权威持久性** | 需改 `player_comp.proto`、TiDB 迁移、三服同步 | 新号首次进城满足全未接条件时调一次现役 `AcceptMission(0, 18)`，任务状态永久落 TiDB/MySQL；毕业条件由权威 `Equipment`（已穿正式装备）/ `MaterialReward`（`LifetimeEarned`）/ `Missions` 唯一决定，老号换新机/清小游戏缓存也 **100% 不会重弹** |
| **已有服务端单测与冒烟兼容** | 若改 `PlayerMissionSystem::Initialize` 默认接任务，会打红既有 `PlayerMissionSystemTest`（断言初始 `MissionSize == 0`）与 `RunFeaturesSmoke`（默认只读） | 服务端零行为破坏，C++ 单测与 Go Robot 冒烟 100% 原样绿灯 |
| **三服务端同步成本** | C++/Go、Java 21、Python 三仓均需改协议与落库 | 零新 RPC、零表结构变更，三套服务端天然 100% 对齐 |

> 局内瞬态气泡（「第 1 回合人宠双动已读」「首次化劲防御提示已读」「主城指引条本轮收起」）仅按 `playerId` 记入客户端轻量偏好位掩码（`StarterDismissMask`），一旦角色穿戴首件正式装备或脱离新手阶段，权威毕业判定直接接管并永久静默。

### 2.2 四步弱引导状态机与路牌导航矩阵

1. **首环自动接取与追踪**：
   - 触发条件：角色在主城就绪、无挂起小游戏 DeepLink 意图、权威 `Missions` 快照已返回且全部任务均为 `PLAYER_MISSION_NOT_ACCEPTED`，其中 `Mission 18（初试身手, scope=0）` `can_accept == true` 且当前无资产/任务写操作在途。
   - 动作：同一 `(playerId, connectionIdentity)` 会话至多自动发起一次 `AcceptMission(0, 18)`，回包激活后自动加入 `MissionTrackingState` 当前追踪。
2. **8 条路牌任务（`Mission 18..25`）一键直达映射**：
   - `18 初试身手` → 打开 `BossTrialPrepPanel` 并预选「破阵首领 · 回春阵（普通 `101`）」；
   - `19 四阵识途` → 按首个未完成条件（`31` 回春阵 / `32` 护势阵 / `33` 灵障 / `34` 玄毒）打开 `BossTrialPrepPanel` 并定位对应首领普通难度；
   - `20 三境问首` → 按首个未完成条件（`35` 观海长堤风眼妖尊 / `36` 瀑布镇水镜妖尊 / `37` 古庙庭院潮汐妖尊）打开 `TrialJournalUiRoot` 定位对应卷四明雷首领条目；
   - `21..24 修为线` → 未满目标等级时打开 `BossTrialPrepPanel` 历练升级；可领奖时打开任务详情领奖；
   - `25 三境寻灵` → 打开 `CityTravelUiRoot` 世界地图面板前往未完成灵宠栖息地。
3. **四步情景引导流转**：
   - **Step 1（进城首战引路）**：未穿正式装备、`LifetimeEarned == 0` 且背包无已造武器 → 主城顶部安全区下方展示非阻塞轻指引条「已获赠灵宠【绛铃】，前往【首领试炼】赢取首把武器材料」+ `[前往试炼]`。
   - **Step 2（首战第 1 回合人宠双指令）**：参战非回放/非观战、第 1 回合等待指令且未开自动 → 命令环左侧非阻塞气泡先提示「先为【角色】选招」，角色提交后实时切换为「再为【灵宠】选招」，双指令提交或回合推进即自动永久完成。
   - **Step 3（首次首领蓄力预告化劲防御）**：参战等待指令且 `QuickParryBtn` 当前激活可见（本轮存在针对本人/灵宠的蓄力重击预告）→ 在 `QuickParryBtn` 正上方展示非阻塞反制提示气泡，玩家点击 `QuickParryBtn`、手选防御或完成本轮出招即自动永久完成。
   - **Step 4（首胜领料 → 打造并穿戴首把 1 级武器）**：
     - 有待领材料额度（`CanClaim && BatchUnits > 0`）→ 结算页高亮「去自选领取」按钮，主城指引条一键打开材料自选窗，且阶段一材料自选窗提供 `[全选打造材料]` 一键填满按钮；
     - 已领首场 10 份打造材料、距首把 1 级武器还差 10 份 → 主城指引条清晰显示 `已有 X/Y 份打造材料，再胜 1 场试炼即可造出首把武器` + `[继续试炼]`（若 `Mission 18` 可领奖亦提示可顺手领奖）；
     - 打造材料已够 1 级武器（`>= 20`）且尚未打造 → 主城指引条 `[去打造武器]` 一键打开 `EquipmentWindow` 打造页并自动选中「武器（`kind=11`）」与最低等级可造武器配方；
     - 背包已有打造好的武器但未穿戴 → 指引条 `[立即穿戴]` 一键调用权威 `EquipItem(itemId)`（或打开装备总览定位武器槽）；
     - 权威 `Equipment`（`bag_type=2`）检测到已穿戴任意正式装备（`EquipKind 11..16`）→ 触发一次毕业轻提示并永久收起全部新手引导。

---

## 三、思想分析

- **用状态推导替代脚本锁屏（State / Specification 模式）**：传统线性脚本引导一旦遇到断线重连、小游戏切后台、好友拉进切磋或玩家提前自己造了装备就会卡死在某一步；改为**每帧从权威快照纯函数推导当前所处阶段**，玩家跳步、重连、换机都能自动对齐到真实下一步或直接毕业。
- **最小完整改动（Ponytail / KISS）**：零新增服务端表、零改动锁定 1:1 母图窗口内部排版，仅在独立轻量浮层、`QuestHudContent` 路牌卡与阶段一材料窗预留快捷位补齐闭环。

---

## 四、漏洞分析与防线

| 边界场景 / 潜在漏洞 | 防线设计 |
|---|---|
| 微信/抖音好友点 `#DUEL:` / `#TJC:` / `#BR:` 分享卡冷启动进城被引导抢焦点 | `MiniGameDeepLinkCoordinator.HasPendingOrRecentIntent` 为真或存在切磋邀请弹窗时，自动抑制主城指引条与自动跳转 |
| 老玩家换新手机或清空小游戏缓存后被误判为新手重弹引导 | 权威快照未齐（`Equipment == null || Missions == null || MaterialReward == null`）前保持 `Syncing` 不渲染；只要已穿任意正式装备、`LifetimeEarned >= 40`、`WeeklyPhaseActive` 或后续任务已完成，立即判定 `IsGraduated = true` |
| 断线重连或同进程切换高低等级两个角色状态串味 | 协调器按 `(PlayerId, GateConnectionIdentity)` 隔离会话，局部已读位按 `PlayerId` 分键存取，换角立即清空在途自动接任务标记 |
| 战斗内气泡遮挡单位点击、技能面板、目标确认条或小游戏右上角胶囊 | 战斗气泡背景 `raycastTarget = false`（仅微型关闭钮可点），定位在 `(1510, 846, 510, 70)`，避开技能窗（`y<=780`）、`QuickParryBtn`（`y>=926`）、确认取消条（`y>=992`）、命令环（`x>=2055`）与右上胶囊（`y<=155`）；打开技能/道具子面板时自动避让隐藏 |
| 新增中文文案违反多语言门禁或触发合规禁用词 | 全量词条经 `tools/scripts/starter_onboarding_v1_text_xlsx_patch.py` 写入 `UiText_Game.xlsx`（中英双语齐全），C# 源码零中文字面量，通过 `PlayerTextLiteralTests` 与 `RewardedAdModelAndComplianceTests` |
| WebGL2 单线程与 IL2CPP 裁剪 | 纯主线程事件与 `Update` 轻量比对驱动，零 `Task.Run` / 线程 / 反射代码生成 |

---

## 五、步骤分析与执行步骤

1. **多语言配表补丁与同步**：编写并执行 `tools/scripts/starter_onboarding_v1_text_xlsx_patch.py` 追加新手引导与路牌直达中英文词条，运行 `tools/data_table_exporter/run.py` 导出并在客户端执行 `tools/sync_tables.ps1` 同步 `UiTextIds.cs` 与 `locale_*.pb`。
2. **纯 C# 引导模型（零 `UnityEngine`）**：在客户端实现 `Assets/Scripts/Game/Onboarding/StarterOnboardingModels.cs`，封装权威毕业判定、首环自动接取条件、8 任务路牌跳转解析与 4 步情景状态推导。
3. **UI 协调层与快捷接缝接入**：
   - 新增 `Assets/Scripts/UI/Ugui/Onboarding/StarterOnboardingUiRoot.cs` 并由 `AppBootstrap.InitializeUiRuntime` 挂载；
   - `MiniGameDeepLinkCoordinator` 暴露只读挂起状态供引导礼让；
   - `QuestHudContent` / `QuestHudRoot` 为 `Mission 18..25` 路牌任务增加一键「前往」回调；
   - `BossTrialPrepPanel` 支持指定 `BossTrialKind` 普通难度打开、`BattleScreen` 暴露只读 `StarterBattleContext`、`CoreSettlementRewardSection` 在新手待领期高亮领取按钮、`EquipmentWindow` 支持阶段一「全选打造材料」与一键定位 1 级武器打造配方。
4. **单测与多平台编译门禁**：新增 `StarterOnboardingTests.cs` 覆盖全部 4 步推导、老号防重、DeepLink 礼让、换角隔离与 8 任务路牌映射；执行 `tools/client_compile_check.ps1`（含默认 / WebGL / Android / iOS 平台宏）及 EditMode 测试验证。
