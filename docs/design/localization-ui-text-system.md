# 客户端多语言文案表与 UI 取词接口技术设计方案

> **状态**：一期底座 + 二期配置表/服务端系统文案 + 客户端批量硬编码清理已全部完成落地（2026-12-03）  
> **适用仓库**：权威源表与导表器/Go/C++ `xuanming-server-mmo-cpp`；Java 对账服务端 `xuanming-server-mmo`；客户端运行期与迁移 `mmorpg-client`  
> **关联文档**：[data/AGENTS.md](../../data/AGENTS.md)、[docs/design/tip-code-axis.md](tip-code-axis.md)、`mmorpg-client/Docs/design/localization-ui-text-system.md`、`mmorpg-client/Docs/rules/minigame-and-app-platforms.md`

---

## 一、需求分析

### 1.1 问题现状（仓库实测盘点）
对当前多仓库现状的自动化扫描表明，面向玩家的显示文字高度分散在源码与业务表中，无法支持多语言切换：

1. **客户端 C# 源码硬编码**：`mmorpg-client/Assets/Scripts`（排除 `Generated/` 与 `ThirdParty/`）存在 **313 个 C# 文件、11,862 处中文字符串字面量**，其中：
   - `UI/`：169 文件、7,059 处
   - `Game/`：107 文件、4,425 处
   - `World/`：21 文件、238 处
   - `App/` + `Net/` + `Core/`：16 文件、140 处
   - 按结构分类：静态文案约 **10,092 处**，带动态变量的 `$"..."` 插值模板约 **1,770 处**。
2. **错误码文案（`Tip.xlsx`）**：权威源表 `data/tip/Tip.xlsx` 共有 **624 条**活动错误码与中文说明，导表器已生成 `generated/tables/tip_text.json`，但客户端尚未建立统一的按 `tip_id` 多语言查表入口，导致各模块（如 `RoleNameRules`、`GuildClient`、`TeamClient` 等）各自手写中文 `switch`。
3. **策划业务表字段**：`data/schema/*_table.proto` 共 84 张表中，有 **52 张表包含 149 个 `string` 字段**（物品名、技能名/描述、任务/宠物/外观文本等）直接存储中文。
4. **服务端下发文本**：C++/Go/Java 服务端仍存在少量系统邮件/公告中文文案。

### 1.2 核心诉求与已确认决策
负责人已确认以下 4 项核心架构决策：

| 维度 | 已确认方案 |
|---|---|
| **覆盖范围与分期** | 统一架构、分期落地：**一期**打通多语言底座 + 客户端硬编码逐步迁移 + `Tip.xlsx` 错误文案多语言；**二期**接入 52 张策划表 `name`/`desc` 与服务端系统邮件/公告按 `text_id + args` 下发。 |
| **首期语种** | **简体中文（`zh_cn`，基准语言）+ 英文（`en`）**；表结构与导表器原生支持随时追加任意语种列（如 `zh_tw`、`ja`、`ko`）。 |
| **源表与加载形态** | 权威源表放在 `xuanming-server-mmo-cpp/data/localization/`，由统一导表器自动生成 C# `const uint` 常量 ID 与**按语种拆分的二进制 `.pb` 语言包**；客户端运行期只加载当前选中语种包，兼顾微信/抖音小游戏（WebGL2）与 iOS/Android App 双形态的内存与包体红线。 |
| **本轮交付范围** | 落盘完整技术设计文档 + 搭建完整导表器与客户端多语言底座 + 迁移 2 组核心样板模块（纯 C# 跨模块共享逻辑 + 真实 uGUI 运行期弹窗）+ 自动化测试与编译验收。 |

### 1.3 非功能硬约束
- **小游戏（WebGL2）与 App（IL2CPP）双形态兼容**：
  - WebGL2/Android 禁止通过 `System.IO` 读取 `StreamingAssets`，必须走单线程协程 + `UnityWebRequest`（禁止 `Task.Run`/`Thread`/阻塞 `.Wait()`），单次切语言仅拉取 **1 个** `.pb` 文件（严守微信 `wx.connectSocket`/并发请求上限与小包开销约束）。
  - 严禁依赖 `System.Reflection.Emit` 与动态代码生成（IL2CPP/WebGL AOT 禁用）。
- **纯 C# 逻辑层可单测**：`MmorpgClient.Localization` 核心取词接口不得依赖 `UnityEngine`，确保 `Game/*Model`、`Game/*Client` 与 EditMode/离线 Roslyn 单测无障碍调用。
- **零侵入既有服务端表与 UI 1:1 视觉**：
  - 不向 C++/Go/Java/Python 服务端的 84 张主业务表注入 UI 文本，不改动服务端 `TableLoader`、`manifest.json` 的 `schema_digest` 与服务端内存占用。
  - 严格遵守 UI 原图 1:1 验收规则，未经策划/美术设计批准，不在已有审批界面的原图上擅自叠加未设计按钮。
- **商店零拒审红线（一票否决）**：导表器内置违规诱导词拦截门禁（禁止「收款码」「爱发电」「点广告支持作者」等词进入多语言文案）。

---

## 二、设计分析

### 2.1 整体数据流与分层架构

```text
权威源表（xuanming-server-mmo-cpp）
├── data/localization/UiText.xlsx          # UI 与客户端提示文案（id, const_name, module, zh_cn, en, comment）
├── data/localization/TipText.xlsx         # Tip.xlsx 错误码外语译文覆盖（tip_name, en, ...；zh_cn 直接复用 Tip.xlsx）
└── data/tip/Tip.xlsx                      # 既有 Tip 码轴（zh_cn 唯一事实源）
        │
        ▼  tools/data_table_exporter (core/generators/localization_gen.py)
        │  [Fail-Closed 门禁：永久 ID 台账 / 合法 C# 标识符 / 基准非空 / 占位符 {0} 一致性 / 合规禁词]
        ├───────────────────────────────────────────────────────────┐
        ▼                                                           ▼
generated/code/localization/csharp/                    generated/client_localization/
├── LocalePack.cs         (protoc 35.1)                ├── locale_zh_cn.pb  (deterministic proto3)
├── UiTextIds.cs          (public const uint ...)      ├── locale_en.pb     (deterministic proto3)
└── UiLanguageCatalog.cs  (语种表 + 文件名常量)         └── locale_manifest.json (SHA-256 + 翻译覆盖率)
        │ (exporter deploy / sync_tables.ps1 + .meta)               │ (sync_tables.ps1)
        ▼                                                           ▼
mmorpg-client/Assets/Scripts/Localization/Generated/   mmorpg-client/Assets/StreamingAssets/Localization/
        │                                                           │
        └──────────────────────────┬────────────────────────────────┘
                                   ▼
                mmorpg-client 运行期底座（两层解耦）
    ┌──────────────────────────────────────────────────────────┐
    │ 纯 C# 核心层（无 UnityEngine，Game/*Model 与单测直接调用） │
    │  • UiText (静态门面: Get / Format / GetTip / FormatTip)   │
    │  • UiLocalizationStore (volatile 不可变快照 + 降级链)     │
    │  • UiText.LanguageChanged 事件 + SnapshotVersion          │
    ├──────────────────────────────────────────────────────────┤
    │ Unity 桥接层（AppBootstrap 启动 + 运行期切语言）           │
    │  • ClientLocalizationBootstrap (桌面同步 / WebGL协程加载) │
    │  • ClientSettings.UiLanguage (PlayerPrefs 持久化)         │
    │  • ClientLaunchArguments.LanguageOverride (-lang 调试覆盖) │
    │  • LocalizedTmpText (静态 TMP_Text 自动刷新组件)           │
    └──────────────────────────────────────────────────────────┘
```

### 2.2 源表格式与 ID 号段规范

#### 2.2.1 `data/localization/UiText.xlsx`（后续可横向拆多张 `UiText_<模块>.xlsx`）
- **第 1 行（列名，按名绑定不按列位）**：`id` | `const_name` | `module` | `zh_cn` | `en` | `comment`
  - 合法语种列由 `exporter_config.yaml` 中 `localization.languages` 白名单声明（默认 `[zh_cn, en]`，基准语种 `default_language: zh_cn`）；未来加 `zh_tw`/`ja`/`ko` 时只需在 Excel 加一列并在 yaml 列表登记，策划插备注列不会被误识别为语种。
- **第 2 行（中文说明行，导表跳过）**：`唯一永久ID` | `代码常量名(全大写下划线)` | `所属模块` | `简体中文(基准语言)` | `English` | `占位符与使用说明`
- **第 3 行起**：正式文案数据（空行自动跳过）。

#### 2.2.2 ID 号段划分与永久性约定
为防止与 `Tip.xlsx`（`1000..99999`）混淆并便于多人并行新增不撞号，`UiText` 采用 **`100000` 起步、每模块 `1000` 步长** 的号段规划：

| 号段 | 模块（`module`） | 说明 |
|---|---|---|
| `100001 - 100999` | `Common` | 通用按钮、确认/取消、加载/错误兜底 |
| `101001 - 101999` | `Currency` | 货币名称与格式化 |
| `102001 - 102999` | `Role` | 选角、建角、角色名规则与改名提示 |
| `103001 - 103999` | `Battle` | 战斗弹窗、切磋、战报、观战 |
| `104001 - 104999` | `Guild` | 帮会与帮战 |
| `105001 - 105999` | `Team` | 组队与匹配 |
| `106001 - 106999` | `Social` | 好友、邮件、聊天、江湖恩怨 |
| `107001 - 107999` | `Economy` | 聚宝斋、商店、外观、通行证、激励视频 |
| `108001 - 108999` | `World` | 大世界 HUD、寻路、地图、活动、任务 |
| `109001+` | 预留扩展 | 后续新系统按 1000 步长顺延 |

**永久 ID 台账**：导表器维护 `tools/data_table_exporter/state/localization/uitext_ids.json`（入 Git），记录 `{ "<id>": "<const_name>" }`：
- 已登记的 `id` 永久绑定其 `const_name`，**禁止改绑或复用到其他文案**；
- `id` 与 `const_name` 全表（跨文件）全局唯一；
- 废弃文案只停用引用、不回收 ID，避免热更期间旧包/旧缓存把旧 ID 误显示为新文案。

#### 2.2.3 `Tip.xlsx` 与 `data/localization/TipText.xlsx`
- **简体中文唯一事实源**：直接从 `data/tip/Tip.xlsx` 的 `commen` 列读取全部 624 条 `tip_id -> zh_cn`，不重复抄写。
- **外语译文解耦**：通过可选源表 `data/localization/TipText.xlsx`（列：`tip_name` | `en` | ... | `comment`）按枚举名（如 `RoleNameTaken`、`RateLimitExceeded`）提供外语译文；同时也兼容在 `Tip.xlsx` 中直接追加语种列（若两处都存在，以 `TipText.xlsx` 显式翻译优先）。翻译外包无需触碰 `Tip.xlsx` 的 `fault` 标记与 `//group base=...` 段头。

### 2.3 二进制协议与按语种拆分 `.pb`
权威模板生成 `generated/code/localization/proto/locale_pack.proto`：

```protobuf
syntax = "proto3";

package mmorpg.localization.v1;

option csharp_namespace = "MmorpgClient.Localization.Generated";

message LocaleTextEntry {
  uint32 id = 1;
  string text = 2;
}

message LocalePack {
  string language_code = 1;
  uint32 format_version = 2;
  repeated LocaleTextEntry ui_texts = 3;
  repeated LocaleTextEntry tip_texts = 4;
  // 字段 5 预留给二期策划配置表字段多语言（table_texts），永不复用 1-4。
}
```

**关键设计决策**：
- 放在 `generated/code/localization/proto/` 独立目录，**完全避开主表 `generated/code/proto/` 根目录**（主表 `compile_proto_cpp/go/java/csharp/python` 零交叉），对 C++/Go/Java/Python/UE 现有导表链零侵入。
- **按语种拆包**：每种语言生成独立 `locale_<lang>.pb`（使用 `SerializeToString(deterministic=True)` 保证跨 Windows/Linux 逐字节确定性，便于 CI 漂移校验与 CDN 增量缓存）。
- **导出期缺词兜底 + 覆盖率清单**：非基准语种若某条暂未翻译，导出该语种 `.pb` 时默认回落基准语种 `zh_cn`（保证运行期仅加载 **1 份 `.pb`** 即可完整渲染、无需在 WebGL2 内存里常驻两张大表），同时在 `locale_manifest.json` 中精确记录每语种的 `ui_translated / ui_total`、`tip_translated / tip_total` 与 `untranslated` 统计，供翻译进度跟踪与发版前验收。

### 2.4 客户端取词与语言切换接口设计

#### 2.4.1 生成常量类 `UiTextIds` 与 `UiLanguageCatalog`
位于 `Assets/Scripts/Localization/Generated/`（禁止手改）：
- `UiTextIds`：每个条目生成带中文 XML 摘要注释的 `public const uint`，IDE 悬停即可看到中文原文，代码零魔法数字：
  ```csharp
  /// <summary>银两</summary>
  public const uint CURRENCY_GOLD = 101001u;
  ```
- `UiLanguageCatalog`：生成支持的语种元数据表（`Code`、`NativeDisplayName`、`BinaryFileName`），以及 `DefaultLanguage = "zh_cn"`、`TryFind(code, out info)`、`IsSupported(code)`。

#### 2.4.2 纯 C# 核心门面 `UiText`（位于 `MmorpgClient.Localization`）
- **取 UI 文案**：
  - `string Get(uint textId)`
  - `bool TryGet(uint textId, out string text)`
  - `string GetOrFallback(uint textId, string fallback)`
- **带参格式化（零崩溃 + 避免小参数数组装箱/GC）**：
  - `string Format(uint textId, object arg0)`
  - `string Format(uint textId, object arg0, object arg1)`
  - `string Format(uint textId, object arg0, object arg1, object arg2)`
  - `string Format(uint textId, params object[] args)`
- **取 Tip 错误码文案**：
  - `string GetTip(uint tipId)`
  - `bool TryGetTip(uint tipId, out string text)`
  - `string FormatTip(uint tipId, IList<string> parameters)`（若模板含 `{0}` 占位符则安全填入 `parameters`，否则直接返回文案）
- **事件与状态**：
  - `string CurrentLanguage { get; }`
  - `bool IsLoaded { get; }`
  - `int SnapshotVersion { get; }`
  - `event Action<string> LanguageChanged;`（在 `volatile Snapshot` 原子替换之后触发，订阅方读取必定是新语种）
- **双级降级链（永不返回 `null`、永不抛异常）**：
  `ActiveSnapshot` → `FallbackSnapshot`（可选，供热更残包/单测场景）→ `"#" + id`（调试期一眼可见缺词 ID）。

#### 2.4.3 运行期加载与语言切换 `ClientLocalizationBootstrap`
- **持久化**：`ClientSettings.UiLanguage` 存 `PlayerPrefs` 键 `"mmorpg.ui.language"`（非敏感偏好，合法性经 `UiLanguageCatalog.IsSupported` 校验）。
- **调试覆盖**：`ClientLaunchArguments.LanguageOverride` 支持命令行 `-lang en` / `-lang=en`（仅编辑器与开发包生效，与 `-gateway` 同口径，方便 QA 一键启英文包验收）。
- **启动接入**：在 `AppBootstrap.Awake()` 中紧邻 `ClientTableBootstrap.EnsureLoaded(this)` 调用 `ClientLocalizationBootstrap.EnsureLoaded(this)`：
  - Desktop / Editor / iOS：同步读 `StreamingAssets/Localization/locale_<lang>.pb`，首帧 UI 渲染前即就绪。
  - WebGL2 / Android：单线程协程 `UnityWebRequest.Get` 加载单个 `.pb`，完成后原子切换快照并广播 `UiText.LanguageChanged` 自动刷新已挂载界面。
- **实时切语言**：`ClientLocalizationBootstrap.SwitchLanguage(string languageCode, MonoBehaviour coroutineHost, Action<bool> onCompleted = null)`：
  - 校验合法语种 → 持久化保存 → 递增请求代次 `_switchGeneration` → 加载对应 `.pb` → 校验代次仍为最新（防玩家连续点切语言引发旧请求覆盖新请求）→ 原子切换快照并触发 `UiText.LanguageChanged`。
- **静态 UI 自动刷新辅助**：提供 `LocalizedTmpText : MonoBehaviour`，在 `OnEnable` 立即同步并订阅 `UiText.LanguageChanged`，`OnDisable` 对称退订，零泄漏。

### 2.5 二期扩展预留（52 张策划表与服务端系统文案）
- **52 张策划表（`Item.name`、`Skill.desc` 等）**：二期在 `LocalePack` 增加字段 `5`（`repeated LocaleTableTextEntry table_texts`，按 `(table_hash, row_id, field_hash)` 或导表分配的 `text_id` 索引），业务表原 `zh_cn` 字段保留作兜底，客户端通过 `UiText.GetTableText(tableId, rowId, fieldId, fallback)` 透明切换语种，**零破坏既有 84 张表 proto 字段号**。
- **服务端系统文案（邮件/公告）**：二期为 C++/Go/Java 开放 `UiTextIds` 常量生成（沿用 `constants_gen.py` 思路），服务端发邮件/公告协议携带 `uint32 title_text_id` + `repeated string title_args`，客户端收到后按本地语种调用 `UiText.Format` 渲染，服务端自身无需载入任何语种文本。

---

## 三、思想分析

1. **单一事实源（SSOT）与数据驱动**：所有多语言文案的唯一真相在权威仓 `data/localization/*.xlsx` 与 `data/tip/Tip.xlsx`，代码里只存在编译器校验过的 `UiTextIds.*` 常量，彻底消除「文案散落 300 处、改一个错别字要改代码重编译」的顽疾。
2. **编译期强类型防呆（`const uint` 胜过 `string key`）**：相比用 `"ui.common.confirm"` 这类裸字符串 key，自动生成的 `public const uint COMMON_CONFIRM = 100001u;` 具备：
   - 拼写错误或删词在**编译期立刻报错**；
   - 运行期字典查找是无分配的 `uint` 哈希（避免大量字符串驻留与 GC）；
   - XML 注释携带中文原文，开发阅读代码依然直观，不牺牲可读性。
3. **经典设计模式克制运用**：
   - **外观模式（Facade）**：`UiText` 对全客户端屏蔽底层 protobuf 解析、双级快照与格式化容错细节，业务侧只需一行 `UiText.Get(UiTextIds.XXX)` / `UiText.Format(...)`。
   - **不可变快照（Immutable Snapshot）**：`UiLocalizationStore` 复用与 `*TableManager` 一致的 `volatile Snapshot` 原子替换机制，无锁读、热更/切语种瞬间整包生效，不会出现「界面一半中文一半英文」的撕裂帧。
   - **观察者模式（Observer / 单向事件流）**：语言切换通过 `UiText.LanguageChanged` 向各表现层广播，各窗口遵守对称订阅/退订规则自刷新，不引入跨模块双向强耦合。
4. **平台约束前置（小游戏内存第一性原理）**：从第一天就按语种拆 `.pb` 单包加载，而不是图省事把所有语种塞进一张表；当未来扩到 6 种语言 × 15,000 条文案时，WebGL2 内存与首包体积依然受控。
5. **渐进可验证演进**：313 个文件、11,862 处字符串不搞"一次性大爆炸重写"，而是先夯实底座 + 门禁 + 2 组样板模块跑通闭环，后续按业务模块分批迁移并配合扫描脚本阻断新增硬编码。

---

## 四、漏洞分析与防护措施

| # | 潜在漏洞 / 失效场景 | 后果 | 本方案防护措施 |
|---|---|---|---|
| 1 | **ID 被回收复用或重排** | 热更或旧包缓存把新文案误显示成旧含义 | `state/localization/uitext_ids.json` 永久台账门禁；任何已登记 ID 改绑不同 `const_name` 或重复定义直接 `fail-closed` 中止导表。 |
| 2 | **译文写错占位符（如中文 `{0}`，英文误写 `{1}` 或漏写 `}`）** | 运行期 `string.Format` 抛 `FormatException` 导致 UI 渲染中断甚至卡死流程 | **双保险**：① 导表期严格解析并校验所有译文占位符语法与索引边界，出错当场中止导出；② 运行期 `UiText.Format` 捕获 `FormatException` 并回落原模板 + 打英文错误日志，永不崩溃。 |
| 3 | **语序差异拼接（如 `"剩余 " + n + " 秒"`）** | 英文/日文语序颠倒，无法正确翻译 | 禁止拆段拼接，强制整句带占位符模板（如 `"剩余应答时间：{0} 秒"` / `"Time left: {0}s"`）。 |
| 4 | **WebGL2 / Android 同步读 `StreamingAssets`** | 小游戏/安卓 APK 报 `DirectoryNotFound` 或卡死主线程 | `ClientLocalizationBootstrap` 严格按 `#if (UNITY_WEBGL \|\| UNITY_ANDROID) && !UNITY_EDITOR` 走单线程 `UnityWebRequest` 协程；纯 C# 自动探测路径同样受条件编译隔离，不在 WebGL/Android 触碰 `System.IO`。 |
| 5 | **玩家快速连续切语言（中→英→中）发生异步竞态** | 慢返回的英文协程覆盖后切回的中文快照 | `ClientLocalizationBootstrap` 维护单调递增 `_switchGeneration`；协程完成时若代次已过期直接丢弃字节并回调取消，不污染当前语言。 |
| 6 | **UI 销毁后收到 `LanguageChanged` 事件** | `MissingReferenceException` 或闭包持有造成内存泄漏 | 所有 `MonoBehaviour` 在 `OnEnable` 订阅、`OnDisable`/`OnDestroy` 对称退订，回调先判存活状态；`AppBootstrap` / `ClientLocalizationBootstrap` 清理静态事件支持 Domain Reload 关闭场景。 |
| 7 | **已有 EditMode / 离线 Roslyn 单测未调启动器直接测业务类** | `CurrencyLabels` / `RoleNameRules` 旧测试因未加载 `.pb` 拿到 `#101001` 导致回归失败 | 纯 C# 核心层在非 WebGL/Android 环境下首次取词且未显式加载时，自动探测磁盘 `Assets/StreamingAssets/Localization/locale_zh_cn.pb` 同步懒加载一次（支持 `ResetForTests(disableAutoProbe: true)` 供隔离单测关闭）；零硬编码且不依赖 `UnityEngine`。 |
| 8 | **外语译文缺失导致界面空白，或为兜底被迫双包常驻内存** | 空白按钮触发商店 2.1 拒审，或 WebGL2 内存翻倍 | 导出非基准语种 `.pb` 时未译条目自动回落基准语种 `zh_cn` 写入包内，同时在 `locale_manifest.json` 精准统计未译条数；运行期也保留可选 `FallbackSnapshot` 接口。 |
| 9 | **导表新增产物未写 Unity `.meta` 或残留陈旧生成文件** | 离线 Roslyn 编译通过但 Unity 编辑器报缺失脚本或进入 Safe Mode | `tools/sync_tables.ps1` 对 `Assets/Scripts/Localization/Generated` 强制执行 `sync_proto_script_meta.ps1`，并对 `StreamingAssets/Localization/*.pb` 清理孤儿包；导表器部署目录独立，自动受 `report_orphans` 保护。 |
| 10 | **导表器误污染服务端 84 张表或破坏沙盒只读契约** | `manifest.json` 漂移、Java/C++ 编译失败、`sandbox_export.py` 写入真实仓 | 多语言走 `data/localization/` + `generated/code/proto/localization/` 独立管线，零改动主表集合；同步更新 `sandbox_export.py` 重定向 `localization` 源与产物路径。 |
| 11 | **多语言字库缺失与英文文本长度膨胀** | 非拉丁语种（日/韩/繁）出现口字方块，英文过长溢出定宽按钮 | 本期 `zh_cn` + `en` 均已由现有 `LXGWWenKaiLite-Medium.ttf` / `TeamNotoSansSC.otf` 覆盖；英文译文控制在紧凑长度并在 `comment` 列标注最大字符提示；后续扩日/韩/繁时同步在 `Assets/Resources/Fonts/` 补齐 TMP Fallback Font。 |
| 12 | **翻译文案混入商店禁词（捐赠/收款码/诱导点广告）** | 应用商店拒审或被迫下架（全局一票否决红线） | 导表器对所有语种文案执行合规禁词扫描，命中直接拒绝产出。 |

---

## 五、步骤分析

1. **步骤 1（设计落盘）**：在 `xuanming-server-mmo-cpp/docs/design/` 与 `mmorpg-client/Docs/design/` 落盘完整六维技术设计文档，确保后续跨会话、换机协作有唯一权威依据。
2. **步骤 2（权威源表与导表器扩展）**：
   - 创建初始源表 `data/localization/UiText.xlsx`（覆盖通用文案、`CurrencyLabels`、`RoleNameRules`、`BattleChallengePopup` 及基础语言名）与 `data/localization/TipText.xlsx`（覆盖高频 `common_error` / `login_error` 英文译文）；
   - 新增 `tools/data_table_exporter/core/generators/localization_gen.py`、模板 `locale_pack.proto.j2` / `csharp_ui_text_ids.cs.j2` / `csharp_ui_language_catalog.cs.j2`；
   - 接入 `config_loader.py`、`exporter_config.yaml`、`orchestrator.py`、`sandbox_export.py`；
   - 更新客户端 `tools/sync_tables.ps1` 同步 `StreamingAssets/Localization/` 与 `Assets/Scripts/Localization/Generated/*.cs.meta`。
3. **步骤 3（客户端多语言底座）**：
   - 在 `mmorpg-client/Assets/Scripts/Localization/` 实现 `UiLocalizationStore.cs`、`UiText.cs`、`ClientLocalizationBootstrap.cs`、`LocalizedTmpText.cs`；
   - 在 `ClientSettings.cs` 增加 `UiLanguage`、在 `ClientLaunchArguments.cs` 增加 `-lang` 覆盖、在 `AppBootstrap.cs` 接入启动加载。
4. **步骤 4（样板模块迁移）**：
   - 样板 A（纯 C# 跨系统模型 + Tip 错误码 + 带参格式化）：迁移 `CurrencyLabels.cs` 与 `RoleNameRules.cs`；
   - 样板 B（真实 uGUI 弹窗 + 实时切语言刷新）：迁移 `BattleChallengePopup.cs` 并在 `BattleUiRoot.cs` 接入 `UiText.LanguageChanged` 对称订阅与实时刷新。
5. **步骤 5（测试与全链路门禁验收）**：
   - 编写 Python 导表器单元测试（覆盖永久 ID 防复用、非法标识符、占位符越界/语法错、合规禁词、Tip 合并与缺词回落、deterministic `.pb` 序列化）；
   - 跑沙盒导表比对验证不污染既有 84 张表，再运行正式导表 + 客户端 `sync_tables.ps1` + `client_compile_check.ps1`；
   - 编写客户端 NUnit EditMode 单测 `LocalizationTests.cs` 并连同 `RoleNameRulesTests`、`RoleRenameClientTests`、`RewardedAdModelAndComplianceTests` 执行离线 Roslyn 编译与真机反射测试全部跑绿。
6. **步骤 6（后续批次规划，待一期验收后推进）**：
   - 按模块优先级分批迁移剩余 ~310 个客户端文件（建议顺序：`App/Core/Net` → `Game/Common & Role & Team & Guild` → `UI/Ugui` 逐窗迁），配合自动化脚本扫除硬编码回归；
   - 二期接入 52 张策划表多语言与服务端系统邮件/公告 `text_id` 协议。

---

## 六、执行步骤与验收标准

| 序号 | 执行动作 | 目标文件 / 命令 | 通过标准 |
|---|---|---|---|
| 1 | 落盘设计文档 | `xuanming-server-mmo-cpp/docs/design/localization-ui-text-system.md`<br>`mmorpg-client/Docs/design/localization-ui-text-system.md` | 包含六维分析、接口契约与分期路径 |
| 2 | 生成权威源表与扩展导表器 | `data/localization/UiText.xlsx`、`TipText.xlsx`<br>`tools/data_table_exporter/core/generators/localization_gen.py`<br>`templates/locale_pack.proto.j2`、`csharp_ui_text_ids.cs.j2`、`csharp_ui_language_catalog.cs.j2`<br>`exporter_config.yaml`、`config_loader.py`、`orchestrator.py`、`tools/sandbox_export.py` | `python -m unittest` 全部通过；导表器产出 `LocalePack.cs`、`UiTextIds.cs`、`UiLanguageCatalog.cs`、`locale_zh_cn.pb`、`locale_en.pb`、`locale_manifest.json`；既有 84 张表零漂移 |
| 3 | 同步脚本与 `.meta` 护栏 | `mmorpg-client/tools/sync_tables.ps1` | 正确拷贝 `StreamingAssets/Localization/*` 并生成/校验全部 `.cs.meta` |
| 4 | 客户端底座实现 | `Assets/Scripts/Localization/{UiLocalizationStore,UiText,ClientLocalizationBootstrap,LocalizedTmpText}.cs`<br>`ClientSettings.cs`、`ClientLaunchArguments.cs`、`AppBootstrap.cs` | 核心类无 `UnityEngine` 依赖；支持 WebGL2/Android 协程与防竞态切语种 |
| 5 | 样板模块迁移 | `CurrencyLabels.cs`、`RoleNameRules.cs`、`BattleChallengePopup.cs`、`BattleUiRoot.cs` | 业务代码移除硬编码中文，全面改为 `UiText.Get/Format(UiTextIds.*)`；切语种即时刷新 |
| 6 | 编译与自动化测试验收 | `pwsh -File tools/sync_tables.ps1`<br>`pwsh -File tools/client_compile_check.ps1`<br>`pwsh -File tools/run_localization_tests.ps1` | 0 编译错误；导表器单测全绿；客户端新旧 EditMode 单测（含中/英切换与既有 `CurrencyLabels`/`RoleNameRules` 回归）全绿 |

---

## 七、二期与客户端全量清理落地总览（2026-12-03）

在保持一期架构、零破坏既有 84 张业务表与零数据库 DDL 迁移的前提下，已完成二期与客户端批量清理闭环：

1. **客户端硬编码中文批量清理（Roslyn 语法树自动抽取工具）**：
   - 新增可复用工具 `mmorpg-client/tools/LocalizationExtractor.cs` 与 `mmorpg-client/tools/run_localization_extractor.ps1`，基于 Roslyn 语法树精准提取非日志/非诊断的用户可见 CJK 字面量与插值字符串（安全跳过并发会话未提交 WIP 文件与 `App/` 调试脚手架）。*（2026-12-13 修订：当时没认出 `Log(...)` 和 `_log?.Invoke(...)`，把一部分诊断日志也抽进了表，工具和日志都已改好，见第十节。）*
   - 已自动迁移 **270 个客户端 C# 文件、10,625 处中文字符串字面量**（去重 2,027 处，新增 **8,598 条**独立条目），分模块落盘至 `data/localization/UiText_Game.xlsx`（3,416 条）、`UiText_Ui.xlsx`（5,068 条）、`UiText_WorldAndCore.xlsx`（114 条），并同步预置核心高频 UI 英文译文。
   - 后续待并发会话合入后，可直接重跑 `pwsh -File tools/run_localization_extractor.ps1 --apply` 一键迁完剩余未提交 WIP 文件。
2. **策划业务配置表多语言（`TableText.xlsx` + `LocalePack` v2 + `TableLocalizationApplier`）**：
   - `locale_pack.proto` 升级至 `format_version = 2`，启用预留字段 `repeated TableTextEntry table_texts = 5`。
   - 新增权威源表 `data/localization/TableText.xlsx`（覆盖全部 **46 张**非空客户端可见配置表、**1,797 个**可本地化单元格，含 197 个核心玩法字段英文译文），导表器自动生成零反射的 `TableLocalizationApplier.cs`；客户端启动及热切语种时自动就地叠加覆盖配置表字段并在切换回中文时精确还原。
3. **服务端系统邮件与全服公告跨端多语言（`ServerText.xlsx` + 零 DDL 令牌协议）**：
   - 新增 `data/localization/ServerText.xlsx`（`200001–200009` 全服公告、`201001–201009` 系统邮件与发件人标签），导表器自动生成 Go（`go/shared/localization/server_text_ids.go`）、C++（`cpp/generated/localization/server_text_ids.h`）与 Java（`game-common/src/main/java/com/game/localization/ServerTextIds.java`）三端一致的常量与 `Encode` / `EncodeTable` 编码器。
   - 采用向后兼容的 `@@i18n:<id>|<escaped_args>` 与 `@@i18n:tbl:<Table>:<rowId>:<field>` 协议编码：Go（`chat` / `rank` / `match`）、C++（`scene/player_mail_outbox`）与 Java（`game-chat` / `game-rank` / `game-scene`）三端已对齐并登记于 `xuanming-server-mmo/PARITY.md`。
   - 客户端 `UiText.ResolveServerText(raw, allowLocalizedToken)` 负责安全解析并在 `MailUiRoot` / `SocialUiRoot` 监听 `UiText.LanguageChanged` 即时刷新；普通玩家聊天严格传 `allowLocalizedToken: false` 防止玩家伪造 `@@i18n:` 令牌。
4. **收尾全覆盖补齐（2026-12-04）**：
   - 清理剩余 25 个已归并客户端脚本中的 949 处硬编码中文（含 `BattlePresenter` 战斗战报、`CitySettingsUiRoot`、`QdaoServerSelectView.Orientation`、协议/注销条款及可选默认参数），`Assets/Scripts/UI/` 玩家可见硬编码中文实现清零；
   - 新增 `QdaoServerSelectView.Localization.cs` 在运行时覆写烘焙预制体 `QdaoServerSelect.prefab` 全部静态文本，并在登录设置面板与主城设置面板（`CitySettingsUiRoot`）接入「简体中文 / English」即时切换入口与世界 HUD 同步刷新；
   - 新增零 GC 的 `UiLocalizationCache<T>`，将全客户端 39 处 `static readonly` 静态文案缓存全部改造为随 `SnapshotVersion` 自动失效的动态缓存；
   - 完成全量 10,850 条长尾唯一中文条目的英文补齐并校验落盘：`locale_en.pb` 实现 **100% 英文覆盖**（UI 9,475/9,475、Tip 624/624、46 张配置表 1,797/1,797，0 回退、0 残余中文）。

## 八、已知缺口：服务端代码里拼出的展示文字（2026-12-08 发现）

> **2026-12-11 更新**：C++ 场景与战斗节点已盘点并改完，见第九节。本节下文是 go/match 的盘点；其它 Go 服务由另一个窗口处理。

> go/match 错误文案英文化时顺带查出（[go-error-text-english.md](go-error-text-english.md)）。二期盘点了四类源：UI、Tip、配置表、系统邮件与公告。服务端代码里直接拼出、随应答下发的展示文字不在盘点范围，所以 `locale_en.pb` 的「100% 覆盖」不包含这一类。

**现象**：客户端把服务端下发的字符串原样嵌进本地化模板。服务端 `go/match/internal/authority/ranked.go` 的 `seasonNameFor` 返回 `第%d赛季`，并写进赛季记录；客户端 `Assets/Scripts/UI/Ugui/Ranked/RankedLobbyPanel.cs:264` 用 `UiText.Format(UiTextIds.UI_RANKED_0204, s.SeasonName)` 显示。切到 English 后，英文句子里仍然是「第3赛季」。

**go/match 盘点**（非测试代码，路径在 `go/match/internal/` 下）：

| 位置 | 下发的中文 | 性质 |
|---|---|---|
| `authority/ranked.go` 的 `seasonNameFor`；首个赛季的 `SeasonName: "第一赛季"` | 排位赛季名，落库后下发 | 可由赛季号推出 |
| `authority/tournament.go` 的 `tournamentSeasonName` | 「第%d赛季·群仙问道赛」 | 可由赛季号推出 |
| `puzzle/spec.go` 的 `DeriveHonor` | 残局荣誉称谓，四档 | 已同时返回档位码 |
| `tournament/rules.go` 的 `ClassifyHighlightTag` | 名局录标签，四种 | 已同时返回标签码 |
| `spectatechat/hub.go` 的 `SanitizeSenderName`；`tournament/spectate_cheer.go` 的 `sanitizeCheerSenderName` | 发言人名字为空时，兜底为「参战道友」「观战道友」 | 兜底名 |
| `logic/jianghu_duel_logic.go` 的 `resolveDisplayNames`、`memberNameOf` | 查不到昵称时，兜底为「道友<玩家ID>」 | 兜底名 |
| `ranked/catalog.go` 的内置角色目录 | `Name`、`RoleTag` 各 6 条 | 内置目录数据 |
| `tournament/catalog.go` 的奖励档位 | `Desc` 9 条；同表的 `MailTitle` / `MailBody` 已走 `EncodeTable("TournamentReward", ...)` | 内置目录数据 |

**建议做法**（开工前先核实客户端现有字段与表）：

1. **能由码推出的，只下发码**。赛季名由赛季号渲染，残局荣誉由档位码渲染，名局录标签由标签码渲染，都由客户端按本地化表完成，服务端不再拼文字。项目未上线、数据可清空，客户端改完后可直接删掉下发文字的字段（按 AGENTS §4，删掉的字段号写 `reserved`，不复用）。
2. **兜底名下发空串**，客户端显示本地化占位（区分参战和观战）。不选 `@@i18n:` 令牌：这几个名字字段里也会出现玩家自己写的昵称，必须保持 `allowLocalizedToken: false`，防止玩家伪造令牌。
3. **内置目录数据按二期配置表的口径处理**：进 `TableText.xlsx`，下发 `@@i18n:tbl:<Table>:<rowId>:<field>`；或者只下发行 ID，由客户端查表。
4. **验收**：
   - Go 单测钉住：这些字段不再含中文；
   - 客户端切到 English，逐个界面核对：排位大厅、赛季回顾、群仙问道赛、名局录、残局、观战聊天、江湖恩怨。
5. **其它服务同类问题**：用同一查法盘点，即列出非测试代码里的中文字面量，逐条看是否随应答下发，结果补进本节。本节盘的是 go/match；C++ 已盘完并落地（第九节）。Java 版：TODO，在 Java 仓的 `PARITY.md` 登记。

## 九、服务端不再下发配置表文字：C++ 场景与战斗节点（2026-12-11 落地）

> 第八节只盘了 go/match。本节是 C++（`cpp/nodes`、`cpp/libs`）的盘点结果和落地做法，服务端和客户端一起改完。负责人 2026-12-10 定：项目未上线、数据可清空，按最标准的做法一次改到位，不留「以后再修」。

### 9.1 需求分析

- **现象**：服务端把配置表里的中文（物品名、技能说明、赛季名、商品名……）抄进应答，客户端原样显示。切到 English，这些地方仍是中文。
- **盘点**：C++ 里有 283 处中文字面量，全部不下发（日志、断言、异常）。真正漏出去的是「读配置表的文字列，写进客户端可见的字符串字段」，共 50 处，涉及约 45 个消息。
- **同时查出的问题**：
  - 宗师署名在服务端拼成令牌存进物品，客户端按纯文字显示，玩家看到的是 `@@i18n:202073|某某`。
  - 灵宠名没拦 `@@i18n:` 前缀，玩家可以起名冒充系统文字。
  - 装备的职业名字段服务端从来没填过，玩家看到的一直是「职业 #2」。
- **目标**：玩家看到的每一段配置表文字都随客户端语种走；以后谁再把表文字塞进应答，提交时就被拦下。

### 9.2 设计分析：按来源选做法

| 情形 | 做法 | 例子 |
|---|---|---|
| 文字来自一张表，消息里有行 ID | 删掉文字字段（写 `reserved`），客户端按 ID 查自己的表 | `BagItemInfo.name`、`SeasonSealOption.description` |
| 文字来自一张表，消息里没有行 ID | 补一个行 ID 字段，再删文字字段 | `CombatAttributeInfo.attribute_id`、`EquipGemSocketInfo.socket_config_id` |
| 一个字段混了几种来源 | 保留字段，下发表令牌 `EncodeTable("表", 行 ID, "列")`，客户端 `ResolveServerText` | `BattleActorState.name`（玩家、怪物、灵宠）、`SupportEffectSource.name`（技能、词缀、法宝）、`PlayerActivityInfo.name`、节日兽详情三个名字 |
| 几段表文字拼在一起 | `ServerText` 格式 + 表令牌做参数，语序由译文决定 | 装备词缀来源「装备名 · 词缀名」 |
| 玩家写的字，没写时才用表文字 | 只下发玩家写的，没写发空串；客户端按 ID 兜底 | 灵宠名：`PetInfo.name`、`BattlePetSnapshot.pet_name` |
| 能由已有的码推出 | 不下发，客户端推 | 技能分类：`ability_kind` 3 追击、4 开场，其余看 `passive` |
| 「称号 + 名字」这类组合 | 分开存、分开发，客户端拼 | 宗师署名：`crafter_title_id` + `crafter_name` + `crafter_player_id` |

两条取舍：

- **缺行 ID 时补 ID，不发令牌**。令牌是字符串，拼写错了只有显示时才知道；ID 有类型，客户端还能拿它取图标、说明等别的列。令牌只留给混源和拼接。
- **兜底名发空串，不发「侠士#ID」令牌**（沿用第八节第 2 条）。名字字段里也会有玩家自己写的字，不能对它开放令牌解析。应答里都带玩家 ID，客户端自己显示「宗师#ID」。

### 9.3 客户端怎么接

- `Assets/Scripts/Proto/TableText/<协议文件>.TableText.cs`：给协议生成类补同名的只读属性，例如 `BagItemInfo.Name => ItemTableManager.Instance.FindById(ConfigId)?.Name ?? string.Empty`。界面代码原来读 `item.Name`，现在还是读 `item.Name`，不用逐处改。
- 切语种时 `TableLocalizationApplier` 就地改写表行，所以这些属性每次读到的都是当前语种。
- `PetDisplayNames.cs`：灵宠统一用 `DisplayName`，玩家起过名用玩家的，没起过查 `Pet` 表。改名输入框仍显示 `Name`，没起过名时留空，免得玩家直接点确认，花银两把物种名存成自定义名。
- 宗师署名集中在 `SkillCraftModels.MasterDisplayName` / `CrafterSignature`。
- 查不到表行时属性返回空串，各界面原有的「物品 · 编号」占位照常生效。

### 9.4 思想分析：值得留下的做法

1. **服务端只管数据，文字归客户端**。服务端不用知道玩家用什么语言，没有「玩家语种」这份状态，任何一个场景副本都能服务任何玩家，加减副本不受影响。新增语种只动客户端语言包，不动服务端。
2. **存档里不存拼好的文字**。署名原来把「双绝天工·某某」的令牌存进物品，称号改文案或换语种，老物品就跟不上。拆成称号 ID 和名字以后，改展示不用迁移存档。
3. **判断「有没有」看 ID，不看名字**。求购单的「要宗师署名」原来要求名字非空，名字取不到时就会把有署名的书判成没有。现在服务端（`go/trade`）和客户端都只看 `crafter_player_id`。
4. **同名只读属性自带防护**。谁把删掉的字段加回协议，生成类就和手写的 partial 重名，客户端直接编译不过。
5. **守卫看「读」，不看「发」**。只查 `set_name(row->name())` 会漏掉「先存进结构体、再下发」。现在的规则是服务端代码不许读配置表的展示文字，绕多远都抓得到；拿改之前的代码验证过，7 个文件抓出 65 处。
6. **译文覆盖单独查**。文字改由客户端表提供以后，`TableText.xlsx` 漏一格就是一处中文。检查一加上就发现漏了 410 格（后加的名著角色、灵宠和两个收藏系列），已补齐英文；还修了 12 段长文里原样显示的 `\n`。
7. **测试造文字 = 造表行**。`TableRowOverlay` 把几行配置叠到客户端表上，用完还原，单测和编辑器验收走的查表路径与线上相同。

### 9.5 漏洞分析

| 风险 | 处理 |
|---|---|
| 玩家起名 `@@i18n:…` 冒充系统文字 | 战斗里没起名的灵宠用令牌，客户端对灵宠 actor 名解析令牌，所以起名处必须拦：`IsPetNameValid` 复用 `schemename::HasReservedTokenPrefix`，与方案名同一判据，有单测。玩家名只许数字、字母和汉字，伪造不了 |
| 服务端和客户端的配置表版本不一致 | 客户端没有这一行时显示编号占位，不崩溃。上线后加行要**先更新客户端配置表，再放服务端**。原来「策划改表不用发客户端版本」只对数值还成立，改文字要更新客户端表 |
| 改名免费判断依赖中文物种名 | 原来拿 `Pet.name` 比对，只对中文客户端成立；现在只比已存的自定义名 |
| 名字取不到时覆盖旧值 | 宗师口碑台账写「最近买家」时，空名不再覆盖 Redis 里已有的名字 |
| 旧存档里的署名是令牌 | 未上线，清档即可，不写迁移 |

### 9.6 步骤分析与执行步骤

1. 协议：约 45 个消息删文字字段并写 `reserved`，补 `attribute_id`、`socket_config_id`、`crafter_title_id`、`proxy_master_player_id`、`proxy_master_title_id`。`Skill` 表删掉没人用的 `category` 列。
2. 服务端：`cpp/libs/services/scene`、`cpp/libs/services/battle` 里 50 处下发改掉，只为下发而存的结构体字段一起删。
3. 客户端：新增 `Proto/TableText/`，改技能分类、职业名、宗师署名、灵宠名的显示点。
4. 测试：C++ 单测改为核对 ID；客户端 52 个测试和验收脚本改用 `TableRowOverlay`。
5. 守卫：
   - `tools/scripts/tests/test_cpp_no_table_text_to_client.py`，CI「C++ 构建门禁」的 `test_cpp*` 自动跑。
   - `tools/data_table_exporter/tools/check_table_text_coverage.py`，CI「导表器单元测试」单独一步跑真实数据。

**没有采纳的做法**：

- 全部改发令牌、不动客户端显示点：改动小，但每条应答都要带一串 `@@i18n:tbl:…`，拼错列名不报错，界面还得处处记得解析。
- 服务端按玩家语种翻译好再发：服务端要保存每个玩家的语种，同一份广播要按语种拆开发，副本之间还要同步语言包。
- 字段留着、填空串：客户端分不清是没填还是本来就空，以后有人会再填上。

### 9.7 验证状态

- **已跑（只读，不编译）**：上面两个守卫、`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`、`check_log_text_english.py` 全部通过；客户端用到的表类型、列名、消息字段已按生成代码逐个核对。
- **没做**：协议生成、C++ / Go / Unity 编译、单测、冒烟，都交 Gemini，清单见 `docs/PROGRESS.md` 同日条目。
- **验收时要看的界面**（切到 English）：背包与装备详情、强化与镶嵌、配装、法宝、打造与代打、技能书、灵宠列表与培养、灵宠改名、商店、神秘商人、手记通行证、试炼手记、赛季印、外观衣橱、节日兽、战前选印选宠、战斗内灵宠名、战报书签。

### 9.8 Java 版与 Python 版：TODO

- **Java**：同一批协议字段删掉以后，`SeasonService`、`AfkPassService`、`SkillCraftService`、`EquipmentCraftService`、`EquipmentDisplay`、`SpiritShopService`、`TrialJournalService` 等写这些字段的地方要一起改，已登记 `PARITY.md`。
- **Python**：`nodes/scene_season.py`、`scene_equip_craft.py`、`scene_skill_craft.py`、`scene_assets.py`、`trade/commerce_engine.py` 同理。
- **两版都对齐之后**，才能从 `ServerText.xlsx` 删掉已经没人用的行（编号永不复用）：`SERVER_CRAFT_SIGNATURE_TITLE_1..6_FMT`、`SERVER_EQUIP_QUALITY_*`（5 行）、`SERVER_EQUIP_SLOT_*`（8 行）、`SERVER_PLAYER_FALLBACK_NAME_FMT`、`SERVER_MASTER_FALLBACK_NAME_FMT`、`SERVER_PET_FALLBACK_NAME_FMT`。

## 十、客户端诊断日志与玩家文案分开（2026-12-13 落地）

客户端 `Assets/Scripts` 的诊断日志、异常文案、校验问题描述全部改成英文，并加了守卫。日常规则和守卫用法写在客户端 `Docs/rules/naming-and-boundaries.md`「中文协作与英文日志约定」，这里记原因、设计和取舍。

### 10.1 需求分析

规范早就要求运行期日志用英文，代码里却有 362 处不符（45 个文件，不含玩家战报）：

| 来源 | 处数 | 后果 |
|---|---|---|
| 中文直接写在日志或异常里 | 286 | 和服务端英文日志对不上，没法一起搜 |
| 日志的文字取自 `UiText` | 69 | 日志语言跟着界面走：同一个故障，中文玩家和英文玩家的日志是两句话 |
| 玩家文案先存进变量、再写进日志 | 7 | 同上 |

查的时候还发现一个反方向的问题：登录失败时，`token verify timeout`、`POST /api/assign-gate failed: …` 这类给开发看的英文，会原样弹到玩家的登录界面上。

两个方向是同一个原因：`GameClient` 的失败上报只有一个字符串参数，既给玩家看，又写日志，写哪种文字都有一边不对。

### 10.2 设计分析

**一次失败，两段文字。** `GameClient.ReportFlowFailure(onError, playerText, diagnostic)` 是唯一的上报口：

- `playerText` 取自 `UiText`，只交给界面。
- `diagnostic` 是英文原因，写成 `[flow] failed: …`，同时存进 `LastFlowFailure`，失败回调里要原因的代码（自动驾驶、重连、换服）读它。
- `Status(...)` 只更新界面，不再顺带写日志；需要记录的进度各自写一条英文 `Log(...)`。
- 原来弹给玩家的英文，换成「连接登录服务失败，请稍后重试」或「服务器繁忙,请稍后再试。」，具体原因只进日志。

**开发工具里确实要记屏幕文字的地方**（自动建角被拒、战斗报错），写成 `shown_text="…"`，当数据记，原因另写英文。

**日志怎么又变回中文的：抽取工具。** 2026-12-03 用 `LocalizationExtractor.cs` 批量抽取玩家文案时，它只认 `LogWarning` 这类名字，不认 `Log(...)` 和 `_log(...)`；遇到 `_log?.Invoke(...)` 时连方法名都取不到。于是这些日志被当成玩家文案搬进了本地化表，上表第二行大多是这样来的。工具现在和守卫用同一条命名规则。它插入 `using` 时固定写 CRLF、把 LF 文件弄成混合换行的问题也一起改了。

**守卫怎么查。** EditMode 测试 `DiagnosticTextEnglishTests` 把源码拆成词元，看有没有中文或 `UiText` 的文字流进日志、异常和校验问题：

1. 先认出口：`Debug.*`、名字像日志的方法和委托、`new …Exception`、`new …Issue`。
2. 再认包装：一个方法把自己的字符串参数写进了出口，调用它就等于写日志。从出口往外一层层推，直到没有新的为止。现在全客户端有 139 个这样的方法。
3. 最后查文字：看这些参数里有没有中文、`UiText` 取的字，或者用它们赋过值的局部变量。

词元里没有类型，同名方法可能认错。规则是先认同一个类里的声明；没有时，只有调用写明了对象、而且全仓只有一个类声明过这个名字，才认那一个。宁可漏报，不误报。

### 10.3 思想分析：值得留下的做法

1. **给人看的文字和给机器搜的文字，从参数上就分开。** 合成一个字符串时，靠自觉永远会混。分成两个参数以后，写错了一眼就能看出来。服务端同理：玩家文案走 tip 码，错误值写英文。
2. **守卫自己找包装方法，不维护名单。** 362 处里有 131 处藏在 `Fail(stage, reason)`、`Finish(...)`、`Status(...)` 这种方法的参数里，只按 `Debug.Log` 去搜一处也看不见。手写名单会过期，从源码推出来的不会。
3. **例外要反过来查。** 登记的例外对不上源码时，测试也会红。豁免名单不会越攒越长，也不会在代码改掉以后悄悄放行别的内容。
4. **守卫和制造问题的工具用同一条规则。** 只改结果，下次再跑抽取工具又会搬回去。
5. **先拿改之前的代码验证守卫。** 守卫只证明「现在是绿的」没有意义。拿原始代码跑，292 处改过的中文字面量抓到 285 处，剩下 7 处知道为什么抓不到，才能说它真的有用。它很快就派上了用场：日志改完两天后，别的窗口重写 `CurrentMapModularScene` 时又带进 4 条中文日志，一扫就出来了。
6. **日志文字也要有断言。** `LoginQueueFlowTests` 每个用例结束时检查整段日志没有汉字，并断言玩家看到的和日志记下的是两段不同的文字。

### 10.4 漏洞分析

| 风险 | 处理 |
|---|---|
| 守卫看不见的写法：先存进字段或列表、事件带进来、返回值、`out` 参数、泛型方法转手、直接写文件 | 写明在客户端规范里，评审时靠人看。这次已逐类查过一遍，没有漏网 |
| 操作系统给的异常文字跟着系统语言走（中文 Windows 上 `SocketException.Message` 是中文） | 改不了来源。日志前半句和错误类型是英文，照样能搜 |
| 同名方法认错，误报 | 见 10.2 的归属规则；现状误报为 0 |
| 名字像日志、其实写给玩家的方法 | 登记例外。现在只有战报 `BattlePresenter` 的 `Log` 和 `PlayCast` |
| 停用的文案编号被回收 | 不回收（§2.2.2）。日志不再引用的 52 行留在表里：`GAME_SYNC_0001–0014`、`NET_BATTLEDIRECTLINK_0001–0022`、`GAME_BATTLE_0200/0201`、`GAME_GAMECLIENT_0074`、`WORLD_CURRENTMAPS_0001–0010`、`WORLD_OCCLUSION_0001–0003` |
| 验收工具拿中文词判断战报内容，界面切成英文就误报 | `CombatFxVerification`、`FrostFxVerification` 改为按当前语言的伤害模板认。全客户端查过，没有别的判断逻辑写死中文词 |
| 有脚本或文档按旧的中文日志搜 | 查过两个仓库：测试里有两处断言、`cross-zone-scene-travel.md` 有两处验收说明，都已改成新文字 |

### 10.5 步骤分析与执行步骤

1. 46 个客户端文件改 292 处中文字面量，日志里的 `UiText` 取字改成英文；占位字段逐条核对，没有丢信息。
2. `GameClient` 的失败上报拆成两段文字，`Status` 与日志分开。
3. 改受影响的断言，登录测试加「整段日志没有汉字」的检查。
4. 加守卫，登记进 `tools/run_localization_tests.ps1`（不开 Unity 就能跑）。
5. 修抽取工具。

**没有采纳的做法**：

- 用正则查 `Debug.Log` 那一行有没有汉字：看不见换行的写法、包装方法和 `UiText`，362 处只查得到 167 处。
- 写成 Roslyn 分析器：有类型信息，更准，但要往 Unity 工程里放分析器 DLL 并跟着编译器版本升级，为一条规则不值。
- 运行时拦截日志回调：只查得到当时走到的路径，失败分支恰恰最难走到。
- 日志里中英文各写一份：文件变大一倍，两份还会写得不一致。

### 10.6 验证状态

- **已跑（只读脚本，不编译）**：守卫的算法先用 Python 写成原型；C# 版写完后逐行翻回 Python，与原型对比自测片段、当前源码、改动前源码三组结果，逐条一致。当前源码除登记的战报外为 0 处。
- **没做**：客户端编译、EditMode 测试，交 Gemini，命令见 `docs/PROGRESS.md` 同日条目。
- **Java / Python 版**：共用这一个客户端，没有要同步的。
