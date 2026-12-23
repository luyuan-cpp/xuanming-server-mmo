# 主角状态互斥即时同步与客户端 UnityHFSM 接入边界

> 关联契约与实现：服务端 `proto/scene/client_player_common.proto`、`cpp/libs/modules/combat_ai/state_mutex_matrix.h`、`cpp/libs/services/scene/actor/action_state/`、`cpp/libs/services/scene/combat_state/`、Java `game-scene/.../skill/`；客户端对应记录见 `mmorpg-client/Docs/ClientProtocolCompatibility.md`「主角权威状态互斥即时同步与未来 UnityHFSM 接入边界」。

## 1. 背景与现状分层

- **服务端状态权威层已落地**：C++、Go、Java 三端共用同一套 64 位 O(1) `StateMutexMatrix` + `Fsm` + 退出钩子语义（规范化 `ActorActionState` 与 `ActorActionCombatState` 表，模式统一为 `0=Block / 1=Allow / 2=Interrupt`）。
- **为什么 66 同步不够**：原有的 66（`ActorBaseAttributesS2C`，`actor_state_attribute_sync.cpp`）以每 2 帧（10Hz）节流扇出给 AOI `visibleWatchers`，既不即时也不保主角本人必达，且不包含 `ActorActionState`（`Combat / TeamFollow / Mounted`）。
- **现行分工**：
  - **旁观者（AOI）**：继续走现有 66 属性状态节流同步与 `SkillUsed`/`SkillInterrupted` 广播，不把主角高频私有状态全量推给视野周围玩家。
  - **主角本人（即时单播）**：新增 `SceneClientPlayerCommon.NotifySelfActorStateFlags`（消息号 `440`，`CLIENT_RPC_PUSH`），仅在行为位图或战斗异常位图发生真实变化时立刻单播给主角本人。

## 2. 权威协议与位图语义

消息定义在 [proto/scene/client_player_common.proto](../../proto/scene/client_player_common.proto)：

```protobuf
message SelfActorStateFlagsS2C {
  uint64 action_state_mask = 1; // 位 i = eActorState(i)
  uint64 combat_state_mask = 2; // 位 i = eActorCombatState(i)
  uint64 state_seq = 3;         // 单次进场内单调递增序号(仅位变化或重推时递增,防乱序覆盖)
}
```

- **`action_state_mask`（`eActorState`）**：`bit 0 = Combat (0)`、`bit 1 = TeamFollow (1)`、`bit 2 = Mounted (2)`。
- **`combat_state_mask`（`eActorCombatState`）**：`bit 1 = Silence (1)`；采用来源 Buff 引用计数（仅 `0 -> 1` 与 `1 -> 0` 时翻位，叠加同类 Buff 不重复推包）。
- **合并与静默规则**：
  - `TryPerformAction` 内部多条打断 + 退出钩子 + 新入态通过 `SelfSyncSuppressGuard` 合并为至多 1 次 `SelfActorStateFlagsS2C` 单播。
  - 重复加减相同未变化位图不推包；NPC、离线托管、无有效网关会话，以及跨节点/跨区交接冻结期间（`PlayerFrozenComp` / `player.frozen()`）不推包。冻结期间变了的，原地解冻后补推一次，见 §2.2。
  - **`Combat` 何时进、何时出**见下文；
  - 每次进场 / 换场景落地（`EnterScene` 之后），客户端先将本地状态位清零，服务端将上次推送基线重置为 `0`，若当前存在非零状态立刻补推 1 次（首次进场全 0 不发多余空包）。

### 2.1 `Combat` 何时进、何时出（2026-12-22 补「出」）

- **进**：实时技能通过施法门禁（`TryEnterSkillCastGate`）时。
- **出**：不在交手（`CombatEngagementComp` 已摘：最后一次交手过去 `kCombatDisengageSeconds` 即 10 秒，或死亡、对方离场），也没有施法在途。场景每个模拟步在脱战计时之后看一次（C++ `SkillSystem::LeaveFinishedCombat`，Python 版 `SceneSkillCasts.leave_finished_combat`，Java 版待做）。冻结中的玩家不动，因为那时不推送；解冻后的下一步再判。
- **起因**：以前只有进、没有出。放过一次实时技能，这次在线期间就一直是 `Combat`：跟随被互斥表拦住（7004），主角一直是战斗姿态。客户端目前没有发实时技能的入口，只有机器人会走到，所以没人报过。
- **为什么每步看当前状态，不在各个结束事件里摘**：结束的路有好几条（正常放完、被打断、没有施法相位的技能、死亡、对方离场），漏一条就又是只进不出；立即技能打断上一次施法再进战斗，还会多推一对「离开、进入」。每步看只有一处，代价是遍历一遍有行为状态的实体。
- **脱战时间**沿用交手关系的那一个数，不另设。
- **谁来查**：单测查进出条件（C++ `SkillPrecheckPolicyTest.CombatStateEndsOnlyAfterCastAndEngagementEnd`，Python `test_combat_state_ends_only_after_cast_and_engagement_end`）；机器人 `login-test` 的 `SkillCast` 施法后等「离开战斗」的推送，查世界步里真的调用了它。

### 2.2 冻结期间的变化，原地解冻后补推一次（2026-12-22）

- **规则**：交接冻结期间状态变了不推，「上次推送的基线」也不动。交接没成、原地解冻时再比一次，变了就补推一条最终状态，没变不发。换到新节点的不用管，进场会重推。
- **起因**：跟随中的玩家自己换图到别的节点，冻结后的下一步就被摘出队形，「跟随」随之清掉，但这一下不推。交接没成又没人再比，客户端就一直显示「跟随中」，主角的本地动作也被压着，直到下一次状态变化或重新进场。Python 版更重：推不出去时基线已经当成推过，回合战斗期间也不推；沉默在战斗里到期，客户端就一直当自己被控制，走不动。
- **为什么冻结期间仍然不推**：交接放行后客户端在新节点进场，序号从头数。旧节点迟到的一条带着更大的序号，客户端会把新节点随后的推送都当旧包丢掉。
- **在哪里补**：
  - C++ 原地解冻只有一个出口（`PlayerLifecycleSystem::AbortTravelHandoff`），就在那里补一次。
  - Python 版放开的地方有好几处（交接、交易封存、回合战斗），逐处补容易漏。改成推不出去就把这个人记下来，场景每步看一眼名单，放开了再推（`SceneBuffs._sync_self_state` 与 `tick`）。名单平时是空的，不遍历全部玩家。
  - Java 版待做，登记在 `docs/notes/todo_zh.md`。
- **同类推送照此办**：凡是「冻结时先不发」的，写的时候就要答得出「放开以后谁来补」；基线只在真的发出去时才动，漏补也能在下一次比较时纠正。
- **谁来查**：C++ `TravelHandoffInitiatorEcs.UnfreezeInPlacePushesStatesChangedWhileFrozen`，Python `test_self_state_changed_while_frozen_is_pushed_once_after_unfreezing`。

## 3. 客户端 `Inspiaaa/UnityHFSM` 接入状态与强制边界

### 3.1 结论：已接入纯 C# 表现层并严守边界

- 客户端已正式引入 MIT 协议的 `Inspiaaa/UnityHFSM` v2.3.0（上游提交 `f8fdc2e`），落地位置与实现详见 `mmorpg-client/Assets/Scripts/ThirdParty/UnityHFSM/`、`Assets/Scripts/Game/ProtagonistPresentationHfsm.cs` 及 `GameClient.Presentation`：
  1. **契合动作演出语义**：内置层级状态（`Free`/`Combat` 下的 `Idle` / `Move` / `ActionCast(needsExitTime=true)`，以及 `Mounted` / `TeamFollow` / `Controlled`）与 `RequestStateChange(..., forceInstantly: true)`（受控/打断强切）。
  2. **满足双端平台红线**：全量源码经审计不含 `Thread`/`Task.Run`/`Task.Delay`/`System.Reflection.Emit`/`lock`，在 Unity 主线程 `GameClient.Tick()` 驱动，兼容微信/抖音小游戏 WebGL2 单线程与 iOS/Android IL2CPP。

### 3.2 必须守住的架构红线：「表现层归客户端、状态权威归服务端」

1. **客户端 HFSM 只负责表现与本地交互预判**：动画状态过渡、武器挂点、特效节奏与技能栏/上马按钮本地置灰防误触。
2. **禁止客户端自行裁决互斥与打断结果**：施法打断关系、行为互斥、沉默禁言/禁技、冷却与伤害计算，**唯一权威在服务端**（`StateMutexMatrix` + `SkillSystem` + `ActorActionStateSystem` + `CombatStateSystem`），一切以服务端 RPC 应答与推送为准。
3. **订阅 `OnSelfActorStateChanged` 单向收敛**：客户端 HFSM 必须订阅 `GameClient.OnSelfActorStateChanged(prev, next)` 并读取 `GameClient.SelfActorState`；当 `IsSilenced` / `IsInCombat` / `IsTeamFollowing` / `IsMounted` 被服务端强制改写或打断时，表现层通过 `ForceRequestStateChange` 立即收敛到服务端当前状态，不得拿本地动画未播完拒绝服务端纠偏。
4. **单线程与生命周期清零**：仅在 Unity 主线程推进状态机，严禁后台线程或并发回调改写状态；随 `NotifyEnterScene` / 断线 `ResetSelfActorStateFlags()` 对称退订与复位。
