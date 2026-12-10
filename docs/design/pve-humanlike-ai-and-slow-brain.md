# 回合制 PvE 类玩家策略引擎与异步 LLM 慢脑导演设计

> 落盘日期：2026-12-09
> 适用范围：`xuanming-server-mmo-cpp` 回合制战斗纯逻辑库（`cpp/libs/services/battle/`）与战斗节点（`cpp/nodes/battle/`）；不修改客户端可见 `.proto` 与配置表。

---

## 1. 需求分析

1. **消除副本/PvE 怪物“机器感”**：原 `DungeonMonsterAiController` 仅做 6 维线性特征的纯贪心 `argmax`，未在生产 `BattleRoomManager::HandleCreateBattle` 接线，且缺少差异化性格、短期记忆反套路、敌方小队协同与可控的人类不完美扰动，导致怪物要么全走默认随机普攻，要么每回合机械重复完全相同的最优解。
2. **引入可选异步免费 LLM 慢脑（Slow Brain）**：支持对接免费 OpenAI 兼容接口（本地 Ollama `http://127.0.0.1:11434/v1/chat/completions` 或云端免费额度 `https://...`），借助 C++20 协程（`LoopTaskScope` + `loop_async::AwaitCallback`）在主 muduo `EventLoop` 非阻塞运行，**绝不新开线程、绝不阻塞回合循环**。
3. **解决“异步回调回来战场已变化”的核心痛点**：LLM 绝不做微操或直接指定下一帧动作，只接收过去数回合的**高层次行为摘要**，输出时间不敏感的**限幅权重补丁 + 宏观姿态 + 战术喊话**，并在回调恢复时做房间存活、回合/阶段 epoch 与数值夹紧四重守卫；超时、限流（429）、断网或解析失败全部无感降级到本地快脑。
4. **严守系统硬不变量**：
   - 保持 `TurnBattleEngine` 纯确定性（零网络、零挂钟、不消耗战斗主 `rng`，同输入 + 同注入指令逐字节一致，不破坏观战/回放/断线重连）；
   - 不改 `.proto`、不破坏演武木桩 / 战术残局 / 人物奇谈 / 既有战斗剧本（`team_scripts`）和瑞兽迎春等既有单测契约；
   - 严守 C++ 零新线程（`test_cpp_thread_sources.py`）、零类成员裸指针（`test_cpp_no_raw_pointer_member.py`）、异步回调只捕 `weak_ptr`/值语义（`test_cpp_async_callback_capture.py`）与英文日志（`check_log_text_english.py`）。

---

## 2. 思想分析（双脑分层 + 拟人感来源）

1. **快脑（本地确定性引擎，每回合 0ms 必达）**：
   - **架构分工**：`HFSM（宏观血量阶段） + 极简 2 分支 BT（绝境保命 vs 效用选招） + Utility AI（基础训练权重 + 拟人战术修正）`。不引入重型纯行为树编辑器，避免静态优先级树僵化与维护爆炸。
   - **拟人五要素**：
     - **性格画像（Archetype）**：`Balanced`（老手均衡）、`Assassin`（残血收割刺客）、`Disruptor`（控场压迫）、`Tactician`（记忆反制博弈）、`Berserker`（狂暴猛攻）；
     - **短期记忆与反套路**：按回合结算结果确定性累计每个玩家目标的近期治疗输出、连续防御次数、近期造成伤害、近期被集火黏性、本怪连续复读技能次数；据此自动识别“后台奶妈”提升仇恨、识别“连续龟缩防御”降低技能浪费并转火、对已锁定目标保持 2 回合集火黏性、避免无脑连放同一技能；
     - **小队协同黑板（Squad Blackboard）**：每回合 Boss 先决策确立小队集火焦点，小怪在协同黑板辅助集火但避免 3+ 怪无脑溢出或重复叠加同目标控制；
     - **可控不完美（Top-2 温度扰动）**：当第 2 候选得分与第 1 候选接近（落入性格容差带）且第 1 候选非斩杀时，按纯确定性哈希 `(seed, roundIndex, actorId)` 偶发改选第 2 候选，打破 100% 死板脚本感且**完全不消耗 `engine.rng`**；
     - **慢脑权重混合**：把经过夹紧的慢脑 `MonsterAiDirectorDirective` 按有效回合 TTL 叠加进效用打分，超时自动回落。
2. **慢脑（节点层异步 LLM 导演，每 N 回合 / 阶段切换触发，默认关闭）**：
   - **为什么不用 LLM 做微操**：外部免费模型 RTT 通常 0.5s~3s+ 且伴随 429 限流，若直接下发具体技能/目标，恢复时回合推进或目标阵亡即彻底失效。
   - **为什么慢脑策略有效**：下发的是持续 2~5 回合的宏观权重偏移（如 `hunt_healer` 提高奶妈仇恨 + 战术喊话），即使延迟 1~2 秒到达，只要仍在有效 epoch 窗口内依然有战术意义；若已切回合过多或切阶段则直接丢弃。
   - **零线程非阻塞传输**：基于仓内既有的 `muduo::net::TcpClient` + BoringSSL 内存 BIO（`BIO_s_mem`）在主 `EventLoop` 直接完成 `http://` 与 `https://` 非阻塞收发，无需新增任何第三方库或工作线程。

---

## 3. 设计分析与设计模式选型

1. **策略 / 适配器模式（`SlowBrainTransport` 接口）**：
   - 原因：隔离慢脑业务编排（prompt 组装、JSON 容错解析、熔断器、并发信号量、epoch 校验）与网络 I/O；单测注入确定性假传输实现毫秒级覆盖正常/超时/429/先析构再回调，生产接入 `MuduoHttpSlowBrainTransport`（同时支持明文 Ollama 与 TLS 免费云端 OpenAI 兼容接口）。
2. **数据与控制解耦（纯值指令通道）**：
   - `TurnBattleEngine` 暴露纯确定性接口 `ApplyMonsterAiDirectorDirective(...)` 与 `BuildMonsterAiTacticalSummary()`；不持有任何回调、定时器或网络对象。
   - `BattleRoomManager` 在 `HandleCreateBattle` 为符合条件的 PvE 房间自动装配拟人 `DungeonMonsterAiProfile`；若启用慢脑导演，则在回合开始/阶段变更满足频控时启动 `LoopTaskScope` 协程，跨越 `co_await` 仅携带值语义 `{battleId, issuedRound, issuedPhase}`。
3. **状态与生命周期安全（遵循 `AGENTS.md §11.7`）**：
   - `PveLlmDirector` 采用 `std::enable_shared_from_this` + 私有构造 + `Create(...)` 工厂 + 内部 `LoopTaskScope`；
   - `MuduoHttpSlowBrainTransport` 单次请求对象 `HttpAttempt` 同样 `enable_shared_from_this` + `weak_from_this()` 绑进 `TcpClient` 回调与超时定时器，析构安全释放 `unique_ptr<SSL, SslDeleter>` 与连接；
   - 停机 `BeginRoomShutdown` 立即调用 `pveLlmDirector->Stop()`，取消全部在途协程与连接。

---

## 4. 漏洞与风险分析（护栏清单）

| 风险点 | 防护措施 |
|---|---|
| LLM 输出极端权重破坏副本数值平衡 | `TurnBattleEngine::ApplyMonsterAiDirectorDirective` 硬夹紧所有权重偏移到 `[-4000, +4000]`、`ttlRounds` 夹紧到 `[1, 5]`，且绝不绕过 `CheckActionPrerequisites` 与技能冷却/零耗蓝闸门 |
| 异步回调回来时房间已销毁 / 回合已推进 / 阶段已切换 | 跨 `co_await` 仅带值语义 `battleId/issuedRound/issuedPhase`；恢复后先锁 `weak_ptr` 重查房间，房间不在或终局待决直接丢弃；`roundIndex > issuedRound + 2` 或阶段不匹配判定为 `stale` 丢弃并计指标 |
| 免费大模型返回 429 / 超时 / Markdown 包裹 / 非法 JSON / 注入控制字符 | 并发信号量（默认上限 8）+ 连续失败熔断（默认 5 次熔断 30s 并自动半开探测）+ 请求硬超时（默认 2500ms）+ 自动剥离 ` ```json ` 围栏再用 Protobuf `Struct` 解析 + 喊话清洗控制字符并截断到 UTF-8 安全的 96 字节 |
| 破坏演武木桩 / 战术残局 / 人物奇谈 / 既有剧本或瑞兽迎春单测 | `BattleRoomManager` 仅对 `kMatchModePveSolo` / `kMatchModePveTeam` 且非孤立教学局（`!IsNpcIsolatedEncounterKind`）、非瑞兽、无显式怪物 `team_scripts` 时默认绑定拟人 AI；且绝不向既有 `activeTelegraphs` 注入破坏 `telegraphs_size()` 断言的条目 |
| API Key 泄露到日志或仓库 | 仅从环境变量 `MMORPG_PVE_LLM_API_KEY` 读取，任何日志与指标均严禁输出密钥或请求头 |
| 破坏确定性回放 | 本地拟人扰动使用独立确定性哈希不碰 `engine.rng`；慢脑指令作为显式纯值输入进入引擎，且默认关闭（`MMORPG_PVE_LLM_ENABLED=0`） |

---

## 5. 步骤分析与执行步骤

1. **Step 1（设计落盘）**：创建本设计文档 `docs/design/pve-humanlike-ai-and-slow-brain.md`。
2. **Step 2（纯逻辑层增强）**：
   - 扩展 `cpp/libs/services/battle/system/dungeon_monster_ai.{h,cpp}`：新增 5 种拟人性格表、短期记忆输入、小队协同黑板、Top-2 确定性微扰动、`MonsterAiDirectorDirective` 限幅与 UTF-8 清洗、以及确定性默认副本档案构造器；
   - 更新 `cpp/libs/services/battle/system/turn_battle_engine.{h,cpp}`：记录回合结算后的玩家行为记忆（治疗/连防/输出）、按 Boss 先行的顺序构建小队黑板调用增强 AI、暴露 `ApplyMonsterAiDirectorDirective` / `BuildMonsterAiTacticalSummary` / `ActiveMonsterAiDirective` / `LastMonsterAiCallout`。
3. **Step 3（异步协程慢脑导演）**：
   - 新增 `cpp/nodes/battle/logic/pve_llm_director.{h,cpp}`：OpenAI 兼容请求编码与响应解析（Protobuf `Struct`）、URL 解析、`SlowBrainTransport` 接口、基于 `muduo::net::TcpClient` + BoringSSL `BIO_s_mem` 的零线程非阻塞 HTTP/HTTPS 传输、基于 `LoopTaskScope` + `loop_async::AwaitCallback` 的协程编排、并发限制、熔断器、低基数 Prometheus 指标。
4. **Step 4（节点接线）**：
   - 在 `BattleRoomManager`（`cpp/nodes/battle/logic/battle_room_manager.{h,cpp}`）的 `HandleCreateBattle` 自动为普通/副本 PvE 房绑定拟人 AI 档案；
   - 在开局与回合推进点按配置异步触发慢脑导演，在 `BeginRoomShutdown` 停止在途任务，在 `CollectMetrics` 导出慢脑指标；
   - 在 `cpp/nodes/battle/main.cpp` 从环境变量按需装配 `PveLlmDirector`（默认关闭）。
5. **Step 5（测试与门禁）**：
   - 扩展 `cpp/tests/turn_battle_engine_test/dungeon_monster_ai_test.cpp` 覆盖 5 性格分化、记忆反制奶妈与龟缩防御、小队协同、Top-2 确定性不完美扰动（同种子逐字节一致）、指令夹紧与过期拒绝、战术摘要生成；
   - 新增 `cpp/nodes/battle/tests/pve_llm_director_test.cpp` 并接入 `rpc_controller_test.vcxproj`，覆盖协程端到端生效、epoch 过期丢弃、Markdown JSON 与异常格式容错、429 熔断与恢复、并发上限、本地 loopback TCP HTTP 实测、以及必测的「先析构再触发回调（Destroy-Before-Callback）」；
   - 编译 `battle.lib`、`turn_battle_engine_test`、`battle`（node）、`rpc_controller_test`，跑全量相关 GTest 与全部静态门禁脚本（`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`、`test_cpp_thread_sources.py`、`check_log_text_english.py`、`test_battle_no_direct_table_singleton.py`）。

---

## 6. 环境变量配置（默认关闭，零侵入）

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `MMORPG_PVE_MONSTER_AI_ENABLED` | `1` | 设为 `0` 时关闭节点自动为 PvE 房间装配拟人 AI（退回旧默认普攻） |
| `MMORPG_PVE_LLM_ENABLED` | `0` | 设为 `1` 且配置合法 `BASE_URL` 时启用异步慢脑导演 |
| `MMORPG_PVE_LLM_BASE_URL` | 空 | OpenAI 兼容 Chat Completions 地址，如 `http://127.0.0.1:11434/v1/chat/completions` 或 `https://api.groq.com/openai/v1/chat/completions` |
| `MMORPG_PVE_LLM_API_KEY` | 空 | 可选 Bearer 密钥（本地 Ollama 可留空；严禁写入日志或仓库） |
| `MMORPG_PVE_LLM_MODEL` | `qwen2.5:3b` | 模型名称 |
| `MMORPG_PVE_LLM_TIMEOUT_MS` | `2500` | 单次请求超时毫秒，夹紧 `[300, 10000]` |
| `MMORPG_PVE_LLM_INTERVAL_ROUNDS` | `3` | 常规触发间隔回合数（转阶段也会触发），夹紧 `[1, 10]` |
| `MMORPG_PVE_LLM_MAX_INFLIGHT` | `8` | 节点级最大并发在途请求数，夹紧 `[1, 64]` |
| `MMORPG_PVE_LLM_CIRCUIT_FAILURES` | `5` | 连续失败熔断阈值，夹紧 `[1, 50]`（熔断冷却 30s 后自动半开探测） |

---

## 7. 双版本对账说明（AGENTS.md §12）

- 本次变更**不修改任何客户端可见 `.proto`、tip 错误码或配置表 Schema**，属于 battle 服务端内部 AI 决策演进；
- Java 版（`xuanming-server-mmo`）与 Python 版（`xuanming-server-mmo-python`）本次未同步改动，后续可按本设计文档的同一纯值指令与特征口径在各语言侧按惯用方式对等补齐。
