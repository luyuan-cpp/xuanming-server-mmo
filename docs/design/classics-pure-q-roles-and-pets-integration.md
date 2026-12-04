# 名著纯 Q 版可玩角色（Unity 2D 骨骼 30fps）与 10 只灵宠全链路双端接入设计

> **创建日期**：2026-12-03  
> **适用仓库**：`xuanming-server-mmo-cpp`（权威配表与 C++/Go 服务端）、`xuanming-server-mmo`（Java 21 独立服）、`mmorpg-client`（Unity 7000.0.0a22 客户端，小游戏 WebGL2 + App IL2CPP 双形态）、`image`（图仓母源与来源回执）  
> **关联资产**：
> - `image/designs/classics-hero-pets-pure-q-20261201/`（已批准并推 Azure `441076ba`：14 主角 + 2 萌宠基础与春节皮肤 E 向）
> - `image/designs/classics-beast-pets-pure-q-20261202/`（已批准待推 Azure：8 只名著与神话灵兽基础与春节皮肤 E 向）
> - `image/designs/classics-pets-pure-q-w-views-20261203/`（本阶段新增：10 只纯 Q 版灵宠 × 2 形态 = 20 张原生 W 斜后向立绘）
> - `mmorpg-client/Assets/Art/Characters/2DRig/`（已有 8 位名著纯 Q 版 2D 骨骼 13 拆件基础版 + 冰剑少女）

---

## 1. 需求分析

1. **双端完整接入目标（方案 A + 1&2 合并分阶段落地）**：
   - **可玩角色池（16 位名著纯 Q 版 2D 骨骼主角，含基础 + 春节招财皮肤）**：
     - 阶段 1 先将 `mmorpg-client/Assets/Art/Characters/2DRig/` 已备齐 13 拆件的 **8 位名著主角**（孙悟空、赵云、武松、哪吒、铁扇公主、貂蝉、扈三娘、苏妲己）在 Unity 批量构建完整 `*_2DRig.prefab` + 30fps 动作控制器 + 头像立绘，并接入 `AppearanceSeries.xlsx` / `CharacterAppearance.xlsx`（C++/Go + Java 双服）与客户端衣橱/选角/大世界/战斗台。
     - 阶段 2 按同一 `tools/unity_2d_rig/build_2d_rig_assets.py` 管线补齐第一批剩余 **8 位主角**（吕布、关羽、诸葛亮、林冲、鲁智深、李逵、二郎神、沙悟净）的 2D 骨骼拆件，以及全部 **16 位主角的春节招财皮肤 2D 骨骼变体**，逐批接入双服与客户端。
   - **纯 Q 版灵宠池（10 只灵宠 × 基础/春节 = 20 套外观）**：
     - 成员：小赤兔、小的卢、小景阳虎、小白龙马、小哮天犬、小九尾狐（严格对称 9 尾）、小玉麒麟、小四不相、小猪八戒、小玉兔精。
     - 阶段 1 为全部 10 只（20 套）补齐**原生 W 斜后向（NW / 背斜左 3/4 视角）静态图**（绝不镜像 E 向，对齐现役 `07-cangzhanglin/idle/W/01.png` 朝向），立即接入 `Pet.xlsx`（10 只新灵宠种类，零数值膨胀）与 `PetCosmetic.xlsx`（20 套纯外观灵宠幻化，`3411 灵宠幻化符` 解锁，零战斗数值）及 `mmorpg-client/Assets/Resources/World/Pets/QdaoPets20261005/`，即刻跑通衣橱预览/穿戴、大世界跟随与 5v5 战斗出场。
     - 阶段 3 扩展 `Qdao2DSkeletalRig` 四足灵兽 & 双足萌宠 2D 骨骼模板，将 10 只灵宠（基础 + 春节皮肤）升级为 30fps 2D 骨骼动画，保留 E/W 静态自动回退保底。
2. **红线约束（强制）**：
   - **零 Pay-to-Win / 零拒审**：全部新增角色外观（`CharacterAppearance`）与灵宠幻化（`PetCosmetic`）均严格为 **0 战斗数值纯外观**；新灵宠种类沿用现役 `Pet.xlsx` 同档常规资质区间（`8000..14000`），不突破战力上限，不含任何外链/捐赠/诱导广告文案；
   - **反「上班」**：绝不绑定每日签到、定时打卡或连登惩罚，一律支持常驻衣橱/百宝阁随时直购或正常游玩获取；
   - **双形态兼容**：客户端所有新增代码严格遵守微信/抖音小游戏（WebGL2 单线程）与 iOS/Android（IL2CPP）限制，不引入新线程或 `System.Reflection.Emit`。

---

## 2. 设计分析

### 2.1 权威配表永久 ID 规划（只增不删，不动既有 ID 与位图映射）

#### A. `AppearanceSeries.xlsx`（新增收藏系列，零属性纯叙事）
- 既有：`1`（留灯院旧友）、`2`（水火冰锋）、`3`（清音济世）。
- 新增：
  - `id = 4`：`series_key = "classics_pure_q_heroes"`，「名著豪杰·纯Q集」（`bundle_discount_bps = 8500`, `unit_price_diamond = 100`），阶段 1 收录 8 位 2D 骨骼主角，阶段 2 扩展至全 16 位。
  - `id = 5`（阶段 2 启用）：`series_key = "classics_spring_fortune"`，「新春招财·名著贺岁」。

#### B. `CharacterAppearance.xlsx`（阶段 1 新增 8 位纯 Q 版 2D 骨骼主角）
- 既有永久 ID：`2, 3, 4, 5, 7, 8, 9, 10, 11`（不动）。
- 阶段 1 新增永久 ID `12..19`（`enabled = 1`, `starter_creatable = 0`, `card_unlockable = 1`, `series_id = 4`，四项人物志字段齐全以满足双服 `ValidateTables` 强校验）：
  | `id` | `appearance_id` | 展示名 | 档案名 | 别称 |
  |---:|---|---|---|---|
  | 12 | `01_sun_wukong` | 孙悟空 | 孙悟空 | 齐天大圣 |
  | 13 | `02_zhao_yun` | 赵云 | 赵云 | 子龙 |
  | 14 | `03_wu_song` | 武松 | 武松 | 行者 |
  | 15 | `04_nezha` | 哪吒 | 哪吒 | 三太子 |
  | 16 | `05_tieshan_gongzhu` | 铁扇公主 | 铁扇公主 | 罗刹仙子 |
  | 17 | `06_diao_chan` | 貂蝉 | 貂蝉 | 闭月 |
  | 18 | `07_hu_sanniang` | 扈三娘 | 扈三娘 | 一丈青 |
  | 19 | `08_daji` | 苏妲己 | 苏妲己 | 青丘狐仙 |
- 阶段 2 预留永久 ID：`20..27`（吕布、关羽、诸葛亮、林冲、鲁智深、李逵、二郎神、沙悟净基础 2D 骨骼版）；`28..43`（全 16 位春节招财皮肤 2D 骨骼版）。

#### C. `Pet.xlsx`（阶段 1 新增 10 只纯 Q 版灵宠种类）
- 既有永久 ID：`6, 8, 10, 12, 16, 17, 18, 20, 101`（不动）。
- 新增永久 ID `21..30`（`model_id = 1021..1030`，统一沿用现役灵宠平衡初值 `init_health=400, init_mana=800, init_speed=144, aptitude_min=[8000,10000,7000,11000], aptitude_max=[11000,13000,10000,14000], skill=[10006,0,0,0], shop_price_gold=5000, acquisition_tier=0, cultivation_tier=3, transfer_policy=0, exclusive_gift_slots=0, fixed_initial_aptitude=False`）：
  | `Pet.id` | `model_id` | 名称 | 客户端基础资源键 (`QdaoPetCatalog.id`) | 客户端春节资源键 (`PetCosmetic.visual_art_key`) |
  |---:|---:|---|---|---|
  | 21 | 1021 | 小赤兔 | `21-chitu-horse` | `21-chitu-horse-spring` |
  | 22 | 1022 | 小的卢 | `22-dilu-horse` | `22-dilu-horse-spring` |
  | 23 | 1023 | 小景阳虎 | `23-jingyang-tiger` | `23-jingyang-tiger-spring` |
  | 24 | 1024 | 小白龙马 | `24-white-dragon-horse` | `24-white-dragon-horse-spring` |
  | 25 | 1025 | 小哮天犬 | `25-xiaotian-dog` | `25-xiaotian-dog-spring` |
  | 26 | 1026 | 小九尾狐 | `26-nine-tailed-fox` | `26-nine-tailed-fox-spring` |
  | 27 | 1027 | 小玉麒麟 | `27-jade-qilin` | `27-jade-qilin-spring` |
  | 28 | 1028 | 小四不相 | `28-sibuxiang` | `28-sibuxiang-spring` |
  | 29 | 1029 | 小猪八戒 | `29-zhubajie` | `29-zhubajie-spring` |
  | 30 | 1030 | 小玉兔精 | `30-yutujing` | `30-yutujing-spring` |

#### D. `PetCosmetic.xlsx`（阶段 1 新增 20 套纯外观灵宠幻化）
- 既有永久 ID：`1..3`（不动）。
- 新增永久 ID `4..13`（10 只基础纯 Q 形态通用幻化，`visual_pet_table_id = 21..30`，`visual_art_key = 21-chitu-horse .. 30-yutujing`）与 `14..23`（10 套春节招财皮肤通用幻化，`visual_pet_table_id = 0`，`visual_art_key = 21-chitu-horse-spring .. 30-yutujing-spring`）。
- 全部 20 行统一配置：`target_pet_table_id = 0`（任意已拥有灵宠可穿戴）、`enabled = 1`、`card_item_id = 3411`（灵宠幻化符）、`card_item_count = 1`、`spirit_shop_goods_id = 303`、零属性加成。

### 2.2 Unity 客户端渲染与目录接入设计
1. **2D 骨骼角色接入 `QdaoCharacterCatalog`**：
   - 在 `QdaoCharacterCatalog` 中纳入 `Qdao2DSkeletalRigCatalog` 的纯骨骼角色（不影响既有 `OriginalEntries` 与 `CreationOriginalAll` 2 人建角白名单断言），使 `Find(id)`、`IsReleasedAppearance(id)`、`LoadPortrait(id)`、`AcquireCreationPortrait(id)` 对纯骨骼角色优先加载 `Resources/World/Characters/2DRig/<id>_portrait`（1024×1024 透明立绘），实现易容衣柜、系列收藏、1 小时试用、形象卡永久买断、大世界 `QdaoBoySpriteAnimator.TryAttachSkeletalRig` 与战斗台 `Battle2DRigRenderer` 全链路无缝打通。
   - 在 Unity 编辑器命令行批量执行 `Qdao2DSkeletalRigBuilder.BuildAllFromCommandLine()`，一次性为全部 8 位名著主角 + 冰剑少女生成 `Assets/Prefabs/World/Characters/<id>_2DRig.prefab` 与 `Assets/Resources/World/Characters/2DRig/<id>_2DRig.prefab` 及 5 套 30fps `.anim` + `.controller` + `SpriteLibrary.asset`。
2. **10 只灵宠（20 套基础+春节外观）接入 `QdaoPets20261005/`**：
   - 在 `Assets/Resources/World/Pets/QdaoPets20261005/catalog.json` 追加 20 个条目（10 基础挂对应 `petTableIds`/`modelIds`；10 春节皮肤留空 `petTableIds`/`modelIds`，专供 `PetCosmetic.visual_art_key` 精确解析）。
   - 每套生成标准目录结构：`portrait.png`（1024×1024 透明立绘）、`idle/E/01.png`（已批准 E 向原生图）、`idle/W/01.png`（本阶段原生 W 斜后向图，绝不镜像）、`manifest.json`（含 `idle/E` 与 `idle/W` 1 帧规范，`pixelsPerUnit = 160`, `pivot = (0.5, 0.08)`），所有文件同步生成 `.meta`（TextureType=Default/Sprite，透明正确）。
   - `QdaoPetSpriteAnimator` 已具备优雅回退：当 `run`/`attack`/`cast`/`hit` 剪辑尚未补齐时自动保持对应真实朝向 `idle` 展示，绝不镜像报错，为阶段 3 无缝升级为 30fps 四足/双足 2D 骨骼灵宠留好清晰接口。

---

## 3. 思想分析

- **增量垂直闭环优先于一次性铺大摊子**：先在阶段 1 把 8 位已有 2D 骨骼主角 + 10 只灵宠（20 套 E/W）彻底打通 C++/Go 权威服、Java 独立服与 Unity 客户端并编测提交，立刻形成可实机试玩、可商业化验证的真机闭环；再在阶段 2、3 沿同一条已验证的自动化脚本管线批量扩容剩余 8 主角、16 套主角春节骨骼与 10 只灵宠 30fps 骨骼，极大降低集成风险与返工成本。
- **单一事实源与零硬编码**：配表、位图映射、系列进度、人物志与灵宠幻化键全走 `CharacterAppearance.xlsx` / `AppearanceSeries.xlsx` / `Pet.xlsx` / `PetCosmetic.xlsx` 权威导表，双服务端与客户端通过 `dev.bat export` + `ContractSync.java` + `sync_tables.ps1` 自动同步，不手写平行业务表。
- **原生 W 向严守项目视觉规范**：`QdaoPetSpriteAnimator` 明确禁止镜像 E 向充当 W 向，因此本批 20 张 W 向全部经 OpenAI Images API（`gpt-image-2.6-sunburst / max`）以对应 E 向为唯一身份锚点独立重绘背斜左 3/4 视角，保证大世界跟随转向与 5v5 己方背视角自然统一。

---

## 4. 漏洞分析与防线

| 潜在风险 | 防护措施 |
|---|---|
| 改动 `CharacterAppearance.xlsx` 破坏既有建角 2 人白名单或老单测写死 9 行的断言 | 全部新增角色严格置 `starter_creatable = 0`；核查并适配 C++/Go/Java/Unity 相关单测（不弱化任何原有不变量断言，仅更新预期目录范围或保留独立测试夹具） |
| `CharacterAppearance` 或 `PetCosmetic` 新增行未生成 `cfg_bit_index` 映射导致服务端启动拒启 | 改表后必须跑 `dev.bat export` 自动追加 `characterappearance_mapping.json` / `petcosmetic_mapping.json`，随后实跑 `scene.exe --validate-tables` 与双服单测 |
| `QdaoCharacterCatalog` 纳入 2D 骨骼角色后污染 `OriginalAll` / `CreationOriginalAll` 触发老测试失败 | 纯 2D 骨骼角色走独立 `SkeletalEntries` 列表，仅接入 `Find` / `IsReleasedAppearance` / `LoadPortrait` / `AcquireCreationPortrait`，完全不动 `OriginalEntries` 与 `CreationOriginalAll` |
| 灵宠春节皮肤在 `QdaoPetCatalog.Resolve(petTableId, modelId)` 中与基础形态抢占 ID 造成歧义返回 `null` | 10 套春节皮肤在 `catalog.json` 中 `petTableIds: []`, `modelIds: []`，仅通过 `QdaoPetCatalog.Find(pet.CosmeticArtKey)` 精确命中，绝不触发 `Resolve` 歧义分支 |
| `QdaoPets20261005` 新增目录缺少 `.meta` 导致 Unity 打包/WebGL 资源丢失或 GUID 漂移 | 由 Python 导入脚本或 Unity batchmode 统一校验生成完整 `.meta`，并实跑 `client_compile_check.ps1` 与目录自检单测 |
| `Pet` 新增行未同步 Java 服导致双服不一致 | 权威仓导表验证通过后，立即在 `xuanming-server-mmo` 运行 `java tools/ContractSync.java --mmorpg ...`、更新 `PARITY.md` 并执行 `mvnw clean test` |
| 九尾狐 W 向可能再次少画尾巴 | 提示词强制明确左 4 + 中 1 + 右 4 = 严格 9 尾并在成图后人工逐尾目视计数验收 |

---

## 5. 步骤分析

1. **阶段 0**：落盘本设计文档；待 `image` 仓 `publish.lock` 释放后通过 `publish-completed.cjs` 推送已批准的 8 只灵兽（Pack 2）并独立稀疏克隆校验 LFS 实图。
2. **阶段 1A（美术 W 向）**：在 `image/designs/classics-pets-pure-q-w-views-20261203/` 经 `Invoke-ImageApi.ps1`（`gpt-image-2.6-sunburst / max / transparent`，并发 ≤ 3）生成全部 10 只灵宠 × 2 形态 = **20 张原生 W 斜后向图**，逐张目视验收（含九尾狐严格 9 尾）并做技术 QA + 对比预览图。
3. **阶段 1B（权威配表与 C++/Go 服务端）**：通过可复现 Python 补丁脚本向 `AppearanceSeries.xlsx`、`CharacterAppearance.xlsx`、`Pet.xlsx`、`PetCosmetic.xlsx` 追加上述永久行 → 运行 `dev.bat export` → 校验 C++ `test_cpp_no_raw_pointer_member.py`、编译受影响目标并跑 `bag_test` / `scene.exe --validate-tables` 与 Go 测试。
4. **阶段 1C（Java 21 独立服同步）**：运行 `ContractSync.java` 同步最新配表与映射 → 检查/更新单测与 `PARITY.md` → 执行 `mvnw.cmd -B -pl game-table,game-scene -am clean test`。
5. **阶段 1D（Unity 客户端完整接入）**：
   - 运行 `Unity.exe -batchmode` 执行 `Qdao2DSkeletalRigBuilder.BuildAllFromCommandLine()` 生成全部 8 位名著 2D 骨骼 Prefab；
   - 生成 8 位 2D 骨骼主角 1024×1024 透明肖像至 `Assets/Resources/World/Characters/2DRig/<id>_portrait.png` 并接入 `QdaoCharacterCatalog`；
   - 导入全部 10 只灵宠（20 套 E/W + 肖像 + `manifest.json` + `catalog.json`）至 `Assets/Resources/World/Pets/QdaoPets20261005/`；
   - 运行 `tools/sync_tables.ps1`、`tools/client_compile_check.ps1` 与相关单测；
   - 各仓分别完成合规提交与推送。
6. **阶段 2**：按 `tools/unity_2d_rig/build_2d_rig_assets.py` 为剩余 8 位主角（吕布/关羽/诸葛亮/林冲/鲁智深/李逵/二郎神/沙悟净）与全部 16 位主角春节皮肤制作 13 拆件 30fps 2D 骨骼并接入双端。
7. **阶段 3**：扩展四足灵兽 & 双足萌宠 2D 骨骼模板，将 10 只纯 Q 版灵宠（20 套）升级至 30fps 骨骼动画并接入 `QdaoPetCompanion` 与 `BattleUnitView`。

---

## 6. 执行步骤（阶段 1 即时清单）

1. 编写 20 份原生 W 斜后向提示词并分批（≤ 3 并发）调用 `Invoke-ImageApi.ps1` 生成 20 张 `1024×1024` 透明 PNG（`gpt-image-2.6-sunburst / max`），逐张 `read_file` 验收。
2. 编写 `xuanming-server-mmo-cpp/tools/scripts/classics_pure_q_xlsx_patch.py` 幂等追加 `AppearanceSeries` / `CharacterAppearance` / `Pet` / `PetCosmetic` 行并运行导表与双服验证。
3. 批量构建 Unity 8 位 2D 骨骼 Prefab、扩展 `QdaoCharacterCatalog` 2D 骨骼肖像加载、导入 20 套灵宠 `QdaoPets20261005` 资产与 `.meta`，同步客户端 `.pb` 表并跑通编译与单测。
4. 完成 `image` / `xuanming-server-mmo-cpp` / `xuanming-server-mmo` / `mmorpg-client` 校验汇总与提交推送，随即推进阶段 2 与阶段 3。
