# 跨 zone 场景传送(玩家去别的 zone 的地图游玩)

**状态:** 阶段 1、2、3 的代码**全部已落码并进入 main**(2026-09-18),另打通了生产配置下客户端发起的跨节点换图。**全程未编译、未跑测试**(用户明确要求);导表与 proto 生成**已完成**(§11.4)。落码记录:阶段 1 见 §10,阶段 2/3 见 §11。§8 三个默认值按「不确认即按此执行」生效。收尾两轮见 §12(2026-09-20/21)与 §13(2026-09-28,同样未编译、未测试)。
**关联:** [global-data-layer-tidb-decision.md](./global-data-layer-tidb-decision.md) D1/D2(跨区 = 客户端重连,数据不搬家)、[enter-scene-zone-routing.md](./enter-scene-zone-routing.md)(Cross-Zone Flow / Offline-Return / Login-side)、[scene-owner-reentry-barrier.md](./scene-owner-reentry-barrier.md) §3.3(owner_epoch)、[scene-switch-release-design.md](./scene-switch-release-design.md)、[cross-zone-readiness-audit.md](./cross-zone-readiness-audit.md)、[team-system.md](./team-system.md) DV-6 / D.3、[turn-based-battle-server.md](./turn-based-battle-server.md) §19。

**2026-10-13 补充:** §14 记录其他玩家 / 服务器向玩家发消息、目标连续换场景时的寻址与可靠投递设计参考；该节尚未实施，不属于上文“代码全部已落码”的范围。

**2026-10-20 源码核对补充:** §15 汇总当前 C++/Go 跨 zone 的完整节点图、源端双表 SQL ACK 交接时序、目标重登入场时序、抵达后的存盘时序与水平扩展边界。该节是源码及配置说明，不是本轮构建、联机或容量验收；早期章节的 Redis 落地交接示意按 §15 的 SQL 屏障补充理解。

> 用户 2026-09-16 拍板:客户端直连 battle 与跨 zone 场景传送"两个都做",先直连。本文只管传送。
> 一句话:**玩家仍归属 home_zone,只是人换到目标 zone 的 gate/scene 上玩;数据不搬家,存盘写玩家自己的落点库(`player_route.storage_id`),与人在哪个 zone 无关;换手必须过"源已提交存盘(TiDB `player_store` 事务提交)+ epoch"两道门。**

## 1. 目标与非目标

- 目标:A 区玩家可以传送到 B 区的地图,与 B 区玩家同场景互动(观光、PVE、进副本、打战斗),之后可回家或下线后回家。
- 非目标:合服(另有 [server_merge_design.md](./server_merge_design.md));跨区组队/帮会/榜单归属变更(仍按 home_zone,见 CZ-6);TiDB Phase 2 全局库(本设计是它的前置,不等它)。

## 2. 现状(2026-09-16 摸底,引用为工作树位置)

> **历史快照(2026-09-20 标注)**:本节是动工**之前**的摸底,其中"跨区 / 跨节点一律 `ErrUnsafeCrossNodeHandoff`""存盘固定按进程 zone 选 topic"等已被 §10–§12 的落码改变(14 已是历史码,同类拒绝现在回 18;存盘按 home_zone 选 topic)。读现行行为请看 §10 之后。

- **运输层已齐**:`scene_manager` `handleCrossZoneRedirect` → `AssignGateForZone` 签 5 分钟 HMAC 票据 → Kafka `RedirectToGateEvent` → gate 推 msg 124 → Unity `GameClient.RedirectFlow`(探测 / 先连新后关旧 / 原样转票据 / 完整重跑 Login + EnterGame / 3 跳熔断)。跨区匹配 9-05 实机跑通过这条链。
- **生产 fail-closed**:`enterscenelogic.go:278 / :333`——玩家 Redis 里有 `player:{id}:location` 时跨区/跨节点一律 `ErrUnsafeCrossNodeHandoff`;`AllowUnsafeCrossNodeHandoff` 生产 false(本地 yaml true 仅供联调)。只有干净登出后的"首次落点"才会被重定向。
- **login 侧**:`HomeZone.RedirectOnEnter` 只会把人"送回 home_zone",没有"去别的 zone"的意图表达;打开它,目标 zone 的 login 会把访客再弹回家(与 RedirectFlow 的 3 跳熔断互撞)。
- **数据归属**:scene 只读本 zone `zone_redis` 的 `PlayerAllData:{id}`(`scene_handler.cpp:198`),NIL 直接当新号(`player_lifecycle.cpp:126`);存盘固定 `GetDbTaskTopic(GetZoneId())`(`player_lifecycle.cpp:1309`)→ `zone_{本zone}_db`。K8s 脚本让所有 zone 指向同一个 infra Redis,但 MySQL 一定分库。
- **交接屏障**:再入屏障(节点判死后 20s)已落码;per-player `owner_epoch` 在 proto / Go / C++ 三处均未落码(`RoutePlayerEvent` 无 `owner_epoch`,`changesceneutil.go:66` 裸 SET,C++ 无 CAS)。
- **player_migrate 搬数据链**(*2026-09-18 已下线,见 §11.3;以下是下线前的摸底记录*):代码齐全(Frozen + ACK + reaper,已订阅),`PlayerAllData` 已含 bag / mission(2026-05 审计的"7 组件"已部分过时;mail 按决策走独立 Go 服务),但**全仓无任何写 `to_zone_id` / `is_cross_zone` 的触发点**,且目的端按空 enterInfo 建实体、不改 location、存盘打到目的 zone 库——与 D2 冲突,不作为路径。
- **组队/战斗**:`HandleCrossZoneTransfer` 拒绝 `InBattleComp` 在途;team DV-6 场景跟随只同 zone,`Team.AllowCrossZone` 默认 false。

## 3. 决策

| # | 决策 | 理由 / 代价 |
|---|---|---|
| CZ-1 | **路径 = 重定向 + 目标 zone 直接加载**,不走 player_migrate 搬数据。player_migrate 只保留 Frozen / 标记语义(D2 原话),数据搬运分支下线 | 与 D2、红线 2(玩家数据不作为常规机制跨服拷贝)一致;搬数据路径要重做到达侧、目标节点选择、location 更新,且绕不开存盘路由问题 |
| CZ-2 | **访客期间数据不搬家**:玩家存档只在 TiDB `player_store`,住在玩家自己的落点库里(`player_route.storage_id`,建号时写定,之后只认目录)。目标 zone 的 scene 连本 zone 的 go/db;go/db 认领(`LoadAndClaim`)时经 data_service `GetPlayerRoute` 读落点,把 `storage_id` 回给 scene,之后每笔 `Save` 都带着它写同一个库,不按进程 zone、也不按 home_zone 选库,没有落点就拒绝认领(`go/db/internal/playerstore/placement.go`)。跨 zone 交接要共同读写的协调键(`player:{id}:owner_epoch` / `location` / `handoff` / `handoff_fence`)放在玩家域 Redis,全服一个逻辑键空间(scene 侧配置 `player_redis`,缺省沿用核心共享实例;K8s 开 `-PlayerRedisMasters` 时是按 `{player_id}` 分片的 Cluster),这一条写进部署契约 | 回家不回档:人在哪个 zone 玩,存档都只有一份,在同一个落点库。代价:玩家域协调键不能按 zone 拆成互不相通的实例,否则目标 zone 的 scene_manager 读不到源 zone 写下的位置与标记。*2026-09-28 补:CZ-2 只管了写路径;读路径(login 预加载)原来按 login 所在 zone 读库,访客冷缓存会读到空档。现改由 go/db 按有效落点选库(落点记录 ?? home_zone ?? 本进程 zone),不再按 login 所在 zone,见 [player-storage-placement.md](./player-storage-placement.md) §2.3 / §6.2(未编译)* |
| CZ-3 | **scene 从路由事件拿 home_zone**:`scene_manager.EnterScene` 从 data_service `GetPlayerHomeZone` 取(它已是唯一真源,login 也这么取),写进 `RoutePlayerEvent.home_zone_id` 随 Kafka 下发;C++ 建实体时挂上 `PlayerHomeZoneComp`,由 EnterScene 按本次路由上下文赋值;它只用于跨 zone 判定与日志,**存盘不看它**(落点由认领返回,见 CZ-2);`home_zone_id == 0` 视为"未知"。scene_manager 查不到归属时,跨 zone 传送的两条腿一律拒绝(回 20,§12.1 表 B 行) | 不让 C++ 节点自己去 data_service 查:多一个同步依赖、且两次改派挨近时会读到后一次的值(与 owner_epoch 同理) |
| CZ-4 | **两道换手门**(放行只在 `scene_manager.EnterScene` 这唯一闸口判定,存档写权在 TiDB 判定):① **owner_epoch 代次**(按 [scene-owner-reentry-barrier.md](./scene-owner-reentry-barrier.md) §3.3 Go 铸造、C++ 携带):scene_manager 换持有者时铸造 `max(观察值+1, 墙钟毫秒)`,与 location 的 CAS 写在同一段 Lua,WAITAOF 确认落盘后才随 `RoutePlayerEvent.owner_epoch` 下发(`go/scene_manager/internal/logic/owner_epoch.go`);C++ `PlayerOwnerEpochComp` 缓存它。目标 scene `LoadAndClaim` 在一个 TiDB 事务里锁写权行,把 `owner_epoch` 抬到这个值、`holder_instance` 写成本实例、`claim_seq` 加 1、`released` 清 0;之后每笔 `Save` 带着它,go/db 在提交事务里按写权行判定,旧持有者再写回 `STALE_OWNER` / `NOT_HOLDER`(判定表见 [存盘规格](./player-save-direct-commit.md) §4)。② **已落盘标记**:源 scene 的冻结快照存盘回 COMMITTED / EQUAL(这一笔的 TiDB 事务已提交)之后,一段 Lua(`handoff_sql_barrier.h` 的 `kPublishMarkDirectLua`)在 owner_epoch 仍是 E 时把交接资格 hash `player:{id}:handoff_fence` 的 `handoff_fence` 字段从 H 推到 F,同时写已落盘标记 `player:{id}:handoff = "{E}:{saved_at_ms}"`(EX 300s)。`EnterScene` 对"已有 location 的跨节点/跨 zone"只读这个标记(`checkHandoffCommitted`,不看资格):标记的 epoch 等于本次观察到的 owner_epoch 即放行并铸造新代次,否则回 18 `ErrHandoffPending`(与 `ErrSceneReentryBarrier` 同款可重试拒绝,客户端已有退避);`AllowUnsafeCrossNodeHandoff` 保留为 dev 旁路(放行但不铸造),生产不开。旧 Redis 存盘路径(2026-10-30 删除)上的比对脚本沿革:*(2026-10-16 更正:此处原写的是普通存盘脚本的常量(旧名带 AndMark 后缀,意为"写入并标脏"),但比对实际在带 guard 的守卫脚本 `kSaveIfGuardLuaScript` 里;普通存盘脚本不做任何比对,同日删去标脏的 SADD 并改名为 `kSaveLuaScript`,只写数据键)* | 屏障靠时间、epoch 不靠时间,两层缺一不可(§3.3 半接线警告)。标记、资格与 owner_epoch 同属玩家域 Redis,键带 `{player_id}` hash tag,同一玩家同 slot,多键 Lua 在 Cluster 上也合法;存档写权只看 TiDB 写权行,不看 Redis 里的任何键。**落码时的修正见 §10.2 R1/R4/R5/R6** |
| CZ-4 现行 | **(2026-11-12 改正文)现行机制**:玩家存档 2026-10-31 起只存 TiDB `player_store`,不再有 Redis `PlayerAllData` 存档与 Redis Lua 存盘。交接顺序:源 scene 冻结玩家并存盘,`go/db` 回 COMMITTED / EQUAL(TiDB 事务已提交)之后才写交接标记:交接资格在 hash `player:{id}:handoff_fence` 的 `handoff_fence` 字段上推进(H→F,`handoff_sql_barrier.h` 的 Lua;键名见 `go/shared/handofffence`)。另有已落盘标记 `player:{id}:handoff`(字符串,`player_ownership_comp.h`),两个键只差后缀,不要混;`scene_manager.EnterScene` 凭标记放行并铸造候选 owner_epoch;目标 scene `LoadAndClaim` 认领时把 TiDB 写权行(`owner_epoch`、`holder_instance`、`claim_seq`、`released`)抬到新代次,**写权由这张写权行判定**,源端此后再写会被 `STALE_OWNER` / `NOT_HOLDER` 拒绝。CZ-2~CZ-5、§4~§9 已于同日按现行机制改写正文;§10 之后的落码记录仍是当时的表述(「Redis 落地回调」「`kSaveIfGuardLuaScript` 原子比对」「Redis CAS」等),机制以 [player-save-direct-commit.md](./player-save-direct-commit.md) 与本表为准。 | 同上 |
| CZ-5 | **源端释放链**:传送请求在源 scene 内走"`StartTravelHandoff` 冻结输入(`PlayerFrozenComp` + `PlayerTravelHandoffComp`)→ 冻结快照存盘(go/db `Save`,不带 release)→ 回 COMMITTED / EQUAL 后经 `HandlePlayerAsyncSaved` 进 `BeginTravelHandoff`,发布 CZ-4 ② 的标记(快照与上次确认提交相同、且没有在途存盘时直接发布)→ 调 `SceneManager.EnterScene(ZoneId=目标, SceneId=0, PlayerId)` → 收到带 Redirect 的放行应答后 `DestroyDeposedPlayer(travel_redirect)` 不存盘销毁实体";标记发出之后本节点不再给这名玩家存盘。`EnterScene` 放行后把 location **更新**为目标 zone 的等待落点(而非删除);失败(目标 zone 无可用 gate / 世界频道)时源 scene 先经 `ResolveTravelOutcome` 原子撤销本次资格、删掉本次标记、核实归属没动,再解冻并回 tip(§4 失败分支) | 复用紧急疏散已有的"先存盘后改派"顺序(`DispatchEmergencyRelocate`);location 更新而非删除,让崩溃遗留可被 Offline-Return 规则识别 |
| CZ-6 | **访客业务范围**:目标 zone 里允许观光、PVE、副本、战斗(battle 本就是全局池)、聊天(世界频道按物理 zone);**组队按 team D.3(默认只许同区)、帮会 / 榜单 / 聚宝斋按 home_zone**,访客在目标 zone 看到的是自己 home_zone 的帮会与榜单;战斗在途(`InBattleComp`)、组队在途、备战中拒绝传送 | 与已拍板的 team DV-6 / D.3、TiDB D1(业务表以 home_zone 区分)一致;避免"人在 B 数据在 A"的业务分叉 |
| CZ-7 | **意图入口 = 客户端 RPC `SceneSceneClientPlayer.TravelToZone{target_zone_id, scene_config_id}`**(走 scene,不走 login;*落码时更正:不能加在 `ScenePlayer`——那是 gate→scene 的内部服务,没有 `OptionIsClientProtocolService`,客户端包会在 gate 被当成非法包*):scene 校验 CZ-6 规则与目标 zone 存在性(`zone_config` 经 scene_manager)→ 触发 CZ-5。传送点 / 地图选择 UI 由客户端决定何时调用;GM 命令同一入口 | 传送是场景内行为,状态(冻结、存盘)只有 scene 知道;login 的 `RedirectOnEnter` 只负责"登录时送回 home",两者互不干扰 |
| CZ-8 | **目标 zone 识别访客**:重定向票据 `GateTokenPayload` 增加 `player_id` 与 `target_zone_id`(绑定持票者,顺手堵掉"持票者可冒用"的既有缺口);目标 zone 的 login `EnterGame` 看到票据 `target_zone_id == 本 zone` 时**不按 home_zone 弹回**,直接 `EnterScene(ZoneId=本 zone)`;票据 TTL 内未落地则视为传送失败,下次登录按 Offline-Return 规则回家 | 消除重定向乒乓;访客身份有据可查 |
| CZ-9 | **回家 = 同一条链反向**(`TravelToZone{target=home_zone}`);离线 / 崩溃后按 enter-scene-zone-routing.md Offline-Return:干净登出回家,崩溃遗留的异 zone location 由 CZ-4 的 handoff 标记决定能否直接接管(标记齐则放行、否则运维清理 —— *2026-09-19 起"否则运维清理"已被 §11.5 的属主已死自动接管取代;仍需人工介入的边界见 §12.3 GO-3 / GO-5,手工删 location 的安全前提见 enter-scene-zone-routing.md*) | 不新增第二套回家机制 |
| CZ-10 | **不搬 mail**:mail 走独立 Go 服务(cross-zone-readiness-audit §3.3 决策 6);该服务存在前,访客在目标 zone 收不到邮件提醒,写进已知限制 | 不把 MailAllData 临时塞进 PlayerAllData 再拆 |
> **(2026-10-19 指向注,CZ-2 原文保留)** 负责人 2026-10-17 拍板核心走「单元化 + 单元内 Redis Cluster 按 `{player_id}` 分片」,CZ-2 的「生产 Redis 物理共享」改写为「逻辑单一、物理按 `{player_id}` 分片」:同一玩家的契约键只有一个权威存储(所在单元核心 Cluster 里该玩家的 slot),一名玩家同一时刻只属于一个单元。**跨单元是否按「转区」处理(停写、排空、迁移,改变跨单元旅行的体验),以及「逻辑单一」的作用域是全服还是单元,都未拍板**,待 §25.2 第 20 条(G4a §20.1 第 1、3 条;本句 10-22 订正)。改写内容与待拍板项见 [shared-redis-split-by-purpose.md](shared-redis-split-by-purpose.md) §20.1、§25.2 第 20 条(纯设计,第 4 批未落码)。**第 4 批落码之前,CZ-2 照旧有效**;正文里「不支持 Redis Cluster」「物理共享单库」等说法同此。

## 4. 数据流

> 下图按现行机制画(2026-11-12 改写)。完整节点图见 [§15](#15-跨-zone-完整节点与数据流程2026-10-20源码核对)(2026-10-20 源码核对,当时的「两表 SQL ACK」屏障已换成存盘事务的结果,见[存盘规格 §6](./player-save-direct-commit.md#6-等待点替换)):源端必须等冻结快照这一笔存盘回 COMMITTED / EQUAL,才能写交接标记并请求改派。E′、E″ 是 scene_manager 铸出的新代次,取 `max(观察值+1, 墙钟毫秒)`,只保证比前一代大,不保证恰好 +1。

```
客户端(A区 gate) ──TravelToZone{B, scene_cfg}──▶ scene(A)
  scene(A): 校验 CZ-6 → PlayerFrozenComp + PlayerTravelHandoffComp 冻结输入
            → 存盘(go/db Save:一个 TiDB 事务提交 player_store 里这一笔所有有变化的行,不带 release)
  ──COMMITTED / EQUAL──▶ 一段 Lua(kPublishMarkDirectLua):owner_epoch 仍是 E 时,
            player:{id}:handoff_fence 的资格 H→F,同时 SET player:{id}:handoff "E:t" EX 300
  ──gRPC──▶ scene_manager.EnterScene{ZoneId=B, SceneId=0, PlayerId}
     scene_manager: location 存在 → 读 player:{id}:handoff → 标记的 epoch == 观察值 E
                    → 选 B 区 gate → 签票据{player_id, target_zone_id=B, expire}
                    → 一段 Lua 铸造 E′ 并 CAS 写等待落点 location{zone=B, node 为空, epoch=E′},WAITAOF 确认落盘
                    → Kafka RedirectToGateEvent → gate(A) → 客户端 msg 124
  scene(A): 收到带 Redirect 的应答 → DestroyDeposedPlayer(travel_redirect),不存盘销毁实体
客户端: RedirectFlow → 连 gate(B) → Login → EnterGame(票据.target_zone_id=B → 不弹回)
  scene_manager.EnterScene(B): location 是等待落点、zone==B(没有持有者,不过换手门)→ 选 scene 节点
                    → 铸造 E″ 并 CAS 写 location → RoutePlayerEvent{home_zone_id=A, owner_epoch=E″}
  scene(B): LoadAndClaim(E″):一个 TiDB 事务锁写权行,owner_epoch 抬到 E″、holder_instance=本实例、claim_seq+1,
            读出全部行(A 刚提交的版本)→ 建实体 → 之后每笔 Save 带 storage_id 写同一个落点库;
            A 端若再写,被 STALE_OWNER / NOT_HOLDER 拒绝
```

失败分支:目标 zone 无可用 gate / 频道 → `EnterScene` 回可重试错误。此时标记已经发出,scene(A) 不直接解冻:`ResolveTravelOutcome` 先用一段原子取证脚本(`kJudgeOutcomeLua`)撤销本次资格、删掉本次交接这一族标记,再读 owner_epoch 与 location。epoch 没动(判定表 B4)才解冻、回 tip,location 不变;scene_manager 已铸造又回滚到本节点、回执是本次标记原文的(B5),采纳回滚后的 epoch、解冻并强制存一笔;其余形态(B5′ / B6 / B7–B9)按 §13.7 的判定表处置。看门狗与 70s 冻结上限兜住应答丢失(§13.2)。票据过期仍未落地 → 这次传送作废,等待落点不再参与去向决策,下次登录按 gate zone 落点(GO-5,§12.7)。

## 5. 改动清单(按阶段;每阶段独立可回退)

**阶段 0 前置(不落码)**:并行会话 trade 的导表 / 生成 / 提交完成、regen 解冻;确认玩家存档(TiDB `player_store`)只按落点库存、`player:{id}:*` 协调键在 K8s 与本地都落同一个玩家域 Redis 逻辑键空间(CZ-2 契约);与 team-system 批 3(改 `player_battle.cpp`)协调顺序。

**阶段 1 归属与屏障(纯服务端,不改客户端)**
- proto:`contracts/kafka/gate_event.proto` `RoutePlayerEvent` 加 `home_zone_id`、`owner_epoch`;`GateTokenPayload` 加 `player_id`、`target_zone_id`(字段号只追加)。存盘的代次在 `player_store` 域的 `SavePlayerRequest.owner_epoch` / `LoadAndClaimRequest.owner_epoch` 里(原先加在 `db_task` 消息上的 `owner_epoch` 已随旧存盘链删除)。
- Go `scene_manager`:`EnterScene` 换持有者时铸造 epoch(`max(观察值+1, 墙钟毫秒)`,与 location 的 CAS 写在同一段 Lua,EVAL 后等 WAITAOF 确认落盘,`owner_epoch.go`)+ 读 data_service home_zone + 写入路由事件;跨节点 / 跨 zone 先过 CZ-4 ② 的标记门(`checkHandoffCommitted` 只读 `player:{id}:handoff`,不符回 18);`AllowUnsafeCrossNodeHandoff` 只作 dev 旁路(放行但不铸造)。
- Go `db`:`player_store` gRPC 的 `LoadAndClaim` / `Save` 各是一个 TiDB 事务,先 `FOR UPDATE` 锁写权行,按写权判定表([存盘规格](./player-save-direct-commit.md) §4)判 `STALE_OWNER` / `NOT_HOLDER` / `UNCLAIMED` / `EQUAL` / `OLDER_SEQ`,通过才写;认领把写权行抬到路由带来的代次(`go/db/internal/playerstore`)。
- C++ scene:`PlayerHomeZoneComp` / `PlayerOwnerEpochComp`;存盘直接提交到 TiDB,写权由 `player_store` 写权行(owner_epoch / holder_instance / claim_seq / released)判定,不再有 Redis Lua epoch CAS;存盘写认领时返回的落点库,不看 `PlayerHomeZoneComp`;存盘提交(COMMITTED / EQUAL)后用一段 Lua 推进 `handoff_fence` 资格(H→F)并写已落盘标记 `player:{id}:handoff`(仅在"传送中"状态下写,常规存盘不写)。
- 验证:双 zone 联调脚本 + 断言(玩家的 `player_store` 行只在 `player_route.storage_id` 指向的那个存档库里;传送之后写权行的 `owner_epoch` 等于目标路由带来的值、`holder_instance` 是 B 区 scene 的实例号)。

**阶段 2 意图入口与访客识别(服务端 + 客户端一行)**
- proto:`SceneSceneClientPlayer.TravelToZone` 客户端 RPC(`proto/scene/player_scene.proto`,必须追加在 service 末尾)+ tip 码(`Tip.xlsx` 新段或 scene 段:目标区不存在 / 战斗中不可传送 / 组队中不可传送 / 目标区繁忙);
- C++ scene:`TravelToZone` handler 走 CZ-5;`HandleCrossZoneTransfer` 的在途校验复用(*落码时更正:`HandleCrossZoneTransfer` 已随阶段 3 删除,CZ-6 校验落在 `PlayerLifecycleSystem::RequestZoneTravel`*);
- Go login:`EnterGame` 识别票据 `target_zone_id`(CZ-8);gate 令牌验签补 `player_id` 绑定(gate + scene_manager 签发侧);
- 客户端:`GameClient` 增加 `TravelToZone` 调用点与"传送中"状态文案;RedirectFlow 不改。

**阶段 3 收尾**:player_migrate 数据搬运分支下线(保留 Frozen 组件与标记语义);cross-zone-readiness-audit.md 顶部标注被本文取代的段落;enter-scene-zone-routing.md Cross-Zone Flow 改写为 CZ-4 口径;robot 增加 `travel-smoke`。

## 6. 不变量(并入 AGENTS §7 语义)

1. 任一时刻只有一个 scene 进程持有玩家状态;归属变更只经 `scene_manager.EnterScene`,顺序必须是"源存盘提交 → 写标记 → 放行 → 目标 LoadAndClaim 抬代次",违反即串档;
2. 玩家数据的落库目的地由目录里的落点(`player_route.storage_id`)决定,与进程所在 zone、home_zone 都无关;没有落点时 go/db 拒绝认领,不回落任何库;
3. 老 epoch 的存盘写入一律被 TiDB 写权行拒绝(STALE_OWNER / NOT_HOLDER / UNCLAIMED)并计数 `stale_owner_write_rejected`,压测期恒 0;*(2026-10-08 批注:GO-2(§13.7)起"压测期恒 0"要读成"没有发生过路由失败回滚时恒 0"。不凭标记的铸造(例如首次落点)在路由失败时也会再 INCR 一格,"退出重存超限而被保留"的实体与活僵尸的下一次存盘会因此被 CAS 拒,或在再入时因"跳 ≥2"被丢弃;`stale_owner_write_rejected` 与 `exit_deposed_on_reentry` 不再保证恒为 0,非 0 时先对照 scene_manager 的 `[RouteRollback]` 日志。见 §13.7「设计残余」里"新增的损失面"一条。)*
4. 重定向票据绑定 `player_id`,目标 gate / login 只接受持票者本人。

## 7. 明确不做 / 已知限制

- 不做跨区实时同步、不做数据回迁协议(存档只有落点库里的一份,不需要回迁);不支持把玩家域 Redis(scene 的 `player_redis`,缺省沿用核心共享实例)按 zone 拆成互不相通的实例(CZ-2);
- mail 提醒在目标 zone 不可用(CZ-10),mail 服务落地后消除;
- 访客的组队沿用 team D.3 默认只许同区;帮会 / 榜单按 home_zone;
- 存盘不经 Kafka topic:DBTask 消费链随 2026-10-30 的存盘直接提交删除,scene 直接调本 zone 的 go/db,按落点写 TiDB `player_store`;存档库的划分(每地域 K 个存档库,和区无关)见[总体方案 §7.2](./player-data-tidb-scaling-plan.md),本设计不依赖它怎么分。
- **传送窗口内,全局服务推给该玩家的 S2C 会丢,且不补发**(2026-09-19 与 friend 移植会话对齐)。
  窗口是「源 scene 销毁实体 → 目标 zone 落点完成」之间,最坏约 60s(存盘与等应答两道看门狗各 30s,串行;
  常量现为 `travel_freeze_cap::kSaveBudget` / `travel_freeze_cap::kReplyBudget`,原 `kTravelReplyBudgetSec` 已删。
  另有 70s 冻结硬上限 `kFreezeCap` 兜住 zone Redis 不可用时的尾巴,见 §13.2)。成因不是本设计的疏漏,而是两个既有契约叠在一起:
  目标 zone 的 login 做严格重登时会重写共享库里的 `player:session:{id}`;而全局服务(friend 等)
  的推送走 `kafkautil.PushToPlayer` → `gate-cmd_g<N>`,读的就是这个键,**at-most-once**,
  投递到旧 gate 后被 `target_instance_id` 过滤掉就没了,没有重投也没有补推。
  兜底**不能**写成「收到推送就去拉」—— 在这个窗口里推送根本到不了。正确口径是
  **客户端在每次落地(登录后、跨 zone 传送落地后、打开对应面板时)各主动拉一次权威状态**,
  例如 friend 的 `GetPendingRequests` / `GetFriendList`。
  现状:目前只有 robot 的 friend-smoke 实现了「拉取验证」,Unity 客户端侧的 handler 尚未编写。
  参见 `docs/design/friend-port-20260918.md` 的推送决策与「已知缺口」、`go/friend/internal/logic/push.go`。

## 8. 需要用户确认的默认值(不确认即按此执行)

1. CZ-2:玩家存档只在 TiDB 的落点库;玩家域协调键(`player:{id}:*`)全服一个逻辑键空间(K8s 缺省落核心共享 Redis,`-PlayerRedisMasters ≥ 3` 时落按 `{player_id}` 分片的 `redis-player` Cluster),不支持按 zone 拆成互不相通的实例——可以接受吗?
2. CZ-6:访客在目标 zone 允许"观光 / PVE / 副本 / 战斗 / 聊天",组队仍默认只许同区,帮会 / 榜单 / 聚宝斋按 home_zone——可以接受吗?
3. CZ-7:传送入口是客户端在场景内发起(传送点 / 地图 UI),不是登录时选区——可以接受吗?

## 9. Gemini 验证清单(阶段 1)

Claude 未运行任何构建 / 测试 / regen(AGENTS §10.1)。按顺序执行,任一步失败保留完整输出、不要跳过:

1. **regen**:在仓库根目录执行 `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run -ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`(生成器源码变化或尚无工具时先 `proto-gen-build`,AGENTS §4)。阶段 1 涉及的字段:`RoutePlayerEvent.home_zone_id/owner_epoch`、`PlayerEnterGameNodeRequest.home_zone_id/owner_epoch`、`GateTokenPayload.player_id/target_zone_id`、`PlayerLocation.owner_epoch`、`EnterSceneResponse.player_id`;存盘与认领带的代次是 `player_store` 域的 `SavePlayerRequest.owner_epoch` / `LoadAndClaimRequest.owner_epoch`。
2. **Go**(各自目录,`gofmt -l .` 应为空):
   - `go/shared`:`go vet ./ownerepoch/... ./handofffence/... && go test ./ownerepoch/... ./handofffence/...`
   - `go/scene_manager`:`go build ./... && go vet ./... && go test ./...`。重点文件 `internal/logic/owner_epoch_test.go`、`owner_epoch_mint_test.go`(铸造与 WAITAOF)、`owner_epoch_crosslang_test.go`(与 C++ 的键名、回执前缀逐字核对)、`logic_test.go`。
   - `go/db`:`go build ./... && go vet ./... && go test ./internal/playerstore/...`(`TestDecideSave` / `TestDecideClaim` 逐格覆盖写权判定表);真库集成 `go test -tags integration ./internal/playerstore/...`,需要 `GODB_MYSQL_ITEST_DSN`,设 `GODB_IT_REQUIRE=1` 时缺依赖直接失败、不跳过。
3. **C++**(MSBuild 串行 `/m:1`):`engine` → `scene` 库 → `gate` / `scene` 节点 → `cpp/tests/bag_test`(`PlayerStoreClientTest.*`、`PlayerStoreProjectionTest.*`:单在途、只发脏行、结果未知同号重试、写权拒绝的处置)与 `cpp/tests/cross_zone_test`。测试工程链接预编好的库,改过库要先编库再跑测试。
4. **本地冒烟(单 zone,回归)**:`start_game.ps1` → `robot login-test` 全部通过。`[OwnerEpoch]` 汇总行只在计数非 0 时打(两项:`stale_owner_write_rejected`、`stale_owner_rejected_exiting`),正常不应出现。重点看**同节点换图 + 周期存盘**:`stale_owner_write_rejected` 必须恒 0(§10 R1 的回归点),go/db 的 `db_player_store_requests_total{op="save"}` 里 `SAVE_PLAYER_STALE_OWNER` / `SAVE_PLAYER_NOT_HOLDER` / `SAVE_PLAYER_UNCLAIMED` 不增长。
5. **双 zone 联调**(`dev-start-zones 1,2`,`AllowUnsafeCrossNodeHandoff=false`):①跨节点换图**能成功**(§11.2:18 → 源 scene 冻结、存盘提交、发布交接标记 → 重发 → 放行;日志序列见 §11.2),`stale_owner_write_rejected` 恒 0;②`BeginSceneDrain` / 整节点疏散的玩家能被改派(疏散链在最终存盘提交之后写 handoff 标记);③go/db 的写权拒绝不增长、`scene_manager_home_zone_lookup_total{outcome="mapped"}` 在涨;换过节点的玩家,`player_store` 写权行(kind=0)的 `owner_epoch` 等于最后一次路由带来的值,行只在 `player_route.storage_id` 指向的存档库里(本机两个 zone 的新号都落 `player_store_1000000_db`)。跨 zone 传送往返的验证见 §11.4、§12.4。
6. **K8s**:`k8s_deploy.ps1` 的 scene-manager ConfigMap 已补 `DataServiceRpc`;重新生成后确认 Pod 不因缺它而对所有 EnterScene 回 20。

## 10. 阶段 1 落码记录(2026-09-18)

实现由工作流 `wf_414e8336-2fd` 并行落码(5 包)+ 5 视角复审得到 45 条候选问题;核实阶段的子 agent 因额度全部失败,**核实与回修由主会话人工完成**,结论如下。

### 10.1 落了什么

| 包 | 内容 |
|---|---|
| proto | 上述 6 处字段(只追加字段号) |
| `go/shared/ownerepoch` | 两把键的格式契约与解析(`player:{id}:owner_epoch`、`player:{id}:handoff` = `"{epoch}:{saved_at_ms}"` EX 300) |
| `go/scene_manager` | `EnterScene` 单次观察 epoch → 换手门(标记比对)→ Lua 原子「CAS + 铸造 + 写 location」;路由失败按精确值回滚 location 与 epoch *(2026-10-01 批注:GO-2(§13.7)起改为:location 仍以"当前值还是本次写入的精确字节"为前提退回,铸造过的 epoch 不再退回旧值,而是再 INCR 一格;已落码,未编译)*;`data_service.GetPlayerHomeZone` 客户端;票据带 `player_id/target_zone_id`;应答回显 `player_id` |
| `go/db` | 落库前 epoch 守卫 + 合并器把 epoch 变化当段边界 |
| C++ gate | `SessionInfo` 存 `homeZoneId/ownerEpoch`,两个转发点透传到 `PlayerEnterGameNodeRequest` |
| C++ redis client | `MessageAsyncClient::Save(..., guardKey, guardExpected)` + 变体 Lua + rejected 回调 |
| C++ scene | `PlayerHomeZoneComp / PlayerOwnerEpochComp / PlayerTravelHandoffComp`;存盘按 home_zone 选 topic、带 epoch 守卫;被废黜销毁;传送源端释放链(阶段 2 的入口挂上 comp 即生效);疏散 / 排空写 handoff 标记 |

### 10.2 复审后的关键修正(与最初落码 / 本文早期表述不同之处)

| # | 修正 | 原因 |
|---|---|---|
| R1 | **持有者没换就不铸造 epoch**:同节点换图、同落点重连只做「epoch 不变才写 location」的 CAS | 持有节点要等 Kafka→gate→scene 才知道新值,窗口内它的周期 / 退出存盘被 C++ CAS 拒,合法持有者被不存盘销毁(踢人 + 回档)。5 个复审视角各自独立命中 |
| R2 | C++ rejected 回调带**被拒的期望值**;实体当前 epoch 与它不同 → 只是旧代际的在途写,重新存盘而不是自毁;排队中带更新 guard 的值照常发出 | R1 的 C++ 兜底;也覆盖路由事件与在途存盘交错的情形 |
| R3 | **db 守卫比的是「该 key 已成功落库的最大 epoch」**(`consumer:applied_epoch:{topic}:{key}:{msgType}`,只升不降),不是 Redis 里的当前值 | 源节点交接前发出、交接后才被消费的最后一笔是合法写;拿当前值比会每次都把"传送前最终态"当僵尸写丢掉,`stale` 计数失去判别力 |
| R4 | 换手门预检与落点 CAS **锚在同一次观察**上(`observedEpoch` 原样进 Lua),且凭标记放行时标记要在**铸造的同一段 Lua 里**原样还在 | 落点时重新 GET 会让两个并发 EnterScene 各自 CAS 成功(双主);标记只在预检里读,源端"超时解冻"与迟到放行之间有窗口 |
| R5 | 源端在 EnterScene 发出之后的"未成"(超时 / 失败应答)一律走 `ResolveTravelOutcome`:先 `DEL handoff` 再 `GET owner_epoch`,相等才解冻,不等即已被放行 → 销毁 | 失败应答与超时都不能证明没被放行;配合 R4 后这个判定没有竞态。*2026-10-01 批注:GO-2(§13.7)起改为:取证是一段带 `#!lua` 的原子脚本,只删本次交接这一族标记、再 MGET owner_epoch 与 location;"相等才解冻"不变,"不等"里多出一支正向证据 —— location 带着与本次标记原文逐字节相同的回滚回执且交叉校验成立时,采纳新 epoch 并解冻,其余才销毁(已落码,未编译)* |
| R6 | dev 旁路(`AllowUnsafeCrossNodeHandoff=true`)下无标记放行**不铸造** | 旁路是「先异步通知旧节点释放、随即改派」,铸了旧节点的释放存盘必被拒,每次跨节点换图确定性回档 |
| R7 | 跨 zone 重定向分两种:目标 zone 就是玩家所在 zone(或无位置记录)→ **只送连接**,不过门、不写 location、不铸造;真正离开所在 zone 才过门并写「等待落点」 | 访客掉线后从别区 gate 登录时,持有节点没在交接、永远写不出标记,会被永久挡在门外。**2026-09-20 复核:这条只在请求 `ZoneId == 0` 时生效,而 login 恒发 `ZoneId = 本 zone`,生产上从 login 走不到,该场景实际仍回 18,见 §12.3 GO-5**。*2026-09-21:GO-5 已落码、待验证 —— login 在 ShortReconnect / ReplaceLogin 时发 `ZoneId = 0`,R7a「只送连接」从 login 可达(仅对落在具体节点上的 location),见 §12.7* |
| R8 | 「等待落点」只在票据有效期(300s)内牵引去向,过期按 gate zone 常规落点 | CZ-8 / CZ-9:票据过期 = 传送失败,回家。**已被 §12.7 取代(2026-09-21,已落码待验证)**:`ZoneId == 0` 时等待落点一律不牵引、按 gate zone 落点,过期与否对去向不再有区别;`awaitingExpired` 只剩一个用途 —— 决定第 3 步是否采用等待落点里记的目标地图(`enterscenelogic.go:420`) |
| R9 | guard 键**缺失**时 C++ 存盘放行并补种期望值 | Redis 被清 / 重启后,fail-closed 会把全服在线玩家逐个判成被废黜、丢掉内存里唯一完好的状态 |
| R10 | `DataServiceRpc` 未配置默认 **fail-closed**;单 zone 联调显式 `AllowGateZoneAsHomeZone: true`;K8s 模板已补 | 多 zone 下按 gate zone 当归属 = 访客落错库且零报错(不变量 2) |
| R11 | 应答对回玩家用 `EnterSceneResponse.player_id` 回显,不用 gRPC metadata | 少一层管线;去重缓存重放也不丢。*2026-09-28:按请求对应答改用 `EnterSceneResponse.correlation_id`(= 请求字段 10 的原样回显),player_id 只用来找实体;旧版 scene_manager 不回显时退回按 player_id,见 §13.1(未编译)* |

### 10.3 本阶段明确没做(已知限制)

- ~~生产下客户端发起的跨节点换图仍被拒~~ **已在 §11.2 打通**(把 18 当成「请先存盘并出示标记」,只改 C++)。疏散 / 排空本来就先存盘,阶段 1 已接上。
- ~~单节点硬崩遗留的 location 被 18 永久挡住、需运维清理~~ **已在 §11.5 解决**(属主节点已确认死亡 + 再入屏障已过 → 按无持有者落点)。*2026-09-20 复核:死节点的 node_id 被新进程复用并重新注册后这条接管不再触发,见 §12.3 GO-3。**2026-10-23:复用原号的情形已由 GO-3 接管(按持有进程在交接资格里自己盖的实例号判定,未编译),见 §13.10。*
- `EnterScene` 每次多一跳 `data_service` 同步 RPC(含同落点重连),`data_service` 不可用即拒绝进场景。压测时看 `EnterScene` 分阶段时延;若成瓶颈再议缓存(归属只在合服时变)。
- 两段多键 Lua 依赖三把 `player:{id}:*` 键在同一 Redis 实例。键名无 hash-tag,**不支持 Redis Cluster**(与 CZ-2 的"物理共享单库"契约一致)。db / scene_manager / C++ scene 必须指向同一个 Redis。
- C++ 三个归属计数只进 30s 一行的 `[OwnerEpoch]` WARN,没进 Prometheus,`stress_summarize.ps1` 也不解析;C++ scene 侧新逻辑无单测(redis client 有)。*2026-10-24:已接 Prometheus(`scene_owner_epoch_events_total{event}` 等,未编译),见 §13.10 第 7 条;`stress_summarize.ps1` 仍不解析。*
- 路由发送失败会把 epoch 退回旧值(非单调)。残余窗口:kafka-go 报错但 broker 实际已投递 → 目标节点拿着被收回的值载入,其存盘被拒后自毁,location 已指回源节点,玩家重连恢复,不会双主。*2026-09-20 复核:这段只分析了 Redis CAS,漏了 DBTask —— 被收回的 N+1 会反过来毒化 db 的 applied_epoch 守卫,见 §12.3 GO-2。* *2026-09-28:根治(回滚改为再 INCR、回滚回执、源端原子取证)设计已定稿、落码中,见 §13.7。* *2026-10-01:根治已落码(未编译、未测试)。本条开头那句说的是 GO-2 之前的行为;GO-2(§13.7)起回滚不再把 epoch 退回旧值,被回滚的值作废、不会再被铸出。*
- 阶段 2 契约缺口(不在本阶段):login `EnterGame` 识别票据 `target_zone_id`、gate 验签绑定 `player_id`、`TravelToZone` RPC 与 tip 码、客户端调用点。

## 11. 阶段 2 / 3 落码记录(2026-09-18)

做法:先用 7 个只读 reader 并行摸底(客户端 RPC 入口 / tip 码 / gate 验票与 login / player_migrate / 跨节点换图 / robot / Unity),再按摸底切包落码。用户明确要求「不等 Codex、不编译、直接进 main」,所以本节全部内容**未经编译器与测试验证**。

### 11.1 阶段 2:意图入口与访客识别

| 项 | 落点 | 要点 |
|---|---|---|
| 客户端 RPC | `proto/scene/player_scene.proto`:`SceneSceneClientPlayer.TravelToZone(TravelToZoneRequest{target_zone_id, scene_config_id}) → TravelToZoneResponse{error_message}` | 应答无错 = **已受理**(已冻结、已开始存盘),不代表到达;到达 = 之后收到 msg 124;受理后未成 = 之后收到 `SendTipToClient`,scene 已解冻。*2026-09-21 扩展(§12.5.6):受理后未成且无法在原地恢复(epoch 已被推进、玩家已不在本节点)时,`SendTipToClient` 之后紧跟踢线 34,实体销毁而不是解冻* |
| tip 码 | `data/tip/Tip.xlsx` scene_error 段尾 4 行:`ZoneTravelTargetZoneNotFound / ZoneTravelInBattle / ZoneTravelInTeam / ZoneTravelTargetBusy` | 代码只按枚举名 `kZoneTravel*` 引用,不写数字;fault 列留空 |
| scene 入口 | `player_scene_handler.cpp` 的 `TravelToZone` 方法桩(守护段内,只委托)→ `PlayerLifecycleSystem::RequestZoneTravel` → 唯一入口 `StartTravelHandoff` | CZ-6 校验先于任何状态修改:目标 0 / 本 zone → NotFound;战斗或备战 → InBattle;已冻结 / 已有交接 / 普通换图应答未回 → 既有的 `kSceneTransferInProgress` / `kEnterSceneChangingScene`;在队伍里 → InTeam,读不到组队权威 → TargetBusy *(2026-12-18 修订:原为「`TeamId.team_id != 0` → InTeam」,排在战斗之后。现在只认入口为这条请求现读的队伍名单,不看缓存的 `TeamId`,并挪到几道本地检查之后,见 [team-system.md](team-system.md) §F.2 末「按成员关系放行或定价」;未编译)* |
| 既有缺陷顺带修 | `EnterScene` handler 里 7 处 `response->mutable_error_message()->set_id(...)` 改为写 TLS tip | 原写法会被 `TRANSFER_ERROR_MESSAGE` 宏整体覆盖成空,客户端一直把拒绝当成功 |
| 访客识别(CZ-8) | gate `DispatchTokenVerify` 把票据的 `player_id / target_zone_id` 存进 `SessionInfo` → `SessionDetails.ticket_player_id=5 / ticket_target_zone_id=6` → login `EnterGame` | 规则 1:持票者 ≠ 进游戏的玩家 → 拒(在写任何会话状态之前);规则 2:`target_zone_id == 本 zone` → 不按 home_zone 弹回、`sceneID` 清零。0 = 普通票据,一律放行。直连与路由两种模式统一走 `BuildSessionDetails`(原先直连模式是内联手写的另一份)。gate 另加一道:重定向票据的 `target_zone_id` ≠ 本 zone 直接拒(gate_node_id 只在 zone 内唯一) |
| 目标地图到第二条腿 | `PlayerLocation.pending_scene_conf_id = 6` | 第一条腿放行时随「等待落点」写入,第二条腿(目标 zone 的 login 发来的 EnterScene 不带地图)由 scene_manager 自己读;不经票据 / login / 客户端转手 |
| 客户端(独立仓 mmorpg-client) | `GameClient.cs`(`_travelPending`、`OnServerTip` 事件、124 与断线清状态、超时收口)、新文件 `Game/WorldTravel/ZoneTravelClient.cs`(引用未生成符号的代码全关在这一个文件里)、`DevAutoPilot.cs`(`-travelZone / -travelScene / -quitOnTravelEnd`,断言 gate 地址变了才 PASS)、`CityTravelUiRoot.cs`(订阅 `OnServerTip`,被拒的换图立刻收场)、`tools/gen_messageids.ps1` 白名单 | 玩家主动传送时 `_redirectHops` 归零(否则同一会话第 4 次传送被 3 跳熔断) |

### 11.2 顺带打通:生产配置下客户端发起的跨节点换图

`AllowUnsafeCrossNodeHandoff=false` 时,跨节点换图原先被 scene_manager 以 18(`ErrHandoffPending`)拒绝。做法是**被动式**:平时路径完全不动,只有收到 18 才进入新代码——

```
客户端 EnterSceneC2S → scene 记 PlayerSceneChangeInFlightComp → scene_manager.EnterScene
  ← 18  → StartTravelHandoff(本 zone, scene_id, scene_conf_id):冻结 → 存盘 → 落地写 handoff 标记 → 重发同一个 EnterScene
  ← 0 且无 redirect → ResolveTravelOutcome(replyWasSuccess):先 DEL 标记再 GET owner_epoch
        epoch 变了   = 已放行到别的节点 → 源实体不存盘销毁(盘上已是最新)
        epoch 没变   = scene_manager 重新挑频道时落回了本节点 → 静默解冻,不发失败 tip
```

*2026-10-01 批注:上图是 2026-09-18 落码时的写法,保留作记录。此后有两次改动:§12.5.6 把 `replyWasSuccess` 换成证据枚举、把 `GET owner_epoch` 换成 `MGET owner_epoch location`;GO-2(§13.7)起"先 DEL 标记再读"改为一段原子取证脚本(只删本次交接这一族标记,再 MGET),"epoch 变了"一支里多出"读到本次标记原文的回滚回执 → 采纳新 epoch 并解冻"。*

配套:`HandleReleasePlayer` 对交接中的实体直接返回(去留由应答与看门狗裁决;绝不能在这里 DEL 标记,ReleasePlayer 可能早于铸造 Lua 到达);`PlayerEnterGameNode` 发现「实体在交接中且路由带来的 epoch 更大」时先按被废黜销毁再走异步加载,不复用过期内存态(堵「应答丢失后 30s 内回到原节点 → 回档」);冻结期间丢弃位置上报;scene_manager 侧 18 的日志由 Errorf 降为 Infof(它现在是跨节点换图的常规第一跳,异常要看 `handoff_pending` 指标的速率)。18 在 C++ 的唯一定义是 `PlayerLifecycleSystem::kSmErrHandoffPending`,改 Go 侧编号必须同步它。

预期日志序列:scene_manager「[Handoff] … temporarily rejected」→ scene「needs a cross-node handoff」→「[ZoneTravel] handoff started … (same-zone cross-node)」→「requested EnterScene」→「same-zone handoff granted」→「[scene_handoff_granted] … destroyed without persisting」;全程 `[OwnerEpoch] stale_owner_write_rejected` 恒 0。

### 11.3 阶段 3:player_migrate 搬数据链下线(CZ-1)

摸底证实它是运行期死代码:唯一入口靠 `try_get<ChangeSceneInfoComp>` 触发,而全仓没有任何地方 emplace 它,也没有任何写 `to_zone_id / is_cross_zone` 的地方。

- 删:`HandleCrossZoneTransfer / HandlePlayerMigration / HandlePlayerMigrationAck`、`cross_zone_reaper.{h,cpp}`、`kafka/system/kafka.{h,cpp}`、`main.cpp` 的两个 topic 订阅与 reaper 启停、`kPlayerMigrateEventName`,以及 CMake / vcxproj / filters 里对应的行。
- 留:`PlayerFrozenComp`(字段一个没动)、`IsCrossZoneFrozen()` 与约 20 处业务拦写闸——传送链复用同一道闸。
- 两处「等 ACK 或 reaper」的 Frozen 悬挂分支同步处理:没人会再来解它,改为「记 ERROR 后解冻继续退出,绝不悬挂」。
- proto 走保守路线:`player_migration_event.proto` 与 `scene_comp.proto` 的 11/12/13 只打 DEPRECATED 注释、**不删**——生成物(`rpc_event_registry.cpp`、空壳 event handler)还引用它们,真删要和一轮 regen 同批做,清单写在两个 proto 的注释里。
- robot:新模式 `travel-smoke`(`robot/travel_smoke_scenario.go` + `etc/travel_smoke.yaml`;依赖未生成符号的代码隔离在 `travel_smoke_wire.go`)。严格重登(按 player_id 选角、绝不自动建角),每一跳断言 player_id 不变 / 票据 zone / gate 地址变化 / 金币连续性(出发值 → 访客区 +7 → 回家仍是 +7),防「被弹回家的假绿」。
- broker 上残留的 consumer group `scene-cross-zone-{nodeId}`、topic `player_migrate(_ack)`、Redis 的 `player_migration:*`(TTL 120s)无害,不写清理代码。

### 11.4 生成物与验证状态

- 阶段 1 的 6 处 proto 字段、CZ-8 的 `SessionDetails` 票据字段:**已有 Go / C++ 生成物**(2026-09-18 03:52 回合制战斗会话跑 regen 时一并生成)。
- 本节新增的三样——`PlayerLocation.pending_scene_conf_id`、`TravelToZone`(消息、消息号、handler 分发)、4 个 `kZoneTravel*` tip——**已生成**(2026-09-18 09:06–09:11,提交 `7a33d5d0f`;多会话串行协调,同轮带上了聚宝斋「通用资产通道」的源)。实际发号:tip 3024–3027;`SceneSceneClientPlayerTravelToZone = 226`(224 / 225 / 227 归聚宝斋的三个 Asset RPC);`kMaxRpcMethodCount = 228`。护栏逐条结果见 `docs/PROGRESS.md` 同日条目(2026-10-07 目录整理前该文件在仓库根):message_id 只增不减、Agones 正向断言命中、`player_scene_handler.{h,cpp}` 重生成后零 diff(手写桩与生成器逐字一致)。robot/vendor 已同步;客户端仓的 `MessageIds.TravelToZone` 与 C# proto 已生成(分支 `codex/guild-team-roster-v12`,提交 `fffd0da`)。
- 已知残余风险(均不致双主,去留始终由 owner_epoch 比对裁决):~~应答只回显 player_id,5s 之后才到的迟到应答可能记到下一条请求头上~~ *(2026-09-28 已消除:应答按 `correlation_id` 对号,号对不上的一律丢弃;旧版 scene_manager 不回显号时仍存在,见 §13.1。在途 TTL 也已改为 SceneManager deadline + 1s,见 §13.0 约定 2;均未编译)*;~~`TeamId` 是 scene 对组队权威的缓存,刚入队未刷新时拦不住~~ *(2026-12-18 已消除:每次传送先读组队权威再判,读不到就拒绝,不再看缓存;剩下的只有权威读库到 scene 收到回复那几毫秒,见 [team-system.md](team-system.md) §F.2 末「按成员关系放行或定价」;未编译。12-11 的「定期对账、按缓存误拒时当场对账」已被它取代)*;副本节点上也允许发起跨 zone 传送(未做节点类型校验);交接在途时另一设备顶号落回同一节点的约 1 秒窗口。
- 验证清单在 §9 基础上追加:同 zone 起 2 个 scene 节点 + `AllowUnsafeCrossNodeHandoff=false` 跑换图,核对 §11.2 的日志序列;双 zone 跑 `robot -c etc/travel_smoke.yaml` 期望 `TRAVEL_SMOKE_OK`;`robot login-test` 在「EnterSceneC2S 拒绝码真的回到客户端」之后仍应 23/23。

### 11.5 单节点硬崩后的玩家接管(2026-09-19)

问题:换手门只认 handoff 标记,而硬崩的节点永远写不出标记。zone 里还有别的活节点时(整 zone 下线走 `playerLocationOwnerGone`),它名下的玩家在生产配置下会被 18 永久挡在门外,只能等运维手工清 location。

规则(`enterscenelogic.go playerLocationOwnerDead`):位置记录指向的节点**同时**满足下面几条,才把这条位置记录当作不存在,之后走首次落点(一定铸造新 epoch):

| 条件 | 为什么 |
|---|---|
| (zone,node) 身份无歧义 | node_id 会被复用,两代进程并存时不下结论 |
| 本进程已完成首次 etcd 全量同步,且节点**已从注册表(`knownNodes`)消失** | 死亡要正面证据。只看 Redis 负载集不够:成员资格由负载上报周期刷新,缺席只说明「这一刻没看到它」,而写入负载集的路径未必写 `death_at`——「没有 `death_at`」的语义恰恰是放行。若据此接管,一个只是暂时缺席的活节点名下正在玩的玩家,下一次换图会被直接派走、读到最长一个存盘周期前的旧档(对抗复审的 P0,两个视角各自独立命中) |
| 本副本亲眼看到它消失已超过一个屏障时长(`nodeGoneObservedAt`,进程本地) | `death_at` 只有 leader 写;leader 缺位时节点丢租约就没人写,而「没有 death_at」的语义是放行 |
| 不在负载集 | 在负载集 = 活着 |
| Redis 的 `death_at` 屏障已过(读失败 / 值非法 → 不放行) | 盖过 C++ 老进程 15s 的紧急疏散存盘窗口 |
| 以上都放行之后,向 etcd 线性一致读复核它此刻确实不在册(2026-12-04,§11.6;读不到 → 不放行) | 上面几条看的是本副本的镜像与 Redis 里的记录。镜像停住期间重新注册的节点,在镜像里仍是「已消失」 |

任何一步拿不准都 fail-closed(沿用 18 的可重试拒绝)。进程已死但 etcd 租约未到期的那段时间里请求照旧被 18 暂拒,租约到期 + 屏障走完即放行,总锁定时长约「租约 TTL + 20s」(2026-12-22 修订:同一台机器上的 C++ 节点,不论是重新拉起的还是一直活着的,都会撤销死进程留下的登记,默认部署与本机开发降到 30 秒以内,见 §11.9)。「其实没死的僵尸」由 owner_epoch CAS 兜底:接管铸了新 epoch,它之后的存盘被 C++ Lua 拒绝并自毁,DBTask 被 db 的 applied-epoch 守卫拒绝。崩溃固有的代价不变:没来得及落盘的那段进度丢失。

配套:

- `load_reporter.go` 周期巡检把「先摘负载集、后写 death_at」改成与 `removeNodeFromRedis` 同序(先写后摘)——反序窗口里并发的 EnterScene 会看到「已死 + 无 death_at ⇒ 屏障已过」。
- 接管落点**成功之后**把玩家在旧场景占的人数还回去(`releaseTakenOverSceneCount`):dead-node reconcile 只销毁副本实例,大世界频道沿用同一个 scene_id 迁走、人数原值保留、全仓没有重算路径,不还就永久虚高。旧场景已被销毁(`scene:{id}:node` 不在)时不动,避免把计数键重新建出来。
- 指标 `scene_manager_enter_scene_owner_dead_takeover_total{zone_id}`:稳态恒 0;没有节点死亡它却在涨 = 判死出了问题。
- 相关但独立:`world_init.go` 旧的 `markNodeDead` 会在一次 CreateScene RPC 超时(5s)后就 ZREM 负载集且不写 `death_at`,已被 `markNodeUnreachable` 取代(`f603c3913`):只在本轮候选里拿掉该节点、丢掉连接缓存,**不碰负载集也不碰场景归属**。本规则不依赖那次修复——负载集缺席在任何原因下都不单独构成死亡证据,写在这里只是为了避免再按旧行为推理。

单测 8 个(`owner_epoch_test.go` 末尾):屏障已过接管并铸造、屏障内仍拒、仍在注册表不接管、未完成首次同步不接管、身份歧义 fail-closed、本地观察到的消失受屏障约束、接管后归还旧场景人数、不为已销毁场景重建计数键。**均未运行。**

### 11.6 判死接管放行前向 etcd 复核(2026-12-04)

来源:第二轮审计第 5 轮「换视角查找」的网络分区推演(partition-core#1)。状态:**已落码,未编译、未测试,待 Gemini 验证**。不改 proto、Redis 键与配置。

**问题。** §11.5 第二条证据「节点已从注册表消失」读的是本副本的 watch 镜像 `knownNodes`。镜像回答的是「本副本最后一次看到它时它在不在」,不是「它此刻在不在」。镜像会停住,情形有两种:

- 本副本够不着 etcd:watch 断开,`fullSync` 每次读至多等 2 秒(`zoneRegistryReadTimeout`)、读不到隔 3 秒再试,镜像原样留着(`load_reporter.go` `StartLoadReporter`;2026-12-05 之前这次读没有期限,连不上时一直等下去,见本节末「同批订正」);
- `fullSync` 被存活集闸门压住(`node_view_gate.go`):压住期间不换镜像,缺席过半时最长 60 秒,空快照时一直压。

停住之前 watch DELETE 已经摘掉的节点,之后重新注册的 PUT 本副本看不到,它在镜像里一直是「已消失」。`knownNodesSynced` 的旧注释写的是「旧条目只会让节点看起来还在,方向是 fail-closed」,这只对还留在镜像里的节点成立。

出问题的时序(S 是 scene_manager 的领导者副本,A 是一个 scene 节点):

| 时刻 | 发生的事 |
|---|---|
| t0 | A 的 etcd 租约到期。S 的 watch 收到 DELETE:把 A 摘出镜像,记下本副本观察时刻,写 `death_at`,把 A 摘出负载集 |
| t0 + 几秒 | A 按原 node_id、原 UUID 重新注册(`ReRegisterExistingNode`),身份确认。此后不再续持有者存活租约(最后一次续的至多再留 15 秒),也不再每 5 秒补存 |
| 同期 | S 的镜像停住(上面两种情形之一),没看到这次 PUT。负载集与 `death_at` 只有领导者写,S 自己就是领导者,所以 A 回不到负载集,`death_at` 也没人清 |
| t0 + 20 秒起 | 再入屏障已过。名下玩家的一次跨节点换图或重登落到 S:镜像里没有 A、本副本观察屏障已过、不在负载集、`death_at` 已过、读不到存活租约,§11.5 的条件全部成立 |
| 结果 | 位置被当作无持有者,铸出新代次,玩家被派到别的节点并在那里认领存档。A 之后的存盘被写权行拒掉、实体自毁 |

别的防线为什么没挡住:

- 持有者存活租约(`data-consistency-guarantee-map-20261020.md` §6.3 第 6 条)只在节点身份不确认期间续。它设计上盖的是「重注册之后本副本镜像滞后的那一段」,前提是滞后不超过 15 秒。
- 选主锁在控制域 Redis 上,不在 etcd 上。够不着 etcd 的副本只要还连着 Redis 就照样是领导者。(2026-12-05 起连续 10 秒读不到注册表的副本让位,见 §11.8;让位之前的十几秒、以及闸门压住快照的情形仍是这样。)
- 跟随者的镜像滞后时,健康的领导者会把 A 放回负载集,`IsNodeAlive` 为真,不接管。所以暴露面是「领导者(或唯一的副本)的镜像停住」。

后果是只丢不盖,但丢失上限比已登记的单边失联(`data-consistency-guarantee-map-20261020.md` §6.2 第 4 条,约 5 秒)大:A 的身份是确认的,按平时的节奏存盘,最多丢一个周期存盘间隔(约 60 秒)的普通进度;关键进度约 1 秒内就提交,窗口相应更小。触发需要两件事叠在一起(节点失租又重注册、同一段时间里领导者的镜像停住超过约 20 秒),不是默认可达。

**修法。** 镜像只用来预筛,死亡的正面证据必须是放行那一刻对 etcd 的线性一致读。`playerLocationOwnerDead` 与 `playerLocationOwnerGone` 的本 zone 分支在原有条件全部放行之后再读一次 etcd(`go/scene_manager/internal/logic/own_zone_gone_recheck.go`):

| 复核结果 | 处理 |
|---|---|
| etcd 里没有这个 node_id 的注册(整区判定:本 zone 一个场景节点都没有) | 证据成立,放行,之后与 §11.5 相同 |
| 还在册 | 镜像滞后。不放行,位置记录与 owner_epoch 一个字节不动,请求照旧被 18 暂拒;同时请 load reporter 重跑 `fullSync`(同一个节点 30 秒最多请一次),镜像补回来之后一切照常 |
| 读不到(etcd 不可达、超时、注册内容解析不了) | 拿不到证据,不放行 |

这与另外四处是同一口径:GO-3 顶替判定(§13.10)、LeaveScene 判死释放(`dead_holder_release.go`)、死节点收尾动手前(`reentry_barrier.go` R1-I7)、别的 zone 的判定(`foreign_zone_registry.go`)。本 zone 的判死接管是最后一处只看镜像就放行的。LeaveScene 的释放判定(`judgeHolderRelease`)复用 `playerLocationOwnerDead`,一并得到复核。

读的次数与时间预算:

- 复核排在镜像、本副本观察屏障、负载集、`death_at` 之后,屏障没过的请求不读 etcd。
- 节点真崩溃时名下几千名玩家一起回来。复核沿用 GO-3 的合并读(`registryRecheck`,本次改成按读出内容参数化的泛型):同一时刻的调用合并成一轮,且只复用调用者到达之后才发出的那一轮,所以与逐请求各读一次等价,etcd 读次数与人数无关。
- 每次等待上限 500ms(`freshRegistryReadTimeout`)。一次 EnterScene 里的复核次数按路径列全(2026-12-07 按独立复核 `review-own-zone` 建议 1 订正,原文只算了本节的判死,没算 §11.7 的路径 3、4):判死接管至多两次(只有镜像显示整区为空时才先后复核整区一次、单节点一次,那种情形下本 zone 本来也落不了点);指定场景时死节点自愈(§11.7 路径 4)至多一次;不指定场景时懒改派(§11.7 路径 3)对每个**不同**的陈旧属主至多一次。最后一项原来是每个陈旧频道各问一次,etcd 慢时按频道数累加,几个频道就超过 zrpc `Timeout` 末项 1500ms;现在按请求记住「没放行」的属主(`channelOwnerGoneRound`),陈旧频道通常挂在同一两个节点名下。常见情形一次请求只复核一次。etcd 慢到总等待超过调用方期限时,调用方收到超时、按超时重试;复核没放行的路径一个字节不改。

可水平扩展:每个副本各自复核,不新增 Redis 键,也不需要副本之间协调。

**没有采用的做法。**

1. 把选主锁搬到 etcd,或让够不着 etcd 的领导者自己下台。治不了闸门压住的情形,也治不了只有一个副本的部署;改动面还大。(2026-12-05:后一种作为补充已经做了,而且不用改共用的选主组件,见 §11.8。它仍然不能代替这里的复核。)
2. 镜像停住时(watch 断开、闸门压住)整体不判死。这等于每次判死前先问「镜像新不新」,而镜像自己答不了:静默停住的 watch 不报错(`infra-reconnect-overview.md` §4 R1)。线性一致读直接回答「它此刻在不在」。
3. 让节点重注册成功之后继续续一段时间的存活租约。只是把 15 秒换成更长的时间假设,每名玩家每 3 秒一次的 Redis 写也跟着延长。
4. 按时间缓存「不在册」的结论。同一个 UUID 可以重注册回来,缓存不等价(§13.10 已否决过),所以用合并读。

**取舍(定案,不是待办)。**

- etcd 读不到期间,真死的节点名下的玩家也接管不了,一直被可重试地拒绝,等 etcd 恢复。修复前这种情况下凭镜像仍会接管。不改的理由:死亡的正面证据只有 etcd 一个来源(注册表是场景节点存活的唯一事实,§11.5),读不到时没有任何别的东西能区分「它死了」和「我看不到它」,放行就回到修复前的错判。与上面四处同一口径:拿不到证据不动持有者。这段暂停不再只留在日志里:复核连续 10 分钟读不到时告警 `SceneManagerRegistryRecheckFailing`(本节末「同批订正」)。
- 复核读用的是 `fetchZoneRegistry`,本 zone 前缀下任何一条注册解析不了、或值里的 zone 与前缀不符,整次读都算失败,这类坏注册在册期间本 zone 的判死接管全部暂停(死节点收尾 R1-I7、别的 zone 的判定是同一口径)。镜像对这类条目是跳过并打 ERROR;复核不能学镜像:跳过的那一条可能正是被判死的节点,跳过就会接管一个活着的持有者。这也顺带收掉了 `location-release-binding.md` §14.5 残余里「注册内容解析失败的节点不进镜像,会被当成不在册」那一条:它的注册还在 etcd 里,复核读不过,不会被判死。
- 考虑过按键里的 node_id 归属坏值(坏值只挡它自己那个号,别的号照常判),没有采用:`fetchZoneRegistry` 的六处调用(本 zone 的判死复核、死节点收尾 R1-I7、别的 zone 的四种判定)各要再定一遍「坏值算在册、算歧义还是算读不到」,而这种值正常运行中产生不了(两处解析都忽略未知字段,滚动升级加字段不会读坏;只有改字段类型、手工写错或写入方的 bug 才会),出现了本来就要有人去修写入方。所以保持整份失败,用上面那条告警让它被看见,告警说明写了排查步骤(日志搜 `unparseable registration` / `claims zone`)。

**观测。**

- 指标 `scene_manager_own_zone_gone_recheck_total{zone_id,scope=node|zone,result=absent|present|error}`。`absent` 在节点崩溃后约等于名下回来的玩家数;`present` 非 0 表示本副本的镜像滞后,这些请求在修复前会接管一个活着的持有者;`error` 持续非 0 表示 etcd 读不到,或本 zone 的注册表里有一条解析不了 / zone 不符的值。
- 日志 `[OwnZoneRecheck]`,同一个节点 30 秒最多一条。
- 告警:2026-12-05 已加 `SceneManagerRegistryViewStale`(`increase(scene_manager_own_zone_gone_recheck_total{result="present"}[10m]) > 0`,按 zone 与 scope 分),它直接指向存活视图滞后,比 `SceneManagerNodeViewHeld` 更早。序列在进程启动时预建为 0,见 §11.8「观测」。同日另加 `SceneManagerRegistryRecheckFailing`(复核连续 10 分钟读不到),见本节末「同批订正」。

**单测**(`own_zone_gone_recheck_test.go`,**未运行**):单节点判死逐个结果(在册不接管并请重同步、限频、读不到不接管、确实不在册放行);屏障内不读 etcd;EnterScene 端到端(etcd 里在册时回 18、一个字节不改、不发路由,注销后照常接管并铸造);LeaveScene 不按 `owner_dead` 删 location;整区判定逐个结果;限频按对象分开计。文件头列了三处变异(P、Q、R)用来取修复前的红。既有用例的公共替身 `installTestZoneFakes` 给出的 etcd 注册表就是本进程镜像,两者一致时行为不变;`owner_replaced_test.go` 的合并读用例随泛型改了类型参数。

**残余(只剩修不了的边界,各写明为什么修不了、由什么兜住)。**

1. 复核之后、落点提交之前(同一次请求之内)节点才重新注册。修不了:证据在 etcd,落点写在 Redis,没有一个事务能同时「读 etcd、写 Redis」(etcd 的事务写不了 Redis,Redis 的脚本读不了 etcd);要原子就得把注册表和位置记录放进同一个存储,那是另一套架构。兜得住:够得着玩家 Redis 的节点在身份不确认期间一直续持有者存活租约,§11.5 读到租约就不接管,所以走到这一步的只剩「节点连玩家 Redis 也够不着」,即已登记的双重故障(`data-consistency-guarantee-map-20261020.md` §6.2 第 4 条,约 5 秒);接管铸了新代次,节点之后的存盘被 owner_epoch 与写权行拒掉,只丢不盖,与 GO-3 的同类残余相同。它还要求节点恰好在失租 20 秒之后的这一瞬间回来。
2. etcd 本身回档、重建或连错集群时读到的是错的事实。修不了:复核的前提就是 etcd 说的算,再读一次同一个错的源得不出对的结论。兜得住:修订号倒退检测(`node_holder.go`,critical 告警 `SceneManagerEtcdRevisionRegressed`,处置见 `docs/ops/etcd-maintenance-runbook.md` §7a)与存活集闸门(不采纳大批节点同时消失的快照,`node_view_gate.go`)。
3. ~~世界频道的死节点改派(`world_init.go`)仍以镜像的 `isNodeGoneFromRegistry` 为前提。它改的是频道归属,不涉及玩家存档写权,本次未动,登记备查。~~ 2026-12-05 已补上,连同另外三条改派路径与缩容排空的死属主收尾,见 §11.7。

**同批订正(2026-12-05)。** 按「残余只留修不了的边界」重审本节到 §11.8 时查出、当场改掉的三处(均未编译、未测试):

1. `fullSync` 读注册表没有期限。etcd 客户端缺省等连接就绪(WaitForReady),连不上时这次读一直等下去:既不打 `full sync failed`,也不按 3 秒重试,本节与代码注释里「每 3 秒失败一次」不成立。现在只给这次读套上 `zoneRegistryReadTimeout`(2 秒),之后的 `applyNodeSnapshot` 仍用循环的 ctx(`load_reporter.go`)。单测 `TestFullSync_UnreachableEtcdFailsWithinReadTimeout`(`load_reporter_full_sync_test.go`)把客户端指向一个没有服务在听的端口,要求在期限加余量之内报错返回。
2. 这个期限常量原名 `foreignZoneRegistryReadTimeout`、注释写「读别的 zone 注册表的预算」,实际本 zone 的判死复核与 R1-I7 也经 `fetchZoneRegistry` 用它。改名 `zoneRegistryReadTimeout`,注释写全调用方与「必须有期限」的原因(`foreign_zone_registry.go`)。
3. 三个复核计数(`own_zone_gone_recheck_total`、`owner_replaced_recheck_total`、`foreign_zone_registry_reads_total`)的出错取值只在注释里写着「持续非 0 = 不可用」,没有告警;etcd 读得到、注册表里却有坏值时,参选探测(只数条数)也不让位,判死接管就无声地一直暂停。补了 `SceneManagerRegistryRecheckFailing`(warning;三段 `increase(...[5m]) > 0` 取并集,按 zone_id,`for: 10m`,几秒的抖动不响)。契约测试 `scene_manager_leader_candidacy_alerts_contract.tests.ps1` 核对三个指标的名字、出错取值、标签名与登记;运维手册 `docs/ops/scene-node-role-split.md` §7 的告警表同步加了一行。

**Java 版**(AGENTS §12):待办。按 `location-release-binding.md` §14.5 的核对,Java 的位置记录只由持有归属的 scene 写、带 TTL,没有 scene_manager 侧的判死接管,预计不适用;本次没有重新核对 Java 仓。已在 Java 仓 `PARITY.md`「2026-12-04 数据覆写审计 r2 第 5 轮(Java 待做)」第 6 条(`r2-sm#4`)登记待做,留给 Java 批次确认后改成已对齐或标注不适用。

### 11.7 把世界频道按「属主已死」处理之前向 etcd 复核(2026-12-05)

来源:§11.6 残余第 3 条,负责人 2026-12-04 要求现在补上。状态:**已落码,未编译、未测试,待 Gemini 验证**。不改 proto、Redis 键与配置;C++ 与客户端不用改(见下文「错误码」)。

**问题。** §11.6 只管了玩家位置的判死接管。世界频道这边,把一个频道按「属主已死」处理的地方有五处,判死的依据都是「属主不在负载集、再入屏障已过」(init 另看本副本的镜像):

| # | 路径 | 入口 | 在哪个副本上跑 | 按已死做什么 |
|---|---|---|---|---|
| 1 | init 的死节点改派 | `initWorldScenesForZone` → `moveWorldChannelOffDeadNode`(两个调用点:发 RPC 之前已知不可达、RPC 失败后重试) | 任意副本,zone 锁内 | 在活节点上建实体、改归属 |
| 2 | rebalance 的 `node_gone` 迁移 | `RebalanceWorldChannelsForZone` → `migrateWorldChannel` | 领导者 | 同上 |
| 3 | 进场时的懒改派 | `SelectOrRecoverWorldChannel` / `ReserveBestWorldChannelForEnter` → `lazyReassignStaleWorldChannel` | 任意副本 | 同上 |
| 4 | EnterScene 指定场景时的死节点自愈 | `resolveScene` → `reassignSceneOffDeadNode` | 任意副本 | 同上 |
| 5 | 缩容排空的死属主收尾 | `sweepDrainingWorldChannels` → `drainOrDestroyChannel` | 领导者 | 不发 DestroyScene、不等人走光,直接删映射与成员集合 |

负载集不是独立于镜像的证据。核对代码后的事实:负载集的成员只有两种写入。一种是领导者的负载刷新按它自己的镜像 `ZADD`(`load_refresh.go` `buildLoadRefreshWrites`,带领导者围栏);另一种是 `removeNodeFromRedis` 摘除(watch DELETE,或 `fullSync` 的陈旧清扫 `sweepStaleLoadSetMembers` 按 etcd 快照摘)。没有任何一条按节点心跳增删。所以负载集是「领导者眼里的 etcd」的派生物,领导者的镜像停住,负载集跟着停住。

于是 §11.6 的时序在这里同样成立:A 失租被摘出负载集,几秒后按原 node_id 重新注册,领导者的镜像停住没看到。A 活着、在册、频道上有玩家,却一直不在负载集里。再入屏障(默认 20 秒)一过:

- 路径 1~4 把 A 的频道在别的节点上再建一份并改走归属。同一个 scene_id 两个节点各有一份活实体:A 上的老玩家与新进来的玩家互相不可见,路由与 `PlayerLocation` 对不上。
- 路径 5 把一个还在排空的频道的 Redis 状态删光。A 从没收到 DestroyScene,上面还没搬走的玩家被留在一个没有映射、也没有任何路径来拆的实体里。

这不动存档写权(那由 owner_epoch 与写权行管),所以第 5 轮审计把它排除在「覆盖 / 回档」之外、只登记备查。它是拓扑与玩法上的损坏。

init 原先的前提「镜像里已经没有它」(`isNodeGoneFromRegistry`)挡不住:镜像正是停住的那一份。路径 2~5 连这一条都没有。

**规则。** 与 §11.6 同一口径:负载集、镜像、屏障只做预筛;按「属主已死」动手之前,对 etcd 做一次线性一致读(`go/scene_manager/internal/logic/world_channel_owner_gone.go`;判定本体与 §11.6 共用 `nodeGoneConfirmedByEtcd`,两种用途只在指标标签与日志说明上不同):

| 复核结果 | 处理 |
|---|---|
| etcd 里没有这个 node_id 的注册 | 证据成立,照常搬(路径 5:照常收尾) |
| 还在册 | 负载集滞后。不动,并请 load reporter 重跑 `fullSync`(同一个节点 30 秒最多请一次;本副本是领导者时负载集随之补回来) |
| 读不到 | 拿不到证据,不动 |

「不动」是一个字节不改:不占 Agones 名额、不分配放置代次、不发 CreateScene,归属原样;排空中的频道留在排空集合。

同号新进程顶上来(老进程真死了、新进程用同一个 node_id 注册)时这个 node_id 也在册,同样不动:频道本来就该留在这个 node_id 上,领导者把它加回负载集之后,init 对属主的 CreateScene 会在新进程上补建实体。

**各路径的落点。**

- 复核一律排在负载集与再入屏障之后:屏障没过的请求走不到这里,节点刚消失的那几十秒不给 etcd 加读。
- 路径 1、2、5 是一轮处理很多频道的后台编排,同一个死节点名下可能有几十个频道。它们共用 `channelOwnerGoneRound`:一轮里「没放行」的结论按节点记住,本轮不再问。再问多半还是同一个答案,而每问一次最多等 500ms,init 还在 zone 锁里。「不在册」不记,每次动手各读各的:它是破坏性一侧的证据,读到动手之间的窗口不能因为这一轮做得久而变宽。
- 路径 2 的复核放在执行阶段(`nodeGoneMoveConfirmed`),不放在规划阶段:离改归属更近;规划结果照常发布,卡在「在册但不在负载集」上的频道在待迁数量与 `withheld` 计数上看得见(见下面「观测」)。`node_gone` 这个理由还覆盖「老节点还在负载集、只是不再托主世界」(角色改了,规划器只排没人的频道):那是从活节点上的普通迁出,不是判死,不读 etcd。它在 etcd 里当然在册,去问只会把这类迁移全部挡死。负载集读不到时分不清是哪一种,这一条本轮不搬。
- 路径 3、4 是逐请求的:每个请求自己复核(合并读保证 etcd 读次数与并发人数无关),放行之后的搬迁照旧按频道合并(`joinChannelMove`)。路径 3 一次请求要依次试这张图的每个陈旧频道,它也用 `channelOwnerGoneRound`,一个请求建一份:同一个请求里同一个属主「没放行」只问一次,etcd 慢时请求至多为每个属主等一次 500ms(2026-12-07 补,单测 `TestLazyReassign_OneRequestAsksEtcdOncePerOwner`)。
- 排空迁移(`node_drain.go`)不动:它搬的是自报排空的活节点上的频道,不是判死。

**错误码(为什么 C++ 与客户端不用改)。** 路径 4 没放行时回普通错误,落到 `ErrNoAvailableNode`(1),不回再入屏障的 17:这不是等一个屏障就会过去的状态,要等领导者的视图恢复。短重连 / 续场景的请求照原有逻辑回落默认大世界(只有 `ErrReentryBarrierPending` 才原地重试)。路径 3 没放行时与「频道在、只是一个都用不了」同一出口,也是 1。1 与 17 都早已在 C++ 的两张拒绝表里(`cpp/libs/services/scene/player/system/player_lifecycle.h` 的 `SmRejectedBeforeAnyPlacementWrite`、`SmRejectionRetryableForHostedRelocate`),没有新增错误码。

**取舍。** 频道的属主在册却不在负载集的这段时间里,这个频道既不可路由(负载集里没有属主)也不搬走,指定进它的请求进不去,等领导者的视图恢复。修复前这种时候会搬,代价是一个频道裂成两份。这里选前者:暂时进不去可以重试,裂开的频道要人工收拾。这与 init 原有的「仍在 etcd 注册表里就不改派」是同一个取舍,只是把「在不在 etcd 注册表里」从问镜像改成了问 etcd。etcd 读不到期间真死的节点名下的频道也搬不走,与 §11.6 的取舍相同,理由也相同(死亡的证据只有 etcd)。

**没有接复核的判活点(核对过,有意不接)。** 拆除副本、孤儿频道、建场景回滚时「属主不在负载集就不发 DestroyScene」(`instance_lifecycle.go` `runInstanceTeardown`、`orphan_cleanup.go` `runWorldOrphanTeardown`、`createscenelogic.go` `runRollbackTeardown`),以及 rebalance 迁走之后拆老实体(`world_rebalance.go`)。那里拆不拆由别的依据定(空闲、显式销毁、图已下架、建场景失败),判活只决定要不要对一个多半已死的节点白等一次拨号。误判的后果是活节点上留下一份没有映射的实体,不产生第二份归属。这份实体由 C++ 场景节点的归属对账收掉(`scene-node-ownership-reconcile.md`):节点每 10 秒核对一次本地实体的映射,连续两次读到「映射不存在 / 已是别的节点」就走与 DestroyScene 相同的排空,住户先存盘再改派,约 20 秒内开始(刚建不满 60 秒的实体等满 60 秒)。里面有人也不用等他们自己离开。孤儿清理开头对死属主过屏障那一处(`deleteOrphanChannel`)也不接:属主活着时这一组同样会被拆,判活不决定拆不拆。

**观测。**

- 指标沿用 `scene_manager_own_zone_gone_recheck_total`,`scope` 多一个取值 `channel_owner`。`present` 非 0 表示负载集滞后,这些频道在修复前会被搬走或拆掉;`error` 持续非 0 表示 etcd 读不到或注册表里有坏值(告警 `SceneManagerRegistryRecheckFailing`,§11.6「同批订正」)。
- 日志 `[OwnZoneRecheck]`,按(用途, 节点)限频,30 秒一条。
- rebalance 没放行的迁移计入 `rebalance_migrations_total` 的 `withheld`,待迁数量(`rebalance_pending`)照常发布。2026-12-07 之前计在 `failed`(独立复核 `review-own-zone` 建议 2):有意不动被记成失败,视图滞后或注册表有坏值持续 10 分钟以上时 `SceneManagerRebalanceFailureRate` 会跟着响,它的说明把人引去查目标节点的 CreateScene 与拨号,方向错了。现在失败率的分子分母都不含 `withheld`,这种情形只由 `SceneManagerRegistryViewStale` / `SceneManagerRegistryRecheckFailing` 报。
- 告警:`SceneManagerRegistryViewStale`(2026-12-05 已加,见 §11.8「观测」)按 `scope` 分开报,`channel_owner` 即这里的五条路径。

**单测**(`world_channel_owner_gone_test.go`,**未运行**):

- 复核逐个结果(在册不放行并请重同步、限频、读不到不放行、不在册放行);别的 zone 不读 etcd。
- 一轮只记「没放行」、不记「不在册」。
- 路径 3(两个入口)与路径 4:在册、读不到都不搬,不在册照常搬;屏障内不读 etcd。
- 路径 2:两个频道同一个老节点,一轮只问一次;「还在负载集的非世界节点」不读 etcd、照常迁。
- 路径 1:用 init 的既有夹具(镜像与负载集都摘了、etcd 里在册),两个调用点各走到一次,一轮只问一次。
- 路径 5:两个排空频道同一个属主,在册不收尾,不在册照常收尾。

文件头列了八处变异(A~H)用来取修复前的红。

既有用例的影响:公共替身 `installTestZoneFakes` 给出的 etcd 注册表就是本进程镜像,所以「死属主不在镜像里」的用例行为不变。为了 Agones 的 Pod 映射把死属主留在镜像里的用例,用新增的 `etcdWithoutNodeForTest` 摆出「etcd 里已经没有它」(`read_unknown_fail_closed_test.go` 两处、`world_channel_reserve_before_move_test.go` 的夹具);`world_channel_commit_order_test.go` 只跟着 `drainOrDestroyChannel` 的新参数改了一处调用。`knownNodes` 是包级全局量,个别集成用例会把节点留在里面:跑测时若有「死属主的频道没被搬走 / 没被收尾」的既有用例变红,先看它的死属主是不是还在镜像里。

**残余(只剩修不了的边界,各写明为什么修不了、由什么兜住)。**

1. 复核之后、归属 CAS(或拆除认领)落地之前节点才重新注册:中间隔着占名额与一次 CreateScene。修不了,原因同 §11.6 残余第 1 条:证据在 etcd、归属在 Redis,没有跨两个存储的事务,CAS 只比得了属主、代次与屏障。它要求节点恰好在这一小段时间里回来。真出现时由 C++ 归属对账收拢:路径 1~4 让频道短暂裂成两份,老节点读到映射已是别的节点(`other_node`),两轮之内排空,住户存盘后改派到同号频道的新属主(`scene-node-ownership-reconcile.md` §4.9);路径 5 删了映射,老节点读到 `no_mapping` 后同样排空。
2. 跟随者上的复核发现负载集滞后时,它只能请自己的重同步。修不了:负载集只有领导者写(领导者围栏保证单写者),跟随者改它就成了第二个写者。领导者那边各种成因都有收敛:够不着 etcd 的领导者 14 秒内让位、新领导者当选即全量同步(§11.8);闸门压住是有意的,换谁来都一样被压(`SceneManagerNodeViewHeld`);剩下的只有「etcd 读得到、领导者的 watch 静默停住」,由 `RequireLeader` 与 keepalive 发现(`infra-reconnect-overview.md` §4 R1),最迟由 5 分钟一次的定期全量同步兜底(领导者自己的 rebalance 复核 `nodeGoneMoveConfirmed` 读到在册也会请重同步,`RebalanceCheckIntervalSeconds` 缺省 300 秒,与之同量级)。考虑过加一条跨副本的「请领导者重同步」通道,没有采用:它只在 watch 静默停住这一种基础设施故障下缩短这 5 分钟,换来一个新的 Redis 键和领导者每拍一次读;这段时间里只是那个节点上的频道不收新玩家,已在里面的玩家不受影响。
3. etcd 本身回档、重建或连错集群:同 §11.6 残余第 2 条。

**后续项(2026-12-05 已做,见 §11.8)。** 原残余 2、3(跟随者纠正不了负载集、没接复核的判活点留下无映射实体)与「频道暂时进不去」的时长,根子在同一处:领导者的视图停住了,它却还在任(选主锁在 Redis 上)。逐点复核管的是「别按错的视图动手」,管不了「让视图对的副本来当领导者」。补的一道是:够不着 etcd 的副本让位并停止竞选。写这一段时以为要改共用的选主组件 `go/shared/leader`;核对代码后不需要,见 §11.8「实现」。原先设想的「读到了且与镜像不一致就立即重同步」没有做,理由见 §11.8「没有采用的做法」第 4 条。

**Java 版**(AGENTS §12):待办。Java 版有没有「按负载视图判死之后搬频道 / 拆频道」的等价路径,本次没有核对 Java 仓。已在 Java 仓 `PARITY.md` 同一节第 7 条登记待做(2026-12-05),留给 Java 批次确认后改成已对齐或标注不适用。

### 11.8 读不到本 zone 注册表的副本不当领导者(2026-12-05)

来源:§11.7 的后续项。负责人 2026-12-04 的要求是查出的问题当场修、按最标准的做法定,所以没有留到以后。状态:**已落码,未编译、未测试,待 Gemini 验证**。不改 proto、Redis 键与配置;C++ 与客户端不用改。参选循环本身没有改共用的选主组件 `go/shared/leader`;2026-12-07 独立复核顺着它查出两处收尾问题,改在 `shared/leader` 的 `Run` 里,见本节「竞选途中被叫停时放锁」。

**问题。** 选主锁在 Redis 上(围栏要和被保护的写在同一个 Redis 里核对,`leader_gate.go` `leaderFence`),领导者的输入却来自 etcd:哪些场景节点在册。两者不是同一个存储,所以会出现「够得着 Redis、够不着 etcd」的领导者:

- 锁照样续得上,它一直在任。
- 它的注册表镜像停在失联那一刻。够不着 etcd 时 watch 可能只是不再来事件(客户端在后台重连,不一定报错),最迟要到 5 分钟一次的定期全量同步(`etcdwatch.ResyncInterval`)才发现;此后全量同步一直读不出来(每次至多等 2 秒、隔 3 秒重试;2026-12-05 之前这次读没有期限,会一直等下去,见 §11.6「同批订正」),镜像原样留着。
- 负载集只有领导者写,跟着停住。
- 读得到 etcd 的副本当不上领导者,纠正不了它。

§11.6、§11.7 的逐点复核保证没有人按这份停住的视图判死。剩下的是可用性:失租后重新注册的节点一直进不了负载集,它的频道进不去也搬不走;真死的节点一直留在负载集里,请求照旧被派过去;新起的节点没人加进负载集。持续多久取决于领导者失联多久,或者有人手工把它杀掉。

**规则。** 领导权要同时满足两个条件:持有选主锁(写的围栏,仍在 Redis);最近读到过 etcd(输入可信)。每个可参选的副本(`LeaderEligible=true`)每 2 秒对本 zone 的注册表前缀做一次线性一致读,只数个数、不取内容:

| 探测结论 | 处理 |
|---|---|
| 读到了 | 参选(已经在参选就不动) |
| 连续 10 秒没读到 | 在任就让位(放锁),不在任就停止竞选;等读到了再参选 |
| 进程启动后还没读到过 | 不参选 |

**实现**(`go/scene_manager/internal/logic/leader_candidacy.go`,接线在 `scene_manager_service.go`)。

- 不改 `shared/leader`。`Elector.Run(ctx, …)` 在 ctx 结束时本来就会停心跳、清任期、带属主校验放锁、然后返回(`shared/leader` 的 `TestElectorBecomesLeaderAndReleasesOnCtxCancel` 钉着这一条),返回之后可以再次调用。所以参选循环只做一件事:读得到时用一条子 ctx 起 `elector.Run`;读不到超过上限时取消这条 ctx 并等它返回;读到了再起一条。当时 trade、guild、player_locator、player_inbox 用的选主器一行没动;2026-12-07 复核查出的两处收尾问题改在 `shared/leader` 里,五个使用方一起生效。client-go 的 leaderelection 也是这个用法(取消 ctx 即让位)。
- 让位走的是优雅让位那条既有路径,与滚动更新时的 `elector.Stop` 相同:`OnStateChange(false)` 清领导者 gauge 并请一次全量同步;锁是主动放的,接任者不用等锁 TTL(收回参选恰好落在一次竞选途中时,2026-12-07 之前要等,见本节「竞选途中被叫停时放锁」),一个竞选间隔(缺省 2 秒)内接上;新领导者当选时请的全量同步把负载集按 etcd 补对。分线目录的 TTL 本来就按优雅让位留了余量(`world_channel_directory.go`),不断档。
- 探测用 clientv3 的 `Get(前缀, WithPrefix, WithCountOnly)`。它缺省就是线性一致读(要 etcd 的领导者确认,够不着多数派读不出来),不取内容。每个副本每 2 秒一次,与节点数、玩家数无关。
- 参选循环是单 goroutine:探测、判定、起停都在一处,状态不加锁。时钟、探测与参选都从构造处注入,单测逐轮推进,不靠真实时间。

**取值。**

| 常量 | 值 | 依据 |
|---|---|---|
| `leaderRegistryProbeInterval` | 2 秒 | 选主的缺省竞选间隔(`leader.DefaultRetryPeriod`,取自 client-go 的 RetryPeriod)。恢复后最迟一个间隔重新参选 |
| `leaderRegistryProbeTimeout` | 2 秒 | 不超过一个探测间隔;探测一次一次地做,不会叠在一起 |
| `leaderRegistryUnreachableLimit` | 10 秒 | client-go leaderelection 的缺省 RenewDeadline。盖得住 etcd 自己换主的几秒抖动;小于再入屏障的下限 20 秒 |

时序,从领导者最后一次读到 etcd 算起:最迟 10 + 2 + 2 = 14 秒收回参选;放锁通常是毫秒级,最坏再等一次在途的续期与一次放锁(各有超时);读得到 etcd 的跟随者 2 秒内当选,当选即全量同步。被判死的节点要过 20 秒屏障才会被任何路径处理,所以多数情况下负载集在那之前已经补对,§11.7 的复核不用出手。「赶在屏障之前」不是保证:领导者可以在摘掉节点很久之后才失联。保证仍然来自逐点复核;这里缩短的是视图错着的时长,从「领导者失联多久就多久」变成十几秒。单测 `TestLeaderCandidacy_LimitsFitInsideTheReentryBarrier` 把「14 秒小于屏障下限」钉成机械校验。

**取舍:没有副本读得到 etcd 时,本 zone 没有领导者。** etcd 整体不可用,或只有一个副本而它失联时,所有副本都退出选主,变更类后台动作全部暂停:负载分刷新、补频道、rebalance、扩缩容、空闲副本销毁、拆除任务扫描、分线目录发布、神秘商人调度、成员对账。RPC 数据面照常。修复前这种时候领导者会带着停住的视图继续做这些事。选暂停的理由:

- 领导者的输入已经无法核实。补频道、rebalance、清扫都以「谁活着」为前提,前提不可信时不动,与 §11.6、§11.7「拿不到证据不动」同一口径。
- 暂停期间不丢东西。负载集成员与类型镜像都没有 TTL,在册的节点照常可路由;拆除任务、死节点收尾任务存在 Redis 里,恢复后接着做。
- 客户端看得见的只有分线目录:它带 TTL(默认约 8 秒),过期后线路面板显示「线路信息暂不可用」,切线本身不受影响。这本来就是领导者全挂时的设计行为(`world_channel_directory.go`)。
- etcd 整体不可用时,场景节点自己也续不了租,服务发现全线受影响,控制面暂停不是主要矛盾。

恢复不用人工:etcd 恢复后各副本第一次探测成功(最迟 2 秒)就重新参选。

**没有采用的做法。**

1. 软让位:让位之后等一小段,没人接任就自己再当。好处是 etcd 整体不可用时还有领导者做不依赖 etcd 的事(刷新负载分、发布分线目录)。没采用:它要多出「等多久」「在任但读不到时隔多久再让一次」两组时间参数,全员读不到时领导权每一轮都要空转一次;换来的只是那段时间里的分线目录与负载分。而那种时候按停住的视图继续补频道、清扫,正是要避免的。以后若演练表明暂停不可接受,优先把不依赖注册表的领导者动作单独拆出来放行,不让视图不可信的领导者整体留任。
2. 把选主锁搬到 etcd(用 etcd 的租约选主,失联自动失去领导权)。没采用:领导者的写在 Redis 里,围栏必须和写在同一段脚本、同一个槽里核对(`leaderFence`),etcd 的任期在 Redis 的 Lua 里核对不了,搬过去等于放弃写围栏。
3. 给 `shared/leader` 的 `Elector` 加任职资格回调。没采用:现有的 ctx 约定已经够用,不改共用组件,另外四个服务不受影响、不用重测。以后有第二个服务需要同样的条件,再把参选循环提到 shared。(2026-12-07 `shared/leader` 为竞选途中被叫停的收尾改过两处,与任职资格无关,五个使用方都要随之重测。)
4. 探测时顺带比对镜像,不一致就重同步。没采用:比对要取全量内容;watch 事件在途时的瞬时不一致还会引来多余的全量同步(全量同步连带领导者动作)。镜像与 etcd 的对账已经有三道:watch、5 分钟一次的全量同步、判死复核发现滞后时请的重同步。探测只回答「够不够得着 etcd」。
5. 把上限做成配置。没采用:先按标准值定,演练出依据再开配置。多一个旋钮就多一种配错的方式,配得比屏障还长就失去意义。
6. 恢复参选加滞回(连续读到若干次才再参选)。没采用(2026-12-05 定):选主锁不可抢占(`SET NX`,锁空出来才有人拿得到)。到 etcd 的链路时好时坏的副本让位之后,由读得到 etcd 的副本一直持锁,它恢复后再参选也拿不到锁,领导权不会来回换;它能重新当选的只有锁空出来的时刻(现任滚动重启或也失联),每次至多多换一次主。所以滞回减少不了换主次数,只会把恢复参选推迟几秒,而全员都读不到、etcd 刚恢复的时候恰恰要尽快有领导者。`SceneManagerLeaderCandidacyWithdrawn` 看得见这种副本。

**它不管、由别处管的情形。** §11.6「没有采用的做法」第 1 条的结论不变:它是逐点复核之外的补充,不能代替复核。下面这些情形换一个副本当领导者也没有用,各有专门的机制:

- 存活集闸门压住快照:etcd 读得到,换哪个副本来当都一样被压。闸门是有意的(不采纳大批节点同时消失的快照),看 `SceneManagerNodeViewHeld`。
- 探测读得到(只数条数)而全量同步一直不成功:两者读同一个前缀,读得到条数却取不全内容、或读到了却写不进 Redis,原因在 etcd 或 Redis 本身,不在这个副本。由 `SceneManagerLoadRefreshStalled` 与 `SceneManagerNodeViewHeld` 盯。注册表里有坏值时全量同步照常成功(镜像跳过坏值),是判死复核整份读失败,由 `SceneManagerRegistryRecheckFailing` 盯(§11.6「同批订正」)。
- 只有一个副本:让位之后没有人接任,即上面「取舍」里的「本 zone 没有领导者」。生产按两个副本部署(`deploy/k8s/manifests/go-svc/scene-manager.yaml` 的 `replicas: 2`),单副本只在开发环境。
- watch 静默停住而 etcd 读得到:由 `RequireLeader`、keepalive 与定期全量同步管(`infra-reconnect-overview.md` §4 R1)。
- 跟随者够不着 etcd:它本来就不是领导者,数据面仍在服务,它的判死决定靠复核(读不到不放行)。

**观测。**

- 指标:`scene_manager_leader_candidacy_suspended`(gauge,每副本一份,1 = 因读不到注册表而不参选)、`scene_manager_leader_candidacy_withdrawals_total`(收回参选的次数)。
- 日志 `[LeaderCandidacy]`,只在状态变化时打:开始或恢复参选一条 Info;收回参选一条 Error,带失联时长与最近一次读错;启动后读不到一条 Error。
- 告警(`deploy/k8s/scene-manager-alerts.yaml`):`SceneManagerLeaderCandidacySuspended`(warning,持续 2 分钟)、`SceneManagerLeaderCandidacyWithdrawn`(info,事件)。`SceneManagerLoadRefreshStalled` 的说明补了「全部副本都已退出选主」这一种原因。运维手册 `docs/ops/scene-node-role-split.md` §7 的告警表补了这三条(含下一条的 `SceneManagerRegistryViewStale`;后来又补了 `SceneManagerRegistryRecheckFailing`,见 §11.6「同批订正」),并订正了 `SceneManagerLoadRefreshStalled` 一行里过时的竞选间隔(10 秒 → 2 秒)。
- 同批补了 §11.6、§11.7 留着没加的告警 `SceneManagerRegistryViewStale`(`own_zone_gone_recheck_total{result="present"}`,warning)。这组序列在进程启动时按本 zone 预建为 0(`metrics.PrimeOwnZoneGoneRecheck`):`increase()` 看不到序列从不存在到 1 的第一次跳变,而 `present` 一个进程往往只出现一两次。

**单测**(`leader_candidacy_test.go`,**未运行**):

- 启动后没读到过不参选,只通报一次;读到了才参选。
- 恰好到上限不让位,超过才收回;收回时等选主器返回(锁已放)才算完;读不到期间不重复参选、不重复通报;读到后用新的 ctx 重新参选。
- 中间读到一次,计时重新开始。
- 进程退出时先收回参选再返回;选主器自己停了(`Stop`)之后不反复起参选。
- 接真的选主器与 miniredis:让位是主动放锁,不是等它过期;读到后重新当选。
- 取值之间的关系。

文件头列了六处变异(A~F)用来取修复前的红。

main 的接线没有 Go 单测盯着(改回 `go elector.Run(ctx, nil)` 之后上面的用例仍然全绿),用两样东西补:

- 文本契约测试 `tools/scripts/tests/scene_manager_leader_candidacy_alerts_contract.tests.ps1`(**未运行**,与仓库里其它告警契约测试同一写法,只读文本):main 经 `logic.RunLeaderCandidacy` 起停参选、不直接 `go elector.Run`;四条告警引用的指标名在 metrics 包里有定义并登记在 `register()`;`SceneManagerRegistryViewStale` 选的 `result` 取值和分组标签与 Go 常量逐字一致;`SceneManagerRegistryRecheckFailing` 对三个复核计数各只选出错的那一种,取值与标签名与 Go 常量逐字一致;预建序列的两张取值表列全了 scope / result 常量,main 在启动时调用了预建;告警名不重名。这些都是「写错了不报错、只会永远不响」的地方。
- 冒烟:断开领导者到 etcd 的网络(保留到 Redis 的),约 15 秒内它的 `scene_manager_is_leader` 变 0、`scene_manager_leader_candidacy_suspended` 变 1,另一个副本的 `is_leader` 变 1;恢复网络后它重新参选。

**竞选途中被叫停时放锁(2026-12-07,独立复核 `review-own-zone.json` 提示 3)。** 状态:**已落码,未编译、未测试,待 Gemini 验证**。

问题。参选循环收回参选靠取消 `Elector.Run` 的 ctx,取消可能恰好落在一次竞选的 SETNX 在途:

- go-redis 的 ctx 取消打断不了已经发出的命令。SETNX 可能已经写进去,客户端拿到的却只是「已取消」。旧代码按「没当选」处理、直接返回:写进去的值没人续期,也没人删,锁空占到 TTL(缺省 30 秒),这段时间本 zone 没有领导者。回包丢了、客户端重试用完(`MaxRetries` 缺省 3)是同一个结局。
- 同类:回「已存在」之后核对锁里是不是自己的值(R8,`infra-reconnect-overview.md` §4)这一步本身报错时,锁里也可能正是自己这一次的值,旧代码同样按「别人在任」处理。
- 查这段代码时另查出一处竞态:`Stop` 落在一次竞选途中,而这次竞选拿到了锁。`Stop` 只取消已经登记的领导者上下文,这一任当时还没登记,`Run` 照样当选。`whileLeader` 为 nil 时它要当到进程的 ctx 结束;滚动更新时,这个进程在退出途中当着领导者,退出之后锁空占到 TTL。

改法(`go/shared/leader/leader.go` 的 `Run`)。

1. 竞选结局不明(SETNX 报错,或回「已存在」之后的属主核对报错)时,先按属主校验放掉这次的值,再等下一次竞选或退出。释放用独立的 2 秒期限,不跟已取消的 ctx 走。值是这次竞选独有的(`id:随机串`),删不到别人的锁。获取失败之后清理自己可能写下的值,是 redsync 的做法。
2. 领导者上下文先登记、再宣告当选,登记与查 `stopped` 在同一把锁里。`Stop` 先置 `stopped`,再取已经登记的上下文。两边谁先进锁都一样:这一任要么被 `Stop` 取消,要么在登记时看到 `stopped`,看到就不上任,放锁后退出。

login 的 `pkg/locker` 有同样的问题(玩家锁、账号锁、建角锁和排队出队的选主都用它),同批修了;顺带修了登录的账号锁拿请求 ctx 释放的问题。见 `infra-reconnect-overview.md` §4.1 R8 的 12-07 补记。

没有采用的做法。

1. 下一次竞选沿用上一次的值,回「已存在」时核对就能认出来。没采用:本任期的自我降级与本地截止从这次 SETNX 的发出时刻(`campaignAt`)起算;认领上一次写进去的值,它在服务端的过期时间却按上一次写入算,起算点就不安全了。
2. 不清理,等 TTL。没采用:每次滚动更新、每次收回参选都可能撞上,一撞就是最长 30 秒没有领导者。
3. 竞选改用不自动重发的句柄。没采用:治不了取消落在在途的情形,取消之后命令照样可能执行。

单测(`go/shared/leader/leader_test.go`,**未运行**)。

- `TestCampaignWithUnknownOutcomeReleasesItsValueOnExit`:取消恰好落在 SETNX 在途、值已写入,退出前放掉。
- `TestCampaignWithUnknownOutcomeReleasesItsValueBeforeRetrying`:结局不明但还在参选,下一次竞选之前放掉,3 秒内当选,不用等 1 小时的 TTL。
- `TestStopDuringCampaignDoesNotServeAndReleasesTheLock`:`Stop` 落在 SETNX 在途,不上任、放锁、`Run` 退出。

替身存储加了「写入成功却回错误」与「SETNX 落定后回调」两个开关。各条注释写了对应的变异。`TestCampaignRecognizesOwnWriteAfterReplayedSetNX` 的注释原说「没修时要等一个竞选间隔(20 分钟)才再试」,与代码不符(竞选间隔缺省 2 秒,没修时失败是因为锁空占到 1 小时的 TTL),一并订正。

**残余(只剩修不了的边界,各写明为什么修不了、由什么兜住)。**

1. 让位到接任之间约 2 秒没有领导者,与每次滚动更新相同。修不了:换主必须先停后起,否则同一时刻会有两个领导者;间隔就是一个竞选间隔(`leader.DefaultRetryPeriod`,client-go 的标准值)。这 2 秒只是后台动作晚一拍,数据面不受影响,分线目录的 TTL 按优雅让位留了余量。
2. 探测成功只说明那一刻读得到,之后到 10 秒上限之内失联的副本仍在任。修不了:任何失联判定都要在「慢」与「断」之间留时间,10 秒是为了盖住 etcd 自己换主的几秒抖动(client-go 的 RenewDeadline)。这段时间的正确性由逐点复核保证(§11.6、§11.7),这里只影响视图错着的时长。

3. 竞选途中被叫停时的放锁可能扑空:Redis 仍不通时放不掉;取消时 SETNX 还在另一条连接上没执行,释放先到、扑空,之后 SETNX 才写入。修不了:客户端无从知道一条已经发出的命令还会不会执行。后果只是这把锁空占到 TTL(最长 30 秒没有领导者),不会出现两个领导者;与修复前的结局相同,只是从「每次撞上都会」变成了少见情形。

(原第 2 条「链路时好时坏的副本」已改成定案,见上面「没有采用的做法」第 6 条。)

**Java 版**(AGENTS §12):待办。Java 版 scene_manager 的选主存储与注册表存储是不是同样分在两处、有没有「够不着注册表仍在任」的同类情形,本次没有核对 Java 仓。已在 Java 仓 `PARITY.md` 同一节第 8 条登记待做(2026-12-05),留给 Java 批次确认后改成已对齐或标注不适用。


### 11.9 单节点崩溃后的锁定时间:同一台机器上的 C++ 节点撤销死进程留下的登记(2026-12-18,12-22 重做)

〔2026-12-25:已随 `9637643df` 入库,编译与单测在 CI 通过(提交 `1b3848507`);崩溃演练还没有做〕状态:C++ 代码与单测已写,**未编译、未运行,待 Gemini 验证**,命令见[事故报告](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) §6.3。Java 版待做。做法换过两次,前两版都没编译、没提交:12-18 的第一版按发现快照找同类节点,管不到战斗服;12-22 上午的第二版在端口占位里写「发布过」的标记,管不到「还没发布就崩」和「崩了没人重启」。换掉的理由见「没有采用的做法」。

**问题。** 进程死了,它在 etcd 的登记要等租约过期才消失。`NodeTTLSeconds` 写这一节时是 180 秒(`bin/etc/base_deploy_config.yaml`;2026-05 压测时从 60 调上来)。12-22 晚些时候又改回 60 秒,依据见本节末「租约改回 60 秒」;下面「改之前」的数字都按 180 秒算。这段时间里有两件事坏着:

1. **这台节点上的玩家进不去。** 重登被 18 暂拒,或被解析回死节点、gate 补发约 20 秒后放弃(缺口 G7),都收 3023。§11.5 的锁定时长因此是「租约 TTL + 20s」,login 替玩家等的 25 秒盖不住([location-release-binding.md](location-release-binding.md) §19.9)。
2. **重新拉起的进程起不来。** 端口要先在 etcd 占到 `/service/<IP>/port/<端口>` 才能监听,这把键还挂在死进程的租约上。预设端口的节点(K8s 里全部 C++ 节点;本机的战斗服,多区时还有 gate 与 scene)只能每秒重试一次,等到租约过期。
   - 本机日志里是常事(`bin/logs/cpp_nodes/`,`CAS rejected for /service/127.0.0.1/port/…`,时间是 UTC+8):12-10 战斗服等了 87 秒(23:16:03～23:17:30)和 54 秒;12-06 scene 等了 37 秒、gate 等了 82 秒;12-03 gate 等了 220 秒、scene 等了 177 秒,都没等到就被停掉了。
   - 战斗服在等的时候,这台上开不出新局,匹配服还会反复选中死实例;「原地址上应答的是另一个实例」这条证据([battle-instance-loss-early-abort.md](battle-instance-loss-early-abort.md) §4.2 的 E1)也要等新进程监听上才拿得到。

**证据:停止续约,而且端口没有人监听。** 两条同时成立,才说明登记它的进程已经不在了。

1. **停止续约**(`NodeAllocator::RenewalsStopped`)。活着的 C++ 节点每秒续约一次(`KeepaliveInterval`)。etcd 的 `LeaseTimeToLive` 给出一份租约续满是几秒、还剩几秒,两者之差就是上次续约到现在多久,超过 3 拍算停。剩余时间由 etcd 自己算,不用比较两台机器的时钟。
2. **端口没有人监听**(`NodeAllocator::IsLocalPortAvailable`)。节点抢到端口之后,隔一次 etcd 往返就开始监听,一直监听到进程结束。看的是占位记的 TCP 端口,不是 gRPC 端口:后者停机排空一开始就停听,那时进程还在存盘、补提交。

单看哪一条都会冤枉活着的进程,两条一起看就不会:

| 活着的进程处在什么情形 | 停止续约 | 端口没人监听 |
|---|---|---|
| 主循环卡住几秒、停在调试器里、到 etcd 的网络断了 | 是 | 否:监听由操作系统保持 |
| 刚抢到端口,还没开始监听 | 否 | 是 |
| 维护预备态:端口绑着,等提交了才监听 | 否 | Linux 上是(只绑不听,试绑看不出来) |
| 正常停机 | 不适用:先撤销自己的租约、后关监听(`CloseTransportOwnersInLoop` → `ReleaseLocalOwnersInLoop`),关的时候清单里已经没有它 | |

活着的进程要两条都占,只能是主循环恰好在「抢到端口」与「开始监听」之间卡住 3 秒以上。这一段只有一次 etcd 往返和建监听对象(`EtcdService::RegisterAsync` → `Node::StartRpcServer`),没有同步的重活。

**端口有没有人监听,靠试绑。** 给一个临时套接字绑通配地址,绑得上就是没人监听,试完就关。

- Linux 用 `SO_REUSEADDR`:只放过 TIME_WAIT,有套接字在监听照样失败。
- Windows 用 `SO_EXCLUSIVEADDRUSE`。12-22 在负责人的机器(Windows 11)上用真实套接字试过四种情形:

  | 端口的状态 | 不带选项 | `SO_REUSEADDR` | `SO_EXCLUSIVEADDRUSE` |
  |---|---|---|---|
  | 有进程监听通配地址 | 失败 | **绑得上** | 失败 |
  | 有进程只监听 127.0.0.1 | **绑得上** | **绑得上** | 失败 |
  | 进程被强杀,对端还没关连接 | 绑得上 | 绑得上 | 绑得上 |
  | 没人监听,只剩 TIME_WAIT 的旧连接 | 绑得上 | 绑得上 | 绑得上 |

  加粗的三格是误判成「没人监听」。只有独占绑定四种都判对。

**做法**(`node_allocator.cpp` `ReclaimDeadRegistrationsOnThisHost`):

1. 登记的 IP 不是本机的 IPv4 地址就什么都不做(`IsLocalAddress`:先核对是 IPv4 字面量,再在那个 IP 上试绑端口 0)。容器登记宿主机 IP、靠端口映射对外时就不是:在自己的网络命名空间里看端口,说明不了共用这个 IP 的别的容器。现有部署都不是这种(K8s 是 Pod IP,compose 每个容器一个 IP,本机是回环或局域网地址)。核对字面量是因为 muduo 的 `InetAddress` 遇到主机名会落成 0.0.0.0,不核对就总是绑得上。
2. 线性一致地读一次前缀 `/service/<IP>/port/`(`EtcdHelper::ReadPrefix`),拿到这台机器上全部 C++ 节点的端口占位,不分类型、不分 zone,跳过自己那条。
3. 逐条查租约(`EtcdHelper::QueryLease`)。还在续约的到此为止,**不去碰它的端口**:试绑会占住端口一瞬间,它要是正好要监听,在 Windows 上就会绑定失败、直接退出。
4. 停止续约的才试端口。没人监听就撤销那份租约(`RevokeLeaseAndCleanup`),打一行 WARN,写明租约号、上次续约是几秒前、端口、租约上挂着哪些键。发布键、节点号占位、端口占位挂在同一个租约上,一起删除,与租约到期完全相同。下游都是现成的:scene_manager 写 `death_at`、过 20 秒再入屏障、接管;player_locator 的 gate 清扫看到 gate 实例不在册;匹配服看到战斗服不在册。
5. 全程异步,不等结果。

**什么时候做。**

- **每次选端口之前**(`AcquireNodePort`),包括抢不到时每秒一次的重试。重新拉起的进程靠它拿回原来的端口。
- **节点起来之后每 5 秒一次**(`Node::StartNodeRegistrationHealthMonitor` 的 `deadRegistrationSweepTimer`)。崩溃之后没有人重新拉起时,由这台机器上别的 C++ 节点清掉。

**效果。**

| 情形 | 改之前 | 改之后 |
|---|---|---|
| 场景服崩溃,同一个 Pod 里容器原地重启,或本机重新拉起 | 玩家约 200 秒进不去 | 停止续约满 3 拍(约 4 秒)之后,新进程一选端口就撤,再加 20 秒屏障 |
| 场景服崩溃,没有人重新拉起,这台机器上还有别的 C++ 节点 | 玩家约 200 秒进不去 | 崩溃后 3～9 秒撤掉,再加 20 秒屏障 |
| 重新拉起的进程(scene、gate、battle,预设端口) | 最多等 180 秒才监听 | 约 1～2 秒;崩溃后马上就拉起的,约 4～5 秒 |
| 进程抢到端口之后、发布之前就崩了 | 预设端口空等 180 秒 | 同上一行 |
| 战斗服崩溃后重新拉起,那一局作废 | E1 要等新进程监听上,最多再晚 180 秒 | 监听上之后 30 秒复核就作废 |
| 整机重启后整服重启 | etcd 恢复后旧租约重新计时,各节点各等各的 | 第一个起来的 C++ 节点把这台机器上的旧登记一次清完 |
| 整台机器没了,又没有重启 | 玩家约 200 秒进不去 | 同机撤销帮不上,等租约过期:60 秒(同日改回,见本节末)+ 20 秒屏障,约 80～90 秒 |

再入屏障不变:它防的是「旧进程万一还在写」,与登记怎么消失无关。

**水平扩展。** 每个节点只看自己这台机器(一个 IP)的占位,与集群规模无关。没有集中的巡检者,不用选主,也没有本地状态,加机器不加别人的负担。

- K8s 的一个 Pod 里只有自己一条:每 5 秒一次小读,没有租约查询。读用只读 txn,不写 Raft 日志。
- 一台机器上放 N 个 C++ 节点时,租约查询是每 5 秒 N×(N−1) 次,本机开发 3 个节点就是 6 次。现有部署没有把几十个节点放在一台机器上的。真要那样放,改成每个节点只查清单里排在自己后面的那一个就是线性的(etcd 按键排序,各节点看到的次序相同),代价是连着崩几个时要好几轮才清完。

**安全论证。**

- 撤销只是让登记提前消失,效果与租约到期相同;判死、再入屏障、owner_epoch 与存档写权行一样都不少。
- 节点号复用得更快。崩溃节点的号原来至少隔 180 秒才会再发出去,现在几秒就可能被新进程拿到(正常停机一直是这样,它本来就先撤租约)。12-22 逐处核对过,没有一处拿这段间隔当保证,都按进程实例(UUID)区分新旧:
  - 存档:同一个 owner_epoch 换了进程,认领和存盘都回 `NOT_HOLDER`([player-save-direct-commit.md](player-save-direct-commit.md) §4);
  - 交接资格:同一代次、不同实例一律拒登(`kRegisterFenceLua`),scene_manager 凭它认出「持有者换了进程」,照样过完屏障再接管(`owner_replaced.go`);
  - 会话号由网关节点号拼成,同号网关重启后会再发出旧号:login 的登录态、scene 的入场栅栏、推送与踢线都带网关实例和登录代次([scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §14);
  - Kafka 定向命令必带 `target_instance_id`;战斗票据和提前作废的取证按战斗服实例;
  - 发号:C++ 节点 2026-09-08 起不用雪花 ID;scene_manager 的 `scene_id` 用自己的槽位租约(`go/shared/snowflakealloc`),与节点号无关。

  唯一拿「至少隔 180 秒」当过论据的是[存盘围栏的旧设计](db-write-fencing-mysql.md) §7.4,那套 2026-10-30 起已停用。
- 查完租约、撤销之前情况变了:租约号每次注册都是新的,撤的只会是查到「停止续约」的那一份,碰不到后来者。它已经过期或已被别人撤掉时,etcd 回「租约不在」,日志多一行 `LeaseRevoke failed`,没有别的影响;几个节点同时发现同一个死进程就是这样。
- etcd 换领导者时会把全部租约续满,「停止续约」晚几秒才看得出来,只会撤得晚,不会撤错。
- 这台机器到 etcd 的网络断过又恢复:各节点的租约都显得停了,但活着的都在监听,不撤。
- 真撤错了一个活进程(想不到路径,留作兜底分析):它下一次续约(1 秒一次)发现租约没了,保留原身份 1~2 秒内重注册,远短于 20 秒屏障,不会被接管;期间它的写被 owner_epoch 与存档写权行挡住,只丢不盖。

**顺带修的。** `IsLocalPortAvailable` 在 Windows 上原来用 `SO_REUSEADDR` 试绑,按上表,端口明明有别的程序在监听也判成可用,节点会和它同时监听一个端口,连接落到谁手里不一定。换成独占绑定后,选端口与认死进程用的是同一次试绑。Linux 上行为不变。

**没有采用的做法。**

| 做法 | 原因 |
|---|---|
| 按本节点的发现快照找同类、同 IP 的登记(12-18 第一版) | 战斗服不看同类(`kBattleDiscovery` 只有 Match),快照里永远没有别的战斗服,这条对它不起作用;快照可能还没加载完;只清得到同类 |
| 发布登记的 txn 顺带把端口占位的值改成发布键,「值非空、端口却空着」就是死进程(12-22 上午第二版) | 每个 C++ 节点注册都要走的那个 txn 要跟着改,写坏了谁都起不来;进程抢到端口、还没发布就崩时值是空的,认不出来;还要求每一条启动路径都「先监听、后发布」,维护预备态得对调顺序 |
| 开始监听时另写一次标记 | 每次启动多一次写,抢到端口与写标记之间仍有空档 |
| 占位里写进程号与启动时刻,按操作系统查进程在不在 | 容器里进程号总是 1,换了 PID 命名空间就对不上;Windows 与 Linux 要两套查法 |
| 只凭停止续约就撤,不看端口 | 等于把租约缩短到 3 秒:主循环卡一下就被撤登记 |
| 先试端口、空着的才查租约 | 能省掉大部分租约查询,但会去试正在启动的进程的端口,Windows 上可能让它绑定失败 |
| 端口没人监听、占位又超过 30 秒没发布就算死 | 维护预备态可以停很久才提交,Linux 上只绑不听看不出来,会被冤枉 |
| 先占住端口、再去 etcd 登记,这样「端口空着」一条就够 | Linux 上只绑不听的套接字与 TIME_WAIT 残留分不开;还要改每个节点的启动路径 |
| 启动时先用短租约,就绪后换长的 | 启动慢一点就丢租约,还要多管一份租约 |
| 随 1 秒一次的健康检查一起做 | 每个节点给 etcd 的请求翻一倍,最多早 4 秒 |
| 只在端口占位 CAS 冲突时撤销 | 只覆盖预设端口。本机单区是扫描端口,新进程换一个端口就起来了,旧登记照样挂到过期 |
| ~~把 `NodeTTLSeconds` 调短~~(同日晚些时候改判,已从 180 改回 60) | 原来写的理由是「2026-05 压测时开服洪峰里 keepalive 被挤掉、60 秒误判自杀才调到 180」。去翻当时的复盘,不是这么回事,见本节末「租约改回 60 秒」。它代替不了同机撤销:同机撤销管「机器还在」,几秒;租约管「整机没了」,一分钟 |
| scene_manager 从远处探测节点端口,连接被拒就判死 | 被拒说明不了进程不在:Windows 监听队列满、防火墙按 REJECT 配置时活进程也回 RST([battle-instance-loss-early-abort.md](battle-instance-loss-early-abort.md) §4.2 同一理由);还要另起巡检 |
| 容器入口脚本在子进程退出后替它撤销租约 | 镜像里要装 etcd 客户端、要知道租约号;OOM 时整个容器一起被杀,兜不住 |

**没有覆盖的。**

- Agones 部署(`-SceneOrchestrator agones`,可选):GameServer 是 `restartPolicy: Never`,崩溃后换新 Pod、新 IP,旧 IP 上不会再有进程。由 scene_manager 的领导者拿 GameServer 列表作证据撤销,见 §11.10。
- 整台机器没了(断电、宿主机失联),又没有重启:等租约过期(60 秒,见下面「租约改回 60 秒」)。这时没有更早的可靠证据,从外面分不清是机器没了还是网络断了,机器上的进程可能还在写。K8s 自己也要 40 秒以上才判宿主机失联,默认再过 5 分钟才删上面的 Pod,比租约过期还晚。

**租约改回 60 秒(2026-12-22 晚些时候补)。**

状态:配置、注释、守卫测试、脚本里的等待时长都已改,**未运行,待 Gemini 验证**(命令见[事故报告](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) §6.3)。〔2026-12-25:守卫测试在 CI 通过(提交 `1b3848507`);12-23 起本机一直用 60 秒租约运行,没有误判死的记录〕

- **为什么改**。同机撤销只在「这台机器还在」时有用。整台机器没了,没有人替它撤,只能等租约过期:180 秒加 20 秒屏障,上面的玩家 200 秒进不去,没有别的办法能更快。
- **当初调到 180 的理由站不住**。2026-05-24 写下的理由是「开服洪峰里续约应答晚到,60 秒误判自杀」。去翻[当时的复盘](../stress/stress-3zone-2026-05-23-postmortem.md) §B:从起服到被判失租 43 分钟,一条续约应答都没有,中途还重建过 etcd 容器。这不是应答晚到,是续约流断了再没重建。[grpc-muduo-transport.md](grpc-muduo-transport.md) §10.2 后来(2026-10-15)查实:旧传输的 watch 与续约流断一次就永久失效。这种情形租约多长都救不了,180 秒只是让它晚两分钟自杀。
- **那两样都早已改掉**。断流会重建(同文 §13.5);丢了租约改为保留身份重新注册,进程不退(2026-09-08)。
  - 本机日志里的证据:`bin/logs` 503 份 C++ 节点日志、477 次发租约,没有一次 `TTL=0`,也没有一次 `Lease deadline exceeded`。2026-12-17 etcd 停顿那次,三台节点的续约流各断两次、各重建两次,登记没丢。其中 210 份看得出启动过程,拿到租约之后主循环没有停过 30 秒以上。
  - 证据的局限:都是开发机、Debug 包、几名玩家,说明不了压测洪峰。
- **为什么是 60**:
  - 下限看半个租约:超过半个租约没有续约应答,场景服就进入「身份不确认」。一个 etcd 成员坏掉时,要在这之前换到好的成员上。容得下换两次连接要 23 秒(10 秒没有应答才换一次,[grpc-muduo-transport.md](grpc-muduo-transport.md) §13.10),半个租约取 30 秒。`tools/scripts/tests/k8s_deploy_contract.tests.ps1` 按代码里的常量与配置核对这条不等式,改哪一边超了界都会红。
  - 上限看玩家等多久:越短,整机没了之后回来得越快。
  - 60 秒也是 Go 服务的登记租约;Java 版节点是 15 秒。
- **没有别的数是从 180 推出来的**,逐个查过:再入屏障 20 秒、持有者租约 15 秒、交接冻结 70 秒都与它无关。发号槽位的隔离期(`go/shared/snowflakealloc`)按「租约最长 180 秒」推下界,租约变短只会更宽裕,那行注释不改。
- **效果**:整机没了,玩家约 80～90 秒后自动回来(原来约 200 秒,还要自己退出重进)。单个进程崩溃仍由同机撤销在几秒内处理,不受影响。
- **代价**:只和 etcd 断开 60～180 秒、其余网络都通的场景服,原来玩家察觉不到,现在会被断开、等它连回来。一个 etcd 成员坏掉已经不会造成这种情形(§13.10),剩下的是「这台机器到全部 etcd 成员都不通,到 gate、Redis、TiDB 却都通」,很少见;真发生时进度不丢([scene-node-loss-player-recovery.md](scene-node-loss-player-recovery.md) §5.2)。
- **没有采用的做法**:
  - 保持 180 秒:整机没了的 200 秒就一直留着。
  - 降到 15 秒,和 Java 版一样:半个租约 7.5 秒。etcd 正常换一次 leader,成员自己最多等 7 秒才答复续约,全部场景服会一起进入「身份不确认」。
  - 续约挪到独立线程,主循环卡住也能续:新线程要先经负责人确认(AGENTS §9);而且主循环卡死的进程本来就不该被当成活的。
  - 由 scene_manager 问 K8s 宿主机还在不在:K8s 自己要 40 秒以上才判失联,比 60 秒快不了多少,还要多一份权限。
- **以后要改它**:先看压测日志里有没有 `Lease keepalive returned TTL=0` 与 `Lease deadline exceeded`。有,先查续约为什么没有应答,不要直接把租约调长:这次就是凭一句没核对过的理由多背了 7 个月。

**玩家怎么回来。** 本节只让登记消失得早。登记消失之后,gate 关掉没有去处的连接、客户端自动重连、login 替玩家等屏障,见 [scene-node-loss-player-recovery.md](scene-node-loss-player-recovery.md)(2026-12-22)。

**测试**(`cpp/tests/cross_zone_test/discovery_set_test.cpp`):

- `RenewalsStoppedOnlyAfterMoreThanThreeMissedBeats`:少 3 秒不算停,少 4 秒算;续约间隔配得大,门槛跟着大;租约被续长、马上到期、已经不在都不算。
- `LocalPortIsUnavailableWhileSomethingListensOnIt`:真实套接字,只监听回环地址时也判成有人监听,关掉后可用。
- `OnlyAddressesOfThisHostAreLocal`:回环地址是本机的;文档专用地址、主机名不是。
- 从读清单到撤销的整条链要真 etcd 与两个进程,只能冒烟(事故报告 §6.3 冒烟四)。

### 11.10 Agones 部署下单节点崩溃后的锁定时间:领导者拿 GameServer 列表作证据撤销旧登记(2026-12-19)

〔2026-12-25:Go 的编译与单测、部署契约测试在 CI 通过(提交 `1b3848507`);Agones 部署上的演练还没有做〕状态:Go 代码、单测、部署脚本、告警与契约测试已写(告警及其契约 2026-12-21 补),**未编译、未运行,待 Gemini 验证**,命令见[事故报告](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) §6.3。Java 版待做(Java 仓 `PARITY.md` 末尾已登记)。

**问题。** §11.9 靠同一 IP 上的 C++ 进程撤销旧登记。Agones 部署(`-SceneOrchestrator agones`,可选开启)碰不到这种情形:scene 进程是 GameServer,`restartPolicy: Never`,崩溃后 Agones 把它判 Unhealthy、删掉,Fleet 另起一台,新 Pod、新 IP,旧 IP 上不会再有进程。旧登记挂到租约过期(`NodeTTLSeconds`,写这一节时 180 秒)才消失,再加 20 秒再入屏障,它上面的玩家约 200 秒进不去(2026-12-22 租约改回 60 秒之后约 80～90 秒,见「时间」),login 替玩家等的 25 秒盖不住,收 3023(§11.9「问题」)。

**现有的对账循环覆盖不了,也不该挂在它上面。**

- `StartAgonesReconcile`(`agones_reconcile.go`)只在 `Agones.Enabled` 时起(`AgonesEnabled`),部署脚本只在 `-AgonesHighDensity` 时写 `Enabled`(`Test-SceneManagerAgonesEnabled`)。只开 agones 编排、不接管容量的部署,scene_manager 的 ConfigMap 里原本没有 Agones 段,Pod 也没有能调 Agones API 的身份。
- 对账比的是 rooms 条目与 Redis 名额记录,与登记无关;关掉对账(`ReconcileIntervalSeconds<=0`)时撤销不该跟着停。

所以另起一个循环、另设开关 `Agones.RevokeGoneGameServerRegistrations`(默认 false),与 `Enabled` 无关:

- 部署脚本在 `-SceneOrchestrator agones` 时一律写 true,高密度与否都是(`Test-SceneManagerReadsGameServers`),并给 Pod 注入 `serviceAccountName: scene-manager`。接管容量时权限用原来的 `scene-manager-agones-rbac.yaml`;不接管时用 `scene-manager-gameserver-reader-rbac.yaml`,只能 list GameServer。两份的对象同名,切换模式时整份覆盖;离开 Agones 模式时照旧删掉。
- main 在 `Enabled || RevokeGoneGameServerRegistrations` 时构造 K8s 客户端,构造失败 panic:开关开着却静默不撤,每次 scene 崩溃都退回等租约过期,而且没人知道这条路没在工作。
- Deployment 部署与本机开发不开,靠 §11.9。

**证据:本 zone 的 GameServer 列表里已没有任何一台的 PodIP 等于登记的 IP。**

- K8s 里场景节点登记的 IP 就是 Pod IP(RPC 与 gRPC 端点都填 `POD_IP`)。GameServer `status.addresses` 里 `type: PodIP` 那一条是它的 Pod IP(`k8s_allocator.go` 的 `podIPFromAddresses`)。
- GameServer 带 Agones 的 finalizer:删 GameServer 时 Agones 先删它的 Pod,Pod 对象没了才放掉 finalizer,GameServer 才从列表里消失。Pod 对象是优雅删除的:kubelet 确认容器都已停止才删掉它。所以一份完整的列表里没有这台,就说明它的进程已经停了。这是编排器给出的事实,不是按超时推测。
- 例外只有强制删除:`kubectl delete pod --force --grace-period=0` 和删 Node 对象,Pod 对象先没了、进程可能还在跑。运维禁止对 scene 这样删(`deploy/k8s/AGENTS.md`),与 battle 的 E3 同一约定([battle-instance-loss-early-abort.md](battle-instance-loss-early-abort.md) §4.2、§4.7)。真发生了,后果也只是下面「安全论证」里的误撤。

一份列表只有在 API 明确答全了时才当证据(`gameServerPodIPs`),否则这一轮判不了,什么都不改,已有的观察也不清零:

| 列表的样子 | 结论(`scene_manager_agones_gameserver_evidence_total` 的 `result`) | 为什么 |
|---|---|---|
| 请求失败(含 403、超时) | `list_failed` | 没有答复 |
| 带续页令牌回来 | `list_failed`(`ListGameServerRooms` 按失败回) | 只给了一部分,没列出的会被当成不在 |
| 列表为空 | `empty` | 整个 Fleet 被删、命名空间或标签配错都长这样,不能当成「所有节点都不在」 |
| 任何一台缺 PodIP | `missing_pod_ip` | 那一台的进程可能正是某条登记,看不到它的 IP 就说不出那条登记不在 |
| 以上都不是 | `complete` | 只有这一种拿来判 |

按 zone 选 GameServer 用标签 `mmorpg.io/zone-id=<zone id>`(`agones.ZoneIDLabelKey`)。LIST 不带 `resourceVersion`,API Server 按一致读作答,与 etcd 此刻的状态一致(为什么不读缓存见「没有采用的做法」)。

**做法**(`go/scene_manager/internal/logic/agones_gone_registration.go`,本 zone 的领导者每 10 秒一轮):

1. 列本 zone 的 GameServer,判这份列表能不能当证据(上表)。判不了就结束这一轮。
2. 取镜像(`knownNodes`)里本 zone 的登记。一条登记的身份是 etcd 键、创建修订号、实例号(`nodeUuid`)、IP 四样都相同:键删了再建(重新注册)换创建修订号,就是另一条。IP 拿不准(RPC 与 gRPC 端点都填了却不相同,或都没填)的跳过。
3. 登记的 IP 在列表里:记为「还在」,之前的「已不在」观察清零。
4. 登记的 IP 不在列表里:
   - 从没在完整列表里见过它:不碰。它不归 Agones 管(本机进程、别的命名空间),或者刚注册还没赶上一轮列表。
   - 上一份完整列表里它还在:记下第一次「已不在」的时刻(拿到答复之后的时刻)。
   - 已经记过:这一轮发出请求的时刻距第一次「已不在」不满 30 秒就等;满了就读回 etcd 再撤(下一步)。两个时刻夹住 API 作答的时刻,所以两次答复之间的真实间隔一定不短于 30 秒。
5. 撤销之前向 etcd 线性一致地读回这条登记(`revokeIfStillRegistered`):键还在、还是观察到的那一条(创建修订号、zone、实例号、IP 都对得上)、挂着租约,才按读到的租约号 `Revoke`。键不在、对不上、没有租约就不撤,也不再跟踪;etcd 调用失败则保留观察,下一轮重试。撤销回「租约不在」(别人已撤或已过期)按已经没了算,不重试。
6. 之后的事都是现成的,与租约到期完全相同:租约上的发布键、端口占位、节点号占位一起删除 → watch DELETE → `death_at` → 20 秒再入屏障 → 接管。

**水平扩展与领导权(2026-12-22 补写)。**

- scene_manager 一个进程只编排一个 zone(`orchestratedZones`)。同一个 zone 起几个副本,也只有这个 zone 的领导者跑这条路,跟随者不列、不撤。加副本不增加这条路的负担;加 zone 就是多一套 scene_manager,各列各的命名空间,互不相干。
- 对 K8s API 的负担:每个 zone 每 10 秒一次 LIST,限在本命名空间、带标签选择器,答复里只有本 zone 的 GameServer(几十台的量级),与玩家数无关。高密度 zone 另有对账每 60 秒一次 LIST(`ReconcileIntervalSeconds`),两者不合用(见「没有采用的做法」)。对 etcd 的负担:只在复核满了时一次读回、一次撤销,也就是每次 scene 崩溃一两次调用。
- 观察只放在领导者的内存里,不写 Redis 或 etcd,也不在副本之间同步。丢了观察只会撤得慢(退回等租约过期),不会撤错,所以不值得持久化。代价:换领导者之前已经崩溃的那几台,新领导者从没在列表里见过,不碰,等租约过期(「边界」第 1 条);换任之后的崩溃照常。
- 哪一拍发现自己不在任就清掉全部观察,接任后从头观察:隔了一段不在任的时间,宁可等租约过期,也不接着用那之前的观察。两拍之间丢了又拿回领导权(不到 10 秒,没赶上哪一拍不在任)的,观察不清:观察本来就只在每一拍取,两拍之间谁在任都不改变下一拍的列表答复,与一直在任时一样可靠;撤销之前还要线性一致地读回。(2026-12-19 的写法是「不拿自己上一任期里的旧观察撤销」,比代码保证的多,2026-12-22 改成现在的说法,代码注释同步。)

**时间。** 崩溃后 GameServer 消失(Agones 判 Unhealthy、删 Pod,通常几秒;Pod 里其余容器退出慢时更久)→ 下一轮列表看到不在(0~10 秒)→ 复核约 40 秒(节拍 10 秒,两次答复的间隔要严格不短于 30 秒,第 30 秒那一轮还差一次请求的耗时,落到第 40 秒)→ 撤销 → 20 秒屏障。锁定约 65~75 秒。

- 写这一节时租约是 180 秒,不走这条路要锁约 200 秒,缩到三分之一左右。**2026-12-22 租约改回 60 秒(§11.9),不走这条路约 80～90 秒,它只再快 5～20 秒。**
- 仍然保留:代码、权限和告警都已就位,平时的开销是每个 zone 每 10 秒一次小 LIST;以后压测数据要是逼着把租约调长,这条路不受影响。
- 没有顺手把 30 秒的复核也缩短:误撤一个活着的进程,它要 1~2 秒后才重新注册,这中间它的节点号可能被一个正在启动的进程拿走,它就得疏散退出。为快十几秒不值得。
- 玩家不用自己重登(2026-12-22 起):登记一撤,gate 3 秒后关掉连接、客户端自动重连,之后的 20 秒屏障 login 的 25 秒盖得住([scene-node-loss-player-recovery.md](scene-node-loss-player-recovery.md))。

**安全论证。**

- 撤销只是让登记提前消失,效果与租约到期相同;判死、再入屏障、owner_epoch 与存档写权行一样都不少。
- 证据的强度:GameServer 不在 ⇒ Pod 对象已删 ⇒ 容器已停,只有强制删除例外。两次相隔不少于 30 秒的观察再挡一层一次性的异常(Agones 控制器异常、有人临时改了标签让它掉出选择器)。
- 误撤一个活进程(强制删除、标签被改成别的 zone、Agones 异常):它下一次续约(1 秒一次)拿到 TTL<=0,保留原身份重新注册(`RequestReRegistration`,节点号不变),1~2 秒回来,远短于 20 秒屏障,不会被接管;只是 scene_manager 看到一次删除又出现。屏障期间它的写被 owner_epoch 与存档写权行挡住,只丢不盖。
- 同一个原因至多误撤一次:重新注册之后是另一条登记(创建修订号变了),要先在一份完整列表里出现过才可能再被撤。它的 GameServer 如果确实已不在列表里,它永远不会「出现过」,这条路不再碰它,回到等租约过期。
- 读回之后才撤,撤的是读回时那条登记挂的租约。读回与撤销之间进程失租后重新注册了,新登记挂的是新租约,撤销旧租约号只会回「租约不在」,伤不到它。
- 只在本 zone 的领导者上做。`isLeader` 可能稍旧(两个副本短暂都以为自己在任),但每次撤销都按对象条件(读回的修订号与租约号)、幂等:两边各撤一次,后到的回「租约不在」。
- IP 被复用:旧 IP 分给了新的 scene Pod,这条旧登记在列表里又「还在」,这里不撤;新 Pod 上的进程启动时按 §11.9 撤掉同 IP 的旧登记。旧 IP 分给了别的工作负载(不是 GameServer),旧登记照常被这里撤掉,这正是要的结果。

**边界(没有覆盖的,都退回原来的等租约过期,不比改之前差)。**

- GameServer 在领导者第一次列出它之前就没了:scene_manager 刚接任或刚重启时正好有 scene 崩溃,那条登记从没被见过,不碰。
- 列表判不了的整段时间(上表):RBAC 缺权限、Fleet 整个被删、扩容时有 GameServer 调度不上一直没有 PodIP、老版本 Agones 不报 `status.addresses`。缺 PodIP 这一条按整个 zone 判不了,是有意的偏保守。
- 节点失联(kubelet 联系不上):Pod 卡在 Terminating 或 Unknown,GameServer 不消失,判不了。
- 登记没挂租约:不撤,打 Error(正常不会出现,C++ 侧总是带租约注册)。
- 崩溃发生在发布登记之前:不在镜像里,等租约过期。那时它上面没有玩家,新 Pod 换了 IP,也不抢它占的端口。

**没有采用的做法。**

| 做法 | 原因 |
|---|---|
| scene_manager 探测节点端口,连接被拒就判死 | 被拒说明不了进程不在:Windows 监听队列满、防火墙按 REJECT 配置时活进程也回 RST(§11.9 同一理由,[battle-instance-loss-early-abort.md](battle-instance-loss-early-abort.md) §4.2);Agones 下 Pod 删了以后连的是一个不存在的 IP,只会超时,更说明不了什么 |
| ~~把 `NodeTTLSeconds` 调短~~(2026-12-22 改判,已改回 60,§11.9) | 与本节不冲突:两条路谁先到谁生效 |
| 按 IP 列 Pod(battle 的 E3 那样),不列 GameServer | 要多给 pods 的 list 权限、每条可疑登记一次请求,还要自己判 Pod 阶段(Terminating、Unknown 算存活)。GameServer 列表是编排器自己的账本,一次 LIST 覆盖全 zone,不接管容量时也只要 list 一种资源;GameServer 不在由 finalizer 保证 Pod 已删。代价是老版本 Agones 不报 PodIP 时这条路不生效,Pod 列表没有这个问题;本仓在用的 Agones 1.58 报 |
| 只看一次「已不在」就撤 | 任务要求与 battle 的复核一致;一次性的异常不应该就撤 |
| 用 watch 或 informer 代替每 10 秒一次 LIST | 要处理断线、重列与缓存同步,换来的只是早几秒;一次 LIST 的结论自带完整性检查(没有续页、每台都有 PodIP),判不了就不改 |
| 不要求「先见过」,IP 不在任何 GameServer 上就撤 | 会撤到不归 Agones 管的登记:本机开发、别的命名空间、Deployment 与 Agones 混跑、刚注册还没赶上一轮列表的 |
| 按 GameServer 名字或 UID 对登记 | 登记内容(NodeInfo)里没有 Pod 或 GameServer 名字,要改 C++ 注册内容;Pod IP 在 Pod 存活期间唯一,够用 |
| 只删发布键(带条件的 Txn),不撤租约 | 端口占位、节点号占位挂在同一个租约上,只删发布键会留下它们直到过期;撤租约与到期效果完全一致,下游不用区分 |
| 间隔与复核时长做成配置 | 先按标准值定,演练出依据再开配置;配得比屏障还长就失去意义 |
| ~~新增告警~~(2026-12-21 改判,已补,见「观测」) | 原理由:判不了时退回原来的等租约,不比改之前差,看计数与 Error 日志就够。改判的原因见「观测」 |
| 撤销结果另配告警(`agones_gone_registration_revokes_total{result="error"}`) | 那是 etcd 读不到或撤不掉,etcd 自己的告警(`deploy/k8s/etcd-alerts.yaml`)先响;每次失败下一轮重试,一直失败也只是退回等租约。证据不可用不同:多半是配置错了(权限、标签、命名空间),不会自己好,所以只有它单独告警 |
| 告警按「`complete` 长期为 0」判(`absent()` 或 `== 0`) | 撤销开关没开的部署根本没有这个序列,`absent()` 会误报;按 zone 判还得先知道有哪些 zone。按「判不了的轮次在涨、同一时段一次能用的都没有」判,只在真跑着这条路的 zone 上响 |
| LIST 带 `resourceVersion="0"` 读 API Server 的缓存,省负担(2026-12-22 补记) | 缓存可以任意落后,几台 API Server 落后得不一样,上一份里列出过的 GameServer 可能在下一份里不见,活节点会被当成已不在。一致读的代价是每 10 秒一次、几十台对象,不用省。`ListGameServerRooms` 里有同样的注释 |
| 观察写进 Redis 或 etcd,换领导者时新领导者接着用(2026-12-22 补记) | 只为「换任与 scene 崩溃撞在同一分钟」那一次少等两分钟左右,要多维护一份持久状态,新领导者还得信前任的观察(前任可能是已经失去领导权、自己还没察觉的旧进程)。丢了观察只会撤得慢,不会撤错 |
| 按选主任期(锁里的令牌)清观察,两拍之间换过任也清(2026-12-22 补记) | 观察只在每一拍取,两拍之间谁在任都不改变下一拍的答复,清了不会更可靠,只会多等一轮复核 |
| 与高密度的对账共用一份列表(2026-12-22 补记) | 两个循环的开关、节拍、判定各自独立(关掉对账时撤销照跑,见本节开头);合用要把两套「这份列表能不能用」的判定揉在一起。省下的只是每 10 秒一次、几十台对象的 LIST |

**顺带修的(同一条证据链上查出来的)。**

1. 按 zone 选 GameServer 的标签键:Fleet 与 GameServer 模板上 `mmorpg.io/zone` 写的是 zone **名字**,zone id 在 `mmorpg.io/zone-id`(`k8s_deploy.ps1` 的 `New-SceneFleetYaml`);Go 侧分配与对账却用 `mmorpg.io/zone=<zone id>` 选,真实部署里一台都选不中。改成按 `agones.ZoneIDLabelKey`(`mmorpg.io/zone-id`)选。
2. `ListGameServerRooms` 带着续页令牌回来时整份按失败回(以前当成全量,对账会把没列出的当成不存在)。
3. 高密度的 RBAC 少了 `gameservers` 的 `update`:rooms 条目的增删是对 GameServer 本身的 update(CRD 没有 status 子资源,`k8s_allocator.go` 里 Update 的注释),Role 却只给了 get、list 和一条用不上的 `gameservers/status`,真实集群里 rooms 写入会 403。补上 `update`,删掉 `gameservers/status` 那条。

**观测。**

- 指标:`scene_manager_agones_gameserver_evidence_total{zone_id,result}`(每轮一次,`result` 见上表);`scene_manager_agones_gone_registration_revokes_total{zone_id,result}`(复核满了之后的每次尝试:`revoked` 已撤销、`gone` 读回时已不在或租约已不在、`changed` 读回的不是观察到的那一条、`no_lease` 没挂租约、`error` etcd 调用失败,下一轮重试)。
- 日志 `[AgonesGoneRegistration]`:列表结论变化时一条(能用 Info,不能用 Error,带 `result` 与错误);每次撤销一条 Info(zone、节点号、实例号、IP、键、租约号);读回对不上一条 Info;etcd 失败与没有租约各一条 Error。
- 告警 `SceneManagerAgonesGameServerEvidenceUnusable`(warning,`deploy/k8s/scene-manager-alerts.yaml` 的 `scene-manager.node-role-split` 组,2026-12-21 补):某个 zone 在 5 分钟窗口里有判不了的轮次、却一次 `complete` 都没有,持续 10 分钟就响(也就是约 15 分钟一份能用的列表都没有),按 `result` 分开报;description 按 `result` 写了排查步骤(`list_failed` 查身份与 Role,`empty` 查标签与命名空间,`missing_pod_ip` 查调度不上的 GameServer)。偶尔一轮判不了不响。序列不预建:判不了时每 10 秒涨一次,第一次跳变之后的增量看得到;撤销开关没开的部署没有这个序列,不会响。
  - 为什么补(2026-12-21 改判):起初把它列在「没有采用的做法」里,理由是判不了时不比改之前差。但这条路在真实集群里会**静默失效**:本节「顺带修的」第 1、3 条(选择器标签键、RBAC 动词)正是这一类,改之前真实部署里一直判不了,也没有任何信号。日志没有人盯着翻,不告警就只能等哪天有人追查「崩溃后为什么还是锁 200 秒」才发现。
  - severity 用 warning:判不了只会撤得慢,不会撤错,不值得半夜叫人。

**测试。**

- Go 单测(**未运行**):`go/scene_manager/internal/logic/agones_gone_registration_test.go`。GameServer 列表走真的 `agones.K8sAllocator`,底下是 client-go 的 dynamic fake;etcd 用替身,撤销租约时与真 etcd 一样把挂在它上面的键一起删。
  - 两次相隔 30 秒的「已不在」才撤,29 秒不撤;只撤那一条,别的登记不动;撤完不再读回。
  - 判不了的列表(请求失败、带续页、空列表、有一台没有 PodIP)一条都不撤;判不了的轮次既不清零也不计数。
  - 从没在列表里见过的登记不碰;中途又出现的从头算;复核按两次答复之间的间隔算(请求慢 5 秒时晚 5 秒撤)。
  - 读回时已删除、已重新注册(修订号变了)、实例号或 IP 变了、没有租约:都不撤,也不再读。
  - etcd 读回或撤销失败下一轮重试;撤销回「租约不在」不重试;跟随者清掉观察。
  - `registrationPodIP` 的取值表。
- `go/scene_manager/internal/agones/k8s_allocator_test.go`(**未运行**):按 zone-id 只列本 zone 的 GameServer;带续页令牌的答复判失败;分配请求的选择器用 zone-id、不再用 `mmorpg.io/zone`。
- 部署契约测试 `tools/scripts/tests/k8s_deploy_contract.tests.ps1`(**未运行**):高密度时 ConfigMap 写撤销开关、Role 给 `gameservers` 的 update;不接管容量时 ConfigMap 只写撤销开关(不写 Enabled 等三项)、Pod 用 `scene-manager` 身份、Role 只能 list GameServer 且先于 Deployment apply;scene 的 GameServer 模板带 `mmorpg.io/zone-id: "<ZoneId>"`,与 Go 常量同名;默认编排不写 Agones 段、不挂身份。
- 告警契约测试 `tools/scripts/tests/scene_manager_agones_gone_registration_contract.tests.ps1`(**未运行**,2026-12-21):告警在 `scene-manager.node-role-split` 组里且 severity、summary、description、runbook_url、for 齐全;引用的指标由 metrics 包定义并登记在 `register()` 里,标签名与 `result` 取值与 Go 常量逐字一致,description 的处置覆盖每一种判不了的取值;部署脚本写的配置键与 `AgonesConfig` 的字段同名、缺省关;main 在开关开着时构造客户端并起撤销循环,不只在接管容量时起(这条接线没有 Go 单测盯着);告警名在 `deploy/k8s` 的告警文件里不重名。CI(`.github/workflows/deploy-config-tests.yml`)的触发路径补了契约测试直接读的三份 Go 源码(`scene_manager_service.go`、`internal/config/config.go`、`internal/agones/k8s_allocator.go`):以前只改这几份不触发契约测试,删掉接线、改了配置键或标签键要等下一次碰到 `tools/scripts/**` 的推送才红。
- 冒烟(要 Agones 集群,**未做**):杀掉一台在服务的 scene 进程,看领导者约 50 秒内撤销、玩家约 70 秒后能重进;平时证据计数只涨 `complete`。高密度 zone 另看 rooms 写入不再 403。

单测、契约测试与冒烟的命令只写在[事故报告](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) §6.3(与 §11.9 同一处)。

## 12. 交接收尾(2026-09-20):终审存活项的落码与已知限制

上一会话(另一台机器)终审后额度用尽,本节由接手会话补完。做法:先按上一会话留下的条目在本机代码上逐条复核,再跑一轮只读审计(Go / C++ 各一路,每条发现派一名反驳者沿代码走通失败时序,9 条里 8 条存活、其中 5 条被下调严重度),然后只落码**不需要改协议、改动面小、能配单测**的三处,其余写成已知限制。**本节所有代码未编译、未跑测试**(AGENTS §10.1)。

### 12.1 本轮落码

| 项 | 问题 | 改动 |
|---|---|---|
| A. handoff 标记撤回不再只靠 TTL | `FinishExitAfterPersist` 的"退出优先"分支与 `AbortTravelHandoff` 撤回标记用的是被 `redis->connected()` 守着的空回调 DEL:Redis 抖动时静默跳过,标记带着当前 epoch 残活 300s。**复核后的准确触发面**:① 断线退出后 30s 租约内重连回同一节点(同落点不铸造,epoch 仍是 E),之后 300s 内第一次跨节点换图凭旧标记免存盘过门 → 回档;② 更糟的在线变体——`AbortTravelHandoff` 的 DEL 被跳过后玩家就地解冻继续玩,不用重登就能命中。正常登出 / 租约到期后重登**不**受影响(location 已清,首次落点必铸新 epoch,旧标记自然失配) | 新增纯头文件 `handoff_mark_withdraw.h`(待撤回表);撤回点走 `WithdrawHandoffMark`:先登记后发命令,同时检查 `connected()` 与 `command()` 返回值,只有整数应答才销账;`RedisSystem` 的 1s 定时器按条目自己的 5s 间隔重试(*2026-11-11 起不再挂重连回调,R14*);**条目没有截止,表不设上限、不拒收也不淘汰,重试到确认为止**;未确认期间 `IsSceneChangeBusy` 对该玩家返回 true。计数 `withdraw_deferred` 进 `[TravelHandoff]` 汇总行(`withdraw_expired` 这个 key 保留位置,恒为 0)。单测 `cross_zone_test` 的 `HandoffMarkWithdrawQueue.*`(现 8 个)。<br>**沿革**:① 09-20 落码时撤回点是"退出优先"与 `AbortTravelHandoff` 两类,脚本是按标记原文的条件删除,截止时刻 = 单调时钟上的"标记 TTL + 5s",到期放弃并计 `withdraw_expired`;`markEpoch` 只在 SET 派发成功后才写、SET 收到 ERROR 应答时清零,保证"确定没写的标记"不登记。② 10-23(交接资格撤销严格化,§13.10 第 4 条)起脚本换成资格撤销脚本 `kRevokeFenceLua`:资格转 R,标记的毫秒戳是本次的才一并删;条目不再因标记 TTL 到期放弃;在线的 `AbortTravelHandoff` 改走自己的撤销、确认之前保持冻结,这张表只剩"退出优先"两处在用,有原 H 就登记(标记没写出也要撤资格,挡住还在路上的发布命令)。③ 11-11 去掉 4096 条上限:满表时新撤回既不登记也不发送,没有日志也没有计数。玩家回到本节点的主路径不受影响 —— 10-23 起任何入场(重新载入或接回原实体)都先过入场登记 `kRegisterFenceLua`,原子删掉继承标记、换掉资格原件,待撤回表与 `IsSceneChangeBusy` 是它上面的第二道。丢掉撤回留下的是本节点之外的两个口子:scene_manager 可能凭旧标记放行一次不经本节点的跨节点落点(例如重登时原场景回落到别的节点),早于本节点的退出存盘收敛;标记还没写出时,还在路上的发布命令不再被 CAS 拒掉。能撤销的只有撤回这段脚本(资格写成 R 与删标记同在其中),scene_manager 的换手门只比标记、不看资格,go/db 只按归属代次拒旧写,所以不许丢条目。内存有自然上界(条目只在"交接在途时退出"时产生,Redis 不通时新玩家登记不进来,有条目的玩家在本节点发不出新的换图与传送)。④ 11-12 撤回登记处一次校验三份资格原件(写坏的按构造不可达:报 ERROR、不登记,旧资格与标记留给下一次入场登记清掉);发送函数里原件解析不过就静默返回的一处去掉 |
| B. 未映射玩家跨 zone 传送会把访客存盘写进目标 zone 的库(审计 GO-1,违反 §6 不变量 2) | `resolveHomeZone` 把"未映射 / 映射为 0"一律当首登、回落 `GateZoneId`;第二条腿的 gate zone 就是目标 zone,第一条腿完全不查归属。全程只有一条 INFO | 第一条腿(`leavingZone` 为真)在过门、铸 epoch、写等待落点**之前**先查归属,未映射 / 查询失败 → 20,源 scene 据此解冻回 tip;第二条腿(`awaitingPlacement`)未映射同样回 20(纵深防御)。"未映射 = 首登"只保留给无位置记录的首次落点与同 zone 已有位置的换图。新 reason `home_zone_unmapped_travel` + 告警 `SceneManagerHomeZoneUnmappedTravel`。单测 7 组 |
| C. gate 对"同 scene_id、不同节点"的路由不转发进场(审计 CPP-1) | `ApplyRoute` 只按 `pendingEnterGsType` 与 scene_id 是否变化决定转发;world rebalance 迁频道沿用原 scene_id,规划与执行之间的竞态下玩家会落到"会话指向新节点、新旧节点上都没有实体",只能重登 | `RebindSceneNode` 把"比较旧指向 + 覆盖新指向"收进一个函数并返回 `SceneNodeChange`;节点变了也以 `enterType=0` 转发。旧指向无效(节点被摘除过)一律算换了节点。单测 `SceneRouteEntry` 共 16 个。*2026-09-28(CPP-2,§13.3,未编译):生产路径改为 `CompareSceneNode` + `AttemptPendingSceneEntry`,转发成功后才提交指向;`RebindSceneNode` 只留给已有用例钉住原语语义;`SceneRouteEntry` 现 17 个* |
| D. 告警与指标 | `SceneManagerEnterSceneRejectedSpike` 钉在无人发射的 `reason="scene_gone"`,恒空且 Prometheus 不报错;**另查出两条 critical 的 `*PoolEmpty` 同样恒空**(`nodes_by_role` 这个 gauge 从不发布 0 值,`== 0` 永远匹配不到,两条 pager 从未响过) | 按真实发射的 reason 拆成 5 条告警;`PoolEmpty` 改成 `count … unless on (zone_id) count …`;恢复 destroy-while-entering 分支的 `scene_gone` 发射点并配回原告警;`metrics.go` 的 Help / 注释与发射点对齐。现共 17 条规则,**未经 promtool 校验**。*2026-09-28(§13.4,未编译):问题列"`nodes_by_role` 从不发布 0 值"说的是当时的状况。现在 `metrics.SetNodesByRole(counts, expectedZones)` 为有节点的 zone 与本实例 `ZoneId` 的四种角色补 0;两条 `PoolEmpty` 在 `count … unless on (zone_id) count …` 之外追加了 `or on (zone_id) (sum by (zone_id) (scene_manager_nodes_by_role) == 0)` 整 zone 全灭分支。规则数:§12.5.6 后 18 条,§13.4 后 19 条,以 `grep -c -- "- alert:"` 为准* |
| F. **scene 从不装 SceneManager 的 gRPC 应答处理器**(端到端闭环核查发现的 P0,详见 §12.5.1) | `InitSceneManagerReply()` 无任何调用点,`AsyncSceneManagerEnterScene/CreateSceneHandler` 恒为空,生成客户端静默跳过每一条应答。后果:同 zone 跨节点换图彻底失效(18 到不了 handler,玩家卡住零提示)、副本 / 镜像场景进入完全失效、跨 zone 传送源实体要冻满 30s、失败 tip 迟到 30s。**与本轮新代码无关,2026-04-16 的一次 regen 丢的** | 在 `cpp/nodes/scene/main.cpp` 装(生成物不能改,且生成器永远不会写它——谓词只收 `cc_generic_services`,scene_manager 是 grpc)。形状照 `id_segment_bootstrap.cpp` 的 `InitDataServiceReply()` |
| E. 文档 | `docs/ops/cross-zone-failure-test-runbook.md` 写着"每个版本上线前必跑",四个场景却全在测已删除的 reaper 链;`enter-scene-zone-routing.md` 教运维合服时手工清 location | runbook 重写为 v2(面向现行链路的 A–F 场景,观测点逐个 grep 核对,文件头声明"静态编写、未实跑");路由文档逐句核对改写,新增"合服后残留 location"小节;约 20 份旧设计文档与 12 个代码文件里把已删行为当现状的文字加了状态标注 / 改成实情(只动注释) |

> **2026-10-17 契约勘误**：F 行描述旧版全局注册缺失事故。现由调用处必填 done 消除安装步骤：EnterScene 经 `SendCorrelatedEnterScene`，CreateScene 经 `PlayerSceneSystem::HandleMirrorCreateDone`；scene 的全局应答适配与安装函数删除，见 `grpc-muduo-transport.md` §16.1。

### 12.2 新增的上线前置

- **对存量号开放跨 zone 传送之前,必须先跑完 `tools/merge_zone -backfill-home-zone`。** 12.1-B 之后,没有 `player:zone` 映射的玩家发起传送会被 20 拒绝(tip 后解冻,不受损)。新建角色由 `createplayerlogic.go` fail-closed 登记,不受影响;受影响的只有 2026-09-08 建角登记修复之前的号,以及映射 Redis 丢失的情形。
- dev 旁路 `AllowGateZoneAsHomeZone=true` 会绕过上述全部检查,在第二条腿上把访客记成目标 zone 归属,**只许单 zone 本地联调用**。
- **(2026-09-21 新增)K8s 的 scene-manager ConfigMap 必须配 zrpc `Timeout` ≥ `KafkaWriteTimeoutSeconds` + 回滚余量(例如 `Timeout: 8000`),或用 `MethodTimeouts` 只放宽 `EnterScene`。** 现状:本地 `go/scene_manager/etc/scene_manager_service.yaml:3` 是 `Timeout: 5000`;`tools/scripts/k8s_deploy.ps1` 生成的 scene-manager ConfigMap 没写 `Timeout`,落到 go-zero 默认 2000ms。两者都不大于 `KafkaWriteTimeoutSeconds: 5`(同一 yaml `:32`)。zrpc 服务端超时后调用方拿到 DeadlineExceeded,C++ 生成的 gRPC 客户端对非 OK 状态只打日志、不回调(`cpp/generated/grpc_client/scene_manager/scene_manager_service_grpc_client.cpp:141-153`)*(2026-09-28 起有失败回调,见 `docs/design/grpc-muduo-transport.md`;交接路径上仍不作为证据,所以下面"冻满 30s"的结论对交接不变,见 §13.0 约定 1)*,所以**任何超过 2s 的第一条腿**都会让源 scene 冻满 30s 应答看门狗;若此时 gate(A) 对 gate-cmd 的消费又滞后超过 30s,一次"迟到但成功"的传送会被 §12.5.6 的踢线抢先踢回选服。`tools/scripts/k8s_deploy.ps1` 由有权限的会话去改,~~本轮未改~~ **已改(2026-09-28)**。
  **2026-09-28 已落码、未跑测试**(§13.5):本地与 K8s 统一为 `Timeout: 8000`(= `HomeZoneLookupTimeoutMs` 1500 + `KafkaWriteTimeoutSeconds` 5×1000 + Redis 往返余量 1500)。服务 yaml 是唯一真相,`k8s_deploy.ps1` 镜像 `Timeout` / `KafkaWriteTimeoutSeconds` / `HomeZoneLookupTimeoutMs` 三项(最后一项原是生成器写死的 1500)。守卫只有一处:`tools/scripts/tests/k8s_deploy_contract.tests.ps1` 的 `Get-SceneManagerTimeoutBudgetViolations`,对 ConfigMap 与服务 yaml 各判一次:三项须为正整数、满足不等式、**不得使用 MethodTimeouts**(生成器不镜像它,上文"或用 `MethodTimeouts` 只放宽 `EnterScene`"作废)。8000 只覆盖不触发同步建场景的正常路径;放宽后,挂在请求 ctx 上的同步 CreateScene / 选 gate 调用在下游挂住时能跑到 8s。login 的 `SceneManagerRpc` 客户端 Timeout 仍为 5000,未动。
- **(2026-09-28 更新)C++ 生成的 gRPC 客户端已改为"每次调用设 deadline + 非 OK 也回调失败处理器"**(`docs/design/grpc-muduo-transport.md`)。本节与 §12.5.6 里"C++ 生成客户端对非 OK 只打日志、不回调""C++ 调用不设 deadline"的表述以此为准更新:
  - SceneManager 的 C++ deadline = `bin/etc/base_deploy_config.yaml` 的 `GrpcClient.CallDeadlineMs.SceneManagerNodeService`(2026-11-12 起 13500,原 10000),须 ≥ zrpc `Timeout`(2026-11-12 起 11500,原 8000,见 §13.5)+ 2000。
  - **交接**的 EnterScene 传输失败 = 结果未知:`PlayerLifecycleSystem::DispatchEnterSceneTransportFailure` 按请求的 correlation_id 分发,命中交接只记日志,不当失败证据、不提前核实 —— 源 scene 仍由 30s 应答看门狗 / 70s 冻结上限按 owner_epoch 裁决,上面"冻满 30s 看门狗"的后果对交接**不变**。
  - **普通换图**的传输失败:摘在途槽,玩家发起的回 `kEnterSceneServerBusy`(3028,「服务器繁忙,请稍后再试」;2026-10-01 前为 `kServiceUnavailable`;不断言失败,路由事件可能随后到达),队伍跟随只记日志;在途 TTL 改为 SceneManager deadline + 1s。
    - *(2026-09-28 补注)*曾存在、已消除:改之前在途 TTL 是 5s,小于 scene_manager 服务端 Timeout 8s。慢但活着的 scene_manager 下,同一玩家可能两条 EnterScene 并行执行,安全只靠落点 CAS 与关联号丢弃迟到应答(§13.1)。TTL 改为 `SceneChangeInFlightTtlMs()` = deadline 10000 + 1000 之后,这个窗口消除。
  - **镜像 CreateScene** 的传输失败:按请求 `creator_ids` 给本节点上的创建者回 `kEnterSceneServerBusy`(2026-10-01 前为 `kServiceUnavailable`)。

### 12.3 审计存活、本轮未修(已知限制)

| # | 严重度 | 限制 | 为什么没修 / 修法 |
|---|---|---|---|
| GO-2 | P2 | **路由失败回滚让 owner_epoch 回退(N+1→N),会反过来毒化 db 守卫。** `routePlayerToGate` 报错但 broker 实际已投递时:目标 B 拿着被收回的 N+1 载入,首次存盘 Redis CAS 被拒并自毁——但 C++ 存盘是先发 CAS、紧接着**无条件**发 DBTask(N+1),不等 CAS 结果;db 判 advance 落库并把 `applied_epoch` 记成 N+1(只升不降),此后合法持有者 A 的每笔 DBTask(N) 都被判 stale、ACK 丢弃。MySQL 停在 B 的快照上,与 Redis 分叉,直到下一次铸造(再铸得的 N+1 与 applied 相等 → 自愈)。每笔丢弃都有 `STALE-OWNER-WRITE rejected` 日志与计数,不是静默;真回档还需叠加 Redis 丢数据或有工具直读 MySQL | **已落码(2026-10-01 按 HEAD 核对;未编译、未测试,待 Gemini 验证),见 §13.7。**(2026-09-28 的状态是"设计已定稿、落码中"。)落码与下面的原设想不同:回滚再 INCR 一格(bump),同时把回滚回执写进 `PlayerLocation.rollback_receipt = 7`、把所凭标记转写到新 epoch;源 scene 用带 `#!lua` 的原子脚本先删本族标记再读,只凭"回执与本次标记原文一致"或"epoch 未变"解冻;`EnterSceneResponse.owner_epoch_after_rollback = 5` 只进日志、**不作采纳凭证**。次选(CAS 成功后再发 DBTask)不做。原记录:根治要让 epoch 严格单调:回滚时不 SET 回旧值而是再 INCR 一次,并经 `EnterSceneResponse` 新增的 epoch 回显字段交给源 scene 采纳——要改 proto + regen + 两端。次选:C++ 在 CAS 成功回调之后才发 DBTask。现有回滚单测断言"退回旧值",要随之改 |
| GO-3 | P2 | **死节点的 node_id 被新进程复用并重新注册后,§11.5 的接管永不触发。** `playerLocationOwnerDead` 要求"已从注册表消失",而 `PlayerLocation` 只记 node_id、不记进程实例;C++ `NodeAllocator` 取最小空号,复用是常态。此后该节点名下的遗留 location 只要解析到别的节点就回 18,指标只记 `no_marker`(不告警)。**不是永久卡死**:玩家断线约 31s 不重登,player_locator 的租约到期会调 `LeaveScene` 无条件删 location;真正卡住的是间隔 <30s 持续重试的客户端(每次 ShortReconnect 都撤销租约) | 需要在 `PlayerLocation` 里记属主进程实例标识(etcd 注册的 uuid / create_revision),属 proto 变更;用"注册时刻晚于 location.UpdateTime"做过渡判据会在 scene_manager 重启首次 fullSync 时误判活节点,不可取。*2026-09-21:断线释放标记(§12.6 的 A′)能在 300s 内缓解"干净退出后同号重注册"这一类,根因(location 不记进程实例)不变;见 §12.6*。**2026-09-28:本轮不落,见 §13.9 的理由**(定稿设计的残余 R1 会让健康的同号新进程在没发 SET 时被判"已替换",违反 I0 / I3;根治要改 C++ 或路由协议,需用户拍板) *2026-10-23:已落码(未编译),改用持有进程在交接资格里自己盖的实例号,不改 proto,见 §13.10* |
| GO-5 | P2 | **login 恒发 `ZoneId = GateZoneId = 本 zone`,§10.2 的 R7(只送连接)/ R8(等待落点牵引)从 login 路径不可达。** 访客在 B 区掉线后从 A 区入口重登:请求 `{ZoneId=A}`、location 在 B → 同 zone 落点 + 换手门 → 18。此时 B 的源实体早已在断线当刻存盘销毁,挡路的只是没人清的 location;只要客户端还挂在 gate A 上重试,`Reconnect` 就一直撤销断线租约,没人来删。同 zone 多节点下断线重登也有同类问题(`ReserveBestWorldChannelForEnter` 没有玩家亲和)。对应单测用的是不带 ZoneId 的请求形状,与生产脱节 | 二选一:login 在无显式去向时发 `ZoneId=0`;或 scene_manager 在 `ZoneId==GateZoneId` 且 location 在别 zone 时按 R7a 处理。`go/login` 本轮有别的会话在改,未动。*2026-09-21 更正:"B 的源实体早已在断线当刻存盘销毁"多半不成立——真写盘的断线退出会留下僵尸实体(Z1);"卡住"的根因修复(Z1 + 断线释放标记)见 §12.6,待决、未落码*。**2026-09-21:已落码、待验证** —— 用户拍板"重连窗口内回原处,窗口外或主动登出回家",login 侧发 `ZoneId=0`、scene_manager 只跟随落在具体节点上的 location(§12.7);卡在 18 的根因修复(Z1 + A′)见 §12.6 / §12.6.10。C++ 未重新编译,Go 未编译,均未测试 |
| CPP-2 | P2 | **RoutePlayerEvent 在 gate 侧丢失后没有任何补发。** scene_manager 以 Kafka ACK 为提交点就回成功,源 scene 据此不存盘销毁实体;gate 若找不到目标节点(打 ERROR 后 return),或目标节点的 TCP 正在重连(`RpcClient::CallRemoteMethod` 静默丢弃而 `ForwardPlayerToScene` 仍返回 true),玩家在线但无实体、无提示。登录链路同样存在,非传送特有 | **已落码(2026-09-28,未编译),见 §13.3「CPP-2 gate 侧进场转发补发」**:转发前核"已连上 + 在当前连接上握过手",交不出去记欠账,按 250ms→2s 退避补发(20s 预算,找不到节点 3s),超限推 `kEnterSceneFailed` + 踢线 34 + 强关连接;路由只在转发成功后才提交。"路由根本没到 gate"与 kSent 之后丢失仍不覆盖。原记录:需要"未连接如实报失败 + 有上限的补发 + 超限发 `kEnterSceneFailed` 并断开"的完整设计 |
| CPP-3 | P2 | **疏散 / 排空的改派 EnterScene 是 fire-and-forget**:票据发送前就删、发完立刻摘会话销毁实体;被拒(无可用节点 / 屏障未过 / data_service 不可用 / Kafka 失败)或无应答时,gate 会话还连着却指向尸体,没有 tip 也不踢线。换手门与归属查询上线后拒绝面变大了 | **2026-10-09:已落码(未编译、未测试),见「CPP-3 疏散 / 排空改派的待确认表」一节(§13.8)。**(2026-09-28 的记录是"设计已定稿、落码中"。)原记录:需要"待确认表 + TTL + 用票据里的 sessionId 发 tip 并踢线",且整节点疏散时要并入 15s 收敛谓词 |
| 冻结上限 | P2 | 上一会话报的"交接冻结没有服务端上限"**大部分不成立**:已有存盘 / 应答两道 30s 看门狗,应答丢失、scene_manager 卡住、存盘回调不来都有界(最坏约 60s < 客户端 75s)。真正无上限的只有三段,共同前提是 zone Redis 不可用或半开:`ResolveTravelOutcome` 每 30s 无限重挂(U1);SET 已发但回调永不来(U2);DEL+GET 已发但回调永不来(U3)。另:看门狗计时用的是墙钟(muduo `runAfter`) | **已落码(2026-09-28,未编译),见 §13.2「交接冻结硬上限 + 晚发闸 +『标记已发出』统一收口」。**下面说的"客户端收到后是否一定断线"(C-5)已由 §12.5.4 解除:客户端收到 34 一定断线回选服。另注:仓库里此前只有这一句摘要,并没有完整设计稿;定稿与落码见 §13.2。原记录:已有完整设计(70s 单调时钟硬上限 + 晚发闸 + "标记已写则销毁不解冻"),但到期后要给客户端发踢线消息,**客户端收到后是否一定断线重登未确认**,且 scene 无法强制 gate 断开(无此 RPC)。需客户端侧确认后再落 |
| 标记残留(12.1-A 的残余) | P3 | `IsSceneChangeBusy` 这道闸只管得住**本节点**替在线玩家发出的 EnterScene;不经本节点的跨节点落点(断线重登被挑到别的节点)在撤回确认前仍只有 TTL 兜底。源实体已销毁时盘上就是最终态,无害;有害的只剩 Abort 后就地解冻、又被顶号挑到别节点的极窄窗口 | 根治在 scene_manager 侧:普通 EnterScene 永不凭标记放行,改由请求显式"出示标记"(proto 变更)。*2026-10-23:已由资格围栏覆盖(撤回与解冻原子绑定、登记原子清继承标记、标记只由现任资格写出),不再改 proto,见 §13.10 第 4 条* |
| GO-6 | P3 | `markNodeDeath` 写 `death_at` 失败后仍无条件 ZREM 负载集,而缺键是放行语义、进程首次 fullSync 又不产生本地观察记录 → 该节点整道再入屏障失效(玩家接管、孤儿副本销毁、世界频道改派同时放行)。需一次只打中 Setex 的 Redis 抖动 | **已落码(2026-09-28,未编译、未测试),见 §13.4「P3 收尾」。**实际做法与下面原文不同:death_at 写不进、或摘负载集失败时**就不摘**,进有截止时间的推迟队列(5s ticker 与每次 fullSync 驱动;写 death_at 满一个屏障后不带标记摘,ZREM 满 10 分钟放弃),`world_init` 两处改派补上 `!IsNodeAlive`,领导者上 `CanReclaimDeadNode` 对推迟态恒拒;**不是**"fullSync 返回 error 走 3s 重试"(理由见 §13.4)。原记录:"写失败就不 ZREM"是错的修法:fullSync 不是周期任务,死节点会永远留在负载集。要显式重试:fullSync 路径返回 error 走 3s 重试;watch DELETE 路径入队由 5s ticker 补写 |
| GO-4 残余 | P3 | `LeaveScene` 是非原子的 GET→比 SceneId→裸 DEL。审计给的主时序被推翻(租约到期路径有 cleanup-pending 屏障 + 单测守着),只剩 MarkOffline 路径上毫秒级、需双端并发的窗口 | **已落码(2026-09-28,未编译、未测试),见 §13.4「P3 收尾」**:按原文比对删除,删 location 与减人数在同一段 Lua 里提交;Redis 失败改回 error。原记录:改成 Lua compare-and-delete 即可,防御性加固 |
| 告警盲区 | P3 | zone 内 scene 节点**全灭**时两条 `PoolEmpty` 仍无从触发(没有任何 `nodes_by_role` 序列可供比较);`handoff_pending_no_marker` 刻意未配告警(它是换图正常第一跳),因此 GO-3 / GO-5 那种"只拒不放"目前没有告警能抓;新告警阈值均无实测基线 | **前者已落码(2026-09-28,未编译、未测试),见 §13.4「P3 收尾」**:已知 zone 与本实例 `ZoneId` 的四种角色都补 0,两条 `PoolEmpty` 追加整 zone 全灭分支,另加 warning `SceneManagerNodeDetachWithoutDeathMark`(规则共 19 条)。后者(no_marker 比值告警)本轮不落、等压测基线,口径与校准步骤见 §13.9。原记录:前者需 Go 侧为已知 zone 发布 0 值;后者可用它对 `enter_scene_stage_seconds_count{stage="update_loc"}` 的比值,口径待定 |
| Hiredis 泄漏 | P3 | `muduo_windows/.../Hiredis.cc` 在 `redisvAsyncCommand` 返回 ERR 时不释放刚 `new` 的 `CommandCallback`。既有问题,12.1-A 让"断开期间发命令"的路径多了一条 | **已落码(2026-09-28,未编译、未跑测试),见 §13.5**:muduo_windows 与 Linux overlay 两份 `Hiredis.cc` 同步(逐字节一致)。核对结论:hiredis 1.2 对非订阅命令的所有 ERR 路径(`async.c` 的 DISCONNECTING / FREEING、未订阅时的 UNSUBSCRIBE、OOM、格式串非法)都不登记 privdata,ERR 分支 delete 不会二次释放。更正"断开期间"的说法:出错断连时 hiredis 先 `_EL_CLEANUP`,适配器清空 channel_,`connected()` 已为假,`command()` 在 new 之前就返回;真正会漏的是 `~Hiredis` → `redisAsyncFree` 回调期间(FREEING)、显式 `disconnect()` 之后、格式串非法、OOM。回归用例:`rpc_controller_test` 的 `HiredisCommandLifecycle.*`(4 个)。原记录:返回 ERR 时 delete 即可,另案 |

观测缺口(runbook v2 §6 的 G1–G10)不在此重复,其中影响验收的两条:C++ 的交接计数没进 Prometheus、`stress_summarize.ps1` 也不解析;travel-smoke 没有"停在交接窗口 / 在窗口内退出"的开关,B / C / F 场景的时序全靠外部撑窗口。

### 12.4 验证清单(在 §9 / §11.4 基础上追加,全部未执行)

C++ MSBuild 必须串行 `/m:1 /nr:false`;这批代码从未编译,失败时先按行号区分是不是本节引入的。

1. `go/scene_manager`:`gofmt -l internal/logic internal/metrics` 无输出 → `go build ./...` → `go vet ./internal/logic/... ./internal/metrics/...` → `go test ./internal/logic/ -run "TestEnterScene_|TestAwaitingPlacementExpired|TestCheckHandoffCommitted|TestPlayerLocationOwner" -count=1` → `go test ./... -count=1`。重点 7 个:`TestEnterScene_TravelFirstLegRejectsUnmappedHomeZoneWithoutSideEffects`(4 子用例)、`…TravelFirstLegWithMappedHomeZoneStillReleases`、`…RedirectOnlyFirstLandingDoesNotQueryHomeZone`、`…TravelSecondLegRejectsUnmappedHomeZone`(2 子用例)、`…HomeZoneUnmappedSameZoneSceneSwitchStillFallsBackToGateZone`、`…ExpiredAwaitingPlacementStillRejectsUnmappedHomeZone`、`…SceneDestroyedWhileEnteringIsCountedAsSceneGone`(失败时区分"计数差值 ≠ 1"与"`Gather()` 报错")。
2. `cpp/libs/services/scene/scene.vcxproj` → scene 节点 → `pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter cross_zone`:`HandoffMarkWithdrawQueue.*` 全绿(09-20 时 7 个,2026-11-11 起 8 个,用例名见 `docs/PROGRESS.md` 同日条目),原有 `CrossZoneBagMarshal.*` / `CrossZoneFrozen.*` 不变。`cross_zone_test` 自 09-05 后没重跑过;exe 无输出且退出码 0xC0000135 = 缺 DLL。
3. `cpp/tests/routing_identity_test/routing_identity_test.vcxproj` → 运行 `--gtest_filter=SceneRouteEntry.*`(~~16 个~~ 2026-09-28 起 17 个,另有 CPP-2 的 `SceneEntryRetry.*` 11、`SceneLinkReady.*` 4、`SceneEntryAttempt.*` 9、`SceneEntryLateLogin.*` 5,见 §13.3)→ 全量 → `cpp/nodes/gate/gate.vcxproj` 0 error。重点看 `scene_route_helper.h` 新增的 `#include "proto/common/base/node.pb.h"` 在两个工程下能否解析。
4. `promtool check rules`(先取出 `deploy/k8s/scene-manager-alerts.yaml` 的 `spec.groups`):17 条,无语法错误。本机没有 promtool 就如实记录。*(规则数随后续批次增加:§12.5.6 后 18 条,2026-09-28 §13.4 后 19 条,以落码时 `grep -c -- "- alert:"` 为准)*
5. 故障注入(本地 dev):交接冻结态下 `redis-cli CLIENT KILL TYPE normal` 再断开客户端 → 期望先一条 `[ZoneTravel][WithdrawMark] deferred`、重连后 `withdrawn`,`[TravelHandoff]` 行 `withdraw_expired=0`,`GET player:{id}:handoff` 为 nil。其余场景按 runbook v2。
6. **§12.5.1 的 P0 修复必须实跑验证**(它激活了约 150 行从未执行过的代码):同 zone 起 2 个 scene 节点 + `AllowUnsafeCrossNodeHandoff=false` 跑一次跨节点换图,scene 日志应出现 `SceneManager.EnterScene deferred (handoff pending)` 并随后起交接重发(此前这条日志**从不出现**);再跑一次进副本 / 镜像场景,确认 `CreateScene` 应答后玩家真的被自动带进去。两者在修复前都是"请求发出、无任何后续"。
7. 失败时保留:首个 error 及前后 20 行 / 失败用例的完整 `-v` 输出;C1041 / LNK1104 先排除并发构建;不连续重试、不注释断言。

### 12.5 端到端闭环核查(2026-09-20):发现链路从一开始就断在 scene 的应答装配上

用户问"整个流程闭环没有"。把链路拆成 8 段(客户端发包 → gate 白名单/路由 → scene 受理 → 写标记发请求 → SM 第一条腿 → 重定向出站 → gate(B) 验票 + login 识别访客 → 第二条腿 + 路由 + 目标节点加载 → 回家 → 失败分支收口),每段一名只读 agent 沿"上一段的出口 = 下一段的入口"走通,报出的每条断点再派一名反驳者。结论:**不闭环**,而且断点不在新写的那些环节上。

#### 12.5.1 P0(已修):scene 节点从不装 SceneManager 的 gRPC 应答处理器

- **事实**:`InitSceneManagerReply()`(`cpp/nodes/scene/rpc_replies/scene_manager_response_handler.cpp:15`)是全仓唯一给 `AsyncSceneManagerEnterSceneHandler`(:17)与 `AsyncSceneManagerCreateSceneHandler`(:62)赋值的地方,**它没有任何调用点**。scene 的 `InitReply()`(`rpc_replies/register_response_handler.cpp`)只调 `InitGateReply()`;scene 也从不调生成客户端的兜底装配入口(`SetIfEmptyHandler` 全仓唯一调用方是 `cpp/nodes/gate/main.cpp:280`)。于是两个全局 `std::function` 恒为空,生成客户端的 `if (AsyncSceneManagerEnterSceneHandler)`(`cpp/generated/grpc_client/scene_manager/scene_manager_service_grpc_client.cpp:144-147`)**静默跳过每一条应答**——不报错、不计数、不打日志。该 .cpp 确实编进了 scene 节点(`CMakeLists.txt:117`、`scene.vcxproj:236`),所以不是"文件没进构建"这类更轻的解释。
- **怎么丢的**:`5b2196451`(2026-04-16)里这行调用还在;同日的 `5c4e5b598`("clear code")把它删了,之后再没加回来。根因不是手滑:`register_response_handler.cpp` 是 proto 生成器的产物(`WriteRepliedRegisterFile`,`tools/proto_generator/protogen/internal/generator/cpp/gen.go:362`),筛选谓词 `IsSceneNodeReceivedProtocolResponseHandler` 只收 `cc_generic_services`(muduo TCP RPC)的服务,而 scene_manager 在 `proto_gen.yaml` 里是 `rpc.type: grpc` —— **生成器永远不会把它写进去,手写加进那个文件下一次 regen 必然再被抹掉**。
- **后果**(这条一直是坏的,与本轮新代码无关):
  - **同 zone 跨节点换图彻底失效**:scene_manager 的 18(`ErrHandoffPending`)到不了 `HandleTravelEnterSceneReply`,交接不会起、请求不会重发,`PlayerSceneChangeInFlightComp` 5s 后静默过期,玩家原地卡住且零提示。§11.2 整条被动式链路是死码。
  - **副本 / 镜像场景进入完全失效**:`RequestEnterMirrorScene`(`player_scene.cpp:199`)发完 `CreateScene` 后**完全依赖这个应答**来自动进场,全仓没有第二条路。
  - **跨 zone 传送**:重定向靠 Kafka 仍能送达客户端,但源实体要冻满 30s 应答看门狗才被销毁,期间是不可交互的冻结体;计数全部落在 `grantedWithoutReply` 而非 `granted`,§11.2 的预期日志序列不会出现。
  - **第一条腿被拒时**(目标图没开 / 归属未映射回 20 / 无可用 gate / epoch 冲突),tip 不再随应答立刻回,玩家要冻满 30s 才由看门狗解冻并弹"目标区繁忙"。
- **修法**:在 `cpp/nodes/scene/main.cpp` 装,**不碰生成物**(AGENTS §3)。形状照 `ConfigureGuidSegmentClients` 里的 `InitDataServiceReply()`(`id_segment_bootstrap.cpp:244`)——手写引导代码自己装自己的 gRPC 应答处理器。只是给两个全局 `std::function` 赋值,无前置依赖,放在发出任何请求之前即可。注释里写清"为什么不能放进生成的 `InitReply()`",避免下一个人又搬回去。
- **风险**:这一修同时**激活了约 150 行从未执行过的代码**(两个应答处理器的全部分支),首次编译与联调会第一次真正走到它们。

> **2026-10-17 契约勘误**：上述手工注册修法已由每次调用回调取代，`InitSceneManagerReply / InitDataServiceReply` 与 scene 的 gRPC 回包适配均删除；不把注册调用移回生成物。

#### 12.5.2 传送后半程失败时服务端对客户端零通知(4 条;S5-B1 / S8-1 已于 §12.5.5 修复,S7-1 与 S3L1-1 已于 §12.5.6 落码,均未编译)

四条审计发现指向同一个根:**第一条腿失败有出口(源 scene 解冻 + tip,§10.2 R5),第二条腿及其之后没有对等机制**,而那时源实体已经销毁。

| # | 触发点 | 说明 |
|---|---|---|
| S5-B1 / S8-1 | `entergamelogic.go:310-321` | login 的 `EnterGame` gRPC 在提交预加载后就同步回成功,真正的 `SceneManager.EnterScene` 在异步链里;被拒时唯一处置是 `logx.Errorf` + `return`,刻意跳过 `cleanupLoginSessionState`("把登录会话留给客户端重试")。login 全仓没有任何 `PushToPlayer` / `SendTipToClient`,唯一的客户端通知原语 `KickSessionOnGate` 只服务 `ReplaceLogin`;`kEnterSceneFailed`(3023)的发射点全在 scene 节点,而此刻没有 scene 参与,该 tip 通道不可达。gate 侧也没有"已绑会话但迟迟没进场"的看门狗。**玩家表现**(2026-09-20 客户端核查后更正):连上 gate(B)、`EnterGame` 回成功,然后停在"正在进入游戏…",**不会永远卡住**——客户端等 `NotifyEnterScene` 有 60s 硬上限(`GameClient.cs:645`),到期 `FailPipeline` 关连接、打回选服界面;但玩家看不到失败原因(见 §12.5.4 CL-1)。服务端侧仍是无 tip 无断线。可拒码含 1 / 7 / 8 / 17 / 18 / 19 / 20。其中 **20(归属未映射)在等待落点有效期内每次重试都会复现**,只能等 300s 票据过期回落 Offline-Return,或运维先跑回填。 |
| S7-1 | `enterscenelogic.go:358` | **已落码(§12.5.6 末尾,未编译)。**第一条腿的"目标地图在不在目标 zone 开着"只读预检被 `in.SceneConfId != 0` 挡住。而 `scene_config_id = 0` 是协议明文支持的形态(`player_scene.proto:81`:0 = 由目标 zone 挑默认大世界)。*(2026-09-20 客户端核查后更正:原文称它"也正是回家的典型形态",不成立——Unity 的地图窗把 `scene_config_id` 硬限在 1..4(`CityTravelUiRoot.cs:197`),回家也是"选归属区 + 选一张图";发 0 的只有 `DevAutoPilot` 与 robot。所以本条对真实玩家基本不可达,实际严重度 P3。)*传 0 时第一条腿只校验目标 zone 有没有 gate,不校验有没有任何世界频道;放行后源实体立刻销毁,第二条腿解析场景失败只回 `ErrNoAvailableNode`,再落进上面那条无通知路径。§4 写的"目标 zone 无可用 gate / 频道 → 回可重试错误 → 源 scene 解冻并回 tip"对 conf=0 不成立。 |
| S3L1-1 | `enterscenelogic.go:909-917`(工作树已移到 `:931-939`) | **已修(§12.5.6,未编译)。下面"双重故障才触发"的前提不准确**:主触发形态下源 scene 根本收不到 7(zrpc 超时不回调,只能等 30s 看门狗 *—— 2026-09-28 起超时会回调失败处理器,但交接路径上只记日志、不作证据,仍等看门狗,结论不变,见 §13.0 约定 1;同日 zrpc Timeout 已统一为 8000,见 §12.2*),且一次 Redis 读超时引发的铸造 EVAL 重放就能到达同一终态,详见 §12.5.6。原文:第一条腿 Kafka 推重定向失败后只有一层补偿:`rollbackPlayerPlacement` 回滚 location 与 epoch。该函数在 **Redis Eval 出错**时只记 Errorf 返回 false,epoch 停在 N+1 且无人重试;而应答里区分不出"已回滚 / 没回滚",源 scene 把 epoch 变化读成"已被放行",`DestroyDeposedPlayer` 不存盘销毁实体且全程不发任何客户端消息。双重故障才触发(Kafka 写失败 + Redis 回滚失败),但没有第二层出口。另一支(exact-value CAS 不过)销毁源实体本属正确,不算缺陷。 |

- **共同修法方向**(需要拍板,且 `go/login/**` 当前有别的会话在改,本轮未动):① 给 login 一条面向客户端的失败通道——最小做法是复用已有的 `KickSessionOnGate` 把会话踢掉,让客户端明确回到登录流程,而不是无声等待;② 或在 gate 侧加"已绑会话但 N 秒内没收到 RoutePlayerEvent 就踢"的看门狗(同时也能兜住 §12.3 的 CPP-2)*(2026-09-28 补注:"路由到了 gate 却没交给 scene"这一半已由 §13.3「CPP-2 gate 侧进场转发补发」覆盖(未编译);"路由根本没到 gate"那一半仍未做)*;③ S7-1 单独可低成本收敛:第一条腿在 `SceneConfId == 0` 时也做一次"目标 zone 有没有任何世界频道"的只读预检。
- 这组与 §12.3 的 CPP-2 / CPP-3 相邻但不同:CPP-2 是 `RoutePlayerEvent` 在 gate 丢失,CPP-3 是疏散改派 fire-and-forget,这里是 **EnterScene 被显式拒绝**且拒绝方是 login 异步链。

#### 12.5.3 判定为闭环、未发现断点的环节

以下每一跳都核对过接收方、字段透传与失败出口,证据链见工作流记录:协议契约与消息号 226 在 `message_id.txt` / C++ 生成物 / 10 个 Go 服务 / robot 之间一致且无重号;gate 的客户端白名单(`IsClientMessageId`)含 226,限速表缺省放行,按 `OptionFileDefaultNode = NODE_SCENE` 路由到 scene,应答经 `OnSceneProcessClientPlayerMessageReply` 原样回客户端;scene 侧 CZ-6 六条校验**每条拒绝都有 tip**(四个 `kZoneTravel*` 码 3024–3027 已发号、按枚举名引用);`StartTravelHandoff` 的两条存盘路径(写盘在途挂 30s 看门狗 / 脏数据快路径同步直调)都有接续,`BeginTravelHandoff` 与 `RequestTravelEnterScene` 的五条同步失败分支全部收口到 `AbortTravelHandoff`;第一条腿的换手门、归属前置检查、铸 epoch、签票据、写等待落点、Kafka 事件(含 `target_instance_id`)齐备;gate(A) 推 msg 124、gate(B) 验票绑定 `player_id` / `target_zone_id`、票据字段进 `SessionDetails`、第二条腿消费等待落点、`RoutePlayerEvent` 字段透传到 scene(B)、目标节点从共享 Redis 读档并按 `home_zone` 选 DBTask topic —— 均通。

被反驳者推翻、不作为缺陷记录的两条:① "只送连接的重定向也会让源 scene 无条件销毁实体"(票据语义两端其实一致);② "第二条腿读不到档时会把访客当新号建成空实体并覆盖原档"(读档失败有 fail-closed 保护)。另有一条 P2 时序问题(受理后同步失败时,失败 tip 会早于"已受理"应答到达,与 `player_scene.proto:74-76` 写的次序契约相反)被判 refuted,但它依赖客户端是否按"先收应答再开遮罩"实现,**归入客户端核对项**。

#### 12.5.4 客户端那半条链(2026-09-20,`mmorpg-client` @ `120e2d8`,只读核查)

客户端已推到远端(`main = 120e2d8`,比 09-14 的 `d2b165a` 多 26 个提交)。同样分段追踪 + 每条断点一名反驳者;其中"tip 码表"一段的 agent 因看不到用户授权而拒读客户端仓,由主会话手工补核。**Unity 实机未跑过**,以下全部是静态结论。

**主链判定为闭环**:

- 入口只有两处:地图窗选区(`CityTravelWindow.cs:107` → `CityTravelUiRoot.RequestZoneTravel`)与 `DevAutoPilot -travelZone`;没有"传送点"入口。`MessageIds.TravelToZone = 226`、`TravelToZoneRequest{target_zone_id=1, scene_config_id=2}`、应答 `error_message=1`、msg 23 / 34 / 79 / 124 的消息号与字段号,均与服务端 `proto/` 一致。应答不走 `HandlerRegistry`(全仓无人调 `Register`,生成的 handler 是空壳),走 `GameClient.Call` 的 `_pending` 回调,有效。
- `_travelPending` 只在 `BeginZoneTravel` 置位,清除路径 6 条齐全(同步失败 / 响应体拒绝码 / msg 23 且属于传送失败码 / msg 124 到达 / 断线 / `Tick` 75s 兜底),**未发现置位后清不掉的分支**。UI 侧另有 120s 总预算。
- 服务端那条"受理后同步失败时 tip 早于应答到达"(§12.5.3 末尾归入客户端核对项的)在客户端侧**表现正确**:tip 先到时 UI 把请求 `Reset`(代次 +1),迟到的无错应答因代次不符被丢弃,遮罩不会重开。该项关闭。
- **踢线消息 34 的结论(解除 §12.3"冻结上限"的前置)**:客户端收到 34 后**一定**主动断开 TCP 并回到选服界面(`GameClient.cs:1463-1467` → `DisconnectInternal`:关 socket、清 `InGame` / `TokenVerified` / 在途传送标志 / pending、触发 `OnDisconnected` → 选服界面重新激活),不自动重连。传送冻结期间收到同样成立。所以"到期发踢线"的设计在客户端侧成立,不需要 gate 强制断开(对不守规矩的客户端无效,那是另一回事)。
- 客户端没有任何大厅连接的自动重连 / 自动重发 `EnterGame`;断线后一律回选服界面走全新 HTTP login + assign-gate,**不带旧票据**(票据只是 `RedirectFlow` 的局部实参)。
- tip 码按**枚举名**引用生成的 `SceneErrorTip`(无手抄数字),取值 3023–3027 与服务端一致。

**存活的断点**(客户端仓,本轮未改;AGENTS §9 要求客户端改动须单独授权):

| # | 严重度 | 位置 | 问题 | 最小修法 |
|---|---|---|---|---|
| CL-1 | P1 | `GameClient.cs:645-658`、`QdaoServerSelectView.cs:493-501` | **与 §12.5.2 是同一个洞的客户端面**:第二条腿被拒时客户端等满 60s 后拆连接回选服,只显示"与服务器的连接已断开"("切换服务器失败,请重新登录"被后一条状态盖掉),玩家不知道原因。服务端 `entergamelogic.go` 刻意保留登录会话、票据与等待落点 300s 有效,"供客户端重试"——**客户端没有对应实现**,这份保留完全用不上;回选服后只能从家区入口全新登录,而那条路按 §12.3 GO-5 多半又是 18。 | 两端对齐后二选一:① 服务端在第二条腿被拒时补发 tip / 踢线(§12.5.2 的修法),客户端在等待循环里识别并立即收口;② 客户端在重定向分支超时后于同一连接上按 ≥30s 间隔重发 `EnterGame` 1–2 次。另:选服界面的断线处理不要覆盖已有的失败文案 |
| CL-2 | P2 | `GameClient.cs:717-722` | **已修(§12.5.6 末尾,Unity 未跑)。**客户端用**本机时钟**与服务端签出的 `token_deadline`(TTL 300s)做无容差比较,`now >= deadline` 即 `FailRedirect` 强制断线。玩家机器时钟快 5 分钟以上时,msg 124 一到就被本地判过期——而此刻服务端已放行、源实体将销毁——**每次跨区传送(含回家)必现**。robot 有同款校验但跑在服务端时钟下,压测测不出。 | 本地过期判定降级为告警,权威判定交给 gate(B)(它会回 token_expired 并关连接,现有收口路径已覆盖) |
| CL-3 | P2 | `CityTravelUiRoot.cs:224, :285-286` | "当前所在区"靠 UI 自记的 `_visitingZoneId`,只在"`_pendingZoneId` 非零且入场通知来自新连接"时更新。凡 UI 先收场、msg 124 随后才到的时序(RPC 15s 超时但服务端已受理 / 在途期间任意无关 tip / 75s 超时后服务端才放行),玩家实际已到 B 而客户端仍认为在 A:可去列表滤掉真正的家 A、列出 B,选 B 被服务端回 3024。**UI 上回不了家**,两个区时只能退出重登。 | 由 `GameClient` 在 `RedirectFlow` 换连接成功后只读解析票据的 `target_zone_id` 存成 `CurrentZoneId`(不影响 payload / signature 原样转发),UI 改读它,删掉旁路记账 |
| CL-4 | P2 | `CityTravelUiRoot.cs:306-316` | 地图窗在途期间把**任何** tip 都当传送失败收场,而 `GameClient.IsTravelFailureTip` 已收窄到 5 个码——两者脱节。无关 tip(限流、别的系统)会让窗口提前收场而底层仍在途:要么随后被 msg 124 突然搬走(先报失败后成功),要么 75s 内再点被"正在传送中"挡回。它也是 CL-3 的触发源之一。上一会话报过这条,属实。 | 跨区在途(`_pendingZoneId != 0`)时改用 `IsTravelFailureTip(tip.Id)`;同区换图分支可保持宽判 |
| CL-5 | P2 | `QdaoServerSelectView.cs:714` | 超时 / 断线收口后立刻可再点进入,无任何冷却,间隔必然 <30s;若服务端把这次全新登录判为 ShortReconnect,正好命中 §12.3 GO-3 / GO-5 描述的"每次重连都撤销断线租约、遗留 location 没人清"。是否真被判为 Reconnect 取决于服务端会话状态,**拿不准**。*2026-09-21:服务端侧已核实——30s 内重进一律判 ShortReconnect 并撤销断线租约;真正挡路的是干净断线后无人持有的 location + 僵尸实体(Z1),根因修复见 §12.6(待决,未落码),客户端冷却只是缓解*。*2026-09-21:服务端根因修复**已落码、待验证**(Z1 + A′ 见 §12.6 / §12.6.10,重登去向见 §12.7);客户端冷却不再是必需项,只作可选缓解(§12.6.8 的"退出存盘在途时重登回 18"建议 2–5s 退避)* | 服务端已按 §12.6 / §12.7 落码,待 Gemini 验证;客户端本轮不改 |
| CL-6 | P3 | `GameClient.cs:922-930` | **已落码(2026-09-28,客户端分支 `crosszone/client-cl6-cl8` 的 `54034fe`;客户端未编译、Unity 未跑;推送状态以客户端远端为准,见 §13.6)。** `DescribeTravelTip` 缺 3007 `kEnterSceneSceneNotFound`、3014 `kEnterSceneChangingScene` 的文案(枚举已生成),以及 `kSceneTransferInProgress`(在 `cross_server_error_tip.proto`,客户端没生成该枚举)。这些是同步拒绝,走响应体,**能正确收场**,只是显示成"传送失败(tip=3007)"。上一会话报过,属实。 | 补三条文案;`gen_proto.ps1` 收进 `cross_server_error_tip.proto` |
| CL-7 | P3 | `Assets/Scripts/Proto/Generated/SceneErrorTip.cs` | **已修(`.meta` 已入库,见 §12.5.6 末尾)。**该目录下唯一没有 `.meta` 的文件。纯枚举无 GUID 引用,编译不受影响,只会在每台机器首次打开 Unity 时各自生成随机 GUID、产生提交噪音。上一会话报过,属实。 | 有 Unity 的机器打开一次工程,提交生成的 `.meta` |
| CL-8 | P3 | 多处 | **已落码(2026-09-28,同上 `54034fe`;总预算改为 195 = 75 + 105 + 15,验票 / 等入场两处被拒或断线时当帧收口,见 §13.6)。** 跨区窗口总预算 120s 小于链路最坏耗时(约 165–180s),中途到期会清掉在途区号,是 CL-3 的又一触发源;验票被拒 / 新连接中途断开时管线协程不提前退出,`_redirecting` 会多挂 10–60s;`ZoneTravelClient.cs` 文件头仍写"跑 gen 之前编不过是预期"。 | 随 CL-3 一并处理 |

被反驳者推翻的两条:重定向进行中到达的第二条 msg 124 被丢弃(与 robot 语义不一致,但无害);以及 CL-1 的一个重复表述。

#### 12.5.5 ⑨ 第二条腿失败出口 + ⑩ 回家:两端落码(2026-09-20,未编译、Unity 未跑)

用户要求"按最标准的做",并授权同时改服务端与客户端。两端各一包,各经"编译级静读 + 语义与契约"两名只读复审后回修,零 blocker、零 major。

**新契约(写进 §11.1 的客户端契约,以本节为准)**:`EnterGame` 应答无错 = **已受理**;之后进场没成,服务端经 gate 推一条 `SendTipToClient`(消息号 23),tip 码 = `scene_error` 的 **`kEnterSceneFailed`(3023)**。异步进场链的所有显式失败(预加载失败、apply 失败——含 EnterScene 被 scene_manager 拒、RPC 失败、BindSession / 会话落盘失败)统一走这一个出口、同一个码;具体原因只进服务端日志。选 3023 是因为 Go 侧 `table.SceneError_kEnterSceneFailed` 与客户端 `scene_error.KEnterSceneFailed` 都已生成且有文案,两端都不需要 regen / 导表。

**服务端(`go/login`)**:

- `internal/svc/gate_command.go`:新增 `buildPushTipCommand`,`TipInfoMessage → MessageContent{message_id = SendTipToClient} → PushToPlayerEvent{session_id}` 装进 `GateCommand.payload`,仍经唯一寻址收口 `buildGateCommandMessage`(空 instance id / 非数字 gate id / node id 为 0 三道 fail-closed 守卫、显式分区)。消息号、事件号、tip 码全部用生成常量。
- `internal/svc/servicecontext.go`:`PushTipToSession`,形状与 `KickSessionOnGate` 一致。
- `internal/logic/clientplayerlogin/entergamelogic.go`:唯一失败出口 `notifyEnterGameFailed`,由 `onPreloadComplete` **最先注册的 defer** 触发(最后执行,排在停心跳、释放玩家锁之后——推送是一次同步 Kafka 写,不该拉长持锁窗口)。两处失败分支只置 `failedStage`,**既有处置一行没变**:不新增 `cleanupLoginSessionState`、不踢线(推 tip 是 best-effort 通知,不是状态变更;推送失败只记 ERROR + 计数,不重试)。会话上没有 gate 寻址信息时不硬造,计 `skipped_no_gate`。回调 panic(dispatcher 的 `safego` 各自 recover)不经过这里,由客户端 60s 超时兜底,注释写明。
- `metrics.go`:`entergame_failure_notify_total{stage=preload|apply, outcome=sent|failed|skipped_no_gate}`,无 player_id label。
- 顺带:两处仍把 14 `ErrUnsafeCrossNodeHandoff`、"重定向前先解析场景"当现状的过期注释改成实情。
- 单测:`gate_command_test.go` 补 push tip 的目标字段 / 守卫 / 逐层反序列化用例;新文件 `entergame_failure_notify_test.go` 覆盖 sent / failed(只调一次、不重试)/ skipped 三种结果与一条从 EnterGame 入口打的接线用例。**成功路径不通知、预加载失败分支的接线**无法单测(要起真 Kafka 生产者),只由代码阅读覆盖。

**客户端(`mmorpg-client`)**:

- **⑨**:`GameClient.IsEnterFailureTip`(只认契约码 3023);等进场期间 msg 23 命中即记下,等待循环立刻 `FailPipeline` 收口并显示 `DescribeTravelTip` 文案,不再干等 60s(60s 兜底保留)。msg 23 原有的"传送失败 → `EndZoneTravel` → 广播 `OnServerTip`"不变;游戏内换图失败同样会收到 3023,但那时不在等进场,新标志不生效。重定向场景下失败文案为"切换服务器失败,请重新登录(进入场景失败…)",其它失败只显示固定文案,开发者诊断串只进日志。选服界面断线处理改读 `GameClient.DisconnectReason`,**不再用"与服务器的连接已断开"盖掉真正的失败原因**。
- **⑩**:`GameClient.CurrentZoneId` 成为"当前所在区"的单一真源 = 当前连着的那个 gate 所属的区:普通进入取所选区;每次 `RedirectFlow` 换连接成功后,从服务端签发的票据**只读解析** `target_zone_id`(为 0 取 `zone_id`;解析失败保留旧值并打日志,不影响重定向,也不影响 payload / signature 原样透传);断线清零。地图窗改读它,**删掉 `_visitingZoneId` 旁路记账**;跨区在途只认 `IsTravelFailureTip` 的 5 个码,失败文案走 `DescribeTravelTip`,不再拼裸编号。
- 顺带:`DescribeTravelTip` 补 3007 / 3014 文案;`ZoneTravelClient.cs` 文件头过期注释改成实情。
- EditMode 单测 5 个(`Tianyong/CityTravelRequestTests.cs`):进场失败判据、文案、票据解析的两种情形。

**对应条目状态**:§12.5.2 的 S5-B1 / S8-1 **已修**(服务端出口);§12.5.4 的 CL-1(⑨ 客户端面)、CL-3 / CL-4(⑩)**已修**;CL-6 部分(3007 / 3014 已补,`kSceneTransferInProgress` 等客户端下次 gen 收进 `cross_server_error_tip.proto`);CL-8 的 `ZoneTravelClient` 文件头已修。**仍未修**:CL-5(手动重进无冷却;根因修复见 §12.6,待决 —— *2026-09-21 已落码待验证,见 §12.6.10 / §12.7*)。*(2026-09-21:原列在这里的 CL-2、S7-1、S3L1-1、CL-7 已落码,见 §12.5.6。)* *(2026-09-28:CL-6 余下的 `kSceneTransferInProgress` 与 1006 文案、CL-8 的预算推导与管线提前收口已落码,见 §13.6。)*

**残余与待验证**:

- 已知的重复通知:EnterScene RPC 超时、但 scene_manager 实际已放行时,客户端可能先后收到进场通知与 3023。先到进场则 3023 被忽略(已不在等进场);先到 3023 则客户端断线回选服,服务端侧玩家随之走正常退出。不回档,但玩家要重进一次。
- `Tianyong` 测试程序集是唯一没有显式声明 `Google.Protobuf.dll` 的测试 asmdef(`overrideReferences: false`)。插件 `isExplicitlyReferenced: 0`(Auto Reference 开),按 Unity 规则会自动引用,但**首次编译若报 CS0246 / CS0012**,照其它测试 asmdef 改成 `overrideReferences: true` + `precompiledReferences: ["Google.Protobuf.dll"]` 即可。*(2026-10-20:已不成立。客户端 HEAD 的 `MmorpgClient.Tests.EditMode.Tianyong.asmdef` 已是 `overrideReferences: true` + `Google.Protobuf.dll`,2026-10-18 的 Unity batch 日志里也编出了 `Tianyong.dll`(客户端 `Logs/landing-fencing-20261018-20261018-011237/editmode-landing-guild.log`;那次 `-testFilter` 是 `LandingSyncClient|GuildClientTests|GuildUi`,只编译、没有运行 Tianyong 的用例)。2026-10-22 的 Unity 回归里 Tianyong 程序集 1125 例全过,见 §13 开头的回填。)*
- 端到端链路(login → Kafka gate-cmd → gate `PushToPlayerEventHandler` 按 session_id 找连接 → 客户端 msg 23)只做了静读。

**验证**:

1. 服务端,工作目录 `go/login`:`go build ./...` → `go vet ./internal/svc/... ./internal/logic/clientplayerlogin/...` → `go test ./internal/svc/ -run "GateCommand|PushTip" -count=1 -v` → `go test ./internal/logic/clientplayerlogin/ -run "TestNotifyEnterGameFailed|TestEnterGame_" -count=1 -v` → `go test ./... -count=1`。`gofmt -l` 只允许出现 `entergamelogic.go`(`enterGameSessionState` 的字段对齐差异是 HEAD 既有的)。
2. 客户端:Unity 打开工程无 CS 错误 → Test Runner 跑 `MmorpgClient.Tests.EditMode.Tianyong`。
3. 联调(两端都就位):a) 构造目标区 EnterScene 被拒 → 客户端数秒内回选服,状态栏显示"切换服务器失败,请重新登录(进入场景失败…)",login 计数 `entergame_failure_notify_total{stage="apply",outcome="sent"}` +1;b) 构造换连接后验票失败 → 状态栏只显示固定文案、不含 `token verify`;c) 传送到外区后打开地图窗,归属区出现在可去列表里;d) 普通登录同样构造一次 EnterScene 被拒,确认也是秒级收口而不是等 60s。

#### 12.5.6 S3L1-1 第二层出口 + 铸造重放识别(2026-09-21,未编译)

用户要求把剩余几条"按最标准的做",授权同时改服务端与客户端。设计稿经两名对抗复审(归属 / 活性)后按"必须改"项定稿,C++ / Go / 客户端三包落码并各自回修。**服务端未编译、未跑测试;客户端 Unity 未打开、EditMode 未跑。**下文行号是 2026-09-21 工作树的位置。

**更正 S3L1-1 的前提(§12.5.2 原文说"双重故障才触发、应答里区分不出已回滚 / 没回滚",两处都不够准):**

1. **主触发形态下源 scene 收不到 7。** scene_manager 的 zrpc 服务端超时:本地 `Timeout: 5000`(`go/scene_manager/etc/scene_manager_service.yaml:3`);K8s ConfigMap 没写 `Timeout`,落到 go-zero 默认 2000ms。两者都**不大于** `KafkaWriteTimeoutSeconds: 5`(同一 yaml `:32`)。Kafka 写超时或 Redis 挂起时,handler 还没走到回 7,调用方已拿到 DeadlineExceeded;C++ 生成的 gRPC 客户端对非 OK 状态只打日志、不回调(`scene_manager_service_grpc_client.cpp:141-153`)。源 scene 只能等 30s 应答看门狗。只有"秒拒"型失败(broker 明确报错、Redis 也秒拒)才会带回显式 7。所以出口不能只认"显式失败应答"。*2026-09-28:本地与 K8s 已统一为 Timeout 8000(§12.2),Kafka 写 / 归属查询在各自超时处返回的失败会以 7 当场送达;超出预算的(kafka-go 元数据查询挂起、go-redis 重试、同步建场景)仍走 30s 看门狗,"出口不能只认显式失败应答"的结论不变。同日起 C++ 生成客户端对非 OK 也会回调失败处理器(`docs/design/grpc-muduo-transport.md`),但交接路径上它只记日志、不作证据,结论同样不变(§13.0 约定 1)。*
2. **不需要双重故障。** go-zero 给 go-redis 设了 `MaxRetries=3`,go-redis 对读超时 / EOF 会把同一条 EVAL 原样重发。第一条腿的铸造 Lua(`luaMintEpochAndSetLocation`)首发其实已执行(epoch N→N+1、location 写成等待落点)、只是应答丢了时,重发读到 `cur ≠ ARGV[1]` 回 0,被当成 epoch 冲突(19):**既不发重定向、也不回滚**,旧场景人数也不扣——与"推重定向失败 + 回滚失败"同一个终态,只要一次 Redis 读超时。scene_manager 在铸造之后、写 Kafka 之前崩溃,也是同一终态(源端收不到应答)。
3. 回滚 Lua 同样会被重放:首发已回滚、应答丢了时,重发原先回 0 被记成"并发推进",调用方连旧场景人数都不还(人数漂移,现存小缺陷)。

**新契约(写进 §11.1 的客户端契约,以本节为准)**:`TravelToZone` 受理后,客户端只会看到三种结局之一——到达(msg 124);未成、原地恢复(`SendTipToClient`,已解冻);**未成且无法在原地恢复(owner_epoch 已被推进、玩家已不在本节点,又没收到放行应答)时,`SendTipToClient` 之后紧跟踢线 34(`GameKickPlayerRequest.reason.id` = 同一个 tip),实体销毁而不是解冻,客户端断线回选服重登**。tip 码是 `kZoneTravelTargetBusy`(3027)。`player_scene.proto:73-76` 的契约注释留到下一次改 proto 时同步(本轮禁改 proto)。

**C++ scene(`cpp/libs/services/scene/player/`)**:

- **证据枚举**:`travel_outcome::Evidence : uint8_t { kSucceeded, kFailed, kNoReply, kMarkWriteUnknown, kAnomalous, kCount }`(`system/player_lifecycle.h` 的 `travel_outcome` 命名空间),名表是平铺数组 `kEvidenceNames[]` + `static_assert(std::size(...) == kEvidenceCount)`,不用宏(AGENTS §11.2)。`ResolveTravelOutcome` 的 `bool replyWasSuccess` 换成 `Evidence`,不给默认值。调用点(`system/player_lifecycle.cpp`):进场路由就地落到本节点 `:764` 与同 zone 成功应答 `:2389` → `kSucceeded`;显式失败应答 `:2378` → `kFailed`;首次挂应答看门狗 `:2083` → `kNoReply`;写标记结果未知(EnterScene 根本没发出去)`:2004` → `kMarkWriteUnknown`;跨 zone 却"成功且无 redirect" `:2396` → `kAnomalous`。
- **证据不丢**:`ArmTravelReplyWatchdog(playerId, requestedAtMs, Evidence, std::string reason)` 按值捕获 id / 代际 / 证据 / 原因文本(§11.7,不绑对象);`ResolveTravelOutcome` 因 Redis 不可用 / 应答异常 / 命令发不出去的三处重挂都传**当前**证据,不再一律翻成超时。复审另查出"首次挂的 kNoReply 看门狗从不取消、会先到期"会把已到的应答证据盖掉(同 zone 成功会补一条假失败 tip、跨 zone 协议异常会被当成超时踢线),回修为:入口把非 `kNoReply` 的证据记到 `PlayerTravelHandoffComp.hasRecordedEvidence / recordedEvidence`(`comp/player_ownership_comp.h`,纯内存,每次 `StartTravelHandoff` 重新 emplace),裁决一律用 `travel_outcome::EffectiveEvidence`(记下的优先),MGET 回调里按回调那一刻的组件再取一次。
- **单条原子读**:DEL 标记之后那次 `GET owner_epoch` 改为单条 `MGET owner_epoch location`(`:2280` 附近)。应答必须是两元素数组、第 0 项只能是 STRING 或 NIL,否则按读失败处理:保持冻结、带原证据重挂看门狗。*2026-10-01 批注:GO-2(§13.7)起改为:DEL 与 MGET 合成一段原子取证脚本 `travel_outcome::kLuaJudgeTravelOutcome`(一次 EVAL,只删本次交接这一族标记);应答形状校验原样保留,处置从回调 lambda 搬进 `JudgeTravelOutcomeReply`。上一条里的"MGET 回调"现在指这个函数。*
- **epoch 没变**:`AbortTravelHandoff(..., notifyFailure = evidence != kSucceeded)`,与原语义一致(`:2204` 附近)。
- **踢线判据(epoch 已变、证据不是 kSucceeded 时,五条全部满足才踢)**:
  1. 跨 zone(`targetZoneId != GetZoneId()`);
  2. 证据是 `kFailed` 或 `kNoReply` —— 1、2 合为纯函数 `travel_outcome::ShouldResetClientOnGrant(crossZone, evidence)`;
  3. 实体上没有 `UnregisterPlayer`(纵深防御:玩家已在退出时会话由退出流程收尾,不依赖"退出优先会立即销毁交接中实体"这一具体实现,§12.6 若改退出流程也不受影响);
  4. location 能解析成 `storage::PlayerLocation`(缺失 / 解析失败不踢);
  5. location 是**本次交接自己第一条腿**写下的等待落点:`node_id` 为空、`zone_id == targetZoneId`(且非 0)、`location.owner_epoch ==` 同一次 MGET 读到的 owner_epoch(且非 0)—— 纯函数 `travel_outcome::IsAwaitingPlacementOfHandoff`。

  任一不满足只销毁,打 `LOG_WARN [ZoneTravel][ClientReset] not resetting client of player … : <原因>; … destroying only`。第 5 条是复审的 P2:同一会话上一条迟到的同 zone 换图请求(zrpc 超时后 handler 仍在跑)可能凭这次交接的活标记把会话改绑到本 zone 别的节点;错配应答同理。此时 epoch 也变了,但 location 落在具体节点上,踢线会断掉一条合法会话。
- **踢线动作**:匿名命名空间里的 `SendTipAndKickToClient(entity, tipId)`(`:200`):先 `PlayerTipSystem::SendToPlayer`,再经 `SendToPlayerClient` 发 `SceneClientPlayerCommonKickPlayer`(34)。**必须在 `DestroyDeposedPlayer` 之前**调(它会 `RemovePlayerSession`,之后两条都发不出去),实际调用点 `:2266` 附近。
- **为什么只对跨 zone**:第一条腿只推 `RedirectToGateEvent`、从不改绑 gate(A) 上的会话;重定向真送达时,客户端立即摘掉旧连接的处理器、连上新 gate 后关掉旧连接,gate(A) 随即给源节点发 ExitGame,实体先被"退出优先"销毁,走不到踢线。同 zone 放行靠 `RoutePlayerEvent` 把**同一个会话**改绑到目标节点,"没收到应答"常常是应答丢了、路由已经到了,踢线会误伤。
- **计数**:`travel_handoff_stats` 新增 `grantedClientReset`(Counters / Snapshot / Read),`[TravelHandoff]` 汇总行末尾追加 `granted_client_reset=`(`:238-252`)。它是 `granted_without_reply` 的子集。
- **共享解析**:location 键名收进 `player_ownership::LocationRedisKey`(`comp/player_ownership_comp.h`),解析收成 `player_ownership::ParsePlayerLocationElement`(声明在 `system/player_lifecycle.h`,定义在 `player_lifecycle.cpp:62`,原样搬自 `player_team.cpp` 的 `ParseLocationElement`)。没放进 ownership 头是因为它经 `player_frozen_comp.h` 被二十来个业务系统包含,不该带上 hiredis 与 `storage.pb.h`。`player_team.cpp` 只改为调用共享函数,MGET 命令本身不变。
- 契约注释已按新契约改写:`RequestZoneTravel` / `HandleTravelEnterSceneReply` / `DestroyDeposedPlayer` / `ResolveTravelOutcome` / `ArmTravelReplyWatchdog`(头文件)、`.cpp` 的链路总图与 `:139` 附近看门狗预算注释。
- 单测:`cpp/tests/cross_zone_test/cross_zone_test.cpp:506-596` 共 8 个 `TravelOutcomeReset.*`(跨 zone kFailed / kNoReply 才踢、其余证据不踢、同 zone 遍历全部证据都不踢、名表覆盖、等待落点正例与 5 个反例、记下的证据覆盖看门狗 kNoReply、没记时用带入证据)。

**Go scene_manager(`go/scene_manager/internal/`)**:

- **回滚 Lua 三态**(`logic/owner_epoch.go:150` `luaRollbackPlayerPlacement`):`1` = 本次回滚成功;`2` = 已经回滚过(location 恰为回滚目标原文,原文为空时键不存在;且 epoch 恰为 restoreEpoch)——**只在本次铸造过(`ARGV[3] ~= ARGV[4]`)时**返回;`0` = 被并发推进。非铸造回滚(同物理节点换图 / dev 旁路)证明不了"是本请求回滚的"(UpdateTime 秒级,同秒同目标字节相同),一律不返回 2。*2026-10-01 批注:GO-2(§13.7)起改为五种返回值:`-after`(bump 已回滚,after 是 INCR 的结果)/ `1`(keep 已回滚)/ `2`(bump 已回滚过,重放识别)/ `3`(凭标记铸造而所凭标记已不在,一个字节都不动)/ `0`(被并发推进)。"铸造过"不再用 `ARGV[3] ~= ARGV[4]` 表达,`ARGV[4]` 改为 `"bump"` / `"keep"`;epoch 不再退到 restoreEpoch,bump 是再 INCR 一格;keep(非铸造回滚与同节点 epoch 0 的铸造)照旧不返回 2。*
- `rollbackPlayerPlacement`(`:258`)仍返回 bool,调用方不变:err → `redis_error`(false);1 → `rolled_back`(true);2 → `already_rolled_back`(true,人数照还,修掉现存漏还);其它 → `superseded`(false)。日志统一前缀 `[RouteRollback] outcome=<…>`(**旧日志原文"route 回滚玩家位置/epoch CAS 失败""route 回滚检测到…"已不存在**)。不做应用层重试:go-redis 已重试 3 次;zrpc 超时后应答本来就到不了源端;回滚晚于源端裁决落地更糟。注释写明:"Redis 出错时源端会重置客户端"只对跨 zone 调用点(`handleCrossZoneRedirect`)成立;同 zone 调用点(`rollbackEnterSceneAfterRouteFailure`)的 `redis_error` 意味着哑连接(已知限制,见下)。*2026-10-01 批注:GO-2(§13.7)起:签名改为 `rollbackPlayerPlacement(svcCtx, log, playerID, placed, plan) (restored bool, echo uint64)`,返回值经纯函数 `classifyRollbackReply` 解读;新增 `marker_gone`、`plan_error` 两个 outcome;约定之外的返回值归 `redis_error`,不再混进 `superseded`。回滚若其实已执行(读超时一类),凭标记的那一支留下了回执,源端按回执采纳解冻,上面两种后果都不发生。*
- **铸造重放识别**(`logic/owner_epoch.go:80` `luaMintEpochAndSetLocation`,KEYS = owner_epoch / location / handoff,ARGV = 观察值 / 本次 location 原文(已带 epoch+1)/ 所凭标记原文):在 `return 0` 之前加判定——**仅当本请求带标记(`ARGV[3]` 非空)**,且 `cur == ARGV[1]+1`、当前 location 等于本请求要写的原文、handoff 标记仍等于所凭标记时,判为"本请求已生效",返回 `cur`(= 本该铸出的新 epoch),Go 侧按铸造成功继续(扣旧场景人数、发重定向 / 路由),Go 代码不用改。**为什么只对带标记的铸造**:不带标记的铸造(首次落点 / 等待落点)的 location 原文带的 UpdateTime 是秒级,同一秒、同一目标的两个并发请求字节完全相同,区分不开"我已生效"与"别人抢先写了同样的值";带标记时"标记仍在 + epoch 只前进一格 + location 原文一致"三条合起来能证明是本请求自己的写入。源端 DEL 标记之后不再认。*2026-10-08 批注:GO-2(§13.7)起,这里的"源端 DEL 标记"是源端的原子取证脚本删掉本族标记(原标记与转写出来的标记),删掉之后同样不再认;`luaMintEpochAndSetLocation` 的注释已在 `1d831acb5` 里改成这个说法,脚本本身没改。GO-2 另多出一条性质:本请求的落点已被 bump 回滚之后(epoch 已是观察值 +2),铸造 EVAL 的原样重发同样回 0 —— "epoch 只前进一格"不成立,不会把已回滚掉的落点重新认成"本请求已生效"。用例 `TestMintEpochLuaReplayAfterBumpedRollbackIsConflict`(未运行)。*
- **指标**:`scene_manager_enter_scene_rollback_total{outcome=rolled_back|already_rolled_back|superseded|redis_error}`(`metrics/metrics.go:262`,`ObserveEnterSceneRollback` `:410`),只有 outcome 一个标签。铸造重放识别另有 `scene_manager_enter_scene_mint_replay_recognized_total`(无 label,应恒近 0)与日志前缀 `[MintReplay]`:识别分支返回**取负的**新 epoch(≤ -2,不会与 -1 / 0 撞;凭标记放行时观察值 ≥ 1),`changesceneutil.go` 的 `decodeMintReply` 还原后计数(单测 `TestDecodeMintReply`)。*2026-10-01 批注:GO-2(§13.7)起 outcome 集合为 `rolled_back|already_rolled_back|marker_gone|superseded|redis_error|plan_error`,仍只有 outcome 一个标签。*
- **告警**:`deploy/k8s/scene-manager-alerts.yaml` 新增 `SceneManagerEnterSceneRollbackRedisError`(warning,`sum(increase(scene_manager_enter_scene_rollback_total{outcome="redis_error"}[10m])) > 0`,不设 `for`),注释分跨 zone / 同 zone 写了含义与处置。现共 18 条规则,**未经 promtool 校验**。*2026-09-29 批注(GO-2 三视角审查的修正;git 里这处改动在提交 `1d831acb5`,提交时间 2026-10-01):表达式改为 `outcome=~"redis_error|plan_error"`,`plan_error` 并入这条规则:它的终态与 `redis_error` 相同(没有回滚、本次落点留在 Redis),此前没有任何规则覆盖;按构造不可达,出现即代码缺陷,见 §13.7「与定稿规格的偏离与残余」第 4 条。规则数现为 19 条(§13.4 加了一条),这条不新增规则。*
- 单测(`logic/owner_epoch_test.go` 末尾追加,原有内容未动):`:1830` 回滚执行两次(铸造过 / 首次落点 oldRaw 为空 / 非铸造第二次回 false 且不计 already);`:1908` 铸造重放(带标记的第二次被识别、epoch 只加一;标记已撤回 / location 已被换 / 不带标记三种仍回 0);`:1985` 推 Kafka 与回滚同时失败 → 回 7、无 Redirect、epoch=2、location 停在 zone 2 且 node 为空、`redis_error` +1;`:2033` 从源 zone 重登落到未回滚的等待落点(注入真实归属查询;未映射子用例回 20 且状态不变)。

**客户端(`mmorpg-client`,`Assets/Scripts/Game/GameClient.cs`)**:KickPlayer(34)处理器(`:1611`)解析 `GameKickPlayerRequest.Reason.Id`(解析抛 `InvalidProtocolBufferException` 时记 LogError、按 0 处理、照样断线,fail-closed);新纯函数 `DescribeKickReason(reasonId)`(`:1069`,与 `IsTravelFailureTip` 同一判据)命中时以 `DescribeTravelTip(id) + "请重新登录。"` 作为 `DisconnectReason` 调 `DisconnectInternal`,否则维持原来的 `Disconnect()`(reason = null)。否则前一条 3027 的文案会被选服界面的通用断线文案立即覆盖(两条通常在同一次 Poll 里先后派发)。日志 `[gate] kicked by server reason=<id>`。EditMode 单测 2 条(`Assets/Tests/EditMode/Tianyong/CityTravelRequestTests.cs:161`、`:174`)。*(2026-10-20:本段和下面 CL-2 一条里的客户端行号都已漂移,请按名字查:`DescribeKickReason`、KickPlayer 处理器、`ValidateRedirectTarget`;用例 `ValidateRedirectTarget_LocalClockPastDeadlineStillPasses` / `ValidateRedirectTarget_AddressChecksStillReject`。)*

**同批收口的三条(用 git 核实,均未编译 / Unity 未跑)**:

- **CL-2**(客户端本机时钟拦截票据过期):随客户端自动保存提交 `2ca620e` 进库。`GameClient.ValidateRedirectTarget(ev, nowUnixSec, out pastDeadlineSec)`(`GameClient.cs:766`)抽成纯函数,`token_deadline` **只打日志、不拦截**,有效期以 gate(B) 用服务端时钟验票为准(过期回 token_expired 并关连接,现有收口路径覆盖);`pastDeadlineSec` 只供排查玩家时钟偏差。EditMode 单测 `CityTravelRequestTests.cs:204`、`:221`。
- **S7-1**(第一条腿 `scene_config_id = 0` 不预检):随服务端自动保存提交 `9ec87cf24` 进库。`rejectTravelToUnopenedMap`(`enterscenelogic.go:840`,调用点 `:362`)在 conf=0 时经 `defaultWorldConfID()`(`:1149`,World 表第一行,场景解析与预检共用这一个口径)解析默认大世界 conf 再查频道集合;World 表为空 fail-closed 回 1,Redis 读失败 fail-open(预检不是安全门)。单测 `owner_epoch_test.go:766`、`:824`。
- **CL-7**:`Assets/Scripts/Proto/Generated/SceneErrorTip.cs.meta` 已随 `2ca620e` 入库。

**残余风险**:

1. **同 zone 仍是哑连接**:同 zone 路由失败 + 回滚 `redis_error`、scene_manager 在铸造后写 Kafka 前崩溃,源端判"已放行"后只销毁不踢(同 zone 不踢是有意的,理由见上),gate 会话仍绑在源节点,玩家要等客户端自己断线重登。带标记的同 zone 铸造重放已能识别;不带标记的铸造重放仍回 19(login 发起的落点由 §12.5.5 的 3023 出口收口)。可选修法:gate 只接受会话当前绑定节点发来的 34(改 gate 手写段);或新增"路由失败且回滚失败"错误码。
2. **gate-cmd 消费滞后 >30s 时,迟到成功的传送会被踢回选服**:踢线走 scene→gate TCP 直达,先于 Kafka 上的 124 到达;数据不受影响,玩家多重登一次。K8s 下 zrpc 默认 2s 让"迟到"从"应答丢失"扩大到"任何超过 2s 的第一条腿",所以配 `Timeout` 列为上线前置(§12.2)。*(2026-09-28 已配 8000,见 §12.2)*
3. **无视 34 的客户端仍挂着**:scene 没有强制 gate 断开的 RPC。主触发形态下玩家要先冻满 30s 才会被踢。
4. **C++ 计数只进 `[TravelHandoff]` 汇总行**(30s、有变化才打),不进 Prometheus,`stress_summarize.ps1` 不解析(§10.3 / runbook G1)。*2026-11-27 订正:10-24 起已导出为 `scene_travel_handoff_*`(`player_ownership_metrics.cpp`,与汇总行共用 `kFields`),runbook G1 已补;`stress_summarize.ps1` 仍不解析。*
5. ~~铸造重放识别无指标~~ 已补:计数 `enter_scene_mint_replay_recognized_total` + 日志 `[MintReplay]`(见上文"指标")。
6. **重放误判**:凭同一份标记、同一秒、同一目标的两个并发请求(只有上游重复提交才会出现)会都被判成功,归属终态正确,代价是旧场景人数多扣一次、重定向 / 路由多发一条(客户端与 gate 对重复 124 去重)。非铸造回滚的第二次执行记为 `superseded` 返回 false,首发若其实已执行则人数不还,是有意的保守取舍。
7. **回滚晚于源端裁决**:单个回滚 EVAL 在 go-redis 重试下最坏约 4×(Dial 5s + 读写 3s)+ 退避,可超过 30s;已发到 Redis 的 EVAL 在客户端放弃后仍可能执行。location 会指回已无实体的源节点,重登可能被 18 挡住;"断线租约到期后 LeaveScene 清掉 location 自愈"**只在玩家离线满 30s、期间不重进时成立**(30s 内重进一律 ShortReconnect 并撤销租约),挂到 GO-3 / CL-5 名下,根因修复见 §12.6。*2026-10-01 批注:GO-2(§13.7)起:凭标记铸造的迟到回滚,会因源端已原子删掉本族标记而返回 `marker_gone`、一个字节都不动,不再把 location 指回没有实体的源节点;location 停在从未载入的目标(或等待落点)上,活性问题仍在,只是换了形态。不凭标记的铸造没有这层保护,本条对它仍成立。*
8. **tip 与 34 的到达顺序**:两条走同一个 RpcSession,大概率有序,但 `client_message_sender.h` 声明不保证。颠倒时客户端文案只看 34 自带的 reason,不受影响;34 先到则后到的 tip 已无连接可收。
9. **应答晚于 30s 且看门狗那次核实已带 kNoReply 裁决完**:无法补救,时序本身决定。
10. robot `travel_smoke_wire.go:41` 与 `travel_smoke_scenario.go:930-931` 的注释 / 失败文案仍按旧契约写"scene 已解冻"(失败文案 2026-12-07 改英文后为"scene has unfrozen the player"),对本路径不成立(robot 不在本轮授权范围)。

**验证(全部未执行,交 Gemini;C++ MSBuild 必须串行 `/m:1 /nr:false`)**:

1. Go,工作目录 `go/scene_manager`:`gofmt -l internal/logic internal/metrics` 无输出 → `go build ./...` → `go vet ./internal/logic/... ./internal/metrics/...` → `go test ./internal/logic/ -run "TestRollbackPlayerPlacement|TestMintEpochLua|TestEnterScene_CrossZoneRedirectKafka|TestEnterScene_LoginAtSourceZone|TestEnterScene_TravelWithoutMap|TestEnterScene_RouteFailure|TestPlacePlayerLocation" -count=1 -v` → `go test ./... -count=1`。重点看 `TestMintEpochLuaRecognizesReplayOfItsOwnWrite` 的带标记子用例与 `:1985` 那组(它依赖 `SetError` 之后的调用顺序,拿不准)。
2. C++:`cpp/libs/services/scene/scene.vcxproj` → `cpp/nodes/scene/scene.vcxproj` → `pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter cross_zone`:`TravelOutcomeReset.*` 8 个全绿,`HandoffMarkWithdrawQueue.*` / `CrossZoneFrozen.*` / `CrossZoneBagMarshal.*` 不变。`player_ownership_comp.h` 加了字段、`player_lifecycle.h` 新增 `<iterator>` 与 `storage` 前向声明,建议再跑一次不带 `-Filter` 的全量 `run_cpp_tests.ps1`(asset_op_system_test、currency、bag 等引用它们的工程都要能编过)。
3. `promtool check rules`(先取出 `scene-manager-alerts.yaml` 的 `spec.groups`):18 条无语法错误;本机没有 promtool 就如实记录。
4. 客户端:Unity 打开无 CS 错误 → Test Runner 跑 `MmorpgClient.Tests.EditMode.Tianyong.CityTravelRequestTests`,重点两条 `DescribeKickReason_*` 与 CL-2 的两条 `ValidateRedirectTarget_*`。
5. 故障注入:runbook B3(Kafka pause + 回滚注入 Redis 错误)。*(2026-10-08 批注:runbook v2.6 把 B3 拆成了 B3a / B3b / B3c / B3d,这里说的手法现在是 **B3b**。GO-2 起源端取证也是 EVAL,ACL 要在回滚失败之后尽快恢复,步骤以 runbook 为准。)* 另做一次"同 zone 换图成功应答到达那一刻让 zone Redis 不可用、再恢复":期望日志 `evidence=succeeded`(不是 `no_reply`)、不补发失败 tip。
6. 回归:基线 travel-smoke `TRAVEL_SMOKE_OK` 且 `granted_client_reset` 不变、不出现 KickPlayer;runbook B1 仍是"解冻 + tip,不踢线";另一台设备顶号时客户端仍显示原来的通用断线文案。

### 12.6 Z1 僵尸实体 + 断线释放标记(CL-5 / GO-5 的根因修复)—— 已落码(2026-09-21,C++ 未重新编译、未测试)

**状态:已落码(2026-09-21,用户授权"按最标准的做法做"),C++ 未重新编译、未测试;Go 侧配套(§12.6.9 的 epoch==0 铸造、§12.7 的 GO-5)未编译、未测试。**Codex 此前那次 `game.sln` 整体编译早于本批代码(提交 `440fe26b6` 与其后的工作树增量),不能算作本批的编译证据。实际实现与下文规格的偏差、M1–M15 的落点、复审回修、残余与 Gemini 验证清单见 **§12.6.10 落码记录**。12.6.1–12.6.9 保留为规格原文(只在状态处加注);规格与 §12.6.10 冲突时以 §12.6.10(= 代码实情)为准。下文 12.6.1–12.6.5 的行号是落码**之前**的 2026-09-21 工作树位置,已随落码整体漂移,查代码请用 §12.6.10 的行号。

> **2026-10-20 验证状态回填**:本批 C++ 已有编译与单测证据。`cross_zone_test` 随机全量 313/313 覆盖了 `ExitPersist*`、`ExitRelease*`、`HandoffMarkWithdrawQueue.*`、`TravelOutcomeReset.*`;Go 侧 `go/scene_manager`、`go/login` 全量单测也已通过。这些都是合并前源码上的结果,之后的回执(10-22 cross_zone_test 339/339 等)与限定见 §13 开头的同日回填。§12.6.10 清单里的实跑步骤(第 1、5–13 步及 11b 暂停 etcd)都没有按本清单做过;第 13 步里的 travel_smoke 只有 PROGRESS 10-17 那次严格往返 1/1,没有核对日志序列。`EtcdService::IsIdentityConfirmedFresh` 本身仍没有单测。

#### 12.6.1 发现:Z1 —— 真写盘的正常断线退出不销毁实体

- **事实链**:gate 断线回调对已绑实体的会话立即发 ExitGame(`cpp/nodes/gate/handler/rpc/client_message_processor.cpp:408-437`)→ `HandleExitGameNode`(`player_lifecycle.cpp:923` 起)只做三件事:挂 `UnregisterPlayer`、摘场景、`SavePlayerToRedis`,**不解绑会话**(解绑只发生在 `FinishExitAfterPersist` 的 `RemovePlayerSession` `:1061` 与 `DestroyDeposedPlayer`)。写盘落地后 `HandlePlayerAsyncSaved` 的退出分支里那段"防御性"判断(`:570-586`,HEAD `:540-556`,注释 "Defense in depth: if a reconnect rebound this entity to a live session…")看的是快照里的会话——**就是退出会话本身**——它仍在 `SessionMap` 里且映射到本玩家,于是判成"重连已取代退出",摘掉 `UnregisterPlayer` 后直接 return:`FinishExitAfterPersist` 不调、实体不销毁、快照更新(`:593-603`)也被跳过。只有 dirty-save 快路径(盘上已是同一份)会在 `HandleExitGameNode` 里同步 `FinishExitAfterPersist`(日志 `already persisted (dirty-save fast path); finishing exit inline`,`:967`)真正销毁。该代码块自 `8984fe841`(2026-04-21)起未改过。
- **实跑证据**(旧检出 `D:\luyuan\mmorpg`〔2026-12-08 更正:指本仓 `luyuan-cpp/xuanming-server-mmo` 当时的本机检出(AGENTS §9 按 GitHub 地址定位,不写死盘符)〕的二进制,代码块相同):`bin/logs/cpp_nodes/scene.20260906-071422.DESKTOP-I6DK28J.26760.log:207-233` —— 两名玩家 `ExitGame` → `Saving complete` → `ignoring stale UnregisterPlayer … live session 131073 / 131074 indicates reconnect superseded the logout intent`,之后两人都又被周期存盘(`:222`、`:233`),全程没有 `Destroying player`。`scene.20260905-225020.DESKTOP-I6DK28J.38476.log:231-242`:同一时刻两名玩家退出,走快路径的被销毁,真写盘的成了僵尸。
- **后果**:a) 泄漏 + 周期存盘空转(快照没更新,退出后第一次周期存盘必定再写一遍);b) 停机 drain 可能卡到看门狗(`main.cpp:158-182` 对"没有 UnregisterPlayer"的实体再次 `HandleExitGameNode`,又被同一分支判成活会话——**推断,未见日志**);c) 队伍系统 `HasLiveSession`(`player_team.cpp:90-105`)可能把离线玩家当在线(推断,是否可达拿不准);d) **回档**:僵尸静默下来(数据不再变化、一直走快路径)→ 玩家去别的节点玩、epoch 推进 → 某次首次落点挑回原节点,`PlayerEnterGameNode` 复用僵尸(`DiscardStaleHandoffEntity` 只丢"交接已发起"的实体),`EnterScene` 把 epoch 抬到最新,旧内存态成了真身,下一次存盘 CAS 通过、覆盖盘上更新的进度(推断,需实跑确认,频率拿不准)。
- **但今天的僵尸在几种竞态下反而在"补存"差额,不能简单改成"落地即销毁"(复审 P0)**:落地的 payload 未必等于销毁那一刻的内存,今天这些差额由僵尸之后的周期存盘补回(快照停在旧值,每次都重写)。三条确定可达的时序:(a) 停机 / 排空期间 gate→scene 的 muduo RPC 照收,`ProcessClientPlayerMessage` 不看 `UnregisterPlayer`,退出存盘在途时客户端操作照常改实体;(b) 战斗结算在线路径只防冻结、不防退出,应用后立即 `ClearPendingSettlementIfMatch` 给 battle 销账——上面那份日志里就有:退出存盘落地约 21ms 后 `结算已应用 … gold=22`*(2026-10-13 批注:这是当时日志文件里的中文原文;日志英文化后这一条现为 `[PlayerBattle] Settlement applied: … gold=…`)*,随后僵尸在 `15:15:43` 把它存了下来;(c) `redis_client.h` 在 Redis 回 ERROR(MISCONF / OOM / READONLY,连接不断)时会让同 key 的旧值覆盖新值或丢掉新值(`redis_client.h:477-496`、`:613-625`、`:735-747`),Redis 恢复后落地的是旧值。修成"落地即销毁"后这些差额变成永久丢失,断线释放标记(A1)还会把旧档认证成终态。

#### 12.6.2 CL-5 / GO-5 的根因

干净断线后 location 滞留、无人持有:`HandleExitGameNode` 不写 handoff 标记(`FinishExitAfterPersist` 只在有疏散票据时经 `DispatchEmergencyRelocate` 写),location 要等 login 显式传的 30s 断线租约(`session_manager.go:115`)到期后由 player_locator 调 `LeaveScene` 删除;30s 内重进一律判 ShortReconnect 并撤销租约(`session_manager.go:169-185`、`reconnectlogic.go`)。login 带的 SceneId 恒为 0,scene_manager 按最小负载挑频道、没有玩家亲和,挑到别的节点即 crossNodeHandoff → 无标记 → 18 → login 推 3023(§12.5.5)→ 客户端秒级回选服 → 再点又是 ShortReconnect……**同 zone 多节点是概率性 18,访客从归属区入口重登是确定性 18**(login 恒发 `ZoneId = 本 zone`)。挑回原节点时反而能进——复用的是 Z1 僵尸。§12.5.5 之前这个环就存在,只是每轮 60s;客户端冷却(方案 D)只是缓解。

#### 12.6.3 方案 A′ 最终规格(只改 C++ scene,不改 proto / Go / 客户端)

**第一步:Z1 修复(硬前置,单独一个提交)**

- 新纯运行时组件 `PlayerExitIntentComp { SessionId sessionAtExit; ExitCause cause; bool releaseMarkSuppressed; }`,与 `UnregisterPlayer` 成对挂、成对摘(挂在 `HandleExitGameNode`;摘在 `EnterScene` 第 0 步与"被取代"分支)。
- `ExitCause : uint8_t { kUnspecified, kClientDisconnect, kNodeShutdown, kSceneDrain, kIdentityConflict, kReleasedByTransfer, kCount }` + 平铺名表 + `static_assert`(§11.2)。`HandleExitGameNode(entity, ExitCause cause = kUnspecified)`,默认值 = 不写标记(漏标只会少写)。调用点:ExitGame handler → `kClientDisconnect`;`main.cpp` 停机两处 → `kNodeShutdown`;`scene_node_service.cpp` ReleasePlayer → `kReleasedByTransfer`;`EnqueueRelocateTicket` 加参数:`BeginEmergencyRelocateAll` → `kIdentityConflict`,`BeginSceneDrain` → `kSceneDrain`;`s2s_player_scene_handler.cpp` 来源不明保持默认。已在退出中又来一个原因:`kIdentityConflict` / `kUnspecified` 粘性置 `releaseMarkSuppressed`;`kReleasedByTransfer` 只在 scene 侧 dev 开关(与 `AllowUnsafeCrossNodeHandoff` 同步)开着时压制;其余保持原原因。
- 退出分支的判定顺序(替换 `:570-586`):
  1. **被取代**:当前绑定会话 ≠ `sessionAtExit` 且它在 `SessionMap` 里映射到本玩家(纯函数 `IsSupersedingSession(current, atExit, mappedToPlayer)`)→ 保持今天的行为(摘标记、保留实体),WARN 文案改为 "superseded by a newer session" 并计数;
  2. **意图组件缺失**(不该发生)→ fail-closed:沿用今天的"保留实体、摘 UnregisterPlayer",LOG_ERROR + 计 `exit_intent_missing`,**不写 A1**;
  3. **收敛判定**:刚落地的 message 与当前 marshal 相等(`dirty_save::IsEqual`,比对前剔除 `stresstest_probe` 的 `test_seq / test_sig`,否则压测构建永不收敛),**且** `MessageAsyncClient` 里该 key 没有在途 / 排队中的存盘(新增只读查询)→ `FinishExitAfterPersist`(随后 A1);
  4. **不收敛** → 先用 message 更新 `PlayerLastPersistedSnapshotComp`,再 `SavePlayerToRedis`,保留 `UnregisterPlayer` 与意图组件,等下一次落地再判;设轮次上限,超限 fail-closed 保留实体,LOG_ERROR + 计数,交停机看门狗裁决。
- **快路径同样受第 3 条约束**:`HandleExitGameNode` 的 dirty-save 快路径同步收尾(含 A1)之前,先查该 key 没有 saving / pending;不满足就改走一次真实存盘,落地后按上面的规则收尾(Z2 与复审 P3 同源)。
- **关掉退出中实体的改动入口**(让收敛可达):`ProcessClientPlayerMessage` 对带 `UnregisterPlayer` 的实体只放行 ExitGame;战斗结算在线路径把 `UnregisterPlayer` 视同离线(走锁校验 + `StorePendingSettlement`,不销账)。
- **redis_client.h 同 key 新旧颠倒**:修(直接发出新的全量快照时丢弃同 key pending 里的旧值;`QueueSaveForRetry` 与成功路径只发比刚处理那笔更新的值,Element 加每 key 单调序号),或至少以第 3 条的"无在途 / 排队"判据绕开;两者都做最稳。
- 行为变化(需知会):写盘退出之后实体真的销毁;同节点重登改为从 Redis 重载,不再复用僵尸;重登会按 `enter_gs_type` 触发 `PlayerLoginEvent`(其处理器目前全是 TODO,今天无实际影响)。

**第二步:A1′ —— 干净退出后写"断线释放标记"**

- 位置:`FinishExitAfterPersist` 里 `DispatchEmergencyRelocate` 之后、`RemovePlayerSession` 之前;`DispatchEmergencyRelocate` 改为返回"本次是否消费了疏散票据"。
- 纯函数 `DecideExitReleaseMark`,**全部满足才写**,任一不满足不写并按原因计数:实体有效;意图组件存在且 `cause ∈ {kClientDisconnect, kNodeShutdown, kSceneDrain}` 且 `!releaseMarkSuppressed`(生产口径下 `kReleasedByTransfer` 不粘性压制,由下面的 owner_epoch 条件把关;dev 开关开着时压制);本次没有消费疏散票据;`PlayerOwnerEpochComp.epoch != 0`;**本节点身份当前确认有效**(`tlsEmergencyRelocating` 为真期间一律不写,计 `skip_identity_conflict`;并由 Node / EtcdService 暴露只读信号:最近一次 keepalive 成功在 TTL/2 内、且不在重注册中);**不是"退出优先且 handoff 标记已写、EnterScene 可能在途"**(该分支不写,计 `skip_handoff_inflight`——否则在途 EnterScene 会用掉新标记,放行到一个会话已断的目标节点);**运行期开关打开**(默认开)。
  - **2026-12-07 补**:能写标记的退出原因现为 `kClientDisconnect` / `kNodeShutdown` / `kSceneDrain` / `kAdmissionSuperseded`(以 `exit_release_mark::IsReleaseCause` 为准)。`kAdmissionSuperseded` 是本节点更新世代的入场 SQL 已确认、却在栅栏阶段被拒时,取代并退出更早世代的实体;标记只消费实体缓存的原 H,新世代的 CAS 已落地或撤销已轮换时回 -2、不写;合并时不压制([scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §16)。后来加入的 `kRoleTradeFrozen`(交易封存)不写、合并时压制。
- 命令:Lua 条件写,`owner_epoch` 仍等于实体缓存的 E 才 `SET player:{id}:handoff "E:now_ms" EX 300`(值用 `HandoffRedisValue` 生成),走 `tlsRedis.GetZoneRedis()`(与存盘、A2、撤回同一条连接,FIFO)。回调只按值捕获 playerId 与标记原文(§11.7):1 计 `written`、0 计 `epoch_moved`、空应答 / ERROR / dispatch 失败计 `failed` 并 WARN;**一律不重试**。*2026-10-23 更正(r2-lc#2):同连接 FIFO 只保证"排在退出存盘之后",保证不了"不晚于下一任持有者":存活探测摘掉旧连接后,这条 EVAL 可能仍在内核重传、晚于新连接上的同节点重载才执行。现在的条件是缓存的原 H 资格 CAS 到 F(`kReleaseMarkLua`),见文末「r2-lc#1 / r2-lc#2」节。*
- 在途计数 `ExitReleaseMarksInFlight`,计入停机 drain 谓词(`main.cpp` 的 drained 条件与进度日志)与 `IsEmergencyRelocateDrained`,受 Node drain 看门狗约束。

**第三步:A2′ —— 新载入前原子"先核归属再删"继承来的标记**

- 发起:`scene_handler.cpp` 新载入分支,写入 pending 条目之后、`AsyncLoad` 之前;覆盖在途条目时拷贝旧条目的清理状态。`ctx.ownerEpoch == 0`(旧版路由)跳过、闸门放行。
- Lua:先 `GET owner_epoch`(缺键按 0),`≠ ctx.ownerEpoch` 立即返回 `-1`、一个标记都不删;相等时才删 `epoch ≤ N` 的标记,并用不同返回值区分四种结果:没有标记 / 删掉的是更旧代际 / 删掉的恰好是 `epoch == N` / 保留了更新代际(`inherit_absent` 等计数按此拆开)。写坏的标记一并删。*2026-12-05 批注:2026-10-23 起继承来的标记改由入场登记(`kRegisterFenceLua`)原子删掉,A2′ 只读核对(`kConfirmFenceLua`,回 0 / -1,不删键),上面几种"删掉…"的结果不再出现,`inherit_absent` 就是核对通过的次数;见文末「r2-lc#1 / r2-lc#2」节与 §12.6.10 偏差 9 / 11 的更正。* *2026-12-07 更正:结果码改按确认脚本的实际返回分类,只剩 `inherit_confirmed` / `inherit_stale` / `inherit_reply_error` / `inherit_reply_lost`,契约之外的整数按未确认处理;见文末「2026-12-07 A2′ 结果码收口与 M7 退役」节。*
- **闸门三态**(在 `HandlePlayerAsyncLoaded` 的会话取消判定之后、建实体之前):已确认(**针对本 `ctx.ownerEpoch` 的那一次 A2 返回了非 -1**,不能用 `max(已确认, 在途)` 覆盖)→ 建实体;EVAL 仍在途(含"GET 先发、A2 后发"——`AsyncLoad` 对在途 key 不重发 GET)→ 把载入结果暂存在 pending 条目里等应答再判;失败 → 有上限重发(例如 3 次、≤5s、单调时钟、带退避),期间保留载入结果,到期仍失败才拒绝。返回 `-1` → 一律拒建实体、回 `kEnterSceneFailed`、不补发。失败回调必须清掉 in-flight 标志。不对 `enter_gs_type == 0` fail-open。
- **载入被放弃时补写**:本 lifecycle 删掉过 `epoch == N` 的标记、却没建出实体(会话在载入期间被 ExitGame 取消、载入报 RedisError、闸门拒绝且 EVAL 应答为空;A2 应答比放弃晚到时由应答回调按 lifecycle 处理),按 A1 同款条件脚本补写一份(`owner_epoch == N` 才 `SET "N:now"`),只发一次、走同一连接。安全性同 A1:本 lifecycle 从未建过实体,盘上仍是上一任持有者的终态。*2026-10-23 更正:"走同一连接"不再是正确性前提,补写只消费被放弃那一轮登记的原 H,更后一轮登记之后迟到即被拒(见文末「r2-lc#1 / r2-lc#2」节)。* *2026-12-07:载入放弃补写整条退役(A2′ 只读、什么也没删,补写没有前提),见文末「2026-12-07 A2′ 结果码收口与 M7 退役」节。*
- 补发入口:只有 `RedisSystem` 的 1s 定时器(`RetryInheritedMarkClears(now)`,到期只看条目自己的 `nextRetryAt`)。原来还挂了 Redis 重连回调,重连时忽略退避立刻补发;负责人 2026-11-05 定「重连成功不做业务逻辑」,2026-11-11 删去(见 [断线重连总纲](infra-reconnect-overview.md) R14)。正确性一直靠闸门三态与截止拒绝,不靠补发时机;代价只是 Redis 恢复后最多晚一个退避间隔才重发。

**配套**:`exit_release_stats` 命名空间(written / epoch_moved / skip_cause / skip_suppressed_release / skip_suppressed_identity / skip_relocate / skip_epoch_unknown / skip_identity_conflict / skip_handoff_inflight / failed;inherit_deleted_older / inherit_deleted_exact / inherit_absent / inherit_kept_newer / inherit_epoch_mismatch / inherit_failed / inherit_refused / inherit_rewritten;exit_superseded / exit_intent_missing / exit_resave / exit_resave_capped),挂 `redis.cpp` 的 30s 快照定时器打 `[ExitRelease]` 汇总行(INFO,有变化才打);**写入 / 删除成功的逐条日志打 INFO**(验证步骤要看),失败 WARN,拒建实体 ERROR;player_id 不进任何指标 label。`player_ownership_comp.h` 与 `handoff_mark_withdraw.h` 的 handoff 键契约注释补上新写入方 / 删除方;`enter-scene-zone-routing.md` Offline-Return 补"干净断线也会写标记";告警 `SceneManagerEnterSceneHandoffAnomaly` 注释与 runbook 补 stale_marker 口径变化(见残余)。*2026-12-07:`inherit_*` 现行键名与补写计数的删除见 §12.6.10 偏差 7 的批注与文末「2026-12-07 A2′ 结果码收口与 M7 退役」节。*

#### 12.6.4 两名复审的必须改项及其处理

复审一(归属 / 数据一致性,判"可落但须改"):1 个 P0、1 个 P1、1 个 P2、6 个 P3。复审二(活性,判"可落但须改"):1 个 P2、7 个 P3。全部已并进 12.6.3,逐条如下:

| # | 来源 / 级别 | 问题 | 规格里怎么处理 |
|---|---|---|---|
| M1 | 归属 P0 | Z1 修复"第一次落地即销毁"时,落地内容未必等于内存(停机期间客户端操作 / 战斗结算 / redis_client ERROR 时新旧颠倒);今天这些差额靠僵尸补存,修后永久丢失,A1 还把旧档认证成终态 | 12.6.3 第一步:落地内容与当前 marshal 比对 + 无在途 / 排队才销毁,否则更新快照并重存,有轮次上限、超限 fail-closed 保留实体;关掉退出中实体的改动入口(客户端消息只放行 ExitGame、战斗结算视同离线);修 `redis_client.h` 同 key 新旧颠倒或以"无在途 / 排队"绕开;验证清单增加两条对应的故障注入 |
| M2 | 归属 P1 | A2 不核 owner_epoch:不铸造的同物理节点落点与凭 A1 标记的铸造可同时成功,节点为活会话建出"出生即被废黜"的实体,首次存盘被拒、进度丢失、玩家被踢(超时后重试的同一客户端即可触发) | A2 Lua 先核 `owner_epoch == ctx.ownerEpoch`,不等返回 -1、不删任何标记;闸门只认"本 epoch 那一次 A2 返回非 -1";-1 一律拒建实体、回 `kEnterSceneFailed`、不补发;GET 先发 A2 后发时等本 epoch 的 A2 应答;补纯函数用例"核对不过不删标记" |
| M3 | 归属 P2 | GO-3 并存窗口(失租未察觉、同号新进程已起)里 `kClientDisconnect` 的 A1 挡不住,会给新进程的同代持有留下有效标记 | A1 加"本节点身份当前确认有效":疏散中一律不写(`skip_identity_conflict`)+ Node / EtcdService 只读 keepalive 信号;做不到后者时残余里如实写明 |
| M4 | 归属 P3 | 快路径只比上次落地快照、不看同 key 在途 / 排队存盘,A1 可能在旧写未落地时写出标记 | 快路径收尾前查 saving / pending,不满足改走真实存盘,落地后按 M1 规则收尾 |
| M5 | 归属 P3 | GO-2 回滚后同一个 epoch 数值再被铸一次,两节点同持 E+1,A1 给后者未存盘进度开放行口;A2 的 epoch 核对也挡不住 | 记残余;GO-2 "铸过的 epoch 不回退"另起任务(§12.3 GO-2)。*2026-10-01 批注:GO-2(§13.7)已落码(未编译):回滚改为再 INCR 一格,任何值都不会被铸两次,本条残余随之消除* |
| M6 | 归属 P3 / 活性 P3 | ReleasePlayer 在铸造**之前**发出(先发 ReleasePlayer 后提交落点),"ReleasePlayer 只跟在铸造之后"的前提错;粘性压制会让落点失败时的玩家"无实体也无标记" | 生产口径不对 `kReleasedByTransfer` 粘性压制,改由 A1 的 owner_epoch 条件把关;dev 旁路由 scene 侧与 `AllowUnsafeCrossNodeHandoff` 同步的开关压制;`skip_suppressed` 拆成 release / identity 两个计数;"ReleasePlayer 打到活实体被静默踢下线"记残余(可选缓解:对非交接实体先 GET location,仍指向本节点就忽略——与 GO-2 有取舍,拿不准时保持现状) |
| M7 | 归属 P3 / 活性 P2 | A2 先删后建:载入被放弃(会话取消 / RedisError / 闸门拒绝)时标记没了、实体也没建,玩家重新掉进 18 环 | A2 返回值区分四种结果;ctx 记"本 lifecycle 删过 epoch==N 的标记";所有放弃出口与晚到的 A2 应答按 A1 同款条件补写一次。*2026-12-07 退役:删标记已移到入场登记,A2′ 只读,本条前提不再成立,见文末「2026-12-07 A2′ 结果码收口与 M7 退役」节* |
| M8 | 归属 P3 | 退出前发出的普通换图 EnterScene 仍在 scene_manager 排队,凭 A1 标记放行到一个会话已断的节点 | 记为 CPP-2 的一个新入口(残余),不为此推迟 A1 |
| M9 | 归属 P3 | 意图组件缺失时"按未被取代销毁是安全一侧"不成立(有 M1 差额即丢数据;真有新会话时踢掉活玩家) | fail-closed:保留实体、摘 UnregisterPlayer、ERROR + 计数、不写 A1 |
| M10 | 活性 P3 | A2 闸门遇 EVAL 错误零耐心;失败不清 in-flight;"同连接先 EVAL 后 GET 必已确认"不成立;R5 论据("断线后自动重发 GET")与 hiredis 实际行为(对挂起命令回空应答、`FailLoad(RedisError)`)不符 | 闸门三态 + 有上限重发(单调时钟、退避);失败回调清 in-flight;R5 论据改写成 ERROR 应答场景;残余写明"新铸 epoch 的落点被拒 = 与 CPP-2 相同的无实体状态";不对 `enter_gs_type==0` fail-open |
| M11 | 活性 P3 | "退出优先且交接 EnterScene 已发出"时,A1 的新标记可能被在途 EnterScene 用掉,把本可放行的局面变成卡住 | 该分支不写 A1,计 `skip_handoff_inflight`(复审给的选项 a;选项 b 的延迟表不采用,窗口极窄) |
| M12 | 活性 P3 | A1 上线后 `stale_marker` 会混入"上一任的释放标记还在、而新铸落点没载入"的登录重试,`SceneManagerEnterSceneHandoffAnomaly` 会指向错误原因 | 本节、告警注释、runbook 各补一条口径说明,排查先对照 `[ExitRelease]` 汇总行与 CPP-2 症状;压测复盘分开统计;后续(需 Go 授权)在铸造成功后 DEL 已消费标记 |
| M13 | 活性 P3 | 身份冲突 / 网络分区下迟到的 A1(黑洞连接里滞留的 SET)可在新进程接手后落地 | 记残余,注明同一场景下 X 迟到的存盘本身就会同代覆盖 X′(GO-3 既有问题,A1 只是多一个来源);可选收敛:A1 Lua 用 `redis.call('TIME')` 与 ARGV 毫秒比对、迟到数秒即拒(前提:Redis ≥5 且脚本走效果复制,需先确认)。*2026-10-23 更正:第二轮审计 r2-lc#2 证明同进程、身份正常时也会出现(存活探测摘连接后同节点短重连),后果是回档而不只是活性;已改由 `save_barrier.handoff_fence` 围栏在 Redis 端原子拒绝迟到写,不用 TIME,见文末「r2-lc#1 / r2-lc#2」节* |
| M14 | 活性 P3 | 回滚 / 新旧版本并存窗口:旧版 scene 没有 A2,新版停机写的标记 300s 内对旧版进程上的同代持有有效 | A1 运行期开关(默认开);回滚步骤:先关 A1 → 等 ≥300s(标记 TTL)→ 再回滚二进制 |
| M15 | 活性 P3 | 验证计划:第 8 步 `ACL -eval` 同时拒掉 scene_manager 的落点 Lua,会假通过;第 9 步 `CLIENT KILL` 卡不准;成功日志只打 DEBUG 看不到;缺 ECS 级 Z1 回归用例;"不改 Go"与可选改 `ownerepoch.go` 注释矛盾 | 第 8 步改为 scene 侧 dev-only 故障注入开关(让 A2 回调按 ERROR 处理),做不到就删;第 9 步删除;成功日志改 INFO 或看汇总行;补 ECS 级用例(直接操作 tlsEcs 的测试宿主,构造"退出会话仍在 SessionMap + UnregisterPlayer + 意图组件"断言实体被销毁;无 Redis 宿主里 A1 必须走 dispatch 失败分支、不增加在途计数);本方案**不改 Go**,删去 `ownerepoch.go` 注释那一项 |

#### 12.6.5 不采用的替代方案

| 方案 | 为什么不采用 |
|---|---|
| **B**:退出后调 `LeaveScene` 释放 location | `LeaveSceneRequest` 只有 player_id / scene_id / request_id / zone_id,`LeaveScene` 只比 SceneId;同节点重连不铸造、不改 location 字节,"迟到的释放"与"新一段持有"在 scene_id / node / epoch 上完全相同,改成 compare-and-delete 也分不开。迟到的释放删掉在线玩家的 location 后,下一次换图成了首次落点、跳过换手门直接铸造 → 回档 + 废黜。释放走 gRPC,与重登的 EnterScene 并发,挡不住;要安全必须给 location 加持有代次(改 proto + Go + C++) |
| **C**:login 无显式去向时发 `ZoneId=0` | 只覆盖访客;同 zone 多节点、停机、顶号都不管。等待落点有效期内第二条腿持续失败时引入 R8 乒乓(每次从 A 区登录都被送回 B 区再失败)。"短断线回访客区"与"干净登出回家"语义不同,是产品问题,可另议 |
| **D**:客户端冷却 ≥ 租约 | 只对"断线后等够 30s"有效;不覆盖顶号、停机(玩家仍连着,没有租约)、robot 与其它客户端;afk_pass 一旦启用租约变 300s 即失效;每次失败都要等 30s 以上。只作临时缓解 |
| **E**:scene_manager 同节点见到当前代际标记就改为铸造 | 省不掉 A2(A1 的 SET 可能晚于 scene_manager 的判定);会扩大 §12.1-A 残留标记的影响面:未确认撤回的旧标记 + 同节点顶号 → 铸造 → 活实体在路由到达前的周期存盘被 CAS 拒 → 不存盘销毁 |

#### 12.6.6 为什么本轮不落码(历史记录,已被 2026-09-21 的用户授权取代)

> 2026-09-21 用户明确授权落码 Z1 + A′(以及 §12.6.9 的 epoch==0 铸造与 §12.7 的 GO-5),要求"按最标准的做法做,不用等我"。下面三条理由里,第 1 条由授权解除;第 2、3 条(先复现 Z1、先有编译基线)没有被满足,而是改为**验证顺序**的硬要求:Gemini 必须先用修复前的二进制复现 Z1,再编译本批代码(§12.6.10 验证清单第 1–2 步)。

1. **范围明显扩大。**它已从"客户端加冷却"扩大为改动存盘 / 退出核心路径(`HandlePlayerAsyncSaved`、`HandleExitGameNode`、`FinishExitAfterPersist`、`ProcessClientPlayerMessage`、战斗结算在线路径)与 Redis 客户端重试队列(`redis_client.h`,头文件改动波及所有用到 `MessageAsyncClient` 的工程),约 10+ 个文件。AGENTS §10.2 要求"任务范围明显扩大"时停下等决策。
2. **复审要求先在编译好的构建上复现 Z1 再修**,而 Claude 不编译、不运行(AGENTS §10.1)。修法改变了"写盘退出后实体是否存在"这一基本行为,没有复现就落码,等于在看不见现象的前提下改核心路径。
3. **这批跨 zone 代码尚无任何编译基线**(§12.1–§12.5.6 全部未编译)。再叠一处核心路径改动,首次编译 / 首次联调的失败将无法定位到是哪一批引入的。

#### 12.6.7 落码顺序建议与验证清单(全部未执行)

> 2026-09-21:本批已一次落完(Z1 与 A′ 没有分成两个提交,都在 `440fe26b6` + 其后工作树增量里)。**实际执行以 §12.6.10 末尾的 Gemini 验证清单为准**,它按代码实情修正了下面的第 3、6、9 步(日志顺序、`inherit_deleted_exact` 只在同节点出现、M15 要求的 dev-only 故障注入开关没有实现)。下文保留为规格原文。

顺序:① 先把现有代码(§12.4 + §12.5.5 + §12.5.6 的验证清单)编译、跑通 → ② 用修复前的二进制复现 Z1 → ③ 落 Z1(单独提交)并回归 → ④ 落 A1′ / A2′(单独提交)。每一步由 Gemini 执行、结果回写本节。

1. **编译**:scene 库 → scene 节点 → cross_zone_test(改 `redis_client.h` 时先 engine,并编所有用到 `MessageAsyncClient` 的工程);MSBuild 串行 `/m:1 /nr:false`。
2. **单测**:`run_cpp_tests.ps1 -Build -Filter cross_zone`,新增纯函数用例(可写原因 / 各类跳过 / Merge 粘性 / 同一会话不算取代 / `IsSupersedingSession` / A2 核对不过不删标记 / 名表 / 两段 Lua 关键片段)+ ECS 级 Z1 回归用例(M15)全绿,既有 `HandoffMarkWithdrawQueue.*` / `CrossZone*` / `TravelOutcomeReset.*` 不变。
3. **复现 Z1(修复前二进制,单 scene 节点)**:robot 登录、改一点数据后断线。期望 `ignoring stale UnregisterPlayer … live session <退出会话>` 且无 `Destroying player`。修复后期望 `Player marked for unregistration` → `Destroying player`。
4. **M1 故障注入**:a) 退出存盘在途时注入战斗结算 / 客户端背包操作:修复后实体要么收敛后才销毁(看 `exit_resave`),要么操作被拒(退出中只放行 ExitGame),**结算不被销账后丢失**;b) Redis 返回 MISCONF(`CONFIG SET` 制造写错误)期间让一名"有周期存盘在退避中"的玩家断线,恢复后核对盘上是退出那一刻的内容。
5. **回归**:`robot login-test` 23/23;双 zone `travel_smoke` 期望 `TRAVEL_SMOKE_OK`。
6. **单节点 A1 / A2**:断线后 `GET player:{id}:handoff` 形如 `E:ms` 且 E == `GET player:{id}:owner_epoch`;30s 内重登后出现 A2 删除的 INFO 日志(或 `[ExitRelease]` 汇总行 `inherit_deleted_exact` +1),handoff 键为 nil。
7. **同 zone 两节点(`AllowUnsafeCrossNodeHandoff=false`)**:让 X 负载高于 Z,玩家在 X 上断线后立刻重登:无 18,owner_epoch 变为 E+1,Z 载入后 handoff 键为 nil。
8. **访客**:`dev-start-zones 1,2`,travel-smoke 去 2 区后断线,立刻从 1 区入口重登:落在 1 区、epoch +1、无 18,2 区旧场景人数已扣减。
9. **A2 fail-closed**:只用 scene 侧 dev-only 故障注入开关让 A2 回调按 ERROR 处理(**不要**用 `ACL SETUSER default -eval`,它会同时拒掉 scene_manager 的落点 Lua,假通过):期望有上限重发后拒建实体、回 3023、日志 `refusing`;关掉开关后重登成功。
10. **A1 跳过**:dev 旁路下跨节点换图,旧节点计 `skip_suppressed_release` 且无 SET;`BeginSceneDrain` 计 `skip_relocate`,改派不出现 withdrawn;交接 EnterScene 在途时断线计 `skip_handoff_inflight`。
11. **停机**:有在线 robot 时 SIGTERM scene 节点:每个玩家一条标记;"Shutdown persistence barrier complete" 出现在 A1 在途数归零之后,不靠看门狗。
12. **回滚演练**(M14):关 A1 开关 → 等 ≥300s → 换回旧二进制,期间无同代标记放行。
13. 失败时保留首个 error 及前后 20 行;不连续重试、不注释断言。

#### 12.6.8 残余风险(A′ 落地后仍存在)

- GO-3 在 300s 标记 TTL 之后的情形原样保留;CPP-2 类"location 指向一个从未载入玩家的节点"(交接在途时退出、M8 的排队换图、M10 新铸落点被拒)不因 A′ 消失。*2026-09-28:gate 侧已收口(§13.3,未编译:转发前核握手、有上限补发、超限推 3023 + 踢线 34 + 强关连接),但"location 指向一个从未载入玩家的节点"这个状态本身不变。GO-3 本轮不落,见 §13.9。*
- 身份冲突 / 网络分区下迟到的 A1(M13)与 GO-2 同值再铸(M5)只写进残余,各有另案。*2026-10-01 批注:GO-2 同值再铸已由 §13.7 消除(已落码,未编译);M13 不变。* *2026-10-23 批注:M13 已由 `handoff_fence` 围栏收敛(文末「r2-lc#1 / r2-lc#2」节)。*
- dev 旁路下 A1 的 SET 恰好晚于"无标记不铸造"的落点与新节点 A2 时会留下同代旧标记——只在 dev 下可能,由 scene 侧 dev 开关压制缓解。
- ReleasePlayer 先于落点到达活实体时的"静默踢下线"是既有问题(M6),A′ 只保证不再因此卡住。
- 退出存盘在途时重登仍回 18,这是正确的拒绝(盘上还不是最新),下一次重试即放行;客户端 2–5s 退避可选,不需要 ≥30s。
- 拿不准:Z1 回档时序与"队伍系统把僵尸当在线"的实际频率;停机 drain 卡看门狗目前是推断。
- ~~需要用户拍板:Z1 修复带来的行为变化(12.6.3 第一步末尾);访客短断线后从归属区入口重登 = 回家~~ **2026-09-21 用户已拍板**:Z1 修复连同其行为变化一并落码;访客重登去向改为"重连窗口内回原处(B),窗口外或主动登出回家(A)",见 §12.7(取代本条原先"= 回家"的默认)。
- ~~(2026-09-21 落码后新增)M3 身份探针比规格弱~~ **已收紧(2026-09-21 主会话追加)**:探针改用新增的只读查询 `EtcdService::IsIdentityConfirmedFresh`(`cpp/libs/engine/core/node/system/etcd/etcd_service.{h,cpp}`),四条全满足才判有效:lease 已授予、不在重注册中(keepalive 回 TTL≤0 之后到分配键 CAS 裁定之前一律判无效 —— 原探针在这段窗口里会因 `OnLeaseGranted` 把 ACK 时间置为 now 而误判有效)、注册流未停、最近一次 keepalive ACK 在 TTL/2 内(毫秒精度)。原先的三条差距(TTL 而非 TTL/2 且秒级截断、无重注册条件、租约未授予判有效)全部消除。**残余**:本地 ACK 在 TTL/2 内时 etcd 侧租约至少还剩 TTL/2,正常不会被接手;只剩租约被 etcd 提前撤销(人工 revoke / etcd 数据恢复)而本地尚未收到 TTL≤0 的窗口。同一窗口里旧进程迟到的同代存盘本身已会覆盖新进程(GO-3 既有问题),A1′ 只是多一个来源。新查询**没有单测**(`EtcdService` 的状态全是私有成员且依赖 `gNode`,测它要为测试开口子,违背 §11.2);验证靠 §12.6.10 清单里的重注册故障注入。
- **(落码后新增)A2′ 在路由不带 owner_epoch 时照样清**(改用不核对归属的脚本,§12.6.10 偏差 9),代价:这类路由删掉当前代际后载入又被放弃时不补写(不知道 N),只影响活性。
- **(落码后新增)活僵尸 / 退出被保留的实体遇到 epoch 跳 ≥2 才丢弃重载**(`player_exit_intent.h:208-211`),前提是正常运行中不存在"没有中间持有者却跳 ≥2"的路由;scene 侧没找到反例,scene_manager 的所有铸造路径**没有逐条核对,拿不准**。缓存 epoch 为 0 不判废黜:兼容窗口里一个真被废黜、缓存又是 0 的实体会被复用(该窗口里存盘本来就跳过 CAS,不是新开的口子)。*2026-10-01 批注:GO-2(§13.7)起这个前提不再成立:被回滚的铸造也消耗一个 epoch 值,例如本节点离开 location 之后的一次首次落点铸出 E+1、路由失败回滚到 E+2、再落回本节点铸出 E+3,中间没有人持有过。判据不变;此时丢弃重载属于安全方向,代价是这类实体丢掉尚未收敛的那段差额,`exit_deposed_on_reentry` 不再恒为 0(`player_exit_intent.h` 的 `IsDeposedOnReentry` 注释已同步,见 §13.7 设计残余)。*
- **(落码后新增)退出中实体上是否还有未识别的逐帧改动源**:已关掉客户端消息、战斗结算、运动学三个入口;若 `[ExitPersist] exit_resave_capped` 非 0,说明还有,实体会 fail-closed 保留(不丢数据,但没修干净),拿不准。
- **(落码后新增)epoch==0 同节点铸造的两条残余**见 §12.6.9(铸造 EVAL 重放回 19、补种受阻时持续 19)。

#### 12.6.9 与帮会二期 B4c(玩家存盘属主围栏)的分工(2026-09-21 约定)

帮会二期 B4c 要根治 K1(旧节点退出存盘迟到、覆盖新节点已 durable 的资产改动 → 帮会捐献的钱回到玩家手里 = 复制,`docs/design/guild-phase2/04-asset-channel.md` §4.35)。它不另造 token 围栏,改为在本文的 owner_epoch 机制上补缺口。双方核对后的结论与分工:

- **owner_epoch 已堵住的**:跨节点版 K1。新节点铸出 E+1 后,旧节点的 Redis 存盘(guard=E)被 Lua 拒,DBTask(epoch=E)被 db 的 applied_epoch 守卫拒。
- **没堵住的三处**(都在同节点、同 epoch 下,CAS 区分不开):
  - (a) `redis_client.h` 同 key 新旧颠倒:ERROR 重试 / 成功路径会把更旧的值发在更新的值之后。**B4c 负责修**,修法以 §12.6.4 M1 第 (3) 条为准,并顺带提供只读查询"该 key 是否有在途 / 排队中的存盘"(接口定稿前先与本线对齐),§12.6.3 的 Z1 修复与 M4 直接复用。
  - (b) Z1 僵尸被同节点重登复用 → 旧内存覆盖盘上新进度。**本线负责**(§12.6)。*2026-09-21 已落码待验证(§12.6.10):写盘退出收敛后真的销毁;退出被保留 / 活僵尸在 epoch 跳 ≥2 时丢弃重载(`DiscardDeposedEntityOnReentry`)。*
  - (c) GO-2 回滚让 epoch 退回、之后同值再铸。**本线负责**(§12.3,要改协议,待拍板)。*2026-10-01:已落码(未编译、未测试),见 §13.7:回滚改为再 INCR 一格,epoch 不退回、不会同值再铸。*
- **epoch==0**:C++ 存盘不带 guard(`player_lifecycle.cpp` 的 owner_epoch 段,计 `owner_epoch_unknown`),db 按 `legacy_zero` 放行。B4c 会让资产改动类 RPC 在 epoch==0 时回 RETRY(本线同意,fail-closed)。代价:卡在 0 的存量玩家(存量 location + 一直落回同节点)在换一次节点之前资产操作会一直 RETRY。~~**本线待办**:scene_manager 在观察值为 0 时即使同节点也铸造(`enterscenelogic.go` 的 `mint: !samePhysicalNode` 改为 `!samePhysicalNode || observedEpoch == 0`)。安全性:持有节点此刻存盘本就不带 guard,不会被新值拒;路由到达后其 comp 更新为新值。**等首次编译之后再做**,B4c 设计里列为依赖。~~ **已落码(2026-09-21,随 `440fe26b6` 提交;Go 未编译、未测试)**,实现比上面的一行改法更保守,偏差三处:
  - (a) **只在 owner_epoch 键与 location 里记的 epoch 同为 0 时才铸造**:`sameNodeZeroMint := samePhysicalNode && observedEpoch == 0 && currentLoc.GetOwnerEpoch() == 0`,`mint: !samePhysicalNode || sameNodeZeroMint`(`go/scene_manager/internal/logic/enterscenelogic.go:542-543`,理由注释 `:477-515`)。键读到 0 而 location 记着 N≠0 = 持有节点缓存着 N、只是键被单独淘汰(deploy Redis 为 allkeys-lfu;*2026-10-08 批注:这指本地 `deploy/docker-compose.yml` 的主 Redis,K8s 清单没设 maxmemory、不淘汰,口径同 §13.4*),此时铸出 1 会让持有节点带 guard=N 的存盘被拒、合法持有者被当废黜销毁。
  - (b) **这种情形先按 location 的 N 用 SETNX 补种键、不铸造**(`enterscenelogic.go:516-540`):补种出错回 8(`ErrRedis`),键已存在回 19(`ErrOwnerEpochConflict`,计 `epoch_conflict`),两种都先退回预占人数;补种成功后以 N 为观察值走不铸造的 CAS。*2026-10-08 批注(按合并远端 `4433668d52` / `b0f0760ac0` 之后的代码核对):换手门与第 3b 步的归属查询现在排在这段补种之前,3b 里新增了合服围栏拒绝 `ErrHomeZoneMerging`(21)。换手门只读,且与补种互斥(跨节点交接要求不是同物理节点,补种要求是);归属查询被拒时补种不再发生,location 与 owner_epoch 一个字节都不写。补种自身的三种结果与上文一致。(a)(b)(c) 三条里的 `enterscenelogic.go` 行号都已漂移,按 `sameNodeZeroMint` 与日志前缀 `[OwnerEpoch]` 检索。*
  - (c) **同节点 epoch 0 铸造后路由失败,只退 location、epoch 保留新值**(`restoreEpoch = placed.epoch`,`enterscenelogic.go:696-704`):没投递到时持有节点缓存仍是 0、存盘不带 guard,新值拒不了它;kafka-go 报错但 broker 已投递时缓存已是新值,退回 "0" 反而会让它之后的存盘被拒。代价:回滚后是"键=1、location 记 0",回滚 Lua 的 already_rolled_back 分支在 `ARGV[4]==ARGV[3]` 时不可达,go-redis 重发会被判 superseded、人数不退 —— 与既有"不铸造落点回滚"同类,不是新残余。*2026-10-01 批注:GO-2(§13.7)起这条并入回滚计划的 keep 模式(`planRouteRollback` 的 `keepMintedEpoch` = `sameNodeZeroMint`),行为不变:只退 location、epoch 保留铸出的 1、不回显。`restoreEpoch` 这个变量已不存在;"`ARGV[4]==ARGV[3]` 时不可达"现在的说法是"`ARGV[4]` 为 `keep` 时永不返回 2"。*
  - 单测(`go/scene_manager/internal/logic/owner_epoch_test.go`):`:614` `TestEnterScene_SameNodeSceneSwitchMintsWhenEpochIsZero`、`:656` `…ReseedsLostEpochKeyInsteadOfMinting`、`:694` `TestEnterScene_SameNodeReseedBlockedByZeroKeyRejectsWithoutErasingLocationEpoch`、`:731` `TestEnterScene_SameNodeZeroEpochMintRouteFailureKeepsMintedEpoch`;观察值非 0 不铸造的 `:582` 原样保留。**均未运行。**
  - 新残余:① 这次铸造不带 handoff 标记,铸造 Lua 没有重放识别;go-redis 在首发已执行、读超时后重发 EVAL 时回 19,目标 / 旧场景人数各漂一次、location 短暂指向目标场景,客户端重试即收口(`enterscenelogic.go:508-513` 注释);② (b) 中键值本身为 "0" 而 location 记着 N 时会持续回 19,直到持有节点带 guard 的存盘或干净登出把两边对齐(按现有写入方构造不出来,拿不准外部有没有单独写 "0" 的);③ 同落点重连(`samePlacement`)在第 4 步提前返回,不走这条铸造,存量 epoch 0 玩家要等一次换图 / 干净登出才会铸造,B4c 的资产 RPC 在此之前仍回 RETRY。
  - `owner_epoch.go:31-37` 文件头"持有者没换就不许推进"一段**没有**同步补"唯一例外"(go-sm 包无权改该文件),注释与代码暂不一致,待有授权的会话补一句"唯一例外:同节点、观察值 0、location 记的 epoch 也是 0 时铸造,见 §12.6.9"。*2026-10-01 按 HEAD 核对:已补上,`owner_epoch.go` 文件头现有"唯一例外(2026-09-21,cross-zone-scene-travel.md §12.6.9)"一段;GO-2 另在同一段前写明 bump 回滚是另一种"持有者没换也推进"的情形。*
- **文件边界**:B4c 改 `redis_client.h`、`asset_op_system.cpp`、告警规则与一个连真 Redis 的围栏用例;`HandlePlayerAsyncSaved` / `HandlePlayerSaveRejected` 原则上只读,若必须改会先与本线对齐。本线不碰 `asset_op_system.cpp`;B4c 不碰 Z1、GO-2 与 `go/scene_manager`。
- **durable 判定的约束**(给 B4c 的提醒):存盘被 guard 拒之前活实体仍在服务、仍会改资产,这些改动随 `DestroyDeposedPlayer` 丢弃;且同 key 有更新 pending 值时旧值落地不发布 `save_callback_`(`redis_client.h` 约 :738-744)。资产操作的 durable 只能认"包含这笔操作的那一份"的落地回调。
- **日志耦合(本线承诺)**:`HandlePlayerAsyncSaved` 退出分支的 WARN 原文 `save outran reconnect lease`(`player_lifecycle.cpp` 约 :564,就在 Z1 要重写的防御判定一段里)被帮会 B4c 的值班 LogQL 引用(`docs/ops/cross-zone-failure-test-runbook.md` §9)。**Z1 落码时保留这条日志原文;非改不可时同批改 runbook §9 并知会帮会线。** B4c 在 runbook 末尾追加了 §9(v2.3),不改既有表格与判定,只在场景 E"唯一一处预期非 0"那句补了"限故障注入场景"的括注。**2026-09-21 落码后的实情**:原文 `save outran reconnect lease for player ` 一字未改(`player_lifecycle.cpp:1246`),runbook §9 未动;口径有一处变化需知会帮会线 —— Z1 修复后一次退出可能落地多次(重存轮次、超限保留后的周期存盘 / rekick),代码用意图组件上的 `leaseOverrunWarned` 去重,**每次退出只打一条**(`player_lifecycle.cpp:1235-1250`,`player_exit_intent.h:64-66`),所以 LogQL 计的仍是"事件数"而不是"落地数";意图组件缺失(fail-closed 分支)时无处去重,照旧每次落地都打。
- **B4c 已落的部分**(2026-09-21,未编译,由帮会线提交):`redis_client.h` 的 EnqueueSave 顶替分支(维持"同 key 在途 ≤1、排队 ≤1、排队比在途新")与 `HasUnsettledSave(const MessageKey&) const`(在 `save_callback_` 里调用恒为 false;只看两条存盘队列)——§12.6.3 的 Z1 修复与 M4 直接复用它;用例在 `cpp/tests/currency_test/currency_test.cpp`。门禁写在 `docs/design/guild-phase2/08-save-owner-fence.md` §8.3:共享 / 预发环境开启帮会资产操作前,Z1 与 GO-2 的修复须已落地(第 2、3 条)。
- **同类既有残余(归 login 批次,两线都不改)**:login 预加载 EXISTS → 无条件 SET(`ensure_player_all_data_async.go`、`sync_loader.go` 的 `rc.Set`),Redis 丢键且玩家在线时可用旧数据盖掉已 durable 的 blob;修法为 SetNX。记录在帮会 08 §8.4。

#### 12.6.10 落码记录(2026-09-21;C++ 未重新编译、未测试,Go 未编译、未测试)

代码分四包落码(C++ Z1、C++ A′、Go scene_manager、Go login),每包经"编译级静读 + 语义 / 归属 / 活性"对抗复审后回修;四包复审都已完成并回修,没有"复审未完成"的包。主体随用户手动提交 `440fe26b6`(提交说明"按用户明确要求先保存进度")进库,A′ 复审回修的增量在其后的工作树里(`cpp/` 下 8 个文件,未提交)。工作流结束后主会话对 `go/scene_manager` 又做过手工修正(见 §12.6.9 的 (a)(b)(c)),以代码为准。下文行号全部是 2026-09-21 工作树位置。

**落点速查**

| 部分 | 位置 |
|---|---|
| 意图组件 + 纯函数 | `cpp/libs/services/scene/player/system/player_exit_intent.h`:`ExitCause : uint8_t` + `kExitCauseNames` + static_assert `:34-82`;`IsSupersedingSession` `:112`;`MergeExitCause` `:145`;`DecideAfterPersist` `:172`;`ShouldRekickExhaustedExit` `:186`;`IsDeposedOnReentry` `:208`。**路径是 `player/system/`,不是交付说明早先写的 `player/comp/player_exit_intent_comp.h`** |
| A1′ / A2′ 纯判定与 Lua | `cpp/libs/services/scene/player/system/exit_release_mark.h`:`DecideExitReleaseMark` `:112`;`kLuaWriteIfOwnerEpoch` `:167`;开关 `:227-236`;`kLuaInheritClear` `:245`;`kLuaInheritClearUnknownEpoch` `:266`(*2026-12-05 删除:没有调用方*);`DecideAbandonedRewrite` `:378`;`DecideInheritGate` `:414`;重发上限 `:436-449`。*2026-12-07:`kLuaInheritClear` 别名与 `DecideAbandonedRewrite` 已删,A2′ 直接用 `handoff_sql_barrier::kConfirmFenceLua`;`kLuaWriteIfOwnerEpoch` 别名同日删除,条件写直接用 `handoff_sql_barrier::kReleaseMarkLua`;同日 A2′ 改名,`DecideInheritGate` → `DecideFenceConfirmGate` 等,见「2026-12-07 A2′ 改名」;行号以现码为准* |
| 退出分支(Z1) | `player_lifecycle.cpp:1222-1364`(`HandlePlayerAsyncSaved`);WARN 原文 `save outran reconnect lease` 在 `:1246` |
| 退出发起 / 快路径 | `player_lifecycle.cpp:1730-1883`(`HandleExitGameNode`,M4 在 `:1827-1842`) |
| A1′ 写标记 | `FinishExitAfterPersist` `:1952-1960`(改派 → A1′ → 摘会话 → 销毁);判定采集 `:716-767`;条件写 `:654-709` |
| A2′ 清标记 | 发起 `cpp/nodes/scene/handler/rpc/scene_handler.cpp:257`(守护段内)→ `BeginInheritedMarkClear` `player_lifecycle.cpp:3397`;发送 `:959`;应答 `:844`;闸门 `:1112-1133`;重发 / 截止 `:3433`,由 `cpp/libs/services/scene/core/system/redis.cpp:43`(重连)与 `:57`(1s 定时器)驱动。*2026-12-07:A2′ 只读确认、不清标记(继承标记由入场登记删),现名 `BeginFenceConfirm` / `RetryFenceConfirms`(见「2026-12-07 A2′ 改名」);重连驱动 2026-11-11 已删,只剩 1s 定时器;行号以现码为准* |
| 汇总行 | `EnsureExitStatsTimer` `player_lifecycle.cpp:305-342`(`[ExitPersist]` 与 `[ExitRelease]` 两行,30s,有变化才打) |
| 各退出原因调用点 | `player_lifecycle_handler.cpp:38` kClientDisconnect;`main.cpp:163`、`:194` kNodeShutdown;`scene_node_service.cpp:176` kReleasedByTransfer;`player_lifecycle.cpp:2028` kIdentityConflict、`:2050` kSceneDrain;`s2s_player_scene_handler.cpp:45` 保持默认 kUnspecified |
| 单测 | `cpp/tests/cross_zone_test/cross_zone_test.cpp` 共 46 个 `ExitPersist*` / `ExitRelease*`(ECS 级 `ExitPersistEcs.*` 在 `:801-1005`,`ExitReleaseEcs.RouteWithoutOwnerEpochStillWaitsForTheClear` `:1382`) |

**实际实现与规格(12.6.3)的偏差,逐条**

1. **"被取代"分支不再 return**:摘 `UnregisterPlayer` 与意图组件、保留实体,快照照常在函数末尾更新(`player_lifecycle.cpp:1263-1283`、`:1372-1376`),因为那份字节确实落了盘。WARN 文案改为 `superseded by a newer session`(metric=exit_superseded)。**旧文案 `ignoring stale UnregisterPlayer` 只会出现在修复前的二进制里。**
2. **意图组件字段比规格多**:`suppressedBy`(把压制计数拆成 release / identity / unspecified)、`resaveRounds`、`travelHandoffMarkIssued`(M11 的另一条入口,`HandlePlayerAsyncSaved` 的"退出优先"分支摘交接组件时置位,`:1194-1202`)、`leaseOverrunWarned`(见 §12.6.9)。
3. **新增"退出即冻结运动学"**:`StopMotionForExit`(`:1692`,在 `HandleExitGameNode` 第一次存盘之前调用,`:1811`)清零 Velocity / Acceleration。规格没有这一条;不清的话 MovementSystem 逐帧推进 Transform,落地内容永远追不上内存,Z1 会以"超限保留"的形态回来。
4. **超限保留后新增第二个出口**:再来一次退出请求(停机 exitAllPlayers / s2s LeaveScene / 排空 / 疏散),且轮次已到上限、无未落地存盘时,补发一次存盘并清零轮次(`ShouldRekickExhaustedExit`;`:1759-1782`,计 `exit_exhausted_rekick`)。停机时周期存盘已取消,没有它就只剩看门狗。
5. **新增"再入时丢弃被废黜的旧实体"**:`DiscardDeposedEntityOnReentry`(`:2837`,调用点 `scene_handler.cpp:200-205`)。路由带来的 owner_epoch 比实体缓存值**至少大 2**(= 中间有别的持有者)时,不论实体是退出中还是没退出的活僵尸,都不存盘销毁、从 Redis 重载;恰好 +1 照常复用;缓存为 0 不判(兼容窗口)。这是对 §12.6.1(d)"僵尸被复用成真身 → 回档"的直接防线,规格里没有。计 `exit_deposed_on_reentry`。
6. **M4 是"强制写一次",不是"等在途存盘"**:快路径判"不用写"、但该 key 还有未落地存盘时,调 `SavePlayerToRedisImpl(player, false)` 真写一次;真写也发不出去(交接已发起)时不同步收尾,等那笔在途存盘落地(`:1827-1842`,计 `exit_fastpath_deferred`)。
7. **汇总行位置与键名**:不挂在 `redis.cpp` 的 30s 快照定时器上,由 `player_lifecycle.cpp` 自己挂(`EnsureExitStatsTimer`,第一次有玩家退出或第一次发起 A2′ 时挂)。`exit_*` 计数在 **`[ExitPersist]`** 行,不在 `[ExitRelease]` 行。实际键:
   - `[ExitPersist] exit_superseded exit_intent_missing exit_resave exit_resave_capped exit_exhausted_rekick exit_fastpath_deferred exit_client_msg_rejected exit_deposed_on_reentry`(`:333-340`);
   - `[ExitRelease]` 先按判定名表输出 `attempted`(= 判定为"写"的次数,不是写成功数)、`skip_disabled`、`skip_entity_invalid`、`skip_intent_missing`、`skip_cause`、`skip_suppressed_release`、`skip_suppressed_identity`、`skip_suppressed_unspecified`、`skip_relocate`、`skip_handoff_inflight`、`skip_epoch_unknown`、`skip_identity_conflict`,然后 `written epoch_moved failed`,再按 A2′ 结果名表 `inherit_absent inherit_deleted_older inherit_deleted_exact inherit_kept_newer inherit_deleted_malformed inherit_epoch_mismatch inherit_reply_error inherit_reply_lost`,最后 `inherit_failed inherit_refused inherit_rewritten inherit_rewrite_skipped inherit_rewrite_failed inherit_rewrite_dropped_node_holds inherit_rewrite_handed_over`(`:274-303`)。规格的 `skip_suppressed` 拆成了三项。*2026-12-05:末项改名 `inherit_rewrite_dropped_newer_load`(位置不变),见偏差 11 的更正。* *2026-12-07:A2′ 结果名表改为 `inherit_confirmed inherit_stale inherit_reply_error inherit_reply_lost`,`inherit_rewrite*` 六项随 M7 退役删除,行尾只剩 `inherit_failed inherit_refused superseded`;见文末「2026-12-07 A2′ 结果码收口与 M7 退役」节。*
8. **`save outran reconnect lease` 每次退出只打一次**(原文不变),见 §12.6.9。
9. **A2′ 对不带 owner_epoch 的路由不再跳过**:规格写"`ctx.ownerEpoch == 0` 跳过、闸门放行";复审(归属 major)指出跳过会让上一任的 A1′ 标记在新持有期间一直有效。实现改为发 `kLuaInheritClearUnknownEpoch`(不核对归属、永不返回 -1,只删代际 ≤ Redis 当前 owner_epoch 的标记,`exit_release_mark.h:266-278`;选择逻辑 `player_lifecycle.cpp:996-1001`),闸门同样等它确认(`DecideInheritGate` 去掉了 0 直接放行,`exit_release_mark.h:414-430`)。代价:这类清理删掉当前代际后、载入又被放弃时不补写(不知道 N)。*2026-12-05 更正:这一条描述的机制已不存在。2026-10-23 起继承来的标记由入场登记(`kRegisterFenceLua`)原子删掉,A2′ 只读核对本轮登记的资格原件(`kConfirmFenceLua`,回 0 / -1,不删键);`owner_epoch` 为 0 的路由在角色登记就被拒(`RoleAdmissionSystem::RequestEnter`),建不出待入场条目、走不到 A2′。`kLuaInheritClearUnknownEpoch` 后来只剩 `return -1`、没有任何调用方,2026-12-05 删除;闸门对 0 照旧 fail-closed(确认脚本对 0 只回 ERROR),由单测 `UnknownEpochCannotBorrowCurrentHolder` 与 `RouteWithoutOwnerEpochStillWaitsForTheClear` 守住。*
10. ~~M3 探针比规格弱~~ **已收紧**:探针改用新增的 `EtcdService::IsIdentityConfirmedFresh`(lease 已授予 / 不在重注册中 / 注册流未停 / ACK 在 TTL/2 内),见 §12.6.8。改了 engine 文件 `etcd_service.{h,cpp}`(只加一个 const 只读查询,不改任何既有行为)。
11. **M7 晚到应答补写加了"不覆盖更新一轮的持有者"**:已放弃那一轮的 A2′ 晚到、确认删掉(或可能删掉)epoch==N 的标记时,本节点已有该玩家实体 → 丢弃补写;有更新一轮的待入场条目 → 把补写交给它;都没有 → 当场补写(`DecideAbandonedRewrite`;`player_lifecycle.cpp:875-910`)。同节点重登不铸造,两轮同为 N,只靠 owner_epoch 条件拦不住。*2026-12-05 更正:"把补写交给它"与代码不符,代码一直是**丢弃、不转交**。理由:补写只消费被放弃那一轮登记的原 H(`InheritClearState::holderFence`),更新一轮的登记已经把它换掉,转交过去脚本也只会回 -2;更新一轮也放弃时,只按它自己的记账、用它自己登记的原 H 补写。枚举 `kHandToNewerLoad` 改名 `kDropNewerLoadPending`,计数 `inherit_rewrite_handed_over`(从没有地方加过,恒为 0)改名 `inherit_rewrite_dropped_newer_load` 并从这天起真正计数,位置不变。少一枚标记只影响活性:一次跨节点重登先回 18,scene_manager 随即请求释放并补凭证(location-release-binding.md §12),不回档、不盖档。另:A2′ 改为只读核对之后,记账"删掉过当前代际"只剩确认应答丢失(结果未知)这一种,见 `exit_release_mark::MayHaveDeletedCurrent` 的注释。* *2026-12-07:应答丢失时只读的 A2′ 什么也没删,这一种也不成立;补写、`DecideAbandonedRewrite` 与 `MayHaveDeletedCurrent` 一并删除,见文末「2026-12-07 A2′ 结果码收口与 M7 退役」节。*
12. **闸门重发参数**:首发 + 3 次重发共 4 次,且从首发起 ≤5s(单调时钟),退避 250→500→1000ms,由 1s 定时器驱动(2026-11-11 起重连回调不再提前补发,R14);在途超过截止同样拒绝(黑洞连接不回空应答)。
13. **退出中实体的客户端消息**:除 ExitGame 外一律丢弃,回 `kFeatureUnavailable`(1006,common 段现成的业务拒绝码;tip 表没有"正在退出"专用码,按规定不新增),计 `exit_client_msg_rejected`(`scene_handler.cpp:488-501`)。战斗结算:退出中视同离线,走 `StorePendingSettlement`、不销账(`player_battle.cpp:1463`、`:1557`)。
14. **开关**:scene 侧 dev 旁路用环境变量 `SCENE_DEV_UNSAFE_CROSS_NODE_HANDOFF`(默认关,须与 scene_manager 的 `AllowUnsafeCrossNodeHandoff` 同步打开),`HandleExitGameNode` 合并原因时读它(`:1753`)。A1′ 总开关 `SCENE_EXIT_RELEASE_MARK` 默认开,进程内第一次用到时读一次,并打 INFO `[ExitRelease] SCENE_EXIT_RELEASE_MARK=… -> on|off`(`:533-547`)。
15. **没做的规格项**:
    - M15 要求的"让 A2′ 回调按 ERROR 处理的 dev-only 故障注入开关"**没有实现**。按 M15"做不到就删",验证清单改用 CLIENT PAUSE 撑截止(见下)。
    - M13 的 `redis.call('TIME')` 收敛没做。*2026-10-23:不再需要,改由 `handoff_fence` 围栏收敛(文末「r2-lc#1 / r2-lc#2」节)。*
    - ~~以下三处没改~~ **已由主会话补齐(2026-09-21)**:M12 要求的告警 `SceneManagerEnterSceneHandoffAnomaly` 描述(`deploy/k8s/scene-manager-alerts.yaml`,`stale_marker` 会混入上一任释放标记的登录重试、先对照 `[ExitRelease]`)、`handoff_mark_withdraw.h` 的键契约注释(A1′ 不进待撤回表、A2′ 按 owner_epoch 清)、`enter-scene-zone-routing.md`(规则 2 与 Offline-Return 改为 GO-5 后的行为,含"干净断线也会写标记")。另补 `owner_epoch.go` 文件头的"唯一例外"(epoch==0 同节点铸造)。
16. **子代理越出包授权的一处**:`redis.cpp:43`、`:57` 的两处 `RetryInheritedMarkClears` 调用不在 C++ Z1 包的授权清单里,但位置正是 12.6.3 第三步规定的,已随 `440fe26b6` 提交。**保持现状**(用户已授权本线"按最标准的做法做、不用等我";挪走就得在 `player_lifecycle.cpp` 自挂 1s 定时器,与 §12.1-A 撤回的挂法分家)。

**M1–M15 落实位置**

| # | 落实 | 位置 |
|---|---|---|
| M1 | 比对后才销毁 + 重存(上限 5 轮,超限 fail-closed 保留)+ 关掉客户端消息 / 战斗结算 / 运动学三个改动入口;复用 B4c 的 `HasUnsettledSave` | `player_lifecycle.cpp:1296-1362`、`:478-507`(marshal 与剔探针比对)、`:490-494`、`:1692` / `:1811`;`scene_handler.cpp:488-501`;`player_battle.cpp:1463`、`:1557` |
| M2 | A2′ 先核 owner_epoch,不等返回 -1、一个都不删;闸门只认本 epoch 那一次;-1 拒建、回 `kEnterSceneFailed`、不补发 | `exit_release_mark.h:245-258`、`:414-430`;`player_lifecycle.cpp:932-953`、`:794-817` |
| M3 | 疏散中不写 + `EtcdService::IsIdentityConfirmedFresh` 探针(lease 已授予 / 不在重注册中 / 注册流未停 / ACK 在 TTL/2 内;2026-09-21 收紧,见 §12.6.8) | `player_lifecycle.cpp:558-565`;`main.cpp:83-91`;`etcd_service.{h,cpp}` `IsIdentityConfirmedFresh`;`exit_release_mark.h:154-157` |
| M4 | 快路径有未落地存盘时强制真写 | `player_lifecycle.cpp:1827-1842` |
| M5 | 记残余(GO-2 另案) | §12.6.8 |
| M6 | 生产不对 `kReleasedByTransfer` 粘性压制;dev 开关开着时压制;压制计数拆三项 | `player_exit_intent.h:125-155`;`exit_release_mark.h:130-141`;`player_lifecycle.cpp:550-553`、`:1753` |
| M7 | 结果五分类;`rewriteEpoch` 记"删过 N";三个放弃出口与晚到应答补写,加 `DecideAbandonedRewrite`。*2026-12-07 退役,见文末「2026-12-07 A2′ 结果码收口与 M7 退役」节* | `player_lifecycle.cpp:773-790`、`:875-930`、`:1051`、`:1108`;`exit_release_mark.h:361-385`(均已删) |
| M8 | 记残余(CPP-2 新入口) | §12.6.8 |
| M9 | 意图缺失 fail-closed:保留实体、摘 `UnregisterPlayer`、ERROR + 计数、不写 A1′ | `player_lifecycle.cpp:1284-1294`;`exit_release_mark.h:122-125` |
| M10 | 闸门三态 + 有上限重发(单调时钟、退避、在途截止);失败回调清在途;不对 `enter_gs_type==0` fail-open | `exit_release_mark.h:387-449`;`player_lifecycle.cpp:823-842`、`:1112-1133`、`:3433-3471` |
| M11 | 退出优先且交接标记已写时不写 A1′(两条入口) | `player_lifecycle.cpp:1931-1935`、`:1194-1202`、`:732`;`exit_release_mark.h:146-149` |
| M12 | runbook 已补口径(§2.3、场景 R / Z);告警描述已补(见偏差 15) | `docs/ops/cross-zone-failure-test-runbook.md`;`deploy/k8s/scene-manager-alerts.yaml` `SceneManagerEnterSceneHandoffAnomaly` |
| M13 | 记残余,TIME 收敛未做(*2026-10-23:改由 `handoff_fence` 围栏收敛,见文末「r2-lc#1 / r2-lc#2」节*) | §12.6.8 |
| M14 | 运行期开关,默认开;回滚步骤写在开关注释里 | `exit_release_mark.h:227-236`;`player_lifecycle.cpp:542-547` |
| M15 | 成功日志 INFO(`[ExitRelease] mark written` `:683`、`[ExitRelease][InheritClear] … result=` `:856`);ECS 级 Z1 回归用例;dev-only 故障注入开关未实现,验证步骤已改写;本方案不改 Go 的 `ownerepoch.go` 注释(Go 侧只改了 scene_manager / login 的业务逻辑,见 §12.6.9 / §12.7) | `cross_zone_test.cpp:801-1005` |

**复审回修要点**

C++ 两包共 16 条:改 10 条,补注释 3 条,报待决 3 条。

- 放弃补写的竞态(→ 偏差 11)。
- `save outran reconnect lease` 改为每次退出只打一条。
- 缓存 epoch 为 0 时不判废黜。
- 计数键名统一为规格名并加 `exit_` 前缀(`inherit_deleted_current` → `inherit_deleted_exact`)。
- 旧版路由不跳过 A2′(→ 偏差 9)。
- 活僵尸也按 epoch 跳 ≥2 丢弃;函数改名为 `DiscardDeposedEntityOnReentry` / `IsDeposedOnReentry`。
- 补写计数拆出 `inherit_rewrite_dropped_node_holds` / `inherit_rewrite_handed_over`,`inherit_rewrite_skipped` 回到只表示"条件写时 owner_epoch 已变"。*(2026-12-05:后者改名 `inherit_rewrite_dropped_newer_load`,见偏差 11 的更正。2026-12-07:补写计数随 M7 退役全部删除。)*
- WARN 去重用例改成数日志条数(`LeaseOverrunWarnIsLoggedOncePerExit`,`:863`)。
- `HasUnsettledSave` 在落地回调里恒为 false,相关注释改成实情。

Go 两包:scene_manager 的用例 `ZeroZoneOverLocationInGateZoneBehavesLikeExplicitGateZone` 注明只是回归护栏;login 第 4 级去掉读会话 SceneID 的死代码。

**残余风险**

§12.6.8 全部条目,另加:

1. 放弃补写的粘合代码(`:876-910`)只能从 Redis 应答回调进入,测试宿主没有 Redis,只有纯函数单测。
2. `LeaseOverrunWarnIsLoggedOncePerExit` 用 `muduo::Logger::setOutput` 数日志。仓里有 `third_party/muduo` 与 `libs/engine/muduo_windows` 两份,按符号同名推断能生效,拿不准。
3. ECS 用例依赖测试宿主里 `MarshalPlayerForSave` 能跑、`FinishExitAfterPersist` 无副作用,拿不准。
4. 新 Lua 在 uint64 超大值、owner_epoch 被写坏时的行为只靠静读。

**Gemini 验证清单**

按 M15 修正;全部未执行。C++ MSBuild 必须串行 `/m:1 /nr:false`。每步失败只保留首个错误及前后 20–30 行,不连续重试,不改断言。

1. **先复现 Z1(修复前二进制)**
   - 用本批之前编出的 `bin/`(没有就先检出 `62a65d02c` 编一份),单 scene 节点。
   - robot 登录,改一点数据后断线。
   - 期望出现 `ignoring stale UnregisterPlayer … live session <退出会话>`,且**没有** `Destroying player`。保留前后 20 行。
2. **编译**
   - 工作目录:仓库根。
   - 命令:`msbuild game.sln /m:1 /nr:false /p:Configuration=Debug /p:Platform=x64`。
   - 通过标准:modules、scene 库、scene 节点、cross_zone_test 0 error。
3. **C++ 单测**
   - 先跑 `cross_zone_test.exe --gtest_filter=ExitPersist*:ExitRelease*:HandoffMarkWithdrawQueue.*:TravelOutcomeReset.*:CrossZone*`,再不带 filter 全量跑一遍。
   - 再跑 `pwsh tools/scripts/run_cpp_tests.ps1 -Build`:bag_test 的 10 个仍绿,其它包含 `player_lifecycle.h` 的测试工程能编过。
   - 重点用例:`SameSessionIsNotSuperseding`、`ExitSessionStillMappedIsDestroyed`、`LeaseOverrunWarnIsLoggedOncePerExit`、`ReentryDiscardsExitingEntityOnlyWhenDeposed`、`DeposedOnlyWhenEpochJumpsByAtLeastTwo`、`GateHasThreeStates`、`UnknownEpochLuaNeverRefusesAndOnlyDeletesUpToCurrent`(现名 `UnknownEpochCannotBorrowCurrentHolder`)、`AbandonedLateReplyNeverRewritesOverANewerHolder`、`RouteWithoutOwnerEpochStillWaitsForTheClear`。
4. **Go**
   - `go/scene_manager` 下依次:`gofmt -l internal/logic internal/metrics`(应为空)→ `go build ./...` → `go vet ./internal/logic/... ./internal/metrics/...` → `go test ./internal/logic/... -count=1 -run "TestEnterScene_|TestAwaitingPlacementExpired" -v` → `go test ./... -count=1`。
   - `go/login` 下依次:`go vet ./internal/logic/clientplayerlogin/` → `go test ./internal/logic/clientplayerlogin/ -run TestResolveEnterSceneRoute -count=1 -v` → 整包 → `go build ./...`。
   - `gofmt -l internal/logic/clientplayerlogin` 目前会列出 `deprecation.go`、`legacy_gate_killswitch.go`,均非本批文件。
   - 整包里 appearance / createplayer 相关的失败属于别的会话的在途改动,单独标注,不算本批回归。
5. **修复后复现 Z1**(做法同第 1 步)
   - 期望日志依次:`HandleExitGameNode: Player <P> is exiting the scene node (cause=client_disconnect)` → `HandlePlayerAsyncSaved: Saving complete for player: <P>` → `Player marked for unregistration: <P> (cause=client_disconnect, resave_rounds=0)` → `Destroying player: <P>`。
     **2026-10-20 更正**:`Saving complete` 与 `[SavePlayerToRedis] … DB write tasks enqueued` 已从 INFO 降为 DEBUG(每次真写盘都打两条;已落码,未编译、未测试),本地默认 `LogLevel: 2`(INFO)看不到。复现时按 [演练手册](../ops/cross-zone-failure-test-runbook.md) §3.1 第 7 条把 `bin/etc/base_deploy_config.yaml` 的 `LogLevel` 临时调到 `1`(DEBUG),或以紧随其后、同在存盘落地回调里打的 `Player marked for unregistration` 为凭。上面「实跑证据」里引用的 `Saving complete` 是 2026-09 的旧日志,不受影响。
   - **随后**才出现 `[ExitRelease] mark written player=<P> mark=<E>:<ms> site=exit_release`:它是异步应答,晚于销毁。
   - `GET player:{P}:handoff` = `"E:<ms>"`,E == `GET player:{P}:owner_epoch`,TTL ≤ 300。
   - 30s 汇总:`[ExitRelease]` 的 `attempted` 与 `written` 各 +1;`[ExitPersist]` 行若出现,`exit_superseded` / `exit_intent_missing` / `exit_resave_capped` 应为 0。
6. **重登清标记**
   - 单节点 30s 内重登 → `[ExitRelease][InheritClear] player=<P> epoch=<E> result=inherit_deleted_exact`,实体建成,handoff 键为 nil。
   - 同 zone 两节点、被挑到另一节点 → 无 18,epoch 变成 E+1,新节点上是 `result=inherit_deleted_older`(不是 exact:路由带的是新铸的 E+1)。
   - *2026-12-07 更正:两种都改看 `result=inherit_confirmed`(标记由入场登记删掉,A2′ 只读确认,分不出 older / exact),handoff 键为 nil 照旧。*
7. **A1′ 各类不写**
   - 退出存盘在途时手动 `INCR owner_epoch` → `[ExitRelease] mark not written … owner_epoch moved on`,`epoch_moved` +1。
   - `SCENE_EXIT_RELEASE_MARK=0` 下重做第 5 步 → 汇总行 `skip_disabled` +1,无 handoff 键(逐条日志是 DEBUG)。
   - 交接标记已写之后断线 → INFO `[ExitRelease] not writing release mark … reason=skip_handoff_inflight`。
   - `BeginSceneDrain` → `skip_relocate`。
8. **A2′ 核对不过**(能造就做)
   - 载入前把 owner_epoch 改成不等于路由值。
   - 期望 ERROR `[ExitRelease][InheritClear] refusing entry … reason=owner_epoch no longer matches this route (clear returned -1)`,客户端收到 3023,handoff 标记没被删。
   - *2026-12-07 更正:owner_epoch 在入场登记之前就改了时,是登记回 -1、重试到 15s 截止后拒绝,没有 InheritClear 行;要在登记之后、A2′ 之前改,期望 WARN `result=inherit_stale` 与 ERROR `refusing entry … reason=holder qualification is stale (confirm returned -1)`。标记在登记时已删,不再看"标记没被删"。*
   - 时序难卡,拿不准;造不出记 SKIP。
9. **A2′ fail-closed**(替代 M15 的 dev 开关)
   - **不要**用 `ACL SETUSER default -eval`:它会同时拒掉 scene_manager 的落点 Lua,造成假通过。
   - 重登前执行 `docker exec redis redis-cli CLIENT PAUSE 8000`,让 A2′ 在途超过 5s。
   - 期望 ERROR `refusing entry … reason=inherited-mark clear deadline passed`,`inherit_refused` +1,客户端收到 3023;PAUSE 结束后重登成功。
   - PAUSE 同时卡住载入 GET 与 scene_manager,拒绝原因也可能是别的超时。拿不准,如实记录。
10. **M1 故障注入**
    - a) 用 R-PAUSE 撑住退出存盘时发背包操作 → `[ExitPersist] exit_client_msg_rejected` +1;战斗结算期间退出 → 结算走离线暂存、不销账,玩家下次进场补应用。
    - b) 用 Redis `CONFIG SET` 制造 MISCONF 写错误,期间让一名有退避存盘的玩家断线;恢复后核对盘上是退出那一刻的内容。
11. **停机 drain**
    - 有在线 robot 时停 scene 节点。
    - `Shutdown drain progress: … exit_release_marks=<n>` 归零之后,才出现 `Shutdown persistence barrier complete`。
    - 每名玩家一条 handoff 标记;`[ExitRelease] failed` 为 0。
11b. **M3 身份探针**(2026-09-21 追加)
    - `base_deploy_config.yaml` 是 keepalive 1s / TTL 60s,TTL/2 = 30s(2026-12-22 前是 180s / 90s,下面两处时长随之改短)。
    - `docker pause etcd` 约 40s(> TTL/2、< TTL,不会触发租约过期与重注册),期间让一名 robot 干净断线;期望退出照常销毁,`[ExitRelease]` 汇总 `skip_identity_conflict` +1,无 handoff 键。`docker unpause etcd` 后数秒内再断线一名,期望 `written` +1。
    - 能造就做:pause 超过 60s 让租约过期,unpause 后节点走重注册(日志 `Lease keepalive returned TTL=0` 或 `Lease deadline exceeded` → `Node re-registration successful`);两行之间断线的玩家同样 `skip_identity_conflict`。造不出记 SKIP。
    - 失败时保留 scene 日志里 `[ExitRelease]`、`Registration mode`、`Lease` 相关行。
12. **回滚演练(M14)**:`SCENE_EXIT_RELEASE_MARK=0` 滚动重启 → 等 ≥300s → 换回旧二进制。
13. **回归与联调**:`robot login-test` 23/23;双 zone `travel_smoke` 出现 `TRAVEL_SMOKE_OK`;再跑 runbook v2.4 的场景 Z(Z1 复现与修复验证)与场景 R(GO-5 重连落点)。

## 12.7 GO-5 决定:重连窗口内回原处,窗口外或主动登出回家(2026-09-21 用户授权)

**状态:已落码(随 `440fe26b6` 提交),Go 未编译、未测试;活性依赖 §12.6 的 A′(C++ 未重新编译、未测试)。**

**决定**:访客(归属区 A,正在访问 B)短暂断线后重登,**在重连窗口内回到原处(B);超出窗口或主动登出,回家(A)**。顶号(ReplaceLogin)同一规则:新设备接管角色当前所在的位置。

它取代了两处旧结论:
- §12.6.8 原先的默认"访客短断线后从归属区入口重登 = 回家";
- §12.6.5 把方案 C 判为"可另议的产品问题"。方案 C 的乒乓问题由下面的"等待落点不牵引"解决。

**窗口的定义**:就是服务端现成的断线租约,不另造。
- gate 断线时,login 以显式的 `LeaseTtlSeconds: 30`(`go/login/internal/logic/pkg/sessionmanager/session_manager.go:115`)把会话置成 DISCONNECTING。
- 租约内同账号重登,由 `DecideEnterGame` / `CanReconnect` 判为 ShortReconnect;别的在线会话判为 ReplaceLogin(`session_manager.go:170-185`)。
- 租约到期后,player_locator 调 `LeaveScene` 删掉 location(`go/player_locator/internal/logic/leasemonitor.go:304`),之后的重登是 FirstLogin。主动登出走 `MarkOffline`(`markofflinelogic.go`),同样删 location。
- 挂机月卡会把租约顺延到 300s(leasemonitor),所以窗口不严格等于 30s。
- **跨 zone 可见(2026-09-21 静态核实)**:从 A 区入口重登能看到玩家在 B 区留下的 DISCONNECTING 会话 —— 会话键 `player:session:{id}` 不带 zone(`go/player_locator/internal/logic/keys.go:7`),存在全服单一的 SharedRedis(`cross-zone-matchmaking.md` D12);`CanReconnect` 只比状态与账号(`session_manager.go:180-185`)。**部署前提**:各 zone 的 player_locator 必须连同一个 Redis;按 zone 拆开会让访客从 A 区重登一律判 FirstLogin、回 A(runbook 场景 R2)。

**为什么由服务端决定、不靠客户端记忆**:客户端崩溃重开、换设备都会丢掉"上次在哪个区"的记忆;location 是归属的唯一权威,scene_manager 本来就要读它过换手门。这样也不需要改 proto 或客户端。

**login 侧**(`go/login/internal/logic/clientplayerlogin/entergamelogic.go`)

新增纯决策函数 `resolveEnterSceneRoute`(`:646`,注释 `:615-645`),按四级优先级命中即止:

1. 持重定向票据且 `target_zone_id == 本 zone`(第二条腿,CZ-8)→ `ZoneId = 本 zone`(`:656-662`)。**必须排在第 2 级之前**:第二条腿登录时源 gate 已把会话置成 DISCONNECTING,decision 多半就是 ShortReconnect。
2. ShortReconnect / ReplaceLogin → `ZoneId = 0`、`SceneId = 0`(`:664-668`),日志 `[travel] EnterGame player=<P> decision=<d> does not specify destination (ZoneId=0); scene_manager decides from location gate_zone=<z>`。SceneId 清零,是为了不让 scene_manager 走 `GetSceneZone(SceneId)` 绕过 node_id 规则。
3. FirstLogin 且 `RedirectOnEnter` 命中 → 归属 zone(不变)。
4. 其余 → 本 zone(不变;能走到这里的只有 FirstLogin)。

其余要点:
- 请求在 `:738` / `:744` 取 `route.sceneID` / `route.zoneID`,GateZoneId 仍是本 zone。
- 单测在 `entergame_route_test.go`:`TestResolveEnterSceneRoute_Priority`(`:60`)、`_DecisionPremise`(`:187`)、`_NilLookupKeepsOwnZone`(`:200`),**均未运行**。*(2026-10-22:已过时。10-19 login 全量单测 519+375 里这几条都 PASS,见 §13 开头的回填。)*
- "请求里的 ZoneId 确实取自 route"这一处接线单测够不到(`SendBindSessionToGate` 要真 Kafka 生产者),只靠读代码确认。*(2026-10-22:已过时。`buildEnterSceneRequest` 已抽成纯函数,`TestBuildEnterSceneRequest_CarriesLoginGeneration` 断言请求里的 ZoneId 取自 route,并在 10-19 的 login 全量里 PASS;只剩调用点把 `resolveEnterSceneRoute` 的结果传进去这一处靠读代码。)*
- "只送连接"的重定向返回 ErrorCode 0 + Redirect 非空,login 走成功出口,不推 3023。

**scene_manager 侧**(`go/scene_manager/internal/logic/enterscenelogic.go:323-346`)

`ZoneId == 0`(且没有能解析出 zone 的 SceneId)时:

- **location 落在具体节点上**(`GetNodeId() != ""` 且 `ZoneId != 0`)→ 跟随它的 zone。不是 gate zone 就走跨区重定向,目标就是玩家所在 zone,属 R7a"只送连接"(日志 `Cross-zone redirect only (ownership unchanged)`,`:1030`),归属不动。
- **"等待落点"(node_id 为空,跨 zone 传送途中)不牵引**,按 gate zone 落点。
  - 语义:传送途中断线 = 这次传送作废,回到最后稳定位置。
  - 等待落点没有持有者,在 gate zone 照常铸造 + CAS;第 3b 步仍按传送残留查归属(GO-1 纵深防御)。
  - 牵引的话,第二条腿持续失败时,每次从 gate zone 登录都会被送去目标 zone 再失败一次,来回重定向直到票据过期(复审指出过)。
  - **§10.2 的 R8 由此被取代。**
- **没有 location**、已被 `playerLocationOwnerGone` / `playerLocationOwnerDead` 过滤掉、或是 zone_id 为 0 的历史记录 → GateZoneId(不变)。

单测(`owner_epoch_test.go`,**均未运行**):`:1188` `FreshAwaitingPlacementWithoutZoneLandsInGateZone`、`:1234` `…RejectsUnmappedHomeZone`、`:1133` `CrossZoneRedirectIntoOwnZoneLeavesOwnershipUntouched`、`:1366` `ExpiredAwaitingPlacementNoLongerRedirects`;`:1280` 的 `ZeroZoneOverLocationInGateZoneBehavesLikeExplicitGateZone` 只是回归护栏。

**两侧必须一起上线**:只上 login 时,旧版 scene_manager 在 ZoneId==0 时仍会在票据有效期内牵引"等待落点",访客从归属区重连会被牵回 B,第二条腿持续失败时来回重定向。

**依赖 A′**:回到 B 之后,如果 B 的落点被挑到另一个节点,就是跨节点交接,要出示 handoff 标记。只有 §12.6 的 A1′(干净退出收敛后写 `"E:ms"`)能提供它,否则仍是 18。退出存盘还在途时重登回 18 是正确的拒绝,下一次重试即放行。

**客户端核实结论**(`mmorpg-client` 只读核实;下面"老问题"一条已由主会话修掉)

能跟上:
- msg 124 的唯一处理器 `GameClient.cs:1452-1474` 启动 `RedirectFlow`,它先 `++_pipelineGen`,旧的等进场协程按代次退出,不会误判超时。
- 旧连接的处理器在第一个 yield 前摘掉;新连接上完整重跑 Login + EnterGame,沿用当前角色;`CurrentZoneId` 取票据里的 zone。
- 一次访客重连只用 1 跳(第二条腿走票据分支,不再重定向),碰不到 3 跳熔断。
- robot 已实测能跟随登录期重定向(`docs/design/server-merge-gap-fixes.md:62`)。

拿不准:Unity 实跑登录期重定向没有找到证据。`RedirectOnEnter` 在生产上一直是关的,GO-5 之后这条路径不再受该开关控制。

老问题会更常出现:
- `RedirectFlow` 在 `GameClient.cs:883` 用 `_redirectPlayerId = PlayerId` 取当前角色,而 `PlayerId` 要到 EnterGame 应答所在协程的下一帧(`:679`)才赋值。
- EnterGame 应答与 msg 124 落在同一次 `Poll` 时它为 0,会退回选角,多角色账号可能进错角色。
- **已修(2026-09-21,`mmorpg-client` 未编译、未测试)**:发 EnterGame 前记下 `_enterRequestPlayerId`;`RedirectFlow` 改为 `_redirectPlayerId = ResolveRedirectPlayerId(PlayerId, _enterRequestPlayerId)`(已进游戏取当前角色,应答未到取本次请求的角色,两者皆 0 才回选角);断线清零。EditMode 用例 `CityTravelRequestTests.ResolveRedirectPlayerId_FallsBackToInFlightEnterRequest`。

**验证步骤**(全部未执行;runbook 场景 R 是可执行版本)

1. **同 zone 多节点快速重登**
   - zone 1 起两个 scene 节点,玩家断线后 30s 内重登。
   - login 日志出现 `decision=… ZoneId=0`。
   - 无 18(退出存盘在途时出现一次 18 可以接受,重试即过)。
   - 被挑到别的节点:epoch +1,新节点 `inherit_deleted_older`。挑回原节点:epoch 不变,`inherit_deleted_exact`。两种都不复用旧实体。*2026-12-07:两种都读作 `inherit_confirmed`(见文末「2026-12-07 A2′ 结果码收口与 M7 退役」节)。*
2. **访客在 B 区断线,30s 内从 A 区入口重登 → 回 B**
   - scene_manager(A) 出现 `Cross-zone redirect only (ownership unchanged): player=<P> target_zone=2`。
   - 客户端跟随 124 后,scene_manager(B) 出现 `Player <P> entered scene … (zone 2, home_zone 1, owner_epoch …)`。
   - 存盘 topic 仍是 `db_task_zone_1`。
3. **断线超过 30s(租约到期)→ 回 A**:从 A 入口重登是 FirstLogin,落在 zone 1 并铸造新 epoch;A 上 `inherit_deleted_older` 清掉 B 留下的 A1′ 标记。*2026-12-07:标记由 A 的入场登记删掉,A2′ 读作 `inherit_confirmed`。*
4. **主动登出 → 回 A**:同第 3 条,不用等 30s。
5. **跨 zone 传送途中断线后重登 → 回 A**:第一条腿已放行(location 为等待落点)时从 A 入口重登,不牵引,在 zone 1 落点并铸造;第一条腿未放行时 location 仍在 A 的节点上,同样落 A。

## 12.8 GO-2 根治(编号占位,正文见 §13.7)

本小节只是编号占位,2026-10-01 补。GO-2 根治(owner_epoch 严格单调:回滚再 INCR + 回滚回执 + 源端原子取证)落码时,代码、proto、yaml 注释里按当时的暂定号写了 `cross-zone-scene-travel.md §12.8`(也有只写 `GO-2 §12.8` 的);设计正文后来落在 **§13.7**。
凡是看到"§12.8"及其后缀("判定表 B5""第十节""风险 4"等),一律到 §13.7 查;后缀与 §13.7 各段的对应关系在 §13.7 开头的对照表里。

## 13. 收尾第二轮(2026-09-28)

**状态:本节列出的代码全部未编译、未测试**(AGENTS §10.1:Claude 没有运行任何构建、测试或 regen,由 Gemini 按各小节的验证清单执行)。已落码的八项(§13.1–§13.8)都已进入 main;其中 GO-2 根治(§13.7)在 2026-09-28 写本节时还是"设计已定稿,落码中",2026-10-01 按 HEAD 核对已全部进入 main。2026-10-08 本地 main 与远端合并(`4433668d52`、`b0f0760ac0`)之后,又按合并后的 HEAD 把 GO-2(§13.7)重新核了一遍,结论不变,仍未编译、未测试,复核范围见 §13.7 的状态段。CPP-3(§13.8)在 2026-10-08 随 `05f91f4b29` 进入 main,2026-10-09 做完对抗审查与修正,同样未编译、未测试。GO-3 本轮不落。各项的定稿规格不在仓库里,本节就是它们的落档版本(AGENTS §5)。文中行号取自 2026-09-29 的工作树,会随并行会话漂移,查代码时请按函数名或日志原文检索。

> **2026-10-20 验证状态回填**(只读核对 PROGRESS 已有的 Gemini 运行回执,本条没有新跑任何东西;**2026-10-22 按对抗复核订正,并补上 10-20 之后的回执**)。上面和各小节标题里的"未编译、未测试"写于落码当时,现状如下:
> - **10-19 那一轮单测(合并前源码)**:
>   - `cross_zone_test` 随机全量 313/313,`routing_identity_test` 随机全量 113/113、定向 61/61,都是 0 失败、0 跳过。出处是 PROGRESS「2026-10-19 Codex：会话释放夹具修复核验完成，跨区随机全量313项通过」。§13.1–§13.4、§13.7、§13.8 的 C++ 用例组都在这两个工程里,包括 `EnterSceneReply*`、`TravelFreezeCap*`、`TravelOwnership*`、`RelocateConfirm*`、`SceneEntry*`、`SceneLinkReady.*`;§13.5 的 `HiredisCommandLifecycle.*` 在 `rpc_controller_test`,见下下条。
>   - `go/scene_manager`:`go vet ./internal/...` 与 `go test ./...` 全过,444 个顶层用例加 226 个子例;输入 head 是 `1fc103dce`(记在 `build/verification/session-release-cover-acceptance-20261019T074117806Z/inputs-before.json`)。出处是 PROGRESS「2026-10-19 Codex：location 删除回档事故报告验证状态续核与 Java 对账」。
>   - `go/login` 的 vet / build / `go test ./...` 全过,519 个顶层用例加 375 个子例,另有 4 个依赖外部环境的用例跳过。出处是 PROGRESS「2026-10-19 Codex：旧 gate kill switch 按最新共享依赖补验通过」。
>   - `rpc_controller_test` 80 项、0 失败,另有 2 项原本就禁用;`HiredisCommandLifecycle.*` 的 4 例包含在这 80 项里。出处是 PROGRESS「2026-10-19 zone Redis 存活探测与空应答修复:验证状态补记」,运行在 10-17 合并后的 main 上。
> - **这轮之后进来的改动**:
>   - 合并提交 `fc3ff045e` 按负责人指令跳过了测试与服务构建(PROGRESS「2026-10-19 Codex：统一合入 main 与正式契约」)。`player_lifecycle.{h,cpp}` 与各判定头在被测提交 `85a457a55` 到 `c63b22dca` 之间逐字节没变,但这次合并从别的线带进了落在交接载入 / 存盘路径上的改动:zone Redis 空应答与存活探测(`redis_client.h`、`redis_manager.{h,cpp}`)、神秘商人持久组件(`player_database_loader.cpp`,存盘 marshal 新增必需组件)、战斗结算(`player_battle.cpp`),以及 gate / scene 的 `main.cpp`、`Hiredis.cc` 和测试源。
>   - 2026-10-20 的保存提交 `c35e1133d` 又带进三批:混版本持久字段保护改了 `player_lifecycle.{h,cpp}`、存盘屏障 Lua(`redis_client.h`,7 个 ARGV 改为 11 个,新增 C3 判定)、`redis.cpp` 的回调接线和持久 marshal / loader;位置释放绑定改了 gate 的 `session_info_comp.h`、`scene_route_helper.h`、`scene_entry_dispatch.{h,cpp}`、`gate_event_handler.cpp`;R1 改了 gate 的 `client_session_handler.cpp`、`scene_client_call_reply.h`(1003 信封回包)。
>   - 其中 `HandlePlayerSaveSchemaRejected` **只在 `PersistSchemaRegressionMode=enforce` 时可达**(`bin/etc/base_deploy_config.yaml` 默认 `warn`,warn 下照写、只计数)。enforce 下,退出中的实体被拒存时直接 `DestroyDeposedPlayer`、不存盘、不写 A1′;交接还没写标记时它走 `AbortTravelHandoff`。2026-10-22 按代码静态复审:不破坏交接不变量(标记已发出时 `SavePlayerToRedisImpl` 本来就跳过存盘,走不到这里;未发出时中止符合 I0),代价是活性与本次会话进度不落盘,重登被挑到别的节点时可能回 18,直到 location 被清。runbook 场景 Z 已补观测点。
> - **10-20 之后的回执**(都在当时的工作树上跑,不是某个提交本身):
>   - 2026-10-20 在 `206647611`(已含 `c35e1133d`)上,`game.sln` Debug x64 `/m:1` 全量构建退出 0,`MirrorCreateInFlightEcs.*` 16/16;同一整解上又跑了 `cross_zone_test --gtest_filter=EnterSceneTransportFailureEcs.*:HandoffMarkWithdrawQueue.*` 12/12。出处是 PROGRESS「2026-10-20 Codex：镜像在途收尾验证完成，生成工程重复登记已修复」「2026-10-20 Codex：PrepareBattle 换图在途补丁续验完成，全量构建与 67 条回归通过」。这两次只跑了定向用例。
>   - 2026-10-22:29 个 C++ 测试 EXE 共 2624 PASS、0 失败,其中 `cross_zone_test` 339/339、`routing_identity_test` 140/140、`rpc_controller_test` 142 过另 2 个原本禁用(PROGRESS「2026-10-22 全球同服验收：C++29套收口及Unity真实失败（Java 0.1.0-SNAPSHOT）」;逐 EXE 计数在该条引用的汇总 json 里)。回执没写是否随机顺序。
>   - 2026-10-22:`go/scene_manager` 全量 742/0/0,vet 与 runtime 都过(PROGRESS「2026-10-22 全球同服验收：好友真实MySQL转绿、战斗票旧回归与跨区入口补齐（Java 0.1.0-SNAPSHOT）」);`go/login` 1000 过、4 个外部环境跳过,vet 0(PROGRESS「2026-10-22 全球同服验收：当前单测及真实探针接续（Java 0.1.0-SNAPSHOT）」)。
>   - 2026-10-22:Unity EditMode `CityTravelRequestTests` 27/27(Tianyong 程序集 1125 例全过)、`GateTcpClientLifecycleTests` 10/10(Net 程序集 70 例全过)。出处是 PROGRESS「2026-10-22 全球同服验收：Unity完整编译与四组回归已封存」,原件 XML 已逐名核对。
>   - 2026-10-22 本线又落了两处 Go 代码(§13.9「handleWatchEvent 换 zone」、§13.4 GO-6 放弃后补 resync),晚于上面所有回执,**未编译、未测试**。
> - **还没有任何证据的**:
>   - runbook 的全部故障场景(A–F、B3a–d、H、SE / SE2、V、Z、R、E2),以及 §12.6.10 清单的实跑步骤(第 1、5–13 步与 11b;第 13 步里的 travel_smoke 只有下面那次 1/1);
>   - `scene-manager-alerts.yaml` 的 promtool 校验(现为 25 条规则);
>   - Z-pre 与 Hiredis 的红态复现。Hiredis 红态在当前构建上已经取不到,只能在修复前的 worktree(`487e62618`)上取;
>   - `gofmt -l`。
>   - 唯一的实跑是 PROGRESS「2026-10-17 附件/交易到账与 SQL 围栏双区闭环补验（Codex，未提交）」里的严格交接往返 1/1(robot 部分,专用 zone 990017 / 990018,1 区 → 2 区 → 回家),它没有核对 runbook §3.3 要求的日志序列。
### 13.0 总览、编号对照、跨会话约定

| 小节 | 项 | 状态 | 提交 |
|---|---|---|---|
| 13.1 | EnterScene 应答关联号(由组队线移交) | 已落码 | `736686360`(每小时自动保存,先带走了 proto 源与 `enterscenelogic.go`)、`c6d386bb4`(其余部分与窄面 regen)、`5f714aa46`(修正 C++ 描述符的 go_package) |
| 13.2 | 交接冻结硬上限 + 晚发闸 +『标记已发出』统一收口(对应 §12.3「冻结上限」) | 已落码 | `ccd4ba7f8`(自动保存) |
| 13.3 | CPP-2 gate 侧进场转发补发 | 已落码 | `ccd4ba7f8` |
| 13.4 | P3 收尾:GO-6 / GO-4 残余 / 告警盲区 | 已落码 | `ccd4ba7f8` |
| 13.5 | Hiredis ERR 泄漏 / scene-manager zrpc Timeout / robot 空文件 | 已落码 | `736686360` 与 `9c3727f90`(均为自动保存)、`68ae6333d` |
| 13.6 | 客户端 CL-6 / CL-8 | 已落码(客户端仓) | `mmorpg-client` 分支 `crosszone/client-cl6-cl8` 的 `54034fe`(基于 `8b21583`) |
| 13.7 | GO-2 根治(owner_epoch 严格单调) | 已落码(未编译) | `c6ba557e4`(proto 源与 Go)、`a812187e8`(C++ scene 侧大部分)、`11973ad27`(两个 proto 字段的窄面 regen 产物)、`e43074ae4`(每小时自动保存:C++ 其余部分、C++ 新用例、跨语言金样)、`b307403dd` 与 `1d831acb5`(三视角审查后的修正)。除 `11973ad27`、`1d831acb5` 外都是保存类提交(标题说明不了内容),按提交号查 |
| 13.8 | CPP-3 疏散 / 排空改派的待确认表 | 已落码(未编译) | `05f91f4b29`(自动保存,落码)+ 审查修正提交,见 §13.8 |
| 13.9 | GO-3、`handoff_pending_no_marker` 比值告警,以及其余推迟项 | 本轮不落(GO-3 与比值告警的分母已移入 13.10;告警阈值仍等压测基线) | — |
| 13.10 | GO-3、34 来源栅栏、拍板项处置;10-24 补:C++ 接 Prometheus、合服门禁改要注册表证据、复核订正 | 已落码(未编译、未测试) | 未提交(工作区) |
| 13.11 | GO-3 再入屏障起点改取同号现任实例的连续在册起点(2026-12-09 本机日志:整服重启后进场景要试几次);2026-12-10 晚订正:凭这条证据放行之前要 etcd 证实 | 12-09 的部分已落码,2026-12-10 三次整服重启实机生效;12-10 晚的订正已落码(未编译、未测试) | 12-09 的部分 `17b25fe83`;订正未提交(工作区) |

**编号对照**。以下是代码和其它文档对本节的引用,落笔时逐条核过:
- **按标题引用的,已能对上**:
  - `travel_freeze_cap.h` 文件头引用的「交接冻结硬上限 + 晚发闸 +『标记已发出』统一收口」一节,即 §13.2;
  - `pending_scene_entry_comp.h`、`scene_entry_dispatch.h`、`scene_route_helper.h`、`routing_identity_test.cpp` 引用的 "CPP-2 gate 侧进场转发补发",即 §13.3;
  - `deploy/k8s/scene-manager-alerts.yaml` 里 no_marker 注释引用的「P3 收尾」一节,即 §13.4;
  - `player_lifecycle.h` 的 `enter_scene_reply` 注释和 `team-system.md` 引用的「EnterScene 应答关联号」,即 §13.1。
- **按暂定号引用的**:
  - GO-2 代码、proto、yaml 注释里写的 `§12.8`(多数写成 `cross-zone-scene-travel.md §12.8`,也有只写 `GO-2 §12.8` 的),正文在本文 §13.7。**处理办法(2026-10-01):不改代码注释,在 §12.7 之后加了占位小节 §12.8,只负责指到 §13.7**,这些引用因此能落到实处。2026-10-01 按 HEAD 核过,`git grep -n '§12\.8' -- . ':!docs'` 共 44 行、25 个文件(2026-10-08 合并远端之后复核,总数与下面逐文件的数字都没变)。*2026-10-20 复核:现为 45 行、26 个文件。`scene_node_service.cpp` 里那条引用已没有,C++ 由 22 行变为 21 行;新增 `generated/robot/proto/scene_manager/` 下两份 proto 暂存副本各 1 行。下面逐文件的数字是 10-08 的。*
    - 手写的 36 行:
      - proto(2 行):`proto/scene_manager/storage.proto`(`rollback_receipt` 的注释)、`proto/scene_manager/scene_manager_service.proto`(`owner_epoch_after_rollback` 的注释);
      - Go(11 行):`go/scene_manager/internal/logic/owner_epoch.go`(4)、`enterscenelogic.go`(2)、`owner_epoch_crosslang_test.go`(3)、`internal/metrics/metrics.go`(1)、`go/shared/ownerepoch/ownerepoch.go`(1);
      - 部署(1 行):`deploy/k8s/scene-manager-alerts.yaml`(落点回滚那段注释);
      - C++(22 行):`cpp/libs/services/scene/player/system/` 下的 `player_lifecycle.h`(6)、`player_lifecycle.cpp`(5)、`exit_release_mark.h`(2)、`player_exit_intent.h`(2)、`travel_freeze_cap.h`(1),`comp/player_ownership_comp.h`(1),`cpp/nodes/scene/handler/grpc/scene_node_service.cpp`(1)、`handler/rpc/scene_handler.cpp`(1),`cpp/tests/cross_zone_test/cross_zone_test.cpp`(3)。
    - 随 proto 注释带进生成物的 8 行:六份暂存副本(`generated/proto/{_unified,db,login}/proto/scene_manager/` 下各两份)与 `go/proto/scene_manager` 的两份 `.pb.go`。生成物不手改。
    - `docs/ops/cross-zone-failure-test-runbook.md` 不在上面的统计里(`:!docs`)。它原先有两处写"设计文档 §12.8",已在 `160e7bf4f2`(2026-10-01)里去掉:runbook 现在直接写设计文档 §13.7,只在说明处(§1 的事实 1、§2.4 GO-2 那张表的表头等)交代"代码注释里写的 §12.8 就是这一节"。*(2026-10-08 更正;原文写的是"另有两处写'设计文档 §12.8',同样经占位小节指到 §13.7"。)*

    以后若要把这些注释统一改成 §13.7,以 `git grep -n '§12\.8'` 的结果为准,proto 注释要连同暂存副本与生成物一起走窄面 regen。
  - ~~`docs/handoff/handoff-crosszone-20260920.md` 里写的「设计文档 §12.5.7」(CL-6 / CL-8),实际对应本文 §13.6。~~ 已在 `27e8a14f7` 里改成 §13.6。服务端仓和客户端仓里都已没有 §12.5.7 的引用。(这份交接说明原在 `docs/design/` 下,2026-10-07 目录整理后搬到 `docs/handoff/`。)
  - 本文没有 §12.5.7。§12.8 自 2026-10-01 起存在,但只是指向 §13.7 的占位小节,没有正文(此前写的是"本文没有 §12.8")。

**跨会话约定**:
1. **gRPC 失败回调推翻了一个前提。** 本文多处以"C++ 生成的 gRPC 客户端对非 OK 状态只打日志、不回调"作论据,这个前提已被「让 C++ gRPC 客户端失败也回调并设超时」会话推翻(`docs/design/grpc-muduo-transport.md`,模板 regen `db2d2b870`,第二批 `d5bbda03a`)。2026-09-28 起:
   - 每次调用都设 deadline。SceneManager 的 deadline 是 13500ms(2026-11-12 起,原 10000),取自 `bin/etc/base_deploy_config.yaml` 的 `GrpcClient.CallDeadlineMs.SceneManagerNodeService`,等于 zrpc Timeout 11500(原 8000,见 §13.5)+ 2000。
   - 非 OK 时调用失败处理器。scene 侧的 `PlayerLifecycleSystem::DispatchEnterSceneTransportFailure` 按**请求**里的 correlation_id 分发;号为 0 时直接丢弃,不退回按 player_id 匹配。
   - 命中交接:只记日志,不当失败证据,也不提前核实。
   - 命中普通换图:先抄一份、再摘在途槽。玩家自己发起的,回 `kEnterSceneServerBusy`(2026-10-01 前为 `kServiceUnavailable`);队伍跟随只记日志。
   - 疏散 / 排空的实体已销毁:2026-10-08 之前只记日志;CPP-3(§13.8)起由待确认表按关联号认领,当作"结果未知",等到 settle 才核实。

   **在交接路径上,失败回调不作为证据**。所以凡是依赖这个前提推出的结论(源 scene 要等 30s 应答看门狗 / 冻结上限按 owner_epoch 裁决),对交接都不变。历史推理原样保留,只在各处加带日期的批注。
2. **在途换图 TTL 小于服务端 Timeout 的窗口,曾存在、已消除。** 在途换图的有效期原是常量 5s,小于 scene_manager 服务端的 Timeout 8s。scene_manager 慢但活着时,同一玩家可能有两条 EnterScene 同时在 scene_manager 里执行,安全只能靠落点 CAS,以及关联号丢弃迟到的应答(§13.1)。`d5bbda03a` 把它改成运行期函数 `SceneChangeInFlightTtlMs()` = SceneManager deadline + `kSceneChangeInFlightMarginMs`(1000),即 11s,这个窗口随之消除。
3. **Battle 依赖的不变量 I3。** Battle 结算用 `PlayerLifecycleSystem::IsCrossZoneFrozen` 作"冻结期不结算"的闸,依赖不变量 I3:IsCrossZoneFrozen 为 false 的任何时刻,本节点一定仍是属主。本轮改动都没有改它的签名和语义。冻结上限的两个出口保证 I3 成立:SET 未发出时解冻,SET 已发出时销毁(§13.2)。GO-2 采纳回执另有论证(§13.7)。
4. **交接判定表的骨架**(与帮会线对齐,§13.7 展开):
   - I0:SET 未发出,就不可能被放行。
   - I1:SET 已发出,就有 Redis ⊇ 冻结实体的内存。
   - I2:SET 发出之后,唯一的解冻出口是读到与自己标记原文一致的回滚回执。GO-2 另加了"原子删除本族标记后读到 epoch 未变"一条,见 §13.7 的"与骨架的三处偏离"第 1 条。**GO-2 已落码(2026-10-01 按 HEAD 核对,未编译),见 §13.7**:SET 发出后保留实体又解冻的出口,代码里是 `JudgeTravelOutcomeReply` 的 `kUnchanged`(判定表 B4)与 `kRolledBackToSelf`(B5)两条正向证据;另有"同一代 SET 被 Redis 回 ERROR"(`HandleTravelMarkWriteRejected`),那时 SET 没有执行,按 I0 归在"未发出"一侧。
   - I4:SET 发出前默认解冻,发出后默认销毁 + 踢线 34。
   - I5:回执 TTL 要大于源端的最大迟到。

**2026-10-13 两件事**:
1. **日志英文化。** `946ffd216d` 把 scene_manager / gate / login / robot 的中文日志文案改成了英文。本文与 runbook(v2.8)里逐字引用的现行日志原文已同步,历史落码记录里的旧原文保留并加批注;C++ scene 侧日志基本不受影响。
2. **提交号。** 远端 main 的历史在 2026-10-12 被整体改写(所有提交号都变了,内容不变)。本文、runbook、交接说明里引用的服务端提交号已按"作者时间 + 提交标题"逐个映射到新历史(三份文档共 236 处);客户端仓库的提交号未受影响;别的文档里的旧提交号不在本次处理范围。手里若还有改写前记下的旧号(聊天记录、PROGRESS 旧条目、别的文档),本线最常被引用的几个对照如下(旧号 → 新号):
   - GO-2:`ccafe300c` → `c6ba557e4a`,`907a6b752` → `a812187e87`,`80a1b0823` → `11973ad27b`,`a8c2d44a8` → `e43074ae41`,`6b7a59287` → `b307403dd1`,`567333aaf` → `1d831acb51`,文档 `b820a0c37a` → `20f1fff63f`;
   - CPP-3:落码 `a9569db98a` → `05f91f4b29`,审查修正 `4bd096d1ab` → `d49739faac`,收尾补正 `3220afa2b9` → `dacec28b18`。

### 13.1 EnterScene 应答关联号(correlation_id,未编译)

**问题**
- `scene_manager_response_handler.cpp` 只按 `resp.player_id()` 把应答送进 `HandleTravelEnterSceneReply`。
- 传送在途时,同一玩家的组队跟随、疏散、镜像自动进场、普通换图的应答,都会被当成传送应答处理,造成三件事:
  - 证据被污染;
  - 标记被撤回。真正那条交接请求随后回 18,落进"无交接"分支被丢掉,玩家看到的是传送莫名失败;
  - 跨 zone 且 epoch 已被铸造时,被污染的 kFailed 会让玩家被踢线。
- `requestedAtMs` 在 SET 发出前就已置位。所以"SET 在途、交接的 EnterScene 还没发"这段时间里到达的外来应答,也会被吃掉。
- §11.4 登记的残余"5s 之后才到的迟到应答记到下一条请求头上",根源相同。

**改法**:新增一个只回显的关联字段,不复用 `request_id`。

1. **契约**
   - `EnterSceneRequest.correlation_id = 10`,`EnterSceneResponse.correlation_id = 6`,类型都是 uint64。
   - scene_manager 只在 `EnterScene` 最外层的 defer 里原样回显它,与 `player_id` 放在一起。这个 defer 晚于去重缓存的写入,所以重放时回显的是本次请求的值。
   - `enterSceneRequestFingerprint` 先把副本上的这个字段清零再算指纹。它不参与去重,也不参与路由。
   - 应答字段 5 留给 GO-2 的 epoch 回显(§13.7);请求侧后续新字段从 11 起用。*(2026-10-08 批注:字段 5 已被 GO-2 占用,即 `EnterSceneResponse.owner_epoch_after_rollback = 5`,proto 源在 `c6ba557e4`,生成物在 `11973ad27`。)*
2. **为什么不复用 `request_id`**
   - 收益为 0:每一代交接只发一条 EnterScene,去重永远不会命中。
   - 有真实代价:每条交接请求多一次 SETNX 和一次 EVAL,而这是热路径。
   - 会造出假的"执行中":go-zero 给 go-redis 设了 MaxRetries=3。读超时后 go-redis 会重发 SETNX,这次重发会对自己的 pending 报 InProgress,还会留下一个 60s 的占位。交接因此拿到一条号码匹配的失败应答,被白白撤回。login 的 request_id 去重也受这个问题影响,已另立任务,不在本节范围。
   - 契约冲突:幂等键要求同一逻辑操作重试时取同一个值;关联号要求每次发送都取新值,两者语义相反。
   - gRPC metadata 方案仍按 R11 不采用。
3. **统一发送出口**
   - scene 进程内所有 EnterScene 都只经 `player_lifecycle.cpp` 匿名命名空间里的 `SendCorrelatedEnterScene` 发出。在 generated 之外,这是唯一直接调用生成发送函数的地方。
   - 号由 `NextEnterSceneCorrelationId()` 分配:thread_local 单调计数,从 1 开始,恒非 0。
   - 公开入口 `PlayerLifecycleSystem::RequestSceneChange(player, smEntity, req, playerRequested)` 取代旧的在途登记函数。旧名直接删除,漏改的调用点在所有编译配置下都会硬报错。
   - 等待者把号记在自己的在途组件上:交接记在 `PlayerTravelHandoffComp.enterSceneCorrelationId`(0 表示交接的 EnterScene 还没发),普通换图记在 `PlayerSceneChangeInFlightComp.correlationId`。
   - 疏散 / 排空也取号。2026-10-08 之前只写进日志、不登记;CPP-3(§13.8)起先把号记到待确认表的条目上再发,应答 / 传输失败按号认领。
4. **分发**
   - `PlayerLifecycleSystem::DispatchEnterSceneReply` 调纯函数 `enter_scene_reply::Classify(replyTag, handoffInFlight, handoffTag, sceneChangeInFlight, sceneChangeTag)`,结果有七种(名表是 `kRouteNames`):
   - `travel_handoff` / `legacy_travel_handoff`:进交接裁决 `HandleTravelEnterSceneReply`(现已改为 private)。
   - `scene_change` / `legacy_scene_change`:先按值抄一份在途组件,摘掉,再交给 `HandleSceneChangeEnterSceneReply`。其中是原来段一的逻辑,一字不改:跟随只记日志;18 起同 zone 交接;其它错误码回 `kEnterSceneFailed`。
   - `scene_change_during_handoff`:按构造不可达。出现就丢弃并打 LOG_ERROR。
   - `unmatched`:丢弃。只有"有等待者,且应答是拒绝 / 重定向 / 发生在交接期间"的才计数(`IsSuspiciousUnmatched`)。路由先落地之后才到的纯成功迟到应答,只打 DEBUG。
   - `no_waiter`:打 DEBUG。
   - 外来的 redirect 也只记录、不销毁。
5. **滚动升级**
   - 应答号为 0,等价于旧版 scene_manager 没回显。这时退回改动前按 player_id 匹配的行为(`legacy_*`),**不 fail-closed**。
   - 不 fail-closed 的理由:fail-closed 会让窗口期内每次交接失败都冻满 30s;同 zone 放行后,源端冻结实体的 AOI 消息会串到已经在新场景的客户端(gate 栅栏只比对 player_id);看门狗无条件 DEL 会误删新节点的标记;`exit_wins` 也会失真。
   - 与改动前唯一的行为差别:"交接的 EnterScene 还没发"时到达的应答一律丢弃。这是严格的改进。
   - 结论:任意升级顺序、任意单边回滚,都不比改动前差。
6. **计数**
   - `[TravelHandoff]` 行末尾追加两项:
     - `reply_uncorrelated`:scene_manager 全部升级后应恒为 0。非 0 说明有 scene_manager 还是旧版,或者有发送点绕过了统一出口。
     - `reply_unmatched`:被丢弃的可疑外来应答。只看突增;不可达的 `scene_change_during_handoff` 也计在这里。
   - 号为 0 的应答第一次出现时,每个线程打一次 WARN `[EnterSceneReply] scene_manager did not echo correlation_id;falling back to matching replies by player_id…`。
   - `[TravelHandoff]` 的汇总定时器,现在在第一次发起交接时挂上,或者在第一次计这两项时挂上,以先到者为准。
7. **与 GO-2 的约定**
   - correlation_id 属于"这一次发送",在最外层 defer 里回显,不进去重缓存。
   - GO-2 的回显字段 5 只出现在 `ErrKafkaRoute` 错误应答里,本来就不进缓存。
   - GO-2 不区分号码是否匹配:交接应答的错误分支一律把回显打进日志(`HandleTravelEnterSceneReply`;`travel_handoff` 与 `legacy_travel_handoff` 两种路由都进它,同一行另带 `correlated=`),回显从不作采纳凭证(§13.7)。*(2026-10-08 按代码更正。原文写的是"GO-2 只读号码匹配(`travel_handoff`)的应答上的回显",那是落码前的约定;落码后头文件注释写明"correlated 为 true 也不采纳"。)*
8. **同批修正**
   - `player_team.cpp` 已由组队会话过目:跟随改走 `RequestSceneChange(..., playerRequested=false)`,成功和失败都释放单槽;失败时仍只记日志,不弹 tip,不进传送裁决。
   - `5f714aa46`:`c6d386bb4` 生成 C++ 时把 proto_path 设成了 `generated/proto/_unified`,导致 `scene_manager_service.pb.cc` 内嵌描述符的 go_package 漂成了 `proto/scene_manager`。C++ 窄面 regen 必须用仓库根作 proto_path,与规范生成器一致;Go 那一步用 `_unified` 是对的。

> **2026-10-17 契约勘误**：本节“应答号为 0 就按 player_id 退回”的生产路径已取代：每次调用按捕获的非零 requestTag / playerId 认领，旧版 SM 缺回显也可精确对应。响应中非零 player_id 或 correlation_id 不符则计 unmatched、记 ERROR 并丢弃；零回显不再使生产 `reply_uncorrelated` 增长。legacy 分支仅保留给单测或绕过统一出口的调用，传输失败仍是结果未知。

**落在哪**
- `proto/scene_manager/scene_manager_service.proto`。
- `go/scene_manager/internal/logic/enterscenelogic.go`:defer 回显、`enterSceneRequestFingerprint`。
- `cpp/libs/services/scene/player/comp/player_ownership_comp.h`:新增两个字段。
- `cpp/libs/services/scene/player/system/player_lifecycle.{h,cpp}`:`enter_scene_reply` 命名空间、统一出口、`RequestSceneChange`、`DispatchEnterSceneReply`、`HandleSceneChangeEnterSceneReply`、两项计数。
- `cpp/nodes/scene/rpc_replies/scene_manager_response_handler.cpp`:只转发给 Dispatch;镜像自动进场改走 `RequestSceneChange`。
- `cpp/nodes/scene/handler/rpc/player/player_scene_handler.cpp`:只改守护段内。
- `player_team.cpp`。
- 单测:`cpp/tests/cross_zone_test/cross_zone_test.cpp` 的 `EnterSceneReplyRoute.*`(9 个)与 `EnterSceneReplyEcs.*`(8 个);Go 的 `logic_test.go` 新增 4 个,`owner_epoch_test.go` 新增 `TestEnterScene_ResponseEchoesCorrelationID`。
- 窄面 regen 的产物:`go/proto/scene_manager/scene_manager_service.pb.go`、`cpp/generated/proto/scene_manager/scene_manager_service.pb.{h,cc}`,以及 `generated/proto/{_unified,db,login}` 下的三份暂存副本。

**验证清单**(全部未执行,交 Gemini)
1. **静态检查**,在仓库根执行:
   - `git grep -n "SendSceneManagerEnterScene" -- cpp ":!cpp/generated"` 应恰好 1 处,位于 `SendCorrelatedEnterScene` 里。2026-09-29 静读结果是 `player_lifecycle.cpp:393`。
   - `git grep -n "NoteSceneChangeRequested" -- cpp` 应为 0 处。
   - `git grep -n "HandleTravelEnterSceneReply" -- cpp/nodes` 应为 0 处。
2. **Go**:
   - 在 `go/scene_manager` 下依次跑 `go test ./internal/logic/ -run "TestEnterScene|TestEnterSceneFingerprint|TestIntegration_" -count=1` 和 `go test ./... -count=1`。
   - 在 `go/login` 下跑 `go build ./... && go test ./internal/logic/clientplayerlogin/... -count=1`。
   - 通过标准:全绿。新用例 `TestEnterScene_ResponseEchoesCorrelationID`、`TestEnterScene_ReplayEchoesCurrentCorrelationNotCached`、`TestEnterSceneFingerprint_IgnoresCorrelationID`、`TestEnterScene_SameRequestIDDifferentCorrelationIsInProgressNotConflict`、`TestEnterScene_CorrelationWithoutRequestIDNeverTouchesDedupe` 通过;既有的 `TestEnterScene_DirectSuccessReplaysFullCachedResponse`、`TestEnterScene_PendingDedupeReturnsRetryableErrorWithoutDeletingOwner`、`TestEnterScene_ResponseEchoesPlayerID` 不退化。
3. **C++**:
   - MSBuild 一律用 `/m:1 /nr:false /p:Configuration=Debug /p:Platform=x64`,顺序为 proto 工程 → core → scene 库 → scene 节点 → cross_zone_test。之后再补编一次 scene 库的 Release|x64:它没开 /WX,用来发现只在 Release 下暴露的问题。
   - 然后跑 `pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter cross_zone`。
   - 通过标准:退出码为 0 且没有 `[FAILED]`。退出码非 0 但没有 `[FAILED]`,按崩溃处理;0xC0000135 是缺 DLL。
   - `SceneChange18StillStartsSameZoneHandoff` 和 `LegacySceneChange18StillStartsHandoff` 是 `StartTravelHandoff` 第一次在单测宿主里运行。如果 `aborted` 的增量不是 1,先查快路径有没有命中。
4. **集成**:
   - 同 zone 起两个 scene 节点,设 `AllowUnsafeCrossNodeHandoff=false`,做一次跨节点换图。§11.2 的日志序列里,`[ZoneTravel] requested EnterScene … corr=` 的号要与随后 reply 日志里的号一致;`[TravelHandoff]` 行 `reply_uncorrelated=0`、`reply_unmatched=0`;`stale_owner_write_rejected` 恒为 0。
   - 双 zone 跑 `robot -c etc/travel_smoke.yaml`,期望输出 `TRAVEL_SMOKE_OK`。
   - `robot login-test` 应为 23/23。
5. **可选:降级演练**。新 C++ 配旧版 scene_manager 跑同一个换图场景,期望:
   - 每条应答都让 `reply_uncorrelated` 加 1;
   - 18 仍能起交接;
   - 交接应答亚秒内收敛;
   - 不出现 `stale_owner_write_rejected`。

**残余**
- §11.4 的"迟到应答记到下一条请求头上"已消除。**旧版 scene_manager 不回显时仍然存在**(走 `legacy_*` 分支)。
- **未关联证据 1:EnterScene 3.2 的路由落点。** 同 zone 交接落回本节点时,证据来自路由而不是应答,不带号,仍以 `kSucceeded` 进 `ResolveTravelOutcome`。过了 TTL 才以同节点路由落地的跟随或换图,会让本代传送作废:标记被撤回、静默解冻,不回档。
  - 3.2 判断"交接已发起"时仍用 `requestedAtMs != 0`,所以 SET 在途窗口里同代的迟到路由也会走到这里。复审建议收紧为 `enterSceneCorrelationId != 0`,留给 GO-2。*2026-10-08 批注:GO-2 落码时没有采纳这条收紧。`PlayerLifecycleSystem::EnterScene` 3.2 步的判据仍以 `requestedAtMs != 0` 表示"交接已发起"(另要求:同 zone 交接、没指定场景实例、路由带来的 epoch 非 0 且等于路由到达前的缓存值)。SET 在途窗口里的同代迟到路由仍会以 `kSucceeded` 进 `ResolveTravelOutcome`,去留由原子取证脚本裁决(§13.7 判定表 B12)。*
  - 根治要让 RoutePlayerEvent / PlayerEnterGameNodeRequest 携带关联号,需要改 Kafka 与 gate 的契约。
- **未关联证据 2:"应答是我的,归属变化却不是我的"。** 一条在交接开始前发出、在 scene_manager 里拖着的外来请求,可能凭本代刚写的标记过门并铸造 epoch;本代自己的请求随后拿到一条号码匹配的拒绝,而 epoch 已经变了。GO-2 推断因果时,不能假定"号码匹配的应答 ⇒ epoch 变化由本代造成"。
- **3.1 按路由无条件摘在途换图组件**(既有问题):旧请求的迟到路由会摘掉较新请求的记录。较新请求随后收到的 18 变成 `no_waiter` 被丢弃,玩家要等 TTL 过后再重试。
- 号是 thread_local 的,进程重启后会重复使用。排障时要把 player_id 和号一起看。
- 在途换图组件仍然只有一个槽。`IsSceneChangeBusy` 仍然必要,理由从"应答会串号"改为"只有一个槽":第二次登记会覆盖第一次的号。

### 13.2 交接冻结硬上限 + 晚发闸 +『标记已发出』统一收口(未编译)

**问题**。§12.3「冻结上限」一行列出了三段没有上界的冻结,核实后都成立:
- U1:`ResolveTravelOutcome` 在 Redis 未连接、应答形状不对、命令发不出去时,每 30s 重挂一次看门狗,次数和时长都不封顶。
- U2:SET 已发出,但回调一直不来。
- U3:DEL + MGET 已发出,但回调一直不来。*(2026-10-01 批注:按当时的写法描述。GO-2(§13.7)起核实是一次原子取证 EVAL,失败形态与处置相同。)*

另有三处问题:
- 两道看门狗按墙钟计时:muduo 的 `runAfter` 在 Windows 上走的是 system_clock。
- `RequestTravelEnterScene` 在 SET 已拿到 OK 之后,遇到"无 gate 会话 / 无 SceneManager"两个分支直接 `AbortTravelHandoff` 解冻,违反骨架(SET 发出后只许销毁)。
- `StartTravelHandoff` 的快路径不查同 key 是否还有未落地的存盘,标记写下之后,一笔更旧的存盘仍可能以当前 epoch 落地,破坏 I1。

C-5(客户端收到 34 是否一定断线)已由 §12.5.4 解除。

**改法**
1. **第一刀的判据**
   - 判据是 `travel_freeze_cap::IsHandoffMarkSent(requestedAtMs)`,即 `requestedAtMs != 0`。
   - `requestedAtMs` 在 `command()` 之前就写入。命令没发出去、或 SET 收到 ERROR 应答时,会在同一个调用或同一个回调里同步 Abort 并摘掉组件。所以只要观察到非 0,SET 一定已进缓冲、已执行,或结果未知。
   - 不看 `markEpoch`:它在 `command()` 返回后才写,一旦漏写,用 `requestedAtMs` 判只会落到销毁一侧,属于 fail-closed。
2. **常量**,都在新纯头文件 `cpp/libs/services/scene/player/system/travel_freeze_cap.h`。时钟用 `steady_clock`。

   | 常量 | 值 | 含义 |
   |---|---|---|
   | `kSaveBudget` | 30s | 存盘看门狗 |
   | `kReplyBudget` | 30s | 应答看门狗;原 `kTravelReplyBudgetSec` 的下限约束注释搬到了这里 |
   | `kVerifyMargin` | 5s | 一次 DEL + MGET 核实往返的余量。*2026-09-29 批注:GO-2 落码后(`a812187e8`,未编译)头文件注释已改为"一次核实往返(`ResolveTravelOutcome` 的原子取证 EVAL:删本族标记 + 读 owner_epoch / location)的余量",值不变,见 §13.7* |
   | `kFreezeCap` | 70s | 冻结硬上限 |
   | `kDispatchWindow` | 70 − 30 − 5 = 35s | 晚发闸 |
   | `kSweepInterval` | 1s | 上限扫描的周期 |
   | `kEarlyFireTolerance` | 1s | 看门狗提前触发的容差 |
   | `kClientAcceptedHandoffBudget` | 75s | 镜像客户端的 `CityTravelRequest.AcceptedHandoffBudgetSeconds`,两边必须同步修改 |

   四条 `static_assert`:
   - 存盘预算 ≤ 晚发窗口;
   - 窗口 + 应答预算 + 核实余量 ≤ 上限;
   - 容差 ≤ 核实余量;
   - 上限 + 扫描周期 < 客户端预算,即 71 < 75,余 4s。

   这 4s 要盖住网络往返。跨区时客户端从发请求之前就开始计时;同区换图是从受理应答到达才开始计,而服务端要等 scene_manager 回 18 之后才冻结,所以还要多盖住这一次往返。
3. **四个收口点**
   - 统一收口函数是 `ConcludeHandoffAfterMarkSent`,`MarkSentSite` 名表同时用作 `DestroyDeposedPlayer` 的 reasonTag,四个点如下:
     - `travel_freeze_cap`:1s 扫描发现冻结满 70s,且 SET 已发出。
     - `travel_dispatch_window`:`RequestTravelEnterScene` 发现冻结已超过 35s。这时 SET 已 OK,但 EnterScene 还没发。
     - `travel_no_gate_session`:`RequestTravelEnterScene` 发现 gate 会话已不在。
     - `travel_no_scene_manager`:`RequestTravelEnterScene` 发现没有可达的 SceneManager。
     - 以上是冻结上限落码时(`ccd4ba7f8`)的四个点。2026-09-29 批注:GO-2 落码时追加了第五个 site `travel_receipt_anomaly`(`a812187e8`,未编译),由 `ResolveTravelOutcome` 的判定表 B6 使用,也会踢线,见 §13.7。`travel_freeze_cap.h` 里 `MarkSentSite` 的注释现写"现 5 个"。
   - 收口的动作:
     - 会话还活着、且实体不在退出中时,先 tip 再踢线 34。跨区用 `kZoneTravelTargetBusy`,同区用 `kEnterSceneFailed`。34 的 reason.id 就是这个 tip 码。
     - 然后不存盘销毁。
     - 全程不发任何 Redis 命令,也不撤回标记。
   - 为什么不撤回标记:销毁之后,"ms 时刻的状态已落盘、本节点不再持有"已是事实,与断线释放标记 A1′ 同义。跨节点重登可以凭它过门,同节点重登由 A2′ 删掉它。
   - 为什么同 zone 也踢:到上限时 epoch 状态未知。除了"已放行、会话已改绑"这一种,其余情形(路由丢了、没放行、铸造后又回滚)不踢都会留下哑连接。
   - 收口时如果 `HasUnsettledPlayerSave` 为真,就推迟销毁(fail-closed),每次交接只报一次 ERROR,计 `destroy_deferred_unsettled_save`。这是上限**唯一**允许越过的例外。
   - SET 未发出一侧(扫描 kUnfreeze、set_mark 阶段的晚发闸)一律 `AbortTravelHandoff` 解冻并回 tip。*2026-12-05 更正:`AbortTravelHandoff` 现在先撤销交接资格(`kRevokeFenceLua`,原 H 轮换成新 H),Redis 回 1 才解冻并回 tip;撤销没确认(在途 / Redis 不可用 / 回 0 = 原资格已被取代)就保持冻结。所以冻结满 70s 时标记仍没发出、交接组件还在 = 撤销一直没确认,扫描的这一支早已不解冻:有未落定的存盘先等它落定,然后会话还在就 tip(`kEnterSceneFailed`)+ 踢线 34,不存盘销毁,reasonTag `handoff_revocation_unconfirmed_at_freeze_cap`。枚举 `kUnfreeze` / `kDestroy` 随之改名 `kDestroyMarkNeverSent` / `kConcludeAfterMarkSent`;set_mark 阶段的晚发闸仍走 `AbortTravelHandoff`。*
   - `RequestTravelEnterScene` 里原来那两处 Abort 已删除。
4. **快路径补写与 SM 预检**(均在 `StartTravelHandoff` 里)
   - 快路径补写:`SavePlayerToRedis` 判"盘上已是同一份"、但同 key 仍有未落地存盘时,强制调 `SavePlayerToRedisImpl(player, /*allowSkipWhenPersisted=*/false)` 真写一次,计 `handoff_fastpath_forced`。强制存盘也发不出去时,fail-closed Abort,reason 为 `could not force a save before writing the handoff mark`。写法与退出链的 M4 同构。
   - SM 预检:在冻结之前检查 `GetSceneManagerEntity`,为 null 时同步拒绝,打 WARN `[ZoneTravel] handoff not started for player … : no SceneManager node reachable`,不冻结。这样"SET 之后发现 SM 已消失 → 销毁 + 踢"只剩 SET 往返那几毫秒的窗口。
5. **看门狗按单调时钟复核**
   - `ArmTravelSaveWatchdog` / `ArmTravelReplyWatchdog` 改用 `RunAtMonotonic(steady 截止时刻, 原函数体)`。
   - 定时器醒来时,若离截止时刻还差 1s 以上,就按剩余时间重挂,计 `watchdog_early_fire`,打 WARN `[ZoneTravel] handoff watchdog fired …ms before its monotonic deadline`。
   - 设 1s 容差的原因:两只时钟的频率差和微秒截断,会造成毫秒级的伪提前;有了容差,正常运行不会抬高这个计数。
   - 墙钟前跳不会让任何判定提前。墙钟回拨仍会推迟所有 muduo 定时器,见残余。*(2026-10-16 批注:muduo `TimerQueue` 已改按单调时钟到期,墙钟前跳 / 回拨都不再影响定时器,这条复核降为纵深防御、正常运行不触发;见 [muduo-timer-cancellation-hazards.md](muduo-timer-cancellation-hazards.md)「定时器时钟」。)*
6. **1s 扫描为什么自己挂定时器**
   - 扫描由 `EnsureTravelFreezeCapTimer` 在第一次 `StartTravelHandoff` 时挂上,回调调 `EnforceTravelFreezeCaps(now)`,先收集到期的玩家,再由 `ExpireTravelFreeze` 逐个处置。
   - 不借 RedisSystem 的节拍,与 §12.6.10 第 16 条的取舍不同。原因:那一条说的是 Redis 命令重试(撤回、A2′),它们搭 RedisSystem 的 1s 重试节拍(当时还要与重连回调成对驱动;重连回调已于 2026-11-11 按 R14 删去,重试仍留在这个节拍上);本扫描是生命周期截止时刻,不发 Redis 命令,也不该随 RedisSystem 的 BeginShutdown 一起被取消。
7. **补记冻结起点**
   - `PlayerTravelHandoffComp` 新增 `frozenAtSteady` 与 `destroyDeferralReported`。
   - `ElapsedSinceFreeze` 发现冻结起点未写时,就地补记,计 `freeze_unstamped`,打 ERROR,返回 0。所以漏写起点只会让处置最多晚 70s。
   - 规格里的 `enterSceneSent` 字段没有加,日志里的 `enter_scene_sent` 由 `enterSceneCorrelationId != 0` 推出。
8. **计数与日志**
   - `[TravelHandoff]` 行末尾追加 8 项:
     - `freeze_cap_reached`:恒 0;
     - `dispatch_window_closed`:接近 0;
     - `mark_sent_destroyed`:新终态;
     - `mark_sent_client_reset`:上一项的子集;
     - `destroy_deferred_unsettled_save`:恒 0;
     - `freeze_unstamped`:恒 0;
     - `watchdog_early_fire`:非 0 说明墙钟前跳过;
     - `handoff_fastpath_forced`:趋势值。
   - 终态等式改为 `started == granted + resolved_in_place + aborted + exit_wins + mark_sent_destroyed + 在途 + 交接中被 CAS 拒而销毁的`。
   - 逐条日志:
     - `[ZoneTravel][FreezeCap] player=… action=unfreeze … handoff mark was never sent`;*(2026-12-05:现行代码不再打这一行,SET 没发出的一支到上限改为不存盘销毁,只有 `DestroyDeposedPlayer` 的 `[handoff_revocation_unconfirmed_at_freeze_cap] … destroyed without persisting (local state abandoned)`,见第 3 条的更正。)*
     - `[ZoneTravel][DispatchWindow] player=… stage=set_mark|enter_scene frozen_ms=…`;
     - `[ZoneTravel][MarkSentDestroy] player=… site=… target_zone=…(cross-zone|same-zone) mark=… enter_scene_sent=… corr=… evidence=… frozen_ms=… exiting=… kick=…: … (ownership UNKNOWN, not confirmed moved)`。site 为 `travel_freeze_cap` 时打 ERROR,其余打 WARN。*2026-10-01 批注:GO-2(§13.7)起新增的 `travel_receipt_anomaly` 也打 ERROR。*
   - 随后 `DestroyDeposedPlayer` 会打出 `[<site>] local entity for player <P> destroyed without persisting (local state abandoned)`。它只说明本地实体被丢弃,归属判读以前一行 MarkSentDestroy 为准。*2026-10-18 批注:原文 `(ownership moved away)` 已随 ECS 第 6 批 T2.1 改为 `(local state abandoned)`。*
9. **与相邻机制的交互**
   - I0 的三处机制都没动:`IsSceneChangeBusy`、`ResolveTravelOutcome` 在同一连接上先 DEL 后 MGET、落点 Lua 复核标记原文。本项也不往待撤回表加任何条目。*2026-09-29 批注:这句对本项落码时(`ccd4ba7f8`)成立。GO-2 落码后(`a812187e8`,未编译),第二处已改为一条原子 EVAL `travel_outcome::kLuaJudgeTravelOutcome`,由脚本本身保证"拿到有效应答 ⇒ 本族标记已删",不再依赖同一连接上的执行顺序,见 §13.7。*
   - 原有两处"SET 已 OK 却解冻"的违例改走销毁,I2 / I3 的违例面只减不增,`IsCrossZoneFrozen` 没改。
   - 与 GO-2 判定表的分工:ConcludeHandoffAfterMarkSent 在上限到期时**不读回执**。GO-2 定稿的判定表 B3 行也写的是"上限到期不读、判不清、销毁 + 34",不变量清单里"除非有匹配回执"那一句以 §13.7 的表为准。
   - 如果以后有设计要在受理(`StartTravelHandoff` 回 `kSuccess`)与冻结之间插入异步等待,只能二选一:在受理之前等;或先 emplace 交接组件、在受理时刻就写 `frozenAtSteady`。否则客户端 75s 的前提会失效。

**落在哪**
- 新文件 `travel_freeze_cap.h`,已登记进 `scene.vcxproj` 与 `.filters`。
- `player_lifecycle.{h,cpp}`:`RunAtMonotonic`、`EnsureTravelFreezeCapTimer`、`ElapsedSinceFreeze`、`HasLiveGateSession`、`EnforceTravelFreezeCaps`、`ExpireTravelFreeze`、`ConcludeHandoffAfterMarkSent`、两处晚发闸、两道看门狗、`StartTravelHandoff` 的三处改动。
- `player_ownership_comp.h`、`player_frozen_comp.h`:注释与字段。
- 单测:`cross_zone_test.cpp` 的 `TravelFreezeCap.*`(8 个)与 `TravelFreezeCapEcs.*`(8 个)。
- 客户端的三处注释并入了 §13.6 的客户端提交。

**验证清单**(全部未执行,交 Gemini)
1. **编译**:在仓库根执行 `msbuild game.sln /m:1 /nr:false /p:Configuration=Debug /p:Platform=x64`。通过标准:scene 库、scene 节点、cross_zone_test、currency_test、bag_test 都是 0 error。`currency_test/asset_op_system_test.cpp` 与 `bag_test/player_battle_settlement_test.cpp` 逐字段 emplace 了 `PlayerTravelHandoffComp`,要能编过。
2. **单测**:
   - 先跑 `cross_zone_test.exe --gtest_filter=TravelFreezeCap*:TravelOutcomeReset.*:HandoffMarkWithdrawQueue.*:ExitPersist*:ExitRelease*:CrossZone*`,再不带 filter 跑全量。
   - 再跑 `pwsh tools/scripts/run_cpp_tests.ps1 -Build`。
   - 通过标准:新增 16 个全绿,既有用例的数量和结果不变。
3. **目检**(单测覆盖不到的部分):
   - `StartTravelHandoff` 的快路径补写与 `HandleExitGameNode` 的 M4 是否同构;
   - `RequestTravelEnterScene` 里是否已经没有 `AbortTravelHandoff`;
   - `ConcludeHandoffAfterMarkSent` 是否先踢、后调 `DestroyDeposedPlayer`,且全程不发 Redis 命令;
   - `RunAtMonotonic` 的 lambda 是否只捕获值;
   - `EnforceTravelFreezeCaps` 是否先收集、后处置,且没有用 `get_or_emplace`。
4. **回归**:
   - 用 `pwsh -File tools/scripts/dev_tools.ps1 -Command dev-start-zones -Zones 1,2` 起双 zone,在 `robot/` 下执行 `.\robot.exe -c etc/travel_smoke.yaml`,期望 `TRAVEL_SMOKE_OK`。
   - 最后一行 `[TravelHandoff]` 里,上面 8 项除 `handoff_fastpath_forced`(如实记录)外都为 0,并满足 `started == granted + resolved_in_place + aborted + exit_wins + mark_sent_destroyed`。
   - 全程不出现 KickPlayer;runbook B1 仍是"解冻 + tip,不踢线"。
5. **H1:上限销毁**。robot 的预算只有 60s,看不到这一支,要用 Unity 客户端(DevAutoPilot `-travelZone 2` 或地图窗)。
   - 注入:先 `dev_tools.ps1 -Command go-svc-stop -GoServices scene_manager`(K-SM),在 SM 的 etcd 租约内发起跨区传送;scene 日志出现 `requested EnterScene` 约 25s 后,执行 `docker exec redis redis-cli CLIENT PAUSE 60000 ALL`。
   - 期望:
     - 在 `handoff started` 之后 70–71s,出现 ERROR `[ZoneTravel][MarkSentDestroy] player=<P> site=travel_freeze_cap … enter_scene_sent=1 … kick=1`,紧接着出现 `[travel_freeze_cap] … destroyed without persisting (local state abandoned)`;
     - 客户端出现 `[gate] kicked by server reason=<kZoneTravelTargetBusy>` 并回到选服;
     - `[TravelHandoff]` 行 `freeze_cap_reached=1 mark_sent_destroyed=1 mark_sent_client_reset=1`。
   - 恢复后:重登成功、金币等于出发时的值、`owner_epoch` 没被推进、没有 `stale_owner_write_rejected`。
   - 如果日志出现 `handoff not started … no SceneManager node reachable` 或 `site=travel_no_scene_manager`,说明 SM 已先被摘掉,记为 SKIP,调整 K-SM 的时机后重做。
6. **H2:晚发闸**(能造就做,造不出记 SKIP)。
   - 前提:让交接走快路径("handoff started"与"requested EnterScene"之间没有存盘落地)。
   - 注入:发起传送前一刻执行 `docker exec redis redis-cli CLIENT PAUSE 40000 WRITE`。
   - 期望依次出现 `[ZoneTravel][DispatchWindow] … stage=enter_scene`、`[ZoneTravel][MarkSentDestroy] … site=travel_dispatch_window … kick=1`;没有 `[ZoneTravel][WithdrawMark]`;`dispatch_window_closed=1 mark_sent_destroyed=1`。
   - 如果看到的是 `handoff save did not land in time`,说明没走快路径,记 SKIP。
7. **墙钟跳变不做**(改系统时间属于修改系统设置,AGENTS §10.2),只靠 `ShouldRearmEarlyFire` / `RemainingUntil` 的单测覆盖。
8. runbook v2.5 的场景 H 是本清单 5、6 两步的可执行版。

**残余**
- **"服务端最迟约 71s 出结论"有两个例外**:
  - 收口时有未落地存盘,会推迟销毁。redis_client 在 Redis 不可用时无限重试、从不放弃,所以这种推迟没有上界。按推理,快路径补写之后这一支不可达。
  - ~~墙钟回拨 X 秒,会把包括 1s 扫描在内的所有 muduo 定时器推迟最多 X 秒。这是引擎级问题,本项不修。~~
    *(2026-10-16 批注:已由 muduo 定时器改单调时钟消除,见 [muduo-timer-cancellation-hazards.md](muduo-timer-cancellation-hazards.md)「定时器时钟」;未编译,待验证。)*
- **上限到期一律踢线,可能多踢一次**:
  - 同 zone:交接其实已放行、会话已改绑时,34 会断掉这条合法会话。gate 不核对 34 来自哪个节点,精确修法属于 §12.5.6 残余 1 的另案。*2026-10-23:gate 已只认会话当前绑定 scene 进程的 34(未编译),见 §13.10 第 3 条。*
  - 跨 zone:34 可能先于一次迟到但成功的 124 到达。
  - 两种情况数据都安全,代价是玩家多重登一次。
- **行为变化**:"SET 已 OK 之后才发现没有 gate 会话 / 没有 SM"由"解冻 + tip"改为"tip + 34 + 销毁"。SM 预检已把常见情形挡在冻结之前。
- **销毁后迟到的 Redis 命令**:
  - 在途的 DEL(U3)可能才执行,把标记删掉,之后跨节点重登回 18,要等断线租约。只影响活性。*2026-10-01 批注:GO-2(§13.7)起在途的是取证 EVAL,迟到执行时只删本次交接这一族标记,后果相同。*
  - 半开连接里滞留的 SET 可能在 A2′ 之后才落地,与 §12.6.4 M13 同类。*2026-10-23 更正:它在新持有者登记之后执行时会被 `handoff_fence` 拒绝(r2-lc#1),见文末「r2-lc#1 / r2-lc#2」节。*
- ~~**SET 回调 ERROR 分支的代际问题**(复审发现,既有代码):它只在 `requestedAtMs` 相等时清 `markEpoch`,但随后的 `AbortTravelHandoff(playerId, "handoff mark write failed")` 不校验代际。上限销毁后,若玩家在同节点重登并发起新一代交接,旧 SET 迟到的 ERROR 会把新一代解冻并登记撤回,违反 I2 / I3。上限让这个前提变得可达,交 GO-2 判定表的属主定(§13.7)。~~ **已由 GO-2 落码修复**(2026-09-29,`a812187e8`,未编译):SET 回调收到 ERROR 时改调 `HandleTravelMarkWriteRejected(playerId, requestedAtMs, err)`。它先查交接组件,不在或 `requestedAtMs` 不等,就打 WARN(`… that handoff generation is no longer in flight … ignoring the late reply`)直接返回;只有同一代交接才清 `markEpoch` 并 Abort。
- **`RequestTravelEnterScene` 的会话判断仍比 `HasLiveGateSession` 弱**(既有):会话 id 有效、但 SessionMap 已不映射到本玩家时,照样发 EnterScene。
- **计数双计**:enter_scene 阶段的晚发闸先计 `dispatch_window_closed` 再调 Conclude;Conclude 若推迟,之后还会被上限扫描再计一次 `freeze_cap_reached`。按推理不可达。
- robot 的 60s 预算覆盖不到上限分支;C++ 计数只进汇总行,不进 Prometheus(runbook G1)。*2026-11-27 订正:交接计数 10-24 起已导出为 `scene_travel_handoff_*`(runbook G1 已补);退出收尾的 `[ExitPersist]` / `[ExitRelease]` / `[RelocateConfirm]` 11-27 起也导出(`scene_exit_*`、`scene_relocate_confirm_events_total`)。*
- ~~`cpp/nodes/scene/main.cpp` 里"冻结的超时恢复由它自己的应答看门狗负责"的注释已过时,待 CPP-3 那一步顺手改。~~ **已改**(2026-10-09,随 CPP-3 的审查修正提交,只改注释:收口由存盘 / 应答看门狗与 70s 冻结硬上限负责)。

### 13.3 CPP-2 gate 侧进场转发补发(未编译)

**2026-11-05 更新**:通信就绪已统一由 `RpcClient` 持有,见 [muduo-rpc-channel.md §8.3](muduo-rpc-channel.md)。Gate 不再保存握手章或安装握手成功业务钩子;欠账只由业务事件与自己的 250ms 扫描推进。本节的现行机制、状态与可观测性已按此同步;初版问题背景、文件清单与验证清单保留为历史记录,不能用其旧日志或测试数量判断当前版本是否通过。

**初版问题背景(历史)**。在 gate 侧,RoutePlayerEvent 丢失后没有任何补发。初版证据:
- `RoutePlayerEventHandler` 找不到目标节点时打 ERROR 就返回,会话仍指向原节点。
- `ForwardPlayerToScene` 调 `RpcClient::CallRemoteMethod` 后无条件返回 true,而后者在未连接时只打一条 ERROR 就丢。
- "TCP 已连上"不等于"可以交付":gate 连上 scene 之后,要过 **0.5s** 才发 NodeHandshake,scene 收到握手才建 RpcSession。缺这个 RpcSession 时,scene 发往客户端的推送(包括 NotifyEnterScene)都会被丢掉。所以连上后约 0.5s 内发出的进场,玩家会被载入,但进场通知会丢。
- 同 uuid 重新注册时,node_connector 直接 destroy 旧实体,不发 `OnNodeRemoveEvent`,会话指向就停在一个已销毁的实体号上。
- BindSession 晚到时,登录类型可能永远挂在会话上。
- 结果是玩家在线,却没有实体,也收不到任何提示。登录链路上同样存在,不是传送特有。

**2026-12-22 补**:本节管的是「有新路由、但转发不出去」。节点整个没了、又没有新路由来的会话,由同一个 250ms 扫描另走一条判定:3 秒后推 1003、关连接,见 [scene-node-loss-player-recovery.md](scene-node-loss-player-recovery.md)。

**现行机制**:转发前通过通信层判断链路是否可交付,交不出去就在会话上记欠账,按有上限的节奏补发,超限就收口。保留现有 NodeHandshake wire 与客户端契约;业务不依赖握手步骤或连接成功事件。
1. **不变量**
   - I1:一次路由决策最多转发一次。kSent 的含义是"已交给通信层确认就绪的当前链路",不代表 scene 已处理。欠账只在本地确定没发出去时续期,一旦 kSent 就清掉欠账,绝不重发。
   - I2:欠账和路由快照都存在 SessionInfo 里,只由主 EventLoop 线程读写;会话 erase 时随之消失。
   - I3:每次尝试都按业务 node_id 重新解析节点实体,不缓存实体号。
   - I4:截止时刻一律按 `steady_clock` 判断,muduo 定时器只负责唤醒。
   - I5:路由(sceneId + 节点指向)只在转发成功那一刻才提交。失败窗口内,会话仍指向上一次成功提交的节点,客户端消息和断线后的 ExitGame 都去旧节点。
   - I6:放弃时只做三件事:推 tip、踢线、关连接。
2. **状态**,在新头文件 `cpp/libs/services/gate/session/comp/pending_scene_entry_comp.h` 里:
   - `SceneForwardResult`,名表为 `sent / node_not_found / no_rpc_client / not_connected / invalid_route`;未连接或通信建立尚未完成都归 `not_connected`,业务不单列握手状态。
   - `SceneRouteTarget{playerId, nodeId, sceneId}`;
   - `PendingSceneEntry`。
   - SessionInfo 新增两个字段:`lastSceneRoute`(每次路由到达时无条件覆盖,供 BindSession 晚到时建欠账)和 `std::optional<PendingSceneEntry> pendingSceneEntry`。
3. **通信层提供链路就绪能力**
   - 节点客户端显式选择 `Readiness::kAfterHandshake`,每次 TCP UP 立即发送一次现有 `NodeHandshake`,3s 截止。通信层核对预期实例身份及本次连接后才提交 Ready;普通业务 `CallMethod` / `SendRequest` 统一受此门禁约束。
   - 身份双向核对:请求点名要连的 scene 实例(`expected_peer_uuid`),scene 不是它就拒绝、不换回推用的 `RpcSession`(scene 原地重启时,gate 指向旧实例的连接不能顶替真正链路);失败按 0.5s 起翻倍、8s 封顶退避后关闭重连。细节与理由见 `muduo-rpc-channel.md` §8.3。
   - `ForwardPlayerToScene` 只查询 `RpcClient::IsReady()`:未就绪时返回 `kNotConnected`,不比较连接、不写业务握手组件。握手失败、旧连接回包和关机后的晚回包都不能使替代连接就绪。
   - 已删除 `SetHandshakeSucceededHook`、`SceneLinkHandshakeComp`、`OnSceneLinkHandshaken` 与业务侧 `ClassifySceneLink`。通信成功不遍历玩家会话,不提前调整欠账时间。
   - pending 由自己的扫描按 `nextAttemptAt` 推进;退避封顶 2s、扫描周期 250ms。短暂 TCP 断开只使链路不可用,不删除玩家内存或会话路由;节点 UUID 变化仍按新进程处理。
4. **一次尝试**:纯逻辑 `gate_scene_route::AttemptPendingSceneEntry`,解析器和转发器都注入,可以单测。
   - 先过玩家围栏,再解析节点。
   - 解析成功后调 `CompareSceneNode`(只比较、不改写)→ `ApplyRoute` → 转发成功才 `SetEntityId` 并清掉欠账。
   - 失败时由 `RecordSceneEntryFailure` 决定重试还是放弃。
   - `RebindSceneNode` 在生产路径上已不再调用,只留给已有用例钉住原语语义。
5. **参数**,都在 `scene_route_helper.h`:
   - `kSceneEntryRetryBudget` 20s:只给尚未发出的进场意图有限的等待时间,远小于客户端等进场的 60s。通信重连与身份确认由通信层推进,不再额外等待原来的 0.5s 首次握手定时器;此预算不保证任意停机长度都能恢复。
   - `kSceneEntryNodeDiscoveryBudget` 3s:找不到节点时只给这么多时间。
   - 退避:`kSceneEntryInitialBackoff` 250ms,每次翻倍,`kSceneEntryMaxBackoff` 2s 封顶。
   - `kSceneEntryMaxAttempts` 16,作纵深上限。
   - 扫描周期 `gate_scene_entry::kSweepIntervalSeconds` 0.25s。
   - 不加抖动:每次尝试只是本地判断,真正的远端副作用每个路由决策只有一次。
6. **取消**
   - 会话被 erase 时,欠账随之消失。
   - 每次尝试都先查客户端连接:不可用就撤销欠账,计 `session_closed`。
   - 新路由到达时,整体替换欠账并重新计时,计 `superseded`。
   - 玩家围栏不符时撤销欠账,计 `player_changed`,不踢线。
7. **收口契约**(`GiveUpSceneEntry`):
   - 打 ERROR `[SceneEntry] giving up session_id=… player_id=… entry_player_id=… target_node_id=… scene_id=… attempts=… first_failure=… last_failure=… elapsed_ms=…`。注意 `elapsed_ms` 的值后面紧跟着 `,push kEnterSceneFailed and disconnect;close session`,没有空格。
   - 然后依次执行:`SendTipToClient(kEnterSceneFailed)`(msg 23)→ 踢线 34(reason 为 `kEnterSceneFailed`)→ `conn->shutdown()` → `forceCloseWithDelay(1.0)`。
   - 之后的断线回调发出的 ExitGame 落到旧节点,由那边按"SET 是否已发出"的骨架处置。gate 不做任何假设。
8. **入口**,只改守护段:
   - `RoutePlayerEventHandler` 调 `OnRouteDecision`;
   - `BindSessionEventHandler` 调 `OnLoginTypeBound`,晚到时凭 `lastSceneRoute` 建欠账(`EntryForLateLoginBinding`);
   - gate `main.cpp` 用 `sceneEntryRetryTimer` 每 0.25s 调一次 `RetryDueSceneEntries`。
9. **可观测性**
   - `[SceneEntry] forward deferred` / `forward recovered` 按 1/64 采样,第一条必打。
   - `giving up` 不采样。
   - 通信层确认就绪时打 `Node link ready: type=… uuid=… node_id=… zone=…, peer=…`;握手失败打 `Node handshake failed: …`(格式见 `muduo-rpc-channel.md` §8.3 表)。Gate 业务不再打 `scene link ready` 或计 `links_ready`。
   - 30s 汇总行 `[SceneEntry] deferred= recovered= gave_up= superseded= session_closed= player_changed= pending=`,有变化才打。
   - 原来逐条的 `RoutePlayer: scene node not found in registry` 等三条 ERROR 已删除(已核实没有下游依赖)。

**与其它节的关系**
- §12.5.2 方向②:本节覆盖了"路由到了 gate、却没交给 scene"这一半;"路由根本没到 gate"那一半仍然没做。
- §12.5.5 login 的 3023 是 EnterScene 被显式拒绝的出口,这时根本没有路由;§12.5.6 的 3027 + 34 由源 scene 发出。本节由 gate 发出 3023 + 34 并强制关连接,客户端走同一条收口路径。
- §12.6.4 M8 / M10 不在"本地没发出去"的判定范围内,不受影响。
- 与冻结上限的关系:放弃后的 ExitGame 落到旧节点,与"路由没到 gate 就断线"是同一条既有路径,本节没有新增任何解冻或销毁入口。

**现行验证要求(2026-11-05)**
- `routing_identity_test` 保留未发待办的期限、退避、身份与路由提交契约,不再以 `SceneLinkReady` 的业务握手章测试验证通信层。真实连接上的 Ready、重连、旧连接与关机晚回包由 `rpc_client_lifecycle_test` 覆盖。
- 联调使用通信层的 `Node link ready` 与进场 `forward deferred / forward recovered / giving up` 观察当前行为;不要求已删除的 `scene link ready`、`links_ready` 或 `handshake_pending`。
- 仅恢复链路时,既有玩家与 Gate 路由不得被清除;未发 pending 可由独立扫描推进,已经交出的进场和普通业务请求不得因重连重放。实际编译、测试与联调证据另行记录,下列初版清单不是本次执行结果。

**初版文件与单测清单(历史)**
- 新增:`pending_scene_entry_comp.h`;`cpp/nodes/gate/handler/event/scene_entry_dispatch.{h,cpp}`,已登记进 `gate.vcxproj`、`.filters` 与 `CMakeLists.txt`。
- 修改:
  - `scene_route_helper.h`:纯逻辑与常量;
  - `gate_event_handler.cpp`、`rpc_replies/scene_response_handler.cpp`:只改守护段;
  - gate `main.cpp`;
  - `session_info_comp.h`。
- 单测:`routing_identity_test.cpp` 新增 30 个:`SceneRouteEntry` 从 16 个增到 17 个,另有 `SceneEntryRetry` 11、`SceneLinkReady` 4、`SceneEntryAttempt` 9、`SceneEntryLateLogin` 5。

**初版验证清单(历史)**(初版记为全部未执行,以下旧日志、命令与数量原样保留)
1. **编译**:
   - 依次执行 `msbuild cpp\libs\services\gate\gate.vcxproj /m:1 /nr:false /p:Configuration=Debug /p:Platform=x64` 和 `msbuild cpp\nodes\gate\gate.vcxproj`(参数相同)。
   - 通过标准:0 error。
   - 重点核对:scene / common / login 三份 error_tip 头在同一编译单元里没有同名冲突;`scene_response_handler.cpp` 能解析 `handler/event/scene_entry_dispatch.h`;steady_clock 的 `std::min` 两侧类型一致。
2. **单测**:
   - 编 `cpp\tests\routing_identity_test\routing_identity_test.vcxproj`,先跑 `--gtest_filter=SceneRouteEntry.*:SceneEntryRetry.*:SceneLinkReady.*:SceneEntryAttempt.*:SceneEntryLateLogin.*`,期望 46 个全绿;再跑全量。
   - 该工程的 Debug|x64 没有 `/utf-8`,在 ACP 为 936 的机器上编译时要留意中文字面量。
3. **联调**,按本地开机 runbook 起全栈:
   - **基线**:每个 scene 节点各出现一条 `[SceneEntry] scene link ready`;`robot login-test` 23/23;gate 日志里没有 `[SceneEntry] giving up`,也没有 `failure=handshake_pending`。
   - **场景 SE**:
     - 操作:zone 1 只起一个 scene,测试号已在游戏内,用 `taskkill /F` 硬杀这个 scene,30s 内让客户端回选服重登。登记还在的 60 秒里(`NodeTTLSeconds`,2026-12-22 前 180)location 仍会指向这个节点,整个过程要在这之内做完;还要占住它的端口,否则几秒后登记就被同机节点撤掉(runbook 的 HOLD-PORT)。
     - 期望依次出现:`forward deferred … failure=not_connected` → 约 20s 后 `giving up … attempts=`(12–16)`last_failure=not_connected elapsed_ms=`(20000–20300)→ `Client disconnected`。客户端显示"进入场景失败,请稍后再试。请重新登录。"并回到选服。
     - login 直接推 3023、gate 没有任何 `[SceneEntry]` 行时,记为未命中。
     - 按启动器重新拉起 scene 后,应出现 `scene link ready`,再登录能正常进场。
   - **场景 SE2**(尽力而为):第二个 scene 刚注册时让一批 robot 登录。若命中 `forward recovered`,同一 session 必须真的进场,新节点日志里不得出现 `RpcSession not found for gate`。
   - runbook v2.5 的场景 SE 是可执行版。

**残余**
- **L1**:kSent 之后在路上丢失,检测不到。例如字节进了发送缓冲后连接断开,或 scene 处理前崩溃。登录时由客户端的 60s 兜底;游戏内没有兜底。二期可以用现成的 `Gate.PlayerEnterGameNode` 做确认看门狗。
  - **2026-10-16 更正**:`Gate.PlayerEnterGameNode`(42)已于 RpcChannel 批 7 退役并从 proto 删除(42 号留墓碑;全仓无发起端、无栅栏写路径,见 [muduo-rpc-channel.md §20.3](muduo-rpc-channel.md)),不再是「现成」的。
    二期做确认看门狗应让 gate 对 `Scene.PlayerEnterGameNode` 改用 `CallMethod` 拿送达确认(muduo-rpc-channel.md §14 第 4 项)。
- **L2**:kSent 之后被 scene 拒绝(A2′、载入失败、场景不存在),只推 tip、不踢线,会话已提交到新节点。
- **L3**:一条已投递、之后又被 scene_manager 回滚的路由,会在 ≤3s(找不到节点)或 ≤20s(通信未就绪)内被补发,会话改绑到新节点 X,随后被 X 的 A2′ 拒建。若源端已凭回滚回执解冻,活实体会失去输入和 ExitGame,变成卡死加僵尸;不会双主。这一条已交给 GO-2,GO-2 定稿把它列为可接受结局(见 §13.7 残余"gate 迟到改绑"一条)。
- **L4**:跨会话乱序。旧会话还在重试时玩家顶号进了同一个 X,旧会话的迟到转发可能抢走新会话的实体。连接检查把窗口限定在"KickPlayer 迟到"之内。根治在 scene 侧:`PlayerEnterGameNode` 不应无条件摘掉在用会话,遇到过期 epoch 应直接拒绝。本轮不做。
  - **2026-10-14 更正**:已由 [scene-enter-session-fence.md](scene-enter-session-fence.md) 处理,但判据不是 epoch:同一节点上顶号两次路由的 owner_epoch 相同(R1),比 epoch 修不了。改为登录代次(login 持锁铸造,随 Bind / 路由带到 gate,gate 盖章后进 `PlayerEnterGameNodeRequest`),scene 入口第一步零副作用判定,跨会话且代次更旧即拒。
- **L5**:20s 只盖得住短重连。gate→X 单向分区、X 在 etcd 里却仍健康时,会形成"每 20s 被踢一次"的循环。
- **L6**:通信层必须完成当前连接的身份确认才能交付业务;持续不能 Ready 时,未发待办仍按 20s 预算收口。防线是通信层 `Node link ready`、真实连接生命周期测试,以及基线 login-test 零 give-up;Gate 不再有另一份可能漏写的业务就绪标记。
- **L7**:行为变化五处:
  - scene_id 为 0 的路由改为踢线;
  - 找不到节点改为 3s 后踢线;
  - BindSession 晚到的补发有上限,会踢线;
  - 通信未就绪的转发被推迟;
  - 失败窗口内旧指向无效时,客户端请求收到 `kServiceUnavailable`。
- **L8**:放弃时的 ERROR 不采样,量级等于故障期间的进场数。
- **L9**:同一条连接上换角色的流程没有核实,客户端也没有这种调用。
- **复审补充一:玩家围栏排在覆盖之后。** `OnRouteDecision` 先覆盖 `lastSceneRoute` 并整体替换欠账,围栏要到尝试里才判;`RoutePlayerEventHandler` 在此之前还无条件覆盖了 `homeZoneId` / `ownerEpoch`。一条属于别的角色的迟到路由,会冲掉当前角色的欠账,只能等客户端 60s 超时。当前客户端不会触发(L9)。
- **复审补充二:按 node_id 重新解析,放大了 GO-3 的 R1 窗口。** 每次尝试都按 node_id 解析,可能把发给 X 的路由交给复用了同号的新进程,把 GO-3 残余 R1 的窗口延长到 ≤20s(找不到节点时 ≤3s)。修法是记下首次解析成功的 uuid、之后按 uuid 解析,与 GO-3 一起报用户拍板(§13.9)。2026-11-05 已删除原先按 node_id 提前唤醒欠账的握手钩子,不改变本条业务路由仍按 node_id 解析的残余。

### 13.4 P3 收尾:GO-6 / GO-4 残余 / 告警盲区(2026-09-28,未编译、未测试)

三项互不依赖,只改 `go/scene_manager`、告警 yaml 与文档,不碰 proto 和 C++。I0 / I3 依赖的机制一处都不碰;GO-4 只删 location,不碰 owner_epoch 键,与 GO-2 正交。

**GO-6:death_at 没写进,就不把节点摘出负载集**

问题见 §12.3 GO-6 行:`markNodeDeath` 写 `death_at` 失败后,仍无条件 ZREM 负载集。

改法:
- **两条不变量**:
  - G6-I1:节点被摘出负载集时,要么它的 `death_at` 已落地,要么本进程从第一次尝试摘它起(单调时钟)已满一个再入屏障。
  - G6-I2:"已判死、但还留在负载集"的推迟态期间,任何路径都不改写它名下的 scene ownership。
- **G6-I2 靠三层保证**:
  1. 节点在负载集里,`IsNodeAlive` 就为真,接管、改派、紧急迁移都会拒绝;
  2. `world_init` 的两处改派额外要求 `!IsNodeAlive(targetNode)`,不在负载集就不改派。原因是 CreateScene 慢路径会在任意副本上跑 `initWorldScenesForZone`,新领导者在 resync 之前也可能先处理 PUT,所以不能只靠领导者内存里的队列。这一层顺带补上了领导者缺位期间死掉的节点被提前改派的既有漏洞;
  3. 持有推迟队列的领导者上,`CanReclaimDeadNode` 对推迟态恒返回 false;`orphan_cleanup` 也补上了推迟态的判断。
- **推迟摘除的队列与重试**(`reentry_barrier.go`):
  - `markNodeDeath` 改为返回 error。写失败或 ZREM 失败时,进推迟队列 `deferNodeDetach`,由 `retryDeferredNodeDetaches` 在 5s ticker 和每次 fullSync 上驱动。
  - 写 death_at 那一段的截止是一个屏障(默认 20s),到期后不带标记摘除,记 expired。
  - ZREM 那一段的放弃期限是 `deferredNodeDetachGiveUpAfter` = `constants.NodeDeathMarkTTL`(10 分钟),到期记 abandoned。
  - 不加退避和抖动:单写者对每个死节点只有一两条命令,节拍来自现成的固定周期 ticker。
  - 节点在推迟期间重新注册:PUT 时调 `cancelDeferredNodeDetachOnReregister`,把判死时刻的快照交给收尾队列。
  - 失去领导权:丢掉全部任务,不碰 Redis。
- **fullSync 的清扫**:抽成 `sweepStaleLoadSetMembers`,与 watch DELETE 走同一条摘除路径(`removeNodeFromRedis` → `detachDeadNode`)。清扫从不判截止,也从不不带标记摘除。
- **为什么不照 §12.3 原文让 fullSync 返回 error**:
  - (a) fullSync 出错时外层循环不进 watch,ticker、rebalance、PUT/DELETE 处理会一起停住;
  - (c) 两条路径做的是同一个动作,应共用一个队列和一组单测。
  - 原先的理由 (b)(持续拒 SET)已更正为前瞻理由:K8s 目前没设 maxmemory,本地是 allkeys-lfu;将来定上限时必须用 noeviction,那时才会出现拒 SET 而放行 ZREM。
- **失败分支**:
  - 写失败、但 Redis 其实正常:下一拍补写成功,再摘除,记 recovered。
  - 写一直失败:满一个屏障后不带标记摘除,记 expired。
  - death_at 已写、ZREM 失败(Redis 挂了或熔断打开):进队列;节点留在负载集、类型镜像保留、不入收尾队列。每拍"重写 death_at + ZREM",成功记 recovered,10 分钟仍不成功记 abandoned。
  - SETEX 超时但其实已执行:下次重试再写一次(屏障只会往后推),然后再摘。
  - 推迟期间重新注册:PUT 触发 cancel,快照交收尾队列,不写 death_at、不摘,记 dropped;万一漏了 PUT,重试时在 knownNodes 里看到它,走同一个函数。
  - 失去领导权:丢掉全部任务,不碰 Redis,记 dropped;新领导者的 sweep 会在负载集里重扫到它,首次观察时刻用新领导者自己的(更晚,方向保守)。
  - 同一节点被重扫又失败:保留最早的首次观察时刻和最早的快照。
  - 进程重启:队列丢失;节点仍在负载集,新进程首次 fullSync 会重扫到它。
- **可用性代价**:推迟期间死节点仍在负载集(默认 ≤20s,ZREM 失败时 ≤10 分钟):CreateScene 可能选中它;进它名下场景的 EnterScene 会落成 CPP-2 那种哑连接;新频道可能铺到它上面。这与"进程已死、租约未到期"那段既有窗口同性质,按 AGENTS §11 接受。
- **指标与日志**:
  - `scene_manager_node_detach_deferred_total{zone_id,outcome}`,outcome 取 `deferred / recovered / expired / abandoned / dropped`。deferred 时对 expired / abandoned 预建 0 序列。
  - 日志前缀 `[ReentryBarrier][DeferDetach]`。

**GO-4 残余:LeaveScene 改成比对删除**
- 新 Lua `luaDeletePlayerLocationIfUnchanged`:location 仍是调用方 GET 到的原文时才删,并在同一段 Lua 里减场景 / 节点人数,钳 0。
- 返回值:1 = deleted,0 = already_gone,-1 = superseded(被改写)。`LeaveScene` 不再单独调用 `DecrInstancePlayerCount`。
- 删和减绑在一起的理由:go-redis 读超时后会重发同一条 EVAL,重试耗尽后上游也会再调一次。只有"谁删谁减"才能保证人数恰好减一次。
- (2026-10-31 更新:分片之后删 location 与摘成员不能在一段 Lua 里,人数改成员集合,离场拆成两步,见 [玩家态 Redis 集群化](redis-player-store-cluster.md) §5.10。)
- 错误语义变化:Redis 读或删失败,从回成功改为回 error。唯一调用方 player_locator 出错时保留 claim 重试。location 写坏时不删、回成功(不形成毒任务)。
- **挡得住**:GET 与删除之间有并发 EnterScene 写入新 location;go-redis 重发;上游重试。
- **挡不住**:samePlacement 重连不写 location、值没变,照样会被删;同一场景的新落点在 GET 之前就已写入。
- 根治在 player_locator,另交两条后续:MarkOffline 的同步 LeaveScene 纳入 cleanup-pending 屏障;`session.SceneId==0` 时读到写坏的 location 会形成毒 claim。

**告警盲区**
- **补 0**:`metrics.SetNodesByRole(counts, expectedZones)` 对"有节点的 zone"与本实例配置的 `ZoneId`,四种声明角色(`declaredSceneNodeRoles`)都先写 0 再覆盖实际值。
  - 不做 sticky zone:合服下线的 zone 会永远误报,重启后又回到盲区。
  - zone 0 跳过。
- **两条 critical PoolEmpty**:保留现行 `count … unless on (zone_id) count …`,再追加 `or on (zone_id) (sum by (zone_id) (scene_manager_nodes_by_role) == 0)`,覆盖整 zone 全灭。
  - 旧二进制下右支没有序列,退化为现行行为,两条 critical 不会因此静默失效。
- **新增 warning `SceneManagerNodeDetachWithoutDeathMark`**:`sum by (zone_id) (increase(scene_manager_node_detach_deferred_total{outcome=~"expired|abandoned"}[10m])) > 0`,不设 for。
  - expired:安全,但说明 Redis 在拒 SET。
  - abandoned:死节点留在负载集,可能一直有请求被派到它上面。
  - 健康时恒为 0,不需要基线。
  - 规则总数 18 → **19**。
- **`handoff_pending_no_marker` 比值告警本轮不落**,口径与校准步骤见 §13.9。

**落在哪**:`go/scene_manager/internal/metrics/metrics.go`;`internal/logic/` 下的 `reentry_barrier.go`、`load_reporter.go`、`world_init.go`、`orphan_cleanup.go`、`leavescenelogic.go`;新测试 `node_detach_deferred_test.go`、`leavescene_cas_test.go`、`nodes_by_role_metrics_test.go`;`world_init_unreachable_test.go` 只在准备步骤补一行 ZRem;`deploy/k8s/scene-manager-alerts.yaml`。

**验证清单**(全部未执行,交 Gemini;工作目录 `go/scene_manager`,Go 1.26.5,`GOTOOLCHAIN=local`)
1. **静态检查**:`gofmt -l internal/logic internal/metrics` 应无输出 → `go build ./...` → `go vet ./internal/logic/... ./internal/metrics/...`。
2. **新用例与改过的用例**:
   - 命令:`go test ./internal/logic/ -count=1 -v -run "TestRemoveNodeFromRedis_DeathMarkFailureKeepsNodeInLoadSet|TestRetryDeferredNodeDetaches_|TestHandleWatchPut_CancelsDeferredNodeDetachAndHandsOverSnapshot|TestSweepStaleLoadSetMembers_DefersInsteadOfZremOnDeathMarkFailure|TestPlayerLocationOwnerDead_DeathMarkFailureWithoutLocalObservationDoesNotAllowTakeover|TestReassignSceneNode_BlockedWhileDeathMarkDeferred|TestInitWorldScenes_|TestOrphanCleanup_|TestDeletePlayerLocationIfUnchanged_|TestLeaveScene_|TestRefreshLoadScores_ZeroFillsConfiguredZoneAndEmptyRoles"`。
   - 通过标准:全部 PASS,包括改过准备步骤的 `TestInitWorldScenes_NodeGoneFromRegistryIsReassignedToLiveNode`,以及原有的 `TestLeaveScene_DecrementsPlayerCount`。
3. **相邻回归**:`go test ./internal/logic/ -count=1 -run "TestEnterScene_StaleLocation|TestEnterScene_DeadOwner|TestEnterScene_OwnerMissingFromLoadSet|TestPlayerLocationOwnerDead|TestReconcileDeadNode_|TestIntegration_|TestIsNodeAlive|TestDecrPlayerCount_|TestDeletePlayerLocation|TestAutoscale_"`,再跑 `go test ./... -count=1`。有 CGO 时对第 2 步加 `-race`。
4. **先红后绿**:
   - 用 `git worktree add <scratch>/sm-red <本项改动之前的提交>` 建临时树,只放一个只引用旧树已有符号的 `internal/logic/red_p3_test.go`。
   - 其中六条用例的期望失败点:写失败后仍 ZREM;旧 `playerLocationOwnerDead` 返回 true;旧 init 会改派;LeaveScene 删掉了被改写的 location;Redis 失败回成功;zone 7 序列缺失。
   - 回到改动后的代码,对应用例全部通过;最后 `git worktree remove`。
5. **告警规则**:从 `deploy/k8s/scene-manager-alerts.yaml` 抽出 `spec.groups` 跑 `promtool check rules`,应为 **19** 条、无语法错误。本机没有 promtool 就如实记录"未校验"。*(2026-10-20:文件现有 25 条规则,以 `grep -c -- "- alert:"` 为准,期望改为 `SUCCESS: 25 rules found`。这份文件至今没有 promtool 运行证据。)*
6. **可选:death_at 写失败注入**(本地 dev,`AllowUnsafeCrossNodeHandoff=false`)。
   - 操作:`redis-cli CONFIG SET maxmemory <略高于 used_memory>` 并设 `maxmemory-policy noeviction`,杀一个 scene 节点并等租约到期。
   - 期望:出现 `[ReentryBarrier][DeferDetach] Node declared dead but death_at not persisted or load-set removal failed; retaining in load set…`;约 20s 后出现不带标记摘除(expired),或解除限制后出现 `death_at backfill succeeded`(recovered);对应 outcome 计数 +1;期间对该节点名下玩家的接管一直被 18 拒。
   - 结束后恢复原 maxmemory 与 policy。
   - runbook v2.5 的场景 E2 是可执行版。

**残余**
- 本地 allkeys-lfu 下,death_at 写成后仍可能被淘汰,效果等同 GO-6,本方案不覆盖。K8s 是 noeviction、没设 maxmemory,不受影响。
- 领导权切换后、新领导者 sweep 之前,rebalance 的机会迁移不经第 1、2 层。它只搬人数为 0 的空频道。
- 极端残余:推迟期间节点重新注册又再死,而本进程的 PUT 与 DELETE 都漏掉了,会沿用上一次的首次观察时刻。
- abandoned 之后没有自动重扫:fullSync 不是周期任务,死节点会留在负载集,名下玩家一直回 18,直到 watch 中断、领导权变化或重启 SM 领导者。旧代码 ZREM 失败时同样残留,不算回归,新告警覆盖了它。复审建议放弃时调一次 `RequestLoadReporterResync()`,未落。*(2026-10-22 已落码,未编译、未测试:`retryDeferredNodeDetaches` 的 abandoned 分支放弃后调 `RequestLoadReporterResync()`,fullSync 的陈旧清扫会在负载集里重扫到它、以新的首次观察时刻重新推迟;每个卡住的节点最多每个放弃期限触发一次 fullSync。用例在 `node_detach_deferred_test.go` 的 `abandons_after_give_up`。)*
- expired 分支的重新注册检查,挡不住"PUT 已到达 watchCh、还没被处理"的竞态,可能把新化身不带 death_at 摘出负载集。前提是 Redis 拒 SET 已满一个屏障,概率极低。
- 刚失去领导权的副本在 cancel 时,会把快照交给本地收尾队列,而跟随者上的 drain 不经领导者闸门,会删掉新化身的计数。这是既有问题的一个新入口。*(2026-10-30 已落码,未编译、未测试:收尾任务落 Redis,drain 有领导者闸门,cancel 在跟随者上不写任务;见 `scene-creation-architecture.md`「Node-death reconciliation」与 `docs/PROGRESS.md` 2026-10-30 死节点收尾任务落 Redis 条目。)*
- 同一场景跨节点重写(频道迁移后 NodeId 变了)时,EnterScene 只在 SceneId 变了才减旧场景人数,这个场景的人数会多 1。这是 EnterScene 既有的问题,LeaveScene 的注释"改写它的 EnterScene 已减过旧场景人数"对这种情况不准确,待另开一项。
- `ResolveSceneReentryBarrier` 对配置值没有上限。屏障配到 ≥10 分钟时,death_at 的 TTL 会短于屏障,推迟那一段的截止也会越过 10 分钟。既有问题,建议另开一项做配置校验。
- 告警还有这些盲区:
  - 该 zone 自己的 SM 也全挂,或 ZoneId 配错;
  - 某个 SM 卡在 fullSync 的重试循环时,它最后发布的 >0 旧值会压住 PoolEmpty;
  - 新 zone 开服、整 zone 维护时,两条 critical 会在 2 分钟后响,要按 `docs/ops/scene-node-role-split.md` 的步骤加 silence;
  - 抓取间隔 >20s 时,第一次 expired 仍可能漏报。

### 13.5 Hiredis ERR 泄漏 / scene-manager zrpc Timeout / robot 空文件(未编译、未跑测试)

**Hiredis ERR 泄漏**
- **问题**:`Hiredis::command` 在 `redisvAsyncCommand` 返回 ERR 时,不释放刚 new 出来的回调副本。
- **改法**:返回值不是 REDIS_OK 时当场 `delete p`。改动在两份文件里:`cpp/libs/engine/muduo_windows/src/contrib/hiredis/Hiredis.cc` 和 `tools/archived/muduo_linux_overlay/contrib/hiredis/Hiredis.cc`,两份必须逐字节一致,注释已改成对称写法。
- **核对结论**:
  - hiredis 1.2 对非订阅命令的所有 ERR 路径都不登记 privdata,所以 ERR 分支的 delete 不会造成二次释放。这些路径是:`async.c` 的 DISCONNECTING / FREEING、未订阅时的 UNSUBSCRIBE、OOM、格式串非法。
  - 更正 §12.3 原文"断开期间"的说法:出错断连时 hiredis 先 `_EL_CLEANUP`,适配器清空 channel_,`connected()` 已为假,`command()` 在 new 之前就返回,不会漏。
  - 真正会漏的是四种情形:`~Hiredis` → `redisAsyncFree` 回调期间(FREEING)、显式 `disconnect()` 之后、格式串非法、OOM。
- **不变量**:对调用方来说,"ERR 时回调不会被调用"与改动前相同。I0 机制 2(DEL 与 MGET 走同一条不重放的连接)不受影响。*2026-09-29 批注:GO-2 落码后(`a812187e8`,未编译),I0 机制 2 已改由一条原子 EVAL `travel_outcome::kLuaJudgeTravelOutcome` 保证,不再依赖两条命令走同一连接,见 §13.7。代码注释要求:以后若拆回两条命令,仍必须走这条不重放的连接。*
- **回归用例**:`cpp/tests/rpc_controller_test/hiredis_command_lifecycle_test.cpp`,共 4 个 `HiredisCommandLifecycle.*`:
  - `FormatErrorReleasesCallbackCopy`
  - `CommandFromNullReplyCallbackDuringFreeReleasesCallbackCopy`
  - `CommandWhileDisconnectingReleasesCallbackCopy`
  - `AcceptedCommandCallbackRunsExactlyOnceWithNullReplyOnFree`(成功路径对照组)

  vcxproj 已加一行。

**scene-manager zrpc Timeout**
- **取值**(2026-11-12 起):本地与 K8s 统一为 `Timeout: 11500`,即 EnterScene 成功路径上逐段串行的预算之和:角色目录强读 1500(`go/scene_manager/internal/svc/role_directory.go` 的 `roleDirectoryLookupTimeout`)+ `HomeZoneLookupTimeoutMs` 1500 + 铸造的 `OwnerEpochMint.WaitAOFTimeoutMs` 2000 + `KafkaWriteTimeoutSeconds` 5×1000 + Redis 往返余量 1500。
  - 原值 8000 只算了归属查询、Kafka 与余量,漏了角色目录强读与 WAITAOF 两段:各段都在自己的上限之内、只是慢一点时,铸造的 WAITAOF 就被截短(铸造截止 = 请求截止 −(Kafka + 300ms)),首登与换节点回 3。11500 让每一段都能用满自己的上限。
  - 推路由失败之后的回滚与落盘确认用剩下的时间:前面各段都用满上限时约 1.2s,通常有数秒;确认不了时回执留在待确认形态,源端按 B5′ 收口(`zone-redis-regression-guard-20261022.md` §4.3.3「时间预算」)。
- **单一真相**:服务 yaml `go/scene_manager/etc/scene_manager_service.yaml` 是唯一真相。`tools/scripts/k8s_deploy.ps1` 用 `Get-AuthoritativeScalar` 从它镜像 `Timeout`、`KafkaWriteTimeoutSeconds`、`HomeZoneLookupTimeoutMs`、`OwnerEpochMint.WaitAOFTimeoutMs`;其中 `HomeZoneLookupTimeoutMs` 原先是生成器写死的 1500。角色目录强读的预算写死在代码里,不进 yaml。
- **守卫只有一处**:`tools/scripts/tests/k8s_deploy_contract.tests.ps1` 的 `Get-SceneManagerTimeoutBudgetViolations`,余量常量 `$SceneManagerEnterSceneMarginMs = 1500` 全仓只此一处;角色目录强读的预算由 `Get-SceneManagerRoleDirectoryLookupMs` 从 Go 源码读。它对 ConfigMap 和服务 yaml 各判一次:
  - 四个配置项必须是正整数;
  - 满足上面的不等式;
  - **不得使用 MethodTimeouts**。生成器只镜像标量,用它放宽 EnterScene 在 K8s 上会静默退回全局值,所以 §12.2 原文"或用 MethodTimeouts 只放宽 EnterScene"作废。
  - 另有一个自检用例,用合成 yaml 覆盖改前的 8000、2000、11499、0、缺 Timeout 键、Kafka=0、缺 WAITAOF 键、WAITAOF 调大没跟、角色目录调大 1ms、角色目录读成 0、带 MethodTimeouts 等应报违例的情形,以及 11500 应通过。
- **本值的覆盖范围**:只覆盖不触发同步建场景的正常路径。放宽之后,挂在请求 ctx 上的同步调用(CreateScene、选 gate、懒改派)在下游挂住时能跑到 11.5s,在途协程和连接数相应增加。kafka-go 的元数据查询、go-redis 的重试、同步建场景都不在预算内,超出时仍由 C++ 的应答看门狗兜底。
- **与上游的关系**:C++ 侧的 deadline 为 13500(§13.0 约定 1),login 的 `SceneManagerRpc.Timeout` 为 13500,都是本值 + 2000。C++ 疏散 / 排空改派的 settle 窗口从 deadline 派生(18.5s),下限 `relocate_confirm::kSmSettleWindow` 取 19s(§13.8 CPP-3)。

**robot/connected()**
- 这是一个被跟踪的 0 字节文件,没有任何引用,来自 `620cbc860` "clear code"。删除已随 `736686360` 提交。

**落在哪**:两份 `Hiredis.cc`、新 TU 与 `rpc_controller_test.vcxproj` 的一行、服务 yaml(Timeout 与注释)、`k8s_deploy.ps1` 的三项镜像、契约测试(相等用例、预算用例、自检用例)、删除 `robot/connected()`。分布在提交 `736686360`、`9c3727f90`、`68ae6333d` 中。

**验证清单**(全部未执行,交 Gemini。MSBuild 串行 `/m:1 /nr:false`,与其它会话的构建错开)
0. **前置核对**:
   - `cmp` 两份 `Hiredis.cc` 应无输出;`delete p;` 在每份里各 1 处;服务 yaml 里 `^Timeout:` 只有 1 处。
   - `git diff 487e62618 -- tools/scripts/k8s_deploy.ps1 | Select-String '^-.*Pass:'` 应无输出,即 Redis 段的 `Pass: "${redisPassword}"` 没被冲掉。
   - **红态基点必须是 `487e62618`(= `736686360^`),不能用 HEAD。** 两次自动保存已把修复卷进了 HEAD,在 HEAD 上跑是假绿。
1. **C++ 先红后绿**:
   - 记下 `lib/muduo.lib` 的时间戳:2026-09-29 仍是 2026-09-25 09:45,也就是修复前构建的。
   - **不重建 muduo**,只构建 `cpp/tests/rpc_controller_test/rpc_controller_test.vcxproj`(它没有 ProjectReference,直接链接旧 lib)。跑 `pwsh tools/scripts/run_cpp_tests.ps1 -Filter rpc_controller`,再跑 `build/cpp/tests/rpc_controller_test.exe --gtest_filter=HiredisCommandLifecycle.*`。期望前三个 FAIL(use_count 为 2 / 未 expired),对照组 PASS。
   - muduo.lib 若已晚于 2026-09-28 03:41,如实记录"红态不可得"。
   - 然后构建 `cpp/libs/engine/muduo_windows/muduo.vcxproj`,重建测试工程,4 个全部 PASS;再跑全量 exe,`RpcClientLoopback.*` 等既有用例的结果不变。
   - 之后依次构建 scene → gate → battle 节点,都要 0 error。
2. **PowerShell 契约测试**:
   - 在共享工作树上跑 `pwsh -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`:预算用例、自检用例、相等用例都 PASS,旧的"+1000ms 余量"用例名不再出现。
   - 红态在临时工作树里取:`git worktree add --detach $env:TEMP\xm-k8s-red 487e62618`,先跑该提交自带的测试文件记下改前基线,再用新测试文件覆盖后重跑。
   - 期望:相等用例 FAIL,报"查不到 'data.scene_manager_service.yaml.Timeout'";预算用例 FAIL,报 `K8s ConfigMap go-svc-scene-manager-config:Timeout='' 必须是正整数;KafkaWriteTimeoutSeconds='' 必须是正整数`;自检用例 PASS。
   - 最后 `git worktree remove --force` 这个临时树。
3. **目检 DryRun**(不 apply):`pwsh tools/scripts/k8s_deploy.ps1 -Command zone-up -ZoneName t -ZoneId 101 -DryRun -GoSvcRegistry registry.invalid/test -JavaSvcRegistry registry.invalid/test`。在 go-svc-scene-manager-config 段里,`Timeout: 8000`、`KafkaWriteTimeoutSeconds: 5`、`HomeZoneLookupTimeoutMs: 1500` 各出现一次,`Pass:` 行仍在。
4. **robot**:`git show --name-status --format= 736686360 -- 'robot/connected()'` 应为 `D`;`git ls-files robot | Select-String -SimpleMatch '('` 应无输出。
5. **Linux**(可选):`bash tools/archived/setup_dependencies.sh` 应打印 overlay stamp changed。没有环境就记录"Linux 未验证"。

**残余**
- 修法的前提是对照 hiredis 1.2 核过的 ERR 路径。将来升级 hiredis 必须重新核对 `__redisAsyncCommand`。
- 多频道 (P)SUBSCRIBE 中途 OOM 时可能部分登记 privdata。本封装本来就不支持订阅。
- login 的 `SceneManagerRpc` 客户端 Timeout 是 5000(`go/login/etc/login.yaml`),小于服务端的 8000。这是既有的不对称,归 login 的归属会话决定。
- 没有做"Timeout 远小于 C++ 看门狗"的机械上界检查:PS 要去读正在改写的 C++ 常量,违反单一真相,本轮只在 yaml 注释里写了跨配置契约。
- 新 C++ 用例依赖本机回环 TCP,安全软件拦截或端口竞争可能造成假红。失败时先看 SetUp 有没有连上。

### 13.6 客户端 CL-6 / CL-8(客户端未编译、Unity 未跑)

**落点**
- 客户端分支 `crosszone/client-cl6-cl8`,提交 `54034fe`,基于客户端 `origin/main` 的 `8b21583`。落在工作树 `E:/work/mmorpg-client-wt-crosszone`〔2026-12-08 更正:是客户端仓 `luhailong-cpp/mmorpg-client` 当时的本机工作树(AGENTS §9 按 GitHub 地址定位,不写死盘符)〕,没有改动主工作树。
- 2026-09-29 磁盘上,该分支之上还有组队线的 `835aa1d`,以及合并提交 `96d36da`(合入了客户端 origin/main 的建角 / 角色名改动)。工作树的远端跟踪引用 `origin/main` 也已指向 `96d36da`。推送状态以客户端远端为准。

**CL-6:补齐传送链上返回码的文案**
- `tools/gen_proto.ps1` 收进了 `generated/code/proto/tip/cross_server_error_tip.proto`。
- 生成物 `Assets/Scripts/Proto/Generated/CrossServerErrorTip.cs`(以及 `.meta`,guid `56e553e72e8d43fdaf6c210df085018b`)只用单个 protoc 生成,**没有跑 gen_proto 全量**:全量会漂动其它会话负责的协议。
- `DescribeTravelTip` 补了 `cross_server_error.KSceneTransferInProgress` 与 `common_error.KFeatureUnavailable` 两条文案。两者都只以同步响应体出现,不进 `IsTravelFailureTip`,也不进 `DescribeKickReason`,否则在途期间一条同码推送会把一次还没结束的传送判死。
- 传送链会回到客户端的码,全部都有文案:
  - 同步拒绝:3024–3027,3007,3014,13000,1006;
  - 异步 msg 23:跨区没成是 3027,同区换图没成和第二条腿进场没成是 3023;
  - 踢线 34:reason 3027(§12.5.6 与冻结上限的跨区出口),3023(CPP-2 的放弃、冻结上限的同区出口)。
- 13000 实际能到达的场景:TravelToZone 的 RPC 在 15s 超时后客户端已经收场,服务端的交接(跨区传送或同 zone 跨节点换图的冻结)仍在进行,这时玩家再点一次。1006 在这条 RPC 上只来自"实体退出中"的闸。

**CL-8:预算推导与管线提前收口**
- **预算**:
  - `GameClient.RedirectFlowWorstCaseSec` = 探测 5 + 验票 10 + 新连接上的 Login 15 + EnterGame 15 + 等入场 60 = 105s。新常量为 `TokenVerifyTimeoutSec`、`RpcTimeoutSec`、`SceneEntryTimeoutSec`。
  - `CityTravelRequest.CrossZoneTimeoutSeconds` = `AcceptedHandoffBudgetSeconds`(75)+ 105 + `CrossZoneSlackSeconds`(15)= 195s,旧值是 120。
  - 75 这一段依赖服务端冻结硬上限:70 + 1s 扫描 = 71 < 75(§13.2)。服务端的 `kClientAcceptedHandoffBudget` 用 `static_assert` 镜像 75,两边要同步改。
  - 195 只是换连接阶段的兜底。常见失败(失败 tip、踢线、断线、底层 75s 到期)都会更早收场。
- **等待点收口**:
  - 验票等待和等入场两处,共用纯函数 `ClassifyPipelineWait(succeeded, rejectedByServer, connectionAlive, now, deadline)`,优先级是成功 > 服务端明确拒绝 > 连接已失 > 到期。
  - 拒绝优先于断线,是因为 gate 拒票后紧跟着 shutdown,拒绝应答和断线哨兵常在同一次 Poll 里派发,原因必须保住。
  - 连接是否存活,只看主线程的 `IsStillCurrentGate(gate)`,即 `ReferenceEquals(_gate, gate)`,**不读 `GateTcpClient.Connected`**:读线程在 EOF 时先翻转运行标志,排在前面的帧还没派发。
  - 新字段 `_tokenRejectedByGate` 只在 AdoptGate 时复位。`DisconnectInternal` 不再清 `_enterFailedTipId`。
- **改前改后对照**:
  - 重定向第二条腿验票被拒:改前等约 10s,文案是"token verify timeout";改后同一帧收口,状态栏为"切换服务器失败,请重新登录"。
  - 等入场时断线或被踢:改前等 60s;改后 ≤1s 内收口。
  - 3023 与断线落在同一次 Poll:改后文案带"进入场景失败"。

**落在哪**(客户端仓):`tools/gen_proto.ps1`、`CrossServerErrorTip.cs`(+`.meta`)、`Assets/Scripts/Game/GameClient.cs`、`Assets/Scripts/Game/WorldTravel/CityTravelRequest.cs`、`ZoneTravelClient.cs`(只改注释)、`Assets/Scripts/App/DevAutoPilot.cs`(只改注释)、`Assets/Tests/EditMode/Tianyong/CityTravelRequestTests.cs`(新增 6 个、改 2 个,共 26 个)、`Assets/Tests/EditMode/Net/GateTcpClientLifecycleTests.cs`(新增 1 个,共 9 个)。

**验证清单**(全部未执行,交 Gemini)
1. **生成物一致性**,在服务端仓库根执行:
   - `& third_party\grpc\install_vs2026\bin\protoc.exe --proto_path=. --csharp_out=$env:TEMP\cl68-gen generated/code/proto/tip/cross_server_error_tip.proto`
   - 再用 `git diff --no-index --ignore-cr-at-eol --stat` 与客户端的 `CrossServerErrorTip.cs` 比对,应无差异。
2. **离线编译**:用主工作树的 csproj 做临时副本,跑 `tools/client_compile_check.ps1 -ProjectPath <客户端工作树> -Csproj <副本>`,期望 exit=0、errors=0。
3. **Unity EditMode**(权威):
   - 先把主工作树的 `Library` robocopy 过来,再以 `-batchmode -nographics -runTests -testPlatform EditMode -testFilter "MmorpgClient.Tests.EditMode.Tianyong.CityTravelRequestTests;MmorpgClient.Tests.EditMode.Net.GateTcpClientLifecycleTests"` 运行,不要带 `-quit`。
   - 期望 26 + 9 个全绿,unity.log 里没有 "error CS"。*(2026-10-20:用例数现为 27 + 10。`795f72e4` 给 `CityTravelRequestTests` 加了 ServerBusy 用例,`c4764ade` 给 `GateTcpClientLifecycleTests` 加了 1 例。客户端主工作树有大量别的会话的在途改动,要在客户端 `origin/main` 的干净检出上跑。)*
4. **联调**(可选,本地双 zone):
   - 让 gate(B) 拒票(改它的 `GateTokenSecret`):期望同一秒内先后出现 `[gate] token rejected: …` 与 `… failed after swap: gate rejected the login ticket`（2026-12-13 起日志只写英文原因，玩家看到的仍是「登录凭证校验未通过,请重新登录」）。
   - 第二条腿等入场时结束 gate(B):≤1s 内出现 `[flow] failed: connection lost while waiting for scene entry`。
   - 回归:§12.5.5 用例 a 与 §12.5.6 的踢线文案不变。

**残余**
- 首登验票被拒时,显示哪句文案取决于到达时序("与服务器的连接已断开"或"登录凭证校验未通过"),两句都属实。
- 半开 TCP 只能等各段期限。
- 探测通过之后目标 gate 才变成黑洞时,OpenGate 的同步建连会阻塞约 21s。
- 选角等待没有上界。
- 第二条腿上又来一条 124 会被忽略。按 §12.7 这种情况不可达。
- `Call`(Login / EnterGame)仍在 Tick 之后读 `gate.Connected`,可能丢掉 EOF 之前已排队的帧。不会把失败判成成功,待另改。*(2026-10-20 只读核对:客户端 `3e90448a` 把 `Call` 改成了 `CallMethod` + `OutstandingCalls` 的协程外形,只在发送那一刻读 `Connected`,等待期间靠回包或断线哨兵收场。这条按代码看已消解,但没有 Unity 运行证据。)*
- `IsStillCurrentGate` 注释里列出的 `_gate` 变化途径,漏了"发送失败触发的断线"这一条。
- 规格残余里写的"第二条腿上带原因的踢线不可达"已不成立:CPP-2(§13.3)放弃时会在新连接上先推 3023、再发 34。客户端的实际表现是 3023 先被锁存,踢线处理器发出带原因的断线,最终状态栏为"切换服务器失败,请重新登录(进入场景失败,请稍后再试。)"。行为正确。
- `CityTravelRequest.cs` 里"冻结上限另案落码 / 上限落地之前没有上界"的措辞已过时(服务端已落码),`CityTravelUiRoot.cs` 里"最坏一分钟左右"也已过时,待客户端下次统一更新。
- *(2026-10-22 补登,客户端改动需授权)* 传送窗口里 gate 回带请求 id 的错误信封(主要是 1003 `kServiceUnavailable`,另有限流 1008)不经 `DescribeTravelTip`,界面显示"暂时无法前往,请稍后重试。(传送失败(server tip=1003))"这样的裸编号。1003 在 scene 调用超时时语义是"结果未知":服务端可能随后仍发 124 把人搬走,玩家看到的是先报失败、后成功。服务端来源是 `c35e1133d` 的 R1 回包(gate `client_session_handler.cpp`、`scene_client_call_reply.h` 的 `ForwardSceneClientCallResult`)。修法是客户端 `ZoneTravelClient.cs` 按 `RpcStatus` 的 tip 走 `DescribeTravelTip`,或给 1003 / 1008 单独文案并按 tip 表 fault 列区分"结果未知"。属于体验问题,不是正确性缺陷。

### 13.7 GO-2 根治:owner_epoch 严格单调(已落码,未编译、未测试)

**状态(2026-10-01 按 HEAD `26bdcf385` 核对)**:代码已全部进入 main,**未编译、未测试,待 Gemini 验证**(AGENTS §10.1)。定稿规格不在仓库里,本小节是它的落档版本;下文的函数名、日志原文、计数名、常量值、提交号都在代码或 git 里核对过,行号一律不写(并行会话会让它漂移),查代码请按名字检索。

**2026-10-08 复核(按合并远端之后的 HEAD `be6b4ab1d3`)**:本小节的 GO-2 相关描述不变,仍然**未编译、未测试**。做法是对下面「落点提交」「落在哪」列出的 GO-2 落点文件逐个看 `git diff 26bdcf385..HEAD`(`26bdcf385` 是 10-01 核对时的 HEAD),再按名字在当前代码里重新检索本小节引用的符号、日志原文、计数名、outcome 标签与单测用例名。这段时间里碰到这些落点的改动只有三类,都不改变取证、采纳、回滚与判定表:
- `d970a050f`:普通换图的传输失败提示码由 `kServiceUnavailable` 改为 `kEnterSceneServerBusy`(`player_lifecycle.{h,cpp}`),不在交接路径上。
- 2026-10-08 合并(`4433668d52`、`b0f0760ac0`)带来的 Go 侧改动:`enterscenelogic.go` 把同 zone 路径上的换手门与第 3b 步归属查询挪到了同节点 owner_epoch 补种之前,并新增合服围栏拒绝 `ErrHomeZoneMerging`(21,指标 reason `home_zone_merging`);`home_zone.go`(读出合服标志)、`metrics.go`(reject reason 的 Help 文案)与 `owner_epoch_test.go`(测试桩补合服标志)同批;`gate_redirect.go` 改的是重定向票据下发哪个 gate 地址(`signRedirectToGate` 选客户端可达地址),发生在写等待落点之前,选不出地址时回 `ErrNoAvailableNode`、不改任何状态。合服围栏的拒绝在跨 zone 第一条腿与带 GateId 的同 zone 落点上,都发生在任何 location / owner_epoch 写入之前,走不到铸造,也就走不到回滚。下文关于 `handleCrossZoneRedirect`(回滚、还人数、回显三件事分开写,`keepMintedEpoch` 传 false)、`rollbackEnterSceneAfterRouteFailure`(返回 `(bool, uint64)`)、同 zone 第 7 步(回显填 `resp.OwnerEpochAfterRollback`,`sameNodeZeroMint` 走 keep)的描述,与合并后的代码一致。`owner_epoch.go`、`changesceneutil.go`、`logic_test.go`、`owner_epoch_crosslang_test.go`、`ownerepoch.go`、告警规则、两份 proto 及其生成物自 `26bdcf385` 起没有改动。
- 同一次合并带来的 C++ 侧改动:`SavePlayerToRedis` 的 DBTask topic 加了世代号参数(另有一处战斗重连提示的注释),`scene_node_service.cpp` 与 `scene_handler.cpp` 的 Agones 头文件与类名改名。取证与判定所在的 `player_lifecycle.{h,cpp}` 只有本条与第一条(`d970a050f`)列的改动;`travel_freeze_cap.h`、`player_ownership_comp.h`、`exit_release_mark.h`、`player_exit_intent.h` 没有改动。

以上说的都是已提交的内容。复核时工作树里另有 CPP-3(§13.8)正在落的未提交改动(新文件 `relocate_confirm.h`,以及对 `player_lifecycle.h`、`player_exit_intent.h` 等的修改),它不属于 GO-2,不在这次复核范围内。*2026-10-09 补记:CPP-3 已落定(§13.8)。它在这几个文件里新增的是待确认表的粘合代码,取证、采纳、回滚与判定表相关的函数一行没动(§13.8「不许碰的既有机制」逐条核过)。*

代码、proto、yaml 注释里引用的 `cross-zone-scene-travel.md §12.8` 指的就是本小节(§12.8 只是占位小节)。注释里带规格小节号的写法,对应本小节的位置如下:

| 注释里的写法 | 在本小节的哪里 |
|---|---|
| "§12.8 判定表"(含 B4–B9、B5、B6 等行号) | 「判定表」 |
| "§12.8 3.1"(取证脚本) | 定稿设计第 4 条 |
| "§12.8 第五节"(已知反例) | 判定表之后的「已知反例」 |
| "§12.8 第六节"(令牌互斥) | 定稿设计第 1 条 |
| "§12.8 第十节"(I3 论证) | 定稿设计第 8 条 |
| "§12.8 第十三节残余" | 「设计残余」第一条 |
| "§12.8 风险 4" | 「设计残余」里"新增的损失面"一条 |
| "§12.8 候选判据 d" | 定稿设计第 3 条 |

**落点提交**(除 `11973ad27`、`1d831acb5` 外都是保存类提交,标题说明不了内容,按提交号查;`1d831acb5` 的标题"补齐跨区交接回滚告警并对齐取证说明"与内容相符):
- `c6ba557e4`:proto 源两份(`PlayerLocation.rollback_receipt = 7`、`EnterSceneResponse.owner_epoch_after_rollback = 5`);`go/scene_manager/internal/logic` 的 `owner_epoch.go` / `enterscenelogic.go` / `changesceneutil.go` / `owner_epoch_test.go` / `logic_test.go` 与 `internal/metrics/metrics.go`;`go/shared/ownerepoch/ownerepoch.go`;`deploy/k8s/scene-manager-alerts.yaml` 的注释与 description 文案。
- `a812187e8`:C++ `player_lifecycle.{h,cpp}` 与 `travel_freeze_cap.h` 的大部分。
- `11973ad27`:两个 proto 字段的窄面 regen 产物,共 12 个文件:六份暂存副本(`generated/proto/{_unified,db,login}/proto/scene_manager/` 下各两份 `.proto`)、`go/proto/scene_manager` 的 `storage.pb.go` 与 `scene_manager_service.pb.go`、`cpp/generated/proto/scene_manager` 的 `storage.pb.{h,cc}` 与 `scene_manager_service.pb.{h,cc}`。这个提交里没有 `robot/` 下的文件:`robot/vendor/proto` 没有 `scene_manager` 包,不需要同步。
- `e43074ae4`(每小时自动保存):`player_ownership_comp.h`、`exit_release_mark.h`、`player_exit_intent.h`、`player_lifecycle.{h,cpp}` 的余下部分、`travel_freeze_cap.h`、`scene_node_service.cpp` 与 `scene_handler.cpp`(这两个只改了注释)、`cross_zone_test.cpp` 的新用例、跨语言金样 `go/scene_manager/internal/logic/owner_epoch_crosslang_test.go`。
- `b307403dd` 与 `1d831acb5`:三视角审查后的修正,内容见下面「三视角审查结论」。

**落在哪**(逐文件、逐符号)

Go 与 proto:

| 文件 | 符号 | 内容 |
|---|---|---|
| `proto/scene_manager/storage.proto` | `PlayerLocation.rollback_receipt = 7` | 回滚回执,值是被回滚那次铸造所凭的 handoff 标记原文。只由回滚 Lua 写,唯一消费者是源 scene 的取证。GO-3 的新字段从 8 起(*2026-10-22 更正:8 / 9 已被 `session_id` / `login_generation` 占用,从 10 起;2026-11-26 更正:GO-3 不占字段,10 已被 `gate_instance_id` 占用(scene-enter-chain-residuals.md §14.8),以后从 11 起*) |
| `proto/scene_manager/scene_manager_service.proto` | `EnterSceneResponse.owner_epoch_after_rollback = 5` | 只出现在 `ErrKafkaRoute` 应答里,只进日志 |
| `owner_epoch.go` | `luaRollbackPlayerPlacement` | 回滚 Lua。KEYS = location / owner_epoch / handoff;ARGV 七个:本次写入的 location 字节、回滚后的 location 字节(空串 = DEL)、本次落点的 epoch、`"bump"` 或 `"keep"`、所凭标记原文、转写后的标记、转写标记的 TTL 秒数(`ownerepoch.HandoffTTL`,300s)。返回值见定稿设计第 2 条 |
| 同上 | `rollbackMode`(`rollbackModeKeep` / `rollbackModeBump`)、`routeRollbackPlan`、`planRouteRollback` | 回滚计划,一次算好,首发与 go-redis 重发用同一份字节。取代已删除的 `rollbackEpochFor` |
| 同上 | `rollbackVerdict`、`classifyRollbackReply` | 把 Lua 返回值翻成结论的纯函数 |
| 同上 | `rollbackPlacementAfterPushFailure` | "计划 + 执行",两个调用点共用;计划构造失败记 `plan_error`,不回滚、不退人数、不回显 |
| 同上 | `rollbackPlayerPlacement` | 新签名 `(svcCtx, log, playerID, placed, plan) (restored bool, echo uint64)` |
| 同上 | `rollbackOutcomeRolledBack` 等六个常量 | `scene_manager_enter_scene_rollback_total{outcome}` 的取值:`rolled_back` / `already_rolled_back` / `superseded` / `redis_error`,加上新增的 `marker_gone` / `plan_error` |
| 同上 | `luaMintEpochAndSetLocation`、`checkHandoffCommitted` | 脚本与判据都没改,只改注释(转写标记按同一条判据 `marker.Epoch == observedEpoch` 放行) |
| `enterscenelogic.go` | 同 zone 第 7 步、`rollbackEnterSceneAfterRouteFailure` | 推路由失败后回滚,回滚确认生效才退人数;函数改为返回 `(bool, uint64)`,回显填进 `resp.OwnerEpochAfterRollback` |
| 同上 | `handleCrossZoneRedirect` | 跨 zone 第一条腿:回滚、还人数、回显三件事拆开写,回显不再被旧场景 `SceneId` 的条件短路;`keepMintedEpoch` 恒传 false |
| `changesceneutil.go` | `placedLocation` | 只改注释(`minted` 现在用来选 bump 或 keep) |
| `internal/metrics/metrics.go` | `enterSceneRollbackTotal` | 只改注释与 Help(outcome 集合、`rolled_back` 的含义) |
| `go/shared/ownerepoch/ownerepoch.go` | 包注释 | 只改注释 |
| `deploy/k8s/scene-manager-alerts.yaml` | `SceneManagerEnterSceneRollbackRedisError` | 注释与 description;表达式在审查后改成 `outcome=~"redis_error\|plan_error"`(见「与定稿规格的偏离与残余」第 4 条) |

C++(`cpp/libs/services/scene/player/` 下,另有两个 handler 文件):

| 文件 | 符号 | 内容 |
|---|---|---|
| `system/player_lifecycle.h` | `travel_outcome::kLuaJudgeTravelOutcome` | 带 `#!lua` 的原子取证脚本。KEYS = handoff / owner_epoch / location,ARGV[1] = 本次交接的 `requestedAtMs` |
| 同上 | `travel_outcome::Ownership`(`kUnchanged` / `kRolledBackToSelf` / `kReceiptAnomaly` / `kReturnedToSelf` / `kMovedElsewhere` / `kLocationUnknown` / `kCount`)、`kOwnershipNames`、`OwnershipName`、`OwnershipFacts`、`ClassifyOwnership` | 纯判定:普通枚举 + 平铺名表 + `static_assert`,不用宏(AGENTS §11.2) |
| 同上 | `travel_handoff_stats` 的 `rolledBackAdopted` / `returnedAfterGrant` / `rollbackReceiptAnomaly` | 三个新计数,`[TravelHandoff]` 汇总行末尾追加 `rolled_back_adopted=` / `returned_after_grant=` / `rollback_receipt_anomaly=` |
| `system/player_lifecycle.cpp` | `ResolveTravelOutcome` | 取证改为一次 `EVAL %s 3 %s %s %s %s`,取代原来的 DEL + MGET 两条命令;回调只按值捕获 |
| 同上 | `JudgeTravelOutcomeReply` | 取证应答的处置:形状校验(B2)→ 采集 `OwnershipFacts` → `ClassifyOwnership` → 按 B4–B9 分派 |
| 同上 | `HandleTravelMarkWriteRejected` | SET 收到 ERROR 应答时调用,只处置同一代交接(§13.2 残余里的代际问题由它修掉) |
| 同上 | `HandleTravelEnterSceneReply` | 错误应答的日志带上 `owner_epoch_after_rollback=`,回显不参与判定 |
| 同上 | `DispatchEmergencyRelocate` | 疏散 / 排空的标记改为 `exit_release_mark::kLuaWriteIfOwnerEpoch` 条件写(脚本 09-21 就有,这次新增的是这一处调用)。*2026-12-07:别名已删,现直接发 `handoff_sql_barrier::kReleaseMarkLua`(另 CAS 实体缓存的原 H)* |
| 同上 | `SavePlayerToRedisImpl` | 强制写(`allowSkipWhenPersisted = false`)的调用方从两处变三处:退出链 M4、`StartTravelHandoff` 快路径补写、B5 采纳 |
| 同上 | `ConcludeHandoffAfterMarkSent` | 新增 B6 这个调用点;B6 与冻结上限两支打 ERROR,其余打 WARN |
| `system/travel_freeze_cap.h` | `MarkSentSite::kReceiptAnomaly`,名表项 `"travel_receipt_anomaly"` | B6 的 site |
| `comp/player_ownership_comp.h`、`system/exit_release_mark.h`、`system/player_exit_intent.h`、`cpp/nodes/scene/handler/rpc/scene_handler.cpp`、`cpp/nodes/scene/handler/grpc/scene_node_service.cpp` | — | 只改注释:键契约的写入方 / 删除方清单、"节点不得自己读 Redis 取 epoch"的唯一例外及三条前提、`IsDeposedOnReentry` 的推导、"采纳后迟到的 ReleasePlayer"残余 |

单测(**均未运行**):

| 文件 | 用例 |
|---|---|
| `go/scene_manager/internal/logic/owner_epoch_test.go` | 新增:`TestClassifyRollbackReply`、`TestEnterScene_RouteFailureKeepsPlacementWhenMarkerAlreadyConsumed`、`TestEnterScene_CrossZoneRedirectFailureAfterMarkerWithdrawnKeepsAwaitingPlacement`、`TestEnterScene_SecondLegRouteFailureBumpsEpochAndStaysAwaiting`、`TestEnterScene_NoEpochValueMintedTwiceAcrossRollback`、`TestEnterScene_ForwardedMarkerReopensHandoffGateAfterRollback`、`TestMintEpochLuaReplayAfterBumpedRollbackIsConflict`。改名:`TestRollbackEpochFor` → `TestPlanRouteRollback`;`TestEnterScene_RouteFailureAfterHandoffRestoresEpochForOldOwner` → `TestEnterScene_RouteFailureAfterHandoffBumpsEpochAndLeavesReceipt`;`TestEnterScene_CrossZoneRedirectKafkaFailureRestoresLocationAndEpoch` → `TestEnterScene_CrossZoneRedirectKafkaFailureBumpsEpochAndLeavesReceipt`。跟着新签名改的既有用例:`TestRollbackPlayerPlacementReportsAlreadyRolledBackOnReExecution`、`TestRollbackPlayerPlacementSkipsWhenEpochAdvancedConcurrently`、`TestRollbackUnmintedPlacementLeavesEpochUntouched` 等 |
| `go/scene_manager/internal/logic/logic_test.go` | `TestEnterScene_KafkaRouteFailureRollsBackFirstLanding` 补断言:首次落点铸出 1,回滚后 epoch 为 2,回显为 2 |
| `go/scene_manager/internal/logic/owner_epoch_crosslang_test.go`(新文件) | `TestSourceJudgeScriptAndInheritClearCopiesMatchCpp`:从 C++ 头文件里取出 `kLuaInheritClear` 与 `kLuaJudgeTravelOutcome` 的字面量,与本文件里的 Go 副本逐字节比对(取证脚本的副本去掉首行 `#!lua`,miniredis 不认 shebang);找不到 C++ 源码时 Skip。`TestRollbackAndInheritClearAreMutuallyExclusive`:回滚 Lua 与目标节点 A2′ 两种先后都不出现双持有。`TestSourceJudgeScriptDeletesOnlyItsOwnLineageAndSeesReceipt`:取证脚本只删本族标记,并读得到回执。*2026-12-07:C++ 侧已无 `kLuaInheritClear`,比对的是 `handoff_sql_barrier.h` 的全部 fence 脚本(Go 副本 `cppLuaConfirmFence` 等);互斥的一方实际是入场登记 `kRegisterFenceLua`(删标记),A2′ 只读确认* |
| `cpp/tests/cross_zone_test/cross_zone_test.cpp` | `TravelOwnership.*` 7 个:`UnchangedEpochWinsRegardlessOfLocation`、`ReceiptOfThisHandoffIsAdopted`、`ReturnedAfterGrantIsNotMistakenForRollback`、`ReceiptWithFailedCrossCheckIsAnomaly`、`MovedElsewhereUnknownAndEvictedKey`、`NameTableCoversEveryVerdict`、`JudgeScriptKeepsShebangAndMget`。另有 `TravelFreezeCapEcs.LateMarkSetErrorOfOlderGenerationLeavesNewHandoffFrozen`(验证 `HandleTravelMarkWriteRejected` 的代际判断) |

除 SET 被拒的代际判断有一个 ECS 级用例外(`TravelFreezeCapEcs.LateMarkSetErrorOfOlderGenerationLeavesNewHandoffFrozen`:建一个冻结中的交接实体,直接调 `HandleTravelMarkWriteRejected`,断言交接组件、冻结态与 `aborted` 计数),C++ 单测只覆盖纯函数(`TravelOwnership.*`)与脚本形状。采纳路径的 ECS 级行为(采纳 → 解冻 → 强制存盘、回执异常 → 收口)和疏散的条件写都要 Redis 应答才走得到,只能靠实跑。

日志原文(grep 用):
- scene_manager,bump 回滚成功(INFO):`[RouteRollback] outcome=rolled_back mode=bump player=<P> epoch=<N+1>-><N+2> receipt="<标记>" forwarded="<转写标记>"`。
- scene_manager,其它结果:`[RouteRollback] outcome=already_rolled_back …`(INFO)、`outcome=marker_gone …` / `outcome=superseded …` / `outcome=redis_error …` / `outcome=plan_error …`(都用 Errorf;go-zero logx 没有 WARN 级)。
- 源 scene,B5(WARN):`[ZoneTravel][RollbackAdopt] player <P> handoff was rolled back to this node (receipt=<E>:<ms>, <原因>, evidence=<e>): owner_epoch <E> -> <E+2>; adopting and unfreezing (metric=rolled_back_adopted)`。
- 源 scene,B6(ERROR):`[ZoneTravel][RollbackAdopt] player <P> rollback receipt matches this handoff (<回执>) but the cross-check failed: cached_epoch=… mark_epoch=… redis_epoch=… location_epoch=… location_on_self=… (…); not adopting (metric=rollback_receipt_anomaly)`,随后是 `[ZoneTravel][MarkSentDestroy] … site=travel_receipt_anomaly …`。
- 源 scene,B7(WARN):`[ZoneTravel] player <P> location points back to this node but owner_epoch moved <E> -> <E'> without this handoff's rollback receipt (…); treating it as granted, not unfreezing (metric=returned_after_grant)`。
- 源 scene,B2(ERROR):`[ZoneTravel] travel outcome judge script failed or returned a malformed reply for player <P> (…); keeping the player frozen, the freeze sweep retries`(*2026-12-22 起;此前结尾是 `and re-arming the watchdog`*)。
- 源 scene,疏散条件写没写(INFO):`[EmergencyRelocate] handoff mark not written for player <P> mark=<E>:<ms>: owner_epoch moved on (…); keeping the existing mark, requesting re-home anyway (scene_manager decides)`。
- 源 scene,SET 被拒(ERROR,同一代):`[ZoneTravel] SET handoff mark failed for player <P> requested_at_ms=<ms> err=<…>`;代际不符时是 WARN,结尾为 `…; ignoring the late reply`。

**问题**(GO-2 之前的行为;§12.3 GO-2 行与 §10.3,核实后确认三条伤害):
1. 路由失败回滚把 owner_epoch 从 N+1 退回 N,而被收回的 N+1 已被目标节点拿去落了 DBTask。db 的 applied_epoch 被毒化,合法持有者之后的每笔 DBTask(N) 都被判 stale。
2. 同一个值会被铸造两次,§12.6.4 M5 的"两节点同持 E+1"就是这样来的。
3. 凭标记的铸造"报错但实际已投递"时,B 已经过了 A2′、建出实体并落过盘,回滚却把归属交回冻结中的 A。A 解冻后用旧内存覆盖了 B 的进度,结果是回档,外加帮会资产复制。

**定稿设计**
1. **Go 侧:单调回滚**
   - 铸造过的落点回滚时,不再 SET 回旧值,而是在同一段 Lua 里再 INCR 一格(N+1 → N+2,称为 bump)。
   - 以下两种情况用 keep 模式,只退 location、epoch 键不动:没铸造过的落点(同物理节点换图、dev 旁路),epoch 保持原值;以及 §12.6.9(c) 的同节点 epoch 0 铸造,epoch 保留铸出的 1(路由的目标就是持有节点本身,再 INCR 会废黜合法持有者)。keep 模式不凭标记、不写新回执(location 按旧记录的原字节退回)、不转写标记、不回显。
   - 回滚的前提是:本次铸造所凭的 handoff 标记必须原样还在。这一条与目标节点的 A2′ 互斥。两段 Lua 在同一个 Redis 上先后执行:
     - A2′ 先执行:回滚返回 3(marker_gone),一个字节都不动。
     - 回滚先执行:B 的 A2′ 返回 -1,拒绝建实体,也就发不出 DBTask(N+1)。
2. **回执与转写**
   - bump 回滚时,在同一段 Lua 里把以下三样原子写回:旧 location、新 epoch、**回滚回执** `PlayerLocation.rollback_receipt = 7`。回执的值是所凭标记的原文。
   - 同时把所凭标记转写成新 epoch,saved_at_ms 后缀按原文字节保留,例如 "E:t" 转写为 "E+2:t"。
   - 重放识别分支(返回 2)什么都不写,尤其不重写转写标记:否则源端删掉它之后,一次迟到的重发会把标记重新写活。
   - 分支顺序是"先比 location 与 epoch,再查所凭标记":首发返回 -after 之后源端可能随即删掉转写标记,重发必须仍走到重放识别返回 2,不能因为标记不在了变成 3。
   - 恢复出的 location(bump 且有旧 location 时)在旧记录的基础上改三处:`OwnerEpoch` 写成回滚后的新值(同节点落点的补种按 location 记录值补键,这里不写新值的话,键被淘汰后补种会把单调性写坏);`RollbackReceipt` 总是覆盖(不凭标记时清掉旧回执);`ZoneId` 为 0 时回填调用方按 `scene:{id}:zone` 解析出的旧 zone(顺带的语义变化:否则源端判"location 指回本节点本 zone"必然失败)。keep 模式按旧 location 的原字节退回。
   - 回滚 Lua 的返回值:-after(≤ -2)= bump 已回滚,after 是 INCR 的结果;1 = keep 已回滚;2 = bump 已回滚过(重放);3 = 凭标记铸造而所凭标记已不是那一份(marker_gone),一个字节都不动;0 = location 或 epoch 已被并发推进。`classifyRollbackReply` 的解读:-after 与计划的 `epochAfter` 对不上、或 bump 计划收到 1,仍按已回滚处理,但记一行 ERROR、不回显(Lua 与 Go 的约定被改岔了);约定之外的返回值与 Eval 出错都记 `redis_error`,不混进 `superseded`。rollback_total 的 outcome 集合新增 `marker_gone` 与 `plan_error`。
   - `planRouteRollback` 返回 error 的情形按构造都不可达(旧 location 的解码值与原文不成对、keep 却凭标记、铸造过的落点 epoch 为 0、bump 凭标记却没有旧 location、所凭标记解析不了、序列化失败),调用方记 `plan_error`,不回滚、不退人数。这是 fail-closed:本次落点留在 Redis,源端取证读到 epoch 已变且 location 不指回自己,走销毁一侧。
3. **应答**
   - `EnterSceneResponse.owner_epoch_after_rollback = 5`,只出现在 `ErrKafkaRoute` 应答里,**只用于日志,绝不是采纳凭证**。
   - 原因:回滚之后,第三方可以凭转写标记铸出更新的值,号码匹配的应答却照样带着 E+2,凭它解冻就会双持有。
4. **C++ 源端的原子取证**
   - `ResolveTravelOutcome` 的取证是一次 `EVAL`(`travel_outcome::kLuaJudgeTravelOutcome`,带 `#!lua` 的原子脚本),取代了 GO-2 之前的"DEL + MGET 两条命令":只删本次交接这一族标记(值形如 "数字:t"、且 t 与本次 `requestedAtMs` 逐字节相同,原标记 "E:t" 与转写出来的 "E+2:t" 都能删到),再在同一脚本里 MGET owner_epoch 与 location。
   - 为什么只删本族:过期源的看门狗若无条件 DEL,会删掉现任持有者的活标记,把它那次路由失败的回滚变成 marker_gone,玩家在任何节点都没有实体。只删本族不削弱保证:epoch 等于 E 的标记只能由 E 的唯一持有者(本节点)写出,别人的标记本来就不可能凭它把本节点的玩家放走。毫秒值恰好相同的碰撞,后果只是删了别人的标记,只伤活性。
   - `#!lua` 的作用(需要 Redis ≥ 7:K8s 清单是 `redis:7.2`;本地 `deploy/docker-compose.yml` 的主 Redis 是 `redis:latest`,没钉版本,拉到的镜像 ≥ 7 即满足):在只读副本、MISCONF、min-replicas 不满足、OOM 下,整段脚本被拒绝并返回 ERROR。这样就不会出现"DEL 失败而读成功、带着活标记解冻",也不会在本族标记恰好不在时从滞后副本读到旧 epoch。代价:OOM 时取证失败,保持冻结,由冻结硬上限收口。脚本不得加 `flags=no-writes`,也不得去掉 shebang。
   - 用 MGET 而不用 GET:遇到类型错误的键时 MGET 返回 nil,不会抛 WRONGTYPE 而让取证永久失败。
   - **I0 机制 2**:GO-2 之前,"拿到有效 MGET 应答 ⇒ DEL 已执行"依赖两条命令走同一条不重放的 hiredis 连接;任何一侧改成可重放的接口,都会无声地打破它。改成单个原子脚本后,这一点由脚本本身保证。这段说明已写进 `player_lifecycle.h` 里 `kLuaJudgeTravelOutcome` 旁的注释和 `ResolveTravelOutcome` 调用处的注释:以后若拆回两条命令,必须走不重放的同一连接(`tlsRedis.GetZoneRedis()`),不能改走 `redis_client.h` 那类带重试队列的接口。
   - infra 转交的"DEL 忽略 `command()` 返回值"一项,随之由原子脚本取代。
   - 应答形状校验:必须是两元素数组,owner_epoch 那一项只能是字符串或 NIL。空应答(连接断开)、ERROR、其它形状都按 B2 处理。
5. **判定表**:见下面单列的「判定表」一节。第一刀用 `travel_freeze_cap::IsHandoffMarkSent(requestedAtMs)`,即 `requestedAtMs != 0`;SET 发出之后默认不存盘销毁,只有 B4、B5 两种正向证据能解冻。
6. **疏散标记改为条件写**:`DispatchEmergencyRelocate` 改用 owner_epoch 条件写(`kLuaWriteIfOwnerEpoch`,与 A1′ 同一段脚本;*2026-12-07 别名删除,现名 `handoff_sql_barrier::kReleaseMarkLua`*),不再用过期的 E 覆盖转写标记。epoch 已变时不写、保留原有标记,打 INFO;写失败打 ERROR;无论写没写成,都照常发改派,由 scene_manager 的换手门裁决。
7. **与骨架的三处偏离**(都保持 fail-closed;这是设计对判定表骨架的偏离,落码对定稿规格的偏离另见「与定稿规格的偏离与残余」):
   - 偏离 1:B4"epoch 未变即解冻"是回执之外的第二种正向证据。回滚不再让 epoch 回到原值,所以同一原子脚本里读到的"未变",同时证明此前从未放行、此后再也放不出去。
   - 偏离 2:B2 读失败时保持冻结,不立即销毁。
   - 偏离 3:B7–B9 不默认踢线,因为同 zone 放行会把同一个会话改绑到目标节点。
8. **I3 论证**:对不在退出中的实体,能摘掉冻结、又保留实体的出口只有 A1、B4、B5 三类(`IsCrossZoneFrozen` 的头文件注释里写着同一条论证,新增任何解冻路径都必须重过一遍):
   - A1:本次交接没写出任何标记。换手门只凭 epoch 等于观察值的标记放行,而 E 代标记只有本节点能写,所以放行不可能发生。"同一代 SET 被 Redis 回 ERROR"也在这一类:SET 没有执行。
   - B4:同一原子脚本删掉本族标记,并读到 epoch 等于缓存值。epoch 只经 INCR 前进(回滚也是 INCR),所以此前从未有凭本次标记的铸造;脚本之后,铸造 Lua 的标记复核挡住一切凭本族标记的铸造。
   - B5:同一原子脚本删掉本族标记,并读到"回执 = 本次标记原文、epoch = E+2 = location.owner_epoch、location 指回本节点本 zone"。最后一次写 location 的就是对本次铸造的回滚(之后若还有铸造,location 会被整条重写、回执消失);E+2 之后能换属主的只剩本节点自己以后写的标记,以及不凭标记的路径(location 为空、等待落点、死节点、zone 下线、dev 旁路),后者都不适用于指向活节点的 location。采纳与解冻在同一回调里完成。
     - *2026-10-30 补注*:墙钟地板([zone Redis 回退防护](zone-redis-regression-guard-20261022.md) §4.3.1)之后,铸造取 max(E+1, 当前毫秒),回滚值不再恰好是 E+2,判据改为「epoch ≥ E+2 且 = location.owner_epoch」(`ClassifyOwnership`、`ResumeTravelAfterRevocation`、`kResumeFenceLua` 同批改)。论证不变:回执只可能来自凭本次标记原文那一次铸造的回滚,之后的任何落点都会重写 location;本节其余处的「E+2」读作「回滚后的值」。
   - 其余摘冻结的路径(`DestroyDeposedPlayer`、`ConcludeHandoffAfterMarkSent`、存盘被 CAS 拒、B7–B11)都会同时销毁实体。"退出优先"只作用于带 `UnregisterPlayer` 的实体,战斗侧把它视同离线。
   - 适用范围:只覆盖交接协议本身。判死接管、LeaveScene 之后的首次铸造、dev 旁路、gate 会话被改绑后的僵尸,这些"节点不知情地失去属主"的情形照旧由存盘 CAS 兜底,与 GO-2 之前同级。
9. **兼容与升级顺序**:
   - 先升级全部 scene,确认 gate 转发 owner_epoch、`owner_epoch_unknown` 恒为 0,再升级 scene_manager。
   - scene-manager 是 `replicas:2` + RollingUpdate,新旧副本混跑时三条伤害都还在。建议这次临时缩到 1 副本或改用 Recreate;在全部副本换新之前,帮会资产通道保持关闭(帮会 08 §8.3 第 3 条的门禁)。
   - 二进制回退顺序相反。
10. **go/db 不改**。字段号:回执 7,应答回显 5;GO-3 的新字段从 8 起(*2026-10-22 更正:8 / 9 已被会话身份字段占用,从 10 起*)。

**判定表**(2026-10-01 逐格对照代码核过,以代码为准;2026-10-08 合并远端之后复核:表里引用的函数、site 名与计数名都还在,判定所在的 C++ 文件自 `26bdcf385` 起只有本小节开头"2026-10-08 复核"里列的无关改动,表不变)

第一刀:`travel_freeze_cap::IsHandoffMarkSent(requestedAtMs)`,即 `requestedAtMs != 0`。`BeginTravelHandoff` 在发 SET 之前先写 `requestedAtMs`;派发失败时在同一调用里 Abort,SET 回 ERROR 时在回调里对同一代交接 Abort。所以在任何定时器或回调里看到非 0,都意味着 SET 已进入缓冲、已执行,或结果未知。*2026-12-22 更正:Abort 现在先撤销资格、Redis 回 1 才摘组件,在那之前非 0 也可能是「SET 确定没执行」;仍按已发出处理(只销毁、不解冻),偏安全的一侧。*不用 `markEpoch` 作判据:它在 `command()` 返回之后才写。

| 行 | 触发 | 证据 | 结论 | 动作 | 踢线 34 |
|---|---|---|---|---|---|
| A1 | SET 未发出,或确定没写:存盘看门狗到期;`StartTravelHandoff` 快路径补写发不出存盘(不可达);`BeginTravelHandoff` 的 set_mark 晚发闸、epoch 为 0、Redis 未连接、命令派发失败;同一代 SET 收到 ERROR 应答(`HandleTravelMarkWriteRejected`);~~冻结上限到期且标记未发出(`ExpireTravelFreeze`)~~ | 不读 Redis | 未放行(I0) | `AbortTravelHandoff`:解冻并回失败 tip。*2026-12-10 更正(落码是 2026-12-05,表没跟上):`AbortTravelHandoff` 先撤销交接资格(`kRevokeFenceLua`),Redis 回 1 才解冻并回 tip;结果未知时保持冻结,由 1s 冻结扫描按同一候选重放;回 0 不再重放。冻结上限到期且标记未发出的一支已不在本行:撤销一直没确认,不能解冻,改为等存盘落定之后 tip + 踢线 34 + 不存盘销毁(§13.2「交接冻结硬上限」的 12-05 更正)* | 否 |
| B1 | SET 已 OK,EnterScene 没发出(`PublishAndEnterTravel`):enter_scene 晚发闸、没有 gate 会话、没有 SceneManager | 不读 | 判不清 | `ConcludeHandoffAfterMarkSent`,site 分别是 `travel_dispatch_window` / `travel_no_gate_session` / `travel_no_scene_manager`:不存盘销毁 | 会话活着且实体不在退出中才踢(先 tip 再 34) |
| B2 | 任一裁决入口进了 `ResolveTravelOutcome`(应答、应答看门狗、EnterScene 3.2 的路由、SET 空应答) | Redis 未连接;命令发不出;取证脚本回 ERROR(只读副本、MISCONF、OOM、ACL 拒 EVAL);空应答;应答形状不对 | 判不清 | 保持冻结,`verify_deferred` +1,记下还欠一次核实,由 1s 冻结扫描按同一候选重做(证据取组件上记下的);终局交给 B3。*2026-12-22 之前是 `verify_rearmed` +1、重挂 30s 应答看门狗,见「2026-12-22 核实没有结果改由冻结扫描重做」* | 否(本次) |
| B3 | 冻结满 70s(`kFreezeCap`)且标记已发出 | 不读 | 判不清,已到终局 | `ConcludeHandoffAfterMarkSent`,site = `travel_freeze_cap` | 同 B1 |
| B4 | 取证成功,`kUnchanged` | owner_epoch 等于缓存值(最先判,不看 location 与回执) | 未放行,此后也放不出去 | `markEpoch` 清 0(本族标记已被脚本删掉,不再登记撤回)→ `AbortTravelHandoff`;证据是 `kSucceeded` 时静默解冻,其余回失败 tip | 否 |
| B5 | 取证成功,`kRolledBackToSelf` | location 能解析;回执非空且等于 `HandoffRedisValue(markEpoch, requestedAtMs)`(正式回执);`markEpoch` 非 0 且等于缓存值;owner_epoch ≥ `markEpoch` + 2(墙钟地板之后铸造不再恰好 +1)且等于 location 里记的 owner_epoch;location 指回本节点本 zone | 被回滚到本节点,回滚已确认落盘(正式回执只在 scene_manager 确认回滚落盘之后才写,`zone-redis-regression-guard-20261022.md` §4.3.4) | WARN `[ZoneTravel][RollbackAdopt]` → `PlayerOwnerEpochComp.epoch` 取 max(原值, 读到的值) → `markEpoch` 清 0 → `rolled_back_adopted` +1 → `AbortTravelHandoff` 解冻(证据是 `kSucceeded` 时静默,其余回失败 tip)→ `SavePlayerImpl(entity, false)` 强制存盘一次。拿不到 `PlayerOwnerEpochComp`(按构造不可能)时改按 B6 收口 | 否 |
| B5′ | 取证成功,`kRollbackUnconfirmed`(2026-11-10) | location 能解析;回执等于 `PendingRollbackReceiptValue(markEpoch, requestedAtMs)`(待确认回执,`pending:` + 标记原文)。不看其余交叉校验 | 被回滚到本节点(推路由失败或铸造没确认落盘),但回滚本身还没确认落盘(两段回执,`zone-redis-regression-guard-20261022.md` §4.3.4) | **不采纳**。WARN 日志 → `ConcludeHandoffAfterMarkSent`,site = `travel_rollback_unconfirmed`;真正收口才计 `rollback_unconfirmed` +1。踢线理由同 B6。玩家重登落回本节点时,scene_manager 先确认那次回滚落盘、把回执改成正式回执,再下发 epoch | 同 B1 |
| B6 | 取证成功,`kReceiptAnomaly` | 回执是本次标记原文,B5 的其余条件任一不成立(键被淘汰后补种、新旧 scene_manager 混跑、数据写坏) | 判不清 | ERROR 日志 → `ConcludeHandoffAfterMarkSent`,site = `travel_receipt_anomaly`;它返回 true(真正收口)才计 `rollback_receipt_anomaly` +1,因未落地存盘而推迟销毁时不计 | 同 B1 |
| B7 | 取证成功,`kReturnedToSelf` | owner_epoch 变了;location 能解析且指回本节点本 zone;回执为空或不是本次原文 | 已放行后又回到本节点、回滚链(回执是转写形态),或 owner_epoch 键被淘汰读成 0。不是"本次交接被回滚到我" | WARN,`returned_after_grant` +1,然后走"已放行"分支不存盘销毁 | 否(location 指向具体节点,不满足踢线判据) |
| B8 | 取证成功,`kMovedElsewhere` | owner_epoch 变了;location 能解析,在别的节点、别的 zone,或是等待落点 | 已放行到别处 | "已放行"分支:证据是 `kSucceeded` 时计 `granted`,按 `scene_handoff_granted` 正常销毁;其余计 `granted_without_reply` 与 `granted`,按 `travel_granted_without_reply` 销毁 | 仅当跨 zone、证据是 `kFailed` 或 `kNoReply`、实体不在退出中、location 是本次交接的等待落点,四条都满足(§12.5.6 的判据) |
| B9 | 取证成功,`kLocationUnknown` | owner_epoch 变了;location 缺失、解析失败或类型不对 | 已放行(location 已删或写坏) | 同 B8 的"已放行"分支 | 否(location 解析不了,不满足判据) |
| B10 | 跨 zone 的成功应答带 Redirect(`HandleTravelEnterSceneReply`) | 不读 | 第一条腿已放行(回滚只发生在回 `ErrKafkaRoute` 的失败路径上) | 计 `granted`,按 `travel_redirect` 正常销毁 | 否 |
| B11 | 进场路由带来的 epoch 大于缓存值,撞上交接中的实体(`DiscardStaleHandoffEntity`) | 不读 | 已放行后又被派回来;或已回滚到本节点、本节点还没取证,同落点重连的路由带着 E+2 先到 | 计 `granted_without_reply` 与 `granted`,按 `handoff_superseded_by_reentry` 销毁,随后从 Redis 重载,零损失 | 否 |
| B12 | 同 zone 交接、没指定场景实例,进场路由带来的 epoch 非 0 且与路由到达前的缓存值相同(EnterScene 3.2 步) | 以 `kSucceeded` 进 `ResolveTravelOutcome` | 按所落的行(B2、B4–B9) | 按所落的行 | 按所落的行 |
| X | 交接途中退出("退出优先",`FinishExitAfterPersist` 与 `HandlePlayerAsyncSaved` 的同名分支) | 不读 | 实体退出 | `exit_wins` +1,摘交接与冻结组件;有原 H 就 `WithdrawHandoffMark`:撤销本次交接的资格(写 R),标记的毫秒戳是本次的就一并删掉(2026-10-23 起;此前是标记写过才按原文 "E:t" 条件删除);A1′ 不写 | 由退出流程处理 |

表后说明:
- **SET 发出之后,保留实体又解冻的出口只有 B4 与 B5**;A1 里"同一代 SET 被 Redis 回 ERROR"那一支,SET 没有执行,属于"未发出"。B7 不会被判成回滚:它和 B5 的数值可以完全相同,只差回执。
- **已知反例**:缓存 E=5、标记 "5:t"。先放行给 B(epoch 6),A 的应答丢失;随后 B 以 "6:u" 交接回 A(epoch 7,location 写回 A 的新字节,没有回执)。A 取证时读到(7,指回本节点,无回执),落 B7 销毁,不解冻,也不会删 B 的标记(后缀不同)。若进场路由先到,落 B11 销毁重载。两种先后都不回档,也不出现两个实体。用例 `TravelOwnership.ReturnedAfterGrantIsNotMistakenForRollback` 锁住这一条。
- **回滚链**(第三方凭转写标记 "7:t" 铸造后又被回滚):回执是 "7:t",不等于 "5:t",落 B7 销毁。只损失活性。
- **X 行的撤回会把转写标记一并删掉**(2026-10-23 起):回滚把 "E:t" 转写成 "E+2:t",但不动资格原件。退出优先的撤回先核资格仍是本次交接的 H / F / R,再按毫秒戳删标记,所以 "E+2:t" 也会被删(与取证脚本只删本族同一口径),脚本回 1 销账。这是安全方向:标记只会让换手门放行,删掉它最多让跨节点重登多等(回 18,直到断线租约到期清掉 location,或落回本节点),不回档。10-23 之前撤回按标记原文比对,删不到转写标记,留给下一次载入清掉。代码注释写明**禁止**为了"删干净"改成无条件 DEL。
- **回执没有独立 TTL**,生命期是"直到下一次写 location"。转写标记 EX 300s(`ownerepoch.HandoffTTL`),远长于源端判定的最大迟到(应答看门狗 30s,或存盘 30s + 冻结上限 70s)。
- 回执与回滚在同一段 Lua 里写,不存在"回滚了但回执没写"的中间态。陈旧回执不会被误认:它必须等于(`markEpoch`, `requestedAtMs`)拼出的原文,而每次交接的 `requestedAtMs` 都是新值。

**与定稿规格的偏离与残余**(落码时登记,2026-10-01)
1. **`ResolveTravelOutcome` 在 `requestedAtMs == 0` 时不解冻。** 判定表 A1 写的是"解冻",代码在这种情形下只打一行 ERROR(`[ZoneTravel] ResolveTravelOutcome called for player <P> (…) before the handoff mark was sent (requested_at_ms=0); leaving the handoff to the save watchdog / freeze cap`)就返回,不调 `AbortTravelHandoff`。按构造不可达:所有调用方都在 SET 发出之后才进来。真走到时,由存盘看门狗或 70s 冻结上限的"标记未发出"分支解冻。方向是安全的:只会晚解冻,不会错销毁,也不会错解冻。*2026-12-10 更正(跟 2026-12-05 的落码):真走到时由存盘看门狗经 `AbortTravelHandoff` 先撤销交接资格,Redis 回 1 才解冻;撤销一直确认不了的,70s 冻结上限的"标记未发出"分支不解冻,等存盘落定之后不存盘销毁并踢线 34。方向仍是安全的:冻结期间改不了数据,存盘落定之后盘上就是冻结那一刻的状态,不存盘销毁不丢进度,也不会错解冻。*
2. **`HandleTravelMarkWriteRejected` 是 public。** 规格没有这个函数;为了让单测能直接验证代际判断,它放在 public 区,头文件写明"业务代码不要调",只由 `BeginTravelHandoff` 的 SET 回调调用。
3. **B6 收口后,Redis 里没有可当 A1′ 用的标记。** `ConcludeHandoffAfterMarkSent` 的其它四个 site 都不撤回标记,销毁之后那份标记起断线释放标记的作用,重登挑到别的节点能凭它过换手门。B6(site = `travel_receipt_anomaly`)不同:取证脚本已在同一原子步骤里删掉本族标记(原标记 "E:t" 与转写出来的 "E+2:t")。被踢线的玩家重登时若被挑到别的节点,会一直回 `ErrHandoffPending`(18),直到 location 被 LeaveScene 清掉,或挑回本节点。只伤活性,不伤数据;B6 按设计应恒为 0。
4. **`plan_error` 并入 `redis_error` 的告警规则。** 规格原说"本批不加规则"。审查后把 `SceneManagerEnterSceneRollbackRedisError` 的表达式改成 `outcome=~"redis_error|plan_error"`:`plan_error` 的终态与 `redis_error` 相同(没有回滚,本次落点留在 Redis),原先没有任何规则覆盖它。`marker_gone` 仍不配规则(没有基线),含义与分辨方法写在告警注释与 runbook 里:查目标节点有没有 inherit / `HandlePlayerAsyncLoaded` 日志,以及源 scene 的裁决日志。
5. **注释里的节号是 §12.8,正文在 §13.7。** 代码、proto、yaml 里手写的引用共 36 行(清单见 §13.0)。处理办法是加占位小节 §12.8 指到这里,不改代码注释。
6. **没跑 gofmt,miniredis 的三个行为没实跑确认。**
   - `owner_epoch.go` 的文件头与几个 Lua 常量的 doc comment 用了大量列表和缩进代码块。Go 1.19 起 gofmt 会重排 doc comment,交给 Gemini 时先跑 `gofmt -l`。
   - Go 用例依赖 miniredis 的三个行为,要靠实跑确认:Lua 表里的 false 在应答里转成 nil(取证脚本 MGET 缺键的那一项);`SET … EX` 的秒数以字符串参数 `"300"` 传入;负数整数应答(回滚 Lua 的 `-after`)。任何一个与真 Redis 不一致,对应用例会失败,但那是测试替身的问题,不是线上行为的问题,要分开判断。

**三视角审查结论**(编译面静读 / 判定表与不变量 / 与规格一致;都是静态阅读,不是运行证据)

结论:**没有必须改项**。审查确认的要点:
- SET 发出之后,保留实体又解冻的出口只有三条:`JudgeTravelOutcomeReply` 的 `kUnchanged`(B4)与 `kRolledBackToSelf`(B5)两条正向证据,以及同一代 SET 被 Redis 回 ERROR(`HandleTravelMarkWriteRejected`;SET 没有执行,按 I0 属于"未发出")。
- "放行后又回到本节点"(B7)不会被判成回滚。
- 取证是一段原子 `#!lua` 脚本(`travel_outcome::kLuaJudgeTravelOutcome`:按 saved_at_ms 删本族标记,再 MGET owner_epoch 与 location),取代了原来的"同一连接上先 DEL 再 MGET"。
- Go 的回滚 Lua(`luaRollbackPlayerPlacement`)与目标节点的 A2′(`kLuaInheritClear`)互斥。*2026-12-07:互斥的一方现为入场登记 `kRegisterFenceLua`(登记时删标记),A2′(`kConfirmFenceLua`)只读确认。*

审查后的修正(`b307403dd` 与 `1d831acb5`):
- B6 的计数:只在 `ConcludeHandoffAfterMarkSent` 真正收口(返回 true)时才计 `rollback_receipt_anomaly`;推迟销毁时不计,由看门狗或冻结上限重判时再计。两处调用都改了(B6 本身,以及 B5 里"拿不到 `PlayerOwnerEpochComp`"的防御分支)。
- `SavePlayerToRedisImpl` 实现处的注释:强制写的调用方由"两处"改为"三处"(加上 B5 采纳)。
- 若干过时注释:EnterScene 3.2 步(补上 B5、B6 两支);`ConcludeHandoffAfterMarkSent` 的头文件注释(补上上面登记的第 3 条那段);`owner_epoch.go` 三处(文件头"持有者没换也推进"的说法、铸造重放识别里"源端 DEL 标记"的说法、`rollbackPlayerPlacement` 里 `redis_error` 之后谁来收尾的说法);`owner_epoch_test.go` 两处注释。
- 告警表达式并入 `plan_error`(上面登记的第 4 条),注释与 description 各补一句。
- runbook 三处同步:`rollback_total` 一行写明告警表达式已含 `plan_error`;`same-zone handoff granted` 的日志原文(GO-2 起多了 `(<ownership>)`);`[ZoneTravel][MarkSentDestroy]` 一行补上 `site=travel_receipt_anomaly` 的例外(上面登记的第 3 条)。

**给 Gemini 的验证清单**(全部未执行。代码与 regen 产物都已在 main,不需要再跑 regen,更不要跑全量 regen)

环境:`GOTOOLCHAIN=local`,`GOPROXY=https://goproxy.cn,direct`;Go 1.26.5 不在 PATH 上,可执行文件在 `C:/Users/luyua/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.5.windows-amd64/bin/`(`go.exe` 与 `gofmt.exe`)。C++ MSBuild 必须串行 `/m:1 /nr:false`。按下面的顺序做,任何一步失败就停下,保留首个 error 及前后 20 行,或失败用例完整的 `-v` 输出;不连续重试,不注释断言。

1. **gofmt**(工作目录:仓库根)
   - 命令:`gofmt -l go/scene_manager/internal/logic go/scene_manager/internal/metrics go/shared/ownerepoch`
   - 通过标准:没有输出。
   - 若列出 `owner_epoch.go` 或 `owner_epoch_crosslang_test.go`:多半是 doc comment 被重排(「与定稿规格的偏离与残余」第 6 条)。对列出的文件跑 `gofmt -w`,再用 `git diff` 确认只动了注释排版和空白,没有动 Lua 字符串常量(反引号里的内容 gofmt 不会碰),然后继续。把 diff 的规模记进结果。
2. **Go 编译与静态检查**(工作目录:`go/scene_manager`)
   - 命令:`go build ./...`,然后 `go vet ./internal/logic/... ./internal/metrics/...`
   - 通过标准:都没有输出、退出码 0。
3. **Go 单测**(工作目录:`go/scene_manager`)
   - 先跑 GO-2 相关用例:`go test ./internal/logic/ -run "TestPlanRouteRollback|TestClassifyRollbackReply|TestEnterScene_RouteFailure|TestEnterScene_CrossZoneRedirect|TestEnterScene_SecondLegRouteFailure|TestEnterScene_NoEpochValueMinted|TestEnterScene_ForwardedMarker|TestRollback|TestMintEpochLua|TestEnterScene_SameNodeZeroEpoch|TestEnterScene_KafkaRouteFailureRollsBackFirstLanding|TestSourceJudgeScript|TestCheckHandoffCommitted|TestEnterScene_LoginAtSourceZone" -count=1 -v`
   - 再跑全量:`go test ./... -count=1`
   - 通过标准:全部 PASS。`TestSourceJudgeScriptAndInheritClearCopiesMatchCpp` 必须是 PASS,**不能是 SKIP**:SKIP 说明它没找到 C++ 头文件(它按相对路径 `../../../../cpp/libs/services/scene/player/system/` 找),跨语言守卫没有生效。这个用例读 C++ 头文件里的 Lua 字面量,与 Go 副本逐字节比;失败时先看是哪一边改了脚本而另一边没同步。
   - 失败时先区分三类:用例断言与代码行为不符(代码缺陷或用例缺陷);miniredis 行为与真 Redis 不一致(「与定稿规格的偏离与残余」第 6 条列的三项);`TestEnterScene_CrossZoneRedirectKafkaAndRollbackFailureLeavesAwaitingPlacement` 这类依赖 `SetError` 之后调用顺序的用例(§12.5.6 就标过"拿不准")。
4. **Go 依赖方**
   - `go/login`、`go/match`、`go/player_locator`、`go/shared`、`go/guild`、`go/trade`:各自目录下 `go build ./...`,通过标准是 0 error(它们直接或经 `shared/scenenode` 依赖 `PlayerLocation`)。
   - `go/db`:`go test ./internal/kafka/... -count=1`。db 没有改动,这一步只确认不回归。
5. **C++ 编译**(工作目录:仓库根)
   - 命令:`msbuild game.sln /m:1 /nr:false /p:Configuration=Debug /p:Platform=x64`
   - 通过标准:`cpp/generated/proto` 的工程、scene 库、scene / gate / battle 节点、`cross_zone_test`、`currency_test`、`bag_test` 都是 0 error。C1041 / LNK1104 先排除并发构建。这批 C++ 代码从未编译过,失败时按文件和符号区分是不是 GO-2 引入的(上面「落在哪」的清单)。
   - 编完核对 bin 下各 exe 的修改时间晚于所有 lib。
6. **C++ 单测**
   - 命令:`pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter cross_zone`,再跑一次不带 `-Filter` 的全量。
   - 通过标准:`TravelOwnership.*` 7 个全绿;`TravelFreezeCapEcs.LateMarkSetErrorOfOlderGenerationLeavesNewHandoffFrozen` 绿;既有的 `TravelOutcomeReset.*`、`TravelFreezeCap*`、`HandoffMarkWithdrawQueue.*`、`ExitPersist*`、`ExitRelease*`、`CrossZone*` 数量和结果不变。
   - 退出码非 0 但没有 `[  FAILED  ]` 行 = 用例中途崩溃,不是通过。exe 无输出且退出码 0xC0000135 = 缺 DLL。
7. **runbook 场景**(`docs/ops/cross-zone-failure-test-runbook.md`,本地双 zone,`AllowUnsafeCrossNodeHandoff=false`)
   - 先跑 §3.3 基线:`TRAVEL_SMOKE_OK`,且 `[TravelHandoff]` 行的 `rolled_back_adopted` / `returned_after_grant` / `rollback_receipt_anomaly` 都是 0;`robot login-test` 23/23。
   - 场景 B1:仍是"约 30s 后解冻 + tip,不踢线";解冻后 `GET player:{P}:handoff` 为 nil,owner_epoch 没变。
   - 场景 B2:能造就做,造不出记 SKIP。
   - 场景 B3:按 runbook v2.6 的 B3a / B3b / B3c / B3d 执行,不再记 SKIP。
     - B3a(回滚执行了 → 源端凭回执采纳解冻)是 GO-2 的核心验收点:逐条核对它的七条验收点,跨 zone 与"同 zone 变体"各做一次。
     - B3b(回滚没执行 → 已放行销毁 + 踢线)做 ACL 注入。GO-2 起源端取证也是 EVAL,ACL 必须在回滚失败之后尽快恢复,手法与时限见 runbook。
     - B3c(unpause 之后的迟到投递)尽力而为,命中哪种结局如实记录。
     - B3d(所凭标记已不在 → `marker_gone`,回滚一个字节不动)可稳定注入。
     - *(2026-10-08 更正:原文写的是"按它的 v2.5 注处理……按原文不执行,记 SKIP",那是 runbook v2.5 修订时的口径。runbook v2.6 已按 GO-2 落码后的代码把 B3 整体重写,v2.5 注已不存在。)*
   - 每个场景都核 §5 的不变量,重点是第 1 条(无双主)、第 5 条(没有永久冻结,终态等式成立)、第 6 条(回 7 的请求:bump 回滚后 owner_epoch 比请求前多 2,只升不降)、第 9 条(恒 0 项)。
8. **GO-2 专项故障注入**(runbook v2.6 已收录这五项,**以 runbook 为可执行版**:注入手法、时序、逐条验收点和"未命中"的判读都按它。下面保留定稿规格里的步骤作对照。做不出来的记 SKIP / 未命中,不要为它改代码)
   - 名字对照(2026-10-08 补):定稿规格把前三项叫 B4a(同 zone)、B4b(跨 zone 第一条腿)、B5(迟到投递)。本文与 runbook 都不拿这三个名字当场景名,免得和判定表的行号 B4 / B5 撞名。`cross_zone_test.cpp` 注释里写的"runbook B4a / B4b / B5",指的就是下面前三项。
   - **同 zone 回滚后采纳**(规格旧名 B4a = runbook B3a 的"同 zone 变体"):两个 scene 节点,发起跨节点换图;在源端收到 18、完成冻结并写好标记之后 `docker pause kafka`,等 scene_manager 的 5s 写超时触发回滚,保持 pause 直到源端取证完成,再 unpause。通过标准:
     - scene_manager:`[RouteRollback] outcome=rolled_back mode=bump player=<P> epoch=<E+1>-><E+2> receipt="<E>:<ms>" forwarded="<E+2>:<ms>"`;
     - 源 scene:`[ZoneTravel][RollbackAdopt] … owner_epoch <E> -> <E+2>; adopting and unfreezing`,时间在应答到达时,最迟 30s;`[TravelHandoff]` 行 `rolled_back_adopted` +1;
     - Redis:`GET player:{P}:owner_epoch` 为 E+2,`GET player:{P}:handoff` 为 nil,location 解码后 node 是源节点、`rollback_receipt` 为 "E:ms";
     - 之后的存盘不出现 `stale_owner_write_rejected`;db 的 `STALE-OWNER-WRITE rejected` 不出现;
     - 玩家留在原场景,收到 `kEnterSceneFailed`,能正常移动,数据没有回档。
   - **跨 zone 第一条腿回滚后采纳**(规格旧名 B4b = runbook B3a):手法同上。期望收到 `kZoneTravelTargetBusy`,不踢线,其余相同。
   - **迟到投递**(规格旧名 B5 = runbook B3c。runbook 把可接受的结局细分为四种,并列了"不可接受"清单;其中"源端先退出"那一种另有可稳定注入的 B3d):在上面两条的基础上提前 unpause,让已超时的消息补投到 gate。命中下面三种结局之一即可,两侧都不得出现同 epoch 的双存盘:
     - 回滚先执行:目标节点 `[ExitRelease]` 行 `inherit_epoch_mismatch` +1(A2′ 返回 -1,拒建实体);客户端卡住,重登后回到源节点,epoch 为 E+2;*2026-12-07 更正:现在是目标节点的入场登记回 -1、重试到 15s 截止后拒绝,没有 `inherit_*` 计数与 InheritClear 行;其余不变。*
     - 目标先载入:scene_manager 打出 `[RouteRollback] outcome=marker_gone`,源端按 B8 销毁,玩家在目标节点正常游戏;
     - 源端先退出:`marker_gone`,第二条腿正常。
   - **取证被拒**(= runbook 场景 H1c):`ACL SETUSER default -eval -evalsha`(或把源节点连到只读副本)后触发一次交接取证。期望 `verify_deferred` 每秒 +1(2026-12-22 起)、玩家保持冻结,到 70s 打出 `[ZoneTravel][MarkSentDestroy] … site=travel_freeze_cap` 并踢线 34;全程没有解冻。注意 `-eval` 会同时拒掉 scene_manager 的落点 Lua 和 scene 的存盘 Lua,窗口尽量短。
   - **疏散**(= runbook「GO-2 专属验收点」第 6 条,可选、尽力而为;CPP-3(§13.8)落地后这条路径多了确认与收口,完整期望以 runbook「GO-2 专属验收点」第 6 条与场景 V 为准):在回滚完成之后、源端取证之前对源节点执行排空。期望打出 `[EmergencyRelocate] handoff mark not written for player <P> … owner_epoch moved on`,改派的 EnterScene 凭转写标记过门(不回 18),epoch 变为 E+3。时序很窄,造不出记 SKIP。
9. **验收口径**:第 1–6 步全部通过,第 7 步的 B1 与 §5 不变量通过,第 8 步至少"同 zone 回滚后采纳"和"跨 zone 第一条腿回滚后采纳"通过(即 runbook B3a 的同 zone 变体与 B3a 本身,两种都要过,不能拿一种顶替另一种)、"迟到投递"(runbook B3c)至少命中一种结局且没有双持有者。第 7 步的 B3b、B3d 与第 8 步的"取证被拒"(H1c)、"疏散"做了就如实记结果,做不出来记 SKIP / 未命中,不计入这条口径。缺哪一条,就在结果里如实写"未验证"。全部满足之后,帮会 08 §8.3 第 3 条才能改为"已验证";那一条另外要求本次部署里 scene_manager 以单副本或 Recreate 方式完成升级(定稿设计第 9 条)。

**旧节的同步情况**(2026-10-01;2026-10-08 补)
- 本文里已同步(历史原文保留,加了带"GO-2(§13.7)起"字样的批注):§10.1 的 scene_manager 一行、§10.2 R5、§10.3 的"非单调"一条、§11.2 的流程图、§12.3 GO-2 行、§12.5.6(单条原子读、回滚三态、`rollbackPlayerPlacement`、指标、告警表达式、残余 7)、§12.6.4 M5、§12.6.8(同值再铸、"跳 ≥2"的前提)、§12.6.9(三处:"没堵住的三处"里的 (c)、epoch==0 偏差里的 (c)、`owner_epoch.go` 文件头注释那一条)、§13.0(状态段、总览表、编号对照、约定 4 的 I2)、§13.2(U3、MarkSentDestroy 的日志级别、迟到的 DEL)。
- 2026-10-08 补的(同样保留原文,加带日期的批注或更正):
  - §6 不变量 3:"压测期恒 0"的读法(此前只写在下面「设计残余」里,§6 原文没有批注)。
  - §11.4:`PROGRESS.md` 改为 `docs/PROGRESS.md`。
  - §12.5.6:铸造重放识别一条("源端 DEL 标记"的现行说法,以及 bump 回滚之后重发回 0);验证第 5 条(runbook B3 现在对应 B3b)。
  - §12.6.9 的 (a)(b):allkeys-lfu 只是本地 docker-compose;合并远端之后补种与换手门、归属查询的先后。
  - §13.0:总览表与编号对照(`1d831acb5` 不是保存类提交;runbook 已不写"设计文档 §12.8";交接说明的新路径)。
  - §13.1:应答字段 5 已被占用;第 7 条"与 GO-2 的约定"按代码更正;3.2 步的判据没有收紧。
  - 本小节:状态段的复核记录、单测覆盖面的说法、Redis 版本与淘汰策略的说法、验证清单第 7–9 步(对齐 runbook v2.6)。
  - 上一条列出的批注,原先多数只写"GO-2(§13.7)起"、没有日期。这次按 git 记录补上:2026-10-01 写的标"2026-10-01 批注";随 §13 初稿在 2026-09-29 写的(§13.2 的 `kVerifyMargin`、第五个 site、I0 的三处机制、SET 回调 ERROR 的代际问题,§13.5 的 I0 机制 2)标"2026-09-29"。
- 还没同步、不在本文里的:`scene-owner-reentry-barrier.md` §3.3 要补"owner_epoch 只经 INCR 前进,路由失败回滚也用 INCR",以及 CZ-3"节点不得自己读 Redis 取 epoch"的唯一例外(B5 采纳)及其三条前提。2026-10-01 核对时该文档里还没有这两处,2026-10-08 复核时仍然没有;代码注释(`player_ownership_comp.h` 文件头)已经引用了它。

**设计残余**
- **不凭标记的铸造做不到 fail-closed**(2026-11-06 起已收口)。首次落点、第二条腿、从等待落点再次重定向、死节点接管,这些铸造没有交接标记可查。原先遇到"kafka-go 报错但 broker 实际已投递"时没有互斥手段:目标节点在回滚之前完成入场、认领了存档写权行,回滚照样 INCR 并删掉 location,它就成了没有 location 的现任;下一次换图 / 重登按首次落点铸新代次,新认领把它最后一次提交之后的进度围掉。现在拿目标节点自己的入场登记当令牌:C++ 入场先跑 `kRegisterFenceLua`(核对 owner_epoch == N+1,再写出 N+1 代的交接资格原件,`player:{id}:handoff_fence` 的 `handoff_fence` 字段),登记成功之后才 Activate、认领存档;原件的代次只升不降。回滚 Lua 在同一次原子执行里读这份原件:原件已属于 N+1 → 一个字节都不动、保留本次落点(`target_registered`,与 `marker_gone` 同一种终态);原件缺失或属于更早的代次 → 照常回滚,迟到的登记因 owner_epoch 已是 N+2 被拒(-1),目标节点认领不了 N+1;原件比 N+1 新或写坏了(协议写者写不出)→ 不当证据,不回滚并告警(`fence_not_proof`)。判据与无资格持有者撤销(`location-release-binding.md` §17)同口径。代码:`owner_epoch.go` `luaRollbackPlayerPlacement`;单测 `TestUnmarkedRollbackAndRegistrationAreMutuallyExclusive`(与 C++ 登记脚本的逐字副本一起跑)、`TestEnterScene_FirstPlacementRouteFailureKeepsPlacementWhenTargetAlreadyRegistered`、`TestRollbackPlayerPlacementJudgesUnmarkedMintByHandoffFence`。尚未编译,待 Gemini 验证。
- **新旧 scene_manager 混跑窗口里,三条伤害都还在。** 旧副本把 epoch SET 回旧值、不查令牌;新副本写出的转写标记旧副本也认。处置见定稿设计第 9 条。
- **新增的损失面。** 不凭标记的铸造(例如首次落点)在路由失败时也会 INCR。受影响的是两类实体:"退出重存超限而被保留"的实体,以及活僵尸。它们以前在这种情况下仍然合法;现在下一次存盘会被 CAS 拒,或在再入时因"跳 ≥2"被丢弃(`IsDeposedOnReentry`),丢掉尚未收敛的那段差额。这是安全方向,没有复制。按规格的分析,压测期间 `stale_owner_write_rejected` 与 `exit_deposed_on_reentry` 不再保证恒为 0;§6 不变量 3 的"压测期恒 0"要读成"没有发生过路由失败回滚时恒 0",非 0 时先对照 scene_manager 的 `[RouteRollback]` 日志。
- **gate 迟到改绑**(§13.3 L3):unpause 之后 kafka-go 可能补投那条已超时的路由,gate 把会话改绑到目标节点,目标节点的 A2′ 拒建实体;源端已凭回执采纳并解冻,但客户端的输入进的是目标节点,玩家"能看不能动",要重登。重登后回到源节点,数据无损。gate 没有 epoch 栅栏,是既有问题。
- **采纳之后才到的迟到 ReleasePlayer。** scene_manager 在落点之前异步发 ReleasePlayer,失败时按 1s / 3s 退避重试,总长约 7s,可能在源端采纳并解冻之后才到:实体按 `kReleasedByTransfer` 退出,而 location 仍指向本节点,会话变哑。不违反 I3(实体进入退出态)。根治要让 ReleasePlayerRequest 携带预期 epoch,属 proto 变更,另案。
- **`marker_gone` 之后 location 停在从未载入的目标上**(回滚晚于源端取证,或目标先消费令牌又放弃载入):重登可能回 18,要等断线租约到期由 LeaveScene 清掉。与 §12.5.6 残余 7 同类。
- **比 GO-2 之前差的三处**:
  - "疏散撤回在回滚之前 + 路由失败"这一三重巧合下,回滚回 `marker_gone`,改派会回 18;
  - 目标节点先消费令牌、又放弃载入时,源端会被销毁,而不是解冻;
  - 回滚后 location 被删(DEL 型回滚)的重放识别,理论上可能因 LeaveScene 误报,导致人数多还一次。
- **`#!lua` 依赖 Redis ≥ 7**(K8s 清单为 `redis:7.2`;本地 `deploy/docker-compose.yml` 的主 Redis 是 `redis:latest`,没钉版本,拉到的镜像 ≥ 7 即满足。*2026-10-08 更正,原文写的是"全环境现为 7.2"*)。Redis 进入 OOM 且淘汰不动时取证被拒,玩家一直冻结到 70s 上限,然后被销毁并踢线。
- **owner_epoch 键被单独淘汰是既有问题**(本地 `deploy/docker-compose.yml` 的 Redis 是 `allkeys-lfu`,会淘汰;K8s 清单没设 maxmemory、保持 noeviction,将来定上限时才有这个问题,口径同 §13.4。C++ 带 guard 的存盘在缺键时用自己的缓存值补种。*2026-10-08 更正,原文写的是"部署的 Redis 是 allkeys-lfu"*)。GO-2 让这类读数落到销毁或异常行(B6、B7、B9),不会被采纳;但"严格单调"仍以该键不被淘汰为前提。
- **C++ 生成物内嵌的 go_package**:窄面 regen 时 C++ 必须以仓库根作 proto_path(Go 用 `generated/proto/_unified`);用 `_unified` 生成 C++ 会让 `scene_manager_service.pb.cc` 内嵌的 go_package 漂移(`c6d386bb4` 引入、`5f714aa46` 修正过一次)。
- ~~§13.2 残余里"SET 回调 ERROR 分支不校验代际"一条,由本判定表的属主决定是否收进代际判断。~~ 已处理:GO-2 落码时收进了代际判断(2026-09-29,`a812187e8` 的 `HandleTravelMarkWriteRejected`,未编译),见 §13.2 残余。

### 13.8 CPP-3 疏散 / 排空改派的待确认表(已落码,未编译、未测试)

**状态(2026-10-09 按 `origin/main` 核对)**:代码已全部进入 main,**未编译、未测试**,由 Gemini 按本节末尾的验证清单执行。
- 落码提交:`05f91f4b29`(2026-10-08 的每小时自动保存,里面还混有别的会话的文件;本项文件见下表)。
- 审查后的修正:2026-10-09 的一个提交,标题以"跨 zone 传送:CPP-3 待确认表的对抗审查修正"开头(本节与 runbook v2.7、交接说明的更新在同一个提交里),内容见本节「审查与修正」。
- 定稿规格与重定基修订表不在仓库里(AGENTS §5:本节就是它们的落档版本)。规格写于关联号、冻结上限、gRPC 失败回调第二批、GO-2 之前,落码前先按当时的 main 重定基过一遍(19 条设计修订),再经三视角对抗核查定稿。

| 文件 | 改了什么 |
|---|---|
| `cpp/libs/services/scene/player/system/relocate_confirm.h`(新增) | 纯头文件:常量、12 张名表、全部判定函数、待确认表 `Table`。不依赖 entt / redis / muduo / protobuf,不读时钟 |
| `player_exit_intent.h` | 意图组件新增 `sceneIdAtExit`、`clientDisconnected`;`HandoffEnterSceneMayBeInFlight`(与 A1′ 共用的判据) |
| `player_lifecycle.{h,cpp}` | 粘合代码:登记、发送、认领、核实、踢线、凭证补写、定时扫描、进场对账、30s 汇总行 |
| `cpp/nodes/scene/handler/rpc/scene_handler.cpp` | `PlayerEnterGameNode` 守护段最前面调 `ReconcileRelocateOnReentry`。*2026-10-20:这一行已过时。会话栅栏落地后(2026-10-14,scene-enter-session-fence.md),调用挪进了 `PlayerLifecycleSystem::HandleEnterGameNode`,位置在栅栏 `JudgeEnter` 放行与场景预检之后;守护段只剩薄包装* |
| `cpp/libs/services/scene/core/system/redis.cpp` | 1s 定时器里调 `SweepRelocateConfirms`(*2026-11-11:原来重连回调里也调,并让「上次没读到」的条目提前重发;按 R14 删去,只看条目自己的 `nextVerifyAt`*) |
| `cpp/nodes/scene/main.cpp` | 停机谓词加 `relocate_confirms == 0`,进度行追加该项,只剩待确认表时打一次积压清单 |
| `cpp/tests/cross_zone_test/cross_zone_test.cpp` | 第 14 节 `RelocateConfirm*`,47 个用例(32 个纯函数 / Table / 意图组件用例 + 15 个 ECS 用例;落码时 42 个,审查后补 4 个 ECS 用例与 1 个纯函数用例) |
| `scene.vcxproj(.filters)`、四个只改注释的文件 | 登记新头文件;`player_ownership_comp.h`、`exit_release_mark.h`、`scene_manager_response_handler.cpp`、`scene_manager_service.yaml` 的注释同步 |

**问题**:§12.3 CPP-3 行。单场景排空(`BeginSceneDrain`)与整节点疏散(`BeginEmergencyRelocateAll`)在玩家退出存盘收敛、实体销毁的那一刻,凭票据替他向 scene_manager 发一条 EnterScene。这条请求原先发完即忘:票据发送前就删,发完立刻摘会话、销毁实体。被拒、没发出去、或落回本节点后载入被放弃时,gate 会话还连着,却指向一个已经没有实体的节点,没有 tip,也不踢线,玩家只能自己发现并重登。

**做法**:把"发完即忘"改成"登记、确认、收口"。

1. **登记**。票据被消费的那一刻(`DispatchEmergencyRelocate`,销毁实体之前的同一个调用栈),按 player_id 登记一条条目。条目经历四个阶段:`mark_writing`(改派标记的条件写在途)→ `awaiting_reply`(EnterScene 已交给 gRPC)→ `verifying`(有了证据,读 Redis 核实)→ 结清;另有 `landing`(进场路由回到了本节点,等载入把实体建出来)。表满(8192 条)时**不淘汰**在途条目,新的改派按旧行为发出、不跟踪(`untracked_overflow`)。
2. **票据作废**。本次退出期间客户端已断线,或实体当前的会话已不是发票时那一条:不发改派,由 A1′ 按第一次退出原因决定写不写释放标记。进场路由回到本节点时,还没派发的票据也作废(`cancelled_on_reentry`);整节点疏散中、带着票据那同一条有效会话、且被打断的那次退出没有记过客户端断线的进场例外,票据留着,在他下一次退出收敛时被消费 —— 通常是节点最后的退出收尾(疏散只发一轮票;这类进场若取消了他的退出,删掉票据的话他既不改派也不踢)。另一条会话、会话 0、或那次退出已记过客户端断线的进场照旧作废(`relocate_confirm::CancelsTicketOnReentry`);保留时打一行 `ticket kept on reentry`。
3. **应答只触发核实,从不直接定案**。成功不直接结清(可能是把他放回了正在排空的同一个场景,路由还在路上),拒绝不直接踢(回 7 而回滚没成、标记已被目标节点消费时,实际是已放行到别处)。应答与传输失败都在 `DispatchEnterSceneReply` / `DispatchEnterSceneTransportFailure` 的"实体已不在"分支按关联号认领;只有回显号为 0 的应答(旧版 scene_manager)才退回按 player_id 认领,传输失败没有这条退路。只有号精确匹配的**应答**才算"本次请求的完成通知已到"(`Table::MarkCompletion`,只认第一次);传输失败是结果未知,不算。
4. **核实**。走 `tlsRedis.GetZoneRedis()`(不重放的那条连接)发一段只读脚本 `relocate_confirm::kLuaReadPlacement`,一次读回 owner_epoch、location、handoff 三个键。裁决只看 location 的 zone / node / scene,不看 owner_epoch、不读回滚回执,所以与 GO-2 的回滚语义无关。五种读数:

   | 读数 | 含义 | 处置 |
   |---|---|---|
   | `moved_elsewhere` | 已在别的节点 / 别的 zone | 结清,不踢(有成功应答记 `granted`,否则 `moved_elsewhere`) |
   | `moved_here` | 落在本节点的另一个场景 | 转 `landing`,等进场路由 |
   | `unchanged` / `absent` | 仍指向源场景(或本节点),或 location 已不存在 | 允许踢就踢,否则等到 settle 再读一次 |
   | `indeterminate` | 解析失败、任一 zone 为 0、源场景未知、疏散中的同号节点 | 结清,不踢 |

5. **settle 规则**。settle 窗口 = 发出改派之后 scene_manager 还可能改 location 的最长时间 = C++ 的 gRPC deadline(13.5s)+ 一次 Kafka 写(5s)= 18.5s(`BudgetsFor` 从 deadline 派生,下限 19s)。下限按 scene_manager 允许的最小 deadline(zrpc Timeout 11.5s + 2s)取,宿主没 Apply 配置落到内置缺省 10s 时也不缩;2026-11-12 以前 deadline 是 10s、下限 15s,scene_manager 把角色目录强读与铸造的 WAITAOF 算进预算之后同批调大(§13.5)。两类情形在 settle 之前**不读**:传输失败(结果未知);还有请求结局未定。"结局未定"有三个来源:登记时就在途的更早 EnterScene(退出优先作废的交接、在途的普通换图)可能稍后才被放行;同一玩家上一次改派的条目还没收口、它名下的请求结局未定;本次改派已发出、还没认领到带应答体的完成通知。读到"没变"时,只有"没有请求结局未定,且证据不是成功应答 / 传输失败"才许在 settle 之前踢。
6. **踢线**。按票据里抄下的 (会话, gate 实例) 直推 gate:先 tip `kEnterSceneFailed`,再踢线 34(reason 同码)。gate 实例已换、gate 不在时推不出去,如实记成 `push_gate_replaced` / `push_gate_gone`。踢之前在代码里复核一次:本节点此刻有他的有效实体就不踢、也不补写,改判 `landed_here` / `superseded`。
7. **无法核实时**(连续 10s 读不到)。本节点读不到 ≠ scene_manager 写不了,所以只有"本节点替他发的请求都确定没写过落点"才盲踢(`kick_unverified`):没发出去、落地两类;或被拒且应答证明拒绝发生在任何落点写之前 —— 两条都要:scene_manager 在应答里声明本次执行没写过落点、没推过路由(`EnterSceneResponse.rejected_before_placement_or_route`,按执行路径置位),且拒绝码在核过出处的白名单里(1 / 4 / 5 / 8 / 17 / 18 / 20 / 25,`PlayerLifecycleSystem::SmRejectedBeforeAnyPlacementWrite`);判定入口 `SmReplyProvesNoPlacementWrite`,2026-12-05 起([scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §15)。旧版 scene_manager 不填声明,一律按可能写过处理。其余一律放弃、不踢(`gave_up_unverified`,ERROR):成功应答、等不到完成通知、传输失败、还有请求结局未定、以及 7 / 19 / 3 这类可能已写过落点的拒绝。
8. **凭证补写降级为兜底**。GO-2 的回滚自己会把所凭标记转写到新代际,改派时写的那份多半还在,所以踢线前只在必要时按同一次核实读到的 owner_epoch 条件补写一份(`MarkWriteSite::kRelocateRefresh`)。不写的五种情形按顺序判:读数不是"没变"或 owner_epoch 为 0;已有同代有效标记;本节点有该玩家实体或载入在途;本节点身份未确认(含疏散中);dev 不安全旁路开着。读到的 owner_epoch 只当条件写的参数与日志,不写进任何 `PlayerOwnerEpochComp`。
9. **落回本节点**。进场路由带着票据那条会话回到本节点时转 `landing`,由 1s 扫描看实体建出来没有:建出且会话一致 → `landed_here`;会话换了 → `superseded`;路由到过而载入已不在途 / 等过 60s → 核实(期望改成"仍指向本节点")后踢。进场带来的是另一条会话时直接按 `superseded` 结清,不踢。
10. **收敛谓词**。`IsEmergencyRelocateDrained`(身份冲突疏散)与停机谓词都要等待确认表清空,各受一道 15s 看门狗约束;停机谓词第一次"只剩待确认表"时打一次逐条积压清单(`backlog site=shutdown_drain`)。冲突 drain 的看门狗到期后 Node 走 Shutdown,所以被它放下的条目还会在停机谓词下再等一道 15s(1s 扫描仍在跑,settle 落在这个窗口里的条目会被读到并踢线);两道都到期还剩的条目才是真的只放弃、不踢。代价:scene_manager 不可达时,失去身份的节点最长约 30s 才退出(此前约 15s),期间只读 Redis、只推 gate。
11. **核实应答的受理判据**。条目号对得上、条目仍在核实阶段、有命令在途、代际相等,四项齐全才受理(`AcceptsVerifyReply`),否则丢弃。条目被转去落地之后,在途旧应答读到的"仍指向源场景"若照常裁决,会踢掉正在本节点载入的合法会话。

**预算**(全部单调时钟):写标记回调 30s;等完成通知 30s(下限,随 deadline 派生);settle 19s(下限,2026-11-12 起,原 15s);落地 60s;单轮核实 10s,1s 重试。条目最长寿命约 145s。**跨配置契约**:调大 `scene_manager_service.yaml` 的 `KafkaWriteTimeoutSeconds` 必须同步 `relocate_confirm::kSettleAfterCallDeadline`;zrpc Timeout 的变化经 C++ deadline 自动带进 settle 窗口;settle 下限 `kSmSettleWindow` 必须 ≥ zrpc Timeout + 2000 + Kafka 写超时,调大 Timeout 时同步(两条都由 `relocate_settle_crosslang_test.go` 守)。

**与其它批次的关系**:
- **关联号(§13.1)**:改派的 EnterScene 先把号记到条目上再发,应答 / 传输失败按号认领。§13.1 里"疏散 / 排空也取号,但只写进日志,不登记"一句已原地改写。
- **gRPC 失败回调**:传输失败 = 结果未知(`transport_failed`),与等不到完成通知同侧:settle 之前不读、不提前踢,读不到时不盲踢。§13.0 跨会话约定第 1 条"疏散 / 排空的实体已销毁,只记日志"一句已原地改写成"由待确认表按关联号认领"。
- **GO-2(§13.7)**:改派写标记保持 GO-2 的 owner_epoch 条件写,不恢复无条件 SET;写的结局(写成 / owner_epoch 已变没写 / 失败)只记到条目上进日志,不进任何判定。核实不复用取证脚本(那段脚本会删本族标记,这里删标记只会毁掉被踢玩家重登要出示的凭证)。采纳回执(B5)的前提是实体有效,待确认条目的前提是实体已销毁,两者天然不相交。
- **冻结上限(§13.2)**:`ConcludeHandoffAfterMarkSent` / `SendTipAndKickToClient` 按实体踢,对象是活着的冻结实体;本项按会话踢,对象是"实体已不在、会话还挂着"的票据。两条路同一份契约(先 tip 后 34、reason 同码),不共享代码。
- **合服围栏**:合服窗口里改派会被 21(`ErrHomeZoneMerging`)拒,随后核实、踢线;被踢的玩家重登仍被拒到围栏撤掉。行为正确,体验差。
- **不许碰的既有机制**(审查逐条核过):`IsSceneChangeBusy` 闸、待撤回表、`ResolveTravelOutcome` / `JudgeTravelOutcomeReply` / `kLuaJudgeTravelOutcome`、`ConcludeHandoffAfterMarkSent` 的行为、`IsCrossZoneFrozen` 的签名与语义、A1′ / A2′ 的 Lua 与收尾顺序。

**审查与修正**(2026-10-09;全部是静态阅读,没有任何编译或运行证据):
- 落码时的规格一致性审查,加上落码后的五视角对抗审查(编译面两路、状态机时序、与既有机制的集成、测试质量与跨批次交互),**都没有找到必须改的问题**(编不过 / 行为错误 / 违反不变量 / 用例必然失败)。各视角实际核过的范围:`relocate_confirm.h` 全文与 20 余个 constexpr 函数、粘合代码的全部改动段与每个新引用符号的定义处、九条时序(含正常路径)、退出链与交接路径的每个 hunk、当时全部 42 个用例的期望值逐条人工求值。
- 下面这批修正(含审查后补 / 改的用例)另经一轮四视角复审(编译面、行为、用例逐条求值、文档事实核对),代码仍然没有必须改的问题;复审又提了一批建议,其中值得做的也一并落了(疏散保留票据的条件收窄并抽成纯函数、`numeric_limits::max` 的宏防护、若干注释与用例)。文档那一路查出 runbook 场景 V 的两处硬伤(排空命令漏了 `zone_id`、V4 的注入会让停机谓词永不成立),已改。
- 提交(`d49739faac`)之后又对"复审之后才追加的那一小批改动"做了一次三视角收尾核查:代码与用例仍然没有必须改的问题;文档又查出几处与代码不符的描述(排空生效判据两行日志的先后、手工排空过的频道会被 rebalance 补回映射、"GO-2 专属验收点"第 6 条要按落点分两种、PROGRESS 条目里一句指向不存在的旧条目),连同两条小的保守加固(疏散中保留票据再加"那次退出没记过客户端断线"的条件、保留时打一行日志)在同日第二个提交里改掉。
- 审查提出的建议里,下面这些已经落了(都往保守方向):
  1. **传输失败不再记成"完成通知已到"**。原先认领到传输失败也调 `MarkCompletion`:条目随后若被一条外来的同会话路由带进落地、载入又被放弃,重新核实时证据换成了"载入被放弃",而"还有请求结局未定"又为假,"settle 之前不读、不提前踢、读不到不盲踢"三道保护同时失效 —— 这时 scene_manager 的 handler 可能正要把他放到别处。现在只有带应答体的应答才算完成;传输失败后的落地核实同样等到 settle,读不到时放弃而不是盲踢。
  2. `MarkCompletion` 只认第一次,不让第二次通知改写已记下的拒绝码。
  3. "更早请求可能被放行"补第三个来源:同一玩家上一次改派的条目还没收口、名下请求结局未定(只覆盖得到旧条目尚未被 1s 扫描结清的那一小段,其余见残余)。
  4. 整节点疏散中,带着票据那同一条有效会话的进场不再删票据(见第 2 条);判定抽成纯函数 `CancelsTicketOnReentry`。
  5. 核实的重试降为 DEBUG(Redis 连得上但脚本被拒时每条条目每秒重发一次,不刷屏)。
  6. 已发出(关联号非 0)但从没进过核实就结清的条目,日志里 `evidence=none`(原先打初值 `not_sent`,会读成"没发出去");还没发出的仍打 `not_sent`。
  7. `relocate_confirm.h` 里的 `std::max` 与 `std::numeric_limits<T>::max` 都加括号写,不依赖包含它的工程定义了 NOMINMAX。
  8. 更正注释:三个键没有哈希标签、不支持 Redis Cluster(`relocate_confirm.h`、`exit_release_mark.h` 原注释写"集群下同槽");冲突 drain 之后还有第二道 drain(`player_lifecycle.{h,cpp}`、`nodes/scene/main.cpp`,见第 10 条);凭证补写与踢线推送走的是不同连接;`GetSceneManagerEntity` 最末一级的既有风险;`dispatch` 计数的含义;`main.cpp` 里一句过时的"冻结由应答看门狗负责"。
  9. 测试:补 4 个 ECS 用例(在途换图计入"更早请求"及两段对照、会话被取代时票据作废、下一次改派顶掉落地条目、上一条的结局未定带进下一条)与 1 个纯函数用例(进场时票据作废不作废的真值表);传输失败的 Table 用例改为不调 `MarkCompletion` 并补断言;`MarkCompletion` 幂等断言;预算用例补两条不经 `BudgetsFor` 的独立断言;拒绝码字面量换成具名常量;枚举的失败输出改成打名字;身份探针用作用域守卫复位;计数快照比对加整体兜底。

**十个取舍**(都是"少踢、少写、不动别人代码"的方向;P6 是落码前主会话定的,其余九个按修订表写明的保守默认落码;要改须另行决定):

| 编号 | 问题 | 落码取值 |
|---|---|---|
| P1 | 号匹配的拒绝是否仍受"更早请求可能被放行"约束 | 仍受约束:有更早请求在途时等到 settle 再读、再踢 |
| P2 | 还有请求结局未定时,首次核实是否推迟到 settle | 推迟 |
| P3 | settle 与等完成通知的预算是否从 gRPC deadline 派生 | 派生,以 19s / 30s 为下限(settle 下限 2026-11-12 由 15s 调到 19s,§13.5) |
| P4 | 核实用只读 `#!lua` 脚本还是裸 MGET | `#!lua` 脚本(只读副本 / MISCONF / OOM 下整体被拒,不读滞后值) |
| P5 | location.zone 或本节点 zone 为 0 | 判不清,不踢、不补写 |
| P6 | dev 不安全旁路下是否补写凭证 | 跳过补写(与 A1′ 的压制一致;落码前已定) |
| P7 | 带票据的退出实体被 `DestroyDeposedPlayer` 销毁时 | 不踢、不改派,只计 `ticket_dropped_deposed` 并打 WARN |
| P8 | 本地默认栈里 scene_manager 旁路开着、C++ 侧开关默认关 | 不动启动 / 部署脚本;runbook 场景写明前置 |
| P9 | `landed_here` 要不要求实体已进场景 | 不要求:只表示实体已在本节点建出且会话一致 |
| P10 | 冲突 drain 放弃条目时要不要逐条打日志 | 不加(只有停机路径打) |

**可观测性**:
- 30s 汇总行 `[RelocateConfirm] dispatch= void_client_gone= void_session_replaced= untracked_overflow= cancelled_on_reentry= ticket_dropped_deposed= reply_verified= reply_ignored= transport_failed= not_sent= mark_write_timeout= reply_timeout= verify_deferred= settle_waits= granted= moved_elsewhere= landed_here= superseded= indeterminate= kick_verified= kick_unverified= gave_up_unverified= push_sent= push_gate_gone= push_gate_replaced= credential_none= credential_keep_existing= credential_skip_local_holder= credential_skip_identity= credential_skip_dev_bypass= credential_attempted= credential_written= credential_epoch_moved= credential_failed=`(有变化才打)。
- 读法:`kick_verified + kick_unverified` 等于六个 `credential_<action>` 之和;`credential_attempted == credential_written + credential_epoch_moved + credential_failed + 在途`。
- 逐条日志都以 `[RelocateConfirm]` 开头(tracking / sent / reply / transport failure / verify / waiting for settle / landing / resolved / kick / kick withheld / backlog),原文与判读见 runbook。`resolved … outcome=gave_up_unverified` 是 ERROR:这条会话可能还挂着,本节点不敢踢。
- 预期会出现、不算异常的既有日志:`SceneManager.EnterScene error … code=<N>`(改派被拒);踢线后 gate 回发 ExitGame 时的 `ProcessClientPlayerMessage: session id not found`。

**给 Gemini 的验证清单**(Claude 未执行任何一步):
1. 编译(仓库根,必须串行):`msbuild game.sln /m:1 /nr:false /p:Configuration=Debug /p:Platform=x64`。报错先按文件归因:落在 `cpp/libs/engine/infra/agones/**`、`GetDbTaskTopic`、`kEnterSceneServerBusy` 一带的,是别的批次带入而从未编译的代码,分开记录。`relocate_confirm.h` 与 `cross_zone_test.cpp` 里的 `max` 都已加括号写;若别处仍报 `max` 宏相关错误,给 `cross_zone_test.vcxproj` 加 `NOMINMAX`(scene 库与 scene 节点工程已有)。
2. 单测:`cross_zone_test.exe --gtest_filter=RelocateConfirm*`,期望 47 个通过。
3. 回归:`--gtest_filter=ExitPersist*:ExitRelease*:HandoffMarkWithdrawQueue.*:TravelOutcomeReset.*:CrossZone*:EnterSceneReply*:EnterSceneTransportFailure*:TravelFreezeCap*:TravelOwnership*:DbTaskTopicGeneration*`,再整体跑一遍 `--gtest_shuffle`(待确认表是 thread_local,检验用例之间不互相污染)。
4. 实跑(runbook 场景 V):V1 基线(排空后 `granted` / `landed_here`);V2 `docker pause kafka`(约 5s 后回 7 并回滚 → `kick … outcome=kick_verified push=sent credential=keep_existing`,重登不出现 18);V3 排空后立刻杀 scene_manager(`transport failure … outcome unknown` → `waiting for settle` → 约 15s 后踢);V4 停机 drain;V5 回归。
5. 通过标准:步骤 1 零错误;步骤 2、3 全绿;步骤 4 各场景的日志与 Redis 读数符合 runbook 的期望。任何一步失败就停下,保留编译输出或 `--gtest_output=xml` 结果与 scene / scene_manager 日志。

**残余**(设计层面,都只伤活性,不丢数据、不出双主):
- scene_manager 比 settle 窗口还慢(回滚 EVAL 在 go-redis 重试下变慢、请求在客户端通道里排队到 deadline 前才被收到)时可能误踢一次,重登即恢复。
- 放行到别处、但路由丢了时不踢(本项只管"没放行");放行后又被放回源场景、路由在途的那一刻恰好核实,会误踢一次。
- 无法核实时放弃、不踢的范围比原规格大(见第 7 条)。典型:Kafka 故障(回 7、已回滚)叠加本节点连续 10s 读不到 Redis,被拒的玩家不会被踢。
- 停机当刻登记的传输失败与结局未定条目等不到第一次读(settle 下限 19s 长于 drain 看门狗 15s;2026-11-12 以前两者都是 15s),被看门狗放弃、不踢。身份冲突疏散因为串联了两道看门狗,第一轮改派的条目多数能等到;被同会话进场留下票据、到停机阶段才改派的玩家,条目在第二道窗口开头才登记,同样等不到。停机时若看门狗到期的那一刻还有别的未收敛项(例如 Redis 故障下未落地的存盘),逐条积压清单一次都不会打,被放弃的条目只能靠此前逐条的 `tracking` / `sent` 日志反推(30s 汇总行没有"放弃"计数,进程退出前也不补打)。
- 踢线只推一次:gate 多半已摘掉本节点(整节点疏散)、或 scene 与 gate 的连接恰好在重连(单场景排空也会遇到)时,推送结果为 `push_gate_gone`,条目已结清、不再重推,客户端仍卡着;票据没有 gate 实例号时改派必被 5 拒,结局相同。
- 落地后两拍之间实体又被销毁,会被当成"载入被放弃"去核实:销毁原因是客户端断线时无害(踢的是死会话);dev 旁路下若是 scene_manager 先发 ReleasePlayer、后写落点,可能踢到一条正在合法换图的活会话。只影响 dev 旁路,只伤活性。
- "更早请求可能被放行"的另一处漏报:上一次改派的条目已按 `landed_here` 结清(1s 之内)之后又被排空,而它自己的请求其实还在 scene_manager 排队。与"普通换图传输失败"那条同性质。
- 核实脚本与交接链上其它多键脚本一样,不支持 Redis Cluster(三个键没有哈希标签)。
- 整节点疏散中,三类落在将死节点上的玩家手里没有票据,节点最后退出时既不改派也不踢:进场被废黜销毁后重载的;票据已派发、scene_manager 又把他放回本节点、条目按 `landed_here` 结清的;疏散开始后才被路由到本节点的新进场。CPP-3 之前就有(疏散只发一轮票),本项只兜住了"同会话进场取消退出"那一类;要收口得让节点最后的退出给仍在节点上的玩家补发票据,需另行决定。
- 疏散中被保留的票据,消费它的是"他的下一次退出",不一定是节点最后的退出收尾:票据判定不看退出原因,疏散期间由 scene_manager 的 ReleasePlayer 或 s2s LeaveScene 发起的退出同样会按票据派发改派(客户端断线的走作废)。生产配置下这条路是否可达没有证实(活着且不在交接中的实体收到 ReleasePlayer,需要 scene_manager 不经换手门就跨节点落点);后果只是多发一次由 owner_epoch 条件写把关的改派。
- 带票据的退出实体被废黜销毁时不踢(`ticket_dropped_deposed`)。
- `PlayerEnterGameNode` 没有 epoch 栅栏,陈旧路由带不同会话到达会把条目误结成 `superseded`(加栅栏时 `ReconcileRelocateOnReentry` 要挪到放行之后,见 §13.9)。
  - **2026-10-14**:已由登录代次栅栏收口([scene-enter-session-fence.md](scene-enter-session-fence.md) §5):`ReconcileRelocateOnReentry` 挪到栅栏放行之后;待确认条目记下派发时的登录代次,实体销毁后陈旧入场也会被它拒掉。
- 普通换图传输失败后一个 settle 窗口内被排空时,"更早请求可能被放行"漏报(在途组件已被摘掉);收口要改 gRPC 第二批的代码,本轮只登记。
- 盲踢的拒绝码白名单是手抄的静态表,依赖这八个码在 `enterscenelogic.go` 的每个出处都早于落点写;scene_manager 以后新增或挪动拒绝点要复核它(`player_lifecycle.h` 的注释写明了复核义务)。
  - **2026-12-05**:不再单凭这张表。scene_manager 在拒绝应答里按本次执行声明有没有写过落点 / 推过路由,scene 要声明与白名单同时成立才盲踢、才重发托管改派;以后有人在落点写之后也回一个表里的码,声明照样是 false,不会盲踢([scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §15)。新增落点写或推送时要在发出之前置位(`EnterSceneLogic.placementOrRouteAttempted` 的注释写明了这条义务)。
- dev 旁路的"跳过补写"在默认本地栈里不生效(P8);生产口径(scene_manager 旁路关)不受影响。

**2026-11-12 补:托管条目**([player-connection-lost-hold.md](player-connection-lost-hold.md) §4.3,未编译、未测试)。离线托管中的角色被排空 / 疏散时
也领票据、也进这张表,条目带 `hosted`:会话号与代次是断开那次登录,没有 gate。与在线条目只差三处 —— "踢线"一律不推送
(`push=no_client`,只做凭证判定与补写);落地判定与踢线前的本地复核比登录身份而不是快照会话;核实读到仍在源场景、且证据证明
scene_manager 没放行(没发出去 / 可重试的拒绝 / 已过 settle 的结果未知)时,先等 5 秒 / 20 秒各重发一次(`ShouldResendHosted`,
计 `hosted_resent`),发之前总有一次刚读到的权威读数,沿用派发时写的标记、不新写任何键。其余契约(应答只触发核实、只按关联号认领、
结果未知等 settle、疏散中不写玩家键)不变。

### 13.9 本轮不落

**GO-3(死节点的 node_id 被新进程复用后,§11.5 的接管永不触发):本轮不落,需用户拍板**

*2026-10-23:已落码(未编译),改用持有进程自己在交接资格里盖的实例号,不改 proto、R1 不再成立;下面"推迟没有数据风险"那条在当前树上要改读为"数据风险已由资格围栏堵上,活性变成永久卡死"。见 §13.10。*

- **设计**:定稿规格是在 `PlayerLocation` 里记下属主进程的 `node_uuid` 与发现键的 create_revision,并加一道时序闸(记录写入时刻早于现任进程 launch_time 至少 6s)。
- **不落的原因:设计残余 R1 违反交接不变量。**
  - 滞留在 Kafka 或 gate 里的路由事件,可能在同号新进程注册之后才投递给它。
  - 这会让一个健康的已注册进程,在没发 handoff SET 的情况下被判"已替换"而丢掉归属:
    - 它若正冻结交接、SET 未发出,违反 I0;
    - 未冻结时 `IsCrossZoneFrozen` 为 false,本节点却已不是属主,违反 I3(Battle 结算依赖这一条)。
  - §11.5 的例外只覆盖"属主进程已从注册表消失"。
- **根治**要改 C++ 或协议,需用户拍板:
  - 让 RoutePlayerEvent 携带目标 scene 进程的 uuid,由 gate / scene 校验;
  - 或让持有节点在 A2′ 的 Lua 里自己盖章,scene_manager 只认 epoch 一致的那一份。
- **推迟没有数据风险**:GO-3 是活性问题,现状是回可重试的 18,租约到期后由 LeaveScene 自愈;"间隔 <30s 持续重试"的客户端才会一直卡住,§12.6 的 A′ 在 300s 标记 TTL 内能缓解。
- **其它牵连**:
  - GO-3 要改 `storage.proto`,新字段从 8 起(7 已给 GO-2)。*2026-10-20 更正:8 / 9 已被会话身份字段 `session_id` / `login_generation` 占用,GO-3 的新字段从 10 起,与 `storage.proto` 的注释和 scene-enter-chain-residuals.md 一致。*
  - 它与 §13.4 在 `load_reporter.go`、`reentry_barrier.go`、`metrics.go` 的同一批函数上重叠,以后落码要 rebase 到 §13.4 之上,并补一个用例:推迟态下来一条不同 uuid 的 PUT,判定仍是 Replaced,且仍被屏障挡住。
  - §13.3 的"按 node_id 重新解析 / 唤醒"放大了 R1 的窗口,一起报用户。

**`handoff_pending_no_marker` 比值告警:推迟,等压测基线**
- 口径 A(用现有指标):`sum by (zone_id)(rate(scene_manager_enter_scene_rejected_total{reason="handoff_pending_no_marker"}[10m])) / (sum by (zone_id)(rate(scene_manager_enter_scene_stage_seconds_count{stage="update_loc"}[10m])) > 0)`。健康时持续 > 1 即异常,但分母随登录量浮动,抓不到繁忙 zone 里单个卡住的玩家。
- 口径 B:新增"凭标记放行且落点成功"计数作分母,需要改 `enterscenelogic.go`。*2026-10-23:计数已落,`scene_manager_enter_scene_handoff_admitted_total{zone_id}`(同 zone 落点与跨 zone 第一条腿都计,未编译);告警仍等基线。*
- 两种口径的阈值和 for 都没有实测数据。校准步骤:首轮双 zone 压测(`AllowUnsafeCrossNodeHandoff=false`)按 5 分钟窗口导出比值分布,稳态取 p99;再用 runbook 场景 C / R 做故障注入;定下阈值后以 `severity: info` 起步。

**其余推迟项**(只登记,不落):
- scene 侧会话栅栏:`PlayerEnterGameNode` 在 epoch 判定之前就无条件摘会话;EnterScene 遇到过期 epoch 只打 WARN。需要单独设计,与 CPP-3 的挂点、GO-2 协调:加栅栏时 `ReconcileRelocateOnReentry`(现在排在 `PlayerEnterGameNode` 守护段最前面)要挪到放行之后,否则一条陈旧路由带着别的会话到达,会把待确认条目误结成 `superseded`、玩家不被踢。
  - **2026-10-14**:已落,设计见 [scene-enter-session-fence.md](scene-enter-session-fence.md)(未编译、未测试,待 Gemini 验证)。
- robot 的 travel-smoke 预算改为可配置(≥75s),用于自动验收 §13.2 的 H 场景。归 robot 属主。
- `SendTipAndKickToClient`(按实体)收敛到 CPP-3 的按会话推送,属于 DRY 重构,本轮不做。
- `handleWatchEvent` 在同一个 etcd 键换了 zone 时,直接 Zrem 旧 zone、不写 death_at,本轮只登记。
  - **2026-10-22 已落码(未编译、未测试)**。风险比登记时大:`c35e1133d` 起 `playerLocationOwnerGone` 以 `isZoneGoneFromRegistry` 判整 zone 下线,换走的若是旧 zone 唯一的节点,旧 zone 立刻判下线;旧代码既不记本地消失时刻,也不写 death_at,还在每个副本上裸 Zrem 了负载集,于是陈旧位置不经再入屏障就被放行,老进程可能还在存盘。
  - 修法:旧 zone 的身份按 watch DELETE 收尾,DELETE 分支与换 zone 分支共用新抽出的 `retireNodeIdentity`。每个副本都调 `noteNodeGoneFromRegistry`、清连接缓存与每节点指标;只有领导者 `removeNodeFromRedis`(先写 death_at 再摘负载集,写不进就推迟,GO-6),世界频道宿主再对旧 zone rebalance。同一身份还挂在别的键上时不判死。换 zone 那条 ERROR 日志的尾巴改为 `the old zone identity is retired like a DELETE …`。
  - 用例 `TestHandleWatchPut_ZoneFlipRetiresOldZoneIdentity`(`node_detach_deferred_test.go`):领导者先写 death_at 后摘、孤儿实例入收尾队列、换走后立刻判 Gone / Dead 都被屏障挡住、逐层撤掉屏障后照常放行;death_at 写失败时推迟;跟随者不碰 Redis 但记本地时刻;身份仍在别的键上时不判死。
- *(2026-10-22 补登,归合服工具线)* `tools/merge_zone/scene_hot_state.go` 的 `assertZoneDown` 只凭 `ZCARD scene_nodes:zone:{S}:load` 为 0 判源 zone 已下线。负载键丢失或被淘汰时它读作 0,活着的 zone 会被当成已下线,`-clear-source-hot-state` 随即删掉活玩家的 location;之后玩家从别的 gate 进来会落新节点、铸新 epoch,持有节点的存盘全被 owner CAS 拒绝,未落盘的进度回档。这与 r2-sm#3(EnterScene 一侧,`c35e1133d` 已改为要 etcd 注册表的正面证据)同根。建议照 `isZoneGoneFromRegistry` 的口径,要求 etcd 注册表里该 zone 没有任何场景节点,负载集为空只作辅助条件。enter-scene-zone-routing.md 在同一节写了"Its gate checks the load set only"。
- Battle 另有一个与跨区无关的问题:结算应用后当场销账 pending,崩溃会丢奖励,需要持久幂等(port-feasibility §8.1 D1),由 Battle 会话报用户。

### 13.10 2026-10-23 收尾:GO-3 落码、34 来源栅栏,其余拍板项按「最标准」处置(未编译、未测试)

**授权**:负责人 2026-10-23「没上线,玩家数据可以完全清空……没做完的话你就按最标准的方式去做,数据强一致性,代码可读可以易懂,可水平扩展」,并明确客户端代码、协议生成、编译与冒烟交给 Gemini。§13.9 与交接一屏版「要负责人拍板」里属于服务器代码的几项按本节处置。C++ 节点接 Prometheus(runbook G1 / G2)要新增第三方依赖,按 AGENTS §10.2 仍需单独授权,不在本节。

**1. GO-3 的现状变了:数据风险已被资格围栏堵上,活性从"等租约自愈"变成"永久卡死"**
- 数据面:落地围栏线的 `save_barrier.handoff_fence`(*2026-12-07 补注:现为独立 hash `player:{<pid>}:handoff_fence` 的同名字段*;文末「同 owner 迟到交接标记」节)规定同一 owner_epoch 只允许同一进程实例登记。同号新进程按原 E 登记必被 `kRegisterFenceLua` 拒绝,两个进程同持一代不再可能。数据一致性地图 handover-single-writer#1 的"旧盖新"在当前树上不可达。
- 活性面:C++ `node_allocator.cpp` 从 1 往上取最小空号,崩溃后租约到期再起的进程几乎总会拿回原号;location 只记 node_id,同物理节点落点不铸新 epoch;LeaveScene 已改为等待预算不授权删除。三者叠加,崩溃节点上的玩家会被永久挡在门外。§13.9 写的"回可重试的 18,租约到期后由 LeaveScene 自愈"在当前树上不成立。文末节里"当前同物理节点判断不含 instance,此处拒绝可能损害可用性"指的就是这件事,本节补上"由 SceneManager 正式推进归属"这一半。

**2. GO-3 方案:按持有进程自己盖的章判"已被顶替",不改 proto**
- 判据:`handoff_fence` 原文 `E|S|N|A|K|T` 的 S 是登记成功、真正开始持有这名玩家的进程的 `NodeInfo.node_uuid`(`role_admission_system.cpp` `ReadLocalNode`)。scene_manager 读它,与 etcd 注册里该 node_id 现任实例的 `nodeUuid` 比较。
- 与 2026-09-28 规格的区别:旧规格让 scene_manager 在落点时把"路由打算派给的实例"写进 location。残余 R1(滞留的路由投给同号新进程,冤枉一个健康的持有者)正是由此而来。现在用持有者自己的章:新进程若真的登记成功,章就是它自己的,与在册实例一致,不会判顶替。R1 不再成立,也不需要 `PlayerLocation` 字段 10。
- 判定 `playerLocationOwnerReplaced`(`go/scene_manager/internal/logic/owner_replaced.go`)。下面全部成立才不是"没有证据",任何一步拿不准都沿用原判定:
  1. location 指向具体节点、zone 已知、owner_epoch 非 0,本副本已完成首次 etcd 全量同步;
  2. 本副本镜像里 (zone,node) 恰有一条带 `nodeUuid` 的注册;没有注册的走既有的 `playerLocationOwnerDead`;
  3. 资格可解析、点名了一个实例(不是恢复墓碑),且 E 等于当前 owner_epoch。H / F / R 三种状态都算,因为登记脚本对同 E 不同实例一律拒绝,撤销态也会挡住新进程;
  4. 盖章实例不是现任实例,也不在镜像的任何键下;
  5. 向 etcd 做一次线性一致读复核:读 C++ 节点号占位键前缀 `SceneNodeService.rpc/allocated/`,看有没有哪条的值等于这个实例号。占位键与服务注册键挂同一个租约、同生同灭,值就是进程的 `node_uuid` 原文(不是 JSON),每个活进程恰有一条,所以「占位键里没有它」就是租约已失的正面证据。镜像可能滞后,而滞后的方向恰好会让刚注册的持有者「看起来不在」,所以要复核。*(2026-10-24 复核订正:初版读整个 `SceneNodeService.rpc/` 前缀、逐条按 JSON 解析,解析失败按在册算,占位键的值不是 JSON,于是恒判在册,GO-3 在真实部署里永远不会接管;单测全部打桩,没覆盖到。)*
- 复核的读法(2026-10-24 复核订正):
  - 合并读:同一时刻的复核合并成一轮,但只复用**在调用者到达之后才发出**的那一轮 —— 调用者加入「下一轮」,下一轮在当前这轮结束后才发出,所以每一轮的线性化点都晚于每个加入者的镜像检查,与逐请求各读一次等价。不按时间缓存「不在册」的结论(同一个 UUID 可以失租后重注册回来)。节点崩溃后几千名玩家同时回来时,etcd 读次数从「每人一次」降到「每轮一次」。
  - 时限 500ms(读本身与调用者等待都按它),远小于 EnterScene 服务端超时预算里留给 Redis 的 1500ms 余量;初版的 2s 会把「结果未知」带回来。
- 结局四态:
  - 没有证据:原判定不变;
  - 镜像已表明持有实例不是现任、但 etcd 复核没做成(超时 / 不可达):同样一个字节不改地回 17 —— 照旧路由注定被同号新进程拒掉,下一次重试再复核。ERROR 日志按持有实例每 30s 最多一条(带被抑制条数);
  - 证据成立、再入屏障未过:EnterScene 一个字节都不改,回可重试的 17(`ErrSceneReentryBarrier`)。照旧路由只会让同号新进程按原 E 登记、必被拒;
  - 屏障已过:与 `playerLocationOwnerDead` 同一处理,把位置当作无持有者,落点必铸新 epoch,接管成功后归还旧场景人数。旧实例若其实还活着(进程暂停 / etcd 单边分区超过屏障),它之后的存盘被 owner CAS 拒绝,交接与释放标记也因 owner_epoch 已变、资格已被新持有者轮换而写不出去。只丢它未落盘的进度,不会旧盖新,与 §11.5"属主进程已从注册表消失"是同一个例外。
- 屏障起点:本副本观察到该实例从注册表消失的时刻。watch DELETE、同一个键换了实例、重同步新旧快照差集都会登记(`load_reporter.go`)。没登记过的(副本是之后才启动的),以本次 etcd 复核为首次观察,实际消失只会更早,方向安全。屏障内重试不再复核 etcd。*2026-12-09:本 zone 另有第二种证据 —— location 那个节点号的现任实例在本副本镜像里连续在册的起点,两种取早的;只有第一种时,与 scene 一起重启的 scene_manager 会让每名「旧 scene 进程非正常退出(整机宕机、强杀)时在线」的玩家第一次进场景都白挡一个屏障。见 §13.11。*
  - (2026-10-24 复核订正)实例重新在册(watch PUT、复核判在册)时作废它旧的消失记录;每次全量重同步后,仍不在册的已记录实例一律改记为此刻(断档期间可能「回来又消失」,保守后推一个屏障)。否则漏掉一次「重注册 + 再消失」会拿陈旧时刻提前放行。
  - 记录保留 24h(实例 UUID 每次启动新生成、不会复用,规模等于这段时间死掉的进程数);初版复用 death_at 的 10 分钟,清掉后长尾玩家会被重新压一个屏障。
  - 屏障内资格是 F(持有者已在同一段 Lua 里原子写出交接标记、不再写这一代)时不拦,交给换手门凭标记判断;否则失租进程的疏散改派会在屏障内全部被 17 挡住。屏障过后 F 照常接管。
- LeaveScene:`judgeHolderRelease` 把"已被顶替且屏障已过"与"节点已死"当同一种释放证据,清理任务不会永远拿不到证据。已经拿到判死或标记证据时不再多读资格;屏障计数记在独立的 site `replaced_owner_leave_release`(清理任务按自己的节奏重试,和 EnterScene 的 `replaced_owner_takeover` 分开,才不会把重登次数抬高)。
- 观测:
  - 日志 `[OwnerReplaced]`:首次确认不在册时 INFO `… reentry barrier … starts now`;放行时 INFO `Location owner process was replaced by a new process reusing its node id …`;读资格 / 复核失败时 ERROR;
  - 指标:`scene_manager_owner_replaced_recheck_total{zone_id,result=absent|present|error}`(复核结果;present 非 0 = 镜像滞后,error 持续 = etcd 不可用、名下玩家一直回 17);`scene_manager_reentry_barrier_blocked_total{site="replaced_owner_takeover" / "replaced_owner_leave_release"}`,以及新增的 `scene_manager_enter_scene_owner_replaced_takeover_total{zone_id}`(与节点死亡接管分开计,口径相同)。
- 守卫:
  - `owner_replaced_crosslang_test.go` 钉住三件跨语言事实:字段名 `handoff_fence`、资格第二段取 `node_uuid`、`NodeInfo.node_uuid = 8`;
  - `go/shared/savebarrier/handoff_fence.go` 的解析与 C++ `ParseFence` / Lua `fence()` 同一口径,拒绝面逐条对齐。
- 代价:每次带位置的 EnterScene 多一次 `HGET save_barrier handoff_fence`(*2026-12-07 补注:现读 `player:{<pid>}:handoff_fence`*)(在册实例不带 uuid 的旧版注册时不读;LeaveScene 只在没拿到判死 / 标记证据时才读)。只有资格章与现任实例对不上时才打 etcd,而且读的是占位键(每个节点一条、几十字节),并按上面的规则合并。热路径成本没有压测数据;它和 `owner_epoch` 的 GET 同一个 hash slot,压测显示显著时可以合并成一次往返(同 slot pipeline 或两条命令的小 Lua),不要用 location.update_time 之类做预筛 —— 那会制造「该接管却永远不接管」。
- 残余:
  1. 旧实例失租后以别的节点号重注册且仍持有玩家:判"在册",不接管,该玩家仍卡。C++ `ReRegisterExistingNode` 保留原号,正常不出现;
  2. 副本重启后屏障从复核时刻重新起算,最多多等一个屏障;*2026-12-09:本 zone 的位置改为最多等到副本起来满一个屏障(现任实例的在册起点不早于副本第一次看到它),别的 zone 不变,见 §13.11。*
  3. 旧实例失租超过屏障仍活着时,未落盘进度丢失(只丢不盖),同 handover-single-writer-v#1;
  4. 进程交易持有方(`account_role_admission` 里旧实例未关闭的入场世代)不在本项范围:登记新入场不受它影响,交易侧的处理归落地围栏线。
  5. (2026-10-24 复核补)资格 E 小于当前 owner_epoch 的被顶替情形仍会卡住:例如跨节点交接已铸 E+1、location 改到目标节点,目标进程在登记资格之前崩溃、又被同号顶替。此时资格还是源进程的 `E|U7|F`,第 3 条不成立;即使放宽,源进程 U7 可能健在、仍在册,第 4 条也不成立。登录恰好落回该节点时新进程能按 E+1 登记(`kRegisterFenceLua` 允许更大的 E 盖过),挑到别的节点则一直 18,LeaveScene 也拿不到证据。改动前同样卡住,不是回归。根治要在落点 Lua 里原子比对资格原文、并用「location 节点的现任实例启动晚于 location 写入」作证据,或改 C++ 资格契约允许同号新实例补写凭证,两者都要单独评审。另一条收口线 `location-release-binding.md` §17(无资格持有者由权威方带围栏撤销,2026-10-24 设计、未落码)正好覆盖「原件 E < location E」这一类,落码后本条改为指向那里(**2026-10-30 已落码、未编译:本条由 §17 收口,见 §17.9**);`location-release-binding.md` §3.3 残余(1)、§17.1 与 `release_fence.h` 里「等被顶替(GO-3)」的说法已按此订正。
  6. (既有,复核补登)节点号被复用而 DELETE 没被领导者处理(领导者缺位、scene_manager 整体重启)时,旧进程名下副本场景的收尾快照拿不到:(zone,node) 身份一直在册,不会入死节点收尾队列。根治要让场景记录宿主实例号,归死节点收尾线;GO-3 的实例差集只记时间,不改变场景收尾。

**3. 34 来源栅栏(§12.5.6 残余 1、§13.2「上限到期一律踢线」)**
- gate `SendMessageToPlayer` 收到 34 时,比对两样:发送连接对应的 scene 进程实例号,以及会话当前绑定的 scene 进程实例号。发送方只认**本次 RPC 所在连接已经核验对端身份且仍为当前就绪链路**:2026-11-05 起遍历 `RpcClientPtr + NodeInfo`,由 `client->IsReadyOn(ctx.conn())` 确认这条传入连接后取 UUID,不再读取业务握手章。两边都认得出且不同,就丢弃这条 34 并打 WARN `SendMessageToPlayer: dropping KickPlayer from a scene process the session is no longer bound to …`。纯判定是 `session_identity_fence.h` `ClassifySceneKickSource`,用例在 `routing_identity_test`。
  - 历史(2026-10-24 复核订正):旧实现用 `SceneLinkHandshakeComp` 证明当前连接已经核验 UUID;更早只取注册表里 `RpcClient` 的连接,同地址换了进程、旧 RpcClient 重连到新进程而握手被拒时会认错发送方。新通信层查询保留这道当前连接约束,不能退回按端点、预期 UUID 或另一条连接推断发送身份。
- 任一侧认不出时照发,与旧行为相同:34 是让客户端脱困的出口,没有证据就丢,会让一个实体已被销毁的客户端挂在原地。比进程实例号,不比 node_id 或实体句柄。
- 只拦 34:前面那条 tip 仍会送到,多显示一条"传送未成"只是提示不准,不断连接。客户端契约不变。
- 残余(2026-10-24 复核补;2026-11-05 定为接受、不改代码):gate 在转发时就改绑，这时目标还没接住玩家。目标随后拒绝入场(资格登记失败、A2′ 清继承标记失败、CL-C1 预检)时，只经 `SendTipToPendingSession` / `RefuseInheritedEntry` 推 3023，不推 34，也不通知 gate 解绑。源端如果此时正因冻结上限(70s，多见于 zone Redis 不可用)、改派踢线或回滚采纳后的退出推 34，这条 34 会被栅栏丢掉。
  - 客户端不会因此挂住。3023 是 login 与 scene 共用的进场失败通知，按 `go/login/.../entergamelogic.go` `notifyEnterGameFailed` 注释的实情，当前 Unity 客户端收到后直接拆连接回选服。3023 本身没送到时(推送是尽力而为)，还有客户端自己的 60s 进场超时兜底。robot 这类同连接重试的客户端会再发 EnterGame，重新走一遍落点与入场。*2026-12-09 订正:客户端 2026-11-12(`mmorpg-client` `2978c8071`)起改为有选角界面且连接还在时不拆连接、回到选角(`GameClient.cs` `EnterGameAndWaitScene` 的 `onReselect`),连接已断才拆连接回选服;`notifyEnterGameFailed` 的注释已同步。本条「不会挂住」的结论不变。*
  - 不改的理由。让目标的拒绝出口改发「3023 + 34」会改变客户端可见行为：同连接重试的客户端会被逼回选服，属客户端契约，两版要同批改。另加一条「拒绝入场即通知 gate 解绑」的内部 RPC 不改客户端契约，但只覆盖「3023 没送到、源端又恰好推 34」这种双重故障，而这种情形已经有客户端超时兜底；为它新增协议和 gate 状态不值得(AGENTS §11.2 KISS / YAGNI)。哪天客户端改成收到 3023 后留在原连接等待，再补解绑通知：按会话号与路由的 owner_epoch 条件清除绑定，迟到的解绑不能清掉更新的绑定。
- 覆盖面:同 zone"交接其实已放行、会话已改绑、源没收到应答"的那一类。跨 zone 时旧会话从没被改绑,34 先于迟到的 124 到达的情形不在此列,仍按 §13.2 记残余。

**4. 标记残留(§12.1-A 的残余)与 M13:已由资格围栏覆盖,不再改 proto**
- 标记残留的有害窗口是"Abort 后就地解冻、标记还在,顶号时被挑到别的节点、凭标记放行"。现在三件事都在同一段 Lua 里原子完成:
  - `AbortTravelHandoff` 先用 `kRevokeFenceLua` 转走资格、删掉本次标记,确认后才解冻;
  - 新登记原子删除继承标记;
  - 标记只能由现任资格的 H→F 原子写出。
- 所以"实体已解冻而标记仍有效"不再可能,"EnterScene 显式出示标记"那项 proto 改动不需要。
- M13 同理,见文末「r2-lc#1 / r2-lc#2」节,不用 `redis.call('TIME')`。

**5. 本轮其它服务器改动(10-20 至 10-23,未编译)**
- CL-C1:`HandleEnterGameNode` / `InitPlayerFromAllData` / `EnterScene` 三处预检失败一律推 3023(`kEnterSceneFailed`),原码只进 WARN。`RefuseInheritedEntry` 去掉无用的 tip 参数。
- 交接 SQL 屏障可观测:
  - 计数 `sql_barrier_waited` / `sql_barrier_expired` / `sql_owner_rejected`;
  - 日志 `[ZoneTravel][SqlBarrier]`;
  - 守恒式加上 `sql_owner_rejected` 终态(`player_lifecycle.h` 注释)。
- `RequestTravelEnterScene` 改用 `HasLiveGateSession` 判会话(§13.2 既有残余)。
- CPP-3 跨配置守卫 `relocate_settle_crosslang_test.go`。
- login `SceneManagerRpc.Timeout` 10000(≥ scene_manager 8000 + 2000),K8s 生成器镜像 + 契约测试。2026-11-12 随 scene_manager Timeout 调到 11500 改为 13500(§13.5)。
- robot travel-smoke 单跳预算可配(`hop_timeout_seconds`)。
- `handleWatchEvent` 换 zone 按 DELETE 收尾,GO-6 放弃后请求重同步(§13.4 / §13.9)。
- 删 `player_migration_event.proto`,待整树重生成(交接说明 §4 第 3 条清单)。
- `handoff_pending_no_marker` 比值告警的口径 B 分母已落成计数 `scene_manager_enter_scene_handoff_admitted_total{zone_id}`:凭标记放行且落点已提交,同 zone 落点与跨 zone 第一条腿都计。告警阈值仍等首轮压测基线。

**6. 仍不做**
- `SendTipAndKickToClient` 收敛:5 个调用点里 2 个属别的线,强行合并是抽象形似代码(AGENTS §11.2),不做。
- ~~合服工具 `assertZoneDown`~~、~~C++ Prometheus 接入~~:负责人 2026-10-24 授权,已落码,见第 7 条。
- 客户端三项(1003 裸编号、§13.6 三处过时注释、4K 审图 PNG):客户端任务。

**7. 2026-10-24 补做(负责人授权「这些授权」,未编译、未测试)**
- **C++ 节点接 Prometheus**(runbook 观测缺口 G1 / G2 / G3):
  - 不引第三方库:muduo 自带 `HttpServer`,文本格式 0.0.4 很小,现有能力足够(AGENTS §11.2)。新文件 `cpp/libs/engine/core/metrics/{prometheus_text,metrics_registry,metrics_http_exporter}.{h,cpp}`;Windows `muduo.vcxproj` 补编 `net/http` 三个源文件,Linux `setup_dependencies.sh` 多编 `muduo_http`、`vcxproj2cmake.py` 链接表加它(排在 `muduo_net` 之前)。
  - 开关:环境变量 `MMORPG_METRICS_PORT`(未设 = 不开;非法值启动期拒启)。出口挂在 Node 的 EventLoop 上、不另起线程,采集回调与业务同线程,可以读 tlsEcs;`FinalizeTeardownInLoop` 里在 `tlsEcs.Clear()` 之前释放。HTTP 回调捕获 Node 的 this,属 AGENTS §11.7「与被绑对象同寿命的成员」例外。
  - 每个节点:`cpp_node_info{node_type,zone_id,node_id,scene_node_type}`、`cpp_node_start_time_seconds`。scene:`scene_travel_handoff_events_total{event}`(event 即 `[TravelHandoff]` 的 key)、`scene_travel_handoff_frozen_ms_total` / `_max`、`scene_travel_handoff_frozen_players`、`scene_travel_handoff_oldest_frozen_ms`(G2:此刻冻结中的玩家)、`scene_owner_epoch_events_total{event}`。计数本身不变(relaxed 原子 + 30s 汇总行),字段名由 `player_lifecycle.h` 的 `kFields` 字段表统一,汇总行也改从字段表生成(输出逐字不变),`static_assert` 拦住「加了计数没进字段表」。
  - K8s:`k8s_deploy.ps1 -CppMetricsPort`(缺省 9400,0 = 不开)给 gate / scene / battle 的 Deployment、scene Fleet、external gate StatefulSet、battle Fleet / hostPort 一并渲染 env、`metrics` 容器端口与 `prometheus.io/*` 抓取注解;scene 的 gRPC NetworkPolicy 放行这个端口。
- **合服工具门禁改要注册表正面证据**:`tools/merge_zone/scene_registry.go` 经 etcd v3 JSON 网关(`POST /v3/kv/range`,不引 etcd / gRPC 客户端,本工具刻意不带)线性一致读场景节点注册;`assertZoneDown` 要求注册表里该 zone 一条注册都没有,负载集为空只作辅助条件。合服 / 撤销合服的 preflight P2、`-clear-source-hot-state`、审计 `source_scene_nodes` 同一判据;`-etcd-endpoints`(dev_tools `-MergeEtcdEndpoints`)必填、无缺省值(指向错的 etcd 会把活 zone 误判为下线)。
- **复核订正**:见第 2、3 条里的「2026-10-24 复核订正」;复核由 5 个视角独立找问题、各配一名对抗核查者,9 条成立、1 条推翻(为既有缺口,登记在残余 6)。

**Java 版**:GO-3 与 34 来源栅栏已在 Java 仓 `PARITY.md` 登记为「Java 待做」,待核对 Java 的节点号复用与 gate 踢线来源。资格围栏一族按文末节的结论不适用。其余各项是本仓内部实现,客户端契约不变。

### 13.11 2026-12-09 GO-3 再入屏障起点改取同号现任实例的连续在册起点(12-09 的部分已提交、实机生效;12-10 晚的订正已进 main、CI 通过,未冒烟)

**起因**。负责人反映:启动服务器后,进场景要试几次才进得去。查 2026-12-09 的本机日志,下面的时间按本机时区(UTC-5)写。C++ 日志行的时间戳是 UTC+8(减 13 小时),C++ 日志文件名里的时间是 UTC。
- 10:56:44,旧 scene 进程(实例 `7a700b89…`,`bin/logs/cpp_nodes/scene.20261209-141304.*.log`)写下最后一行日志。随后整机蓝屏重启(System 日志 Kernel-Power 41,BugcheckCode `0xEF`,10:58:15 开机),进程没走关机流程,玩家 `…4235` 还在线。它在交接资格里盖的章(状态 H)留在 Redis。
- 11:12 整服重启。11:12:25 新 scene 进程(实例 `6017ade5…`)按最小空号拿回 node 1;11:12:32 scene_manager 启动完。新 scene_manager 从没见过旧实例在册,所以没有它的消失记录。
- 11:13:55,玩家第一次 EnterGame。GO-3 的五条证据都成立(§13.10 第 2 条),但本副本没有消失记录,只能以这次复核为首次观察:打 INFO `reentry barrier 20s starts now`,回 17。login 把 scene_manager 的任何拒绝都推成 tip 3023(`kEnterSceneFailed`),客户端收到后回到选角。
- 11:13:55–11:14:07,两条连接上共 8 次 EnterGame 被 17 挡下。11:14:18,第三条连接的 EnterGame 赶上屏障到期(11:13:55 + 20s),按无持有者接管、铸新 epoch,11:14:19 进场。

**结论**:不是服务端代码出错,也不是数据问题。GO-3 再入屏障的起点取得太保守:scene_manager 与 scene 一起重启时,拿不到旧实例消失的时刻,只能从玩家第一次进场景算起。所以 scene 进程没走退出流程就消失时(整机宕机、断电、强杀),它名下在线的玩家在整服重启后第一次进场景,都要白等一个屏障(20s = `CppNodeDrainBudget` 15s + `ReentryBarrierClockSkewMargin` 5s),哪怕旧进程早已停了十几分钟。本地停服脚本 `tools/scripts/cpp_nodes.ps1 -Command stop` 用 `Stop-Process -Force` 强杀,同样不走退出流程,所以本地每次带着在线玩家重启都会碰到。逐步的代码流程与完整时间线见事故复盘 [incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md)。

**需求**:不降低安全性,让「旧实例早已不在、现任实例早已在册」的情形在第一次进场景时就接管。屏障本身(等旧实例排空、留出时钟余量)不能少,只是起点要取本副本手里最早、而又仍然安全的证据。

**设计**:屏障起点取下面两种证据里早的一个(`owner_replaced.go`):
- a. 本副本观察到持有实例从注册表消失的时刻(原有的:watch DELETE、同键换实例、重同步差集)。
- b. location 那个节点号的**现任实例**在本副本镜像里**连续在册**的起点,即 `nodeEntry.registeredSince`。
  - 镜像每写一条注册(watch PUT、fullSync 换镜像),如果同一个键、同一个 etcd `CreateRevision`、同一个实例 UUID,就沿用旧起点,否则记为此刻(`registrationSeenSince`,`load_reporter.go`)。
  - `CreateRevision` 是这个键这一次存在的创建修订号,键删了再建就会换,所以能认出中间断过。值更新、watch 断档后的重同步,都不会让起点变晚。
- 其余照旧:
  - 两种证据都没有时(别的 zone 走注册表直读、单测夹具),以本次复核为首次观察。
  - 已有起点而屏障未过时,不打 etcd。
  - 屏障已过时,先做 etcd 线性一致复核;复核做不成,仍回 17。
  - 屏障内资格为 F 时,交给换手门。
- 凭 b 放行之前,还要向 etcd 线性一致读证实:镜像里那一条注册此刻仍在册,而且是同一次存在(同一个节点号、同一个实例、同一个 `CreateRevision`)。证实不了就当没有 b,只按 a 判。*2026-12-10 晚补,见下面「2026-12-10 晚的订正」。*

**为什么 b 安全**。屏障要保证的是:从持有实例 H 在 etcd 里失去租约的时刻 t_gone 起,等满它的排空预算加时钟余量。a 的观察时刻不早于 t_gone,所以安全。b 同样不早于 t_gone:
1. 现任实例 R 占着节点号 N。C++ 首次注册用 `PutIfAbsent` 认领占位键 `SceneNodeService.rpc/allocated/node_type/<T>/node_id/<N>`(`etcd_manager.cpp` `RegisterNodeService`),H 的占位键还在时,R 认领不了。所以 R 注册之前,H 的占位键已经删了。占位键与服务注册键挂同一个租约、同生同灭,占位键删了就是租约已失。
2. H 失租后重注册只认领原号:`etcd_service.cpp` 在 `reRegistering` 时跳过 `selectNodeId`,用 `PutIfAbsentOrOwned` 认领原来的占位键。号已被 R 占住时 CAS 失败,走 `OnNodeIdConflictShutdown`,排空后退出。所以 R 在册期间,H 不会以任何号回来。
3. 本副本第一次看到 R 的注册,一定晚于 R 注册,也就晚于 t_gone。fullSync 记的是读完快照之后的此刻,只会更晚。

两种证据都不早于 t_gone,取早的仍不早于 t_gone,安全方向不变。屏障之外的两道防线照旧:放行后落点必铸新 epoch,H 若其实还活着,它的存盘会被 owner CAS 拒绝;TiDB 写权行对迟到的写入回 STALE_OWNER。

**逐条想过的反例**:
- 同一个键的值更新(负载、状态刷新):`CreateRevision` 与实例都不变,沿用起点。正确。
- watch 断档期间 R 失租又重注册(键删了再建):`CreateRevision` 换了,起点重记为此刻,只会更晚。
- 断档前镜像里这个键是 H,断档期间 H 被 R 顶替:实例变了,起点重记为此刻。
- 键被原地覆盖成别的实例(`CreateRevision` 不变、UUID 变):按协议不会出现(要先拿到占位键);真出现了也重记,起点只晚不早。
- `CreateRevision` 为 0(认不出):一律重记。生产上 etcd 给出的修订号恒大于 0,这条只防夹具。
- H 不在节点 N 上:第 3 条要求资格 E 等于 location 的 owner_epoch。跨节点落点必铸新 epoch,同一代 E 只可能在 location 那个节点登记,所以 H 一定在 N 上待过。
- R 就是 H(只重启了 scene_manager):资格章等于现任实例,不判顶替,与 b 无关。
- 时钟倒退:`elapsed < 0` 照旧按屏障未过处理。
- 多副本:每个副本用自己的镜像和自己的观察时刻,各自安全。
- *2026-12-10 晚补,当时漏掉的一条*:镜像停住期间,N 已经从 R 换给了 H,H 又失租。镜像里的 R 是 H 的前任,起点早于 t_gone,单凭 b 会放早。靠放行前的 etcd 证实挡住,见下面的订正。

**2026-12-10 晚的订正:凭 b 放行之前要 etcd 证实**。换到 Fable 5.2 重审 12-09 的代码时查出来的,不是实机撞出来的。

- **问题**。上面「为什么 b 安全」的三条,默认镜像里的 R 此刻仍是 N 的现任。镜像会停住:本副本够不着 etcd;fullSync 被存活集闸门压住(最长 60s,空快照时一直压);watch 静默停住要等 5 分钟一次的定期对账(§11.6、`own_zone_gone_recheck.go` 文件头)。停住期间这个号可以已经换过一轮:
  1. 镜像停在「N 由 R 占着,已在册很久」;
  2. 实际上 R 没了,新进程 H 拿到 N,玩家进了 H,资格由 H 盖章;
  3. H 失租(进程可能还活着,正在排空);
  4. 玩家回来落到这个副本:镜像里 H 不在册,R ≠ H,R 的在册起点很早,按 b 屏障已满;etcd 复核只查「H 不在册」,成立,于是立刻接管,而 H 才消失几秒。
- **后果**。镜像里的「现任」R 其实是 H 的前任,它的在册起点早于 t_gone,再入屏障被跳过。H 若还活着、正在排空,它没落盘的进度会被新 epoch 拒掉(只丢不盖)。H 已崩溃时没有后果。只有 a 的时候没有这个缺口:本副本没见过 H 就没有消失记录,从复核时刻起算。
- **为什么 12-09 没发现**。12-09 的论证只证了「R 注册晚于 H 消失」,把「镜像里的 R 是 H 的后任」当成了已知。§11.6 在 12-04 已经定了口径:镜像只能预筛,凡是据此放行接管的判定,放行前都要向 etcd 线性一致读复核。12-09 只复核了「H 不在册」,没有复核 b 自己用到的那句话。
- **修法**。凭 b 放行之前再做一次线性一致读(`incumbentRegistrationUnchanged`):读本 zone 的注册表,要求节点号 N 恰有一条注册,实例与 `CreateRevision` 都与镜像里那一条相同。
  - 证实了:照 b 放行。
  - 读到了但对不上(键没了、换了实例、删了再建、同号两条):镜像滞后。打 ERROR,请 load reporter 重同步(与日志一起限频,同一持有实例 30s 一次),当作没有 b,只按 a 判。
  - 读不到:打同一条 ERROR(带 `err`),当作没有 b,只按 a 判。
  - 「只按 a 判」就是 12-09 之前的行为:最坏多等一个屏障,不会放早。
- **为什么够**。`CreateRevision` 没变,说明这条注册键从镜像第一次看到它起没删过,它挂的租约一直活着;占位键与它挂同一个租约,且先写占位键、成功后才写注册键(`etcd_manager.cpp` `RegisterNodeService` 两段式)。所以从镜像记下的起点到这次读为止,N 一直被 R 占着,H 占 N 只可能在那之前;H 让出 N 之后回不来(上面第 2 条)。
- **代价**。只有凭 b 放行的那一次多一次读,屏障未过的重试照旧不读 etcd。这次读与本 zone 判死接管共用一份合并读(`freshOwnZoneRegistry`),读次数与人数无关。两次复核共用一个 `freshRegistryReadTimeout`(500ms)的等待期限,EnterScene 的超时预算不变。
- **没采用的做法**:
  1. 只在占位键那一次读里多看一眼「R 还占着 N」:挡不住「R 失租、H 来过又走、R 按原号重注册回来」,占位键认不出中间断过。
  2. 把占位键的 `CreateRevision` 带出来与镜像比先后:要改 GO-3 与判死释放共用的返回类型。
  3. 镜像停住时整体不信 b:没有可靠的「镜像此刻是新的」的判据。
- **改动**(未提交):
  - `owner_replaced.go`:新增 `incumbentRegistrationUnchanged`;镜像查询拆出 `knownNodeRegistration`(返回整条注册,`knownNodeRegisteredInstance` 包它一层,调用方不动);`playerLocationOwnerReplaced` 凭 b 放行前多一次证实;文件头与函数注释同步。
  - `foreign_zone_registry.go`:`fetchZoneRegistry` 读出的条目带上 `createRevision`。
  - `load_reporter.go`:只改 `nodeEntry` 的字段注释。
  - 单测 `TestPlayerLocationOwnerReplacedRegistrationEvidenceNeedsEtcdConfirmation`,8 个子用例:镜像都说「现任实例已在册三个屏障」,只变 etcd 给出的注册表与证据 a。原有两个凭 b 接管的用例给镜像条目补上修订号。

**顺带修好的一件事**:每次 fullSync 后,a 会把仍不在册的已记录实例一律改记为此刻(§13.10 第 2 条的 10-24 复核订正)。只有 a 时,每次全量重同步都会给还没回来的玩家重新压一个屏障。有了 b,只要现任实例的键没断过,重同步就不再推后起点。

**改动**(都在 `go/scene_manager/internal/logic/`):
- `load_reporter.go`:`nodeEntry` 加 `createRevision`、`registeredSince`;`applyNodeSnapshot` 与 `handleWatchEvent` 的 PUT 分支在写镜像前定起点。
- `owner_replaced.go`:
  - 新增 `registrationSeenSince`;
  - `knownNodeRegisteredInstance` 多返回在册起点;
  - `playerLocationOwnerReplaced` 的屏障起点取 a、b 早的;
  - 按 b 放行时打 INFO `holder instance is gone from etcd; node … has been registered by instance … since … in this replica's mirror, so the holder was gone before then and the reentry barrier … has elapsed`,同一持有实例 30s 最多一条;
  - 文件头注释同步。
- `enter_hosted_placement.go`:跟着改调用签名。
- 单测 `owner_replaced_test.go`:
  - `TestEnterScene_ReplacedOwnerBarrierCountsFromSuccessorRegistration`:本次日志的形态。没有消失记录,现任实例在册满一个屏障,第一次进场景就接管,复核一次,铸新 epoch。
  - `TestEnterScene_ReplacedOwnerRecentSuccessorRegistrationHoldsBarrier`:在册不满一个屏障,回 17,一个字节不改,不打 etcd。
  - `TestPlayerLocationOwnerReplacedBarrierStartsAtTheEarlierEvidence`,三种组合:
    - 被重同步后推的 a,由更早的 b 盖过;
    - 更早的 a 盖过刚开始的 b;
    - 两者都在屏障内。
  - `TestRegistryMirrorRegisteredSinceOnlySurvivesTheSameKeyIncarnation`,watch PUT 与 fullSync 两条路径:同键、同修订号、同实例沿用起点;换修订号、换实例、修订号为 0 时重记。
- 名实订正:
  - 子用例「旧实例仍挂在别的键下(失租后以新号重注册,进程还活着)」改名为「…(镜像里任何键登记着它都算在册)」。C++ 失租重注册不换号(上面第 2 点),原名写的是协议里不存在的情形。
  - `go/login/.../entergamelogic.go` `notifyEnterGameFailed` 注释里「客户端收到 3023 直接拆连接回选服」已过时,改为客户端 11-12 起的实情;§13.10 第 3 条同一句加了订正批注。

**效果**:按本次的时间线,scene 在 11:12:25 注册,scene_manager 11:12:32 起来,第一次 fullSync 就记下 R 的起点;玩家 11:13:55 进场景时,起点已过去 80 多秒,第一次就接管。整服重启后,只有在 scene_manager 起来不满 20s 时就进场景的玩家还会被挡,最多挡到它起来满 20s。

**客户端表现(不改)**:(2026-12-11 修订:客户端仍不改,但 login 现在替玩家等 15、17、18、19 这四个可重试码,同一个请求原样重发,25 秒预算内等到就进,见[事故报告](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) §7.4 与 [location-release-binding.md](location-release-binding.md) §19.9。下面两条是 12-09 当时的说法。)
- login 对 scene_manager 的任何拒绝都推 3023。客户端 2026-11-12 起,在有选角界面且连接还在时回到选角(`GameClient.cs` `onReselect`),所以 17 的「可重试」语义没有传到客户端,玩家看到的是「进不去,要再点一次」。
- 给 17 单独做「稍后自动重试」要改客户端契约,两版同批改,本次不做。本次修的是根因(白挡的屏障),修好后正常重启路径不再出现。

**残余**(都是修不了或不该在这里修的):
1. 别的 zone 的位置没有证据 b,照旧从第一次复核起算。本副本没有那个 zone 的镜像,走注册表直读,直读只拿得到此刻的注册,拿不到「从什么时候起连续在册」。要有 b,得让注册带上启动时刻,属于 C++ 注册契约变更。而跨 zone 的被顶替持有者只在跨 zone 交接中途崩溃时出现,不值得为此改契约。(2026-12-11 起这段等待由 login 替玩家等过去,玩家只觉得进场慢一些。)
2. scene_manager 起来不满一个屏障时进场景的玩家,仍会被挡到它起来满一个屏障。b 的起点不早于本副本第一次看到注册,这是安全性要求的下限。(2026-12-11 起同样由 login 替玩家等过去。)

**验证状态与交 Gemini**(2026-12-11 更新;完整记录见事故复盘 §6):(2026-12-18 更新:12-10 晚的订正已随 `81189e208` 进 main,CI 上 `go/scene_manager` 编译与全部单测通过;本包单测此后每次推送都跑,`fe2e71d89` 上全绿。没有冒烟。下面「没有运行证据」一条是 12-11 时的状态;命令以[事故报告](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) §6.3 为准。)
- **已有运行证据**:12-09 的部分(提交 `17b25fe83`)。2026-12-10 三次整服重启后,scene_manager 三次都在第一次 EnterScene 就按 b 放行(INFO 各 1 条),`code=17` 0 次;事故那一轮(旧二进制)同一份日志里是 `starts now` 1 条、`code=17` 8 次。
- **没有运行证据**:12-10 晚的订正;本包全部单测(12-10 20:31 那次在别处的调用上编译失败,之后没有重跑记录)。
- **交 Gemini**(只跑,红了保留首错原文交回;与 12-10 事故报告 §8.10 第 4 条同一组命令):
  1. 在 `go/scene_manager` 下跑 `gofmt -l ./internal/logic`,应无输出(本窗口对改动的四个文件跑过,无输出)。
  2. `go vet ./internal/logic/...`。
  3. `go test ./internal/logic/ -run 'OwnerReplaced|ReplacedOwner|RegistryMirror|ApplyNodeSnapshot' -count=1 -v`,再全量 `go test ./internal/... -count=1`。
  4. 冒烟(必须做,订正改的是放行路径):
     - 用含订正的二进制起全套服务,登录进场景,不走关机流程硬杀 scene 进程,再整服重启;
     - 等 scene_manager 起来满 20s 后进场景,应一次进去;
     - scene_manager 日志应有按 b 放行的 INFO,没有 `reentry barrier … starts now`,也没有 `etcd does not confirm that node …`;login 没有 `code=17`。
  5. 冒烟若出现 `etcd does not confirm that node …`:把这一行连同前后 20 行交回。玩家会像 12-09 之前一样被挡一个屏障,安全,但等于修复没生效。

**Java 版**:Java 仓 `PARITY.md` 的 GO-3 一行在 2026-11-27 核为「已有等价」:Java 靠 `PlayerStore` 的 owner_epoch 单调围栏与实例目录承接,没有交接资格,也没有这道再入屏障。本次只改 scene_manager 内部的屏障起点,客户端契约不变;12-10 晚的订正同样只在 scene_manager 内部,已在 `PARITY.md` 同一条里补记。已在 `PARITY.md` 顶部登记一条待核:Java 整服重启后,scene 进程非正常退出(整机宕机、强杀)时在线的玩家第一次进场景,会不会被类似的等待挡住。

## 14. 连续换场景期间的玩家消息寻址与可靠投递(2026-10-13，设计参考)

> 2026-11-12 补:本节之后的落地情况汇总在 [client-scene-request-handoff-hold.md](./client-scene-request-handoff-hold.md)。服务器发给玩家的重要消息已各有持久待办(资产通道、战斗结算发件箱、玩家收件箱),该文 §2 是逐类对照表;客户端发给 scene 的请求在换节点窗口里由 gate 的会话场景 lane 暂存并按序重投(该文 §4,已落码未编译)。本节正文是当时的设计参考,保留不改。

**范围与状态:** 本节记录用户明确提出的场景：其他玩家或服务器发来一条需要目标玩家处理的消息，但目标恰好从 A 连续迁移到 B、C。讨论的是尚未完成投递的玩家消息，不是把正在执行的函数或 RPC 回调搬到新进程。本节依据公开一手资料归纳机制，**尚未实施统一可靠投递，也不表示已选用 Orleans / Akka 或某种中间件**；既有业务的具体保证仍须按各自实现核对。

### 14.1 两件事：稳定身份寻址与未完成消息的保管

公开的成熟实现通常把它拆成两件事：**按固定的 `player_id` 寻址，以及保管尚未处理完成的重要消息。** 场景节点只是玩家当前的位置。Orleans、Akka 的位置透明路由都体现了这个思路。[Orleans 目录机制](https://dotnet.github.io/orleans/docs/implementation/grain-directory/)、[Akka 按实体身份路由](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding.html#introduction)。

这里的“通常”是对公开机制的设计归纳，不是所有大型游戏采用同一实现的证明。尤其要区分：Orleans 的目录与 Akka 的分片路由用于找到当前实例，**位置透明本身不等于持久可靠投递**。

| 职责 | 要回答的问题 | 连续换场景时的要求 |
|---|---|---|
| 玩家寻址 | 玩家 P 当前由哪个节点 / 实例、哪一代归属持有 | 位置可变，玩家身份不变；旧地址失效后重新定位 |
| 消息保管 | 事件 E 是否仍待处理、已完成还是结果未知 | 待办不能因玩家离开某个 scene 或保管进程重启而消失 |
| 业务提交 | E 是否已经生效，谁有权修改玩家状态 | 当前属主校验、持久去重、提交结果与完成确认必须衔接 |

“按玩家保存的逻辑信箱”可以由按 `player_id` 分片的一组服务和共享存储承载。消息的保管责任不依附于 A、B、C 中某个临时场景节点。负责保管的可以是业务服务的 outbox，也可以是独立投递模块；具体接缝与存储选型留待实施设计。

```mermaid
flowchart LR
    S[其他玩家或服务器] --> Q[按玩家保存的持久待办]
    Q --> D[投递器]
    R[玩家当前位置与归属代际] --> D
    D --> C[玩家当前场景]
    C -->|业务提交成功后确认| Q
```

### 14.2 A → B → C 时的重要消息投递过程

以“给玩家 P 发一份奖励，事件唯一编号为 E”为例，下面是结合公开机制提出的本项目设计参考，不是当前代码运行流程：

1. **先保存待办。** 记录玩家 P、事件 E、载荷及待处理状态。若消息由一笔数据库业务变更产生，可将业务变更与 outbox 记录放在同一事务，避免业务成功而通知未发出。事务 outbox 仍可能重复投递，接收端需要幂等处理。[AWS 事务 Outbox 模式](https://docs.aws.amazon.com/prescriptive-guidance/latest/cloud-design-patterns/transactional-outbox.html)。
2. **查当前位置再投递。** 定位到 A，但 A 收到时玩家已经离开或进入冻结交接，则返回“非当前属主 / 迁移中”，不能确认业务完成。投递器保留 E，刷新位置并退避重试。
3. **迁移期间继续保管。** B 尚未准备好，或玩家又从 B 去 C，E 仍是同一条待办。一次投递中的旧地址转发须有次数与截止时间预算；失败后重新查当前位置，不能依赖无限延长的 A → B → C 转发链。
4. **由当前属主提交。** C 准备好后校验归属与事件 E。首次处理时，在同一原子范围持久提交“奖励变更 + E 的处理结果”，随后才发业务完成确认；已处理过 E 则返回原结果。
5. **确认丢失也能重投。** C 已提交但确认包丢失时，投递器仍可能重投 E。C 或后续新属主根据持久去重记录答复，不能再次发奖。Akka 官方明确说明，消费者重启或分片重平衡后会重投未确认消息，而它们可能已被旧消费者处理。[Akka 分片可靠投递语义](https://doc.akka.io/libraries/akka-core/current/typed/reliable-delivery.html#sharding-delivery-semantics)。

连续迁移会增加处理延迟，但不应使待办随场景消失。最终完成仍以节点恢复、玩家可处理以及业务条件满足为前提；持续故障或持续迁移不能保证在固定时间内完成。超过业务期限时进入告警、查询、补偿或人工处置，重要资产操作不能因 TTL 到期就删除唯一凭据，也不能把“结果未知”当作“未执行”。

### 14.3 实施时需要明确的契约

- **事件身份与协议消息号分开。** `event_id` / `operation_id` 表示一笔业务事件，跨节点、重试与恢复时保持不变。本仓库的 `message_id` 是协议消息类型号；`ClientRequest.id` 当前用于请求 / 响应关联，均不能自动替代业务去重键。上述概念字段不是本次新增的 proto 契约。
- **收到与完成是两个确认。** “待办已被持久接收”可以给发送方受理确认；“业务已持久提交”才是完成确认。收到网络包、进入内存邮箱或仅修改内存，都不能冒充重要业务完成。Akka 将何时确认处理完成明确列为业务职责；发送方也需要持久队列才能覆盖其自身进程崩溃。[Akka 可靠投递](https://doc.akka.io/libraries/akka-core/current/typed/reliable-delivery.html#introduction)、[持久发送队列](https://doc.akka.io/libraries/akka-core/current/typed/reliable-delivery.html#durable-producer)。
- **去重与副作用共同提交。** 资产变更和已处理记录必须在同一原子范围内持久化；分开提交会留下重复发奖或漏发窗口。若副作用跨库、跨服务或涉及外部系统，必须另定义事务 outbox、幂等调用及补偿流程，不能宣称一次本地事务覆盖全部副作用。
- **归属围栏约束提交。** 定位结果包含当前节点 / 实例与归属代际，业务提交通过同一并发控制机制复核当前修改权，避免旧节点上的迟到消息继续写玩家数据。收到消息时做一次位置预检不能代替提交校验。归属围栏不替代事件去重。
- **顺序按业务声明。** 有严格先后关系的消息，需要明确同一玩家消息流的序号分配、缺口处理与消费进度；多个发送方不会天然形成全局顺序。同一分区或串行邮箱只是基础，重试与换手仍须保持顺序契约。
- **投递必须有界且可观测。** 单次投递设超时，重试采用退避并受流控约束；待办记录尝试、结果和下一次调度时间，监控积压与超期。暂时无属主时保留待办，不能忙循环，也不能因一个玩家在迁移而阻塞全部玩家。

### 14.4 消息类型与本仓库的边界

| 消息类型 | 处理口径 |
|---|---|
| 奖励、扣款、结算等持久业务指令 | 持久待办 + 固定事件身份 + 当前属主定位 + 业务去重 + 提交后完成确认 |
| 邮件、好友邀请等可离线业务 | 由对应业务服务保存权威状态；若无需修改 scene 状态，可在业务服务完成，通知当前连接并在落地 / 打开面板时查询 |
| A 地图的一次攻击、AOI 等场景时效消息 | 携带场景与有效性约束；玩家已到 C 时按契约拒绝或过期，不能盲目追到新场景执行 |

本仓库的 `client_rpc_router` 主要解决客户端消息号到 Go 业务服务的转发，本身不是上述玩家重要消息的持久信箱。现有 `player:{id}:location`、`owner_epoch` 与实例身份机制可作为定位 / 围栏的接入基础；资产通道等已有业务也有各自的待办和重投机制，但不能由此推定所有玩家消息都具备端到端可靠交付。

本节**不改变 §7 记录的跨 zone 窗口 S2C 可能丢失且不补发的现行限制**，也不把 `IMPORTANT` 标记、进场通知补发或临时内存缓冲解释为统一可靠投递。后续实施须另行定义业务范围、原子提交点、存储、保留期限与恢复策略，并核对 C++/Go 版与 Java 版；本次仅记录讨论，没有功能或客户端契约变更。

### 14.5 Orleans 目录文章的中文机制释义

[Grain directory architecture](https://dotnet.github.io/orleans/docs/implementation/grain-directory/) 可译为“Grain 目录架构”。以下是中文释义；涉及身份、生命周期和投递保证的细节同时引用关联官方文档。它主要解释稳定身份到当前实例的定位，不为 §14.1 的重要消息保管自动提供实现。

**身份、实例、承载进程分开。** Grain 是有稳定身份的逻辑业务实体，身份由“类型 + 键”组成；Activation 是它当前在内存中的实例，Silo 是承载实例的服务器进程。例如 `Player/42` 与 `Guild/42` 是两个不同实体。实例停用或换节点后，逻辑引用仍指向同一实体。[Grain 身份](https://dotnet.github.io/orleans/docs/grains/grain-identity/)、[激活生命周期](https://dotnet.github.io/orleans/docs/implementation/activation-lifecycle/)。

**放置策略与目录职责分开。** Placement 决定在哪个 Silo 创建实例，Directory 协调哪个激活地址具有权威性。默认 `LocalGrainDirectory` 按集群成员的一致性哈希环分配目录记录，各节点另有可失效的地址缓存；缓存不可用时查目录负责人，再联系实际实例。[目录架构原文](https://dotnet.github.io/orleans/docs/implementation/grain-directory/)。

下面是帮助理解的例子，不是本仓库现有节点分工：

```text
逻辑身份：Player/42
目录记录负责人：节点 A
激活实例承载者：节点 B

实例迁到 C 后：
身份仍是 Player/42，目录中的目标地址更新为 C
```

管理位置记录与运行实体可以由不同节点承担；哈希分配目录记录不等于把该玩家实例固定在哈希对应节点。

**缓存与默认一致性边界。** 实例停用、迁移或节点故障会使缓存过期，运行时通过失效和有限转发修复地址。默认目录虽然名为 Local，实际分布在集群中；成员变化期间最终一致，故障时可能短暂重复激活，之后解决冲突并停用重复实例。不能把它解释为故障瞬间也无条件保证单实例。[目录架构](https://dotnet.github.io/orleans/docs/implementation/grain-directory/)、[目录配置与一致性](https://dotnet.github.io/orleans/docs/host/grain-directory/)。

**实验目录的交接机制。** `DistributedGrainDirectory` 需要显式启用，标记为 `ORLEANSEXP003`，不是默认实现。它用成员视图编号协调范围：旧负责人封闭范围，新负责人取得并安装注册快照后开放服务；无法正常移交时，向活跃 Silo 查询注册重建目录。当前默认每个 Silo 一个分区；这是实验实现的行为，不能套到默认目录。[目录架构原文](https://dotnet.github.io/orleans/docs/implementation/grain-directory/)。

目录可按 Grain 类型替换为 Redis、关系数据库等实现；替换会增加外部服务依赖，具体一致性、清理和可用性由所选实现承担。目录的持久保存不等于业务状态或未完成请求也已保存。[目录配置](https://dotnet.github.io/orleans/docs/host/grain-directory/)。

**找到地址与准备好处理请求分开。** 激活是异步过程，初始化期间请求排队，成功后开始调度。闲置实例回收只是释放内存，业务状态能否恢复取决于完成的持久化写入。突然退出可能跳过停用回调，不能把重要保存工作全部留到对象销毁时；活迁移携带的内存状态也不能替代抗进程故障的持久化。[激活与迁移](https://dotnet.github.io/orleans/docs/implementation/activation-lifecycle/)。

**地址修复与业务重试分开。** Orleans 不会仅因调用超时就自动重新提交业务调用。超时可能表示未到达、还在排队、正在执行，或者已成功但回复丢失，结果是未知。应用自行重试可能让两次调用都执行，应使用幂等操作，或将操作 ID 与业务修改一起原子记录；目录不提供持久化的恰好一次业务执行。[调用与投递语义](https://dotnet.github.io/orleans/docs/implementation/messaging-delivery-guarantees/)。

### 14.6 Akka 集群分片文章的中文机制释义

[Cluster Sharding](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding.html#introduction) 可译为“集群分片”。Entity 是由分片系统管理的 Actor，逻辑引用按“实体类型 + 实体 ID”寻址，实体通常按需启动；Shard 把一组实体作为共同分配和交接的单位。**Shard 不是游戏地图或 scene 的同义词。**

**路由角色与首次查询。** ShardRegion 是分片路由入口，ShardCoordinator 是统一决定分片归属的集群单例。消息路径是：

```text
调用方
  → 本地 ShardRegion
  → 目标节点的 ShardRegion
  → Shard
  → Entity
```

首次遇到位置未知的分片时，本地入口向协调器查询，并暂存该分片消息；拿到位置后直接发往该位置，后续消息无需每条经过协调器。[分片工作原理](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding-concepts.html)。

**再平衡的交接顺序。** 协调器通知各入口暂存消息，停止旧节点上该分片的实体，待旧实体全部结束后确定新位置，再释放暂存消息。它不会搬运实体的内存状态；新实例需从持久存储恢复重要状态。协调器故障接管期间，已知位置仍可路由，未知位置需等待。[再平衡](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding-concepts.html#shard-rebalancing)。

**停用与缓冲。** 直接停止实体可能丢弃邮箱中的未处理消息。`Passivate` 让实体先请求停用；分片收到请求到旧实体终止期间，后来消息由分片暂存，再交给新实例。自动停用可释放闲置实体内存；这些缓冲不构成持久消息存储。[停用机制](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding.html#passivation)。

**三类状态分开。** 分片当前位置的 State Store 默认用 `ddata` 在集群内复制、不落盘，全部节点停止后可以丢弃。Remember Entities 默认关闭，它另存需要重建的实体身份集合，开启后可用 `ddata` 落盘或 `eventsourced` 保存清单，同时关闭自动停用；业务状态仍需单独持久化，它不保存未处理命令。[分片状态](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding.html#sharding-state)、[默认协调器状态](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding.html#distributed-data-mode)、[记住实体](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding.html#remembering-entities)。

**单实例与顺序的边界。** 错误的故障摘除策略可能在网络分区后形成多个集群，各自启动相同实体。[原文故障警告](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding.html#introduction)。同一发送者经同一 ShardRegion 发给同一实体的消息保持发送顺序，但默认仍是尽力而为、至多一次，并受缓冲容量限制；多个发送者不因此获得全局顺序。[分片消息顺序](https://doc.akka.io/libraries/akka-core/current/typed/cluster-sharding-concepts.html#message-ordering)、[普通消息投递保证](https://doc.akka.io/libraries/akka-core/current/general/message-delivery-reliability.html#the-general-rules)。

### 14.7 可靠投递与业务持久化的区别

Akka 的 Reliable Delivery 是另加的处理确认协议：业务处理完才确认，不能只确认网络收到或进入邮箱。控制器协作完成重发、去重和流量控制；未确认消息默认只在生产者内存，生产者崩溃仍会丢失。`DurableProducerQueue` 能让已持久保存的未确认消息在恢复时重投，但可能重复执行业务，仍须幂等。**当前官方页将该模块标为 `may change`，并说明暂不推荐生产使用；这里记录机制，不把它当作已选定的生产方案。** [可靠投递](https://doc.akka.io/libraries/akka-core/current/typed/reliable-delivery.html#introduction)、[持久生产者](https://doc.akka.io/libraries/akka-core/current/typed/reliable-delivery.html#durable-producer)。

业务状态持久化也不能自动保证后续消息送达。Akka Event Sourcing 可以恢复已保存事件对应的业务状态，但保存成功后通过 `thenRun` 执行的副作用不会仅因事件恢复而重跑；保存成功与通知发出之间仍可能发生崩溃。[持久化与副作用保证](https://doc.akka.io/libraries/akka-core/current/typed/persistence.html#side-effects-ordering-and-guarantees)。

结合上述机制，§14 的职责划分是本项目设计推导：

| 要回答的问题 | 对应职责 |
|---|---|
| 消息属于哪个玩家 | 稳定的 `player_id` |
| 玩家现在由谁执行 | 当前实例位置与路由 |
| 哪些重要命令还没有完成 | 持久待办记录与恢复调度 |
| 重发后如何避免重复发奖 | 固定业务操作 ID、幂等与原子提交 |

例如，给玩家 42 发奖励，操作 ID 为 R123。玩家从 B 换到 C，只影响投递位置；R123 是否待处理、是否已发过奖励，由独立持久记录判定。完成确认应表示奖励已按业务契约提交。此处 R123 对应 §14.3 的业务 `operation_id`，不是协议消息类型号。

两篇路由文章支持“按稳定身份定位当前实例”；重要消息保存到业务完成还需要独立的持久保管、确认、重试和幂等机制。本文记录的是职责与保证边界，不意味着当前 C++/Go 版或 Java 版已实现统一可靠消息投递。

## 15. 跨 zone 完整节点与数据流程（2026-10-20，源码核对）

本节按当前 C++/Go 工作区源码与配置记录，示例为 **home_zone=1 的玩家从 zone 1 去 zone 2 游玩**，采用正常本地启动与 K8s 默认的 `GATE_CLIENT_RPC_ROUTER=1` 路由模式。图中的“池”表示可部署多个服务副本，不代表已经完成对应规模的联机或容量验收。直接启动 Gate 且未设该变量时仍可能走保留的直连 Go 服务模式，见 [client-rpc-router.md](client-rpc-router.md) D34 修订。

本节只保存流程说明，不修改业务代码、协议或运行环境；本次未构建、未启动服务、未做真实跨区或 Mermaid 渲染验收。独立 Java 版未在本节重新核对，不据此宣称两版实现相同。

### 15.1 四类数据各自回答什么问题

| 数据 | 从 zone 1 到 zone 2 后 | 权威维护方 |
|---|---|---|
| 当前 Gate 与会话 | 新 Gate、新会话版本与登录代次 | `player_locator` 的会话记录 |
| 当前 Scene 位置 | zone 2 的目标 Scene；交接中先有一个等待落点 | `scene_manager` 的 `player:{<id>}:location` |
| 逻辑归属 `home_zone` | 仍为 1，游玩传送不改归属 | `data_service` 的玩家目录 |
| 存储落点 `placement` | 保持现有落点；没有显式记录时通常是 `zone_1_db` | 目录维护落点，`go/db` 在处理任务时按当前记录选库 |

`player_locator` 管 Gate 会话；SceneManager 管 Scene 位置。前者历史 `SetLocation` 接口已经停用，不能把它的历史位置键当成当前场景路由真源。

Scene 运行时仍以本进程 ECS 为当前执行状态。存盘只序列化需持久保存的组件；Redis 保存玩家快照、存盘待办与部分路由状态，不是整个 Scene/ECS 的镜像，AOI、连接、定时器等运行态不整体落入玩家档案。普通玩家快照的存盘链不经 `data_service.SavePlayerData` 中转。

### 15.2 参与节点总图

实线为正常路径，虚线为条件冷读、持久补投、旧连接清理或服务发现。Redis 框表示相关逻辑用途，当前部署可以共用同一物理实例；它不表示这些跨键原子协议已经支持 Redis Cluster。

```mermaid
flowchart TB
    C["同一个客户端<br/>从旧 Gate 换到新 Gate"]

    subgraph Z1["源区 zone 1"]
        G1["Gate 1"]
        S1["Scene 1<br/>原玩家 ECS 实体"]
        L1["Login 1<br/>旧连接清理"]
    end

    subgraph Z2["目标区 zone 2"]
        G2["Gate 2"]
        S2["Scene 2<br/>重建玩家 ECS 实体"]
        L2["Login 2<br/>重登与数据预加载"]
    end

    subgraph CTRL["共享控制服务：均可多副本"]
        RT["client_rpc_router<br/>按 Gate 的 zone 选择 Login"]
        SM["SceneManager<br/>选择 Gate / Scene，提交位置与归属代次"]
        PL["player_locator<br/>当前 Gate、会话版本、租约"]
        DS["data_service<br/>home_zone / placement 目录"]
    end

    subgraph STORE["共享数据与消息基础设施"]
        R[("共享 Redis<br/>玩家快照、会话、位置、目录<br/>owner_epoch、交接屏障、存盘待办")]
        KC["Kafka 节点命令<br/>Redirect / BindSession / RoutePlayer"]
        KW["Kafka：db_task_zone_1<br/>玩家存盘写任务"]
        KR["Kafka：db_task_zone_2<br/>目标 Login 的冷读任务"]
        DB1["go/db：zone 1 副本池<br/>处理归属区的存盘"]
        DB2["go/db：zone 2 副本池<br/>处理目标区登录冷读"]
        SQL[("玩家 SQL 存储落点<br/>无显式 placement 时为 zone_1_db<br/>player_database + player_database_1")]
        E["etcd 集群<br/>服务注册与发现"]
    end

    C <-->|"原 TCP 连接"| G1
    C <-->|"新 TCP 连接"| G2
    G1 <-->|"muduo TCP RPC"| S1
    G2 <-->|"muduo TCP RPC"| S2

    G2 -->|"Login / EnterGame"| RT
    RT -->|"选择 zone 2 Login"| L2
    G1 -.->|"旧连接断开通知"| RT
    RT -.->|"选择 zone 1 Login"| L1
    L1 -.->|"条件清理旧会话"| PL

    L2 -->|"查询、提交新会话"| PL
    L2 -->|"EnterScene"| SM
    S1 -->|"请求跨区交接"| SM
    SM -->|"查询 home_zone"| DS
    DS -->|"归属及存储目录"| R
    PL -->|"会话原子更新"| R
    SM -->|"位置与 epoch 原子提交、校验 handoff"| R

    S1 -->|"源快照与持久存盘意图"| R
    R -->|"目标快照加载"| S2
    S2 -->|"后续快照与存盘意图"| R
    S1 -->|"两表写任务"| KW
    S2 -->|"仍按 home_zone=1 写"| KW
    KW --> DB1
    DB1 -->|"查询当前 placement 后写库"| SQL
    DB1 -->|"两表 SQL ACK、缓存更新"| R
    R -.->|"待办认领与持久补投"| DB1
    DB1 -.->|"重投原任务"| KW

    L2 -->|"检查父快照及存盘屏障"| R
    L2 -.->|"缓存缺失时读两表"| KR
    KR -.-> DB2
    DB2 -.->|"按 placement 读原存储库"| SQL
    DB2 -.->|"缓存及任务结果，供 Login 重建父快照"| R

    SM -->|"Redirect / RoutePlayer"| KC
    L2 -->|"BindSession"| KC
    KC --> G1
    KC --> G2

    E -.->|"发现服务实例"| RT
    E -.->|"发现各区节点"| SM
```

- 图中两条客户端 TCP 连接表示切换前后，只有短暂的新旧连接重叠，不表示玩家长期同时在两个区执行。
- 三个 Kafka 框是同一 Kafka 基础设施上的不同 topic 用途，不是三套独立 Kafka 集群；topic 世代与共享分区命令寻址以部署配置为准。
- Java Gateway 用于首次 HTTP 认证、选服和 Gate 分配；这次游戏内跨区由重定向通知提供目标 Gate 地址和票据，不重新进行 HTTP 选服。
- etcd 负责各服务的注册发现，图中仅画 Router 与 SceneManager 两条代表线，其他节点的注册发现连接省略。普通跨区传送不调用 match / battle；战斗中禁止传送等准入规则见 CZ-6。

### 15.3 源端保存、SQL 屏障与改派

C++ 源端在冻结快照取得成功的存盘结论后，由一条 Scene 协程发布本代 Redis 交接标记，再等待本次带关联号的 EnterScene。发布前沿用冻结晚发闸。只有标记明确写成，才复核原实体、冻结代次、原资格与当前 Gate 会话并提交进场。未接纳与结果未知仍分别走原撤销和取证规则。冻结看门狗、退出优先与新旧回包认领继续由交接状态机裁决。现行 TiDB 直接存盘步骤见 [直接存盘设计 §6](player-save-direct-commit.md#6-等待点替换)。

疏散改派仍在销毁实体前登记票据和确认条目。写标记的一次尝试在 Scene 协程里顺序等待条件写与 EnterScene 的回包。标记结局只供日志，是否放行仍由 SceneManager 裁决。独立确认表继续处理超时、晚路由、核实和踢线。正常排空期间两条协程可继续推进。最终拆除时取消本地等待，已接纳的 Redis 命令仍由原回包归还在途计数。

以下为成功主路径。SceneManager 的只读预检先于目标 Gate 准备；**先选 Gate 并签票据，再 CAS 提交等待落点，最后向 Kafka 投递重定向并等待 broker ACK**。准备票据不是位置提交点，更不是客户端已经换区。

```mermaid
sequenceDiagram
    autonumber
    participant S1 as Scene 1
    participant R as 共享 Redis
    participant K as Kafka
    participant DB as go/db zone 1
    participant SQL as 玩家存储库
    participant SM as SceneManager
    participant C as 客户端

    Note over S1: 客户端经 Gate 1 发来 TravelToZone(2)
    S1->>S1: 校验传送条件，冻结输入，打包持久组件
    S1->>R: 原子校验旧 owner_epoch<br/>写父快照、pending 版本、两表补投意图
    R-->>S1: 快照提交回调
    S1->>K: 两条 DBTask，同一玩家 ID<br/>同一 owner_epoch / save_seq
    K->>DB: 消费 db_task_zone_1

    loop 两张表分别执行，各自一个事务
        DB->>R: 查询当前 home_zone / placement
        DB->>SQL: 行锁与版本条件写
        SQL-->>DB: 本表事务提交结果
        DB->>R: 复核存储落点，发布本表 SQL ACK
    end

    S1->>R: 检查两表 ACK 是否都等于 pending
    Note over S1,R: 未齐则等待；齐备且仍持有旧 epoch 才写 handoff
    R-->>S1: handoff 标记发布成功
    S1->>SM: EnterScene，目标 zone=2
    SM->>SM: 预检目标地图、归属与 handoff<br/>选择 Gate 2，准备目标票据
    SM->>R: 原子复核旧位置、epoch、handoff<br/>提交目标区等待落点，推进 epoch
    SM->>K: 向 Gate 1 投递 RedirectToGate，等 broker ACK
    K-->>SM: broker 确认命令投递

    par 源端收尾
        SM-->>S1: 重定向已受理
        S1->>S1: 收尾旧实体，不再作为有效写入者
    and 客户端收到通知
        K-->>C: 经 Gate 1 推送 Gate 2 地址与票据
    end
```

两张 SQL 表是两条独立 DBTask、两个独立事务，没有跨双表事务。`player:{<id>}:save_barrier` 的 `pending` 与两个表名 ACK 必须精确同版，才可发布 handoff。仅 Redis 保存成功、任务进入本地生产队列或 Kafka broker ACK 均不能代替 SQL ACK。

持久 outbox 与父快照、pending 同次提交；源进程在 Redis 提交后、Kafka 投递前崩溃时，`go/db` 的补投器可认领待办并重投原始任务。只有双表 SQL ACK 齐备才清补投意图；broker ACK 不清原意图。SQL 的 `(owner_epoch, save_seq)` 围栏防止旧属主或旧快照覆盖更新版本，重复投递仍按幂等路径处理。

跨区位置先写成目标 zone 的等待落点（`scene_id=0`、`node_id` 空），不表示目标 Scene 已加载。源端成功回包与客户端接收重定向异步发生；源实体收尾不以目标客户端已经落地为前提。实际源端收尾和应答丢失核实仍遵循 §12、§13 的代际与冻结预算。

### 15.4 目标端换连接、预加载与入场

```mermaid
sequenceDiagram
    autonumber
    participant C as 客户端
    participant G2 as Gate 2
    participant RT as RPC Router
    participant L2 as Login 2
    participant R as 共享 Redis
    participant PL as player_locator
    participant SM as SceneManager
    participant S2 as Scene 2

    C->>G2: 建立新 TCP，成功后关闭旧连接
    C->>G2: 提交重定向票据
    G2->>G2: 验签、核对目标 Gate 并保存票据身份

    C->>G2: Login，使用现有认证信息
    G2->>RT: 转发，携带 Gate 所在 zone=2
    RT->>L2: 选择 zone 2 的 Login 实例
    L2->>R: 建立新连接的登录态
    L2-->>C: 经 Router、Gate 返回登录结果

    C->>G2: EnterGame，沿用原角色
    G2->>RT: 转发 EnterGame
    RT->>L2: EnterGame
    L2->>L2: 校验持票玩家与角色归属，取得玩家锁
    L2->>R: 先检查玩家父快照及存盘屏障

    opt 父快照缺失，需要冷读
        Note over L2,R: 经 Kafka db_task_zone_2 → go/db zone 2<br/>按 placement 读原 SQL 库，再重建父快照
    end

    L2->>PL: 查询旧会话，决定首次登录 / 重连 / 替换登录
    L2->>PL: 原子提交新 Gate、新会话版本与登录代次
    PL->>R: 更新会话、租约和 Gate 索引
    Note over L2,PL: 重连与替换登录是分支，不是连续执行<br/>旧连接的迟到清理不能覆盖新会话

    L2-->>G2: 经 Kafka 发送 BindSession
    L2->>SM: EnterScene，票据指定 zone=2
    SM->>SM: 查询 home_zone，选择 Scene 2
    SM->>R: 原子提交正式 Scene 位置与 owner_epoch
    SM-->>G2: 经 Kafka 发送 RoutePlayer
    Note over G2: BindSession 与 RoutePlayer 可任意先到<br/>汇齐后才派发入场

    G2->>S2: muduo RPC 入场<br/>携带 home_zone、owner_epoch、登录代次
    S2->>R: 读取已准备好的 PlayerAllData
    R-->>S2: 玩家持久化快照
    S2->>S2: 创建 ECS 实体，恢复组件与派生运行状态
    S2-->>G2: NotifyEnterScene
    G2-->>C: 通知真正入场，恢复操作
```

目标 Gate 本地完成票据验签，持票玩家与实际 `EnterGame.player_id` 的一致性由 Login 的入场校验最终复核。客户端收到 `EnterGame` 无错应答只表示请求已受理，不等于已抵达；真正抵达看目标 Scene 的入场通知。

预加载必须早于 locator 会话提交和 `SceneManager.EnterScene`。父快照缺失时不能直接把旧子缓存拼成最新档案；冷读与父快照重建受 SQL 提交屏障约束。目标区的读取任务发到目标 Login 所在区 topic，但 `go/db` 仍按玩家的当前 placement / home_zone 选原存储库，不因读任务来自 zone 2 就读 `zone_2_db`。

同账号断线租约内的 `Reconnect`、旧会话在线时的 `ReplaceLogin`、没有旧会话的首次登录为互斥分支；替换登录先提交新会话，再清理或踢旧连接。两个 Kafka 控制事件可以乱序到达，Gate 汇齐 `BindSession` 与 `RoutePlayer` 后才经 muduo 派发 Scene 入场；不是 SceneManager 直接调用目标 Scene 加载玩家。

### 15.5 抵达后的存盘与失败边界

#### 15.5.1 zone 2 Scene 正常存盘的完整时序

玩家已经在 zone 2 落地，`home_zone` 仍为 1。触发一次需要实际写入的存盘后，目标 Scene 自行走下面的链路；不需要源 Scene、Gate、Login、SceneManager 或 player_locator 参与本次存盘。图中“共享 Redis”与“mapping Redis”区分用途，当前可以指向同一物理实例。

```mermaid
sequenceDiagram
    autonumber
    participant S2 as zone 2 Scene
    participant R as 共享 Redis
    participant K as Kafka db_task_zone_1
    participant DB as go/db zone 1 副本池
    participant M as mapping Redis
    participant SQL as 配置指定的 MySQL / TiDB

    Note over S2: 玩家在本 Scene 的 ECS 中继续游玩<br/>本次确实需要存盘，home_zone=1
    S2->>S2: 打包持久组件，发 save_seq<br/>两表 DBTask 携带同一 owner_epoch / save_seq
    S2->>R: Lua 校验当前 owner_epoch<br/>原子写父快照、pending、完整两表补投意图
    R-->>S2: 快照提交回调
    S2->>K: 两条原始 DBTask，key=player_id<br/>topic 按 home_zone=1 选择
    K->>DB: 同消费组分配分区并消费

    par 存盘消费者逐表处理
        loop player_database 与 player_database_1 各自处理
            DB->>DB: 排序租约与版本守卫<br/>粒度为 topic + player_id + msgType
            DB->>M: 直接读取当前 player:placement 与 player:zone<br/>默认一次 MGET，不调用 data_service RPC
            M-->>DB: 当前 placement 记录与 home_zone
            DB->>DB: 选择 storage_id 对应的连接池和数据库名<br/>有稳定 placement 用落点；本例无落点则用 zone_1_db
            DB->>SQL: 在选定 schema 内执行本表事务<br/>行锁与 owner_epoch / save_seq 条件写
            SQL-->>DB: 本表 SQL 提交结果
            DB->>M: SQL 之后重新读取并复核存储落点
            M-->>DB: 落点稳定且允许发布
            DB->>R: 核租约并发布本表缓存、SQL ACK
            DB->>R: 发布成功后推进已应用游标与 epoch
            DB-->>K: 登记本条完成，按连续位点确认
        end
    and 独立的持久补投后台
        DB->>R: 扫描、认领存盘待办并检查当前版本
        alt 两表 ACK 都等于 pending
            R-->>DB: 原子清理对应补投意图与待办索引
        else ACK 未齐且满足补投时间与预算
            R-->>DB: 原始两表 DBTask 字节与原目标 topic
            DB->>K: 退避重投，保留原任务身份
        end
    end

    Note over R,DB: 清理只依赖双表 ACK 同版，不以游标或 Kafka 位点推进为前提<br/>broker ACK 不清唯一意图，重复写由 SQL 围栏与游标判定处理
    Note over S2,R: Scene 的 Redis 保存回调与 SQL 完成是两个时刻<br/>日常游玩不逐次经 SceneManager 改派
```

图中的循环是两张表各自处理的成功路径，不表示跨两张表的事务。Kafka 位点的实际提交还受同分区前序任务和 claim 的连续确认约束，不以某一张表的 ACK 解释为整份玩家快照已经完成。

补投器是独立后台，双 ACK 齐备后即可清意图，不要求等待已应用游标或 Kafka 位点推进；不能从图中推出它们之间存在额外提交屏障。补投分支属于尚未完成的欠账处理，与双 ACK 齐备后清意图互斥，不表示正常完成后还会主动重投。归属失效、落点冻结/变化或 SQL 失败时，按现有拒绝、延后或隔离语义处理，不凭这张成功图跳过错误分支；完整落库和补投契约见 [db-write-fencing-mysql.md](db-write-fencing-mysql.md) 与 [db-task-delivery-and-retention.md](db-task-delivery-and-retention.md)。

#### 15.5.2 go/db、data_service 与 TiDB 的职责

**当前普通存盘路径不是“go/db 调 data_service，再由 data_service 解析 TiDB 的 home_zone”。** `home_zone` 与 `placement` 是本项目的业务目录；TiDB / MySQL 执行已经选好 schema 的 SQL，不负责解释玩家应属于哪个 zone。

| 环节 | 当前执行方与数据来源 |
|---|---|
| Scene 选择存盘 topic | Scene 使用入场路由携带的 `PlayerHomeZoneComp`；本例人在 zone 2，仍发 `db_task_zone_1` |
| 维护 home_zone / placement 目录 | `data_service` 和受控的合服/搬库工具维护；不是每次存盘重新登记 |
| go/db 查询目录 | `placementRouter.lookup` 直接用 `PlacementRedis` 读取 mapping Redis 的两把键，不构造 data_service RPC |
| 选择实际 SQL 库 | `go/db` 解析记录，由 `placement.StoreDBName(storage_id)` 派生库名，`StoreRegistry` 提供该库独立连接池 |
| 数据库连接到哪里 | 由 `go/db` 的 `ServerConfig.Database.Hosts` 等配置决定；`OpenPlacementStore` 替换 DSN 的数据库名，不按玩家改数据库机器 |
| SQL 提交后 | go/db 再读目录，复核选库记录未变且写入仍可发布，再发布缓存/ACK 与游标；变化则不冒充当前真源已完成 |

本次核对的配置为 `data_service.RouteStore.Mode=redis`、`go/db.Placement.Required=false`、`go/db.Placement.RequireRouteReady=false`。因此正常选库时，有合法稳定落点就用它，没有落点但有 `home_zone=1` 就用 `zone_1_db`。显式配置 `Required=true` 时缺落点会拒绝，不能把这个回落说成所有模式都适用；畸形记录也不能当作缺席。

如果显式启用 `db_first`，目录真源与恢复机制会变化，但读副本的 `PlacementRedis` 仍要与 data_service 的 mapping Redis 对齐。启用 `RequireRouteReady` 后，go/db 使用就绪读闸验证副本身份，不会因不可信就悄悄改成调用 data_service 解释 home_zone。该模式的部署、就绪与维护前提见 [player-route-mapping-durability-proposal.md](player-route-mapping-durability-proposal.md)，不能由本例推定实际环境已经启用。

跨区不复制玩家 SQL 行到 zone 2，也不经 SceneManager / data_service 转运整份玩家数据。源 Scene 退出后，目标 Scene 的日常存盘不再依赖源 Scene。TiDB 的使用与实际部署状态另见 [global-data-layer-tidb-decision.md](global-data-layer-tidb-decision.md)；这里的 SQL 节点兼指配置所连接的 MySQL 或 TiDB，不是实际集群运行状态声明。

#### 15.5.3 失败边界

| 时刻 | 不能越过的边界 |
|---|---|
| 快照、SQL ACK 或 handoff 条件未齐 | 不凭 Redis 快照或 Kafka ACK 宣称交接成功；按现有冻结预算与失败收尾处理 |
| SceneManager 已提交等待落点，但重定向投递失败 | 条件回滚位置，epoch 保持单调；不能无条件改回旧位置或降低 epoch |
| 重定向已受理，目标连接、重登或入场失败 | 不能宣称已抵达，也不能假定源实体仍可继续游玩；按现有失败提示、断线及后续重登恢复路径处理 |
| 旧 Scene / 旧 Gate 的迟到保存与清理 | 继续受 owner_epoch、存盘版本、会话版本及实例身份约束，不能覆盖新属主状态 |

本节的成功图不代替 §7、§12、§13 的故障与消息丢失限制，也不证明在途每一条 S2C 都可靠送达。

### 15.6 多副本与尚存的扩展边界

| 服务 | 已有多副本机制 | 当前边界 |
|---|---|---|
| SceneManager | 各副本并行接 RPC；共享 Redis 上去重、位置与 epoch/handoff CAS | 均衡、补频道、回收、伸缩等后台工作由 Redis 锁选出的一个 leader 执行，各副本仍发现全服节点 |
| player_locator | 各副本共享会话；整字节 CAS 原子更新版本、租约与索引；租约任务以 token 认领 | 死 Gate 会话对账仍为一个 leader；会话 Redis 与跨键 Lua 尚未完成 Cluster 同槽改造 |
| data_service | 全局服务发现池；Redis 目录登记原子化；SQL 号段发放有锁与版本控制；审计按 Kafka 分区分工 | 当前 `RouteStore.Mode=redis`，SQL 真源及就绪闸不是默认启用；启用 SQL 对账后的后台仍有一个 leader，审计并行度受 topic 分区数限制 |
| go/db | 同消费组分担分区；排序锁按 `topic + player_id + msgType`；SQL 围栏、游标、按实例租约与持久补投处理重复和故障 | 正常消费并行度受分区数限制；当前 `RetryRouting=shared`，不能把已实现的 owner 重试模式说成默认启用；Redis 与 SQL 仍决定最终吞吐 |

增加服务副本能分担 RPC 或分区任务，不等于共享存储及后台单 leader 同时线性扩容。核心 Redis 的“单元化 + 单元内按玩家分片 Cluster”仍属后续实施路线；不能把当前共享 Redis 图当成已经完成分片部署，见 [shared-redis-split-by-purpose.md](shared-redis-split-by-purpose.md) §20。K8s 模板副本数也不等于本机或实际集群此刻的运行副本数。

### 15.7 源码核对入口

以下使用路径与符号定位，避免把会漂移的行号当成长期契约：

| 入口 | 核对内容 |
|---|---|
| [player_lifecycle.cpp](../../cpp/libs/services/scene/player/system/player_lifecycle.cpp)：`SavePlayerToRedisImpl`、`BeginTravelHandoff` | 持久组件序列化、按 home_zone 选 topic、原始两表任务、SQL 交接屏障 |
| [handoff_sql_barrier.h](../../cpp/libs/services/scene/player/system/handoff_sql_barrier.h)：`kPublishMarkLua` | 两表 ACK 与 pending 同版、旧 owner 复核后才写 handoff。*2026-12-07：已随存盘直提改为 `kPublishMarkDirectLua`，调用方在最终存盘明确成功之后才发，脚本不再比 ACK（player-save-direct-commit.md §6）* |
| [enterscenelogic.go](../../go/scene_manager/internal/logic/enterscenelogic.go)：`handleCrossZoneRedirect` | Gate 票据准备 → 等待落点 CAS → Kafka ACK → 应答及条件回滚 |
| [changesceneutil.go](../../go/scene_manager/internal/logic/changesceneutil.go)：`placePlayerLocation` | location、owner_epoch、handoff 的原子提交 |
| [entergamelogic.go](../../go/login/internal/logic/clientplayerlogin/entergamelogic.go)：`EnterGame`、`applyLoadedPlayerSession` | 目标预加载、会话分支、BindSession、EnterScene 的顺序 |
| [ensure_player_all_data_async.go](../../go/login/internal/logic/pkg/dataloader/ensure_player_all_data_async.go)：`EnsurePlayerAllDataInRedisAsync` | 父快照快路径与受屏障约束的冷加载 |
| [scene_entry_dispatch.cpp](../../cpp/nodes/gate/handler/event/scene_entry_dispatch.cpp)；[scene_handler.cpp](../../cpp/nodes/scene/handler/rpc/scene_handler.cpp) | Gate 汇齐绑定/路由后转入场，Scene 从 Redis 异步加载 |
| [placement_route.go](../../go/db/internal/kafka/placement_route.go)；[player_cache_publish.go](../../go/db/internal/kafka/player_cache_publish.go) | 处理时选库、SQL 后复核与单表 ACK |
| [db/internal/svc/servicecontext.go](../../go/db/internal/svc/servicecontext.go)：`PlacementRedis`；[store_registry.go](../../go/db/internal/logic/pkg/proto_sql/store_registry.go)：`OpenPlacementStore`；[placement.go](../../go/shared/placement/placement.go)：`StoreDBName` | go/db 直接读取目录 Redis、按库名选择连接池；不是逐笔调用 data_service 解析 home_zone |
| [saveoutbox/scripts.go](../../go/db/internal/saveoutbox/scripts.go)；[saveoutbox/replay.go](../../go/db/internal/saveoutbox/replay.go) | 持久待办认领、原任务补投、双 ACK 后清理 |
| [data_service_role_and_scope.md](data_service_role_and_scope.md)；[player-locator-gate-session-index.md](player-locator-gate-session-index.md) | 目录、玩家存档链与会话索引的职责边界 |


### 2026-10-23 同 owner 迟到交接标记：登记与撤资格合同

本节修订旧“DEL 已完成便可解冻、标记 TTL 到期可销账”的假设。原本机两个独立 Redis 连接已确定复现：撤标记先完成，旧 `SET` 随后抵达，在同 owner 下重新造出可用凭证；原红按原件保留。下面是当前源码合同，尚须当前源编译、金样与真 Redis 重验，不把历史 C++ / Unity 结果说成修后绿。

- `save_barrier.handoff_fence` 是不设 TTL 的单字段（*2026-12-07 补注：现为独立 hash `player:{<pid>}:handoff_fence` 的同名字段，见 [玩家域 Redis Cluster](redis-player-store-cluster.md) §5 键表*）：`E|S|N|A|K|T`。E 为原 owner_epoch，S 为原 scene instance，N 为本次 SQL 确认的入场 generation，A 为本次加载固定随机令牌，K 为 H（持有）/F（冻结发布）/R（撤销），T 为转换令牌。E/N 用规范 uint64 十进制字节比较，不转 Lua number。
- 新加载与已有实体复用均在 `RoleAdmissionSystem` 原 SQL 确认之后、`Activate` 之前登记。资格来自原 `PlayerEnterContext`，不从实时 confirmed identity 给旧请求补世代或会话。每次异步边界复核原 weak state、generation、Seal/Close 与原 15 秒截止；首次读到的 prior 与候选 A/T 在有限重试中固定。
- Lua 登记同时核原 owner 和 prior。相同 E 只允许同 S 的更大 N；相同 N 仅完全相同原 H 幂等。旧加载即使迟到读到新 prior 也因 N 下限被拒。相同 E 的新 instance 不得自行接任，须由 SceneManager 的正式归属推进证明；当前同物理节点判断不含 instance，此处拒绝可能损害可用性，但不能为放行而放宽资格。
- 登记成功原子清继承标记，后续 A2 仅确认原 H，不再次删除。发布在同一 Lua 中核双 SQL ACK、CAS 原 H→本轮 F、写原 E:t 标记（*2026-12-07 补注：双 SQL ACK 已随旧存盘路径删除，发布脚本改名 `kPublishMarkDirectLua`、由 `PublishAndEnterTravel` 发出；前置条件改为冻结快照存盘明确提交（go/db Save 回 COMMITTED / EQUAL，[player-save-direct-commit.md](player-save-direct-commit.md) §6），脚本只核 owner_epoch、CAS 原 H→本轮 F、写标记*）。A1、疏散、弃载和改派补写只消费实体/原记录缓存的资格（*2026-12-07：弃载补写已退役，见「2026-12-07 A2′ 结果码收口与 M7 退役」节*）；实体和原记录都缺席的 session-ended 分支拒绝补发，不按刚读取的 owner 造权。*（同日评审后修订：一律拒发会让"持有节点活着而不持有"的 location 永远删不掉 —— location-release-binding.md §15 起等待超时不再授权删除。session-ended 分支改为读本进程实例在原 E 下登记的 fence 原件、重核仍完全不持有后以该原件 CAS；仍不按读到的 owner 造权，见下一节写入口对照表与 location-release-binding.md §3.3。）*
- 中止即使尚无标记也先撤资格。原 H 或本轮 F 转换至发出前固定的新 H/R，确认后才解冻；迟到旧 SET 因 token CAS 被拒。在线组件未获确认持续冻结，原硬上限仍可按既有不存盘销毁规则收尾，不把 TTL 或重试表到期当成确认。
- 每个转换候选必须在发送前缓存。已提交丢回包时只重放同一 H/R、目标 E 和 location 原字节；不能临时生成另一个令牌后误判已被取代。回调核原 entity/holder/冻结代次，旧回包不摘新实体组件。
- B4/B5 先撤成原 R 再复核原 owner/location 整字节。B5 仍须原回执、同节点落点及 E+2 交叉成立；只有 CAS 原 R→固定新 H 成功，才在同一回调先提升缓存 epoch、后解冻并强制保存。任何失败保持冻结，不凭当前读值采纳新归属。
- 恢复工具保留原四持久字段的全部校验，并保留/轮换第五字段的永久 R。已知 floor 保 E/S/N/A，每次恢复换 T；原字段缺席也写 `E||0|000…000|R|T`，它是未知 admission 的墓碑，不能作为某个活 holder。相同 E 不得从该墓碑重新登记；必须先满足原维护流程的写者停止、回调排空、Kafka/补投审计，再由正式归属推进恢复服务。维护标记本身不是业务写者的技术停写闸。

回归入口：`RoleAdmissionTest.*` 原 ctx/迟到 HGET；`HandoffFenceCodec.*`；`CurrencyTest.*HandoffQualification*` 的真 Redis CAS；Go SceneManager 跨语言金样及 `go/db/internal/barrierrestore` 的完整恢复/世代/真库用例。原四字段精确断言保留并新增合法 R、每次轮换和 missing-prior 反证；新实际结果到位前保持未验证。

### 2026-10-23 r2-lc#1 / r2-lc#2：迟到标记写的写入口对照（围栏令牌）

第二轮审计 r2-lc#1、r2-lc#2（[data-overwrite-rollback-audit-r2-20261019.md](data-overwrite-rollback-audit-r2-20261019.md) §3.6）的共同根因：zone Redis 存活探测（`RedisManager::DropUnresponsive`，PING 15s 无应答）摘下旧连接、`redisAsyncFree` 正常 close 之后，内核仍在重传旧连接上未确认的 EVAL，它可能晚于重连后新连接上的命令执行。"同连接 FIFO"只在一条连接内成立，跨"摘连接前 / 重连后"两条连接不成立；经四层代理或 Sentinel 也一样。所以标记写的防迟到必须在 Redis 端用围栏令牌原子判定，不能靠连接顺序、墙钟或"通常不会迟到"。

采用上一节的 `save_barrier.handoff_fence`（*2026-12-07 补注：现为独立 hash `player:{<pid>}:handoff_fence`*；方案 a：每玩家一个永久资格字段，登记、发布、撤销、恢复都在同一段 Lua 里 CAS）。没有采用：(b) 字段保护的写方令牌 `schema_writer`（[mixed-version-persist-field-protection.md](mixed-version-persist-field-protection.md) §5.2）只在严格屏障存盘成功时写入，新持有者首存之前 hash 里仍是上一任的令牌，恰好盖不住 r2-lc#2 "重载后立刻收到迟到 A1′"的窗口；(c) 重连后先 `CLIENT KILL ID` 旧连接，经代理时杀到的是代理的后端连接或不被支持，Sentinel 切主后旧连接可能连在另一台实例上，还要给每条业务命令加启动屏障；只用 Redis `TIME` 判时效要假设时钟偏差与迟到上限，不采用。

| 写入口 | 脚本 | 消费的原资格 | 迟到时为什么被拒 |
|---|---|---|---|
| `BeginTravelHandoff` 发布（r2-lc#1） | `kPublishMarkLua`（*2026-12-07：现为 `kPublishMarkDirectLua`，由 `PublishAndEnterTravel` 发出*） | 交接组件缓存的原 H → 本轮 F | 取证 `kJudgeOutcomeLua` 在读证据之前同一原子步骤把原 H（或本轮 F）撤成 R；之后恢复 R→新 H、中止 H→新 H。现任不是原 H，返回 -2，不写 |
| A1′ `FinishExitAfterPersist`（r2-lc#2） | `kReleaseMarkLua` | 实体 `PlayerOwnerEpochComp.handoffFence` | 同节点短重连重载在 `RoleAdmissionSystem` 里登记同 E、同 S、更大 N 的新 H（同时原子清继承标记）；原 H 不再是现任，返回 -2（评审后从 0 改为 -2，与发布同码，计 `superseded`，与 owner 已推进的 0 / `epoch_moved` 分开） |
| ~~A2′ 放弃补写（`kInheritRewrite`）~~ 2026-12-07 退役 | `kReleaseMarkLua` | 被放弃那一轮登记的 H | 更后一轮登记已换掉 fence，返回 -2。退役理由见「2026-12-07 A2′ 结果码收口与 M7 退役」节 |
| 疏散 / 排空改派 `DispatchEmergencyRelocate` | `kReleaseMarkLua` | 实体原 H | 同 A1′ |
| 改派踢线前补写（`kRelocateRefresh`） | `kReleaseMarkLua` | 待确认条目缓存的原 H | 同 A1′；原改派已写成（fence 已是 F）时也返回 -2，见残余 3 |
| 会话结束凭证（`kSessionEndedCredential`，评审后修订） | `kCredentialMarkLua` | 本节点完全不持有、没有缓存的原 H：先 `HGET` 读现任原件，回调里重核"仍完全不持有"（含在途入场登记与未落地存盘）且原件 E == 期望 E、S == 本进程实例，才以**读到的原件**（H / F / R 皆可）CAS 到新 F | 读到原件之后任何新的持有都会先轮换原件（同节点登记更大 N / 跨节点接手铸 E+1），迟到或重放的凭证帧回 -2 / 0；不按读到的 owner 造权。[location-release-binding.md](location-release-binding.md) §3.3 更正 |
| scene_manager 交接回滚的标记转写（`luaRollbackPlayerPlacement`，Go） | 不经 fence | 所凭标记原文本身就是令牌 | 只在 location / owner 仍是本次落点写入值、且所凭原标记逐字节还在时，才把它转写成 "N+2:t"；原标记只能由上面的 fence 脚本写出，取证 / 登记 / 撤销在同一脚本里删掉它之后，迟到的回滚只能回 3 / 0，一个字节都不写 |

- **kUnchanged 之后一定拒绝迟到的发布**：取证脚本写 R 与读 owner / location 是同一原子步骤，不管发布帧此刻到没到；判 kUnchanged 后先经 `kResumeFenceLua` 把 R 换成新 H（要求标记缺席），确认后才解冻。之后到达的旧发布只认原 H，必回 -2；新持有者自己的下一次交接用新 H，照常放行。
- **读方不改格式**：scene_manager 换手门（`checkHandoffCommitted`）与 LeaveScene 的释放证据（`markerReleasesEpoch` 与 released 模式删除 Lua）仍只看 `E:t` 标记。依据是：新标记只能由 fence 脚本在同一原子步骤里消费一份资格原件写出（缓存的原 H→F，或会话结束凭证读到并核对过的本节点原件→F）；唯一不经 fence 的写是 scene_manager 回滚的转写，它以所凭原标记逐字节作令牌（上表最后一行）；登记、恢复、撤销各自在同一脚本里清掉本族标记。改动 fence 脚本或回滚转写之前，先按上表核对这两类令牌的前提。新旧格式一次切换（项目未上线，数据可清空），不做双读。
- **回归**：Go `TestLateMarkWritesFromReplacedConnectionNeverOpenHandoffGate`（`lc1_…` / `lc2_…` 两个子用例按 Redis 实际执行顺序重放，断言迟到写不改任何字节、换手门与 LeaveScene 都拿不到证据，且新持有者自己的发布照常放行）；C++ `CurrencyTest.HandoffMarkFramesDelayedOnReplacedConnectionCannotReviveCredentialAgainstRealRedis`（两条真实连接，旧帧先 `redisAppendCommandArgv` 留在输出缓冲、新连接跑完取证 / 重载后才发出；需 `MMORPG_TEST_REDIS_ADDR`）。会话结束凭证（同日评审后修订为带围栏，不再拒发）：Go 子用例 `session_ended_credential_lands_after_same_node_reload`（迟到凭证帧回 -2）/ `session_ended_credential_releases_idle_holder`（原件 F 照写、换手门与 LeaveScene 拿到证据）；C++ 同一真 Redis 用例第三段（F / R 原件照写、迟到帧 -2、owner 推进 0）；`ReleaseFenceEcs.SessionEndedReleaseWithoutHolderReadsQualificationBeforeCredential`（HEAD 原名 `..._WithoutHolderWritesCredential`）、`RoleAdmissionTest.RegistrationInFlightBlocksSessionEndedCredential`、`ReleaseFence.CredentialQualification*`；`kReleaseMarkLua` 的 -2 相应更新了既有期望。均未编译、未运行。
- **残余**：
  1. Redis 自身回退（异步复制下故障转移丢掉已确认的 fence 写）不在本围栏能力内：丢掉新登记后旧 H 可能重新成为现任，迟到写会被接受。归"zone Redis 回退时的存档防护"另案。
  2. ~~会话结束凭证不再发~~（评审后修订：§15 起等待上限不再授权删 location，拒发会让"持有节点活着而不持有"永久卡住，已改为带围栏的凭证）。剩下的是拿不出资格的情形：本节点从未在 location 记的那个 E 下登记成功（入场登记在写 fence 之前被拒；或交接回滚把 location 推到 E+2、而实体已在销毁侧收尾、转写标记又已过期）时，fence 原件的 E 对不上，判 `no_qualification` 并升 WARN；这条 location 要等玩家下次登录落回该节点重新登记，或持有节点死亡 / 被顶替。活性代价，不是数据风险。**（2026-10-30 已收口，未编译、未测试：由 [location-release-binding.md](location-release-binding.md) §17 的「无资格持有者带围栏撤销」处理 —— scene_manager 请过持有节点释放、过了宽限之后，原子复核资格原件缺失或属于更早的代次、没有 E 代标记，再推进 owner_epoch 并删 location；11-05 起撤销之前先按 E−1 围存档写权行（写权行代次 ≤ E−1 时抬到 E、清持有者、released=1，这一步失败就不撤销），原件代次比 E 新按数据不一致不撤销；实现与用例见那里的 §17.9。）**
  3. 改派已写成 F 之后标记被消费或过期，踢线前补写返回 -2；**评审后修订**：玩家重登撞门时，scene_manager 的登录撞门释放请求（location-release-binding.md §12）落到本节点、走会话结束凭证，本节点自己的 F 原件可以被消费写出凭证（整节点疏散期间身份不确认，不写，等节点退出后由注册表证据收口）。
  4. `RoleAdmissionSystem` 的登记已落地又被撤销（15s 截止 / Seal）时，登记脚本删掉的继承标记没有即时补写路径；**评审后修订**：撤销留下的 R 原件同样能被会话结束凭证消费，下一次 LeaveScene 重试 / 登录撞门即可收口。
- **Java 版**：不适用。Java 的跨节点交接是一笔 MySQL 交出事务（Java 仓 `PARITY.md`「跨节点换图与归属交接」行的有意差异 D1），没有 handoff 标记、A1′ / A2′ 与 `ReleasePlayer` 凭证这条链；结局不明时用加锁读探测（在同一行锁上等旧事务提交或回滚），不依赖连接顺序。只读核对 PARITY 行文，未读 Java 源码细节，不登记 PARITY。

### 2026-12-07 A2′ 结果码收口与 M7 退役

r2 第五轮审计（partition-core 尾段「C++ 交接与释放粘合」，Opus 5.5 Max；本周 Fable 额度用完，负责人决定改用它，偏离 AGENTS §10.3）核实的问题，已改代码与单测，未编译、未运行。

**问题**：A2′ 发的是 `exit_release_mark::kLuaInheritClear`，它只是 `handoff_sql_barrier::kConfirmFenceLua` 的旧名别名。确认脚本只读，只回 `0`（owner_epoch 仍是 E、资格仍是本轮登记的原 H）/ `-1`（任一不成立）/ ERROR。分类却仍按 2026-10-23 之前"先核归属再删"那一版：`1..4`（删了更旧代际 / 删了当前代际 / 保留更新代际 / 删了坏标记）脚本回不出来，却被 `IsInheritClearConfirmed` 判成核对通过；`0` 叫 `inherit_absent`；"应答丢失 = 可能删了当前代际"（`MayHaveDeletedCurrent`）驱动载入放弃时的补写（M7：`AbandonInheritClear` / `DecideAbandonedRewrite` / `rewriteEpoch` / `holderFence` / 六个 `inherit_rewrite*` 计数）。名字、计数、注释与脚本的实际契约都对不上；契约之外的整数被当成"确认"是 fail-open。

**分析**：

1. 1..4 今天不可达，但分类是闸门放行的依据：脚本将来若加了正整数返回码，或别的脚本被误接到这里，闸门会在没确认的情况下建实体。按 fail-closed，契约之外的一切都只能是"未确认"。
2. 继承标记自 2026-10-23 起由入场登记 `kRegisterFenceLua` 在同一原子步骤里删掉，A2′ 不删任何键。M7 的前提"A2′ 删过当前代际的标记、载入又被放弃，所以要补写"不再成立：应答丢失时 A2′ 什么也没删。补写还是一次真实的写（`kReleaseMarkLua`，H→F），却没有任何地方需要它。
3. 少一枚标记的后果只是活性：玩家下一次跨节点落点回 18，scene_manager 随即请持有节点按会话结束释放、补写凭证（[location-release-binding.md](location-release-binding.md) §12），下一次重试放行；不回档、不盖档。

**改法**（按「名字跟实际脚本走、不可达的码删掉、未知码一律按未确认」）：

- `exit_release_mark.h`：删别名 `kLuaInheritClear`；`InheritClearResult` 只留 `kConfirmed`（0）/ `kStale`（-1）/ `kReplyError`（ERROR、非整数、契约之外的整数）/ `kReplyLost`（空应答），名表 `inherit_confirmed` / `inherit_stale` / `inherit_reply_error` / `inherit_reply_lost`；`IsInheritClearConfirmed` 只认 `kConfirmed`；删 `MayHaveDeletedCurrent`、`AbandonedRewriteDecision`、`DecideAbandonedRewrite`。步骤名（`InheritClear*`、日志 `[ExitRelease][InheritClear]`、指标前缀 `inherit_`）沿用，runbook 按它 grep。*（同日稍后已改名，不再沿用，见下文「2026-12-07 A2′ 改名」。）*
- `player_lifecycle.{h,cpp}`：A2′ 直接发 `handoff_sql_barrier::kConfirmFenceLua`；删 `AbandonInheritClear` 及其四个调用点（闸门拒绝、载入失败、载入期间会话取消、被更新世代取代的排空）、晚到应答的补写、`InheritClearState::rewriteEpoch` / `holderFence`、`MarkWriteSite::kInheritRewrite`、`[ExitRelease]` 行的 `inherit_rewritten` / `inherit_rewrite_skipped` / `inherit_rewrite_failed` / `inherit_rewrite_dropped_node_holds` / `inherit_rewrite_dropped_newer_load` / `inherit_rewrite_superseded`。`-1` 的拒绝原因改成 `holder qualification is stale (confirm returned -1)`。
- 单测（`cross_zone_test.cpp`）：`ReplyClassification` 按新四类重写；新增 `IntegersOutsideTheConfirmContractAreNeverConfirmed`（1..5、-2 → `kReplyError`、未确认、按失败重发）与 `ConfirmLuaReturnsOnlyZeroOrMinusOne`（脚本正文除 ERROR 外只有 `return -1` / `return 0`，脚本加新返回码时先红）；删 `AbandonedLateReplyNeverRewritesOverANewerHolder`。`currency_test.cpp` 的源码契约改为断言载入失败只回收认领播种的状态。Go 跨语言金样的副本改名 `cppLuaConfirmFence`，注释改按"登记删标记、A2′ 只读确认"写。

**不采用的替代**：

- **放弃时一律补写**（把"可能删过"换成"总是补"）：入场登记只在首次读到时抓一次 prior（`RoleAdmissionSystem` 的 `fencePrior`）并在重试里重放 CAS。放弃时把原 H 轮换成 F，同节点更新世代那条在途登记的重放就一直回 -2，直到 15s 截止被拒 —— 拿一次活性换另一次更糟的活性。
- **保留 `MayHaveDeletedCurrent(kReplyLost)`**：它的前提（A2′ 会删键）已经不成立，留着只会让读代码的人继续以为 A2′ 删标记。
- **把 1..4 映射成 `kStale`**：-1 的语义是"资格已被取代，拒建、不重发"，契约之外的整数说明脚本或接线出了错，应按 ERROR 有上限重发、到期拒绝，并在 `inherit_reply_error` 上看得见。

**观测口径变化**：`inherit_absent` / `inherit_deleted_older` / `inherit_deleted_exact` / `inherit_kept_newer` / `inherit_deleted_malformed` 一律读作 `inherit_confirmed`；`inherit_epoch_mismatch` 读作 `inherit_stale`。注意 owner_epoch 在入场登记之前就已推进时（如 GO-2「回滚先执行、迟到的路由后到」），是**登记**回 -1、每秒重试到 15s 截止后拒绝（客户端收进场失败 tip），走不到 A2′，没有任何 `[ExitRelease][InheritClear]` 行；`inherit_stale` 只在登记之后、A2′ 之前资格又被取代时出现。A2′ 的结果也分辨不出"目标节点有没有消费令牌（删标记）"，那一步在登记里、没有日志，判读改看 scene_manager 回滚的 `marker_gone` 与目标节点是否建出实体。

### 2026-12-07 B4/B5 恢复结果未知重发

> *2026-12-22 修订*：本节「结果未知要重发同一候选」的结论不变，**重发由谁驱动改了**：不再重挂 30s 应答看门狗，改由 1s 冻结扫描重做；`verify_rearmed` 改名 `verify_deferred`。原因见「2026-12-22 核实没有结果改由冻结扫描重做」。

同一轮审计核实，已改代码与单测，未编译、未运行。

**问题**：判定表 B4（epoch 未变）/ B5（采纳回滚回执）都先经 `ResumeTravelAfterRevocation` 用 `kResumeFenceLua` 把取证脚本换成的 R 换回新 H，回 1 才解冻。这一步在 Redis 未连接、命令没发出、空应答或 ERROR 时直接返回，不重挂看门狗；而取证（`ResolveTravelOutcome` / `JudgeTravelOutcomeReply`）在同样情形下都重挂。`PlayerTravelHandoffComp::resumeFence` 的注释写着"已提交丢回包只重放同一候选"，`ResolveTravelOutcome` 也会在 `resumeFence` 非空时直接改走恢复 —— 重放的机制在，却没有触发者：首次看门狗（发出 EnterScene 时挂的那个）若已到期过，一次丢包就让本可原地解冻的玩家冻满 70s 上限，按「标记已发出」不存盘销毁并踢线（kick 34）。冻结那一刻的状态已落盘，不丢数据，只伤活性。

**改法**（`player_lifecycle.cpp` `ResumeTravelAfterRevocation`）：结果未知的三处（未连接 / 发不出 / 回调里非整数应答）与取证同一口径：保持冻结、计 `verify_rearmed`、`ArmTravelReplyWatchdog` 重挂；到期经 `ResolveTravelOutcome` 按已固定的候选重发，`kResumeFenceLua` 对已落地的同一候选幂等回 1。整数 0（owner / location 已变、又有标记、原件已被轮换）是明确拒绝，不重发，补一条 WARN，终局仍归冻结硬上限。回调里"先抬 epoch、后摘交接组件"同步完成的顺序加了钉住注释（`HandleReleaseFromSceneManager` 的期望 owner_epoch 比对与 `release_fence` 的「交接在途」守卫依赖它）。单测 `TravelOwnershipEcs.UnchangedOwnershipWithResumeOutcomeUnknownKeepsFrozenAndRearms`：B4 走真实取证应答入口、宿主无 Redis，断言不解冻、不销毁、不清 markEpoch、候选已固定、`verify_rearmed` +1。

**不采用**：恢复失败就地 `AbortTravelHandoff`（它先要撤销原 H，同样依赖 Redis，结果未知时一样保持冻结，只是换了一条更长的路）；按 TTL 推断恢复成功（本文「同 owner 迟到交接标记」节已定不以 TTL 推断任何资格转换）。

### 2026-12-07 撤销结果未知重放

partition-core 合并复核（Opus 5.5 Max，偏离 AGENTS §10.3 同上）核实，已改代码与单测，未编译、未运行。

**问题**：`AbortTravelHandoff` 的撤销（`kRevokeFenceLua`：原 H / 本次发布的 F → 新 H，标记从未写成也轮换）只有回 1 才解冻。Redis 未连接（首次调用就直接返回）、命令没发出、空应答或 ERROR 时只把 `cancellationPending` 放回 false，之后再没有触发者：候选 `cancelFence` 已固定在组件上，脚本对已落地的同一候选幂等回 1，重放的条件都在，却没人重放。于是一次丢包或一次 Redis 闪断（包括 `BeginTravelHandoff` 里本来就因 "zone redis not connected" 才放弃的那一支）就让本可原地解冻的玩家冻满 70s：标记没占代次（`requestedAtMs == 0`）→ `kDestroyMarkNeverSent`；已占代次（发布命令没发出、发布被 ERROR 拒）→ `ConcludeHandoffAfterMarkSent`。两支都 tip + 踢线 34 + 不存盘销毁，分区愈合得再快也救不回来 —— 正是 partition-core「对称分区再愈合」要排除的形态。与上节恢复口是同一个缺口，上节「不采用」已点到"它先要撤销原 H，同样依赖 Redis，结果未知时一样保持冻结"。数据面：冻结期间实体没有新改动；存盘阶段失败才放弃的几支（拒存 / 存盘看门狗），冻结前没落盘的改动会随不存盘销毁丢掉 —— 早一点确认撤销、解冻后由常规存盘写下去，这一类回档也一并收掉。

**分析**：

1. 重放安全。`kRevokeFenceLua` 全程 CAS：owner_epoch 仍是原 E 才写新 H；原件必须仍是原 H / 本次发布的 F / 本候选三者之一，否则回 0。同一候选已落地时原件就是 ARGV[3]，重写同值、回 1。与迟到的发布帧竞争时先到者赢：发布先落地，撤销把 F 换成新 H、按 stamp 删掉本次标记，目标节点的入场登记 CAS 失败；撤销先落地，迟到的发布 CAS 失败。两种先后都不会出现双持有。
2. 何时停。回 1 → 回调采纳新 H，`AbortTravelHandoff` 的确认分支摘组件、解冻。回 0（原资格已被别人轮换 / owner_epoch 已推进）是明确拒绝，重放只会再回 0：记 `cancellationRefused` 停止重放，冻结到新 ctx 或硬上限（与 B4/B5 "整数 0 不重发"同一口径）。契约之外的整数按结果未知，继续重放。
3. 谁来驱动。现成的冻结硬上限 1s 扫描（`EnforceTravelFreezeCaps`）：不在 Redis 重连成功回调里补发（[infra-reconnect-overview.md](infra-reconnect-overview.md) R14「重连成功不做业务逻辑」），不另挂定时器；重放由 70s 上限封顶，最坏每个卡住的玩家每秒一次 EVAL。

**改法**：

- `player_ownership_comp.h`：`PlayerTravelHandoffComp` 加 `cancellationRefused`。
- `travel_freeze_cap.h`：纯判定 `ShouldReplayRevocation(hasRevocationCandidate, revocationInFlight, revocationRefused)`；顺手改正 `IsHandoffMarkSent` 注释里"同一个回调里同步 AbortTravelHandoff 摘掉组件"的旧说法（现在先撤销、回 1 才摘）。
- `player_lifecycle.cpp`：`EnforceTravelFreezeCaps` 对没到上限、判定要重放的，按 id 重查后以组件上记下的原因与 tip 口径调 `AbortTravelHandoff`（`cancelFence` 已固定时它只重放同一候选）；撤销回调对非整数应答补 WARN `[ZoneTravel] handoff revocation outcome unknown for player …`，整数 0 记 `cancellationRefused`。
- `player_lifecycle.h`：`AbortTravelHandoff` 与 `EnforceTravelFreezeCaps` 的契约注释同步。
- 单测 `TravelFreezeCap.ReplayRevocationOnlyWhenStartedIdleAndNotRefused`（判定真值表）。~~扫描接线这一层没有 ECS 级用例：单测宿主没有玩家域 Redis，`AbortTravelHandoff` 未连接时不改任何状态，重放与否观察不到，靠实跑（runbook 的交接放弃类场景，断开 zone Redis 数秒再恢复，玩家应在恢复后 1s 内解冻、收到失败 tip，而不是 70s 后被踢）。~~ *2026-12-08 订正：同文件的 `LifecycleCoroutineTest` 夹具接着一个可编排应答的假 Redis（`HeldPlayerRedis`，同一真实 loop 上的 TCP 服务端），扫描接线可以测，已补两条 ECS 级用例：`LifecycleCoroutineTest.TravelAbortReplaysAnUnknownRevocationFromTheFreezeSweep`（撤销回 ERROR → 回调不重发、候选不变、保持冻结 → 冻结扫描同步发出逐字节相同的重放 → 回 1 后解冻并采纳新 H）与 `LifecycleCoroutineTest.TravelAbortStopsReplayingOnceTheRevocationIsRefused`（回 0 → 记 `cancellationRefused` → 扫描不再重放、保持冻结）。上面的实跑降为冒烟，不再是唯一证据。*

**不采用**：

- 撤销结果未知就地解冻：撤销没确认，原 H 可能仍是现任、发布甚至可能已落地，解冻后的存盘会盖过目标节点（本文「同 owner 迟到交接标记」节的 I0 前提）。
- 只给"首次调用时 Redis 未连接"补一次定时重试：丢包 / ERROR 同样需要，统一交给 1s 扫描更简单。
- 新增计数 `revocation_replayed`：`scene_travel_handoff_*` 的字段顺序有单测钉住，加字段要连带改汇总行、导出与测试；WARN 行加终局计数（`aborted` / `freeze_cap_reached`）已够判读。

### 2026-12-07 A2′ 改名

partition-core 合并复核（Opus 5.5 Max，偏离 AGENTS §10.3 同上），已改代码、单测、runbook，未编译、未运行。

**问题**：A2′ 自 2026-10-23 起只做一件事——新载入建实体之前发 `handoff_sql_barrier::kConfirmFenceLua`（只读，只回 0 / -1 / ERROR），核对 owner_epoch 仍是路由带来的 E、交接资格原件仍是本轮入场登记写下的原 H；继承来的 handoff 标记由入场登记 `kRegisterFenceLua` 在同一原子步骤里删掉。名字却还停在"先核归属再删标记"那一版：`InheritClear*`、`BeginInheritedMarkClear`、日志 `[ExitRelease][InheritClear]`、计数 `inherit_*`、拒绝原因 `inherited-mark clear …`。这不是措辞问题：M7 放弃补写正是按"A2′ 可能删过当前代际的标记"设计的（上文「A2′ 结果码收口与 M7 退役」），名字把读代码的人带进了同一个误判。那一节当时写"步骤名沿用、runbook 按它 grep"，理由不成立——runbook 在仓里，跟着一起改即可；项目未上线，不需要兼容旧名。

另有一处名实不符随改名一起收口：拒建实体的 `RefuseInheritedEntry` 除了 A2′ 闸门，也被建实体阶段的预检（目标场景缺失 / actor 网络号分配失败 / 新玩家入场没完成）复用，每次都计 `inherit_refused`、打 `[ExitRelease][InheritClear] refusing entry`，把非 A2′ 的拒绝算到了 A2′ 头上。

**对照**（左旧右新；带 `exit_release_mark::` 的在 `exit_release_mark.h`，其余在 `player_lifecycle.{h,cpp}`）：

| 旧 | 新 |
|---|---|
| `InheritClearResult` / `kInheritClearResultCount` / `kInheritClearResultNames` / `InheritClearResultName` | `FenceConfirmResult` / `kFenceConfirmResultCount` / `kFenceConfirmResultNames` / `FenceConfirmResultName` |
| `ClassifyInheritClearReply` / `IsInheritClearConfirmed` / `IsInheritClearFailure` | `ClassifyFenceConfirmReply` / `IsFenceConfirmed` / `IsFenceConfirmFailure` |
| `InheritClearPhase` / `InheritGateDecision` / `DecideInheritGate` | `FenceConfirmPhase` / `FenceConfirmGateDecision` / `DecideFenceConfirmGate` |
| `kInheritClearMaxAttempts` / `kInheritClearDeadline` / `InheritClearRetryDelay` / `IsInheritClearExhausted` | `kFenceConfirmMaxAttempts` / `kFenceConfirmDeadline` / `FenceConfirmRetryDelay` / `IsFenceConfirmExhausted` |
| `InheritClearState`、`PlayerEnterContext::inheritClear` | `FenceConfirmState`、`PlayerEnterContext::fenceConfirm` |
| `BeginInheritedMarkClear` / `RetryInheritedMarkClears` | `BeginFenceConfirm` / `RetryFenceConfirms` |
| 文件内 `SendInheritClear` / `ScheduleInheritClearRetry` / `HandleInheritClearReply` / `tlsInheritClearLifecycleSeq` | `SendFenceConfirm` / `ScheduleFenceConfirmRetry` / `HandleFenceConfirmReply` / `tlsFenceConfirmLifecycleSeq` |
| `RefuseInheritedEntry(id, reason, ctx)` / `RefuseInheritedEntry(id, reason)` | `RefusePendingEntry(id, reason, ctx)`（通用，不计 A2′）/ `RefuseEntryOnFenceConfirm(id, reason)`（A2′ 闸门，计 `fence_confirm_refused`） |
| `exit_release_stats::inheritResults` / `inheritFailed` / `inheritRefused` | `fenceConfirmResults` / `fenceConfirmFailed` / `fenceConfirmRefused` |
| 日志 `[ExitRelease][InheritClear] … result=inherit_confirmed\|inherit_stale\|inherit_reply_error\|inherit_reply_lost` | `[ExitRelease][FenceConfirm] … result=fence_confirmed\|fence_confirm_stale\|fence_confirm_reply_error\|fence_confirm_reply_lost` |
| `[ExitRelease]` 行与 `scene_exit_release_events_total{event}` 的 `inherit_failed` / `inherit_refused` | `fence_confirm_failed` / `fence_confirm_refused` |
| `… clear failed … will retry` | `… confirm failed … will retry` |
| `[ExitRelease][InheritClear] refusing entry … (metric=inherit_refused)` | `[PendingEnter] refusing entry … fence_confirm_attempts=… hosted=…`（A2′ 的四种 reason 另计 `fence_confirm_refused`） |
| reason `inherited-mark clear kept failing` / `… deadline passed` / `no inherited-mark clear confirmed for this owner_epoch` | `fence confirm kept failing` / `fence confirm deadline passed` / `no fence confirm for this owner_epoch` |
| `waiting for the inherited-mark clear of owner_epoch …` | `waiting for the fence confirm (A2') of owner_epoch …` |
| C++ 套件 `ExitReleaseInheritClear.*`；`ExitReleaseEcs.*Clear*` 三条、`DelayedClearOnlyConfirmsOriginalRegisteredHolder` | `ExitReleaseFenceConfirm.*`；`LoadWithoutConfirmForItsEpochIsRefused` / `RouteWithoutOwnerEpochStillWaitsForTheConfirm` / `FailingConfirmKeepsTheLoadThenRefusesWhenExhausted`、`DelayedConfirmOnlyPassesForOriginalRegisteredHolder` |
| Go `TestSourceJudgeScriptAndInheritClearCopiesMatchCpp` / `TestRollbackAndInheritClearAreMutuallyExclusive`（子用例 `inherit_clear_first_…` / `rollback_first_makes_inherit_clear_refuse`） | `TestHandoffFenceScriptCopiesMatchCpp` / `TestMarkedRollbackAndRegistrationAreMutuallyExclusive`（`registration_first_consumes_the_token` / `rollback_first_makes_registration_refuse`） |

确实指"入场登记删掉的继承标记"的说法保留（如 `exit_release_mark.h` 头注释里登记"并清继承标记"、Go 金样里"登记 N=2（原子清继承标记）"）：那是登记做的事，名实相符。命名空间 `exit_release_mark` 与日志前缀 `[ExitRelease]` 不动：A1′ 写标记、A2′ 载入核对同属"断线释放标记"这套设计。

**值班 / 复盘**：改名之前的二进制仍打旧名，按上表换读；runbook 已全部换成新名（场景期望里更早的结果名如 `inherit_deleted_older` 先按各处原注映射到"核对通过"，再按上表读作 `fence_confirmed`）。本文 2026-12-07 之前各节（含当日的「A2′ 结果码收口与 M7 退役」与各处 *2026-12-07 更正* 注）是记录，保留当时的名字，同样按上表换读。`fence_confirm_refused` 从这一版起只计 A2′ 闸门的拒绝，与改名前的 `inherit_refused` 不能直接比（后者混着建实体阶段的预检拒绝）。

**不采用**：只改日志与计数、保留 C++ 标识符——读代码的人照样被 `BeginInheritedMarkClear` 误导；旧名做别名过渡——项目未上线，别名只会让两个名字长期并存（`kLuaInheritClear` 就是这样留了一个多月）。

### 2026-12-08 可推广的做法：原子脚本应答怎么接

上面「A2′ 结果码收口」「B4/B5 恢复结果未知重发」「撤销结果未知重放」「A2′ 改名」四节是同一类缺口：调用方处理 Redis 原子脚本（Lua）应答的方式，跟脚本的实际契约脱了节。以后凡是"发一段 EVAL、按回包推进状态"的代码（不限交接），都按下面五条写，评审逐条核：

1. **名字跟实际脚本走**：调用点直接写脚本本名（如 `handoff_sql_barrier::kConfirmFenceLua`、`kReleaseMarkLua`），不留别名；脚本语义变了就连名字一起改。旧名别名会让人按旧契约读代码——M7 补写就是按"A2′ 会删标记"的旧契约设计出来的。
2. **白名单分类，契约之外一律"未确认"**：只把脚本真会回的码映射成"已确认"或"明确拒绝"；ERROR、非整数、空应答、契约之外的整数都归"结果未知"，不放行。不写 `>= 0`、`!= -1` 这类区间判断，分类函数的默认分支必须是"未知"。
3. **单测钉住返回码集合**：单测扫脚本正文的 `return` 码（如 `ExitReleaseFenceConfirm.ConfirmLuaReturnsOnlyZeroOrMinusOne`），脚本加新返回码时先红，逼着同一次改动把分类一起改了。
4. **结果未知 = 状态不动，由已有的驱动重放同一候选**：要写入的候选（新 H、R 等）在第一次发出前就固定在组件上，重放时逐字节相同、不重新生成（入场登记的 `fencePrior` 只在首次读到时抓一次，也是这个道理）；脚本对"已落地的同一候选"必须幂等回成功（CAS 允许原件就是本候选）。重放挂在现成的驱动上（1s 冻结扫描、每 Tick 的登记撤销重试；*2026-12-22 起不再用重挂看门狗：间隔 30s，冻结 70s 内最多赶上一次*），不另起定时器，也不在 Redis 重连回调里补发；终局由现成的硬上限封顶（70s 冻结上限、15s 登记截止）。只把 in-flight 标志清掉、却没有任何触发者，就是 B4/B5 与撤销两处缺口的原样。
5. **明确拒绝 = 停**：脚本回的拒绝码（确认的 -1、恢复 / 撤销的 0）说明前提已被别人改掉，重放只会得到同一结果：记下拒绝（如 `cancellationRefused`），不再重放，终局交给既有上限。

这样做的效果：丢包、ERROR、Redis 闪断只伤一次往返的时延，不会把本可原地解冻的玩家冻满上限再踢线；脚本或接线出错时闸门关着（不建实体、不解冻），并且在 `*_reply_error` / WARN 上看得见。

### 2026-12-08 取证脚本：原件已被取代只回读数

本窗口（partition-core 尾段「C++ 交接与释放粘合」，Opus 5.5 Max，偏离 AGENTS §10.3 同上）按上节第 1、2、5 条复核源端取证时核实，已改代码、单测与 runbook，未编译、未运行。

**问题**：

1. `handoff_sql_barrier::kJudgeOutcomeLua` 在资格原件已不是本次的 H / F / R 时回 ERROR（`HANDOFF outcome superseded`）。这其实是正常结局：目标节点已登记（`kRegisterFenceLua` 把本次的 F 换成了目标自己的 H），只是源端漏收了 EnterScene 应答（源端与 scene_manager 之间分区、应答丢失）。ERROR 走 B2：保持冻结，每 30s 重挂看门狗、再收一次同样的 ERROR，冻满 70s 后按「标记已发出」收口。结果是打两条取证失败 ERROR、一条 `[ZoneTravel][MarkSentDestroy] … site=travel_freeze_cap` ERROR，再给此刻已在目标节点上玩的玩家补一条「进场失败」tip。踢线 34 被 gate 的踢线来源栅栏（`gate_service_handler.cpp` `DropKickFromUnboundScene`）挡掉了，tip 不在栅栏范围内。GO-2 原版只按 owner_epoch 判，这种情形落 B8「已放行」分支收尾；换成共享前导（`kFenceLuaHelpers`）的资格脚本之后退化了。不丢数据，伤的是活性与观测。
2. 名字、注释与契约对不上：`player_lifecycle.h` 还留着别名 `travel_outcome::kLuaJudgeTravelOutcome`，它上方的契约注释仍按 GO-2 原版写（3 个键、`ARGV[1]` = requestedAtMs、先删再 MGET、带 `#!lua`、"用 MGET 防 WRONGTYPE"）。实际脚本是 4 个键、4 个参数：先验键型与原件，无条件撤成 R，按 `ARGV[4]` 删本族，再用两次 GET 读数，不带 shebang。C++ 应答分类还接受 owner_epoch 为 NIL 并按 0 处理，而脚本对缺键 / 0 回 ERROR，NIL 在契约之外。runbook H1c 按 `#!lua` 解释期望，还写了 `GET player:{P}:handoff_fence`（那是存原件的 hash，标记键是 `…:handoff`）。

**分析**：

1. 被取代那一支不能写：原件是别人的，撤它会毁掉现任持有者。也不必删本族标记：回滚转写出来的标记是玩家重登要出示的凭证，300s 自然过期。
2. 只回读数是安全的：「已被取代」是单调事实——别人的登记可见时，它所依据的 owner_epoch 也已可见（同一 hash tag，登记脚本先核 owner_epoch）。所以读数只会把判定带到「已放行」一族（B5′ / B6 / B7 / B8 / B9：不存盘销毁），或带到 B4 / B5 的恢复；恢复脚本 `kResumeFenceLua` 要求原件仍是本次的 R，必回 0，不会解冻。踢不踢线另有 gate 的来源栅栏把关。
3. 不带 shebang 靠什么：撤资格那一支的 `HSET` 写在返回读数之前，并且无条件执行。只读副本、MISCONF、min-replicas 不满足或 OOM 时，这一处写被拒，`redis.call` 抛错中止整段，客户端拿到 ERROR，什么也没写——这正是旧注释里归给 shebang 的性质。所以以后**不得**把这处 HSET 改成有条件执行。只读的被取代支在分裂脑的孤立旧主上可能读到旧 location，但「被取代」本身不会是假的（旧数据只会缺新写，不会凭空多出别人的登记）。它导向的结论（销毁、不解冻）也不取决于 location 新不新。

**改法**：

- `handoff_sql_barrier.h` `kJudgeOutcomeLua`：先校验 owner_epoch；原件已被取代时 `return {owner, GET location}`，一个字节不写。其余不动。Go 金样 `cppLuaJudgeTravelOutcome` 逐字同步：已按 `TestHandoffFenceScriptCopiesMatchCpp` 的取法把十段脚本逐字比对，全部一致。
- `player_lifecycle.h`：删别名 `kLuaJudgeTravelOutcome`，契约注释按实际脚本重写（KEYS / ARGV、两种成功应答、为什么只删本族、为什么放在同一段脚本、为什么被取代支不写、为什么不带 shebang 也安全）；`ResolveTravelOutcome` 的 B2 说明、`OwnershipFacts::redisEpoch` 与 `ClassifyOwnership` 第 1 条同步改。
- `player_lifecycle.cpp`：调用点直接写 `handoff_sql_barrier::kJudgeOutcomeLua`；应答形状只认 owner_epoch 为字符串（NIL 归 B2，即上节第 2 条）；B2、B7 注释去掉"MGET 给 NIL""#!lua 整体被拒""键被淘汰读成 0"。
- `relocate_confirm.h`：改派核实脚本只读，仍带 shebang、只能靠它；注释改指新名，并写明它和取证脚本靠的东西不同。
- 单测：`TravelOwnership.JudgeRevokesOriginalHolderBeforeReadingOwnership` 改钉"整段只有一处 HSET、一处 DEL，都在最后的读数之前"；新增 `TravelOwnership.JudgeLeavesASupersededQualificationUntouched`（被取代支回读数、不回 ERROR、在任何写之前返回）；Go 新增子用例 `superseded_holder_returns_readings_without_any_write`（目标已登记：回 `{"6", location}`，miniredis 全库逐字节不变）。
- 文档：runbook 第 77、283、721 行，以及 H1c 的说明、期望与 OOM 变体；`shared-redis-split-by-purpose.md` 的同连接清单加更正注。本文更早各节写的 `kLuaJudgeTravelOutcome`、`#!lua` 是当时的记录，按本节换读。

**观测口径变化**：目标已登记而源端漏收应答时，不再出现 `err=HANDOFF outcome superseded` 的取证失败行，也不会再冻满 70s；改为在第一次取证时直接走 B8 的「已放行」收尾：WARN `was granted although the reply was lost/failed`，记 `granted_without_reply`；跨 zone 且 location 仍是本次等待落点时照旧另发 client reset，否则只销毁。

**不采用**：

- **C++ 按错误串 `HANDOFF outcome superseded` 特判**：按错误文本分流是脆弱的接口；正常结局本就不该走 ERROR（上节第 2 条）。
- **被取代支照样删本族标记**：转写出来的标记是玩家重登要出示的凭证。删了它，重登只能回 18，等源端冻结上限和会话结束凭证，反而更慢。
- **给共享前导加回 `#!lua`**：所有交接脚本都会变成只读副本 / OOM 时整体被拒，Go 副本还得去掉首行（miniredis 不认）。换来的只是被取代支在分裂脑旧主上不读旧 location，而这一支的结论本来就不取决于 location 新旧。

### 2026-12-22 核实没有结果改由冻结扫描重做

partition-core 逐行复读（Opus 5.6 Max）核实，已改代码与单测，未编译、未运行。

**问题**：核实归属（取证）与随后的恢复没有结果时（Redis 未连接 / 命令没发出 / 空应答或 ERROR），12-07 的做法是重挂 30s 应答看门狗再来一次。间隔太长，冻结 70s 内赶不上：

1. 首次核实由应答看门狗触发时，落在冻结后 30～65s（晚发窗口 35s + 应答预算 30s）。晚于 40s 的，重挂的那个到期已经过了 70s 上限，等于没有重试；早于 40s 的也只多一次。于是存盘慢一点、应答丢一次、取证再丢一个包，本可原地解冻的玩家就冻满上限，被不存盘销毁并踢线。
2. 恢复撞上还在途的撤销时直接返回，没人再来。时序：写标记的命令还没回来，路由把玩家放回了本节点（先取证）；随后写标记被 Redis 拒绝，转中止（再撤销）。两条命令同槽排队，取证先把原件换成 R，后到的撤销因此回 0、按约定不再重放；取证的结论回来时撤销还在途，恢复直接返回。EnterScene 没发出过，应答看门狗也没挂，玩家只能等到上限。

冻结那一刻的状态已经落盘，不丢数据、不回档，伤的是在线玩家的活性。

**分析**：

1. **重做安全**。三条命令要写的候选（R、恢复用的新 H、撤销用的新 H）在第一次发出前就固定在组件上，重做逐字节相同。取证脚本认 H / F / R 三种原件，已是 R 就重写同值；恢复脚本认「原件就是本候选」，回 1。应答证据在首次进来时已记到组件上，重做带进来的 `kNoReply` 不会盖掉它（`travel_outcome::EffectiveEvidence`），该静默解冻的不会变成失败 tip。
2. **不会抢在 scene_manager 前面**。应答预算 30s 要远大于 scene_manager 从铸造到推完路由的约 5s，否则取证会在它回滚之前删掉所凭标记。重做只发生在一次「本来就允许」的核实之后，只会更晚，不缩短这段预算。
3. **不并发**。取证没有单独的在途标记，但扫描只认「上一次已经没有结果」的记录：每次核实开始就清空，没有结果才再记上。恢复与撤销共用 `cancellationPending`；扫描先重放撤销，发出去了这一拍就不核实。同一玩家的键同槽，路由层一条应答回来才发下一条，也不自动重发。
4. **何时停**。解冻或销毁时组件摘掉，欠的那次随之消失；恢复回 0 是明确拒绝，不记欠账（撞上在途命令时已经记下的那一次除外，最多多发一轮）；70s 上限封顶。
5. **代价**。每个卡住的玩家每秒至多一条短 EVAL，平时一个节点上同时冻结的是 0 到几个玩家。Redis 断着时扫描不发命令、不计数、不打日志，连上之后最迟 1s 补上。

**思路**：重试由谁驱动，看「离截止还剩多久」，不看「当初用哪个定时器」。30s 看门狗的职责是判定「应答不会来了」，拿它兼做重试，重试间隔就被绑成 30s。把「欠一次核实」记成组件上的状态，由本来就每秒看一遍冻结玩家的扫描去还，重试间隔、总时长、与撤销的先后都在一处决定。这也是撤销重放（12-07）已经在用的做法，现在三条命令归同一个驱动。

**水平扩展**：欠账只在属主 scene 节点自己的玩家组件上，扫描只看本节点的实体，节点之间不需要协调，加 scene 节点就是分摊。谁说了算仍由 Redis 里该玩家同一个槽上的 CAS 决定；节点重启或崩溃，组件随进程消失，交接走原有的断线释放与判死接管，没有要恢复的重试状态。

**改法**：

- `player_ownership_comp.h`：`PlayerTravelHandoffComp` 加 `verifyRetryReason`（有值 = 还欠一次核实，值是上次的原因，进日志）。
- `player_lifecycle.cpp`：
  - 取证三处、恢复三处没有结果的分支统一走 `DeferTravelVerify`：保持冻结、计 `verify_deferred`、记下欠账。
  - `ResumeTravelAfterRevocation` 撞上在途的撤销 / 恢复时也记下欠账（不计数：不是没有结果，是还没轮到）。
  - `EnforceTravelFreezeCaps` 在重放撤销之后，对没到上限、欠着账、又没有命令在途的玩家再走一次 `ResolveTravelOutcome`。
  - `ArmTravelReplyWatchdog` 只在发出 EnterScene 时挂一次，去掉证据与原因两个参数。
- `travel_freeze_cap.h`：加 `static_assert(kVerifyMargin >= 2 * kSweepInterval)`：首次核实最晚落在上限前 5s，剩下的时间至少够扫描重做一次。以后改这几个常量，编译期就会拦下。

**观测口径变化**（没有告警、看板或脚本用旧名，已全仓查过）：

| 旧 | 新 |
|---|---|
| `[TravelHandoff]` 行的 `verify_rearmed`、指标 `scene_travel_handoff_events_total{event="verify_rearmed"}` | `verify_deferred`，行内位置不变 |
| 每 30s 最多 +1 | Redis 在报错时每个玩家每秒 +1；Redis 断着时只在首次核实 +1 |
| `reply_watchdog_fired` 随重挂增加 | 每次交接至多 +1 |
| ERROR 结尾 `keeping the player frozen and re-arming the watchdog` | `keeping the player frozen, the freeze sweep retries` |

**不采用**：

- **把重挂的间隔改短，或夹到上限之前**：定时器不取消，每丢一个包多挂一个；和撤销重放各有一套节拍，先后关系要另外推一遍。扫描已经在了。
- **Redis 重连成功时补发**：「重连成功不做业务逻辑」（[infra-reconnect-overview.md](infra-reconnect-overview.md) R14），重连瞬间集中补发正是那一条要避免的。
- **在应答回调里当场重发**：只读副本 / 正在加载时 ERROR 立刻回来，会变成紧循环。
- **按次退避**：冻结总共 70s，每个玩家每秒一次已经足够稀；退避只会让 Redis 恢复之后多等几秒。

**测试**（`cross_zone_test`，都接可编排应答的假 Redis，走真实的扫描入口）：

- `LifecycleCoroutineTest.TravelVerifyAndResumeAreRetriedByTheFreezeSweep`：取证回 ERROR → 回调不重发 → 扫描发出逐字节相同的取证 → 归属未变 → 恢复回 ERROR → 扫描发出逐字节相同的恢复 → 回 1 解冻。
- `LifecycleCoroutineTest.TravelVerifyIsRetriedAfterAConcurrentRevocationIsRefused`：上面「问题」第 2 条的时序，最后静默解冻，证明首次记下的证据没丢。
- `TravelOwnershipEcs.UnchangedOwnershipWithResumeOutcomeUnknownKeepsFrozenUntilTheSweepRetries`（原 `…KeepsFrozenAndRearms`）：Redis 断着时扫描不重做、不重复计数，欠账保留。

### 2026-12-22 已在中止的交接不再发布标记

同一轮核实，已改代码与单测，未编译、未运行。

**问题**：存盘看门狗到期（或存盘被拒）后，`AbortTravelHandoff` 固定撤销候选并发出撤销。撤销已在 Redis 上执行、回包丢了，这时迟到的存盘落地，`BeginTravelHandoff` 只看 `requestedAtMs == 0` 就照常发布标记。原件此刻已是撤销写进去的新 H，发布的 CAS 对不上，回 -2（归属已被取代）。本节点把自己的撤销当成别人的接管，按被废黜不存盘销毁玩家，而且不发 tip、不踢线，客户端挂在一个没有实体的节点上。数据不丢（那次存盘刚落地），伤活性。

**改法**：`BeginTravelHandoff` 见 `cancelFence` 已固定就直接返回。撤销候选一经固定，这次交接的结局就定了：只等撤销确认、原地解冻，标记不再发布。由此「还没占代次、却有撤销在途」的发布不会再出现，2026-11-11 为它写的用例 `TravelPublishRecordsMarkEpochWhileCancellationIsPending` 换成 `TravelLateSaveDoesNotPublishOnceTheHandoffIsAborting`（撤销在途、撤销结果未知两种时刻落地的存盘都不发布，扫描重放撤销后解冻）。

**不采用**：

- **让 -2 认出「原件其实是我自己的撤销候选」**：要改发布脚本和它的 Go 金样，去回答一个本节点内存里已经有答案的问题。
- **让迟到的发布作废这次中止**：存盘既然落了地，继续交接看起来更「省」，但中止与发布会各自决定同一次交接的去留，先后只取决于网络。看门狗已经判过超时，玩家重试一次即可。

**同一轮改正的名实不符**（只改名与注释）：`handoff_mark_withdraw::kLuaDelIfEqual` 是撤销脚本 `handoff_sql_barrier::kRevokeFenceLua` 的旧别名，名字还停在「按原文相等才删」，删掉、调用点直接写脚本本名（「可推广的做法」第 1 条，12-07、12-08 删另外两个别名时漏了它）；注释里早已不存在的函数名 `RequestTravelEnterScene` 改为 `PublishAndEnterTravel`；`requestedAtMs` 非 0「就一定已经发出」、回滚「恰好前进两格」、1s 扫描「不发 Redis 命令」三处旧说法按现行代码改写。
