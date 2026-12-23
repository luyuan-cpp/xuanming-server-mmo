# 背包:玩法规则的策略化分层 (2026-09-01)

> **2026-11-05 变更(审计 cpp-economy#2,§6.6;未编译,待 Gemini 验证):临时格不再先进先出。**
> 满 200 件后挤掉最早那件 = 真丢(被挤掉的东西没有任何去处),现在满了就拒:入账在任何副作用之前被拒、
> 由来源保留(战斗结算整笔延后);新增 `RetrieveTemporaryItems` 让玩家把临时格的东西取回人物背包。
> 四个固定包从此全部是 `RejectWhenFull`,`EvictOldestFirst` 留在淘汰轴上、没有生产使用者。下面 2026-09 的状态说明保留为历史。
>
> **2026-11-12 变更(§6.6;未编译,待 Gemini 验证):** `EvictOldestFirst` 连同它的用例一起删除;
> 背包腾位改由 `BagService` 统一发「腾位通知」唤醒收件箱(不只临时格取回);「全部取回」全或无定为口径。
>
> **2026-11-12(补;未编译,待 Gemini 验证):淘汰轴整条删除**(§3、§6.6 (2))。`IEvictionPolicy` / `RejectWhenFull`
> (`eviction_policy.h` 删掉)、`BagProfile::eviction`、`Bag::SetEviction` / `Eviction()` / `PlanEviction`、`AddItem` / `AddItems`
> 的淘汰回执参数、`BagService::LogEvictedInstances`,以及 `ItemStore` 两个规划函数只为淘汰存在的 `exclude` 参数一起删掉。
> 背包满了一律就拒,没有任何代码路径会为腾位销毁玩家的东西。下文提到淘汰轴的地方,除特别注明外都是历史。
>
> **状态(2026-09-02):三个原始需求全部落码,P0/P1/P2 清零,未编译。**
>
> 用户最初问的三件事,现在都有完整实现与回归用例:
> ①**装备栏两个手镯位**(具名槽 + 按部位 reserve,§6.1);
> ②**临时包先进先出**(淘汰轴 + **真入包序号**,不再是 guid 近似,§6.2);
> ③**节日包只收节日道具**(`AcceptByConfigSet` + profile 注册表 + `profile_id`
> 持久化,§6.4)。
>
> 落码顺序:9-01 落 §8 第 1/2/3/6 步 → 9-01 自查修一处顺序缺陷(§6.3)→
> 9-02 第二轮 8 视角审计 + 对抗证伪,18 条全部成立并修完(§6.5)→
> 9-02 补完真序号与节日包。落码过程中推翻了 §5 原先画的 `AcceptsBatch`(§5.1)。
>
> **改了三个源 proto**:`ItemComp.acquire_seq`(字段 4)、`ItemEntry.acquire_seq`
> (字段 **13** —— 6~12 被 TODO 表预定,早先说"用 9"是错的)、
> `DynamicBagData.profile_id`(字段 4)。需按 `CLAUDE.md` §4 重生成。
> **配置表(xlsx)一个字没动。**
>
> **编译清单见 §8.2:scene 工程不能漏**(`sizeof(Bag)` 变了)。
>
> 未做且是刻意的:`AcceptByTag`(等 `CfgItem` 加 tag 列;没有列它会什么都不收,
> 比没有更糟 —— 见 §6.4)、`CfgBagProfile` 表化(注册表是可用替代)、
> 第 7 步 `IWithdrawPolicy`(按判据等使用者)。
>
> ⚠ 另见 §6.1 的查证:**整个背包域在生产侧零调用点**,这套规则今天还没有任何
> 真实使用者。第 4 步之前应先接一条真实入包链路。

## 概述

问题:`kEquipment` 的两个格子只能放手镯、`kTemporary` 应该先进先出、节日背包只能放
节日道具 —— 这些背包**数据结构完全一样**,不一样的只是规则。该不该为此抽一层?

结论:**该,但抽的不是"一层",是"几个各自只回答一个问题的正交策略"。**

标准做法是 **一个参数化的容器 + 一组正交的 Strategy,按背包类型装配出来**,
而不是继承出 `EquipmentBag / TempBag / FestivalBag`。

这句话对"布局"这一维,[bag-instance-layout-split.md](bag-instance-layout-split.md)
已经说过了:

> 扁平和格子是同一个模型的两种布局策略,不是两套背包系统。

本文档做的是**把同一个口径推广到其余几维**。上一刀拆的是**状态**(实例 / 布局),
这一刀拆的是**规则**(准入 / 淘汰 / 流出 / 过期)。

| | 上一刀(2026-08-27) | 这一刀(本文档) |
|---|---|---|
| 拆什么 | 状态:实例层 / 布局层 | 规则:六个正交轴 |
| 产物 | `ItemStore` + `IContainerLayout` + 桥层 `Bag` | `BagProfile` = 一组可替换策略 |
| 判据 | 布局层永远不认识 `config_id` | 规则永远不进快照,快照只存 `profile_id` |
| 公开 API | 逐字未变 | **应当同样逐字未变** |

---

## 1. 先把问题拆对:那三个例子不在同一个轴上

把它们抽成"一层"恰恰是错的 —— 它们回答的是三个不同的问题。

| 需求 | 真正的问题 | 属于哪一轴 |
|---|---|---|
| 装备栏两个格子只能放手镯 | 这件东西**能进哪个位置** | 摆放 Placement + 准入 Admission |
| 临时背包先进先出 | 满了之后**谁被挤掉** | 溢出 / 淘汰 Eviction |
| 节日背包只能放节日道具 | 这件东西**能不能进这个容器** | 准入 Admission |
| 显示规则 | —— | **不属于服务器**,见 §1.1 |

### 1.1 显示规则不进服务器容器

分页、排序、红点、分类页签、图标 —— 一律是客户端 View + 配置表的事。

服务器容器对"显示"唯一该负的责任是 **`pos` 与 `bag_type` 稳定** —— 这正是
`CompactPolicy`(见 split 文档 §11.2(h))那个取舍在守的东西。

一旦服务器容器开始持有"怎么显示",它就同时是模型和视图了:跨服还原、流水追溯、
单测会一起被污染。**这条不妥协。**

---

## 2. 为什么不是 `class EquipmentBag : public Bag`

这是最常见的错误答案。在本仓库它有四条各自独立的致命理由:

1. **维度爆炸。** 规则是多维正交的(准入 × 摆放 × 淘汰 × 整理 × 流出 × 过期)。
   继承只有一维。"只收节日道具 + FIFO + 不许整理"这种组合一出现,子类就要按
   笛卡尔积增殖。
2. **规则在运行期随运营配置变。** 春节包和中秋包是两套准入规则,但它们不该是两个
   C++ 类 —— 否则每上一个活动要发一次版本。
3. **值语义存不下多态。** `PlayerBagsComp::bags` 是 `std::array<Bag, kBagTypeCount>`,
   `dynamicBags_` 是 `unordered_map<uint64_t, Bag>`。装 `Bag` 子类会 object slicing。
   现在的 `SetLayout(std::unique_ptr<IContainerLayout>)` 已经绕开了这个坑 ——
   那就是正确方向,沿着它走。
4. **快照还原要的是"同一个类的不同配置"。** `bag_marshal::Unmarshal` 是
   `get_or_emplace` 出组件再逐条回填。子类型意味着还原时要先知道"这个包是哪个类"
   再构造 —— 那本质上还是配置驱动,只是绕了一圈。

对应原则:**组合优于继承**、**策略正交**、**规则数据化**。

---

## 3. 正交轴清单(本文档的主体)

按**问题**拆接口,不按**背包**拆。每个接口只回答一件事(ISP)——
**不要**做一个大 `IBagRule`。

| 轴 | 只回答一个问题 | 有副作用? | 现状(2026-09-01) |
|---|---|---|---|
| **摆放** `IContainerLayout` | 放哪一格 | 有(写槽位) | ✅ 已有 |
| **准入** `IAdmissionPolicy` | 这个包收不收这种东西 | **无**(纯谓词) | ✅ 接口 + `AcceptAll` 已落码;`AcceptByTag`(节日包)待第 5 步 |
| ~~**淘汰** `IEvictionPolicy`~~ | 满了挤掉谁 | 有 | 🗑 **2026-11-12 整条删除**。唯一会淘汰的 `EvictOldestFirst` 先删(临时格 2026-11-05 起已满即拒,§6.6),剩下的接口、`RejectWhenFull`、桥层分支与回执没有实现、也没有调用方。背包满了一律就拒,这是容器本身的行为,不再是一根可替换的轴。要重新引入见 §3.2 |
| **排序 / 整理** | 能不能重排、按什么排 | 有 | ✅ `SupportsCompaction()` + `CompactPolicy` |
| **流出** `IWithdrawPolicy` | 能不能拿出去 / 移到别的包 | 无 | ❌ 缺 → 绑定 / 任务道具 / 活动期结束(第 7 步,等使用者) |
| **过期** | 整包什么时候清 | 有 | ❌ 缺 |

> **注意"摆放"这一轴有个例外**:具名槽下"这批摆不摆得下"**不是**布局层能独自
> 回答的(要按部位分桶,而部位在配置表里)。那一问落在桥层的 `Bag::CanReserve()`,
> 见 §5.1 与 §6.1。这不是轴划错了,而是这一轴的答案天然需要两层的信息。

### 3.1 「有无副作用」那一列是纪律,不是描述

`Bag` 的核心是三段式 **`plan -> reserve -> commit`**(见 `Bag::AddStackableItem`
的注释)。这条纪律决定了每个轴能放在哪:

- **准入 / 流出必须是纯谓词** —— 只有零副作用,才能塞进 `reserve` 之前而不破坏三段。
  一旦准入检查会改状态,"失败一定发生在 reserve 之前,绝无半写状态"这句话就作废。
- 淘汰曾是唯一会改状态的规则,所以它必须**有回执**,理由见 §6.2。2026-11-12 淘汰轴删除后,
  现存的规则轴都不改状态;以后若引入会改状态的规则,同样必须有回执。

### 3.2 淘汰不能自己销毁(2026-11-12 起淘汰轴已删除,本节留作重新引入时的纪律)

与 `ItemStore::MergePartialStacks` 同一条纪律:**销毁必须两层成对进行,那是桥层的活**。
淘汰策略只负责**选出**该退役哪些 guid,由 `Bag` 执行销毁、由 `BagService` 落流水。

`Bag::AddNonStackableItem` 里那句 `// TODO: overflow to temp bag or mail` 就是这一轴的
占位符 —— 当年的实现是隐式的 `RejectWhenFull`。

删掉的理由:`EvictOldestFirst` 删了之后,这一轴只剩「满了就拒」一种实现、零个会淘汰的实现,接口、桥层的不动点规划、
回执参数和落流水都没有调用方(YAGNI)。以后真要给某个包做淘汰,按这个顺序来:

1. 先给被挤掉的东西一个去处(例如改投邮件),否则就是丢数据(§6.6 (1),审计 cpp-economy#2);
2. 再重新引入这一轴,守住当年踩出来的几条:先算到不动点再销毁(§6.5.1 族 A)、具名槽不淘汰(§6.2 (3))、
   没有回执就不淘汰(§6.5.2)、所有纯预检排在销毁之前(§7 红线 7);
3. 删除前的实现与用例都在提交 4edb25640(`cpp/libs/modules/bag/eviction_policy.{h,cpp}`、`Bag::PlanEviction`、
   `cpp/tests/bag_test/` 里的那组用例,清单见 §6.6 (2)),可照着恢复。

---

## 4. 模式对照(正式名字)

| 用在哪 | 模式 | 出处 |
|---|---|---|
| 摆放 / 淘汰 —— 一族可替换算法 | **Strategy** | GoF |
| 准入 —— 可组合的布尔判定 | **Specification** + **Composite**(`And`/`Or`/`Not`) | Evans《DDD》/ Fowler |
| 按背包类型装配一整套策略 | **Abstract Factory**(实践中叫 **Profile / Descriptor**) | GoF |
| 规则本身 | **数据驱动**,写在配置表而不是 C++ | 本仓库已有此文化:`CfgItem.equip_kind` + `CfgEquipSlot` |

### 4.1 明确**不要**用的

| 不要用 | 为什么 |
|---|---|
| **Policy-based design**(模板参数,Alexandrescu) | 编译期绑定。需要按 `BagType` / 活动 id 在**运行期**换,不适用 |
| **Chain of Responsibility** | Specification 的 `And` 组合已覆盖,再引入责任链只是多一套词汇 |
| **Template Method**(在 `Bag` 里开虚钩子给子类覆盖) | 伪装成"抽层"的继承,回到 §2 的四条理由 |
| **`if (bagType == kXxx)`** | split 文档 §1.2 已经点名这是要避免的终局 |

---

## 5. 目标形状

新增的东西**和 `layout_` 并列**挂在桥层 `Bag` 上,**绝不能进布局层**。

理由是 split 文档 §2.2 立下的那条判据:**布局层永远不认识 `config_id`,
"哪天这里需要读一次 ItemComp,这条缝就漏了"**。而准入规则天生要认识 config
(要知道这是不是节日道具),所以它只能和 `Bag::EquipKindFor()` 一样长在桥层。

```cpp
// admission_policy.h —— 纯谓词,零副作用,可脱离 Bag 单测
class IAdmissionPolicy
{
public:
    virtual ~IAdmissionPolicy() = default;

    // 这个容器收不收这种东西。**只看 config,不看当前占用**。
    [[nodiscard]] virtual bool Accepts(uint32_t configId) const = 0;
};

class AcceptAll   final : public IAdmissionPolicy {};  // 已落码:四个固定包 + 全部动态包
class AcceptByTag final : public IAdmissionPolicy {};  // 待做(第 5 步):节日包
class AllOf       final : public IAdmissionPolicy {};  // 待做:Composite,规则可组合时再加
```

### 5.1 落码时推翻的一处:`AcceptsBatch` 不属于这一层

本节原先还画了一个 `AcceptsBatch(items, layout)`,用来回答"装备栏的两个手镯位
装不装得下这一批",并把 `AcceptEquippable` 列为装备栏的准入策略。**实现时发现这
是错的**,已改。

理由有两条,第二条是硬的:

1. "这批摆不摆得下"要同时读**布局的当前占用**和**配置表**,那是桥层的活,不是
   一个只认识 config 的谓词能回答的。
2. 更关键:它**必须与 `Bag::PlaceInstance` 在同一个条件上分叉**
   (`layout_->HasSlotSemantics()`)。§6.1 那个 bug 的根就是两侧分叉条件不一致 ——
   commit 侧按具名槽去查槽位表,reserve 侧却一律拿 `FreeCells()` 作答。
   **把它做成可插拔策略,等于让"两侧必须一致"重新变成一件靠人记住的事** ——
   下一次有人给装备栏配了 `AcceptAll`,这个 bug 就原样复活,而且更难看出来。

所以具名槽的批量判定落在桥层的 `Bag::CanReserve()`,它与 `PlaceInstance` 逐字
共用那个 `if`;`IAdmissionPolicy` 只保留与占用无关的纯 config 判定(节日包收不收
这种道具)。`AcceptEquippable` 因此不存在。

代价是装备栏的 profile 里写的是 `AcceptAll` —— 读起来像"装备栏没有准入规则",
容易误解。用例 `BagProfileTest.FixedBagsCarryNoAdmissionRuleYet` 把这个取舍钉住了:
谁想把"只收装备"挪进准入策略,会先撞到它。

**推论(给第 5 步):** `AcceptByTag` 是安全的,因为"是不是节日道具"跟占用无关。
但凡将来出现"这个包最多收 3 件任务道具"这种**跟占用有关**的规则,它同样不该
进准入层,而要走 `CanReserve` 那条路。

(2026-11-12 前这里还画着淘汰轴 `IEvictionPolicy` 的形状:`SelectVictims(needed, store, layout)` 只选不毁,
`RejectWhenFull` 返回空、`EvictOldestFirst` 按入包先后选。整条轴已删除,见 §3 与 §3.2。)

### 5.2 装配点(已落码)

`comp/player_bags_comp.h` 的构造函数原本就是雏形的 Abstract Factory,只是当时
只装配了布局一维。现在它装配整个 profile:

```cpp
// 落码后(bag_system.h 定义 BagProfile,player_bags_comp.h 装配)
bags[kInventory].SetProfile(BagProfile::Flat(kBagMaxCapacity));
bags[kWarehouse].SetProfile(BagProfile::Flat(kWarehouseMaxCapacity));
bags[kEquipment].SetProfile(BagProfile::Equipment(kEquipmentCapacity));
bags[kTemporary].SetProfile(BagProfile::Flat(kTempBagMaxCapacity)); // 2026-11-05 起满即拒,同人物背包

// 待做(第 5 步):节日包按表装配
dynamicBags_[eventId].SetProfile(BagProfile::FromTable(profileId));
```

`BagProfile` 今天是 `{layout, admission}` 两个 `unique_ptr` 加一个注册 id;以后真有新的一根轴
(例如 `expiry`)就加一个字段 —— **加字段时上面四行一个字都不用改**,这正是做成 struct 而不是逐轴
setter 的理由。2026-09 加淘汰轴时兑现过这句话:只多了一个字段、一个 `Temporary()` 工厂,
装配点只有 `kTemporary` 那一行从 `Flat` 换成了 `Temporary`;2026-11-05 临时格改回 `Flat`、
2026-11-12 淘汰轴整条删除,装配点同样只动了 `kTemporary` 那一行。

`Flat()` 收一个容量参数(三个自由格包只差这个数字),`Equipment()` 收槽位数。
容量刻意**不写死在 profile 里**:它是 profile 给的**起点**,随后会被
`ExpandCapacity`(玩法解锁)或 `SetCapacityForRestore`(快照还原)覆盖 ——
它是状态,不是规则。

**它是装配器,不是新的一层** —— `Bag` 的公开 API 只增不改
(`SetProfile` / `SetAdmission` / `Admission()` 是新增的,老方法一个没动),
这与上一刀的验收判据同源。

一个刻意的不对称:`SetLayout` 要求背包**必须是空的**(槽位号在不同布局下含义
不同,带着物品换布局等于让所有已持久化的 `pos` 突然改变意义),而
`SetAdmission` **不要求** —— 准入是纯谓词,换掉它不重新解释任何已存状态。
换成更严的策略后包里可能留着新策略不接受的存量物品,那是刻意的:
**不能因为规则变了就丢玩家的东西**(同 §7 红线 7)。

---

## 6. 三个需求逐个落地

### 6.1 装备栏两个手镯位 —— 机制已完成,但 `reserve` 阶段有洞

**已完成的部分,不要重做:**
`FixedSlotLayout` + `CfgItem.equip_kind` + `CfgEquipSlot`(两行同 `equip_kind` = 两个
手镯位)+ `Bag::FindFreeSlotForKind()`(找"第一个空的接受槽")。整条链完整,
见 split 文档 §11.2(d)。

#### 缺陷:`CanFit()` 对具名槽说谎 —— 已落码,未编译

> **2026-09-01 已修,但尚未编译、尚未跑过用例**(按 `CLAUDE.md` §10.1,构建由
> Gemini 执行)。下面的推演仍是**静态阅读**的产物;回归用例已一并写好
> (`EquipmentReserveTest` 套件),跑通之前不要当作"已验证"。

`FixedSlotLayout` 继承 `FlatLayout` 且**没有覆盖 `CanFit()`**,于是:

| 位置 | 代码 | 后果 |
|---|---|---|
| `container_layout.cpp:16` | `FlatLayout::CanFit` = `FreeCells() >= count` | 只数空格,不问部位 |
| `bag_system.h` `IsSpaceInsufficient()` | `!layout_->CanFit(gridCount, kSingleCell)` | 装备栏预检失真 |
| `bag_system.cpp:339` `AddNonStackableItem` | `if (IsSpaceInsufficient(pieceCount))` | 同上 |
| `bag_system.cpp:105` `CheckSpaceFor` | `if (!layout_->CanFit(instancesNeeded, kSingleCell))` | 同上 |

推演路径(装备栏 10 格、2 个手镯位、当前全空,一次放 **3 只手镯**):

1. `AddNonStackableItem` 的 `IsSpaceInsufficient(3)` **通过** —— 10 格空着
2. 循环:第 1、2 只 `PlaceInstance` 成功
3. 第 3 只 `PlaceInstance` -> `FindFreeSlotForKind` 返回 `kInvalidSlot`
   -> `store_.Erase(guid)` -> 返回 `kBagAddItemBagFull`
4. **前两只留在包里,函数却返回失败**

`AddItems(ItemCountMap)`(`bag_system.cpp:524`)同样漏 —— `CheckSpaceFor` 也只调
`CanFit`,`RETURN_ON_ERROR` 会在半批状态下退出。这正是那段注释发誓不会发生的事:

> 事务语义:与 RemoveItems 完全对称。任何一项不满足就整体失败,
> 绝不做"前几种已进包、后一种失败"的部分添加。

**这个洞就是"缺准入轴"的直接证据**,也正是 `IAdmissionPolicy` 必须有
`AcceptsBatch(items, layout)` 而不能只有单件 `Accepts` 的原因:
**具名槽的容量是按部位分桶的,不是一个标量**,`FreeCells()` 这个数字对它没有意义。

两种修法:

| 修法 | 评价 |
|---|---|
| `FixedSlotLayout` 覆盖 `CanFit` | 做不到 —— 它认不得 `config_id`,而"这批里几只是手镯"必须查表。硬做就是让布局层认识 config,§5 那条判据当场破 |
| 把判定提到桥层 | **正解,已采用**。与 `EquipKindFor` / `FindFreeSlotForKind` 同层同源 |

#### 实际修法

新增 `Bag::CanReserve(instancesByConfig, totalInstances)`,取代三处 reserve 里的
裸 `CanFit` / `IsSpaceInsufficient`(`CheckSpaceFor`、`AddNonStackableItem`、
`AddStackableItem`)。它做三件事:

1. 先问格子数(`layout_->CanFit`)—— 任何布局都要过;
2. `if (!layout_->HasSlotSemantics()) return true;` —— **这一行是整个修复的要点**,
   它与 `PlaceInstance` 的分叉条件逐字相同;
3. 具名槽:把需求按**部位**汇总(不是按 config —— 两件不同的手镯共用同一对槽位),
   再逐部位比对空槽数。

配套:抽出文件级静态函数 `IsFreeSlotForEquipKind()`,让
`FindFreeSlotForKind`(commit 侧)与新增的 `CountFreeSlotsForKind`(reserve 侧)
**共用同一条"可用空槽"判据** —— 两侧各写各的,正是这个 bug 的成因,不能再犯第二次。
它顺带补上了原先漏掉的 `slot < Capacity()` 过滤(容量可被快照还原改小)。

`IsSpaceInsufficient()` 保留为公开 API(对自由格布局仍然正确),但注释里标明了
它对具名槽不完整;`IContainerLayout::CanFit` 与 `FixedSlotLayout` 的注释也各加了
一段,说明"这里为什么不能覆盖 CanFit"。

**错误码刻意没变**:准入/槽位不足仍返回今天那两个码
(`kBagAddItemBagFull` / `kBagInsufficientBagSpace`;2026-12-11 前叫 `kBagItemNotStacked`(6006),已退役,见 [tip-code-axis.md](./tip-code-axis.md) §2.11,本文其余处同改),只是**失败时机**从 commit 中途
提前到写入之前。想把"这个包不收"与"满了"分开,需要给 `bag_error_tip.proto` 加
新码 —— 那要重生成,留到后续。

#### 可达性:已查证 —— **今天不可达,因为整个背包域在生产侧零调用点**

2026-09-01 查证结果(`grep` 判据附后):

| 问题 | 答案 |
|---|---|
| 生产代码里谁调用 `Bag::AddItem` / `AddItems`? | **没有人。** `cpp/libs/services` 与 `cpp/nodes` 零命中 |
| 谁调用 `BagService::*`? | **没有人。** 全仓提到 `BagService` 的非测试位置全是注释 |
| 谁用 `PlayerBagsComp`? | 只有 `bag_marshal.{h,cpp}`(序列化 / 跨服还原) |

```bash
grep -rn "BagService" --include=*.cpp --include=*.h cpp/ | grep -v modules/bag/bag_service | grep -v ^cpp/tests
grep -rn "\.AddItem\|AddItems" --include=*.cpp cpp/libs/services cpp/nodes
```

所以**背包今天只被"存"和"还原",没有任何玩法入口**——加物品、扣物品、整理这些
公开 API 的唯一使用者是 `bag_test`。这与 `player_bags_comp.h` 里记的那段历史
(2026-05-17 之前"production code had ZERO instantiations")是同一件事的延续:
组件建起来了,玩法链路仍然没接。

**推论一(给这个 bug):** 它是**定时炸弹,不是正在流血**。穿戴 / 邮件附件 /
掉落任一条链路接上来的当天就会踩上,但今天线上不会因为它掉装备。修得早是对的,
优先级不必按"线上事故"排。

**推论二(给第 4~6 步,更重要):** 节日包、FIFO 临时包都是**玩法规则**,而玩法
入口不存在。在一个没有调用者的容器上继续叠规则,等于在空中盖楼 —— 规则写完了
也没有任何路径会去执行它,连"跑一遍看看对不对"都做不到,只能靠单测自证。
建议在推进第 4 步之前,先把**至少一条真实入包链路**接到 `BagService::AddItem`
(掉落拾取或邮件领取都行),让这套规则有第一个真实使用者。这与第 7 步的判据
是同一条:**没有使用者的东西不要提前造。**

### 6.2 临时背包 FIFO —— 2026-11-05 起停用,2026-11-12 连同淘汰轴删除(本节为历史)

> 2026-11-05:临时格改为满即拒,理由与新协议见 §6.6。2026-11-12:`EvictOldestFirst` 与测试专用的
> `FifoEvictingProfileForTest` 一起删除,随后整条淘汰轴删除(§3、§6.6 (2))。真入包序号还在(包内实例序仍按它排)。
> 下文的回执、不动点规划、具名槽不淘汰都是 2026-09 的实现,今天的代码里已经没有;它们是重新引入淘汰时要守的纪律(§3.2)。

#### (1) 挤掉的东西是玩家资产,不能无声消失

这个坑已经踩过并解决过一次:`MergeAndCompact` 退役实例时用
`std::vector<DestroyedInstance> *destroyedOut` 回执,由 `BagService::MergeAndCompact`
落 `transaction_log` —— 因为 `item_uuid` 是外挂回收的关联键(split 文档 §11.1(g))。

**FIFO 淘汰与它完全同构,照抄这个形状:**

- `Bag` 只**报告**退役了哪些(销毁前抓拍 `guid` / `config` / `size`)
- `BagService` 落流水
- 生产代码不许直接调纯容器那层

#### (2) FIFO 需要"入包顺序",而现在没有这个状态

| 候选 | 能不能用 |
|---|---|
| `pos` | ❌ 布局的事,没有时间序 |
| `guid`(snowflake) | ⚠️ 高位是时间,**近似**单调,但两条路径会打乱:①跨服迁移带回来的是**源服 node** 铸的号;②`AddItems(std::vector<InitItemParam>)`(邮件附件)**沿用调用方预设的 guid** |
| 新增显式字段 | ✅ **正解** |

给 `ItemEntry` 加一个显式的获得序号 / 时间戳字段。
**字段号 6/7/8 已被 TODO 预定**(enchant / affixes / gem,见
`proto/common/database/bag_quest_mail_data.proto`),**用 9**。

> **2026-09-02 已落地,不再是近似。** 新增 `ItemComp.acquire_seq`(字段 4)与
> `ItemEntry.acquire_seq`(**字段 13** —— 6~12 被上面那张 TODO 表预定了,早先
> 说"用 9"是错的)。
>
> 盖章点是 `ItemStore::Insert` —— 本仓库唯一的实例创建口径:
>   * `acquire_seq == 0` → 盖当前水位(新实例 / 旧存档没盖过章);
>   * `acquire_seq > 0` → 原样保留,并把水位抬到它之上(快照带回来的章)。
>
> 于是"店里每个实例都有非零、同包内单调的序号"是**结构保证**,淘汰策略可以直接
> 比大小。`Clear()` 复位水位,免得反复还原的实体涨到没有意义的大数。
>
> 刻意**不做** `seq==0 时回退 guid` 的混排:两个数域混排会让旧存档的物品永远
> 排在最后,先进先出照样挤错人。补盖比回退干净。
>
> 回归用例 `AcquireSeqTest.FifoFollowsSequenceNotGuid` 把这件事钉死:它让
> **更早进包的那件拿到更大的 guid**(跨服 / 邮件附件的真实形状),按 guid 排就会
> 挤错人。

#### (3) 落码后的实际形状

> 2026-10-15 起 `ReserveOrEvict` / `ReserveForBatchAdd` / `ReserveBatch` 已删除，由 `Bag::AddItems` 候选提交取代；下文为历史。

| 环节 | 落在哪 |
|---|---|
| 选谁退役(零副作用) | `EvictOldestFirst::SelectVictims` —— 腾不够就返回**空**,绝不"能腾多少算多少" |
| 真销毁(两层成对) | `Bag::ReserveOrEvict` —— 且**先算清楚腾了够不够,够了才销毁** |
| 回执 | `AddItem` / `AddItems` 新增的 `evictedOut`(可选参数,老调用方不受影响) |
| 落流水 | `BagService::LogEvictedInstances` → `LogItemDestroy`,**无论本次入包成败都落** |

三条容易写错、已经用例钉住的地方:

1. **具名槽一律不淘汰。** 装备栏配的是 `RejectWhenFull`,桥层还有第二道锁
   (`ReserveOrEvict` 见到 `HasSlotSemantics()` 直接拒)—— 两道一起,才挡得住
   "有人手工把 `EvictOldestFirst` 配到装备栏上"。
   用例 `EvictionPolicyTest.NamedSlotsNeverEvictEvenWithAnEvictingPolicy`。
2. **淘汰之后必须重新规划。** 被挤掉的可能正是本次打算并进去的未满堆(临时格里
   同 config 的旧堆恰恰最早进包),不重算就会拿着已销毁的 guid 去 `ApplyStackFill`。
   `AddStackableItem` 与 `ReserveBatch` 各有一次重规划,两遍是确定上界不是循环。
3. **`CheckSpaceFor` 保持纯预测。** 它按"不破坏现状"回答,于是对会淘汰的包偏
   保守。真入包路径改走 `ReserveForBatchAdd` —— 否则纯预测会抢在淘汰之前把整批
   拒掉,先进先出在批量路径上永远不生效。这一条正是 `BagService` 那两处批量闸
   必须一起改的原因。用例 `CheckSpaceForStaysPureAndNeverEvicts`。

> 注意 `ItemComp`(`proto/common/component/item_base_comp.proto`)今天只有
> `item_id` / `config_id` / `size` **三个字段** —— split 文档里"proto 里已按已知
> 字段号预留了强化等级 / 词条 / 镶嵌"指的是 `ItemEntry`(持久化),不是 `ItemComp`
> (运行时)。FIFO 序要在运行时可读,**两边都得加**。

### 6.3 落码时自己踩出来的一个同族缺陷(已修)

> 2026-10-15 起 `ReserveOrEvict` / `ReserveForBatchAdd` / `ReserveBatch` 已删除，由 `Bag::AddItems` 候选提交取代；下文为历史。

加淘汰轴的当天,在同一份代码里又造出了一个**和 §6.1 同一家族**的问题:
**一个会失败的判断站错了位置。**

`ReserveOrEvict` 会为了腾位真的销毁实例,而它被放在了 `CanMintGuid` 这类
**零副作用预检的前面**。后果:发号器被 fence(跨服失租等)时,临时格已经挤掉
最早那件东西,然后整批拒绝 —— **玩家的资产白丢,而且这次连"放不下"都不是,
是根本不该开始**。

四处同病,全部已改为「纯预检 → reserve/腾位 → commit」:

| 位置 | 原来的顺序 | 改后 |
|---|---|---|
| `AddNonStackableItem` | reserve → 铸号预检 | 铸号预检 → reserve |
| `AddStackableItem` | plan → reserve → 铸号预检 | plan → 铸号预检 → reserve |
| `AddItems(ItemCountMap)` | reserve → 铸号预检 | `PlanInstances` → 铸号预检 → reserve |
| `AddItems(vector)` | reserve → guid 撞车预检 → 铸号预检 | `PlanInstances` → 两道预检 → reserve |

`AddStackableItem` 那处的铸号预检因此变得**略保守**(万一腾位后重新规划发现
全并得进去、根本不用铸号,也已经拒了)。这是刻意的取舍:**宁可少收一次,
不可错杀一件。**

判据升级成一条红线(§7 第 7 条),用例
`BagFencedGeneratorTest.EvictionNeverHappensBeforeAPureCheckCanRefuse`。

> 这条值得记住的原因不是"改了个 bug",而是:**引入第一根有副作用的轴,会把
> 整个模块里所有判断的先后顺序从风格问题变成正确性问题。** 三段式
> (`plan -> reserve -> commit`)此前之所以好写,是因为前两段都是纯的;淘汰打破
> 了这个前提,于是每一处 reserve 都要重新审一遍"我前面还有没有会失败的判断"。

### 6.4 节日背包 —— 已落码(用名单式准入,不等 tag 列)

`generated/code/proto/item_table.proto` 今天只有三列:

```proto
message ItemTable {
    uint32 id = 1;
    uint32 max_stack_size = 2;
    uint32 equip_kind = 3;
}
```

**没有任何分类 / 标签列。** 加列要改二进制 xlsx 源表 + 跑导表工具 —— 不是代码能
落地的事,而且据 `configtable-unversioned-source-xlsx` 那条记录,这些源表连 SVN
都没进,手改风险很高。

#### 落码采用的方案:名单式准入(`AcceptByConfigSet`)

**不等表列,今天就完整可用。** 名单由创建这个包的玩法(活动系统)在注册 profile
时给出 —— 那边本来就知道自己发哪些道具。

为什么不先把 `AcceptByTag` 写好占位:**没有 tag 列,它对所有东西都会读到
`tag == 0` → 什么都不收**,节日包直接变成黑洞,比没有更糟。等 tag 列真的落地,
再加一个约二十行的 `AcceptByTag` 与它并列即可 —— `IAdmissionPolicy` 一个字都不用
改,这正是把准入做成策略的意义。

#### profile 注册表:规则不进快照,进快照的只有一个 id

`BagProfileRegistry`(`bag_profile_registry.{h,cpp}`)把两件事分开:

| | 归属 | 去向 |
|---|---|---|
| "这个包是哪套规则" | **玩家数据** | `DynamicBagData.profile_id`,**必须持久化** |
| "那套规则具体是什么" | 代码 + 配置 | 注册表里的工厂,**绝不进快照**(§7 红线 5) |

`Make(profileId, capacity)` 查不到时 **fail-open**:退化成自由格 + 什么都收,
打 ERROR,但**保留 id** —— 活动下线 / profile 未注册 / 脏数据,都不能因此让玩家
的东西没地方放;保留 id 才能让活动重新上线后这个包自己变回去。口径与
`InsertItemForRestore` 一致:**位置可以变,规则可以退化,物品不能丢**。

`CfgBagProfile` 表仍是终局,但那时的改动**只在注册表内部**(`Make()` 改成先查表、
查不到再回退到已注册工厂),调用方一行都不用动。

#### 原设计里"先加列"的那段(保留作对照)

| 表 | 新增列 | 含义 |
|---|---|---|
| `CfgItem`(`data/Item.xlsx`) | `tag` / `category` / `activity_id` | 这件东西属于哪一类 |
| `CfgBagProfile`(新表) | `profile_id` / 布局类型 / 容量 / 接受哪些 tag / 淘汰策略 / 能否整理 / 过期时间 | 一个 profile 的全部规则 |

这与 `equip_kind` + `CfgEquipSlot` 是同一个套路:**规则由表数据定义,
C++ 里不写死任何一个 tag 值。** 这条在装备槽上已经做对了。

#### 载体用 `dynamicBags_`,但快照缺 `profile_id`

`comp/player_bags_comp.h` 的注释已经明确:节日包属于运行时 / 临时背包这一档,
**不要加进 `BagType` 枚举**(那是持久化契约,不能为活动增殖)。

**缺口(2026-09-02 已补)**:`BagAllData.DynamicBagData` 原先只带
`bag_id + capacity + items`,**没有 profile id** —— 规则一挂到包上,跨服回来就会
退化成默认自由包,规则静默消失。现已加 `profile_id = 4`,并在 `bag_marshal` 两侧
接好:Marshal 写 `bag.ProfileId()`;Unmarshal **先 `SetProfile(registry.Make(...))`
再放物品**(`SetProfile` 只接受空包,顺序反了规则装不上)。

---

### 6.5 第二轮审计(2026-09-02):8 视角独立审查 + 对抗证伪

当天代码零编译、零运行,又刚被同一个人复审过一遍 —— 盲区不变。于是换成
**8 个互不知情的审查视角**(三段纪律 / 淘汰 / 层不变量 / 编译级 / 测试有效性 /
编排与流水 / 还原路径 / 生命周期)各自读代码,36 条原始发现去重成 18 条,再对每条
派 2 个证伪者对着真实代码反驳。证伪阶段撞了会话限额(29 个证伪者未返回),
未被证伪的 13 条由人工逐条复核。**结果:18 条全部成立**(其中 1 条降为"存疑,
加防御")。

> 2026-11-12 淘汰轴整条删除:族 A 的不动点规划与 `exclude` 集、P2 的「没有回执就不淘汰」与「格子碎片按 `RejectWhenFull`
> 处理」随轴删掉,本节其余修法仍在(`SetProfile` 整套换或不换,今天是两根轴)。§6.5.3 列的淘汰相关用例的去向见 §6.6 (2)。

#### 6.5.1 P0(3 族 5 条)—— 全部是淘汰轴引入的,全部已修

> 2026-10-15 起 `ReserveOrEvict` / `ReserveForBatchAdd` / `ReserveBatch` 已删除，由 `Bag::AddItems` 候选提交取代；下文为历史。

| 族 | 缺陷 | 根因 | 修法 |
|---|---|---|---|
| **A** | 淘汰掉的正是本批要并入的同 config 未满堆 → 腾位后需求变大 → 已销毁却整批失败 | 缺口按**淘汰前**的规划算;`EvictOldestFirst` 不排除并入目标;第一版注释"不是数据能触发"是错的 —— 临时格拾取同种材料就是日常路径 | `ReserveOrEvict` 改为**先算到不动点再销毁**:把牺牲者当作已不存在重新规划(`PlanInstances` / `ItemStore` 两个规划函数新增 `exclude` 集),需求变大就多选牺牲者,稳定了才真 `DestroyItem`。收敛上界 `store_.Size()` 轮 |
| **B** | `BagService::AddItems` 自带一套批量循环,不经过 `Bag::AddItems`,于是 §6.3 挪到前面的预检在编排层根本没跑 —— fence / guid 撞车时先挤掉旧物再失败 | 预检写在 `Bag::AddItems` 里而不是 reserve 入口里,两套循环漂移 | 全部纯预检并进 `ReserveForBatchAdd`(两个重载),`Bag::AddItems` 与 `BagService::AddItems` 都只调它;vector 重载额外带预设 guid 撞车预检;fence 下**连腾位也不做**(腾位后重规划可能把纯并堆变成要铸号的溢出) |
| **C** | 单件沿用预设 guid 时,`store_.Contains` 这道零成本预检排在腾位之后 | 与 vector 批量入口不对称 | `AddNonStackableItem` 在 `ReserveOrEvict` 之前加 `Contains` 预检 |

#### 6.5.2 P1 / P2(8 条)—— 已修

> 2026-10-15 起 `ReserveOrEvict` / `ReserveForBatchAdd` / `ReserveBatch` 已删除，由 `Bag::AddItems` 候选提交取代；下文为历史。

| # | 缺陷 | 修法 |
|---|---|---|
| P1 | `count==0` 条目过了预检、逐件 `AddItem` 才拒,半批且取决于哈希序 | `ReserveForBatchAdd` 两个重载在最前面拒零数量(`CheckSpaceFor` 保持宽容,既有口径) |
| P2 | 槽位表出现重复 id 行时 `CountFreeSlotsForKind` 多数空槽,reserve 又比 commit 乐观 | 按物理槽位 id 去重 |
| P2 | `SetProfile` 非原子:非空包上 `SetLayout` 被拒、另外两根照换,得到"旧布局 + 新淘汰策略" | `SetProfile` 要求空包且三根轴齐全,否则整套不换 |
| P2 | `evictedOut == nullptr` 时照样销毁,回执无声丢弃 | **没有回执就不淘汰**(按 `RejectWhenFull` 处理)—— 从注释变成闸 |
| P2 | `SetCapacityForRestore` 可把容量压到已占槽位之下,Debug 断言 / Release 永远满 | 拒绝缩到 `OccupiedSlotCount()` 之下 |
| P2 | `ApplyStackFill` 对悬空 entity 零防御(entt Release 下 UB) | `registry_.valid()` 防御 + `LOG_ERROR`;真正的保证仍是"淘汰后必重规划" |
| P2 | 格子布局碎片时 `ReserveOrEvict` 把"空格够却摆不进"当编程错误吼 | 识别为"容量不是标量",按 `RejectWhenFull` 静默处理 |
| 文档 | `bag_service.h` 仍写"transactional / all-or-nothing space check" | 更正为实际口径:reserve 之后逐项不再失败,但临时格上 reserve 本身可能已销毁旧物 |

> 2026-10-15 起 `StackFill` 存 guid，失效时 `Find` 为空并记 `LOG_ERROR`，不再有 entt UB。

#### 6.5.3 覆盖缺口(3 条)—— 已补用例

- fence 顺序用例只走了不可叠加 + ItemCountMap → 补 `StackableSpillNeverEvictsWhenGeneratorIsFenced`、`VectorBatchNeverEvictsWhenGeneratorIsFenced`
- 准入轴全是 `AcceptAll` 走 true 分支,删掉两处 `Accepts` 判断也全绿 → 补 `RejectingAdmissionRefusesBeforeAnyWrite`(`RejectAllAdmission`)
- "被挤掉的实例必须落 `LogItemDestroy`"零用例 → 见 §6.5.4

新增回归:`EvictingTheMergeTargetStillLandsEverything`(族 A 核心,修复前必红)、
`EvictingTheMergeTargetInABatchStillLandsEverything`、`MergeTargetThatIsNotOldestSurvivesAndAbsorbs`
(对照:不能退化成一律按最坏情况多挤)、`PreassignedGuidCollisionRefusesBeforeEvicting`、
`ZeroCountEntryRefusesWholeBatchBeforeAnyWrite`、`NoReceiptSinkMeansNoEviction`、
`SetProfileOnANonEmptyBagChangesNothing`、`CapacityNeverShrinksBelowOccupiedSlots`。

#### 6.5.4 教训

1. **同一个人复审同一份代码,盲区不变。** §6.3 那次自查抓到了"预检站错位置",
   却没抓到"缺口按淘汰前算"—— 两者相隔十行。8 个视角里有 6 个各自独立报了后者。
2. **"不是数据能触发的情形"这句话每写一次都要给出触发不了的证明。** 第一版
   写了两处,两处都错。
3. **两套批量循环 = 两份预检 = 必然漂移。** 修法不是"记得两边同改",是把预检
   并进唯一的 reserve 入口,让漂移在结构上不可能。
4. **`sizeof(Bag)` 变了,scene 工程必须重编**(split 文档 §9.1 踩过同一个坑):
   `cross_zone_test` 链接 `modules.lib` + `scene.lib`,`bag_marshal.obj` 里
   `entt::basic_storage<PlayerBagsComp>` 的实例化步长是旧的。§8.2 已改。

### 6.6 临时格改为满即拒,新增取回协议(2026-11-05,审计 cpp-economy#2;未编译,待 Gemini 验证)

#### (1) 问题(复核成立)

- 临时格只有一个入账来源:v1 战斗结算(`BagService::ConsumeInventoryAndGrant`)在人物背包放不下整批掉落时整批转投临时格。
- 临时格配的是 `EvictOldestFirst`:满 200 件后新掉落会销毁最早进包的实例。销毁落了 `LogItemDestroy`,但东西本身没有任何去处,对玩家就是真丢。
- 协议里没有「临时格 → 人物背包」的入口(`player_bag.proto` 的 `SceneBagClientPlayer` 只有读、整理、穿脱、强化镶嵌):进了临时格的东西玩家拿不出来,只能等它被挤掉。

#### (2) 决定

- **临时格满即拒**:`PlayerBagsComp` 给临时格装 `BagProfile::Flat(kTempBagMaxCapacity)`(与人物背包 / 仓库同一个工厂,只差容量);
  删除 `BagProfile::Temporary`。四个固定包从此全部满即拒(当时由 `BagProfileTest.NoFixedBagEvicts` 核对四个包都配
  `RejectWhenFull`;2026-11-12 这条随淘汰轴删掉,行为回归由 `BagProfileTest.FullTemporaryBagRefusesNewItemsAndKeepsTheOldest` 守着)。
- ~~`EvictOldestFirst` 与 `Bag::PlanEviction` 的淘汰分支留在淘汰轴上,没有生产使用者;机制用例改用测试专用的
  `cpp/tests/bag_test/fifo_eviction_profile_for_test.h`。~~ **2026-11-12 起**:`EvictOldestFirst`(`eviction_policy.cpp` 整个删掉)
  与测试专用的 `fifo_eviction_profile_for_test.h` 一起删除。
- **2026-11-12(补):淘汰轴整条删除。** 删掉的是 `eviction_policy.h`(`IEvictionPolicy` + `RejectWhenFull`)、`BagProfile::eviction`、
  `Bag::SetEviction` / `Eviction()` / `PlanEviction`(不动点规划)、`AddItem` / `AddItems` 的 `evictedOut` 回执参数、
  `BagService::LogEvictedInstances` 与同步整笔候选里借用淘汰策略的 `BorrowedEviction`、`ItemStore::MeasureFreeRoomPerConfig` /
  `PlanStackIntoExistingStacks` 只为淘汰存在的 `exclude` 参数。`Bag::AddItems` 现在是 `PlanInstances` + 独立实例 + `CanReserve`,
  与 `CheckSpaceFor` 同一套规划,放不下就静默回 `kBagInsufficientBagSpace`;顺带去掉了一条假 ERROR(直接调容器、包满又没传回执时,
  旧代码会打「eviction would be needed but no receipt sink」)。
  删之前全仓核对过:调用方只在背包模块和它的用例里;配置表 schema(`data/schema`)与 proto 没有淘汰相关的字段,
  不用导表。`acquire_seq` 仍在用(包内实例序),两个源 proto 里它的注释从「淘汰策略按它排序」改成今天的用途;
  只改注释、线上格式不变,proto-gen 刷新一下生成代码里的注释即可。
  要给哪个包重新做淘汰,按 §3.2 的顺序来;实现与下面这组用例都在提交 4edb25640。
  - 删掉的(全靠会淘汰的包才有意义):`bag_test.cpp` 的 `EvictionPolicyTest.FifoBagEvictsOldestAndReportsIt`、
    `EvictsNothingWhenItCannotFreeEnough`、`NamedSlotsNeverEvictEvenWithAnEvictingPolicy`、`CheckSpaceForStaysPureAndNeverEvicts`、
    `BatchAddEvictsOldestThroughPublicEntry`、`BatchAddPreservesExistingInstancesWhenItAlreadyFits`、`EvictingTheMergeTargetStillLandsEverything`、
    `EvictingTheMergeTargetInABatchStillLandsEverything`、`MergeTargetThatIsNotOldestSurvivesAndAbsorbs`、`NoReceiptSinkMeansNoEviction`、
    `ServiceLevelAddEvictsThroughTheReservePath`,`AcquireSeqTest.FifoFollowsSequenceNotGuid`,
    `BagServiceEvictionTest.ServiceLevelAddEvictsOnAFullFifoBag`,`BagSegmentNotReadyTest.EvictionNeverHappensBeforeAPureCheckCanRefuse`、
    `StackableSpillNeverEvictsWhenSegmentIsUnavailable`;`bag_java_parity_test.cpp` 的 `BagJavaParityTest.PostEvictionMintFailurePreservesOldItemsLayoutAndReceipts`;
    `bag_selection_order_test.cpp` 的 `BagSelectionOrderTest.EvictionTieOnEqualSeqEvictsSmallerGuidFirst`。
  - 改写的(钉的是别的性质,淘汰包只是载体,换成满了或放得下的自由格包):`EvictionPolicyTest.PreassignedGuidCollisionRefusesBeforeEvicting`
    → `BagTest.PreassignedGuidCollisionIsRefusedBeforeSpacePlanning`;`BagProfileTest.SetProfileOnANonEmptyBagChangesNothing`(改换节日包、核对准入轴);
    `BagSegmentNotReadyTest.VectorBatchMintsOnlyWhatTheFinalPlanNeedsWhenSegmentIsUnavailable`(去掉「按 FIFO 淘汰」一形);
    `BagJavaParityTest.ServiceMintFailureReportsUnmutatedAndKeepsBothOldInstances`(改成放得下、只缺号);
    `BagInstanceDataTest.PutInstanceNeverEvictsEvenOnAnEvictingBag` → `PutInstanceRefusesAFullFlatBagAndChangesNothing`。
  - (补)整轴删除时再删的:`BagProfileTest.NoFixedBagEvicts`、`EvictionPolicyTest.RejectWhenFullNeverSelectsAnyone`(都在核对淘汰策略对象本身)、
    `EvictionPolicyTest.DefaultBagRefusesInsteadOfEvicting`(与 `BagTest.AddNewGridItemFull` 重复)、
    `BagServiceEvictionTest.ServiceLevelAddNeverEvictsOnNonEvictingBags`(与 `BagProfileTest.FullTemporaryBagRefusesNewItemsAndKeepsTheOldest` 重复)。
  - (补)整轴删除时改的:去掉回执实参与「回执为空」断言 —— `BagProfileTest.FullTemporaryBagRefusesNewItemsAndKeepsTheOldest`、
    `BagTest.PreassignedGuidCollisionIsRefusedBeforeSpacePlanning`、`BagSegmentNotReadyTest.VectorBatchMintsOnlyWhatTheFinalPlanNeedsWhenSegmentIsUnavailable`;
    `FestivalBagTest.FullFestivalBagRefusesInsteadOfEvicting` → `FullFestivalBagRefusesAndKeepsWhatItHolds`;
    `EvictionPolicyTest.ZeroCountEntryRefusesWholeBatchBeforeAnyWrite` 改挂 `BagTest`(钉的性质与淘汰无关);
    `bag_instance_data_test.cpp` 四处、`bag_java_parity_test.cpp` 三处调用改成新签名(`AddItem(param, written, initializer)` /
    `AddItems(items, writtenByEntry, initializer)`)。
- **新增取回**:`SceneBagClientPlayer.RetrieveTemporaryItems`(method index 8,只追加在末尾),临时格 → 人物背包。
- **临时格里已有的东西不改发邮件**:它们已经是玩家名下的实例,取回是同节点、同步、两包候选的一次搬运;改发邮件要为同一件实例
  再造一次跨服务的托管与重投,链路与故障面都大得多。
- **新到的掉落两个包都放不下时改投邮件**(2026-11-12,负责人 2026-11-11 定「背包满是放到邮件里面的」,
  [battle-overflow-mail.md](battle-overflow-mail.md))。2026-11-05 的初稿是「满了就让来源保留」,即整笔结算延后。它不丢数据,
  但有一个腾不出位置的局面:人物背包里全是被战斗道具预留押着的满堆、临时格也满,玩家没有丢弃、出售、存仓入口,这一局一直结不了。
  改投的是还没铸成实例的掉落(配置号与数量),不涉及已有实例的托管:掉落记进玩家存档里的待寄队列,与扣消耗、入账同一次存档提交,
  落盘之后才寄,邮件按请求号判重。先人物背包、再临时格、都放不下才改投,临时格与取回协议不变。

#### (3) 入账来源逐个核对:都是任何副作用之前的干净拒绝

| 来源 | 落哪个包 | 放不下时 | 来源怎么保留 |
|---|---|---|---|
| v1 战斗结算(收件箱 `ApplyInboxSettlement` → `ApplySettlementToEntity` → `ConsumeInventoryAndGrant`) | 人物背包;放不下整批转临时格;两包都放不下整批改投邮件(2026-11-12) | 两包都放不下:问 `GrantOverflowRoute` 接不接。接得住:掉落一件不进包,记进玩家存档的待寄队列,消耗、货币等其余效果照常提交。接不住(没配发件密钥、待寄队列满、请求号暂缺):整笔拒绝(回待寄一侧给的原因码;收件箱记的延后原因仍是放不下,取回临时格照样唤醒),两包候选丢弃,消耗与 `beforeCommit`(货币、身份复核)都没跑;打 `metric=bag_grant_overflow_rejected` WARN(按玩家限频,见下「日志节拍」) | 接得住:待寄条目随结算那一次存档提交,落盘后寄出,邮件回了 `mail_id` 才删。接不住:`ApplySettlementToEntity` 返回 false → 收件箱整笔 DEFER,玩家在线时本地退避重试 |
| 任务领奖 `PlayerMissionSystem::ClaimReward` | 只人物背包 | `BagService::AddItems` 候选提交被拒,一件不发 | 领取位在发奖成功之后才清,失败不消耗领取权 |
| 活跃度领奖 `PlayerActivitySystem`(领奖入口) | 只人物背包 | 同上 | 领取记录在发奖成功之后才写 |
| 资产通道(邮件附件、交易、聚宝斋过户;`ApplyCredit`) | 只人物背包 | `CheckSpaceFor`(含转入的完整实例)预检不过 → `RETRY + kAssetBagFull`,一件不动 | 来源按 RETRY 重投;邮件附件停在「正在到账」 |
| 神秘商人购买 | 只人物背包 | `CheckSpaceFor` 预检 → `kMysteryMerchantBagFull`;发物排在扣钱之前,发物失败钱没动 | 玩家重新购买 |
| 取下宝石 / GM 发物 | 只人物背包 | `kEquipGemBagFull` / 原样透传;取下是「先发物后抹宝石」 | 宝石留在装备上 |

生产代码里写临时格的只有 `ConsumeInventoryAndGrant`(`kTemporary` 其余命中是存档往返与资产通道的扣除顺序)。
带 `GrantOverflowRoute` 的调用方也只有战斗结算一处;其余来源放不下时仍是上表的干净拒绝,不改投邮件。

#### (4) 取回协议

```proto
message RetrieveTemporaryItemsRequest { uint64 item_id = 1; bool take_all = 2; }  // 二选一
message RetrieveTemporaryItemsResponse { TipInfoMessage error_message = 1; BagInfo bag = 2; BagInfo temporary = 3; }
rpc RetrieveTemporaryItems (RetrieveTemporaryItemsRequest) returns (RetrieveTemporaryItemsResponse);
```

| 码(表里不带 `k`) | 文案 | 何时 |
|---|---|---|
| `InvalidParameter`(既有) | — | `item_id` 与 `take_all` 都给或都不给 |
| `ServiceUnavailable` / `InvalidTableData`(既有) | — | 没有背包组件 / 两层不一致 |
| `BagTemporaryRetrieveBusy`(新,bag_error) | 交接或传送途中,暂时不能从临时格取回(评审后战斗中放行,文案随之去掉「战斗中」) | 跨节点交接冻结(`PlayerFrozenComp`);战斗中**不**回这个码,见下「闸」 |
| `BagTemporaryItemNotFound`(新) | 临时格里没有这件物品,请刷新后再试 | `item_id` 不在临时格(含「上次其实已取回」的重发) |
| `BagTemporaryRetrieveBagFull`(新) | 背包空间不足,无法从临时格取回 | 人物背包放不下这一批 |

四个新码都不是故障(`fault` 列留空);号由导表器在 `bag_error` 段发,任何手写文件里不出现数字。

- **全或无,两包候选**(`Bag::MoveInstancesTo`):源包摘除、目标包并堆与落位全在两份候选上做完才同时发布;放不下两包都不动。
  `take_all` 按入包先后处理。
- **搬实例,不搬数量**:装备整份带走(guid、随机属性、强化等级、宝石原样,不掷属性);可叠加的先灌进人物背包同种的未满堆,
  灌不完的余量仍用原来的 guid;带实例数据或更新版本字段的堆不并(`ItemStore::CanStack` 同一判据)。入包序号由人物背包重新盖章。
- **不铸号、不过获得封禁闸、不计异常获得**:东西本来就是这名玩家的,进临时格那一次已经过闸、记过流水。
- **流水**:只有整堆并入别的堆的原 guid 退役,落一条数量 0 的 `LogItemDestroy`(extra `{"source":"temporary-retrieve"}`),与整理同口径;
  其余实例身份没变,流水本来就不记包位置,不写伪造的「销毁 + 获得」。
- **幂等**:按 guid 取回的重发 → `kBagTemporaryItemNotFound`、两包不动;整格取回的重发 → 临时格已空,成功、什么都不动。
- **闸**:交接冻结中拒绝,判在玩法入口(`PlayerBagSystem::RetrieveTemporary`);`BagService::RetrieveFromTemporary` 另判冻结兜底。
  不改装备栏、不重算属性。
- **战斗中放行**(2026-11-06 评审修正,初稿是战斗中也拒):两包都放不下而整笔延后的那一局,它的 `InBattleComp` 要等结算应用、
  存档确认提交之后才由 `CompleteInboxSettlement` 摘掉,否则只有 reaper 在冻结到期(deadline + 2 分钟,续冻最多再 15 分钟)时摘。
  战斗中也拒的话,玩家在这段时间里取不回、腾不出位置(整理、穿脱、资产通道在局中同样被拒),「取回腾位后补发」对正在等的
  那一局恰恰不成立;熬到冻结被强制解开,还会打一条 `battle_freeze_hold_cap_reached`。放行是安全的:人物背包只进不出
  (冻结清单「只增不减,方向安全」),战斗快照与结算扣消耗都只看人物背包,按持有夹紧时持有只会更多、不会少扣;临时格不参战;
  人物背包里已有的实例一个都不退役(整理在局中拒,正是因为它会)。回归用例 `TemporaryRetrieveTest.RefusedWhileFrozenButAllowedInBattle`、
  `PlayerBattleSettlementItemTest.InboxDeferredForFullBagsAppliesAfterARetrieveDuringTheBattle`。
- **日志节拍**(2026-11-06):两包都满是玩家能造出来、能维持很久的状态,结算每次重试(封顶约 60 秒一次)都在走同一条拒绝。
  - `Bag::AddItems` 放不下改为静默回 `kBagInsufficientBagSpace`(以前是 ERROR + 调用栈,一次重试两条);故障分支照打 ERROR。
    这是容器层的改动,其它入包入口(任务 / 活跃度领奖、GM 发物、取下宝石、资产通道)背包满时也不再有调用栈,
    仍经 `BagService` 入口的 `RETURN_ON_ERROR` 打一条带错误码的 WARN。`CheckSpaceFor` 预检放不下仍是 ERROR + 调用栈,本批没动。
  - `metric=bag_grant_overflow_rejected` 改由 `BagService` 按玩家限频:首次一条,之后每连续 `kGrantOverflowWarnEveryRejections`(8)次一条,
    其余 DEBUG,都不带调用栈。连续次数是挂在玩家实体上的按需状态,整批发放成功即摘、实体重建从 0 数起;它只用于日志限频
    和给收件箱的 DEFER 原因分类(见下「取回后唤醒」),不改变任何发放 / 结算结果。
  - 收件箱 `Executor deferred` 的 WARN 同一节拍(首次、换了一条、每连续 8 次),限频只读本域已有的 `failStreak` / `deferReason`。
  - 取 8 的理由同 `player_inbox_rules::kStuckWarnEveryFailures`:封顶后两条最多相隔约 8 分钟,落在 [10m] 日志窗口之内,每个卡住的
    在线玩家每小时 7~9 行。按次数不按时间,确定、可测。用例 `GrantOverflowLogCadenceTest.*`,连续次数的增减由
    `InboxDeferredForFullBagsAppliesAfterARetrieveDuringTheBattle` 钉住。
- **腾位唤醒**(2026-11-06 起只有取回会唤醒,2026-11-12 起凡是腾出位置的成功操作都唤醒):人物背包或临时格移走了东西之后,
  `BagService` 发一次「腾位通知」(`bag_service.h`),订阅方 `PlayerInboxSystem::OnBagSpaceFreed` 由 scene main 在
  `PlayerInboxSystem::Initialize` 之后经 `BagService::SetSpaceFreedListener` 装上(依赖倒置:背包层不认识收件箱)。
  - 出口只有一个、收在背包层:`BagService` 的出包入口在成功之后各调一次 `NotifySpaceFreed` —— `RemoveItem`、`RemoveItemsExact`、
    `RemoveItemsByGuid`(整批成功)、`RemoveItemsClamped`、`ConsumeInventoryAndGrant` 与 `ExchangeInventoryExact`(真扣到了东西)、
    `MergeAndCompact` / `SortByPlayerRequest`(合堆退役了实例)、`RetrieveFromTemporary`(临时格搬走了实例)。以后加扩容 / 解锁格子的
    入口同样要在成功之后调。玩法入口一个都不自己调收件箱:
    强化扣材料、镶嵌扣宝石、资产通道寄出 / 上架托管 / 帮会捐献、GM 回收、战斗结算扣消耗、整理、临时格取回都经过上面这些入口;
    以后的使用、出售、丢弃、存仓库也一样。`BagService` 之外移出人物背包的入口只有穿戴(`PlayerEquipSystem::Equip` 经
    `Bag::TakeInstance`):装到空槽时自己调一次 `NotifySpaceFreed`,替换时格数不变、不调 —— 与它在纯校验段问
    `CheckRemovableInstances` 是同一条规矩(battle-item-reservation.md §4)。
  - 判据:只看人物背包与临时格(入账只落这两个包;按地址比,仓库、装备栏、动态包、候选副本都不算);失败、一件没动的调用不通知;
    不算净值(兑换里的获得、取回进人物背包占了多少位不管),订阅方只是把下一次尝试提前,放不下就照常退避。
  - 订阅方可能就在收件箱执行器的调用栈里被调(战斗结算经 `ConsumeInventoryAndGrant` 扣消耗):它只改调度字段,那一域随后由执行器的
    结局照常改写下一次检查时刻,重入安全。
  - 它与 `OnBattleFreezeCleared` 同形,只处理「执行器因背包放不下而 DEFER」的域:`deferReason == kExecutorDefer`,
    且执行器带回的原因是 `kBagInsufficientBagSpace`。处在 `kIdle` / `kApplying` 的域,把 `nextCheckMs` 提到现在,下一个 Tick 按原有规则续做。
  - 原因怎么带回:`ApplyInboxSettlement` 看这一次调用里「连续放不下」的计数涨没涨,涨了就在 DEFER 的 `reason` 里带
    `kBagInsufficientBagSpace`。收件箱把它记在本域的 `executorDeferReason` 上,只给定向唤醒用。
  - 不改任何判定:不清 `failStreak`(腾出的位置可能还不够,重试仍放不下时照常退避、日志节拍照常),不动 `recheckRequested`,
    不在调用栈里同步续做,在途的那一轮不打断。别的域(前置闸、传输、执行器别的原因造成的延后)一律不碰。
  - 用例:`PlayerBattleSettlementItemTest.InboxRetriesABagFullDeferOnTheNextTickAfterARetrieve`(时钟不动,下一拍就整笔应用,
    GM 域的调度状态一点不动);`InboxRetriesABagFullDeferOnTheNextTickAfterAnItemLeavesTheInventory`(2026-11-12,不是取回、
    而是上架托管 / 寄出那个出包入口腾的位,同样下一拍应用);`InboxBagSpaceFreedLeavesOtherExecutorDefersOnTheirBackoff`(执行器别的原因造成的延后,
    取回之后仍等退避)。出口本身:`BagSpaceFreedTest.*`(新文件 `cpp/tests/bag_test/bag_space_freed_test.cpp`,逐个入口核对通知次数、
    只认人物背包与临时格、失败与冻结不通知、没装订阅方时无事);穿戴:`PlayerEquipTest.EquipIntoAnEmptySlotSendsTheSpaceFreedNoticeAndAReplacementDoesNot`。
- **全部取回是全或无(已定口径,2026-11-12)**:人物背包放不下这一整批就整批拒(`kBagTemporaryRetrieveBagFull`),两包都不动,
  不做「能放多少放多少」。理由:一次操作要么全做要么不做,回执只有成功 / 失败两种,重发天然幂等(整格取回的重发见临时格已空即成功);
  部分成功要再设计「哪几件进了、哪几件没进」的回执与客户端对账,换来的只是少点几次。玩家人物背包差格子时改成一件一件取
  (每件一个 `item_id` 请求),客户端在 `BagTemporaryRetrieveBagFull` 时提示即可。两版同此口径。
- **限流**:吃 MessageLimiter 默认档 3(约 1.5 次 / 秒),不另加行。

#### (5) 客户端要做的(独立客户端仓,本批不改)

- 背包界面加「临时格」页签(`GetBag(bag_type = 3)`,`can_sort = false`);每件物品一个「取回」(`item_id`),页签上一个「全部取回」(`take_all`)。
- 成功:用响应里的 `bag`、`temporary` 两份全量整体覆盖人物背包与临时格的缓存。失败按码提示:
  `BagTemporaryItemNotFound` → 重拉两个包;`BagTemporaryRetrieveBagFull` → 提示整理背包或改成一件一件取;`BagTemporaryRetrieveBusy` → 稍后再试。
- 临时格占用 = `layout.slots` 条数 / `layout.capacity`。满了(建议 ≥ 90% 就提示)在背包界面显著提示。
  2026-11-12 起两个包都放不下的战斗掉落改由邮件发放:`BattleEndS2C.items_mailed` 为真时,结算界面在道具行之后提示
  「背包已满,以上道具改由邮件发放,请留意邮箱」(客户端已做,`BattleResultPanel`)。
- 传输失败(1003)不自动重发,只重拉两个包。新消息号由 proto-gen 发,客户端只引用生成常量;文案以导表产物为准。
- 2026-11-12 客户端已按本节落码(客户端仓 main,未生成、未编译、未运行):入口在背包页「工具 → 临时格」,另有一个面板,
  不是背包页里的页签;取回单飞、两次发包至少隔 700 毫秒;进游戏、从战斗界面回到大世界、打开背包页时各拉一次临时格。
  细节与 Gemini 命令见 `docs/PROGRESS.md` 同日「客户端·强化期望等级与幂等键、临时格取回、进场失败后换角」条。
- 2026-11-26 补两处面板行为(客户端仓 `TemporaryBagDialog.cs`、`PlayerFeaturesClient.cs`):
  - 还没进游戏(连接没就绪)时点「取回」,状态行显示「尚未进入游戏，请进入角色后再试」。原来只写了背包与装备的错误,临时格的状态行是空的,
    看着像没点上;
  - 面板每次随数据变化整份重画,重画前记下焦点停在哪个控件上(控件名固定),重画后选回同名控件,那一行取走了就落到同一位置的控件。
    原来每次 OnChanged 焦点都跳回第一个,用手柄或键盘一件件取回时每取一件都要重新找位置。
    不改成只更新变化的行:面板只有四行一页,整份重画最简单也最不容易画错,保住焦点就够了。

#### (6) 用例与验证

- 容器 `BagMoveInstancesTest.*`、玩法入口与 handler `TemporaryRetrieveTest.*`(新文件 `cpp/tests/bag_test/bag_temporary_retrieve_test.cpp`,已登记 `bag_test.vcxproj` 与 `.filters`)。
- 满即拒:`BagProfileTest.FullTemporaryBagRefusesNewItemsAndKeepsTheOldest`(`NoFixedBagEvicts` 由 `OnlyTheTemporaryBagEvicts` 反转而来,
  2026-11-12 随淘汰轴删掉,见 (2))。
- 结算回归:`PlayerBattleSettlementItemTest.InboxFullTemporaryBagIsNeverEvictedAndTheWholeSettlementDefers`、
  `PreparedExchangeFullTemporaryBagRefusesTheWholeGrantWithoutEvicting`(改动前分别是 kApplied 与 kSuccess:最早那件被挤掉);
  `InboxDeferredForFullBagsAppliesAfterARetrieveDuringTheBattle`(冻结还挂着时取回、重试即整笔应用;初稿下取回回 Busy;
  同时钉住「连续放不下」计数:每次延后加一、整批发放成功归 0)。
- 日志节拍:`GrantOverflowLogCadenceTest.WarnsOnTheFirstRejectionAndThenEveryEighth`(纯函数;日志本身单测读不到)。
- 腾位唤醒:`InboxRetriesABagFullDeferOnTheNextTickAfterARetrieve`、`InboxRetriesABagFullDeferOnTheNextTickAfterAnItemLeavesTheInventory`(2026-11-12)、
  `InboxBagSpaceFreedLeavesOtherExecutorDefersOnTheirBackoff`(都在 `PlayerBattleSettlementItemTest`,走正式的收件箱状态机与执行器);
  出口逐入口 `BagSpaceFreedTest.*`(`bag_space_freed_test.cpp`,2026-11-12);穿戴 `PlayerEquipTest.EquipIntoAnEmptySlotSendsTheSpaceFreedNoticeAndAReplacementDoesNot`。
- 命令与通过标准见本批交付说明与 PROGRESS 当日条目(导表 → proto-gen-run(no-unity)→ MSBuild 串行 → bag_test / currency_test)。

#### (7) 残余

- 两个包都放不下时,2026-11-12 起掉落改投邮件,这一局的金币、任务进度、HP 照常到账,收件箱后面的局不再停在这里
  ([battle-overflow-mail.md](battle-overflow-mail.md))。整笔结算仍是原子的:掉落的去处换成了同一份存档里的待寄队列,没有拆开。
  只有邮件接不住时(没配发件密钥的环境、待寄队列满、请求号暂缺)才回到以前的整笔延后,那时要等玩家取回腾位。
- ~~整格取回是全或无:人物背包差一格就整批拒,玩家要改成一件一件取。若要「能放多少放多少」,协议与回执要另设计。~~
  2026-11-12 起不再是残余,定为口径,见上 (4)「全部取回是全或无」。
- 「两包都满就整笔延后」是**玩家可控**的延后。2026-11-10 起由战斗道具预留堵上
  ([battle-item-reservation.md](battle-item-reservation.md),负责人选的是上面列过的第二种做法「对尚未结算那一局的战斗道具拒扣」):
  备战时把快照里的道具押住,冻结按期限(含续冻上限)解开之后,这些道具仍转不走、用不掉,结算晚到时照样从预留里扣,
  不再按持有夹紧。冻结解开之后玩家能整理、穿脱、转走别的东西来腾位,取回临时格后结算即应用。
  当时还剩一种极端情形:人物背包里全是被押着的满堆、临时格也满,玩家腾不出任何位置,那一局结算一直延后、预留一直在。
  2026-11-12 由改投邮件解掉:两包都放不下时掉落进邮件,结算照常应用、预留随之释放,不需要新开丢弃或存仓入口。
  2026-11-12 按源码复核「不取回、熬过续冻上限、解冻后转走本局用掉的消耗品,晚到的结算按持有量夹紧」这个窗口,已封住:
  续冻到上限只解冻、不放预留(`ResolveExpiredFightingFreeze` / `OnExpiredFightingTerminalAnswer` 越过上限的两支);人物背包里减少数量的
  入口只有 `BagService` 的出包入口与穿戴,全都不拿被预留占住的数量(资产通道寄出 / 托管、GM 回收回 RETRY + `kAssetInBattle`,
  强化、镶嵌、穿戴回 `kFeatureUnavailable`);下一局的快照与结算也只动自己那份;晚到的结算 `ConsumeInventoryAndGrant(consumeFromHoldId = battle_id)`
  从本局预留里扣,扣完同帧释放。预留只在结算应用、或 SQL 终局是 ABORT / 没有可裁决原件、或备战取消时释放(battle-item-reservation.md §2、§4)。
  守着它的用例:`BattleItemHoldTest.*`(含到上限只解冻、交易扣款回 RETRY)、`PlayerBattleSettlementItemTest.InboxConsumesFromItsOwnHoldAndReleasesIt`、
  `InboxCannotConsumeAnotherBattlesHold`、`PlayerEquipTest.EquipRefusesToTakeTheLastHeldUnitOutOfTheInventory`。
- ~~只有临时格取回会唤醒收件箱。~~ 2026-11-12 已改:凡是让人物背包或临时格腾出位置的成功操作都经 `BagService` 的「腾位通知」唤醒(见上 (4)「腾位唤醒」)。
- ~~`EvictOldestFirst` 与 `PlanEviction` 的淘汰分支无生产使用者,是否删除另议。~~ 2026-11-12 `EvictOldestFirst` 连同用例删除(见 (2))。
  ~~剩下的是 `Bag::PlanEviction` 的淘汰分支、`AddItem` / `AddItems` 的淘汰回执与 `BagService` 的 `LogEvictedInstances`,另开一批。~~
  同日(补)整条淘汰轴删除,不再是残余(见 (2))。实际要改的调用只有背包模块与它的用例里的二十来处,不是早先估的上百处:
  绝大多数用例只传物品、不传回执,签名换了也不用动。
- ~~`player_battle.cpp` 战斗快照取道具那段注释仍说临时格「会 FIFO」。~~ 2026-11-12 已改正。

## 7. 红线(别把已经挖开的缝焊回去)

1. **布局层永远不许认识 `config_id`。** split 文档 §2.2 的唯一判据。准入规则要查表
   → 它属于桥层。
2. **准入 / 流出必须零副作用**,才能放进 `reserve` 之前保住三段纪律。
3. **销毁实例必须回执**,由 `BagService` 落流水。纯容器不写流水,这条已经定了。原文是「淘汰必须回执」;
   淘汰轴 2026-11-12 删除后,走这条的是整理(`MergeAndCompact` 的 `destroyedOut`)与按 guid 扣出(`removableOut`),
   以后重新引入淘汰同样适用。
4. **不要一个大 `IBagRule`。** 一根轴一个小接口,各自可单测、可组合。
5. **不要把策略对象序列化进快照。** 快照存 `profile_id`,还原时**重新装配**。
   策略是代码 + 配置,不是玩家数据。
6. **`BagType` 枚举不为活动增殖**,动态包走 `dynamicBags_`。
7. **所有零副作用的预检,必须排在唯一那步会改状态的操作之前。**
   淘汰进来之后,reserve 段不再是纯的了(`ReserveOrEvict` 会真销毁实例)。于是
   "判断的先后顺序"从风格问题变成了正确性问题:任何一个会失败的纯预检站在
   `ReserveOrEvict` 后面,都会造成**已经挤掉了玩家的东西、然后整批拒绝**。
   落码时在四处都踩了这一脚(见 §6.3),已全部修正并由用例
   `BagFencedGeneratorTest.EvictionNeverHappensBeforeAPureCheckCanRefuse` 钉住。
   (2026-11-12:那条用例随先进先出删掉,随后淘汰轴整条删除,入包的 reserve 段重新是纯的。这条红线留给以后任何会改状态的规则。)
8. **入包严格、还原宽容。** split 文档 §11.2(d) 那条区别对准入规则同样适用:
   往节日包里塞非节日道具要拒;**但快照还原时不许因为规则不匹配就丢玩家东西**
   (表被裁过 / 活动已下线 / 脏数据都可能触发)。*位置可以变,物品不能丢。*

---

## 8. 执行清单(建议顺序)

| 步 | 做什么 | 状态 | 涉及 |
|---|---|---|---|
| 1 | 为 §6.1 的 `CanFit` 洞写回归用例 | ✅ 已落码,未编译 | `bag_test.cpp` 新增 `EquipmentReserveTest`(8 例)+ `BagProfileTest`(3 例) |
| 2 | 修 §6.1:把具名槽的批量 reserve 提到桥层 | ✅ 已落码,未编译 | `Bag::CanReserve` / `CountFreeSlotsForKind` / `IsFreeSlotForEquipKind` |
| 3 | 抽 `IAdmissionPolicy` + `BagProfile` 装配器 | ✅ 已落码,未编译 | 新增 `admission_policy.h`(仅头文件);`bag_system.{h,cpp}`、`player_bags_comp.h`、`modules.vcxproj` |
| 4 | ~~加 `CfgItem.tag` + `CfgBagProfile` 两张表~~ → **改用注册表 + 名单式准入** | ✅ 已落码(等价替代,§6.4);tag 列仍待日后 | 新增 `bag_profile_registry.{h,cpp}`、`AcceptByConfigSet` |
| 5 | 节日包:准入 + `DynamicBagData.profile_id` + 还原路径 | ✅ 已落码,未编译 | proto + `bag_marshal.cpp` + `BagProfile::Festival` |
| 6 | `IEvictionPolicy` + `EvictOldestFirst` + 流水回执 | 🗑 2026-09-01 落码;2026-11-12 整条删除(§3、§6.6 (2)) | 当年新增 `eviction_policy.{h,cpp}`,两个文件都已删除 |
| 6b | `ItemEntry`/`ItemComp` 加入包序号(**字段 13 / 4**),`AcquisitionOrderOf` 改读它 | ✅ 已落码,未编译 | 两个源 proto + `ItemStore::Insert` 盖章 + `bag_marshal` |
| 7 | `IWithdrawPolicy`(绑定 / 任务道具 / 活动结束) | ⬜ **等有真实使用者再做** | —— |

第 4~6 步都要改配置表或 proto,得跑导表工具 / `cd go && build.bat` 重生成,
所以它们不是"接着写代码"就能推进的,需要先安排那两条链路。

第 7 步的判据来自 `GridLayout` 自己的注释:

> 等真要做格子背包时再加,现在加就是没有使用者的臆测。

同样适用于规则轴 —— **没有使用者的策略接口不要提前造。**
(§5.1 里被推翻的 `AcceptsBatch` 就是这条判据的一次现场应用。)

### 8.1 第 1~3 步实际落码清单(2026-09-01)

| 文件 | 改动 |
|---|---|
| `cpp/libs/modules/bag/admission_policy.h` | **新增**(仅头文件,无 .cpp):`IAdmissionPolicy` + `AcceptAll` |
| `cpp/libs/modules/bag/bag_system.h` | `BagProfile` 结构 + `Flat()`/`Equipment()` 工厂;`SetAdmission`/`Admission()`/`SetProfile`;私有 `CountFreeSlotsForKind`/`CanReserve`;成员 `admission_`;顶部三层说明;更正 `EquipKindFor` 的陈旧注释(`equip_slot` -> `equip_kind`) |
| `cpp/libs/modules/bag/bag_system.cpp` | `SetAdmission`/`SetProfile` 实现;三处 reserve 改走 `CanReserve`;`AddItem`/`CheckSpaceFor` 加 `Accepts` 门;抽 `IsFreeSlotForEquipKind`;新增 `CountFreeSlotsForKind`/`CanReserve` |
| `cpp/libs/modules/bag/container_layout.h` | `CanFit` 与 `FixedSlotLayout` 各加一段"为什么这里答不完整、正确答案在桥层" |
| `cpp/libs/modules/bag/comp/player_bags_comp.h` | 四个包改走 `SetProfile`;更正"槽位口径还不在配置里"的陈旧注释 |
| `cpp/libs/modules/modules.vcxproj` | 注册 `bag\admission_policy.h`(`CMakeLists.txt` 只列 .cpp,无需改) |
| `cpp/tests/bag_test/bag_test.cpp` | 新增 `EquipmentReserveTest` × 8、`BagProfileTest` × 4 |

### 8.1b 第 6 步落码清单(2026-09-01,同日)

| 文件 | 改动 |
|---|---|
| `cpp/libs/modules/bag/eviction_policy.{h,cpp}` | **新增**:`IEvictionPolicy` + `RejectWhenFull`(inline)+ `EvictOldestFirst`;排序依据收在 `AcquisitionOrderOf()` |
| `cpp/libs/modules/bag/bag_system.h` | `BagProfile` 加 `eviction` 字段 + `Temporary()` 工厂;`SetEviction`/`Eviction()`;`ReserveForBatchAdd`(公开);私有 `PlanInstances`/`ReserveBatch`/`ReserveOrEvict`;`AddItem`/`AddItems` 加可选 `evictedOut` |
| `cpp/libs/modules/bag/bag_system.cpp` | `CheckSpaceFor` 拆成 `PlanInstances` + `CanReserve`(保持纯);三条入包路径改走 `ReserveOrEvict`/`ReserveBatch`;淘汰后重规划 |
| `cpp/libs/modules/bag/bag_service.{h,cpp}` | `LogEvictedInstances`;三处 `AddItem` 收回执并落流水;两处批量闸从 `CheckSpaceFor` 换成 `ReserveForBatchAdd` |
| `cpp/libs/modules/bag/comp/player_bags_comp.h` | `kTemporary` 改用 `BagProfile::Temporary` |
| `modules.vcxproj` / `CMakeLists.txt` | 注册 `eviction_policy.{h,cpp}`(这次有 .cpp,两个文件都要改) |
| `cpp/tests/bag_test/bag_test.cpp` | 新增 `EvictionPolicyTest` × 8 |

### 8.1c 行为变化(两条)

1. **具名槽布局下,放不下的批次现在在写入之前就被拒**(此前会写进去一部分再
   返回失败)。自由格布局逐字不变。
2. ~~**临时格(`kTemporary`)满了会挤掉最早进包的实例**,而不是拒绝入包。~~
   2026-09-01 ~ 2026-11-05 的行为。被挤掉的实例虽然逐条落了 `LogItemDestroy`,东西本身没有任何去处 ——
   对玩家就是真丢(审计 cpp-economy#2)。**2026-11-05 起临时格与另外三个包一样满了就拒**,
   新入账在任何副作用之前被拒、由来源保留,玩家用 `RetrieveTemporaryItems` 取回腾位(§6.6)。
   2026-11-12 起战斗掉落两个包都放不下时整批改投邮件,不再整笔延后(§6.6 (2))。

错误码不变,线上协议与持久化格式不变,公开 API **只增不改**
(新增的都是带默认值的可选参数与新方法)。

### 8.2 编译(交 Gemini)

按 `CLAUDE.md` §10.1:Claude 不执行编译。第 1~3 步已落码,**未编译**。

- **先重生成 proto**(本轮改了三个源 proto):按 `CLAUDE.md` §4,`cd go && build.bat`,
  再重编受影响的 C++ / Go / Java。新增字段:`ItemComp.acquire_seq=4`、
  `ItemEntry.acquire_seq=13`、`BagAllData.DynamicBagData.profile_id=4`。
  **都是新增、不复用任何已用字段号**,线上兼容(旧存档读到 0,行为与落地前一致)。
- **目标工程(顺序不能乱)**:`cpp/libs/modules`(modules)→
  **`cpp/libs/services/scene`(scene)** → `cpp/tests/bag_test` → `cpp/tests/cross_zone_test`。
  C++ MSBuild **必须串行** `/m:1`(并发会报假的 C1041/LNK1104)。
  **scene 不能漏**:`Bag` 新增了 `admission_` / `eviction_` 两个 `unique_ptr`,
  `sizeof(Bag)` 与 `PlayerBagsComp` 步长都变了;`cross_zone_test` 链接
  `modules.lib` + `scene.lib`,而 `bag_marshal.obj` 里 `entt::basic_storage<PlayerBagsComp>`
  的模板实例化带着旧步长 —— 只重编 modules 会复现 split 文档 §9.1 记录的
  `is_power_of_two` 断言 / `emplace` 读 `0xFFFF…` 访问违例。
  (2026-11-12 删掉 `eviction_` 时 `sizeof(Bag)` 又变了一次,同样要连 scene 与所有链接它的测试工程一起重编。)
- **新文件**:`cpp/libs/modules/bag/admission_policy.h` 已注册进 `modules.vcxproj`
  的 `ClInclude`。它是**纯头文件,没有 .cpp**,所以 `CMakeLists.txt` 的
  `SOURCE_FILES`(只列 .cpp)无需改动 —— 若 Linux 侧报"找不到符号",先确认这一点。
- **通过标准**:两个工程编译零错误;`bag_test` 全绿。新增用例
  `EquipmentReserveTest.*`(8 例)与 `BagProfileTest.*`(3 例)必须全过 ——
  其中 `ThreeOfOneKindLeaveNothingBehindWhenRefused` 是这次修复的核心判据
  (修复前它会红:返回失败但 `OccupiedGridCount()` 是 2 而不是 0)。
- **回归重点**:`FixedSlotLayoutTest.*`、`BagBatchAtomicityTest.*`、
  `PlayerBagsCompTest.*` 三套原有用例的行为**不应改变**。
  另外 `cpp/tests/cross_zone_test` 也要跑一遍:它往装备栏还原的是物品表里
  **不存在**的 config(3001/3002),走的是还原路径(不经 `CanReserve`),
  正好验证"入包严格、还原宽容"没有被这次改动破坏。
- **失败时保留**:完整编译错误输出;`bag_test` 失败用例的 gtest 输出全文。

---

## 关联

- [bag-instance-layout-split.md](bag-instance-layout-split.md) —— 上一刀(横切):
  `Bag` -> `ItemStore` + `IContainerLayout`。本文档是它 §11 遗留项的延续
- [bag-service-srp-refactor.md](bag-service-srp-refactor.md) —— 更早一刀(纵切):
  `Bag` -> `BagService`
- [cross-zone-readiness-audit.md](cross-zone-readiness-audit.md) §3.2 件 1 ——
  背包跨服迁移;§6.4 的 profile 持久化缺口挂在这里
- `proto/common/database/bag_quest_mail_data.proto` —— `ItemEntry` / `BagAllData` /
  `DynamicBagData` 线上格式
- `generated/code/proto/item_table.proto` / `equipslot_table.proto` —— 现有表列
