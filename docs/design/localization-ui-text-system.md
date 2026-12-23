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
| 13 | **策划备注与内部技能代码混进玩家文案**（2026-12-11 加） | 玩家看到「首测参数，待平衡」「A34」这类开发用语 | 同一遍扫描再查策划备注词与 `Skill.prototype_code` 写法的代码（A34、SP01、SS302），命中直接拒绝产出；词表、谁跑、红了怎么办见 [skill-player-description-rewrite.md](../planning/skill-planning/skill-player-description-rewrite.md) §9。 |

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

## 八、服务端代码里拼出的展示文字：go/match 与其它 Go 服务（2026-12-08 发现，2026-12-18 完成）

> **状态（2026-12-18）**：已完成。go/match 和其它 Go 服务不再把中文展示文字下发给客户端，客户端按本地化表渲染；Go 侧加了视图单测和静态守卫，守卫已接进 CI。C++ 场景与战斗节点见第九节，客户端诊断日志见第十节。服务端改动随 `17b25fe83`、`81189e208`、`3ede93711`、`7a42bd5f6` 入库；12-18 的收尾（客户端占位名与称谓映射、喝彩字稿图、守卫提速并接 CI、观战房间事实缓存、参战者不能喝彩、文本表补行）在工作区，未提交。导表、编译、单测、冒烟交 Gemini，命令见 8.9。

### 8.1 需求分析

**现象**：客户端把服务端下发的字符串原样嵌进本地化模板。服务端 `go/match/internal/authority/ranked.go` 原来的 `seasonNameFor` 返回 `第%d赛季` 并写进赛季记录，客户端 `RankedLobbyPanel.cs` 用 `UiText.Format(UiTextIds.UI_RANKED_0204, s.SeasonName)` 显示。切到 English 后，英文句子里仍然是「第3赛季」。

**来历**：go/match 错误文案英文化时顺带查出（[go-error-text-english.md](go-error-text-english.md)）。二期盘点了四类源：UI、Tip、配置表、系统邮件与公告。服务端代码里直接拼出、随应答下发的文字不在其中，所以 `locale_en.pb` 的「100% 覆盖」不含这一类。

**查法**（盘其它服务也用这三步）：

1. 列出非测试 Go 代码里的中文字面量，去掉命令行参数说明、指标 Help、`cmd/` 下的工具和测试夹具，剩下的逐条看是否随应答下发。
2. 列出读配置表文字列（`GetName()`、`GetDesc()` 等）的地方，看读出来的字去了哪里。
3. 客户端可见的 `string` 字段，逐个追 Go 里的赋值来源。前两步看不见从服务配置、上游接口转来的文字，这一步能查出来。

**go/match 的盘点与落点**（路径在 `go/match/internal/` 下）：

| 位置 | 原来下发的中文 | 做法 | 落点 |
|---|---|---|---|
| `authority/ranked.go` 的 `seasonNameFor`；首个赛季的 `"第一赛季"` | 排位赛季名，落库后下发 | 只发赛季号 | `RankedSeasonInfo.season_name`、`MatchRankedSeasonRecord.season_name` 删 |
| `authority/tournament.go` 的 `tournamentSeasonName` | 「第%d赛季·群仙问道赛」 | 只发赛季号 | `TournamentSeasonView.season_name`、`MatchTournamentSeasonRecord.season_name` 删 |
| `puzzle/spec.go` 的 `DeriveHonor` | 残局荣誉称谓，四档 | 只发档位，`DeriveHonor` 只返回档位 | `TacticalPuzzleProfileView.honor_title` 删 |
| `tournament/rules.go` 的 `ClassifyHighlightTag` | 名局录标签，四种 | 只发标签码，返回值改为 `(tag, priority)` | `TournamentHighlightEntry.tag_label` 删 |
| `ranked/catalog.go` 的 `toPresetView` | 预设的名字、定位、说明（RankedPreset 表） | 只发行 ID，客户端查表 | `RankedPresetView.name`、`role_tag`、`desc` 删 |
| `tournament/catalog.go` 的 `RewardTierViews` | 奖励档位说明（TournamentReward 表） | 只发行 ID，客户端查表 | `TournamentRewardTierView.desc` 删 |
| `tournament/catalog.go` 的 `RewardMailText` | 领奖邮件的标题和正文；表里没填时用两句中文缺省文案 | 一律发表令牌；表里任一格为空，目录构建失败、拒绝启动 | 字段不变，内容是 `@@i18n:tbl:TournamentReward:<id>:mail_title` 和 `…:mail_body` |
| `spectatechat/hub.go` 的 `SanitizeSenderName`；`tournament/spectate_cheer.go` 的 `sanitizeCheerSenderName` | 发言人名字为空时，兜底为「参战道友」「观战道友」 | 发空串，客户端按角色显示占位 | 字段不变 |
| `logic/jianghu_duel_logic.go` 的 `resolveDisplayNames`、`memberNameOf` | 查不到昵称时，兜底为「道友<玩家ID>」 | 发空串；恩怨录收到空名时保留已记下的名字；缺名不播世界公告 | 字段不变；空名规则在 `authority/jianghu_grudge.go` |

剩下的中文字面量都不下发：命令行参数说明、指标 Help，以及 `ranked/catalog.go`、`tournament/catalog.go` 里 `DefaultFallback` 的配表镜像（进程内兜底用，视图不带文字，有单测钉住）。

**其它 Go 服务的盘点与落点**（12-09 盘点，12-11～12-12 由 Go 子窗口落地，12-18 对着代码核过）：

| 服务 | 原来下发的 | 做法 | 落点 |
|---|---|---|---|
| guild 帮战 | 无主灵脉的「无主（灵脉守卫）」「灵脉守卫」；查不到帮名时的「帮会#%d」；查不到昵称时的「道友%d」「守旗弟子%d」 | 发空串。大事记补帮会号与玩家号，客户端对帮会号 0 显示「灵脉守卫」，空名显示占位 | `GuildWarRecentLogView` 新增 `attacker_guild_id`、`defender_guild_id`、`attacker_player_ids`、`attacker_names`、`defender_player_ids`、`defender_names`（14–19） |
| guild 帮战 | 大事记里用「、」拼好的名单 | 下发名单，客户端用本地化分隔符拼 | `GuildWarRecentLogView.attacker_summary`、`defender_summary` 删 |
| guild 帮战 | 约战捷报「约战大捷：…」「势均力敌：…」 | 下发那场约战本身，客户端按胜负套模板 | `GetGuildWarOverviewResponse.last_feud_summary` 删，新增 `last_finished_feud`（25） |
| guild 帮战 | 灵脉名（八仙岛等，写死在 Go 里） | 只发灵脉号 | `GuildWarLeylineView.name` 删 |
| guild 帮战 | 无主灵脉的 AI 守方「<灵脉名>·灵脉镇守使」，用伪造的玩家号 900000000+灵脉号 | 改成怪物：每座灵脉配一个守卫副本模板（Dungeon 401–403），守方是模板里的镇守使，名字由客户端按怪物表号显示 | `war.LeylineInfo.GuardianBattleConfigID`；不再造假的玩家快照 |
| guild 帮战 | 追踪目标的等级和灵宠名（一直发 0 和空串） | 删 | `GuildWarLiveTargetView.level`、`pet_name` 删 |
| guild 经济与活动 | 捐献、帮会商店、帮会活动的名字，帮战里程碑的奖励预览（都是配置表文字） | 只发行 ID | `GuildDonateOptionView.name`、`GuildShopGoodsView.name`、`GuildActivityView.name`、`GuildWarMilestoneView.reward_preview` 删 |
| trade 求购单 | 技能名、卷轴名（Skill、SkillScrollCraft 表） | 只发行 ID | `WantedSkillBookOrderView.skill_name`、`scroll_name` 删 |
| trade 市场 | 运维在 yaml 里填的物品标题（`Commerce.ItemTitles`） | 只发物品配置号；这项配置和开写面时的校验一起删 | `TradeMarketView.title` 删；`TradeOfferInstance` 只留玩家给灵宠起的名 `pet_custom_name` |
| trade 官方商城 | 运营在 Java 商城后台手填的 SKU 标题 | 下发发放内容（物品号×数量，或货币×数额），客户端拼名字、按发放种类分类 | `OfficialSkuView.title` 删，新增 `grant_item_config_id`、`grant_item_count`、`grant_currency_type`、`grant_currency_amount` |

没查到下发中文的服务：friend、team、player_inbox、player_store、player_locator、scene_manager、data_service、db、content_guard、login、client_rpc_router、battle、role_fence、schemamigrate、table_sync。rank 的排行奖励邮件早就走 `ServerText` 令牌。

维持现状的四类，都不是本地化管线管的文字：

- **新角色随机名的前缀「道友」**：生成后就是玩家的正式名字，全服唯一，不随看的人的语种变。开别的语种区时，改该区 `RoleNameRule` 的值。
- **GM 邮件、聚宝斋上架信息、人民币寄售标题**：运营或玩家写的自由文本，按运营区的语种填。GM 邮件要多语种时，填 `ServerText` 的 `@@i18n:` 令牌。
- **发给支付渠道的商品名和退款原因**（`go/payment`）：显示在渠道自己的页面上，不经过我们的客户端。
- **屏蔽词表、敏感词表**：只用来匹配。

### 8.2 设计分析：按来源选做法

沿用第九节 9.2 的口径。go/match 用到的四种：

| 情形 | 做法 | 例子 |
|---|---|---|
| 能由已有的码推出 | 只发码 | 赛季名、残局称谓、名局录标签 |
| 文字来自一张表，消息里有行 ID | 删文字字段，客户端按 ID 查表 | 排位预设、奖励档位说明 |
| 名字查不到 | 发空串，客户端显示本地化占位 | 观战交流、喝彩、江湖恩怨里的名字 |
| 系统邮件 | 发表令牌 | 群仙问道赛领奖邮件 |

三条取舍：

- **内置目录数据只发行 ID，不发令牌**。理由同 9.2：ID 有类型，客户端还能拿它取别的列；令牌拼错了，只有显示时才知道。
- **领奖邮件发令牌，不改成行 ID**。邮件协议是所有系统邮件共用的，标题和正文本来就是字符串；客户端 `MailClient` 对所有邮件都解析令牌。玩家没有发邮件的入口，令牌伪造不了。结算时冻结进奖励行的是令牌，玩家哪天打开都按当时的语种显示。
- **兜底名发空串，不发令牌**。名字字段里也有玩家自己写的昵称，必须保持 `allowLocalizedToken: false`。

### 8.3 协议字段改动（go/match）

上线前改，字段号一律 `reserved`，不复用（AGENTS §4）。guild、trade 的字段见 8.1 第二张表。

| 协议文件 | 消息 | 删掉的字段 | 客户端怎么显示 |
|---|---|---|---|
| `match_service.proto` | `RankedPresetView` | `name` 4、`role_tag` 5、`desc` 12 | 按 `preset_id` 查 RankedPreset 表 |
| | `RankedSeasonInfo` | `season_name` 3 | `GAME_TOURNAMENT_0257`「第 {0} 赛季」 |
| | `TournamentSeasonView` | `season_name` 3 | `UI_TOURNAMENT_0058`「第 {0} 赛季 · 群仙问道赛」 |
| | `TournamentRewardTierView` | `desc` 9 | 按 `tier_id` 查 TournamentReward 表 |
| | `TournamentHighlightEntry` | `tag_label` 2 | 按 `tag` 取 `GAME_TOURNAMENT_0173`–`0177` |
| | `TacticalPuzzleProfileView` | `honor_title` 6 | 按 `honor_tier` 取称谓，见 8.4 |
| `match_authority.proto`（存档，不下发） | `MatchRankedSeasonRecord`、`MatchTournamentSeasonRecord` | `season_name` 3 | 不显示 |

名字字段保留，可能是空串（名字缺失），协议注释都写明了：`BattleSpectateChatMessage.sender_name`、`TournamentSpectateCheerItem.sender_name`、江湖战书的 `challenger_captain_name` 与 `target_captain_name`、帮会恩怨墙的 `our_captain_name` 与 `rival_captain_name`（12-18 补注释）。

### 8.4 客户端怎么接

- **同名只读属性**：`Assets/Scripts/Proto/TableText/MatchService.TableText.cs` 给上表 6 个消息补回同名属性，按 ID 或码取当前语种的文字。接法同 9.3，界面代码不用改。
- **残局称谓**：按服务端 `puzzle.DeriveHonor` 的档位显示，1 初试棋局、2 妙手破局、3 破局国手、4 奇局宗师，0 显示「残局初窥」。12-18 修了一处错位：客户端原来把 3 档当成最高档显示「万象棋圣」，1 档显示成「破局国手」。为此补了 `GAME_TACTICALPUZZLE_0125`（妙手破局，304062）和 `_0126`（初试棋局，304063）。「万象棋圣」`_0099` 不再引用，留行，不回收 ID（2.2.2）。
- **残局禁招（2026-12-22）**：可禁的技能改读 `RankedPreset` 表，技能名改读 `Skill` 表的多语言列，客户端不再手抄名单，预设换招时不用改客户端。原来手抄用的 17 条技能名 `GAME_TACTICALPUZZLE_0019–0035` 不再引用，留行，不回收 ID（2.2.2）。
- **占位名**：
  - 观战交流：`BattleSpectateChatEntry.SenderName` 改成读取时按角色取 `GAME_BATTLE_0176`「参战道友」或 `_0177`「观战道友」。原来在收到消息时取一次，切语种后旧消息不变。这两条英文改成单数 Combatant、Spectator，因为它占的是一个人的名字。
  - 喝彩飘字：空名显示 `GAME_BATTLE_0177`；「名字：短语」用 `COMMON_LABEL_VALUE_FMT` 拼。
  - 帮会恩怨墙：队长名为空时显示 `GAME_JIANGHU_0039`「无名道友」，这条记录里没有队长 ID。其它带玩家 ID 的地方照旧显示「道友 {ID}」。
- **字稿图**：喝彩条的标题、六个短语按钮和「妙法天成」飘字都是写着中文的图。只在中文界面用图，其它语种换成当前语种的文字（`TournamentSpectateCheerOverlay.ApplyLettering` 与 `SpawnSingleFloat`），切语种后下一次刷新就换过来。做法同 `GameplayWindow.ExactLettering`。
- **文本表**：`tools/scripts/match_display_text_xlsx_patch.py` 加上面两行、改两条英文。按 `const_name` 幂等，可以重跑；ID 写表时才取。

### 8.5 水平扩展：观战喝彩搬进 match 私有 Redis（2026-12-13；2026-12-22 改成攒批写、缓存读）

**问题**：喝彩的人气计数、5 秒冷却和最近 32 条记录原来存在进程内存里（`SpectateCheerHub`）。match 是多副本的，一个观众的请求落到哪个副本不固定，于是：

- 不同副本看到的人气不一样；
- 换个副本就躲过了冷却；
- 副本重启，计数清零。

**做法**：状态全部放进 match 私有 Redis（`svcCtx.MatchRedis`），副本本身不存状态，可以按 CPU 加减。

- **键**：
  - `spectate:cheer:room:{<battle_id>}`：hash，存 `count_a`、`count_b`、`seq`；
  - `spectate:cheer:recent:{<battle_id>}`：list，元素是 `<seq>:<proto>`，只留最近 32 条；
  - `spectate:cheer:cooldown:{<player_id>}:<battle_id>`：值是冷却结束的毫秒。

  人气和近期队列带同一个 hash tag `{battle_id}`，落在同一个槽，一段 Lua 里能原子地改。冷却键跟着玩家走（2026-12-22 改，原来跟着 `{battle_id}`）：它是每次发送都要碰的键，连被冷却挡掉的那些也要碰，和这一场绑在一起就全压在一个槽上。
- **发一条喝彩**（2026-12-22 改）：
  1. `SET NX PX 5000` 占本人的冷却，占不到就回「冷却中」，什么都不改；
  2. 放进**本副本这一场正在攒的一批**，没有就新开一批；
  3. 开批 100 毫秒后：这一批的发送者一次查完名字，一段 Lua 写完（两边人气各加上这批的条数、给要展示的每条取一个递增序号、`RPUSH`、`LTRIM` 留 32 条、续 2 小时过期），再读回近况；
  4. 这一批的发送者一起得到应答。没写成就回错误，不会先答成功再丢；冷却照样算用掉。

  原来是每人一段 Lua，每条还要查一次名字、查一次 TiDB「这是不是锦标赛的局」（现在从房间事实缓存里读）。
- **冷却由 Redis 判、到点自己过期**：不受副本之间时钟差的影响，冷却键也不会随观众数越积越多。
- **读**是一个只读管道（`HGETALL` + `LRANGE`），经副本内的 1 秒缓存（`SpectateCheerFeeds`），同一场同一时刻只有一个请求回源；首次拉取最多 12 条。本人的冷却只在刚进场、而且这一场有人喝过彩时读一次，之后由每次发送的应答带着，客户端自己倒数。（2026-12-22 改；原来每个观众每次轮询都读一遍，连同自己的冷却键。）
- **发送成功后回整份近况**（写完这一批之后的），带上别人刚发的。原来只回自己那一条，客户端按最新序号增量拉取，会漏掉中间别人发的。
- **Redis 出错**时 RPC 回 `ErrInternal`，记英文日志，不退回内存实现：一退回，就又成了每个副本一份计数。

**容量**（估算，未压测；2026-12-22 重写）：观战的目标是「从一个人到大半个服同时看一场」（[battle-spectate-tiered-fanout.md](battle-spectate-tiered-fanout.md)），而一场的人气与近期队列必须在一个槽上，加副本、加分片都分不开，所以读写次数都不能跟着观众数涨。

| 一场每秒打到 Redis 的次数 | 原来 | 现在 |
|---|---|---|
| 写（1000 万观众，5% 的人每 5 秒发一条） | 10 万，一个槽估计 2 万封顶 | 副本数 × 10；200 个副本是 2000 |
| 读（1000 万观众，每 2.5 秒轮询一次） | 400 万 | 每副本 1 次；200 个副本是 200 |
| 冷却键 | 每次发送一次，全在这一场的槽上 | 每次发送一次，按玩家分散到全部槽 |

原先写的是「单个分片大约能撑三五万人同时看一场……现在不做」。负责人 12-22 定的是先按最标准的做，不等压测，所以改掉了。

代价：

- 自己的喝彩最多晚 100 毫秒得到应答；看到别人的，最多再晚 1 秒。两次轮询可能落到缓存新旧不同的副本上，人气会短暂地略小一点，客户端取较大的那个，不让它往回跳。
- 副本仍然无状态：进程里只有还没应答的这一批。停机时在途请求做完就空了；进程被杀，发送者收到的是连接错误，不是「成功」。

否决的做法：

- **推送喝彩**（经网关按场广播）：要新消息、网关白名单和两版实现；轮询读的是副本内缓存，加副本就能扛。
- **人气拆成多片计数**：近期队列要一条递增的序号，客户端按它增量拉，拆开就没有全局次序了；攒批以后写入量已经和观众数无关。
- **给一场的喝彩设总量上限，超了丢掉**：人气条就不准了。
- **先答成功、后台再写**：进程一崩就丢，玩家却以为发出去了。
- **由服务端告诉客户端隔多久轮询一次**：读的是缓存，现在用不上。

**单测**：`tournament/spectate_cheer_test.go` 用 miniredis 加带 `MatchPrivateKeys` 守卫的客户端模拟两个副本，钉住跨副本共享、冷却、队列上限与过期、Redis 故障时报错；12-22 加了同时发送合成一批、一次写入（`TestSpectateCheerBatchesConcurrentSends`）。`logic/tournament_spectate_cheer_test.go` 的 `TestTournamentSpectateCheerPollsShareOneRedisRead`：一群观众同时轮询，只读一次 Redis。

### 8.6 收尾时一并修的两处（2026-12-18）

1. **参战者不能喝彩**。[观战交流设计 V1](../planning/battle-spectate-chat-v1.md) 阶段 2 要求本局参战者不能调用喝彩接口，一直没实现。现在 `SendTournamentSpectateCheer` 先查本局参战名单，参战者回 `ErrTournamentSpectateCheerInvalid`，不计人气。只拦发，不拦拉：拉到的人气数和预设短语本来就向全体观众公开，不是对局情报，拦它反而要每次轮询多读一次房间事实。
2. **观战房间事实按副本缓存 2 秒**。观战交流的发言和拉取、喝彩的发言都要读房间事实：参战名单、交流开关、可见性、截止时刻。原来每个观众每次轮询（2 秒一次）都从 TiDB 读一整行成局原件，连同整份开局请求，热门场次的读量跟着观众数涨。这些事实开局后不变，现在每个副本按场缓存 2 秒（`svc.SpectateRoomCache`）：过期后同一场同一时刻只有一个请求回源，其余等它的结果；回源失败不缓存。
   - 代价：对局结束后最多 2 秒内，观战交流还可能放行一两句。截止时刻每次按当前时间重判。
   - 回源用不随请求取消的 ctx（自带 3 秒上限）：第一个请求断开，不会连累等着同一次回源的其他观众。
   - 2026-12-22：「这一局是不是锦标赛」也从建房原件读进房间事实（原来每条喝彩单独查一次 TiDB）。
   - 单测：`svc/spectate_room_cache_test.go`（2 秒内只回源一次、过期重取、失败不缓存、过期条目会被清掉）、`logic/tournament_spectate_cheer_test.go`（参战者被拒、观众照常、两次发言共用一次回源）。

**2026-12-22 又补一处：近期喝彩与近期交流按副本缓存 1 秒**（`SpectateCheerFeeds`、`SpectateChatFeeds`，与房间事实同一个类型 `svc.SpectateRoomCache`，时长不同）。原来每个观众每 2 秒左右各读一次 Redis，热门场次的读量跟着观众数涨，又全压在这一场的一个槽上。现在缓存的是这一场的整份近况，每个人要的增量在内存里按序号切（`Room.After`、`CheerRoom.After`）。别人的话最多再晚 1 秒看到；自己刚发的那条由发送应答直接带回，不等缓存。发言本来就有单房每秒 8 条的上限，写入不用攒批。单测 `TestSpectateChatPollsShareOneRedisRead`。

### 8.7 思想分析：值得留下的做法

1. **服务端只发码、行 ID 和令牌，不保存玩家语种**。同一份应答、同一条广播发给所有人，任何副本都能服务任何玩家，加减副本不受影响。加一种语言只动客户端语言包。
2. **名字查不到就发空**，占位文字由客户端按语种出。名字字段永远不解析令牌。
3. **空名不覆盖已知的名字**：恩怨录写名字时，新名字为空就保留已经记下的。一次查询失败，不该抹掉好数据。
4. **缺名不播世界公告**：全服都会看到的那句话里，不能出现「道友 123456」这样的占位。
5. **有状态的功能，状态放 Redis，副本不存状态**：喝彩的人气、冷却、近期记录都在 Redis，冷却由 Redis 一个时钟判。要一起改的键（人气与近期队列）用 hash tag 落在一个槽，脚本原子执行；不用一起改的（冷却）跟着玩家走，不挤在同一个槽上（12-22 补）。
6. **按副本短缓存，同一时刻只回源一次**：读量与副本数成正比，不与观众数成正比（`SpectateLobbyCache`、`SpectateRoomCache`）。不变的事实缓存 2 秒；会变的近况缓存 1 秒，缓存整份、按各人的序号切增量（12-22 补）。
   写也一样（12-22 补）：热点对象的写入先在副本里攒 100 毫秒再一次写出，次数只跟副本数走；发送者等自己那一批写完才得到应答，所以不会把没写成的当成功。
7. **守卫既查「写」也查「读」**：既查中文字面量，也查读配置表文字列的地方。拿改之前的代码（`1313d539b`）验证：读表文字 14 处全部抓到，下发中文的文件全部报出；现在的代码 0 报。
8. **视图单测用协议序列化来钉**：`protojson` 输出里不许有汉字。兜底目录本身带着中文，谁把表里的文字抄回视图，单测当场就红。
9. **写着中文的图只在中文界面用**，其它语种退回文字。

### 8.8 漏洞分析

| 风险 | 处理 |
|---|---|
| 玩家伪造 `@@i18n:` 令牌冒充系统文字 | 名字字段一律 `allowLocalizedToken: false`。令牌只出现在系统邮件里，玩家没有发邮件的入口 |
| 客户端的档位映射和服务端对不上（12-18 就修了一处） | 客户端测试逐档钉住 1–4；`honor_tier` 的协议注释写明每档称谓 |
| 服务端和客户端的配置表版本不一致 | 客户端查不到行返回空串，界面原有占位生效。改文字要先更新客户端表 |
| 喝彩时 Redis 不可用 | 回 `ErrInternal`，不退回内存。观战本身不受影响。冷却可能已经占上，要等 5 秒再发；不回滚，回滚那一步自己也可能失败（12-22 补） |
| 攒批期间进程被杀 | 发送者收到的是错误，不是成功；人气少的只是没应答的那几条（12-22 补） |
| 换副本绕过喝彩冷却 | 冷却在 Redis，按场、按人一把 |
| 房间事实缓存期间对局已经结束 | 最多旧 2 秒；截止时刻每次重判；回源失败不缓存 |
| 本局参战者给自己刷人气 | 发送时查参战名单，拒绝 |
| 有人往 Go 代码里加中文展示文字，或把表里的文字抄进应答 | `tools/scripts/tests/test_go_no_display_text_to_client.py`，CI 每次提交都跑 |
| 守卫看不见的来源：服务配置、上游接口（如 Java 商城）转来的文字，或者把表行整个交给别的函数再取文字 | 写在守卫的头注释里，评审按同一规则把关；12-09 补查时用查法 3 逐个追过字段的赋值来源 |
| 赛季记录里存过 `season_name` 列 | 项目未上线，清档即可；迁移器对旧库多出来的列只告警 |

### 8.9 步骤分析与执行步骤

1. 协议：8.3 与 8.1 第二张表的字段删掉，写 `reserved`。
2. 服务端：go/match 改赛季名、称谓、标签、目录视图、兜底名（12-10～12-12，`17b25fe83`、`81189e208`、`3ede93711`）；guild、trade 按 8.1 第二张表改（12-11～12-12，同上）；喝彩搬进 Redis、领奖邮件只发令牌（12-13，`7a42bd5f6`）；参战者不能喝彩、观战房间事实缓存（12-18，工作区）。
3. 客户端：`MatchService.TableText.cs`（12-12，客户端 `a9208c41a`）；12-18 改称谓映射、三处占位名、喝彩字稿图（工作区）。
4. 文本表：`tools/scripts/match_display_text_xlsx_patch.py`，12-18 已跑，读回核对过，重跑报「already up to date」。
5. 测试：
   - Go：`ranked/catalog_test.go` 的 `TestPresetViewsCarryNoDisplayText`；`tournament/rules_test.go` 的 `TestRewardTierViewsCarryNoDisplayText`、`TestRewardMailTextIsTableTokenAndBuildRejectsEmptyText`；`tournament/spectate_cheer_test.go`；`svc/spectate_room_cache_test.go`；`logic/tournament_spectate_cheer_test.go`。
   - 客户端：`TacticalPuzzleClientTests`（称谓逐档）、`BattleSpectateChatClientTests.EmptySenderName_ShowsLocalizedPlaceholderByRole`。
6. 守卫：`tools/scripts/tests/test_go_no_display_text_to_client.py`。

**守卫的用法**：

- **谁跑、何时跑**：CI「玩家文字字段送检守卫」的第二个作业「Go 服务不下发展示文字」，每次推送和 PR 都跑。本地：`python tools/scripts/tests/test_go_no_display_text_to_client.py -v`，十秒左右。
- **查什么**：非测试 Go 代码（`cmd/` 下的工具与测试夹具包除外）里的中文字符串，只许出现在命令行参数说明和指标 Help 里，其余必须登记在 `LITERALS` 并写明去处；不许读配置表的展示文字列，和空串比较的配表校验除外。
- **红了怎么办**：改成下发行 ID 或码。确实不下发的字面量才登记。

**交给 Gemini**（项目未上线，清库）：

1. 导表（`UiText_Game.xlsx` 有新行）：在 `tools/data_table_exporter` 下跑 `python run.py`。本轮没改 proto，不用重跑协议生成；生成物与 proto 不一致时，CI 的漂移门禁会红。
2. go/match：
   ```powershell
   cd go/match; go build ./...; go vet ./...; go test ./... -count=1
   ```
   再在真 TiDB 上跑 `authority`、`logic`、`kafka`、`server` 包（设 `MATCH_IT_TIDB`、`MATCH_IT_REQUIRE_TIDB=1`）。
3. 客户端（导表之后，在 `mmorpg-client` 下）：依次跑 `tools/sync_tables.ps1`、`tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`、`tools/run_localization_tests.ps1`；EditMode 重点看 `TacticalPuzzleClientTests`、`BattleSpectateChatClientTests`、`TournamentClientTests`。
4. 冒烟：客户端切到 English，逐个界面看：
   - 排位大厅与赛季回顾：赛季名、预设名；
   - 群仙问道赛：赛季名、奖励档位、名局录标签、领奖邮件；
   - 残局：荣誉称谓按档位；
   - 观战聊天：空名显示 Spectator 或 Combatant；
   - 观战喝彩条：标题和短语按钮是英文文字，飘字是英文；
   - 江湖恩怨：恩怨墙的队长名。
   起两个 match 副本时，在 A 上喝彩，B 上要看得到同样的人气，冷却也躲不掉。
5. 红了：编译或单测红，把第一条错误报回来；冒烟时哪个界面还有中文，截图并记下界面和字段。

### 8.10 没有采纳的做法

- **服务端按玩家语种翻译好再发**：服务端要存每个玩家的语种，同一份广播要按语种拆开发，副本之间还要同步语言包（同第九节）。
- **内置目录数据也发令牌**：每条应答都带一串 `@@i18n:tbl:…`，拼错列名不报错（同第九节）。
- **喝彩保留进程内存实现，Redis 不可用时兜底**：一兜底，就又回到每个副本一份计数，冷却也能绕开。
- **领奖邮件保留中文缺省文案，表里没填时用**：缺省文案只有中文。表里漏填应该在启动时发现，而不是发出一封中文信。
- **房间事实缓存用 go-zero 的 `collection.Cache`**：它带每秒一格的时间轮和每分钟一行的统计日志，过期精度一秒。这里只要「按场 2 秒、同一时刻只回源一次」，照 `SpectateLobbyCache` 写几十行更直接，时钟能注入，好测。
- **连参战者拉取喝彩也拦**：拉到的是公开信息，拦它要每次轮询多读一次房间事实，换不来什么。

### 8.11 Java 版：TODO

已登记 Java 仓 `PARITY.md` 的「2026-12-18 go/match 与帮会、交易服不再下发中文展示文字」，以及 `docs/notes/todo_zh.md`。12-18 在 Java 仓查到要改的地方：

- `game-match`：
  - `RankedStore`（赛季名，3 处）、`TournamentStore`（「第 N 赛季·群仙问道赛」）；
  - `TacticalPuzzleSpecValidator`（称谓）、`TournamentRules` 的名局录标签；
  - `SpectateChatService`、`TournamentSpectateCheerHub`（「参战道友」「观战道友」），`JianghuDuelService`、`JianghuDuelStore`、`MatchFeatureConfiguration`（「道友<玩家ID>」）；
  - 排位预设视图、奖励档位视图里写文字的地方；领奖邮件改发表令牌，表里缺字时拒绝启动；
  - 喝彩状态搬进 Redis、参战者不能喝彩、观战房间事实缓存；喝彩攒批写、冷却键按玩家分槽、喝彩与交流的近况缓存 1 秒（12-22 补）。
- `game-guild`：`GuildWarService` 的兜底名，以及 8.1 第二张表里帮战各项。
- 交易与商城：8.1 第二张表里 trade 各项。

同步协议后，写已删字段的地方会编译不过，按编译错误逐个删即可。兜底名、称谓这类字符串，字段不删，编译器帮不上忙，要按上面的清单找。

## 九、服务端不再下发配置表文字：C++ 场景与战斗节点（2026-12-11 落地）

> 第八节是 Go 服务（go/match 与其它服务）。本节是 C++（`cpp/nodes`、`cpp/libs`）的盘点结果和落地做法，服务端和客户端一起改完。负责人 2026-12-10 定：项目未上线、数据可清空，按最标准的做法一次改到位，不留「以后再修」。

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
| 能由已有的码推出 | 不下发，客户端推 | 技能分类：`ability_kind` 3 追击、4 开场，其余看 `passive`；赛季周词缀的名称和说明：看 `affix_id`；助战预览的作用范围：看 `effect_kind` |
| 「称号 + 名字」这类组合 | 分开存、分开发，客户端拼 | 宗师署名：`crafter_title_id` + `crafter_name` + `crafter_player_id` |

两条取舍：

- **缺行 ID 时补 ID，不发令牌**。令牌是字符串，拼写错了只有显示时才知道；ID 有类型，客户端还能拿它取图标、说明等别的列。令牌只留给混源和拼接。
- **兜底名发空串，不发「侠士#ID」令牌**（沿用第八节 8.2）。名字字段里也会有玩家自己写的字，不能对它开放令牌解析。应答里都带玩家 ID，客户端自己显示「宗师#ID」。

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
8. **同一段文字只留一份，留在客户端**（2026-12-13 补）。赛季周词缀原来两边各写一份：战斗 HUD 按 `affix_id` 用客户端的文案，赛季面板和正式 PvP 大厅用服务端发来的名称和说明。中文碰巧一致，英文就成了两个名字：同一个词缀，战斗里叫 First-Turn Guard Week，赛季面板上叫 Opening Guard Week。现在服务端只发编号，三处界面都用 `SeasonModels.DescribeWeeklyAffixShort` / `DescribeWeeklyAffixDetail`。这类问题的查法：列出服务端发了、客户端手写代码一次都没读的文字字段（这次查出 `strategy_tip` 和 `SupportSkillPreview.scope`），再看同一个码是不是有两条显示路径。
9. **服务端给了原因，界面就要说出来**（2026-12-13 补）。试炼志快照里带着 `action_unavailable_reason`（比如战斗中）和 `unavailable_reason`（整本停用），窗口一个也没显示：战斗中按钮全灰，却不说为什么；整本停用时一直显示「正在读取」。现在两种原因都显示在顶部提示条；整本停用时，占位块上「正在载入」一类的文字一并换掉；服务端明确答复不可用时，也不再拿上一份记录顶着。协议里所有 `*Reason` 类字段都逐个核对过，只有试炼志漏了。

### 9.5 漏洞分析

| 风险 | 处理 |
|---|---|
| 玩家起名 `@@i18n:…` 冒充系统文字 | 战斗里没起名的灵宠用令牌，客户端对灵宠 actor 名解析令牌，所以起名处必须拦：`IsPetNameValid` 复用 `schemename::HasReservedTokenPrefix`，与方案名同一判据，有单测。玩家名只许数字、字母和汉字，伪造不了 |
| 服务端和客户端的配置表版本不一致 | 客户端没有这一行时显示编号占位，不崩溃。上线后加行要**先更新客户端配置表，再放服务端**。原来「策划改表不用发客户端版本」只对数值还成立，改文字要更新客户端表 |
| 改名免费判断依赖中文物种名 | 原来拿 `Pet.name` 比对，只对中文客户端成立；现在只比已存的自定义名 |
| 名字取不到时覆盖旧值 | 宗师口碑台账写「最近买家」时，空名不再覆盖 Redis 里已有的名字 |
| 旧存档里的署名是令牌 | 未上线，清档即可，不写迁移 |
| 客户端不认识新的周词缀编号 | 周词缀的名称和说明写在客户端（`SeasonModels`），认不出的编号显示为空，界面照常。加新词缀与配置表加行一样：**先发客户端版本，再放服务端** |

### 9.6 步骤分析与执行步骤

1. 协议：约 45 个消息删文字字段并写 `reserved`，补 `attribute_id`、`socket_config_id`、`crafter_title_id`、`proxy_master_player_id`、`proxy_master_title_id`。`Skill` 表删掉没人用的 `category` 列。
2. 服务端：`cpp/libs/services/scene`、`cpp/libs/services/battle` 里 50 处下发改掉，只为下发而存的结构体字段一起删。
3. 客户端：新增 `Proto/TableText/`，改技能分类、职业名、宗师署名、灵宠名的显示点。
4. 测试：C++ 单测改为核对 ID；客户端 52 个测试和验收脚本改用 `TableRowOverlay`。
5. 守卫：
   - `tools/scripts/tests/test_cpp_no_table_text_to_client.py`，CI「C++ 构建门禁」的 `test_cpp*` 自动跑。
   - `tools/data_table_exporter/tools/check_table_text_coverage.py`，CI「导表器单元测试」单独一步跑真实数据。
6. 2026-12-13 补：
   - 协议：`SeasonWeeklyAffixView` 删 `name`、`description`、`strategy_tip`（3、4、5），`SupportSkillPreview` 删 `scope`（11），都写 `reserved`。
   - 服务端：`player_season.cpp` 的 `FillWeeklyAffix` 只填编号与推荐印；`support_effect_rules.h` 不再写 `scope`。
   - 客户端：赛季面板、正式 PvP 大厅按 `affix_id` 显示；试炼志显示服务端给的原因，新增 EditMode 测试 `UiState_ShowsTheServerReasonWhenUnavailableOrReadOnly`。
   - 协议注释里指向本节的引用原来误写成第八节，13 个文件 46 处一并改正。

**没有采纳的做法**：

- 全部改发令牌、不动客户端显示点：改动小，但每条应答都要带一串 `@@i18n:tbl:…`，拼错列名不报错，界面还得处处记得解析。
- 服务端按玩家语种翻译好再发：服务端要保存每个玩家的语种，同一份广播要按语种拆开发，副本之间还要同步语言包。
- 字段留着、填空串：客户端分不清是没填还是本来就空，以后有人会再填上。

### 9.7 验证状态

- **已跑（只读，不编译）**：上面两个守卫、`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`、`check_log_text_english.py` 全部通过；客户端用到的表类型、列名、消息字段已按生成代码逐个核对。
- **没做**：协议生成、C++ / Go / Unity 编译、单测、冒烟，都交 Gemini，清单见 `docs/PROGRESS.md` 同日条目。
- **验收时要看的界面**（切到 English）：背包与装备详情、强化与镶嵌、配装、法宝、打造与代打、技能书、灵宠列表与培养、灵宠改名、商店、神秘商人、手记通行证、试炼手记、赛季印、外观衣橱、节日兽、战前选印选宠、战斗内灵宠名、战报书签。
- **2026-12-13 补的部分**（12-15 入库：服务端 `7a42bd5f6`，生成物 `8d07bd0b1`，客户端 `221214d31`）：
  - 已跑（只读，12-18）：`test_cpp*` 源码守卫 76 项中 75 项通过；没过的 `test_cpp_obj_freshness` 只说明本机 `.obj` 比新源码旧、还没在本机重编，按它自己的说明不算故障。`check_log_text_english.py`、`check_table_text_coverage.py`、`check_go_format.py`、`check_commit_completeness.py`、`test_client_text_fields_reviewed`、`test_go_no_display_text_to_client` 通过。
  - 有运行证据：主分支 CI 12-17 全绿，其中「C++ 构建门禁」编了 gate 和 scene；Unity 12-18 编出的 `MmorpgClient.dll` 与 Role 测试程序集已含这次的改动。
  - 没有证据：battle 节点和 `bag_test` 的编译与运行、Unity EditMode 测试是否跑过、切 English 的界面冒烟（赛季面板与正式 PvP 大厅的周词缀名要和战斗 HUD 一致；战斗中打开试炼志，顶部要写明原因）。

### 9.8 Java 版与 Python 版：TODO

- **Java**：同一批协议字段删掉以后，`SeasonService`、`AfkPassService`、`SkillCraftService`、`EquipmentCraftService`、`EquipmentDisplay`、`SpiritShopService`、`TrialJournalService` 等写这些字段的地方要一起改，已登记 `PARITY.md`。2026-12-13 又删了 `SeasonWeeklyAffixView` 的 `name`、`description`、`strategy_tip` 和 `SupportSkillPreview.scope`，Java 还在写：`SeasonService` 的周词缀、`game-battle-engine` 的 `SupportEffectRules`。试炼志的不可用原因 Java 本来就发令牌，客户端这次的改动在 Java 版上直接生效。
- **Python**：`nodes/scene_season.py`、`scene_equip_craft.py`、`scene_skill_craft.py`、`scene_assets.py`、`trade/commerce_engine.py` 同理。`scene_season.py` 的 `_WEEKLY_AFFIX_TEXT` 写的正是 12-13 删掉的三个周词缀字段；`scene_trial_journal.py` 的三条不可用原因是中文原文，客户端现在会把它们显示出来，切 English 时就是中文，要改发 `@@i18n:202208`、`202209`、`202210`。
- **`ServerText.xlsx` 里停用的行留着，不删**（2.2.2：废弃文案只停用引用、不回收编号）。C++ 已经不用的：`SERVER_CRAFT_SIGNATURE_TITLE_1..6_FMT`、`SERVER_EQUIP_QUALITY_*`（5 行）、`SERVER_EQUIP_SLOT_*`（8 行）、`SERVER_PLAYER_FALLBACK_NAME_FMT`、`SERVER_MASTER_FALLBACK_NAME_FMT`、`SERVER_PET_FALLBACK_NAME_FMT`；2026-12-13 起又有 `SERVER_SEASON_AFFIX_*`（202179–202190）与 `SERVER_SUPPORT_PREVIEW_SCOPE_*`（202013–202015）。Java 版还在用其中一部分，改完以后同样只停用。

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

## 十一、帮会与交易接本地化时的客户端取舍（2026-12-12 落地，2026-12-18 补记）

> 第八节 8.1 第二张表写了帮会、交易两服删了哪些字段、改发什么。这一节补那时客户端一侧的几条取舍，以及「灵脉守卫改成怪物」的数值依据。代码随服务端 `3ede93711`、客户端 `a9208c41a` 入库；导表补丁脚本已跑。帮战守旗阵改成登记成员真实养成是另一件事，见 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md) 末节。

### 11.1 交易确认按身份比对，不按名字

- 原来确认框要求每件东西都有非空的名字。灵宠没起过名时名字是空串（客户端显示种类名），这样的灵宠永远确认不了。现在只核身份：实例号、数量、表里确有这一行（`EconomyTradeModels.cs`）。
- Go 的 map 遍历顺序随机，服务端下发的物品顺序每次可能不同。客户端先按配置号、实例号排序，再比对和展示。
- 同一件材料原来列两遍（按实例描述一次，按配置号汇总又一次），现在描述过的实例不再汇总。
- 报价带上装备的强化等级（`TradeOfferInstance.level`，灵宠是等级），确认框显示「+N」。防的是把 +10 换成同名的 +0：名字不再是唯一线索。

### 11.2 名字在读取时算

帮战大事记、守旗列表、恩怨墙里的占位名，在**读取时**按当前语种取，不在收到消息时取一次就存下：切语种之后旧消息也跟着变（与 8.4 观战交流同一做法）。复制快照时保留原始名字（可能是空串），不把占位文字写进去。

### 11.3 帮会号 0 与空名单的含义

- 帮会号 0 只在战斗大事记里表示「无主灵脉」。
- 守方名单为空、或受害者号为 0，显示「灵脉守卫」。
- 野外没有帮会的玩家，名字后面不加帮会括号。

### 11.4 按钮、名单与英文用词

- 捐献按钮显示完整的选项名：各语种的前缀长度不同，截短会截出半个词。
- 名单统一用一条本地化分隔符拼（中文「、」，英文「, 」）。
- 帮会活动卡片最多列两个奖励物品名：卡片只排得下三行。
- 帮战文案的英文统一成：灵脉 = Vein / Spirit Vein，追杀令 = Bounty Order，约战 = Duel；中文不动。野外目标列表不再带等级与出战灵宠（8.1），`UI_GUILD_0109` 随之去掉两个占位符，客户端传三个参数。脚本 `tools/scripts/guild_war_text_wording_xlsx_patch.py`。

### 11.5 灵脉守卫改成怪物

原来无主灵脉（或占领帮没登记守旗阵）时，`guild` 伪造一份 55 级玩家快照当守方：假玩家号 900000000 + 灵脉号，名字写死在 Go 里。现在每座灵脉配一个守卫副本模板，守方是模板怪物组里的镇守使，名字由客户端按怪物表号显示。

| 灵脉 | 副本模板（Dungeon）| 怪物（Monster）| 地图 |
|---|---|---|---|
| 1 | 401 | 401 | 9000 观海长堤 |
| 2 | 402 | 402 | 34 瀑布镇 |
| 3 | 403 | 403 | 23007 听涛渔寨 |

地图随 2026-12-15～17 换图改过（原为 6 / 4 / 3），以 `go/guild/internal/war/rules.go` 的 `AllLeylines` 为准。

**数值与原快照等价**（引擎口径见 `combat_damage_rules.h`）：

- 普攻：快照是 10 ×（1 + 395 × 0.1）+ 物攻 1130 = 1535；怪物没有攻击列，10 ×（1 + 力量 × 0.1）= 1535，得力量 1525。
- 防御：护甲与防御在公式里直接相加，320 + 660 = 980。
- 抗性：快照的 255 按百分比夹到 100，受伤比例落在常驻减伤封顶 40%；怪物填 60，任何等级下同样落在封顶。
- 气血 7875、速度 195、必杀 0；不给经验、银两、掉落（帮战奖励由 `guild` 结算发），不可捕捉。
- 回合上限同 1 号副本，帮战再夹到 20 回合；PvP 伤害系数 0.3 照常生效。
- 名字共用一条文案，形象借用灵宠 10、12、16 的美术。

**fail-closed**：`war.ValidateTables` 在启动与热更时校验三个模板存在且配了怪物组，缺了拒绝启动；战斗按模板刷怪，模板没配怪物组就拒绝开局，不退回通用野怪。脚本 `tools/scripts/guild_war_guardian_xlsx_patch.py`（按 id 幂等，内容不同就中止，不覆盖；12-18 已把脚本里的地图号改成换图之后的值，空跑与表一致）。

### 11.6 验证状态与 Java 版

- 代码与单测已入库（见本节开头）；主分支「C++ 构建门禁」编过 scene。客户端 EditMode 与 Go 单测的运行记录以 Gemini 的报告为准。
- Java 版对齐项已登记在 Java 仓 `PARITY.md`「2026-12-18 go/match 与帮会、交易服不再下发中文展示文字」的帮会与交易一行（8.11）；客户端取舍只在客户端，Java 不用做。

## 十二、客户端写死文案清理（2026-12-11 起，2026-12-18 收尾）

> 英文语种下，客户端还有不少地方显示中文。这一节记原因、做法和取舍；日常规则（新文案怎么入表、切语种时窗口怎么刷新、守卫红了怎么办）在客户端 `Docs/design/localization-ui-text-system.md` §1.1、§1.2。补丁脚本 `tools/scripts/client_hardcoded_text_xlsx_patch.py` 文件头说的「写死文案清理」就是这一节。

### 12.1 需求分析

英文界面里剩下的中文，不只「代码里写了中文」一种来源：

| 来源 | 例子 | 后果 |
|---|---|---|
| 代码里写死中文 | 技能克隆三种模式的名字与说明、主界面按钮、帮会提示、10 个客户端各写一遍的「操作太快」、切线提示、跨图寻路与传送。有 12-03 批量抽取漏掉的，也有之后新写的（12-18 改版的世界地图城市预览弹窗） | 英文界面显示中文 |
| 名字取自只有中文的数据 | 世界地图的场景名、区域名来自拓扑 JSON；宠物美术目录、角色形象目录里的名字 | 同上 |
| 文字只取一次 | 窗口建好后不再改的标签；技能书快照拷贝了技能名和描述（战斗技能按钮也读它）；宠物翻牌的资源包在加载时就取好了宠物名 | 切语种后停在旧语种 |
| 拿界面文字做判断 | 技能按钮按文字前缀判断冷却、决定颜色；`SpiritShopWindow` 按是否含「折」给折扣标签去重；聚宝斋把占位文字「尚未选择资产」当作选中资产的名字存着，还用它预填标题 | 切成英文后判断出错，占位文字被当成真名字 |
| 贴图只画得出字集里的字 | 伤害飘字用数字贴图画，字集是「0123456789-+闪暴击」。英文暴击 `CRIT-123` 的字母没有字格，原来逐字跳过 | 英文下暴击只剩 `-123` |
| 译文格式 | 首次抽取时英文丢了两端空格，换行写成了字面 `\n` | 拼起来的单词粘在一起，界面显示反斜杠 |

### 12.2 设计分析

**一、代码里的中文入表。** 补丁脚本 `client_hardcoded_text_xlsx_patch.py`：

- `ADDITIONS` 一行一条（常量名、中文、英文、出处）。按目录进工作簿：`UI/` → `UiText_Ui.xlsx`，`Game/` → `UiText_Game.xlsx`，`World/`、`Net/` → `UiText_WorldAndCore.xlsx`。
- ID 写表时才取（该号段在表里和永久账本里的最大值加一），多个窗口同时加文案不抢号；按常量名幂等，可反复重跑。
- `UPDATES` 把「前半句 + 数值 + 后半句」的拆句改成带占位符的整句，英文语序才对。
- 写表与 `trade_status_text_xlsx_patch.py` 同一套：载入 → 改 → 核对载入后没被别的窗口改过 → 保存 → 读回核对。
- 同义的只留一条：限频提示 11 个客户端共用 `GAME_AFKPASS_0028`；名单分隔符共用 `COMMON_LIST_SEPARATOR`（中文「、」，英文「, 」）。

**二、只有中文的数据，显示时换成表里的名字。**

- 场景名、区域名：拓扑 JSON 由 `tools/build_world_portal_topology.py` 生成，是工具链的数据，保持中文。`WorldPortalCatalog` 用 `SceneNameTextIds` / `RegionTextIds` 把场景号、区域号对到文案条目，`ResolveFriendlyName` / `ResolveRegionName` 显示时取。漏登记会退回中文，EditMode 用例 `EveryMapAndRegionInTheTopologyHasATranslatedName` 挡住。
- 角色形象名：`QdaoCharacterCatalog.ResolvePlayerFacingName` 先查 `CharacterAppearance` 表（随语种、可热更），表里没有的旧形象才用目录名。
- 宠物美术名：`QdaoPetCatalog.Entry.PlayerFacingName` 取 `Pet` 表的名字；没有宠物号的春装条目保留目录名，玩家界面不列它们。

**三、切语种时，已经显示的文字怎么换。**

- 固定标签（`label.text = UiText.Get(id)` 赋一次值）：`UiLocalizationStore.SwitchActivePackBytes` 换包时返回「旧快照里的文字对象 → 新语种文字」对照表，`ClientLocalizationBootstrap` 用它把场景里全部 `TMP_Text`（含隐藏的）就地换掉。UI 文案、tip、配置表文字三类都在内：`TableLocalizationApplier` 把配置表行的字段直接赋成语言包里的字符串对象，表文字也认得出。
- **按对象认，不按内容认。** `COMMON_CLOSE` 和 `UI_CORELOOP_0378` 的中文都是「关闭」，英文一个是 Close、一个是 Off；按内容查只能对上其中一条。按对象查，每个标签换成的正是它当初取的那一条。代码里内容相同的字面量、拼出来的字符串都不是同一个对象，不会被误换。首次加载返回空表：屏上还没有旧语种文字。
- 拼接、带参数、或缓存了文字副本的，不在对照表里，由宿主订阅 `UiText.LanguageChanged` 重画：主界面 HUD、队伍条、任务卡、切线面板、组队窗口、NPC 名牌、庆典头顶字；技能书快照就地换成新语种的技能名、描述后通知界面（`SkillBookClient`；它读的 Skill 表此时已换好，`TableLocalizationApplier` 在启动时先订阅）；宠物翻牌重新解析资源包（`PetFlipUiRoot`，测试注入的资源包不动）。
- 登记在 `CityPanelRegistry` 的城内全屏窗口不用订阅：语言只在设置面板和登录选服两处切，设置面板打开时会关掉其余全部窗口，所以切语种时它们一定关着，重新打开时整体重画即可。
- `LocalizedTmpText`（挂在标签上各自订阅）不再使用：统一替换覆盖了它的用途，也不用逐个挂。

**四、判断看业务状态，不看文字。**

- 技能按钮的冷却颜色看 `BlockReason`；`SpiritShopWindow` 去重时比较算好的折扣标签本身；聚宝斋「未选中」用空值表示，显示时才取「尚未选择资产」。
- 伤害飘字的字格顺序写成常量（与 `digits_meta.json` 的 `chars_string` 一致）：它是贴图布局，不是文案。原来的后备值取自文案表 `UI_BATTLE_0483`，英文是 `0123456789-+EVACRIT`，元数据一缺就对错字格。`DigitFont.CanRender` 要求每个字都有字格，缺一个就整串改用文字显示，不悄悄丢字。
- 传闻里的物品名：中文用「」括，英文用直引号，两种都认（`SocialWindow.FidelityPages`）。原来只认「」，英文传闻显示成状态标签。

**五、英文书信的落款。** 中文信的落款另起一行右对齐；英文惯例是「Sincerely,」换行再写名字，左对齐留在正文末尾。`MailWindow` 只把中文落款单独排，英文不动，有注释说明。

**六、译文格式。** 补丁脚本的全表规则 `align_translation`：按中文补回英文两端的空白，字面 `\n` 换成真实换行，中文以冒号、逗号、分号收尾的，英文补一个空格。导表器同时加了检查（12.4），以后进不来。

### 12.3 思想分析：值得留下的做法

1. **按字符串对象认条目。** 一张对照表覆盖 UI、tip、配置表三类文字，固定标签不用写一行刷新代码；同一中文对应不同英文的条目也各换各的。
2. **状态里只存业务值，显示时才取文字。** 存下的文字切语种就过期，还会被拿去比较、提交。「未选中」存空值，「冷却」看枚举，名字存表号。
3. **长得像文字的数据不进文案表。** 贴图字集、与表数据比对的关键字、解析用的标点，进了表，译者一改就坏。
4. **先看语言从哪里切，再定谁要订阅。** 只有设置面板和登录选服两处，设置面板先关掉其余窗口。需要自己订阅的只剩常驻界面和缓存了副本的模型，不用逐个窗口加。
5. **导表器只拦机器判得准的格式错。** 字面 `\n`、拼接用的空格、非中日韩语种里的中日韩字符；措辞好坏不拦。规则不误报，红了就是真错。
6. **守卫反查例外**（同 §10.3 第 3 条）：登记的例外对不上源码也会红，豁免名单不会越攒越长。

### 12.4 漏洞分析

| 风险 | 处理 |
|---|---|
| 以后又在代码里写中文 | 客户端 EditMode `PlayerTextLiteralTests`：列出 `Assets/Scripts`（不含生成目录和第三方）里所有含中文的字符串、字符字面量，注释和 `[Tooltip]` / `[Header]` 的参数不算；不给玩家看的登记在测试里并写理由（12.5）。Gemini 跑 `pwsh -File tools/run_localization_tests.ps1 -Filter PlayerText`，EditMode 全量也包含；客户端 CI 没有 Unity 许可证，不会替你跑 |
| 守卫看不见的来源：JSON、预制体、资源里的中文 | 地图、区域名有登记测试（12.2 第二条）；其余靠评审 |
| 译文格式错 | 导表器 `localization_gen.py` 的 `_check_text_format`：任何语种含字面 `\n` 报错；基准中文以空格开头或结尾（拼接用）而译文没有，报错（译文以附着标点开头不算）；非中日韩语种的译文含中日韩字符或全角标点，报错。UiText、Tip、配置表文字都查。单测在服务端 CI `exporter-tests.yml` 跑；真表在导表（`dev.bat gen`，Gemini 跑）时查，红了按报错给的工作簿、行号、语种改单元格再导 |
| 切语种恰好发生在请求途中 | `AfkPassClient`、`AppearanceClient`、`GuildClient`、`MysteryMerchantClient`、`SeasonClient`、`SpiritShopClient`、`TeamClient`、`TravelPassClient`、`TrialJournalClient` 等用「当前状态文字 == 某条提示」决定清掉还是保留提示（如 `Status == LoadingMessage`）。请求途中切了语种，比较不成立：最坏是一行旧语种提示多留一会儿，或确认提示多弹一次（帮会经济恢复那处偏保守），不会写错数据，下一次状态更新或重开窗口就覆盖。为此改十几个客户端的状态结构不值，不改 |
| 同一标签先后显示两条中文相同的条目 | TMP 赋同内容的字符串时保留旧对象，统一替换按先显示的那条换。代码里标了 `shortcut:`；真遇到这种界面，让它订阅 `LanguageChanged` 重画 |
| 用界面文字起的对象名 | 宠物翻牌的无障碍名、世界导航的分类关闭按钮、灵宠面板的「Tab + 标签」：同一语种内查找一致，切语种后只有测试会按名字找，不改 |
| 停用的文案编号被回收 | 不回收（§2.2.2），不删行；表里没有「已停用」备注的惯例，也不加。这次不再引用的：`UI_BATTLE_0009`（冷却）、`GAME_MYSTERYMERCHANT_0016`（折）、`UI_BATTLE_0483`（数字字集）、`UI_GAMEPLAY_1248`–`1250`（世界地图改版前的拼句） |

### 12.5 刻意保留的中文

守卫里登记了 12 个整文件和 15 个单独的字面量，理由逐条写在测试里：

- **开发工具、验收与演示场景、沙盒**：天墉沙盒的 NPC 名只在沙盒出现（`TianyongMapBuilder.Build` 只被沙盒启动调用）；骨骼素材的开发名（`Qdao2DSkeletalRigCatalog`，325 个）只在沙盒换装展示里出现，玩家看到的形象名走 `ResolvePlayerFacingName`。
- **随机名字库** `RoleNameRules`：按中文规则拼名字。
- **与表数据比对的关键字**：「野怪」，技能分类「障碍 / 辅助 / 治疗」。
- **解析用的标点**：传闻拆句的「，。！」与引号「」，邮件称呼行的「：」，下战书时输入成员名接受的「，」。
- **字形**：选服翻页箭头「〈〉」、宠物翻牌的状态图标「！」、伤害数字字集。

### 12.6 步骤分析与执行步骤

1. 盘点：按文件列出全部中文字面量，逐处判断给不给玩家看；拿不准的看调用链（如骨骼开发名、沙盒 NPC 名）。
2. 补丁脚本：加条目、拆句改整句、全表对齐译文格式；先空跑，再真跑，逐本核对 zip 完整、无 NUL、换行未变。
3. 客户端：入表、显示时取名、判断改看业务状态、切语种刷新。动别的窗口正在改的文件前先看 `git status` 与修改时间，只做精确替换。
4. 导表器加格式检查和单测；对真表跑一遍，确认没有误报。
5. 守卫和 EditMode 用例。
6. 文档：本节、客户端规范 §1.1 / §1.2、`docs/PROGRESS.md`。

**没有采纳的做法**：

- 每个标签挂 `LocalizedTmpText`：几千个标签逐个挂，漏一个就是一处中文；统一替换一处代码全覆盖。
- 按内容建对照表：同一中文对应多条英文时换错。
- 拓扑 JSON 里直接写英文名：JSON 是生成物，语种一多就要多套；显示时按号查表，和配置表同一条路。
- 守卫用正则逐行查中文：分不清注释、`[Tooltip]` 和字符串，误报太多；复用 §10 的词法器。

### 12.7 验证状态

- **已跑（只读脚本，不编译）**：导表器新规则对真表跑一遍通过（UI 文案 9925 条、配置表文字 2242 条）；守卫的规则先用 Python 逐行移植 C# 词法器跑，当前源码 0 处违规、0 条过期例外，自测片段 5 例与预期一致；客户端代码引用的 `UiTextIds.*` 全在表里；补丁脚本空跑「已是最新」；本地化工作簿全部 zip 完整、无 NUL。
- **没做**：导表、客户端编译、EditMode、导表器 pytest，交 Gemini，命令见 `docs/PROGRESS.md` 同日条目。
- **Java / Python 版**：只改了客户端和导表器；两版服务端共用这一个客户端和这套表，没有要同步的。
