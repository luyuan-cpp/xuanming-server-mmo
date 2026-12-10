# 《五行奇谈》「官方 95% : 玩家互通 5%」与「时间保值」战略升级策划与工程方案（V1）

> **日期**：2026-12-07  
> **状态**：**负责人 2026-12-07 拍板定案，进入权威配表、C++/Go 权威服、Java 独立服、Python 服务端与 Unity 客户端全链路实施**  
> **上位宪法**：[项目设定 project-vision.md](project-vision.md)（严格守住全部七条红线与五问准入自检）  
> **衔接并收口覆盖文档**：[经济与稳物价总纲](equipment-economy-charter.md) · [核心循环 V1](core-gameplay-loop.md) · [高阶装备强化 +11~+15 V2](equipment-enhance-v2-plus15-and-7to3.md) · [7 套战法·加点·装备一体化流派方案 V1](skill-build-loadout-7slots-v1.md) · [全局玩法统一收口总账](gameplay-unified-design-v1.md) · [官方灵石百宝阁 V1](spirit-shop-and-starter-packs-v1.md)

---

## 一、需求分析

### 1.1 为什么从「官方 7:3 + 资产保值」升级为「官方 95:5 + 时间保值」
1. **终结「资产保值」伪命题与两头拉扯**：
   - 传统老回合（梦幻/问道/神武）所谓“资产保值”本质依赖十几年存量流动性与接盘预期，个人/小团队在冷启动期既无法承接“花几万块还能变现保值”的金融信任背书，也不该引来盯着回本、一跌就骂街的投机客与搬砖工作室。
   - 相反，个人开发者 100% 可以靠规则写死并兑现 **「时间保值」**：装备穿戴等级 80 级锁死且支持纯银两无损升档、强化与 5 档极品品相永久继承、率土式老技能永久不稀释不淘汰、零每日打卡欠账与跨周保局——今天花时间打出的配装、技能与流派，断更半年回来 100% 依然是满配战力。
2. **个人开发者营收止漏与反外挂降本（官方 95% : 玩家互通 5%）**：
   - 原 `7:3` 方案把 30% 消费流向刻意留给搬砖/玩家市场（`+11~+15` 30% 百炼石、首套 60 可交易材料、月卡解锁阶段二可交易产出、二期真钱聚宝斋），会倒逼个人开发者投入大量防脚本、二清持牌分账、防骗判案与客诉成本，且容易养出职业脚本工作室砸盘。
   - 收口为 **官方 95% : 玩家纯银两互通 5%** 后：
     - **永久不做真钱提现聚宝斋**，彻底拔掉工作室变现电源；
     - **首套 660 与阶段二周 150 材料全量绑定自用**，取消「仙途轻享卡」的搬砖产出通行证身份，回归纯粹离线托管与便利权益；
     - **`+11 ~ +15` 强化双材由 `7:3` 改为 `95:5`**（`95.20%` 绑定天工淬灵符 `3421` + `4.80%` 百炼石 `3002`，并在灵石百宝阁提供绑定百炼石补给包 `207` 兜底防炒作）；
     - **玩家 5% 江湖烟火气**聚焦纯游戏内银两小循环（野生抓捕灵宠、西市宗师原子代打署名手工费、常规卷宗书/轻度胚子调剂），有温度无暴利，工作室无利可图自动退散。
3. **补齐「时间保值」与「纯净新手观感」的两处产品收口**：
   - **第 3～7 套三合一（战法·加点·装备）流派方案槽位**：由“按月租用（30 灵石/套/30 天）”升级为 **「单套永久买断（60 灵石/套，约 ¥6 永久拥有、永不过期、永不锁槽）」**，与「时间保值」价值观完全自洽；轻享卡继续在有效期内免费附赠 +2 席，满级 85 级仍永久免费再赠 1 席（封顶 7 套）。
   - **客户端首套 `+10` 成型前隐藏 `+11 ~ +15` 入口**：新手期前 5–8 小时在装备强化页、装备详情与百宝阁货架隐藏 `+11 ~ +15`、10% 概率/20 次保底条及天工淬灵符/高阶百炼石包，避免 1 级策略玩家一进门看到 `+15` 和强化符就误判为重氪套壳 MMO。

### 1.2 五问准入自检（[project-vision.md §二](project-vision.md#二后续所有子文档准入自检写设计前必答-5-问)）
1. **普通零氪 / 反「上班」**：零每日打卡、零签到、零缺勤惩罚；阶段一 660 与阶段二周 150（4 周滚存 600）全量自用直供，零氪同样 100% 达 `+15` 与全技能上限；满级永久免费 3 套流派槽，且单套买断永久有效绝不二次催费。**通过**。
2. **个人开发者收入（官方 95:5）**：真钱消费 95%+ 稳入官方灵石直售（永久外观衣柜 + 轻便利月卡 + 永久买断流派槽 + 无期限主题游历手记 + 95:5 高阶精进符/秘墨/绑定补给），彻底堵死工作室抽血。**通过**。
3. **物价与长期循环**：零免费可交易大宗材料砸盘，真钱聚宝斋永久关闭，游戏内银两集市仅服务 5% 轻度烟火气（野宠、宗师原子代打署名、多余常规书/胚子）并保留既有银两税与中位价护栏。**通过**。
4. **防骗与资产安全**：永久无真钱寄售/提现二清风险，所有官方商品永久绑定防黑卡洗白，流派买断保留 `client_request_id` 持久化幂等与报价防呆。**通过**。
5. **商店过审 / 防下架**：全端走既有通用灵石充值档位，零外链/切支付/自动续费订阅，概率公示保持精确透明，激励视频首审继续默认关闭。**通过**。

---

## 二、设计分析

### 2.1 高阶强化 `+11 ~ +15` 精确 `95:5` 双材配表（`EquipEnhance.xlsx`、`profile_id = 1`）

总等价成本（`30 / 45 / 68 / 101 / 152`，合计 `396`）、单次成功率（`10%`）、硬保底次数（`20` 次必成）、永不掉级、每级 `+1%` 基础攻防（总 `+21% ~ +25%`）与免费 1.8 年追平曲线 **100% 保持不变**；仅把每手消耗拆分为 **严格单调递增的 95:5 双材**：

| 行 `id` | 强化级 | `bonus_permyriad` | 百炼石 `3002`（~5%） | 天工淬灵符 `3421`（~95%） | 每手合计 | 百炼石占比 | 淬灵符占比 |
|---:|---:|---:|---:|---:|---:|---:|---:|
| `1011` | `+11` | `2100`（+21%） | `1` | `29` | `30` | `3.33%` | `96.67%` |
| `1012` | `+12` | `2200`（+22%） | `2` | `43` | `45` | `4.44%` | `95.56%` |
| `1013` | `+13` | `2300`（+23%） | `3` | `65` | `68` | `4.41%` | `95.59%` |
| `1014` | `+14` | `2400`（+24%） | `5` | `96` | `101` | `4.95%` | `95.05%` |
| `1015` | `+15` | `2500`（+25%） | `8` | `144` | `152` | `5.26%` | `94.74%` |
| **合计** | **5 级** | **共 +5% 基础** | **`19`** | **`377`** | **`396`** | **`4.80%`** | **`95.20%`** |

- **灵石百宝阁绑定自用补齐（`SpiritShopGoods.xlsx`）**：
  - 保留 `205`（天工淬灵符 60 枚 / 60 灵石）与 `206`（天工淬灵符匣 300 枚 / 300 灵石）；
  - 新增 **`goods_id = 207`「百炼石补给包（60枚）」**（`tab_id = 2`、`sort_order = 70`、`currency_type = 1`、`price = 60`、`item_id_1 = 3002`、`item_count_1 = 60`、`item_bound_1 = 1`、`max_buy_per_request = 20`），为纯官方补齐高阶 5% 百炼石提供 1 灵石/枚锚定自用渠道，且永久绑定不外流市场。
- **阶段二蓄水池快捷配比（客户端 `EquipmentWindow.Materials.cs`）**：
  - 快捷按钮由 `"3:7"` 改为 **`"1:19"`**（公式 `stone = (batch + 10) / 20`，`talisman = batch - stone`；单批 20 份精准分配 `1` 百炼石 + `19` 天工淬灵符）。

### 2.2 战利材料全绑定自用、轻享卡脱钩搬砖、真钱聚宝斋永久关闭
1. **两阶段战利材料账本（C++ / Java / Python 三服同口径）**：
   - `kTradableLifetimeLimit` / `TRADABLE_LIFETIME_LIMIT` / `MATERIAL_REWARD_TRADABLE_LIFETIME_LIMIT` 统一设为 **`0`**；
   - `PrepareBattleCredit` 在阶段一（永久 660 份）与阶段二（每周 +150、4 周滚存 600 份）一律产出 **`addTradable = 0`（100% 绑定自用）**，不再因持有轻享卡将阶段二胜局转为可交易材料；
   - `FillSnapshot` 下发 `tradable_lifetime_limit = 0`、`tradable_earned_total = 0`、`available_tradable_units = 0`、`batch_tradable_units = 0`。
2. **仙途轻享卡（`AfkPass` 三服同口径）**：
   - `AfkPassInfo.stage2_tradable_enabled` 固定下发 **`false`**；
   - 保留全部零战力纯便利权益：离线跟队托管、免费附赠 +2 套三合一方案席位、银两集市挂单上限 `10→20`、西市离线摆摊时长 `48h→96h`、每周 3 次免费时装试穿。
3. **真钱聚宝斋永久关闭门禁**：
   - Go `go/trade/etc/trade.yaml`（`Rmb.Enabled: false`）、Java `RmbConsignmentProperties`（默认 `enabled = false`）、Python `trade/service.py`（未配置外部真钱通道时默认拒回）保持 fail-closed 永久关闭真钱寄售与提现；游戏内仅开放纯银两集市（≤5% 烟火气）与西市宗师原子代打。

### 2.3 第 3～7 套「战法·加点·装备」三合一方案槽位：改为单套永久买断（零协议破坏）
复用既有字段与 RPC `RentSkillLoadoutSlots`（不删不改字段号，零数据库迁移、零破坏性 proto 变更）：

| 席位来源 | 席位数 | 规则 | 有效期 |
|---|---:|---|---|
| **基础免费席** | `2` | 创角自带（方案 1～2） | 永久 |
| **满级免费席** | `+1` | 有效等级 ≥ 85 自动解锁（共 3 套永久免费） | 永久 |
| **仙途轻享卡附赠席** | `+2` | 复用 `afk_pass_expires_at`（生效期免费附赠，到期只锁不删） | 随轻享卡有效期 |
| **单套永久买断席** | `+1 ~ +5`（总封顶 7 套） | 复用 `rented_extra_slots` 存储已买断永久席位，`rent_expires_at_sec = 0`；**单套 `60` 真实灵石（¥6 永久买断）** | **永久有效、永不过期、永不锁槽** |

- **权威纯函数规则（C++ `skillloadout` / Java `SkillLoadoutRules` / Python `scene_stats` / Unity `SkillLoadoutRentPlanner` 四端一致）**：
  - `ActiveRentedSlots(storedSlots, rentExpiresAtSec, nowUnixSec)`：永久买断不看过期时间，直接返回 `min(storedSlots, 5)`；
  - `UnlockedSchemes(freeSchemes, lightCardActive, storedSlots, ...)`：`min(7, freeSchemes + (lightCardActive ? 2 : 0) + min(storedSlots, 5))`；
  - `MaxRentableExtraSlots(freeSchemes, lightCardActive)`：`max(0, 7 - freeSchemes - (lightCardActive ? 2 : 0))`（防已满 7 席超买）；
  - `PlanRent(lightCardActive, storedSlots, currentExpires, nowUnixSec, targetSlots, addPeriods, freeSchemes)`：
    - 校验 `targetSlots >= 1 && targetSlots <= maxBuyable && targetSlots > currentOwned`（否则 `SlotsInvalid`）；
    - `addPeriods` 仅接受 `0`（永久买断）或 `1`（兼容旧请求入参，不叠期）；`addPeriods > 1` 拒回 `StackLimit`；
    - `addedSlots = targetSlots - currentOwned`；
    - `totalCostDiamond = addedSlots * 60`（真实灵石 `kCurrencyDiamond = 1`，防溢出）；
    - `newRentedSlots = targetSlots`，`newExpiresAtSec = 0`（永久）；
  - 快照契约：`rent_unit_price_diamond = 60`、`rent_period_days = 0`（`0` 表示永久买断无到期日）、`rent_max_remaining_days = 0`、`rent_expires_at_sec = 0`。

### 2.4 客户端首套 `+10` 成型前隐藏 `+11 ~ +15` 与高阶精进商品（渐进式露面）
- **唯一纯 C# 判定函数** `EquipBagModel.IsHighEnhanceUnlocked(BagInfo equipment, BagInfo characterBag, EquipmentMaterialRewardSnapshot reward)`：
  1. `reward != null && reward.WeeklyPhaseActive`（已进入阶段二）→ `true`；
  2. 已穿戴或背包中已有任意 V1 装备 `EnhanceLevel > 10`（绝不隐藏既有高阶装备）→ `true`；
  3. 已穿戴装备中集齐全部 4 类 V1 基础可强化部位（`EquipKind ∈ {11, 12, 13, 14}`，`EquipProfile == 1` 且 `EnhanceMaxLevel > 0`）且**全部 `EnhanceLevel >= 10`** → `true`；
  4. 其余情况（新手首套 `+10` 未成型）→ `false`。
- **三处精准收口**：
  1. **强化页（`EquipForgeUiState` + `EquipmentEnhancementView`）**：`!highEnhanceUnlocked` 时对 V1 装备按显示上限 `+10` 呈现（`+0 / +10`、`+10 / +10`）；当单件已达 `+10` 但四件未齐时隐藏 `+11` 预览、10% 成功率与 20 次保底条，置灰强化按钮并给出清晰解锁条件提示；
  2. **装备详情（`EquipmentScreenModel`）**：同步隐藏 `+15` 显示上限，展示 `+X / +10`；
  3. **百宝阁（`SpiritShopModels` + `SpiritShopWindow` + `SpiritShopUiRoot`）**：在 `tab_id = 2（精进配套）` 中，`!highEnhanceUnlocked` 时隐藏高阶强化专属商品 `205 / 206 / 207`（已通过背包上下文接入时生效，纯协议单测未传门禁时默认可见不破单测）。

---

## 三、思想分析

1. **为什么复用 `rented_extra_slots` / `RentSkillLoadoutSlots` 实现永久买断，而不是新增一套 proto RPC 和 DB 字段？**  
   按最小完整改动原则：项目尚未上线但四仓协议契约（C++/Go/Java/Python/Unity）均已围绕 `RentSkillLoadoutSlots` 与 `rented_extra_slots` 建立了完整幂等账本与单测。复用字段并约定 `rent_period_days = 0` / `rent_expires_at_sec = 0` 为永久买断，实现零数据库迁移、零 proto 字段号膨胀、零旧测试夹具破坏。
2. **为什么 `+11 ~ +15` 隐藏做在客户端渐进露面层，而不是服务端封锁单件 `+10` 进阶？**  
   新手观感痛点是“1 级进城看到 `+15` 和 10% 强化符觉得像氪金换皮服”，客户端在首套 4 件 `+10` 成型前隐藏 `+11 ~ +15` 入口即可 100% 解决第一印象问题，同时保持服务端规则简洁单一、不引入“借装/拆装卡单件强化状态”的边界复杂度。
3. **为什么保留 5% 纯银两集市与宗师代打，而不是 100% 单机全绑定？**  
   彻底砍掉真钱聚宝斋和大宗材料可交易后，工作室已无套利空间；保留野生抓捕灵宠、西市宗师原子代打署名与常规书调剂，能维持经典回合制的社区烟火气与手艺成就感，且总流转被天然锁死在 ≤5%。

---

## 四、漏洞分析与强制防线

| 编号 | 潜在漏洞 / 风险 | 破坏后果 | 强制防线 |
|---|---|---|---|
| **V-1** | 玩家有轻享卡（免费 +2 席）时先买断 3 席满 7 席，轻享卡到期后变 5 席，系统误把已买断席位也锁掉 | 违背“永久买断永不锁槽”承诺 | `ActiveRentedSlots` 彻底忽略 `rent_expires_at_sec`，已买断席位永远生效；轻享卡到期仅收回 `+2` 附赠席且到期只锁不删 |
| **V-2** | 玩家无轻享卡买断 4 席后开轻享卡（`2+2+4=8→7`），再点买断重复扣灵石 | 多花冤枉钱 | `MaxRentableExtraSlots(free, lightCard)` 在总席位已达 7 时上界 `<= currentOwned`，`target <= currentOwned` 直接拒回 `kSkillLoadoutRentSlotsInvalid` |
| **V-3** | 旧存档或单测带入 `tradable_earned_total > 0` 触发 `kTradableLifetimeLimit = 0` 账本校验失败 | 旧快照无法读写 | `PrepareBattleCredit` 统一不再新增任何可交易份数（`addTradable = 0`）；`kTradableLifetimeLimit = 0` 对齐未上线可清库基线并同步更新全部跨端单测 |
| **V-4** | 百宝阁 `207` 绑定百炼石包被拿去给纯 T 装备洗白 | 破坏防染毒隔离 | `207` 严格配置 `item_bound_1 = 1`（`bound = true`），纯 T 装备强化混扣绑定石继续受既有 `kEquipBindConfirmRequired` 二次确认保护 |
| **V-5** | 新手已有 `+11` 装备（如老号/GM 发放）但未齐 4 件 `+10` 时被客户端误隐藏强化等级 | 展示与真实属性不符 | `IsHighEnhanceUnlocked` 显式放行任意已持 `EnhanceLevel > 10` 装备与阶段二玩家 |

---

## 五、步骤分析

1. **步骤 1（策划收口）**：落盘本总方案并同步更新 `project-vision.md`、`equipment-economy-charter.md`、`equipment-enhance-v2-plus15-and-7to3.md`、`skill-build-loadout-7slots-v1.md`、`core-gameplay-loop.md`、`gameplay-unified-design-v1.md` 及 `docs/README.md`。
2. **步骤 2（权威配表与导出）**：新增幂等配表补丁脚本更新 `EquipEnhance.xlsx`（`95:5` 双材）、`Item.xlsx`（`3421` 描述）、`SpiritShopGoods.xlsx`（新增 `207` 绑定百炼石包及文案）与对应中英文本地化表，跑通导表与全量产物校验。
3. **步骤 3（C++/Go 权威服）**：落地材料 0 可交易、轻享卡 `stage2_tradable_enabled = false`、流派槽 60 灵石永久买断、真钱聚宝斋默认关闭验证，跑通 C++ 静态门禁、编译与单测（`bag_test` / `skill_test` / `turn_battle_engine_test`）及 Go 测试。
4. **步骤 4（Java 独立服）**：跑 `ContractSync` 同步配表，落地同口径 Java 逻辑与 `PARITY.md` 登记，跑通 Maven 单测。
5. **步骤 5（Python 服务端）**：同步配表产物，落地同口径 Python 逻辑，跑通全量/相关 `pytest`。
6. **步骤 6（Unity 客户端）**：同步客户端表与本地化包，落地首套 `+10` 前隐藏 `+11~+15` 及 `205/206/207`、阶段二 `1:19` 快捷配比、永久买断槽位模型与弹窗 UI、轻享卡脱钩搬砖展示，补齐单测并跑通 Roslyn 编译与 EditMode NUnit。

---

## 六、执行步骤

- [x] **步骤 1**：落盘本策划与工程总方案并同步更新上位总纲与 `docs/README.md`。
- [x] **步骤 2**：完成权威配表 `95:5`、`207` 绑定百炼石补给包与本地化同步导出（`dev.bat export` Deploy 18/18 OK，双语 9688 UiText / 625 Tip / 1808 TableText 全绿）。
- [x] **步骤 3**：完成 C++/Go 服务端实现、静态门禁（英文日志 PASS + 无裸指针 13/13 + 异步捕获 13/13）、Go 定向测试全绿与本轮全部改动 C++ TU 单文件 `ClCompile` 0 错（`scene.vcxproj`/`bag_test.vcxproj` 整体链接受并发窗口未同步 `TX_GUILD_EMBLEM_REFUND` 阻塞，待并发分支补齐后合并全链）。
- [x] **步骤 4**：完成 Java 独立服契约同步、逻辑与 Maven 定向 6 套件（29/29 PASS）及 `PARITY.md` 登记。
- [x] **步骤 5**：完成 Python 服务端契约同步、逻辑与 `pytest` 定向 7 文件（36/36 PASS）。
- [x] **步骤 6**：完成 Unity 客户端同步、首套 `+10` 前隐藏 `+11~+15` 与 `205/206/207`、`1:19` 配比、永久买断流派槽 UI/单测、全量编译（Runtime 862 + EditMode 214 均 0 错）与 EditMode 离线实跑（本地化 30/30 + 经济与流派 10 套件 224/224 全绿）。
