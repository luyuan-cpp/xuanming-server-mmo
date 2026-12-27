# 跨节点/离线名匠代打与控辅强化公平受益设计

## 1. 需求分析

### 1.1 跨节点/离线名匠代打
当前 C++（`player_equipment_v1.cpp` / `player_craft.cpp`）、Java（`EquipmentCraftService` / `SkillCraftService`）与 Python（`scene_equip_craft.py` / `scene_skill_craft.py`）的宗师代打/代制摊位要求宗师必须与买家**在同一 scene 节点且在线可改**，并直接在买家事务中同步调用 `CurrencySystem::AddCurrency(proxyMaster, ...)` 写另一名玩家的余额。这带来两个现实问题：
1. **深夜/低人口/多分线无法成交**：宗师下线或切换分线后摊位立刻不可见且无法下单，生活玩家离线期间无法产生代打收益，新玩家深夜找不到宗师。
2. **双玩家跨写存盘撕裂风险**：买家扣款与宗师入账分属两个玩家存档，单节点同步改写两名玩家状态既无法跨节点扩展，也违背“单玩家事务边界 + 异步资产通道”的资产不变量。

目标能力：
- **营业摊位进共享目录**：宗师开启/更新/关闭代打摊位时写入同区共享目录（控制集群 Redis Hash + scene 本地写穿/定时刷新缓存），且角色加载若持久化态 `proxy_stall_open=true` 则自动补写目录；`ListCraftProxyStalls` 从共享目录读取，支持跨分线与离线宗师 24 小时挂单展示。
- **买家本地原子掷品相与署名**：买家所在 scene 节点按共享目录的宗师摊位快照在本地完成合法性校验、材料与流通银两扣减、宗师档位品相/返页掷骰及永久宗师署名（零物品移交、不涨买家熟练度）。
- **95% 净银两走 `asset_op` 异步入账**：5% 税费照旧销毁，95% 净银两（`ProxyNetGold(fee)`）写入买家同事务持久化的待寄邮件队列 `PlayerMailOutboxComp`（WALLET 持久组，与扣款/扣料/防重账本同库事务落盘），待买家存档提交确认后经 `MailAdmin.SendPersonalMail` 幂等发信，由邮件服务落 `mail_asset_op` 并经 `ASSET_OP_STREAM_SYSTEM_CREDIT`（`AssetCredit`）异步安全入账，生活玩家上线即可收代打分红。

### 1.2 控辅强化公平受益
当前 `equip_attribute_rules.h` 的 `EnhancesBaseAttribute` 仅放大 V1 基础装（`equip_profile=1`）的 `kBothAttacks` / `kPhysicalAttack` / `kMagicAttack` / `kDefense`，未包含 `kMaxHealth`；同时 V1 武器基础属性仅有 `伤害`（`kBothAttacks`），而治疗/护盾/控场技能均不读取物攻/法攻，导致控辅流派冲 `+10/+11` 武器时几乎零收益（纯输出则吃满 `+20%/+24%` 武器基础攻击）。此外，Java（`EquipmentRules` / `EquipmentDisplay`）与 Python（`scene_player.py` / `scene_assets.py`）此前遗漏了 `EnhancesBaseAttribute` 过滤，导致 V1 鞋子基础速度在展示/属性计算中被误放大。

目标能力：
- **速度红线绝对不动**：三服统一执行 `EnhancesBaseAttribute`，保证 V1 装备基础速度（`DerivedStat::kSpeed`）与速度固定词条（`effect=4`）**永不随强化放大**（编译期 `static_assert` + 三服单测守住）。
- **基础气血纳入 V1 基础强化**：`EnhancesBaseAttribute` 对 `kV1Basic` 纳入 `DerivedStat::kMaxHealth`，后续或现有带基础气血的 V1 基础装与攻防同口径受益。
- **控辅固定词条按克制比例享受强化收益**：在 `equip_attribute_rules.h` 定义唯一纯规则：V1 基础装（含武器）强化时，其已安装的奶/盾方向词条（`effect=5` 施放治疗、`effect=6` 护盾容量）按强化万分比的 **50%** 分享增益（`+10` 得 `+10%` 相对增益即 `800 -> 880 bps`；`+11` 得 `+12%` 即 `800 -> 896 bps`），控场命中词条（`effect=11`）按强化万分比的 **25%** 分享增益（`+10` 得 `+5%` 即 `400 -> 420 bps`；`+11` 得 `+6%` 即 `400 -> 424 bps`，且战斗命中仍受 `AilmentChance` 硬顶 `85%/95%` 约束）；输出攻防百分比词条（`effect=1/2`）与速度词条（`effect=4`）份额恒为 `0`（不重复吃强化、不放大速度）。
- **有效来源上限同步克制放宽**：表配置 `source_cap` 仍保持 `3200/1600`，有效收集上限随最高强化共享系数放大至 `3584 bps`（奶/盾，4 件 +11 合计 `+3.84%`）与 `1696 bps`（控场命中，4 件 +11 合计 `+0.96` 百分点）；零强化件保持 `3200/1600` 原值不变；战斗快照校验（`MaximumEffectiveSourceBps`）、治疗/护盾面板分解（`SupportEffectSummary`）与装备详情展示（`FillDisplay`）三处共用同一公式。

---

## 2. 设计分析

### 2.1 共享代打摊位目录（三服同构）
- **数据结构**：直接复用现有 `CraftProxyStallInfo` protobuf 作为目录条目值，零新增客户端协议消息、零协议兼容负担。
- **Redis 键与集群域**：
  - C++：控制集群 `tlsControlRedis`，键 `craft_proxy_stall:{ctl:<zone_id>}`（复用已登记的 `ControlFamily::kSceneControl`，与 `PlayerMysteryMerchantSystem` 同族，不改 `kControlFamilyPrefixes`），Hash Field 为十进制 `master_player_id`，Value 为 `CraftProxyStallInfo` 二进制序列化字节。
  - Java：在 `RedisKeys` 新增 `craftProxyStalls(int zoneId)`（`<ns>:world:{z:<zone>}:craft-proxy-stalls`），遵循 `NamespaceLiteralGuardTest`。
  - Python：在 scene 挂载 `CraftProxyStallDirectory`（内存态 + 可选 Redis 同步），被 `scene_equip_craft.py` 与 `scene_skill_craft.py` 共享。
- **读写与生命周期**：
  - `SetProxyStall(open=true)`：宗师存档写完后同步更新本地目录缓存，并向控制集群发 `HSET`（二进制 `%b`）。
  - `SetProxyStall(open=false)`：宗师存档写完后同步从本地目录缓存移除，并向控制集群发 `HDEL`。
  - *（2026-12-19 修订）* 上面两条的 `HSET` / `HDEL` 原先是发了就不管，丢一次没人补。现在每次发布都要等 Redis 确认，没确认的每个刷新周期重发；每次定时刷新读回整表时，本节点在线的宗师还要按实体对一次账。见第 7 节。
  - *（2026-12-25 修订）* 键里的 `<zone_id>` 是宗师的归属区（合过服的取最终区），不是节点所在的区；角色加载时也改成进了场景才发布。见第 9 节。
  - 角色加载（`PlayerDatabaseMessageFieldsUnmarshal` / Java 登录加载 / Python 进场）：若 `proxy_stall_open=true` 且具备至少一项宗师资格且手续费合法，自动补写目录；否则不写入。
  - 定时刷新：C++ `CraftProxyStallDirectory::Start(loop)` 每 5 秒在 scene EventLoop 执行一次 `HGETALL`（无新线程、回调零捕获），失败保留旧缓存；单测无 Redis 时本地共享目录缓存照常跨实体/离线工作。
  - 合法性过滤：`ResolveStall(masterId, needForge, needScroll)` 校验 `masterId != buyerId`、对应宗师档位 `>= kMasteryMaster`、对应手续费 `ValidProxyFee(50..100)`；若宗师恰巧在线于本节点，额外复核本节点实体的 `IsPlayerMutable` 与实时 `proxy_stall_open`/费用，避免同节点刚关摊的毫秒级陈旧缓存。

### 2.2 95% 净银两异步 `asset_op` 入账链路
复用既有的 crash-safe 待寄邮件出箱 + 邮件服务 + `ASSET_OP_STREAM_SYSTEM_CREDIT`（`AssetCredit`）闭环，**不新建微服务、不破坏 I6 单流单一 seq 写者不变量、不新增跨服务密钥**：
1. **持久结构增量扩展（`proto/common/component/player_mail_outbox_comp.proto`）**：
   - 新增消息 `MailOutboxCurrency { uint32 currency_type = 1; uint64 amount = 2; }`。
   - `MailOutboxEntry` 末尾追加两个向前/向后兼容字段：
     - `uint64 recipient_player_id = 8;`（`0` = 发给本出箱所属玩家，完全兼容既有战斗溢出条目；`> 0` = 发给指定收件人如代打宗师）。
     - `repeated MailOutboxCurrency currencies = 9;`（按 `currency_type` 严格升序、互不重复、`amount > 0`、至多 4 种，与 `go/shared/mailgrant.Bundle` 同限）。
   - `MailOutboxSource` 新增 `kCraftProxyFee = 2`（`source_id = buyerClientRequestId`）。
   - `ValidateEntry` 更新为：允许仅有物品、仅有货币或二者兼有，但 `items` 与 `currencies` 不能同时为空；`currencies` 校验币种已知且严格升序、数量 `> 0 && <= INT64_MAX`。
2. **买家事务内原子写入**：
   - `PlayerEquipmentV1System::Commit` 与 `PlayerCraftSystem::CraftSkillBook` 在提交前调用 `PlayerMailOutboxSystem::PrepareProxyFeePayout(buyer, masterId, netGold, clientRequestId, buyerName, preparedMail)`：检查发件器已配置、买家 `PlayerMailOutboxComp` 存在且未满（`< 32`）、从 `txlog` 号段分配唯一 `request_id`。
   - 失败（发件器未配置/号段暂缺/队列已满）在任何资产修改前直接拒单，不欠发不出之账。
   - 提交段内与扣料、扣流通银两、记录 `ClientRequestLedgerComp` 同帧调用 `CommitPreparedProxyFee`，写入 `PlayerMailOutboxComp`（同属 WALLET 持久组 group=7，与扣款同库事务提交）。
3. **落盘围栏后的幂等投递与 `asset_op` 入账**：
   - 买家存档快照确认提交（`IsSnapshotCommitted`）后，`PlayerMailOutboxSystem::Tick()` 重建确定性 `mailpb::SendMailRequest`（`sender_kind = 5 ("battle")`，`recipient_player_id = entry.recipient_player_id != 0 ? entry.recipient_player_id : ownerPlayerId`，`attachments.currencies` 携带 `{GOLD, netGold}`），经 `MailAdmin.SendPersonalMail` 幂等发信。
   - `go/mail` / `game-mail` / Python `mail` 将个人邮件落库；宗师上线后领取邮件附件，邮件服务写入 `mail_asset_op`（`ASSET_OP_STREAM_SYSTEM_CREDIT`），由投递工作器签名调用 `SceneNodeGrpc.AssetCredit`（`asset_op`）原子入账流通银两。
   - **买家离场**（2026-12-25）：退出存盘提交之后、实体销毁之前，还欠宗师的当场各寄一次，条目照样留在存档里。原来只在买家在线时寄，他找人代打之后马上下线、再也不上线，宗师就永远收不到这一笔。规则与边界见 [battle-overflow-mail.md](battle-overflow-mail.md) §5 末条。
   - **已删角终止处理**：若收件宗师在挂单后已删角，邮件服务返回 `kMailRecipientDeleted`；`ClassifySend` 识别为不可重试终态 `kTerminalDrop`，打印带 `player_id / recipient_player_id / request_id / amount` 的 WARN 审计日志并摘除该条目，防止阻塞买家出箱。
4. **Java / Python 一致实现**：
   - Java：在 `PlayerState`（`game-player-store`）新增 `PlayerMailOutboxState mail_outbox`（与钱包/背包同事务存盘），新增轻量 `CraftProxyStallDirectory` 与 `CraftProxyPayoutOutbox`（对接 `MailAdminService.sendPersonalMail`，默认可注入桩供单测验证完整异步发信与重试/删除）。
   - Python：同步 `player_mail_outbox_comp.proto` 后扩展既有 `SceneMailOutbox`（支持 `recipient_player_id`、`currencies`、`prepare_proxy_fee`），在 `scene_equip_craft.py` 与 `scene_skill_craft.py` 统一接入共享目录与异步出箱。

### 2.3 控辅强化公平受益（纯规则单一事实源）
在 `cpp/libs/services/scene/player/system/equip_attribute_rules.h` 定义唯一规则并逐字同步至 Java `EquipmentRules.java` 与 Python `scene_player.py`/`scene_equip_craft.py`：
- `EnhancesBaseAttribute(profile, effect, parameter)`：
  - `kLegacy`: `true`
  - `kV1Basic`: `kBothAttacks` 或 `kDerivedFlat` 且参数为 `kMaxHealth / kPhysicalAttack / kMagicAttack / kDefense`（**`kSpeed` 恒为 `false`**）。
  - 其他 profile: `false`。
- `V1FixedAffixEnhanceSharePermyriad(profile, affixEffect)`：
  - `kV1Basic` + `effect in {5, 6}`（治疗/护盾）：`5000`（50% 强化份额）。
  - `kV1Basic` + `effect == 11`（障碍命中）：`2500`（25% 强化份额）。
  - 其余一律 `0`（含 `effect == 4` 速度、`effect in {1, 2}` 攻强百分比）。
- `ScaleV1FixedAffixByEnhance(profile, affixEffect, qualityScaledBps, enhanceBonusPermyriad)`：
  - `effectiveBonus = enhanceBonusPermyriad * share / 10000`
  - 返回 `ScaleByPermyriad(qualityScaledBps, effectiveBonus)`（向下取整、防溢出）。
- `MaxV1FixedAffixEffectiveCap(affixEffect, baseSourceCap)`：
  - 按 `+11` 顶配强化（`2400`）算对应通道最大有效上限：`effect 5/6` -> `3200 -> 3584`；`effect 11` -> `1600 -> 1696`；其余不变。
- `CollectEffects`（C++ `PlayerEquipmentV1System::CollectEffects` / Java `FixedEquipmentEffects.collect` / Python `scene_equip_craft.py`）：
  - 对穿戴的 `kV1Basic` 装备按有效强化等级取 `enhanceBonusPermyriad`，对每条固定词条在品相缩放后再调用 `ScaleV1FixedAffixByEnhance`。
  - 同一通道的聚合上限取 `ScaleV1FixedAffixByEnhance(kV1Basic, effect, baseMinCap, maxEnhanceOnChannel)`，既确保零强化件维持原上限 `3200/1600`，也确保 4 件全套控辅冲 `+10/+11` 不被旧上限吞掉收益。
  - `support_sources` 中每条记录写入增强后的 `raw_bonus_bps` 与更新后的 `source_cap_bps`，保证 `ValidEquipmentSources`（逐条有效和 == 总值）恒为 `true`。
- 展示一致性（`FillDisplay`）：已安装固定词条在 `BagItemInfo.fixed_affix_slots[].selected.value_bps` 展示当前生效值（含强化克制增益），与面板/战斗完全同口径。

---

## 3. 思想分析

1. **复用既有一等公民设施，拒绝另起炉灶**：代打分红不绕开 `asset_op`、不新开写库路径、不破坏 I6 单流单一写者，直接借道已跑通 SQL 提交围栏的 `PlayerMailOutboxComp -> MailAdmin -> mail_asset_op -> AssetCredit` 链路；摊位目录复用 `ControlFamily::kSceneControl` 与 `CraftProxyStallInfo` 现有结构。
2. **所有数值口径归口单一纯规则头**：控辅强化份额、速度零放大红线与上限推导全部收敛到 `equip_attribute_rules.h`（无 ECS/网络依赖），三服逐字对照实现，避免展示、属性重算与战斗校验分叉。
3. **克制平衡而非数值膨胀**：控辅不按 100% 放大（避免奶盾过量拉长回合或控场突破封顶），采用 50%（奶盾，满套 +11 仅多 +3.84%）与 25%（控场命中，满套 +11 仅多 +0.96 百分点且受 85% 硬顶）两档克制系数，同时锁死“速度永不强化”。

---

## 4. 漏洞分析

| 风险点 | 成因 | 阻断设计 |
|---|---|---|
| 买家扣银两后进程崩溃导致宗师收不到分红，或未扣款却发了分红 | 跨玩家双写无分布式事务 | 出箱条目落在买家 `PlayerMailOutboxComp`（WALLET 组与扣款同事务提交），且 `Tick` 严格等待 `IsSnapshotCommitted` 确认已落盘后才发信；`MailAdmin` 按 `(sender_kind, request_id)` 幂等判重。 |
| 重复点击/网络重试导致给宗师多发一笔 95% 分红 | 客户端重放同一 `client_request_id` | `ClientRequestLedgerComp` 先行幂等拦截重放，重放路径不进入提交段、不追加出箱条目。 |
| 宗师关摊后缓存尚未刷新（最多 5 秒窗口）被下单 | 跨节点定时拉取延迟 | 宗师本节点关摊立刻 `HDEL` + 清本地缓存；同节点下单实时复核实体状态；跨节点最多 5 秒窗口内按买家预览确认的旧合法报价成交，宗师照常按该报价收取 95% 净分成，无资产损失。*（2026-12-19 修订：「最多 5 秒」只在这次 `HDEL` / `HSET` 确实写进了 Redis 时成立。原先写入丢了没人重发，窗口实际没有上限，要等宗师下一次开关摊或登录。已修，见第 7 节。）* |
| 离线宗师删角后买家出箱永远卡死重试 | `go/mail` 返回 `kMailRecipientDeleted` | `mail_outbox_rules::ClassifySend` 将 `kMailRecipientDeleted` 判为终态放弃（`kTerminalDrop`），打 WARN 审计日志并摘除条目，不阻塞买家后续战斗溢出/代打邮件。 |
| 分红邮件已建、买家出箱条目的删除没落盘，买家 37 天后才上线重寄，宗师再领一次（数据覆写审计 r2-craft#3） | 收件人是另一名在线玩家；邮件清理开删除模式时判重行在有效期 + 保留期后被删 | `go/mail` 的判重依据改放不随清理删除的收据表 `mail_request_receipt`，同一 `request_id` 隔多久重寄都只回原邮件（[mail-system.md](mail-system.md) §2.4.1，2026-11-26 已落码未编译）。 |
| 绑定银两借代打洗成宗师流通银两 | `proxyFeeGold` 若允许扣绑定银两则洗白 | `proxyFeeGold` 仍 100% 走 `strictGold`（仅扣流通银两 `kCurrencyGold`），5% 销毁，95% 经邮件发放流通银两，T/B 防洗白红线零松动。 |
| 4 件套纯奶/纯控冲 +11 被旧 `3200/1600` 上限截成 0 收益 | 旧 `source_cap` 恰好等于 `4 * 800` / `4 * 400` | 有效上限随强化共享系数放宽至 `3584` / `1696`，战斗 `MaximumEffectiveSourceBps` 同步放宽，且 `ValidEquipmentSources` 保持严格恒等。 |
| V1 鞋子速度在 Java/Python 被强化误放大 | Java/Python 此前漏判 `EnhancesBaseAttribute` | 三服同步收口 `EnhancesBaseAttribute` 并新增 V1 鞋子 +10/+11 速度恒定回归单测。 |
| 异步回调悬空实体 / 裸指针成员违规 | 新增 Redis 定时刷新与回调 | 目录回调零捕获仅写全局缓存，不持有 `entt::entity` 或裸指针成员；通过 `test_cpp_no_raw_pointer_member.py` 门禁检查。 |

---

## 5. 步骤分析

1. **设计落盘与索引刷新**：落地本设计文档并运行 `gen_docs_index.py`。
2. **C++/Go 权威仓实施**：
   - 更新 `player_mail_outbox_comp.proto`，运行 `proto-gen-run` 刷新生成码与 `persist_schema_gen.txt`。
   - 升级 `mail_outbox_rules.h`、`player_mail_outbox.{h,cpp}` 支持指定收件人、货币附件、`kCraftProxyFee` 来源与删角终态摘除。
   - 新增 `craft_proxy_stall_directory.{h,cpp}`（共享目录 + 控制集群 Redis `HSET/HDEL/HGETALL` + EventLoop 刷新），接入 `scene/main.cpp`、`player_database_loader.cpp`、`player_craft.cpp` 与 `player_equipment_v1.cpp`。
   - 升级 `equip_attribute_rules.h`、`equipment_battle_rules.h`、`equipment_battle_effects.cpp`、`support_effect_rules.h`、`player_equipment_v1.cpp` 实现控辅强化克制受益与速度零放大守卫。
   - 补齐/更新 C++ 单元测试，执行裸指针静态检查、串行 MSBuild (`/m:1`) 编译与 GTest/Go 测试。
3. **Java 仓同步实施**：
   - 同步合约 `ContractSync`，更新 `RedisKeys.java`、`PlayerState` 出箱字段、`EquipmentRules.java`、`EquipmentDisplay.java`、`FixedEquipmentEffects.java`、`BattleEquipment.java`、`EquipmentCombatRules.java`、`CraftProxyStallDirectory`、`CraftProxyPayoutOutbox`、`EquipmentCraftService.java`、`SkillCraftService.java`、`SceneNode.java`。
   - 补齐/更新 JUnit 测试并更新 `PARITY.md`，执行 Maven 测试验证。
4. **Python 仓同步实施**：
   - 同步 `player_mail_outbox_comp.proto` 并重建协议，升级 `scene_mail_outbox.py`、`scene_player.py`、`scene_assets.py`、`scene_equip_craft.py`、`scene_skill_craft.py`、`battle_dropin_effects.py`。
   - 补齐/更新 pytest 用例并执行测试验证。
5. **客户端核查与收尾**：确认无客户端协议破坏项，核对全部改动 `git status`/`git diff` 不污染既有未提交改动。

---

## 6. 执行步骤

- [x] 写入设计文档并运行 `python tools/scripts/gen_docs_index.py`
- [x] 更新 `player_mail_outbox_comp.proto` 并运行 `proto-gen-run`
- [x] C++ 实现 `mail_outbox_rules.h` / `player_mail_outbox.{h,cpp}` 货币与指定收件人支持
- [x] C++ 实现共享目录同步并接入 `player_equipment_v1.cpp` / `player_craft.cpp` / `player_database_loader.cpp` / `scene/main.cpp`
- [x] C++ 实现 `equip_attribute_rules.h` 控辅强化受益与战斗/支持预览/展示一致性
- [x] C++ 补齐单元测试、跑 `test_cpp_no_raw_pointer_member.py`、串行编译与全量相关单测 + Go 单测
- [x] Java 同步实现两项功能、补齐 JUnit 测试、更新 `PARITY.md` 并通过 Maven 测试
- [x] Python 同步实现两项功能、补齐 pytest 用例并通过测试
- [x] 核查客户端与跨仓回归，输出验证报告

---

## 7. 目录的写入要确认、在线宗师按实体对账（2026-12-19；未编译、未测试）

### 7.1 需求分析

宗师的摊位条款（手工费、「同队免费」开关、开没开摊）以他自己的存档为准。别的 scene 节点看不到他的存档，只看共享目录。目录由宗师所在的节点写：开关摊、登录、本节点成交一单时各写一次。

2026-12-19 复核同队免费那批改动时查到，这次写入是发了就不管：

| 丢在哪 | 原先的处理 |
|---|---|
| 发的那一刻 Redis 没连上 | 直接跳过，日志都没有 |
| 命令发出去了，应答回来之前断连 | 结果未知，不重发 |
| Redis 集群正在切主，重试预算用完 | 同上 |

Redis 客户端明确不替业务重发结果未知的命令（`redis_cluster_client.h` 的命令契约），所以这是业务自己要管的事。丢一次的后果：

- 宗师涨了价，别的节点一直按旧价成交。
- 宗师关了「同队免费」，别的节点上的队友一直免费。
- 宗师收了摊，别的节点上照样能下单。

这些要等宗师下一次开关摊、登录，或者本节点正好成交一单，才会被顺带的那次写入改正；他要是改完就下线，就一直错到下次登录。第 4 节写的「最多 5 秒窗口」因此不成立。

还有两种情形，写入明明成功了，目录也是旧的：

- 宗师换节点前后，旧节点和新节点各写了一次，到达 Redis 的顺序反了。
- Redis 主从切换，丢掉了已经应答过的写入。

另外，有些字段变了根本不触发写入：宗师改名、宗师自己打出极品（口碑里的极品数）。

要达到的结果：只要宗师的条款变了，目录最终一定跟上，Redis 恢复之后有明确的时限；而且不会出现两个节点来回覆盖的情况。

### 7.2 设计分析

三件事，都在 `player_craft.cpp`：

1. **每次发布先记下，Redis 确认写下才摘掉**（`PublishStallUntilConfirmed`）。记的是「目录里这名宗师该是什么」：一份序列化好的摊位，或者「该删掉」。同一名宗师只留最新的一次。
2. **没确认的，定时器每一拍（5 秒）重发**（`ResendUnconfirmedStallPublishes`）。宗师已经离开本节点（下线、换节点）也照发，直到确认。重发排在这一拍的整表读之前：同一个键的命令按调用顺序执行，读回来的目录已经含这些写入。
3. **每次整表读回，本节点在线的宗师按实体对账**（`ReconcileLocalStallsWithDirectory`）。目录里他的条目和实体此刻的摊位对不上，就照实体再发布一次；实体说没开摊而目录里还挂着，就删掉。只有本节点可以写的实体才对账，冻结、交接、退出中的不算。

各种情形由哪一条收敛：

| 情形 | 由谁改正 | 多久 |
|---|---|---|
| 发布时 Redis 不通、结果未知 | 第 2 条重发 | Redis 恢复后的下一拍 |
| 宗师改完条款、发布还没确认就离开本节点 | 第 2 条：本节点继续替他重发 | 同上 |
| 两个节点的写入到达顺序反了 | 第 3 条：他现在所在的节点对账 | 一个刷新周期 |
| Redis 主从切换丢了已确认的写入，宗师在线 | 第 3 条 | 一个刷新周期 |
| 改名、自己打出极品，没有触发发布 | 第 3 条 | 一个刷新周期 |
| 宗师收了摊，删除丢了 | 第 2 条重发；在线时第 3 条也会删 | 同上 |

目录的 Redis 布局、条目格式、5 秒刷新都没变，协议没有改动。

### 7.3 思想分析

- **目录仍然是宗师存档的投影，不是权威。** 投影靠两样东西跟上权威：变化时的通知（发布），加上周期性的核对（对账）。通知会丢，所以不能只有通知。这和 scene 缓存的组队成员关系是同一个思路（[team-system.md](team-system.md) §F.2 末「组队读什么时候再读」）。
- **「发布送到了没有」看 Redis 的应答，不靠读回来比。** 对离开了本节点的宗师，读回来发现目录和自己记的不一样，分不清是自己的写入丢了，还是宗师已经在别的节点改了新条款。按「不一样就再写」做，两个节点会没完没了地来回覆盖。看应答就不会：应答到了就算送到，摘掉记录，之后不再碰这名宗师的条目。
- **「目录对不对」只由此刻可以写这名宗师的实体来判。** 一名玩家同一时刻只有一个可写的实体（归属代次保证），所以对账的一方始终只有一个，不会打架。冻结、交接、退出中的实体手里可能已经是旧状态，不参与。
- **确认只认最新那次发布。** 每次发布带一个本线程递增的序号。旧发布的确认迟到时，这名宗师可能已经有了新的发布，不能把新的那次摘掉。
- **不给条目加版本号，不用 Lua 做比较再写。** 第 1 到 3 条合起来已经保证收敛，剩下的只是「短暂被旧内容盖住、一个周期内改回」。加版本号要改客户端可见的消息，三个版本的服务器都要跟着改。

没有采用的做法：

| 做法 | 为什么不用 |
|---|---|
| 只重发、不对账 | 到达顺序反了、Redis 丢了已确认的写入，这两种没有哪次发布是「没确认」的，重发管不到 |
| 只对账、不重发 | 宗师改完就下线，本节点没有他的实体，没人替他对账 |
| 离开的宗师也「读回来不一样就再写」 | 分不清谁新谁旧，和他的新节点来回覆盖 |
| 改条款时等 Redis 确认了才回包，下单时现读目录 | **2026-12-21 修订：后半句「下单时现读目录」已经采用，见第 8 节。** 原先的理由是「改条款和跨节点下单从此都依赖 Redis 在线，Redis 抖动时下单照旧按最后一次读到的条款成交」，这是拿可用性换一致性，和本项目的优先级相反，作废。前半句「改条款时等确认了才回包」仍然不做，理由换成第 8.3 节那一条设计上的对比，不再是可用性 |
| 买家节点每次下单去问宗师所在的节点 | 宗师可能不在线（摊位离线照常营业），在线时也要多一条节点间调用和寻址 |

### 7.4 漏洞分析

1. **离开的宗师那次迟到的重发，盖掉了他在新节点的发布。** 会发生，条件是旧节点连不上 Redis 的时间里，宗师已经在新节点上线并且改了条款。旧节点的写入只成功一次（确认即止），新节点下一次对账把它改回来，最长一个刷新周期。
2. **旧确认摘掉新发布。** 发布序号挡住。单测覆盖：先发的那次后确认，新的发布仍然被重发。
3. **Redis 长时间不通，记录越积越多。** 每名宗师只留最新一次；登录时对没开摊的玩家也会记一条「该删掉」，所以上限是这段时间里在本节点登录过或改过摊位的玩家数，每条几十字节。恢复后的那一拍一次发完；超过 Redis 客户端排队上限的，那一条当场返回没发出去，留到下一拍。
4. **日志和计数。** 连续第二拍还有没确认的发布时记一行 WARN `metric=craft_proxy_stall_publish_unconfirmed count=…`，之后每分钟一行；对账改了东西时每拍一行 INFO `metric=craft_proxy_stall_reconciled republished=… removed=…`。后者平时偶尔会有：宗师改名、自己打出极品、发布和整表读正好交错。持续每拍都有才是问题。
5. **对账每 5 秒遍历本节点全部玩家。** 没开摊、目录里也没有的玩家只查一次组件、一次映射就跳过，这是绝大多数；只有开着摊的才构造快照比较。
6. **宗师不在线时，下面两种情形改不了**，都在他下一次登录时改正（登录本来就会发布一次）。2026-12-21 修订：结论不变，理由重写在第 8.4 节第 5 条——不是因为「要同时碰上两次故障」，而是这两种情形下成交的每一单都没有受损的一方，把它们改成拒单或同步等待都换不来任何资产上的保证：
   - 节点在 Redis 不通期间退出，而宗师在那之前已经离开。没确认的记录只在内存里，随进程没了。要修就得有一份持久化的待发记录，或者让别的节点能读宗师的存档。前者要给宗师的存档加一张发件表并在别的节点上有人消费，后者破坏「存档只有归属节点读写」，为这样一个要同时碰上两次故障的情形都不值得。
   - Redis 主从切换丢了已确认的写入。没有任何一方知道它丢了。
7. **跨节点仍然有最长一个刷新周期（5 秒）的传播时间。** ~~这是保留的设计，不是遗留问题~~。**2026-12-21 修订：对下单不再成立，已经改掉，见第 8 节。** 当时的说法是「目录是一块公告牌，下单按牌上的条款成交，缩到零的代价是把下单绑上 Redis 的可用性」。复核时发现这条理由站不住：同一个定价决定的另一半输入（队伍名单）12-18 起就是为每条请求现读的，读不到就不免费；摊位条款却还在用 5 秒前的缓存，等于每次改价、关免费、收摊之后的 5 秒里，别的节点都在按旧条款成交——这是正常运行时每次都会出现的窗口，不是故障时才有。现在 5 秒这个数只管摊位**列表**的展示，不管成交。

### 7.5 水平扩展

没确认的记录、对账都是节点本地的，不需要协调者。宗师换到哪个节点，哪个节点就接手对账；旧节点最多替他把离开前的最后一次发布送到。加节点不增加 Redis 的写入，每个节点每 5 秒还是一次整表读。

### 7.6 步骤分析与执行步骤

| 步骤 | 文件 |
|---|---|
| 发布记下、确认才摘、每拍重发、整表读回时对账 | `cpp/libs/services/scene/player/system/player_craft.cpp`（`PublishStallToRedis`、`RemoveStallFromRedis` 两个函数的调用点不变） |
| 目录写出口做成可替换的函数，另加三个单测入口 | `cpp/libs/services/scene/player/system/player_craft.h`（`ProxyStallDirectoryWriter`、`SetProxyStallDirectoryWriterForTest`、`ApplyProxyStallDirectoryReadForTest`、`ResendUnconfirmedProxyStallPublishesForTest`） |
| 单测 | `cpp/tests/bag_test/player_craft_quality_test.cpp` 的 `ProxyStallDirectoryWritesAreResentUntilConfirmedAndOnlineMastersAreReconciled` |

验证（未编译、未运行）：上面那条单测用内存里的写出口走完七段——连不上时先记着、连上后补发、旧确认不算数、结果未知接着重发、宗师离开后照发、整表读回时的四种对账（一致不动、缺了补发、旧条款改回、冻结的实体不参与）、收摊后目录残留被删。交给 Gemini 编译并跑 `bag_test`；联机时可以停掉控制集群 Redis 几秒、让宗师在这期间改价，恢复后看别的节点上的列表在 10 秒内变成新价，scene 日志里有上面那行 WARN 且随后不再出现。

### 7.7 Java / Python 版

Java 版已做（2026-12-23，未编译），见 Java 仓 `docs/design/craft-proxy-orders.md`。Python 版待做。

## 8. 下单现读目录（2026-12-21；未编译、未测试）

### 8.1 需求分析

找宗师代工的一单，价钱由两样东西决定：

| 输入 | 权威在哪 | 12-21 之前下单时用的是什么 |
|---|---|---|
| 买家和宗师是不是同队（同队可以免费） | match 的组队权威 | 入口为这条请求现读的名单（12-18 起） |
| 宗师的摊位条款：手工费、「同队免费」开关、开没开摊 | 宗师的存档；别的节点只能看共享目录 | 本节点每 5 秒整表刷一次的目录缓存 |

第二行就是问题。宗师在节点 A 把手工费从 60 改成 100、关掉「同队免费」或者收了摊，目录在一毫秒内就是新的（第 7 节保证它一定写得上），可是节点 B 上的买家在接下来最长 5 秒里下的单，仍然按 B 缓存里的旧条款成交。买家的愿付上限只保护买家不多付，保护不了宗师：按旧的低价成交、给已经取消免费的队友免费、给已经收摊的宗师接单，愿付上限都不会拦。

这不是故障时才有的窗口。每一次改条款之后都有，时长是 0 到 5 秒均匀分布。

要达到的结果：**宗师不在本节点时，一单按哪份条款成交，只能是为这条请求刚从目录读到的那一份；读不到就不成交。** 本节点的缓存只用来出摊位列表。

### 8.2 设计分析

一句话：**用同步能拿到的最权威的那一份——宗师在本节点就看实体，不在就看为这条请求现读的目录条目；周期缓存永远不参与成交。**

做法和 12-18 的「按成员关系放行或定价：先读权威再派发」（[team-system.md](team-system.md) §F.2 末）是同一个：handler 保持同步，读发生在它开始之前，结果装进一个只在这次调用里有效的对象。

1. **入口知道要读谁。** `scene_team_roster_gate::ProxyMasterNamedBy(method, request)` 从三种代工请求（装备代打的预览和提交、技能书代制）里取出点名的宗师号，没点名就是 0。原来「要不要读名单」里的那三条判断改成复用它。
2. **入口读两次，名单在前、摊位在后。** `HoldForReadsBeforeDispatch` 先读组队权威，在它的完成回调里发一条 `HGET <目录键> <宗师号>`，在 HGET 的应答回调里直接从头再走一遍入口并同步执行 handler。
3. **结果装进 `ProxyStallForRequest`**（`proxy_stall_for_request.h`，和 `TeamRosterForRequest` 同一做法：栈上对象、线程局部、不进 registry、析构时恢复原值）。它有三种回答：没读过、目录说没有摊位、目录说挂着这份摊位。
4. **`ResolveSharedProxyStall` 是下单取条款的唯一入口**（预览、提交时的复核、技能书代制、代制提交时的复核，四个调用点都走它）。它现在这样判：

   | 宗师在哪 | 按什么成交 |
   |---|---|
   | 在本节点，实体可写 | 实体此刻的摊位（比目录更准，不需要读） |
   | 在本节点，实体冻结、交接或退出中 | 不成交（原有规则，没变） |
   | 不在本节点，为这条请求读到了摊位 | 读到的这一份；顺手写回缓存 |
   | 不在本节点，目录说没有他 | 不成交；顺手把缓存里的他摘掉 |
   | 不在本节点，没读到（没读、Redis 不通、超过期限） | 不成交，**不回退到缓存** |

   后两行都回 `kEquipProxyMasterUnavailable`，客户端原本就处理这个码，协议和 tip 都没有新增。
5. **读有期限。** `kProxyStallReadForRequestDeadline` = 300 毫秒。正常一次 HGET 一毫秒上下；Redis 客户端在集群切换时会替一条命令重试到 10 秒，请求等不了那么久。应答和期限谁先到算谁的，后到的那个找不到记录、什么都不做（`AnswerStallRead` 按序号对号）。

读取顺序为什么是「名单在前、摊位在后」。两次读只能一前一后，先读的那一份到成交时已经旧了「后一次读的耗时」：

| 顺序 | 名单最多旧 | 摊位条款最多旧 |
|---|---|---|
| 先名单、后摊位（采用） | 300 毫秒（摊位读的期限） | 一次 Redis 应答在路上的时间 |
| 先摊位、后名单 | 一次 gRPC 应答在路上的时间 | 1500 毫秒（名单读的期限） |

第一种两样都不超过 300 毫秒，正常情况下名单只旧一毫秒左右。这个上界是代码里的事实，不是估计：HGET 的应答回调里同步调用 `DispatchAfterReads`，它同步调用 handler，中间没有任何等待。

入口为什么不先判断「宗师在不在本节点」来省掉这次读：读名单要等一会儿，等的时候宗师可能离开本节点，那时就没有条目可用，只能白白拒掉这一单。每条代工请求多一次 HGET，换来没有这个竞态，划算。反过来的竞态（读的时候宗师不在本节点，派发的时候他来了）由第 4 条的第一行处理：实体优先。

### 8.3 思想分析

- **定价的每一样输入，都要么是本节点的权威，要么是为这条请求现读的。** 这是 12-18 那条规则的补全。那次只做了名单，漏了条款；这次复核才看出同一个决定里有一半还在用缓存。以后再有「按别处的状态收钱或放行」的请求，先把输入列成上面 8.1 那样的表，逐行问「下单时用的是哪一份」。
- **缓存只用来展示，不用来决定。** 列表旧 5 秒，买家看到旧价，点下去时服务端按现读的价算；比买家愿付的上限高就拒（`kEquipProxyFeeChanged`），客户端刷新列表。旧数据最多让人多点一次，不会让任何一方按自己没同意的价成交。
- **读不到就不做，不拿旧的顶上。** 目录读不到时，本节点宗师的摊位照常接单，只有跨节点和离线宗师的摊位暂时下不了单。Redis 不通时拒单是安全的方向；按缓存成交则是在最不确定的时候做最不该做的事。
- **顺手把读到的结果写回缓存。** 买家被拒之后会刷新列表。那时列表里的这名宗师应该已经是刚读到的样子，而不是再等一个刷新周期。

**宗师改条款时，要不要等目录确认了才回包？** 这是 12-19 留下、这次重新判断的一条。三种做法：

| 做法 | Redis 正常时 | 宗师所在节点一时写不进 Redis 时 |
|---|---|---|
| A. 当场生效，发布记着重发（现状） | 目录一毫秒内是新的 | 本节点立刻按新条款；别的节点按旧条款，直到恢复后的下一拍。宗师被告知成功 |
| B. 目录没确认就拒绝这次改动 | 多等一毫秒 | 改动不生效，宗师被告知失败。**所有节点（包括本节点）继续按旧条款成交**，直到宗师手动重试成功 |
| C. 当场生效，但扣着回包等确认，超时就回「已保存，同步中」 | 多等一毫秒 | 和 A 一样，只是宗师多看到一行提示 |

采用 A，理由是设计上的，不是概率上的：

1. 拒绝或拖住宗师的改动，并不能让别的节点早一点看到它，只改变宗师被告知什么。
2. B 在故障期间让**更多**的单按宗师已经不想要的条款成交（连本节点的也是），而且恢复之后不会自己好，要等宗师想起来重试。A 恢复之后自己收敛到宗师的意图。
3. C 多出来的那行提示，宗师看了也做不了什么。能做事的是运维，所以这个信号走日志（第 7.4 节第 4 条的 `craft_proxy_stall_publish_unconfirmed`），不走玩家界面。C 还要给入口加一种「handler 跑完之后扣住回包」的机制、一个新 tip、客户端的处理。
4. 等确认也消不掉「结果未知」：命令发出去、应答没回来，目录可能已经是新的。这种时候无论告诉宗师成功还是失败都可能是错的，最后还是靠第 7 节的重发和对账收敛。
5. 最要紧的一条：**这段时间里按旧条款成交的单，没有受损的一方**（第 8.4 节第 5 条）。

没有采用的做法：

| 做法 | 为什么不用 |
|---|---|
| 把 5 秒刷新改成 1 秒 | 窗口变小，不是没有；整表读的次数乘 5。问题的性质没变 |
| 订阅 Redis 的变更通知，实时更新缓存 | 通知会丢、会迟到，仍然是缓存，成交时仍然不知道手里这份是不是最新 |
| 买家节点每次下单去问宗师所在的节点 | 宗师可能不在线；在线时要寻址、要多一条节点间调用。目录本来就是宗师那边写出来给别的节点读的 |
| 给目录条目加租约（在线宗师的条目每拍续一次，过期的不许下单） | 能把故障窗口也变成拒单，但要改条目格式、每拍每个摊位一次写入，而它挡掉的那些单没有受损的一方（同上），不值得 |
| handler 改成异步，在里面自己读 | 请求号台账要加「处理中」状态（`client_request_ledger.h`），所有代工路径都要改成两段。入口读的做法 handler 一行都不用变 |

### 8.4 漏洞分析

1. **从 Redis 作答到成交之间的这一小段。** 任何「先读再做」都有。这里它等于一次应答从 Redis 到 scene 的时间，中间没有别的等待（见 8.2 的顺序表）。宗师的改动如果正好落在这一小段里，这一单按改动之前的条款成交——和这一单早到一毫秒是同一回事，谁也分辨不出来。
2. **读不到的时候。** 三种：没发出去（`not_sent`，Redis 没连上）、没有结论（`no_answer`，应答为空或 Redis 报错）、超过期限（`deadline`）。都拒单，各记一行 WARN `metric=craft_proxy_stall_read_unanswered reason=… master_id=…`。这行日志持续出现，说明控制集群 Redis 有问题，或者同一个 slot 上排队太长（下一条）。
3. **同一个 slot 上的排队。** 目录键、口碑台账、热榜的小时桶都带同一个 `{ctl:<区号>}` 标签，落在同一个 slot；Redis 客户端同一个 slot 同时只有一条命令在途，其余在本地按调用顺序排队（`redis_cluster_client.h`）。所以这次 HGET 排在本节点当时所有控制键命令的后面。正常每条一毫秒以内，队列是空的。队列长到 300 毫秒都轮不到时，跨节点的代工单开始被拒——这是该拒的时候：说明 Redis 这条路已经跟不上了。**这条上限先按「一个 slot 串行」这个现成的保证定，没有压测数据支持再放宽；真到了那一步，办法是把目录读挪到单独的连接上，不是放宽期限。**
4. **每条代工请求多等多久。** 多一次 HGET，一毫秒上下；最坏 300 毫秒。连同名单那次读，最坏 1800 毫秒，小于 gate 场景 lane 的等待上限 2000 毫秒（`client_scene_lane.h` 的 `kMaxSceneLaneWait`）。三个数在三个文件里，没有哪个编译单元同时看得到它们，所以靠三处互相指着的注释和 [client-scene-request-handoff-hold.md](client-scene-request-handoff-hold.md) 的不变量 I7 维持；改其中任何一个都要一起看。
5. **仍然会按旧条款成交的情形，以及为什么留着。** 都发生在「宗师所在的节点没能把改动写进目录」的时候：
   - 那个节点一时连不上 Redis。恢复后的下一拍重发（第 7 节），在那之前别的节点读到的是旧条目。
   - 那个节点在写进去之前退出了，而宗师已经离开。到宗师下次登录时改正（登录会发布）。
   - Redis 主从切换丢了已经确认的写入。宗师在线时一个刷新周期内对账改回，不在线时到下次登录。

   留着的理由：**代工不消耗宗师的任何东西。** 一单的账是买家付材料、基础费和手工费，宗师收到税后的手工费（走邮件发件箱），外加口碑计数；没有任何一项是从宗师身上扣的，也没有每日接单上限之类会被占掉的额度（`player_equipment_v1.cpp` 提交路径、`player_craft.cpp` 的 `CraftSkillBook`、`equip_craft_quality_rules.h` 里都没有）。所以这些情形下成交的每一单：买家付的不超过自己同意的上限，宗师白得一笔自己不久前亲手标出的价钱。没有受损的一方，也就没有哪条资产上的不变量被破坏。把它们改成拒单（租约）或者同步等待（8.3 的 B、C），换来的只是「宗师被告知的和别的节点上发生的完全一致」，代价是 8.3 表里写的那些。

   这个判断依赖「代工不消耗宗师的东西」。**以后要是给宗师加上每日接单上限、体力、材料分担之类的东西，这一条就不再成立，必须回来改成租约或同步确认。** 已在 `ResolveSharedProxyStall` 的声明旁边留了指向本节的注释。
6. **入口那两遍派发没有单测宿主，改由一条冒烟场景守着（同日补）。** `scene_handler.cpp` 在节点层，单测够不着；能测的三块都测了：`ProxyMasterNamedBy`（`cross_zone_test`）、读的期限和恰好一次作答、`ResolveSharedProxyStall` 的五种情形（`bag_test`）。入口把它们接起来的那三十行，以及 `RedisReadProxyStall` 解析真实应答的那一段，只能联机验证。原先 `robot/` 下没有任何场景调用 `SetCraftProxyStall` 或带 `proxy_master_player_id` 下单，这一段没有任何自动化的运行证据。

   补的是 `craft-proxy-smoke`（`robot/craft_proxy_smoke_scenario.go`，已进一键冒烟门禁的运行清单，步骤见该文件头）：没开摊的宗师、不存在的宗师被拒 → 宗师号制书到宗师档、开摊 → 买家在列表里看到 → 愿付上限低于报价被拒 → **宗师下线，买家照样按目录里的条款成交**（书上署宗师的名，银两正好少「制书价 + 手工费」）→ 原样重发按重放作答 → 宗师回来收摊后被拒。写这条场景时定下的三件事：

   - **用「宗师下线」走到「宗师不在本节点」那一支。** 默认起服每个区只有一个 scene，起不出「宗师在另一个节点」。买家所在的节点分不出这两种情形：`ResolveSharedProxyStall` 只看宗师的实体在不在本节点，不在就只认这次现读的条目。所以下线走到的就是跨节点下单走的那段代码，连同开摊时目录写入真的落到 Redis（§7）。
   - **凭什么说成交用的是目录里的条款：宗师必须正式下线，并等到 LeaveGame 的回包。** 服务端不给别的玩家「某人已下线」的信号，只能从宗师的下线方式推出来。gate 把 LeaveGame 发往 login 之前，先替这条会话通知 scene 立即退出（`gate_scene_entry::OnClientLeaveGame`，原因 `EXIT_GAME_REASON_LOGOUT`）；所以回包到手时退出通知早已发出，买家此后发的请求排在它后面（两人在同一个 gate 上时走同一条 gate → scene 连接，先后有保证；同区多个 gate 时场景另等 1 秒）。退出一开始宗师的实体就不可写，下单被拒成「宗师暂不可用」（`ResolveSharedProxyStall` 不回退到目录）；实体销毁之后，条款只能来自这次现读的条目。所以回包之后拿到的「费用变了」只可能出自目录，场景轮询到这个答复才去成交。

     **不发 LeaveGame 直接断开是个坑，现成的收尾写法正好踩在上面。** 多数冒烟的收尾是「发 LeaveGame 不等回包，马上关连接」，LeaveGame 可能没送到；scene 只看到断线，就按断线保留把角色留在原地 25 秒（`connection_lost_hold.h`，`EXIT_GAME_REASON_DISCONNECTED`），这期间实体照常可写。那样的话买家下单走的是「宗师在本节点」那一支，场景会照样全绿，却一行目录的代码都没测到。所以这里用的是等回包的下线（写法同 `robot/currency_topup_scenario.go` 的 `currencyTopupLeave`），回包没来或带错误码就在 `7-master-leave` 这一步失败，不往下走。以后别的冒烟要靠「某人已经不在节点上」做判断，也得这样下线。
   - **不为冒烟加 GM 入口。** 没有把熟练度直接设成宗师的 GM 指令。场景让宗师号用 GM 发的残页和银两亲自制书，制到档位变成宗师为止（现行数值 60 本，约 20 秒）。加一条「设熟练度」的 GM 协议能省这 20 秒，代价是多一个只为测试存在的写入口，不值。制书的价钱从服务端回的卷宗目录里读，要制多少本由档位决定，场景里不写死配表里的数。

   **它测不到的**：宗师在另一个节点上改了条款，本节点的下一单立刻按新条款成交。这要同一个区起两个 scene 节点，仍是 8.6 验证第 3 步的联机手验。另外，这条场景和本节的服务端改动一样还没有编译、没有跑过；在它实际跑绿之前，这一段仍然没有运行证据。
7. **等读的时候同一个请求号重发。** 和名单那次读一样：handler 同步执行，读在它之前；重发要么在 gate 排在这条后面，要么各自读完再逐条执行，后执行的那条按台账重放作答。台账不需要「处理中」状态。

### 8.5 水平扩展

每个 scene 节点各自读，不需要协调者。读的次数等于跨节点代工单的次数，不随节点数增加。目录还是那一张每区一个的 Hash，按宗师号一次 HGET，和目录里有多少摊位无关（整表读才和摊位数成正比，那个仍然是每节点 5 秒一次）。

### 8.6 步骤分析与执行步骤

| 步骤 | 文件 |
|---|---|
| 请求级的摊位条目 | `cpp/libs/services/scene/player/system/proxy_stall_for_request.h`（新） |
| 单条读出口、期限、恰好一次作答；下单只认现读的条目 | `cpp/libs/services/scene/player/system/player_craft.h`、`player_craft.cpp`（`ReadProxyStallForRequest`、`RedisReadProxyStall`、`AnswerStallRead`、`ResolveSharedProxyStall`、`SetProxyStallDirectoryReaderForTest`） |
| 入口知道读谁 | `cpp/nodes/scene/handler/rpc/player/player_team_roster_gate.h`（`ProxyMasterNamedBy`） |
| 入口先读名单、再读摊位、再派发 | `cpp/nodes/scene/handler/rpc/scene_handler.cpp`（`HoldForTeamRosterRead` 改名 `HoldForReadsBeforeDispatch`，`TeamRosterRead` 改名 `ReadsBeforeDispatch`，新增 `DispatchAfterReads`） |
| 三处时限的注释 | `player_craft.h`、`player_team.h`、`cpp/nodes/gate/handler/rpc/client_scene_lane.h` |
| 工程文件 | `cpp/libs/services/scene/scene.vcxproj`、`scene.vcxproj.filters` |
| 单测 | `cpp/tests/bag_test/player_craft_quality_test.cpp`：新增 `ProxyOrderForAbsentMasterTradesOnlyOnTheStallReadForThisRequest`、`ProxyStallReadForRequestIsAnsweredExactlyOnceByReplyOrDeadline`；夹具加了一张内存里的目录（写出口写、读出口读），三条向离线宗师下单的旧用例改成先现读再下单。`cpp/tests/cross_zone_test/player_handoff_gate_test.cpp`：新增 `ProxyCraftRequestsNameTheMasterWhoseStallIsReadFirst` |
| 冒烟场景 | `robot/craft_proxy_smoke_scenario.go`（新）、`robot/etc/craft_proxy_smoke.yaml`（新）、`robot/main.go` 与 `robot/config/config.go`（登记 `craft-proxy-smoke` 模式）、`tools/scripts/lib/smoke_gate.ps1`（进运行清单） |

协议、tip、配置表、客户端都没有改动。

验证（都还没做，交给 Gemini）：

1. 编译 scene、gate 和 `bag_test`、`cross_zone_test`，跑这两个测试。`ProxyStallReadForRequestIsAnsweredExactlyOnceByReplyOrDeadline` 用真的事件循环等过 300 毫秒的期限，这一条会跑半秒左右。
2. 冒烟门禁 `pwsh -File tools/scripts/smoke_gate.ps1`：`craft_proxy_smoke.yaml` 在运行清单里，每次过门禁都会跑到，不靠人记得去点。先在 `robot` 目录下 `go mod vendor`（场景用到 12-18 新加的 `max_proxy_fee_gold` 字段和 `kEquipProxyFeeChanged`，`robot/vendor` 里的协议副本还是旧的，不重新 vendor 编不过）。单独跑：`robot` 目录下 `.\robot.exe -c etc/craft_proxy_smoke.yaml`，成功打印 `CRAFT_PROXY_SMOKE_OK`。
3. 联机（需要同一个区两个 scene 节点，默认起服没有）：宗师在节点 A 开摊，买家在节点 B 预览得到手工费；宗师改价后买家**立刻**再预览，应当马上是新价，不用等 5 秒；宗师收摊后买家立刻下单，应当得到「宗师暂不可用」。
4. 联机：停掉控制集群 Redis，买家向不在本节点的宗师下单，应当在 300 毫秒左右被拒，scene 日志有 `craft_proxy_stall_read_unanswered`；同时向本节点的宗师下单照常成交。

红了怎么办：第 1 步红，把首个编译错误或失败的断言原样交回 Claude。第 2 步红，带上 `CRAFT_PROXY_SMOKE_FAIL` 那一行（开头的步骤名说明停在哪）和 scene 日志里 `[CraftProxyDir]` 开头的行；停在 `7-master-leave` = 宗师的 LeaveGame 没有回包或被拒，和代工无关，先查 gate 与 login；停在 `7-offline-fee-cap` 且一直是「宗师暂不可用」= 宗师的实体一直没退完，或者目录里读不到他开摊时写的条目（目录写入没落到 Redis，或者读没读到）；停在 `8-trade` = 条款读到了但成交这一步被拒，看报出来的 tip。第 3、4 步对不上，带上两个节点的 scene 日志里 `[CraftProxyDir]` 开头的行。

### 8.7 Java / Python 版

Java 版已做（2026-12-23，未编译），见 Java 仓 `docs/design/craft-proxy-orders.md`。Python 版待做。

## 9. 摊位、口碑与热榜挂在宗师的归属区（2026-12-25；未编译、未测试）

### 9.1 按归属区挂

**需求分析。** 摊位目录、待回账口碑、热榜都是每区一套键。原先写哪个区看的是「宗师所在的节点属于哪个区」，于是有三种错：

| 情形 | 后果 |
|---|---|
| 1 区的宗师开着摊去 2 区做客 | 2 区的目录登记了一条。他回去之后改价、收摊写的都是 1 区，2 区那一条再没有节点对账：2 区的买家一直按做客那时的条款找他代工，收了摊也照样接单 |
| 他做客时有人找他代工，而他那一刻不可写 | 口碑记进 2 区的台账，要等他下次再去 2 区才入账 |
| 5 区合进 7 区 | 5 区的离线宗师在 7 区的西市里看不到，要等他下次登录才出现；他没入账的口碑留在 5 区的台账里，再没有节点去取 |

要达到的结果：一名宗师任何时候只在一个区的目录里有条目，改价、收摊之后没有哪个区还留着旧的；合服之后他的摊位和口碑自己到新区，不用等他上线。

**设计分析。** 规则只有一条：**写哪个区、取哪个区的口碑，看宗师的归属区，不看他此刻站在哪个节点上；归属区和节点的区都先沿合服映射解析到最终区。**

- 归属区两版都是现成的，协议不用改：C++ 是 `PlayerHomeZoneComp`（scene_manager 随路由下发，进场景时写进实体），Java 是存档列 `player.zone_id`。还不知道（0）时按本节点的区。
- 本节点开的是哪个区的西市，也要解析：源区的节点合服之后还会跑一段时间，那段时间它的列表、下单现读、整表读都走最终区。
- 宗师不在本节点：他的摊位是从本区目录读来的，口碑和热榜就记在本区。
- 来做客的宗师不进本节点的目录缓存和热榜镜像。同一个节点上的买家照样看得到他、能找他下单（列表本来就把在场的实体合进来），别的节点看不到。
- 做客期间不取他的待回账：镜像是本区台账的，他的在归属区，回家再取。
- 从存档载入时，进了场景才发布（C++ `PlayerCraftSystem::OnPlayerLoaded`，Java 在 `SceneWorld` 进场规整之前先写归属区）。从库里装组件的那一刻归属区还没写进实体，那时发布就挂错区；原来 C++ 的发布正是在那里。

### 9.2 来做客的宗师怎么对账

整表读回来的是本区的目录，看不到他，第 7 节的对账对他不起作用。所以每一拍给每名做客的宗师单独读一次归属区目录里他那一条（`HGET`），和实体此刻的摊位对不上就照实体再发布一次：缺了补上，旧了改掉，收了摊还挂着就删掉。

- 只读手艺够开摊的（至少一门到宗师档）。关着摊的也读，目录里可能还留着没删掉的旧条目。
- 应答在途时他可能已经离开、回家或被冻结：应答回来重新找实体，归属区还是发出时那个、而且可写，才算数。
- 没读到结论就什么都不动，下一拍再来。

### 9.3 合服时把源区的目录搬过来

合服只写一行「源区 → 目标区」的映射，不动业务数据（`docs/ops/merge-zone-runbook.md`）。这三张表是按区分开的键，所以要搬：

| 表 | 怎么搬 |
|---|---|
| 摊位目录 | 最终区还没有他才写（`HSETNX`），Redis 确认写下之后再从源区删（`HDEL`） |
| 待回账口碑 | 逐名宗师从源区原子取走（读出并删除的那段脚本），再加进最终区 |
| 热榜小时桶 | 不搬，25 小时内自己过期。源区宗师的近 24 小时热度合服后从零累计 |

谁搬、什么时候搬：最终区和源区的每个 scene 节点各自做，不分工。C++ 每 12 拍（一分钟）从 data_service 重读一次映射，读到就搬；Java 的映射由 `MergedZoneCache` 5 秒一读，合进本区的源区一变当场搬，之后每分钟再搬一次。要反复搬，是因为还没读到新映射的节点会接着往源区写一小会儿。

- **为什么是「没有才写」**：宗师合服后已经登录过，最终区里是他的新条款，搬来的旧条款不能盖掉它。本节点刚替他发布、还没确认的，这一轮也不搬他，否则搬家的会顶掉新条款的重发。
- **为什么先写再删**：中途进程没了，源区那一条还在，下一轮从头再搬。
- **为什么反复搬、几个节点同时搬都不出错**：搬过的源区是空表；`HSETNX` 第二次不生效；口碑的取走只有一个节点拿得到值，别的拿到的是 0。
- **为什么不在读的时候把几个源区并起来**：那样每次出列表、每次下单都要多读几张表，源区的键也永远留着。搬完一次，读路径还是一张表。

### 9.4 思想分析

- **数据跟着主人走，不跟着他站的地方走。** 目录是宗师存档的投影，存档归哪个区，投影就归哪个区。按节点的区写，等于让「他最近去过哪」决定数据落在哪，去过几个区就留下几份没人管的副本。
- **能重做的搬家不需要协调者。** 写法选「没有才写、确认后才删」「取走即删除」，每一步重做都不改变结果，于是所有节点可以同时动手，不用选主、不用锁，也没有「搬到一半」的状态要记。
- **退信就是现成的存在性证明。** 场景节点不知道谁注销了，也不值得为此每单多查一次角色是否还在。但代工费是一封邮件，寄给已注销的角色会被退回，这本身就说明他不在了，顺手把他的摊位摘掉（9.5 第 7 条）。
- **合服工具照旧只写映射。** 需要搬的缓存由读它的服务自己搬，和帮会榜旧键的折叠同一个做法，手册不多一步人工操作。

### 9.5 漏洞分析

1. **做客的宗师，别的节点的买家看不到他。** 有意的取舍：列在做客区就又多出一条要人清理的副本。他在归属区的摊位照常接单，做客时站在他身边的买家也照常找得到他。
2. **合服后马上收摊又下线。** 映射已经提交、源区还没搬的这一小段（C++ 最长约一分钟，Java 约 5 秒），宗师登录到最终区、收了摊、随即离开：最终区里本来就没有他，源区的旧条目随后被搬过来，他的摊位又挂了出去，直到他下次上线。没有人受损，理由同第 8 节「仍会按旧条款成交的情形」：代工不消耗宗师的东西，买家付的不超过自己同意的上限，宗师收到自己不久前标的价。他还在线的话，5 秒内的对账会删掉它。
3. **口碑搬到一半进程没了。** 从源区取走、还没加进最终区时进程退出，这一名宗师这一份口碑就丢了。两张表在不同的槽，没有办法一步搬完；口碑只用来展示，宁可少记不能重复记。钱不受影响，走邮件。
4. **撤销合服不会拆回来。** 源区宗师的条目留在目标区。他们下次登录会在源区重新登记，但目标区那一份没人删。撤销之后要按手册 §6 清一次。
5. **关区时不要删这两个键。** 摊位目录会由在线宗师重新登记，待回账口碑只此一份。
6. **注销。** 摊位条目带着角色名，没有有效期，注销时必须有人摘。由 data_service 的删角收尾摘（`go/data_service/internal/routing/removed_role_projections.go`，[account-deletion.md](account-deletion.md)）：条目和待回账口碑一起，归属区原值与合服后的最终区两处都摘；Redis 不通或读不到合服映射就算没做完，下一轮整个重来。近 24 小时热榜的桶里只有玩家号，25 小时内自己过期，不用摘。
7. **摘完之后，迟到的写入还能把条目带回来。** 有两种：合服搬家的节点在摘之前读到了他，摘完才写进最终区；他最后一次发布时那个节点连不上 Redis，恢复之后才重发。写的那一刻挡不住，场景节点不知道他注销了。所以由第一笔订单兜底：买家付的代工费寄给他，邮件服务回「收件人已删角」（17011），场景节点收到就把他的摊位再摘一次（`PlayerCraftSystem::RemoveDeletedMasterStall`）。买家这一单照常成交，那笔费用没有收件人，随条目作废，和「下单之后宗师才注销」是同一个结局。
8. **登记表里没有 `HDEL`、`HINCRBY`（顺手查出来的旧问题，已修）。** 控制集群的 Redis 客户端只放行登记过的命令（`redis_command_route.cpp` 的 `kCommandKeySpecs`），没登记的在本地就被拒，根本发不出去。摊位目录从写下那天起，收摊的 `HDEL` 和离线口碑的 `HINCRBY` 一直是这样：单测的内存替身绕过了路由层，看不出来；线上只表现为一行 WARN。后果是收了的摊位一直挂着，离线宗师的口碑从来没有记上。现在两条都登记了，并加了一条守卫：`tools/scripts/tests/test_cpp_redis_command_registered.py` 扫 `cpp/libs`、`cpp/nodes` 里经集群客户端发出的每一条命令，没登记就红。它由 C++ 的 CI 自动跑（`cpp-build-ci.yml` 收 `test_cpp*`），红了就去登记表补上那个动词。

### 9.6 水平扩展

每个 scene 节点各做各的，没有协调者。新增的 Redis 读：每名做客的宗师每 5 秒一次 `HGET`；每个合进来的源区，每个节点每分钟两次 `HGETALL`，搬完之后读的是空表。加节点、加区都不需要改配置。

### 9.7 步骤分析与执行步骤

| 步骤 | 文件 |
|---|---|
| 合服映射的解析（最多 16 跳，成环、0 区整份不用） | `cpp/libs/services/scene/player/system/merged_zones.h`（新），`scene.vcxproj`、`scene.vcxproj.filters` |
| 写归属区、做客对账、搬源区、每分钟重读映射 | `cpp/libs/services/scene/player/system/player_craft.h`、`player_craft.cpp` |
| 进了场景才发布 | `player_lifecycle.cpp`（`EnterScene` 之后调 `PlayerCraftSystem::OnPlayerLoaded`）、`player_database_loader.cpp`（去掉过早的那次） |
| 登记 `HSETNX`、`HDEL`、`HINCRBY` | `cpp/libs/engine/infra/storage/redis_cluster/redis_command_route.cpp` |
| 注销后又被带回来的条目，由退信摘掉 | `player_mail_outbox.cpp`（`OnSendDone` 的终态放弃分支）、`player_craft.{h,cpp}`（`RemoveDeletedMasterStall`）；单测 `cpp/tests/bag_test/mail_outbox_test.cpp` 的 `MailOutboxPlayerTest.RecipientDeletedDropsProxyFeeEntryCleanly` |
| 单测 | `cpp/tests/bag_test/player_craft_quality_test.cpp` 的 `PlayerCraftHomeZoneTest`（8 条）、`MergedZonesTest`；`player_feature_persistence_test.cpp` 的 `LoadedProxyStallIsPublishedOnceToTheHomeZoneOfTheRoute`（走真实载入链）；`cpp/tests/rpc_controller_test/redis_cluster_logic_test.cpp` 的命令名单 |
| 守卫 | `tools/scripts/tests/test_cpp_redis_command_registered.py`（新） |

协议、提示码、配置表、客户端都没有改动。

验证（交给 Gemini，都还没做）：

1. 编译 scene、`bag_test`、`rpc_controller_test`，跑上面的用例。
2. 联机，两个区：1 区的宗师开摊后去 2 区，`HEXISTS craft_proxy_stall:{ctl:2} <宗师号>` 应为 0、`{ctl:1}` 应为 1；他在 2 区改价，1 区的买家立刻预览就是新价；他收摊，`{ctl:1}` 里也没有了。
3. 合服场景（手册 §11 的「正常在线合服」里加一步）：合服前源区一名宗师开摊后下线；合服后约 2 分钟，目标区的摊位列表里有他，`HLEN craft_proxy_stall:{ctl:<源>}` 为 0。

红了怎么办：第 1 步带上首个编译错误或失败的断言。第 2、3 步带上 scene 日志里 `[CraftProxyDir]` 开头的行：`craft_proxy_merged_zones_unread` = 读不到 data_service 的映射，先查 data_service；`Reading a merged zone was not sent` = 控制集群 Redis 没连上。

### 9.8 Java / Python 版

Java 版已做，规则相同（2026-12-25，未编译），见 Java 仓 `docs/design/craft-proxy-orders.md`。Python 版待做。
