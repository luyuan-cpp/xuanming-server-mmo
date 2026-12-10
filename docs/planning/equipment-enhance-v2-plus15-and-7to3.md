# 《五行奇谈》高阶装备强化 `+11 ~ +15` 与官方 7:3 双轨设计（V2）

> **2026-12-07 95:5 升级覆盖**：保留本文 `+11 ~ +15` 曲线、概率、20 次硬保底与 +1%/级加成不变，但每手双材拆分由 `7:3` 升级为 **`95:5`**（`+11..+15` 百炼石 `1/2/3/5/8` 合计 `19` 占 `4.80%` + 天工淬灵符 `29/43/65/96/144` 合计 `377` 占 `95.20%`），百宝阁新增绑定百炼石补给包 `207`（60 枚/60 灵石），阶段二推荐配比调整为 `1:19`，且客户端在首套 4 件基础装全部 `+10` 成型前隐藏 `+11 ~ +15` 与 `205/206/207` 入口；详见 **[economy-95to5-time-value-v1.md](economy-95to5-time-value-v1.md)**。
>
> **日期**：2026-12-06  
> **状态**：**负责人 2026-12-06 拍板定案，同步落地权威 C++/Go 服务端、Java 独立服、Python 服务端与 Unity 客户端四仓全链路闭环**  
> **上位红线**：[项目设定 project-vision.md](project-vision.md)（严格守住七条红线与五问准入自检）  
> **衔接文档**：[赛季与材料经济统一 V1](season-pvp-pve-economy-unified-v1.md) · [装备首发规格 V1](equipment-v1-affixes-artifacts.md) · [经济与官方 7:3 总纲](equipment-economy-charter.md) · [官方灵石百宝阁 V1](spirit-shop-and-starter-packs-v1.md) · [全面反「上班」整治 V1](anti-chore-remediation-v1.md)

---

## 一、需求分析

### 1.1 核心诉求与要解决的真实矛盾
1. **锁死装备穿戴等级 80 级不动**：不通过拉高 90/100 级装备穿戴档位制造数值通胀（避免鞋子基础速度公式 `4L+8` 造成 PVP 一速碾压）。
2. **给追求完美的大氪玩家留出健康的长期精进空间**：原唯一 `+11`（100 颗/手、单套期望 ¥351）虽然轻便，但阶梯偏短；扩展为 **`+11 ~ +15` 共 5 级温和递进**（每级材料按 `×1.5` 平滑增长，保留 `10%` 单次成功率 + `20` 次必成保底 + 永不掉级），单套期望约 **¥1,391**（全保底 ¥3,168），多流派副套叠加后可自然承接数千元级健康追求。
3. **坚持“终局同顶、差距极小、不肝不上班”**：
   - `+1 ~ +10` 维持 100% 必成（平民 4~8 小时首套毕业，`+20%` 基础攻防）；
   - `+11 ~ +15` 每级仅增加 **`+1%`（+100 万分比）原始基础攻防**（`+21% ~ +25%`），5 级全满相对 `+10` 仅多 `+5%` 原始基础攻防（折算总实战面板仅约 **2.5%~3%**），**绝不加速度、不加暴击**；
   - 零氪玩家凭二阶段 4 周滚存蓄水池（每周 +150 份，最多存 600 份，零每日打卡）约 **1.8 年**可 100% 免费追平满级 `+15`，大氪仅靠付费缩短等待周期。
4. **守住「官方 7 : 玩家市场 3」商业化底盘**：
   - 若 `+11 ~ +15` 只消耗玩家市场可交易百炼石，大氪消费将有 95% 流向搬砖工作室、官方仅收 5% 税；
   - 本方案将 `+11 ~ +15` 每手消耗精确拆分为 **30% 百炼石（`3002`，玩家市场流通）+ 70% 官方绑定「天工淬灵符」（`3421`，永久仅自用 `bound = true`）**，免费二阶段蓄水池同步开放三选（打造材料 / 百炼石 / 天工淬灵符，附一键 3:7 推荐配比），大氪可在灵石百宝阁直接购买绑定符提速。

### 1.2 上位红线五问准入自检（[project-vision.md §二](project-vision.md#二后续所有子文档准入自检写设计前必答-5-问)）
1. **普通零氪 / 反「上班」**：零新增每日打卡，二阶段沿用 4 周滚存蓄水池（150/周，封顶 600）；零氪约 1.8 年同样可 100% 达到满级 `+15`，且 `+10` 毕业即享 ~97% 实战面板。**通过**。
2. **个人开发者收入**：`+11 ~ +15` 成本按 **30.05% 百炼石 + 69.95% 天工淬灵符** 拆分，百宝阁新增 60 灵石（60 枚）与 300 灵石（300 枚）绑定直售档（锚定 1 灵石/枚 = ¥0.1），严守官方 7:3 主营收格局。**通过**。
3. **物价与长期循环**：`3421 天工淬灵符` 列入全链路永久绑定白名单（`IsAlwaysBoundItem`），绝不流入市场；百炼石（`3002`）继续由搬砖轻享卡号和散人供给，维持健康长期买方，零通胀洗白漏洞。**通过**。
4. **防骗与资产安全**：可交易（T）装备冲击 `+11 ~ +15` 因消耗永久绑定的 `3421` 必触发防染毒二次确认（`will_bind_on_enhance = true` / `kEquipBindConfirmRequired`），确认后转绑定（日后仍可用 `3409 解封剥离符` 清空绑定养成恢复纯 T 原胚，不洗白 `3421`）。**通过**。
5. **商店与平台过审/防下架**：`EquipEnhancePreview` 精确下发主/辅材料、单次概率（10%）与硬保底次数（20 次必成），完全符合 App Store 3.1.1 与小游戏概率公示规范；零外链/零诱导文案/零无版号内购暴露。**通过**。

---

## 二、设计分析

### 2.1 `EquipEnhance` 权威配置与 7:3 双轨数值表（`profile_id = 1`）

- 延续 `+1 ~ +10`（`id = 1001..1010`）：100% 必成、零金币、每级 `+2%`（总 `+20%`）、`extra_material_id = 0, extra_material_count = 0`。
- 新增/调整 `+11 ~ +15`（`id = 1011..1015`）：`success_rate = 1000`（10%）、`fail_level_loss = 0`、`cost_gold = 0`、`pity_limit = 20`（前 19 次各 10%，第 20 次必成；单件期望 `E = (1 - 0.9^20)/0.1 ≈ 8.7842` 手）：

| 行 `id` | `level` | `bonus_permyriad` | 百炼石 `3002`（~30%） | 天工淬灵符 `3421`（~70%） | 每手合计等价 | 4 件本档期望 | 累计 4 件期望（保底） | 免费追平累计（周 150 池） |
|---:|---:|---:|---:|---:|---:|---:|---:|---|
| `1011` | `11` | `2100`（+21%） | `9` | `21` | `30`（¥3.0） | ¥105 | ¥105（¥240） | **1.6 个月** |
| `1012` | `12` | `2200`（+22%） | `14` | `31` | `45`（¥4.5） | ¥158 | ¥264（¥600） | **4.1 个月** |
| `1013` | `13` | `2300`（+23%） | `20` | `48` | `68`（¥6.8） | ¥239 | ¥502（¥1,144） | **7.7 个月** |
| `1014` | `14` | `2400`（+24%） | `30` | `71` | `101`（¥10.1） | ¥355 | ¥857（¥1,952） | **13.2 个月** |
| `1015` | `15` | `2500`（+25%） | `46` | `106` | `152`（¥15.2） | ¥534 | **¥1,391（¥3,168）** | **21.4 个月（≈1.8 年）** |
| **合计** | **5 级** | **共 +5% 基础** | **119（30.05%）** | **277（69.95%）** | **396** | — | **¥1,391 / ¥3,168** | **约 1.8 年免费追平** |

- **控辅强化公平受益硬顶同步**：
  - 奶/盾词条（`effect 5/6`，享 50% 强化份额）：在 `+15`（`2500` bps）下封顶 `3200 × 1.125 = 3600` bps（精确整数）；
  - 控场命中（`effect 11`，享 25% 强化份额）：在 `+15`（`2500` bps）下封顶 `1600 × 1.0625 = 1700` bps（精确整数，且仍受 85%/95% 终值硬顶约束）；
  - 速度（`effect 4` / 鞋子基础速度）与暴击率**永不随强化缩放**。

### 2.2 新增绑定配套道具与百宝阁货架
1. **`Item.xlsx` 新增 `id = 3421`「天工淬灵符」**：`max_stack_size = 9999`，`equip_kind = 0`，`battle_usable = 0`，暂复用既有已验收符箓图标 `UI/Ugui/CraftQualitySkill/Icons/item_star_guarantee_charm`（零缺失；后续如需专属视觉图标可交 Codex 替换）。加入全端 `IsAlwaysBoundItem(3421)` 强制永久绑定白名单。
2. **`SpiritShopGoods.xlsx`（`tab_id = 2 · 精进配套`）新增 2 行**（全 `currency_type = 1` 真实灵石、`item_bound_1 = 1`、锚价 1 灵石/枚）：
   - `goods_id = 205`：**天工淬灵符（60 枚）** — `60` 灵石（¥6），`3421 × 60`，`max_buy_per_request = 20`；
   - `goods_id = 206`：**天工淬灵符匣（300 枚）** — `300` 灵石（¥30），`3421 × 300`，`max_buy_per_request = 10`。

### 2.3 最小增量 Schema 与协议契约（零新 RPC、零新消息号、全向后兼容）
1. **`data/schema/equipenhance_table.proto`** 末尾追加：
   - `uint32 extra_material_id = 11 [(cfg_fk) = "Item"];`
   - `uint32 extra_material_count = 12;`
2. **`proto/scene/player_bag.proto`** 末尾追加：
   - `EquipEnhancePreview` 追加 `15..19`：`extra_material_config_id`、`extra_material_name`、`extra_material_count`、`extra_material_icon_key`、`tradable_extra_material_available`；
   - `EquipmentMaterialRewardSnapshot` 追加 `24`：`EquipmentCraftMaterial refine_talisman`；
   - `ClaimEquipmentMaterialRewardRequest` 追加 `5`：`uint32 refine_talisman_count`。
3. **持久化幂等账本末尾追加**：
   - C++ `proto/common/component/client_request_ledger_comp.proto` 的 `ClientRequestRecord` 追加 `uint32 refine_talisman_count = 57;`；
   - Java `game-player-store/src/main/proto/game/storage/player_state.proto` 的 `ClientRequestRecordState` 同步追加并登记第 34 代持久 Schema 台账。

### 2.4 二阶段免费蓄水池三选与 T/B 隔离规则
- **阶段一（`lifetime_earned < 660`）**：保持 `打造材料 (3001)` + `百炼石 (3002)` 双选，`refine_talisman_count` 必须为 `0`（保护新手不被分流首套 660 毕业材料）。
- **阶段二（`lifetime_earned >= 660`）**：开放三选（`crafting_material_count + enhancement_stone_count + refine_talisman_count == batch_units`）：
  - `3421 天工淬灵符` 始终以 `bound = true` 入包，绝不消耗或洗白可交易额；
  - 可交易份数仍优先分配给 `3001`、余量分配给 `3002`，剩余 `available_tradable_units` 自动按 `min(availTradable - actualTradableUsed, nextAvailableUnits)` 钳制，严格维持 `available_tradable_units <= available_units` 不变量；
  - 客户端二阶段界面新增第 3 张卡片与一键「3:7 推荐配比」按钮（20 份批次一键设为 `6 百炼石 + 14 天工淬灵符`）。

---

## 三、思想分析

1. **为什么拆成 `30/45/68/101/152`（`×1.5` 五级）而不是原 `+11=100` 直接翻倍？**  
   原 `+11=100` 再翻倍 5 级会指数爆炸至 3,200 颗/手（免费需 28 年），名义同顶实则永不可及；拆回 30 起步并按 `×1.5` 升至 `+15`，既让平民在 1.6 个月就能点亮全身 `+11`、最终 1.8 年真实追平满 `+15`，又给了大氪 5 个清晰台阶与 ¥1,391+/套的体面发展空间。
2. **为什么 `+11 ~ +15` 必须每级只加 `+1%` 基础攻防且不加速度？**  
   回合制策略乐趣来自配速、法宝、技能克制与宝宝协作；5 级合计 `+5%` 基础攻防折算实战仅约 2.5%~3%，既满足完美党拉满数值的强迫症与视觉排面，又不破坏平民与大氪的可对战性。
3. **为什么用 `extra_material_id/count` 扩展单表，而不是硬编码 `3421` 在强化逻辑里？**  
   保持数据驱动与单一职责：强化引擎只认识表驱动的主材料 + 可选配套材料，防染毒/预检/原子扣除与快照预览全部自然泛化，不留魔术常量。

---

## 四、漏洞分析与硬防线

| 潜在漏洞 / 风险 | 攻击路径或后果 | 硬防线 |
|---|---|---|
| **V1 · 黑卡买绑定 `3421` 砸出可交易 `+15` 装倒卖套现** | 用退款黑卡充灵石买 `3421` 强化纯 T 装备再挂集市变现 | `3421` 列入 `IsAlwaysBoundItem` 全链路强绑；纯 T 装备强化只要消耗任一绑定材料，必须经二次确认 `allow_bound_materials = true` 并在提交时原子置 `bound = true`。 |
| **V2 · 阶段一新手误领 `3421` 卡死首套毕业，或借选 `3421` 绕过可交易上限** | 首套 660 阶段错领 `3421`，或有 2 份可交易额时全领 20 张 `3421` 导致 `available_tradable_units > available_units` | 阶段一强制拦截 `refine_talisman_count > 0`；阶段二 `3421` 恒发 `bound = true`，且更新后强制钳制 `nextTradable = min(availTradable - usedTradable, nextAvail)`。 |
| **V3 · 弱网重放或账本校验误拒三选记录** | 旧 `Validate` 只算 `crafting + stone` 导致含 `refine_talisman_count` 的回执被判坏账本 | `ClientRequestRecord` / `ClientRequestRecordState` 持久化 `refine_talisman_count`，四端校验统一改为 `crafting + stone + refine_talisman`。 |
| **V4 · 主材料够但配套材料不够（或相反）导致半扣材料** | 扣完百炼石才发现淬灵符不够或被战斗预留占住 | `CheckRemovable` 与 `RemoveItemsExact` 单次传入包含两项材料的 `ItemCountMap` 整批原子预检、整批原子扣除；`ValidateTables` 拦截 `extra_material_id == material_id` 或指向装备/战斗道具。 |
| **V5 · 控辅公平受益硬顶 `3584/1696` 与 `+15 (2500)` 静态断言失配** | C++ 编译期 `static_assert` 失败或三端战斗快照截断 `+15` 奶盾/控场加成 | C++（`equip_attribute_rules.h` / `equipment_battle_rules.h`）、Java（`EquipmentRules.java` / `BattleEquipment.java`）与 Python（`battle_dropin_effects.py`）同批更新至 `3600 / 1700` 并全量单测锁死。 |

---

## 五、步骤分析

1. **策划定案与上位对齐**：落盘本文并同步更新 `project-vision.md`、`season-pvp-pve-economy-unified-v1.md`、`equipment-v1-affixes-artifacts.md`、`docs/README.md`。
2. **源表、Schema 与协议生成（`xuanming-server-mmo-cpp`）**：扩展 `equipenhance_table.proto`、`player_bag.proto`、`client_request_ledger_comp.proto`，编写幂等脚本 `tools/scripts/equip_enhance_plus15_7to3_xlsx_patch.py` 更新 `Item.xlsx`、`EquipEnhance.xlsx`、`SpiritShopGoods.xlsx`，执行 `dev.bat gen` 导出全量表与协议。
3. **C++/Go 权威服实现与验收**：更新规则头、强化双料预检/防染毒/原子扣减、材料账本三选与单测；跑只读静态门禁、`msbuild /m:1`、`bag_test`、`turn_battle_engine_test`、`scene.exe --validate-tables` 与 Go 测试。
4. **Java 独立服同步与验收（`xuanming-server-mmo`）**：运行 `ContractSync`、更新 `player_state.proto` 与第 34 代持久 Schema 台账、对齐全部强化/战斗/材料账本逻辑与单测，跑 Maven 构建测试并更新 `PARITY.md`。
5. **Python 服务端同步与验收（`xuanming-server-mmo-python`）**：同步协议与配表，更新 `scene_assets.py`、`scene_equip_craft.py`、`battle_dropin_effects.py` 与回归单测，跑 `pytest`。
6. **Unity 客户端同步与验收（`mmorpg-client`）**：运行 `.\gen.bat client` 同步表与协议，更新 `EquipBagModel`、`EquipDisplay`、`EquipForgeUiState`、`EquipmentEnhancementView`、`PlayerFeaturesClient.MaterialChoices`、`EquipmentWindow.Materials` 与相关单测，跑 `client_compile_check.ps1` 与 NUnit。

---

## 六、执行步骤

- [x] **步骤 1**：落盘本策划与工程总方案，同步更新上位总纲口径并刷新 `docs/README.md`。
- [x] **步骤 2**：完成权威表/Schema/协议增量改动与全量表/协议导出（`v156`，Deploy 18/18 OK）。
- [x] **步骤 3**：完成 C++/Go 服务端实现、静态门禁、编译与单测验收（`bag_test` 278/278、`turn_battle_engine_test` 101/101、`go/shared/generated/table` PASS）。
- [x] **步骤 4**：完成 Java 独立服契约同步、第 34 代 Schema 台账、逻辑与 Maven 构建/单测验收（37/37 模块、63 项单测全绿）及 `PARITY.md` 登记。
- [x] **步骤 5**：完成 Python 服务端契约同步、逻辑与 `pytest` 验收（47 项用例全绿）。
- [x] **步骤 6**：完成 Unity 客户端同步、双料强化前置校验/展示、缺天工淬灵符直跳百宝阁精进直购（`EquipBagModel.NeedsRefineTalisman` + `EquipmentEnhancementView` → `SpiritShopUiRoot.OpenTab(TabAdvancement, GoodsRefineTalisman60)`，同步遵守首套 `+10` 前门禁）、二阶段三选材料窗与 `3:7` 快捷配比及 Roslyn 编译 / EditMode NUnit 验收。
