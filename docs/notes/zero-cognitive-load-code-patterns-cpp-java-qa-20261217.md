# 不给业务增加认知负担的代码实现全景与 C++ / Java 落地——完整问答记录

> 归档日期：2026-12-17
> 读者：关注业务代码可读性、低认知负担设计以及 Modern C++ / Java 工程落地的开发者。
> 性质：学习交流的完整问答归档与代码详解；讨论面向通用软件工程（不限定于本项目），不代表对本仓库代码完成了审查或验证，也不新增项目强制规范。
> 记录范围：第 1～2 节按真实对话顺序完整保留全部 2 轮提问与原始答复；附录 A～H 为归档整理时补充的 C++ / Java 反例 vs 正例代码对照、速查表与自检红线，便于日后检索复用。
> 关联阅读：同日姐妹篇 [config-switch-and-se-principles-complete-qa-20261217.md](../rules/config-switch-and-se-principles-complete-qa-20261217.md)（聚焦配置开关解耦与软件工程「道 · 法 · 术」体系，已升格迁入 `docs/rules/`）。

---

## 目录导航

- [第 1 轮：所有代码实现中「不给业务增加认知负担」的全景归类（通用工程）](#第-1-轮所有代码实现中不给业务增加认知负担的全景归类通用工程)
- [第 2 轮：面向 C++ 与 Java 工程体系的专项落地与避坑](#第-2-轮面向-c-与-java-工程体系的专项落地与避坑)
- [附录：C++ / Java 完整「反例 vs 正例」代码详解与工程速查手册（归档整理补充）](#附录c--java-完整反例-vs-正例代码详解与工程速查手册归档整理补充)
  - [附录 A：类型系统让非法状态不可表示](#附录-a类型系统让非法状态不可表示)
  - [附录 B：资源与配对操作自动托管](#附录-b资源与配对操作自动托管)
  - [附录 C：切面、上下文透传与事务后一致性](#附录-c切面上下文透传与事务后一致性)
  - [附录 D：边界防腐层（ACL）与“成功之坑”默认约定](#附录-d边界防腐层acl与成功之坑默认约定)
  - [附录 E：并发与异步模型降维](#附录-e并发与异步模型降维)
  - [附录 F：单点真相（SSOT）与自动化护栏](#附录-f单点真相ssot与自动化护栏)
  - [附录 G：全景速查对照表（业务痛点 → C++ / Java 落地手段）](#附录-g全景速查对照表业务痛点--c--java-落地手段)
  - [附录 H：区分“真正减负”与“过度魔法”的 4 条自检红线](#附录-h区分真正减负与过度魔法的-4-条自检红线)

---

## 第 1 轮：所有代码实现中「不给业务增加认知负担」的全景归类（通用工程）

### 用户提问

> 举例所有代码实现中的不给业务增加认知负担 (不是本项目)

### 助手答复

**核心本质**：把“需要人脑记住的规则、防御、配对动作和底层机制”转移给**编译器、运行期切面、封装边界或工具链**，让业务代码只表达 **What（业务意图）**，不操心 **How / Remember to（技术细节与隐性约定）**。

工程中所有这类实践，基本可以归为以下 **8 大类**：

#### 1. 类型系统：让非法状态不可表示

把“口头约定”和“防御性判断”交给编译器检查。

- **值对象 / Newtype（消灭裸类型）**：用 `Money(amount, currency)`、`UserId`、`Instant` 替代 `float`、`string`、`number`。业务不用猜“金额是元还是分”“时间戳是秒还是毫秒”，也防 `transfer(orderId, userId)` 传反参数。
- **判别联合（状态与字段绑定）**：
  ```ts
  // 业务不用到处写 if (order.status === 'PAID' && order.paidAt != null)
  type Order =
    | { status: 'DRAFT'; items: Item[] }
    | { status: 'PAID'; paidAt: Date; receiptId: string }
    | { status: 'CANCELLED'; reason: string };
  ```
- **Parse, don't validate（边界解析，内部信任）**：在入口把 `string` 解析成 `Email` / `NonEmptyList<T>` / 非空类型，内部所有业务函数直接用，不再层层重复判空和正则校验。
- **Typestate（用类型强制调用顺序）**：不靠文档写“必须先 `connect()` 再 `query()`”，而是 `connect()` 才返回带 `query()` 方法的对象；未登录上下文上压根没有受保护操作。

#### 2. 切面与上下文透传：剥离横切关注点

通过 Middleware / Interceptor / AOP / `AsyncLocalStorage` / `Context` 无感注入。

- **多租户与软删除自动过滤**：在 ORM 拦截器或数据库 RLS（Row-Level Security）自动追加 `WHERE tenant_id = ? AND deleted_at IS NULL`。业务写 `orderRepo.findById(id)`，不会因为忘写条件造成数据越权。
- **可观测性无侵入**：网关/拦截器/OpenTelemetry 自动生成并透传 `trace_id`、统计 QPS/耗时/错误率，业务代码里不混入计时器和打点模板。
- **全局异常映射与统一响应**：业务只管 `throw new InsufficientBalanceError()`，全局处理器自动转成对应 HTTP 状态码、错误码和前端响应结构，免去每个接口手写 `try/catch`。
- **声明式治理**：认证鉴权、限流、熔断、幂等（如基于请求头的 `@Idempotent`）全部前置在框架层。

#### 3. 资源与配对操作自动托管：消灭“记得关闭/释放/回滚”

任何成对出现的动作（打开/关闭、加锁/解锁、开启/提交事务）都不让业务手动收尾。

- **语言级自动释放（RAII / 作用域托管）**：Python `with`、Java `try-with-resources`、Go `defer`、Rust `Drop`、JS `using`。
- **Execute-Around 闭包托管**：
  ```ts
  // 自动 begin / commit / 异常 rollback，业务不可能忘写回滚
  await db.transaction(async (tx) => {
    await debit(tx, from, amount);
    await credit(tx, to, amount);
  });

  // 分布式锁同理：自动加锁、续期(Watchdog)、安全释放
  await withLock(`order:${id}`, () => processOrder(id));
  ```

#### 4. 深模块与“成功之坑”默认约定：隐藏复杂机制

接口极简，默认行为就是正确且安全的（Pit of Success）。

- **安全与健壮作为默认值**：ORM 默认参数化查询防 SQL 注入；React/Vue 默认转义防 XSS（不安全才要显式写 `dangerouslySetInnerHTML`）；内部 HTTP Client 默认配好连接池、超时、退避重试。
- **空对象与统一集合语义**：查不到列表一律返回 `[]` 而非 `null`；未配置日志/埋点时注入 `NoopLogger`，业务直接遍历和调用，不用满屏 `if (list != null)`。
- **分页/流式迭代透明化**：把游标翻页、批量拉取、限速藏在迭代器后面，业务只写：
  ```ts
  for await (const user of userClient.listAll()) { ... }
  ```
- **事务一致性封装**：用 `afterCommit(() => publish(event))` 或 Transactional Outbox 封装“写库 + 发消息”，业务不用操心“事务回滚但 MQ 发出去了”的双写问题。

#### 5. 边界隔离与防腐层（ACL）：屏蔽外部脏数据与存储细节

不让第三方协议的怪癖和底层存储架构泄漏到业务脑子里。

- **第三方防腐层（Adapter / ACL）**：外部支付/ERP 的 XML、`"0000"` 状态码、分单位字符串字段全部在 Gateway 层翻译成干净的领域枚举与模型，业务只看到 `PaymentStatus.Succeeded`。
- **入口声明式清洗**：用 Zod / Pydantic / `@Valid` 在入口统一完成裁剪空格、默认值补全、类型转换与校验。
- **Repository 隐藏存储细节**：缓存旁路（Cache-Aside）、防缓存穿透/击穿（Singleflight）、读写分离、分库分表路由、乐观锁版本号自增全部收口在仓储层，业务只调 `repo.get(id)` / `repo.save(entity)`。

#### 6. 声明式与数据驱动：只描述规则，不手写状态同步

- **衍生状态自动计算**：用 `computed` / `useMemo` / 数据库视图声明 `total = sum(items)`，而不是在 5 个修改 `items` 的地方手动更新 `total`，消灭状态不同步的心智负担。
- **配置/策略注册表替代散落分支**：状态机转移表、策略注册（如新增支付渠道只需注册一个 Handler，无需通读全局 `switch/if-else` 怕漏改某处）。
- **依赖注入（DI）**：业务只声明依赖 `Notifier` 接口，不关心对象如何构建、依赖哪些环境变量或生命周期管理。

#### 7. 并发与异步抽象：按同步/单线程直觉写逻辑

- **`async/await` 与协程（Goroutine / Virtual Thread）**：用顺序阅读的直觉写高并发 I/O，消除回调地狱。
- **结构化并发（`errgroup` / `TaskGroup`）**：父任务取消或任一子任务失败，自动取消所有同级子任务并回收资源，业务不用手动管理几十个取消信号和防泄漏。
- **串行化状态访问（Actor / 事件循环 / 队列）**：对同一份状态的并发写通过消息队列排队处理，业务方法按单线程思维编写，避免手动加多把锁引发死锁。

#### 8. 单点真相与自动化护栏：消灭“改 A 忘改 B”和口头规范

- **Schema 驱动代码生成（SSOT）**：Protobuf / OpenAPI / GraphQL / Prisma / tRPC。改一处字段定义，前后端类型、序列化、API Client 和文档自动同步，漏改处编译即报错。
- **静态检查与架构测试**：ESLint 自定义规则 / ArchUnit / `no-restricted-imports`，把“业务层不能直接查底表”“禁止直接 `new Date()` 而要注入 `Clock`”变成自动化红线，而非靠 Code Review 人肉记住。
- **测试构建器带合理默认值**：提供 `makeOrder({ status: 'PAID' })` 工厂函数，写业务单测时只填当前用例关心的 1~2 个字段，不用每次构造几十个无关字段。

#### 一个关键边界：何时“减负”会变成“增负”

减少认知负担的目标是**正常路径无感，出错路径透明**。如果引入过多隐式魔法（例如切面悄悄修改入参、层层黑盒注解、隐式全局状态、出错时堆栈指向框架深处），反而会把“写代码时的负担”转嫁为“排障和改需求时的成倍负担”。

> 原答复附注：本轮未展开各语言/框架的具体落地代码与项目定制方案；上述模式在选型时需警惕过度隐式魔法（尤其是 AOP 与自动代理）带来的调试和性能排查风险。

---

## 第 2 轮：面向 C++ 与 Java 工程体系的专项落地与避坑

### 用户提问

> 我是c++  java  的

### 助手答复

针对 **C++（Modern C++17/20/23）** 和 **Java（JDK 17/21 + Spring/MyBatis 生态）**，把上面的思路落到真正写代码时能用的具体手段，按维度对照整理如下：

#### 1. 类型系统：把“口头约定”转给编译器

**C++**

- **强类型单位 & 强类型 ID**：用 `std::chrono::milliseconds` 替代 `int timeout`，调用方写 `setTimeout(500ms)`，绝不会把秒当毫秒；用 `struct OrderId { int64_t v; };`（`explicit` 构造）防 `(userId, orderId)` 传反。
- **判别联合与显式缺失**：用 `std::variant<Draft, Paid, Cancelled>` + `std::visit` 绑定状态与字段；用 `std::optional<T>` 和 `std::expected<T, Err>`（C++23）消灭 `-1` / `""` / `nullptr` 魔数返回。
- **视图抽象与所有权直觉**：参数用 `std::span<const T>` / `std::string_view`，业务不用操心传 `vector` 还是 C 数组，也不会传错 `(ptr, len)`；用 `T&`（必非空）、`unique_ptr<T>`（独占）、`T*`（可选借用）直接表达所有权，不用猜谁来 `delete`。
- **`[[nodiscard]]`**：加在 `tryLock()` / 返回错误码的函数上，业务漏检查返回值直接编译告警/报错。

**Java**

- **Sealed Interface + Record + `switch` 穷举（JDK 17/21）**：
  ```java
  sealed interface OrderState permits Draft, Paid, Cancelled {}
  record Paid(Instant paidAt, String receiptId) implements OrderState {}
  // 新增一个状态子类时，所有没处理该状态的 switch 直接编译失败
  ```
- **值对象与“构造即合法”**：封装 `Money`（自带币种和统一 `RoundingMode`，消灭 `double` 算钱和到处 `setScale`）；用 `Instant` / `Duration` 替代 `long ts`；用 Record 紧凑构造器在边界校验：
  ```java
  record Email(String value) {
      Email { if (value == null || !value.contains("@")) throw new IllegalArgumentException(); }
  }
  ```

#### 2. 资源与配对操作托管：绝不靠人记“释放/回滚”

**C++（RAII 是最大杀器）**

- **锁与防死锁**：用 `std::scoped_lock lock(mu1, mu2);` 替代手动按顺序加两把锁，自动防死锁、异常安全自动解锁。
- **包装 C API 裸资源**：`unique_ptr<FILE, decltype(&fclose)>` 或自定义 Guard，把 `fclose` / `curl_easy_cleanup` / `SSL_free` 彻底从业务消失。
- **事务 Guard & ScopeExit**：析构时若未显式 `commit()` 则自动 `rollback()`，无论中间有多少个 `return` 或抛异常：
  ```cpp
  TxGuard tx(db); // 异常或提前 return 时自动 rollback
  debit(tx, from, amount);
  credit(tx, to, amount);
  tx.commit();
  ```

**Java**

- **`try-with-resources`**：不仅用于 IO/JDBC，自定义的锁句柄、MDC 上下文、Span 都可以实现 `AutoCloseable`，出作用域自动清理。
- **Execute-Around 模板**：用 `TransactionTemplate.execute(...)`、`JdbcTemplate`、`lockRunner.withLock(key, () -> ...)` 封装 begin/commit/rollback、连接归还、Redisson 锁自动续期与安全释放。

#### 3. 切面、上下文透传与事件一致性

**Java（框架生态最省心）**

- **多租户 & 软删除自动拦截**：MyBatis-Plus `TenantLineInnerInterceptor` + `@TableLogic` 或 Hibernate `@Filter`，自动给 SQL 拼 `tenant_id = ? AND deleted = 0`，业务手写查询不怕越权。
- **横切治理与统一异常**：`@RestControllerAdvice` 统一把 `BizException` 映射成 HTTP 状态与错误体；Resilience4j `@Retry` / `@CircuitBreaker`、自定义 `@Idempotent` 剥离重试与幂等样板。
- **日志与上下文透传**：Servlet Filter 自动写入 SLF4J `MDC`（或 JDK 21+ 预览的 `ScopedValue`），业务打日志自动带 `traceId` / `tenantId`，不用在所有 Service 方法上透传上下文参数。
- **事务提交后再发消息**：用 `@TransactionalEventListener(phase = AFTER_COMMIT)` 或 `TransactionSynchronizationManager.afterCommit`，业务只管 `publisher.publishEvent(evt)`，不会出现“DB 回滚了但 MQ 发出去了”。

**C++**

- **RPC Interceptor / Filter**：在 gRPC `ServerInterceptor` / brpc Filter 统一做鉴权、限流、指标打点与 OpenTelemetry Span，业务 Handler 只收纯请求对象。
- **Deadline 自动沿着调用链透传**：gRPC `ServerContext` 向下游传递剩余超时时间，下游自动感知取消，业务无需手动计算剩余毫秒数。
- **RAII 埋点与上下文**：`TraceScope span("create_order");` 进函数自动计时打点、绑定当前线程/协程 trace 上下文，出作用域自动上报。

#### 4. 边界防腐层（ACL）与“成功之坑”默认约定

**C++**

- **C 库 / 第三方 SDK 防腐封装**：把带 `errno`、出参指针、错误码宏的底层 SDK（OpenSSL / libcurl / POSIX）收口在薄封装层，对外只暴露 RAII 对象 + `std::expected`。
- **范围与算法库**：优先用 C++20 `std::ranges` / `<algorithm>`，替代手写易越界和 off-by-one 的下标循环。

**Java**

- **入口声明式校验**：Controller 上 `@Valid` + Bean Validation（`@NotBlank` / `@Positive`），进入 Service 的数据已经过校验，消灭满屏 `if (req == null || req.getX() == null)`。
- **空集合代替 `null`**：查询列表永远返回 `List.of()` 而非 `null`，业务直接 `.stream()` / 增强 `for`，无需判空。
- **Gateway 防腐 + MapStruct**：外部支付/ERP 的怪异字段和状态码（如 `"0000"`、分单位字符串）全部在 Gateway 翻译为干净领域模型；用 MapStruct 在编译期生成对象映射（漏字段编译期报警，且无反射损耗）。
- **缓存细节收口**：Spring `@Cacheable(sync = true)` 或 Caffeine `LoadingCache` 把防击穿、单飞（singleflight）藏在基础设施层。

#### 5. 并发与异步模型降维

**C++**

- **`std::jthread` + `std::stop_token`（C++20）**：析构自动发停止信号并 `join()`，消除裸 `std::thread` 忘 `join()` 直接 `std::terminate()` 崩进程的坑。
- **串行化执行器（Boost.Asio `strand` / Actor / 单线程事件循环）**：把同一连接或对象的并发回调排进同一 `strand`，业务代码按单线程思维写，**一把锁都不用加**。
- **双缓冲（Double Buffering） / 并发队列**：把 `std::memory_order` 内存序和无锁细节封装在基础设施组件里，业务只调 `config.read()`（无锁读快照）和 `queue.push()`。

**Java**

- **虚拟线程（JDK 21 GA）**：用最直觉的同步阻塞代码写出高并发 IO，告别 `CompletableFuture` 回调地狱和线程池玄学调参。
- **结构化并发（`StructuredTaskScope`，JDK 21+ 预览/演进特性）**：父任务取消或任一子任务失败时自动取消所有同级子任务，防线程/任务泄漏。
- **并发原语**：用 `ConcurrentHashMap.computeIfAbsent` / 不可变对象替代手写易错的 `synchronized` 双重检查锁。

#### 6. 单点真相（SSOT）与自动化护栏

- **跨语言契约（C++ ↔ Java 尤其好用）**：**Protobuf / Thrift** 作为唯一真相源，改一个字段，C++ 和 Java 两端实体与 RPC Stub 同步生成，调用方漏改直接编译报错。
- **类型安全 SQL（Java）**：用 **jOOQ / QueryDSL** 替代手拼字符串 SQL，数据库改列名后 Java 编译即报错，而不是上线才抛运行时异常。
- **编译期与 CI 红线**：
  - **C++**：`static_assert` + C++20 `concepts`（把模板错误变成可读契约）+ `clang-tidy` + CI 必跑 **ASan / TSan / UBSan**（把 UB 和数据竞争交给工具抓，不靠人眼看）。
  - **Java**：**ArchUnit**（用单测锁死分层依赖，比如禁止 `domain` 直接引用 `infra`）+ **ErrorProne**（如 `@CheckReturnValue`）+ 统一注入 `java.time.Clock`（测试时间逻辑不再 `Thread.sleep`）。

#### C++ / Java 各自最容易“减负变增负”的反面陷阱

- **C++**：过度模板元编程 / 宏魔法、违背直觉的运算符重载、在析构函数里做重 IO 或抛异常（排障极其痛苦）。
- **Java**：Spring AOP 代理陷阱（同类内自调用 `@Transactional` 不生效）、切面悄悄改写入参或吞异常、过多隐式自动装配导致排障靠猜。

> 原答复附注：本轮未针对具体框架版本给出完整可编译工程配置（如 Maven/CMake 依赖）；上述手段在团队落地时需注意控制“隐式魔法”深度（尤其是 Spring AOP 与 C++ 宏/模板），保证正常路径无感、报错路径可一眼定位。

---

## 附录：C++ / Java 完整「反例 vs 正例」代码详解与工程速查手册（归档整理补充）

> 说明：以下内容为归档时补充的详细代码对照与工程速查，把第 2 轮提到的 6 大类手段全部展开为可直接照着写的 **❌ 反例（有认知负担） vs ✅ 正例（零认知负担）** 范例。

### 附录 A：类型系统让非法状态不可表示

#### A1. C++：强类型 ID、时间单位与状态绑定

**❌ 反例：裸整数 + 可空字段散落，调用方全靠记忆与注释**

```cpp
// 认知负担：
// 1. userId 和 orderId 都是 int64_t，传反了编译照过；
// 2. timeout 是秒还是毫秒？不点进源码根本不知道；
// 3. status == PAID 时 paidAt 是否一定非 0？到处都要防御判断。
int cancelOrder(int64_t userId, int64_t orderId, int timeout);

struct BadOrder {
    int status;             // 0=draft, 1=paid, 2=cancelled
    int64_t paidAtEpoch;    // 仅 status==1 有效
    std::string cancelReason; // 仅 status==2 有效
};
```

**✅ 正例：强类型包装 + `std::chrono` + `std::variant` + `std::expected` + `[[nodiscard]]`**

```cpp
#include <chrono>
#include <cstdint>
#include <expected>
#include <string>
#include <variant>

template <typename Tag>
struct StrongId {
    int64_t value;
    explicit constexpr StrongId(int64_t v) : value(v) {}
    auto operator<=>(const StrongId&) const = default;
};

using UserId  = StrongId<struct UserIdTag>;
using OrderId = StrongId<struct OrderIdTag>;

struct DraftOrder {};
struct PaidOrder {
    std::chrono::system_clock::time_point paidAt;
    std::string receiptId;
};
struct CancelledOrder {
    std::string reason;
};
using OrderState = std::variant<DraftOrder, PaidOrder, CancelledOrder>;

enum class CancelError { NotFound, AlreadyShipped, Timeout };

// 1. UserId/OrderId 传反直接编译报错；
// 2. 调用方写 cancelOrder(uid, oid, 500ms) 或 2s，单位永不混淆；
// 3. [[nodiscard]] 防止业务漏处理错误。
[[nodiscard]] std::expected<CancelledOrder, CancelError>
cancelOrder(UserId userId, OrderId orderId, std::chrono::milliseconds timeout);
```

#### A2. Java：Sealed Interface + 值对象 `Money` + 构造即合法

**❌ 反例：`double` 算钱 + 裸 `long` ID + 满屏状态判空**

```java
// 认知负担：
// 1. double 浮点误差，且不知道是元还是分；
// 2. 跨币种相加不会报错；
// 3. status 与字段合法性全靠调用方自觉。
void refund(long userId, long orderId, double amount, String currency);

if ("PAID".equals(order.getStatus()) && order.getReceiptId() != null) { ... }
```

**✅ 正例：不可变值对象 + Sealed 状态机 + 紧凑构造器**

```java
import java.math.BigDecimal;
import java.math.RoundingMode;
import java.time.Instant;
import java.util.Currency;
import java.util.Objects;

public record UserId(long value) {
    public UserId { if (value <= 0) throw new IllegalArgumentException("invalid userId"); }
}

public record Money(BigDecimal amount, Currency currency) {
    public Money {
        Objects.requireNonNull(amount);
        Objects.requireNonNull(currency);
        // 统一精度与舍入规则收口在值对象内部，业务不再到处写 setScale
        amount = amount.setScale(currency.getDefaultFractionDigits(), RoundingMode.HALF_UP);
    }

    public Money add(Money other) {
        if (!currency.equals(other.currency)) {
            throw new IllegalArgumentException("Currency mismatch: " + currency + " vs " + other.currency);
        }
        return new Money(amount.add(other.amount), currency);
    }
}

public sealed interface OrderState permits Draft, Paid, Cancelled {}
public record Draft() implements OrderState {}
public record Paid(Instant paidAt, String receiptId) implements OrderState {}
public record Cancelled(String reason) implements OrderState {}

// JDK 21 switch 穷举：若将来新增 Refunded 状态，此处编译直接报错提醒补齐
String describe(OrderState state) {
    return switch (state) {
        case Draft d     -> "草稿";
        case Paid p      -> "已支付：" + p.receiptId();
        case Cancelled c -> "已取消：" + c.reason();
    };
}
```

---

### 附录 B：资源与配对操作自动托管

#### B1. C++：RAII 事务守卫 + `std::scoped_lock` + C 资源零泄漏包装

**❌ 反例：每个提前 `return` 和异常分支都要手动回滚/解锁/关闭**

```cpp
bool transfer(Db& db, Account& a, Account& b, int64_t amt) {
    a.mu.lock();
    b.mu.lock(); // 风险：另一线程按 b->a 加锁直接死锁！
    db.begin();
    if (!debit(db, a, amt)) {
        db.rollback();
        b.mu.unlock();
        a.mu.unlock();
        return false;
    }
    if (!credit(db, b, amt)) {
        // 一不小心少写一行 unlock 或 rollback 就是线上事故
        db.rollback();
        b.mu.unlock();
        a.mu.unlock();
        return false;
    }
    db.commit();
    b.mu.unlock();
    a.mu.unlock();
    return true;
}
```

**✅ 正例：RAII 托管一切配对动作，业务只剩直线逻辑**

```cpp
class TxGuard {
public:
    explicit TxGuard(Db& db) : db_(db) { db_.begin(); }
    TxGuard(const TxGuard&) = delete;
    TxGuard& operator=(const TxGuard&) = delete;

    void commit() {
        db_.commit();
        committed_ = true;
    }

    ~TxGuard() noexcept {
        if (!committed_) {
            try { db_.rollback(); } catch (...) { /* 记录日志，析构绝不向外抛异常 */ }
        }
    }
private:
    Db& db_;
    bool committed_ = false;
};

// 包装 C API 句柄的通用写法：自动释放 FILE* / CURL* / SSL*
struct FileCloser {
    void operator()(FILE* f) const noexcept { if (f) std::fclose(f); }
};
using UniqueFile = std::unique_ptr<FILE, FileCloser>;

bool transfer(Db& db, Account& a, Account& b, int64_t amt) {
    std::scoped_lock lock(a.mu, b.mu); // C++17 内置防死锁算法，自动解锁
    TxGuard tx(db);                    // 任意分支提前 return 或抛异常均自动 rollback
    if (!debit(db, a, amt))  return false;
    if (!credit(db, b, amt)) return false;
    tx.commit();
    return true;
}
```

#### B2. Java：`try-with-resources` + Execute-Around 模板

**✅ 正例 1：自定义 `AutoCloseable` 托管 MDC / 锁 / Span 上下文**

```java
// SLF4J 已内置 MDC.putCloseable，可自动恢复旧上下文，防止线程池复用污染 traceId
try (var ignored = MDC.putCloseable("orderId", orderId.toString())) {
    processOrder(orderId);
}
```

**✅ 正例 2：Execute-Around 封装分布式锁与编程式事务（规避 `@Transactional` 代理陷阱）**

```java
public <T> T runWithLock(String key, Supplier<T> action) {
    RLock lock = redisson.getLock(key);
    if (!lock.tryLock()) {
        throw new BusyException("lock busy: " + key);
    }
    try {
        return action.get();
    } finally {
        if (lock.isHeldByCurrentThread()) {
            lock.unlock();
        }
    }
}

// 业务代码：零 try/finally 样板，不会忘解锁，也不怕误删他人锁
Order result = lockHelper.runWithLock("order:" + orderId, () ->
    txTemplate.execute(status -> doCreateOrder(cmd))
);
```

---

### 附录 C：切面、上下文透传与事务后一致性

#### C1. Java：事务提交后再发 MQ / 领域事件（消灭“双写不一致”）

**❌ 反例：在事务方法内直接发 MQ**

```java
@Transactional
public void payOrder(long orderId) {
    orderRepo.markPaid(orderId);
    mqProducer.send(new OrderPaidMsg(orderId)); // 危险：若下一行抛异常事务回滚，MQ 已经发出去了！
    inventoryService.confirm(orderId);
}
```

**✅ 正例：发布领域事件 + `@TransactionalEventListener(phase = AFTER_COMMIT)`**

```java
@Transactional
public void payOrder(long orderId) {
    orderRepo.markPaid(orderId);
    inventoryService.confirm(orderId);
    // 业务只管表达意图：“订单支付完成”；事务回滚则监听者根本不会被触发
    eventPublisher.publishEvent(new OrderPaidEvent(orderId));
}

@Component
class OrderPaidMqBridge {
    @TransactionalEventListener(phase = TransactionPhase.AFTER_COMMIT)
    public void onOrderPaid(OrderPaidEvent event) {
        mqProducer.send(new OrderPaidMsg(event.orderId()));
    }
}
```

> 进阶提醒：如果要求 **DB 提交成功与 MQ 必达** 的强一致（防止进程在 commit 后、发 MQ 前瞬间崩溃），需在基础设施层升级为 **Transactional Outbox（本地消息表 + 后台中继/CDC）**，对业务层的调用接口依然只需一行 `outbox.append(event)`。

#### C2. Java：全局异常映射 + 多租户自动过滤

```java
// 业务层只抛语义化领域异常，彻底消灭 Controller 里重复的 try/catch 与 Result.fail(...)
@RestControllerAdvice
public class GlobalExceptionHandler {
    @ExceptionHandler(InsufficientBalanceException.class)
    public ResponseEntity<ApiError> handleBalance(InsufficientBalanceException ex) {
        return ResponseEntity.status(HttpStatus.CONFLICT)
                .body(new ApiError("INSUFFICIENT_BALANCE", ex.getMessage()));
    }
}
```

MyBatis-Plus 拦截器层配置 `TenantLineInnerInterceptor` + 实体字段 `@TableLogic` 后，业务 Mapper 写普通单表查询 `selectById(id)` 会被自动改写为 `WHERE id = ? AND tenant_id = ? AND deleted = 0`，业务开发人员不可能漏写租户隔离条件。

#### C3. C++：gRPC Interceptor + RAII `TraceScope`

```cpp
// 业务 Handler 里不出现鉴权、耗时统计、trace_id 解析和指标打点
grpc::Status OrderServiceImpl::CreateOrder(
    grpc::ServerContext* ctx,
    const CreateOrderReq* req,
    CreateOrderResp* resp) {
    // 1. 鉴权/限流/Trace 上下文已由全局 ServerInterceptor 处理完毕
    // 2. 下游 RPC 自动继承 ctx->deadline()，上游超时时整条链路自动取消
    TraceScope span("OrderService.CreateOrder"); // RAII 自动起止并上报耗时
    return handleCreateOrder(*ctx, *req, *resp);
}
```

---

### 附录 D：边界防腐层（ACL）与“成功之坑”默认约定

#### D1. C++：把 C 风格三方 SDK 收口在防腐层

**❌ 反例：业务代码直接面对 C 库错误码、裸缓冲区与清理函数**

```cpp
// 业务代码里混满底层协议与资源细节
CURL* curl = curl_easy_init();
char errbuf[CURL_ERROR_SIZE];
curl_easy_setopt(curl, CURLOPT_ERRORBUFFER, errbuf);
CURLcode res = curl_easy_perform(curl);
if (res != CURLE_OK) { /* ... */ }
curl_easy_cleanup(curl);
```

**✅ 正例：边界封装成纯领域客户端（内置连接池、默认超时、TLS 校验、RAII）**

```cpp
// 业务层只看到干净的结果模型与业务错误
auto res = paymentGateway.charge(orderId, money); // std::expected<ReceiptId, PaymentError>
if (!res) {
    return handlePaymentFailure(res.error());
}
```

#### D2. Java：入口 `@Valid` + 空集合语义 + Gateway 防腐 + MapStruct

```java
// 1. Controller 入口声明式校验，进入 Service 的参数全部合法
public record CreateOrderReq(
    @NotBlank String skuId,
    @Positive int quantity
) {}

@PostMapping("/orders")
public OrderResp create(@Valid @RequestBody CreateOrderReq req) {
    return orderService.create(req);
}

// 2. 仓储层约定：查无结果永远返回空集合 List.of()，业务永不写 if (items != null)
public List<Order> findByUser(UserId userId) {
    List<Order> list = mapper.selectByUser(userId.value());
    return list == null ? List.of() : list;
}

// 3. Gateway 防腐层：屏蔽外部接口的 "0000" / 分单位字符串 / XML 怪癖
public PaymentResult queryExternal(OrderId id) {
    ThirdPartyRawResp raw = thirdPartyClient.query(id.value());
    return switch (raw.getRetCode()) {
        case "0000" -> PaymentResult.succeeded(raw.getTradeNo());
        case "1001" -> PaymentResult.pending();
        default     -> PaymentResult.failed(raw.getRetMsg());
    };
}
```

---

### 附录 E：并发与异步模型降维

#### E1. C++：`std::jthread` + Boost.Asio `strand` + 双缓冲快照

```cpp
// 1. C++20 jthread：析构自动 request_stop() + join()，不会因异常或遗忘触发 std::terminate
class BackgroundWorker {
public:
    BackgroundWorker() : thread_([this](std::stop_token st) {
        while (!st.stop_requested()) {
            pollOnce();
        }
    }) {}
private:
    std::jthread thread_; // 无需手写析构函数 join
};

// 2. Boost.Asio strand：把同一实体的回调串行化，业务回调内部按单线程写，无需加锁
asio::post(playerStrand_, [self = shared_from_this(), req] {
    self->applyDamage(req.damage); // 天然串行，无数据竞争、无死锁风险
});
```

#### E2. Java：JDK 21 虚拟线程 + 结构化并发

**❌ 反例：`CompletableFuture` 回调嵌套 + 手动管理子任务取消**

```java
// 认知负担：线程池选哪个？一个失败怎么取消另一个？异常被 CompletionException 包了几层？
CompletableFuture<User> f1 = CompletableFuture.supplyAsync(() -> userClient.get(uid), ioPool);
CompletableFuture<List<Order>> f2 = CompletableFuture.supplyAsync(() -> orderClient.list(uid), ioPool);
// ... thenCombine / exceptionally / cancel ...
```

**✅ 正例：虚拟线程配合结构化并发（顺序直觉 + 自动级联取消）**

```java
// 注：Virtual Threads 已在 JDK 21 正式发布（GA）；
// StructuredTaskScope 在 JDK 21 起为预览特性，随后续 JDK 版本持续演进。
try (var scope = new StructuredTaskScope.ShutdownOnFailure()) {
    var userTask   = scope.fork(() -> userClient.get(uid));
    var ordersTask = scope.fork(() -> orderClient.list(uid));

    scope.join().throwIfFailed(); // 任一子任务失败，自动取消另一子任务并抛出原始异常
    return new Profile(userTask.get(), ordersTask.get());
}
```

---

### 附录 F：单点真相（SSOT）与自动化护栏

1. **C++ ↔ Java 跨语言契约（Protobuf）**：
   - `.proto` 作为唯一数据结构与 RPC 定义源，CI 自动校验生成物同步；改字段或删枚举值后，C++ 与 Java 两侧调用代码同时在编译期报错，不需要靠群聊通知“我改了个字段，你们记得同步改”。
2. **C++ 编译期 & Sanitizers 护栏**：
   - `static_assert` 锁死结构体布局/枚举数量对齐；C++20 `concepts` 让泛型约束直接报人话错误；CI 强制跑 **ASan / TSan / UBSan** 与 `clang-tidy`，把悬垂指针、越界读写、数据竞争交给机器拦截。
3. **Java 架构与时间护栏**：
   - **ArchUnit** 把分层规范写成单测：
     ```java
     @ArchTest
     static final ArchRule domainShouldNotDependOnInfra =
         noClasses().that().resideInAPackage("..domain..")
             .should().dependOnClassesThat().resideInAPackage("..infra..");
     ```
   - **统一注入 `java.time.Clock`**：业务禁止直接调 `Instant.now()` / `LocalDateTime.now()`，改为 `clock.instant()`；单测直接传 `Clock.fixed(...)`，测试“订单 15 分钟自动过期”毫秒级完成，不用 `Thread.sleep`。
   - **jOOQ / QueryDSL**：SQL 表结构变化直接转成 Java 编译错误，消灭字符串拼 SQL 漏改列名导致的线上异常。

---

### 附录 G：全景速查对照表（业务痛点 → C++ / Java 落地手段）

| 常见业务认知负担（痛点） | C++ 优先落地手段 | Java 优先落地手段 | 需警惕的边界 / 风险 |
| :--- | :--- | :--- | :--- |
| 裸类型传参顺序反了、单位搞混、魔数满天飞 | StrongId 包装、`std::chrono`、`std::variant` / `std::expected`、`[[nodiscard]]` | `record` 值对象、`Money`、`Instant` / `Duration`、`sealed interface` + `switch` 穷举 | 过度包装无业务语义的临时中间值会增加样板代码 |
| 忘记释放锁/文件/连接、异常路径忘回滚事务 | RAII Guard、`std::scoped_lock`、`unique_ptr` 自定义 deleter、`ScopeExit` | `try-with-resources`、`TransactionTemplate`、Execute-Around 回调模板 | C++ 析构函数绝不能抛异常或执行不可控重 IO |
| 到处复制鉴权、日志、Trace、租户条件、重试 | gRPC `ServerInterceptor`、`ServerContext::deadline()`、RAII `TraceScope` | Filter / AOP、`@RestControllerAdvice`、MyBatis-Plus 拦截器、`MDC` / `ScopedValue` | Spring AOP 同类自调用失效；切面禁止悄悄篡改业务语义 |
| DB 回滚了但 MQ 发出去了（双写不一致） | 本地 Outbox 表 + 事务内同库写入 | `@TransactionalEventListener(AFTER_COMMIT)` / Transactional Outbox | 仅靠 `AFTER_COMMIT` 无法防止 commit 后瞬间宕机丢消息，强一致需上 Outbox |
| 外部三方协议字段丑、错误码诡异、空指针泛滥 | 边界薄封装（隐藏 `errno`/裸指针）、返回 `std::expected` | Gateway 防腐层 + `@Valid` + 返回 `List.of()` 空集合 + MapStruct | 防腐层应只做翻译与隔离，不要塞进核心业务规则 |
| 多线程加锁顺序混乱、异步回调嵌套、线程泄漏 | `std::jthread` + `stop_token`、Asio `strand` / Actor、双缓冲快照 | JDK 21 虚拟线程、`StructuredTaskScope`、`ConcurrentHashMap` | 虚拟线程内持有 `synchronized`（JDK 21–23 pinning 问题）或长阻塞本地调用需留意 |
| 改一处协议/表结构，多端漏改靠上线爆雷 | Protobuf 代码生成、`static_assert`、`concepts`、ASan/TSan/UBSan | Protobuf / OpenAPI 生成、jOOQ 类型安全 SQL、ArchUnit、ErrorProne、`Clock` 注入 | 护栏规则需少而硬，避免误报过多导致团队直接屏蔽检查 |

---

### 附录 H：区分“真正减负”与“过度魔法”的 4 条自检红线

当准备抽象一层框架/切面/泛型来“帮业务省心”时，先用下面 4 条红线自检：

1. **正常路径无感，出错路径透明**：写顺风代码时不需要关心底层细节；一旦报错，堆栈或错误日志必须能一眼指出问题出在哪一层、触发了哪份规则。
2. **只隐藏“技术机制”，不隐藏“业务规则”**：把连接池、重试、锁释放、租户过滤藏起来是减负；把核心计费分支或状态流转悄悄塞进 AOP 切面里改写参数，是给后人埋雷。
3. **编译期护栏优先于运行期魔法**：能靠类型系统（`sealed` / `variant` / `StrongId` / `concepts`）在编译期挡住的，绝不留到运行期靠反射和隐式约定碰运气。
4. **30 秒可追溯原则**：线上半夜报警时，一个不熟悉该封装的同事顺着调用链 **30 秒内** 如果看不清这行代码背后到底执行了什么，就说明抽象过头了，需要简化或补齐显式日志。
