# 工程待办 / 设计备忘

1. 行为追踪 v3
2. 频繁发消息限流
3. 玩家行为审计日志 —— 每个玩家可追溯的操作链
4. 所有列表必须有上限；超过阈值时告警
5. 数据库字段过大时告警
6. 金币漏洞统计 —— 两种回滚措施：(1) 告警系统，(2) 追回系统
7. 房间匹配取消时，将原玩家放回队列头部，避免等待时间变长
8. （与 #2 重复）频繁发消息限流
9. 客户端数据不可信 —— 校验物品数量是否为负数
10. 自动战斗和跟随逻辑由服务端运行
11. 队伍系统应携带额外状态标志，避免消息需要在服务器之间转发
12. 基础组件只提供基本功能；上层封装更高级的特性 —— 逐层构建，不要把所有东西堆在一层
13. 只在角色数据实际变化时才持久化
14. 框架应足够简单，初级开发也能编写服务端代码
15. 每个操作都应有时间戳（为将来的回放/观战做准备）
16. MMO 观战和回放
17. 避免发送重复数据
18. （删除此待办）
19. 多语言分支，通过 Unity 工具实现自动切换
20. 队伍通信应通过消息传递
21. 服务器优雅关闭
22. 分布式社交功能：动态、好友、私信、聊天、社区
23. 长时间后台 → 客户端/服务端版本不一致 → 重连时提示版本更新？
24. 账号注册流程：等待完整下载后再进入游戏
25. 表 ID 能否使用 uint64？
26. 测试协议包篡改
27. 生产问题排查：如何快速定位问题（如活动循环导致 IO 打满，或 CPU 跑满无响应）
28. 用户行为分析：在测试期间追踪玩家使用了哪些功能（操作统计）
29. 错误码和面向用户的提示不能混为一谈
30. 移动同步
31. MySQL 断连：断连期间排队等待写入的数据会丢失吗？
32. RPC 连接中断处理
33. 红包功能
34. 答题 / 知识竞赛功能
35. 投票功能
36. 客户端 Lua 热更新
39. 处理单个玩家带宽打满
40. 处理全服带宽打满
41. 单人数据回滚（针对一个玩家的数据恢复）
42. 配置表循环引用检测
43. 服务端服务在执行逻辑前应校验所有前置条件
44. 长时间断线且另一个账号已在线；离线 2 天后恢复
45. 合服时角色槽位耗尽
46. 从 Redis 缓存中淘汰玩家数据
47. C++ 对象中不使用裸指针
48. 跨服重连
49. 全服（所有服务器）排行榜
50. 成功响应后不要显示"操作过于频繁"提示
51. 国家公祭日：活动日程顺延一天
52. 重连 N 次后，要求完整重新登录
53. 逻辑分层 / 关注点分离
58. 强制修改玩家数据（管理工具）
59. 漏洞资源追回系统
60. 逻辑不清晰时，先加注释，再将注释细化为代码
61. 网状拓扑节点架构
62. 跨服崩溃后，玩家未返回原服
64. 所有服务重启后应自动恢复（参考王者荣耀）
65. 客户端-服务端版本协商
66. 将第三方 API 的二进制流响应封装为带类型的反序列化，使每个消费方无需自行解析原始字节
67. 状态机 / 行为树 / FSM 模式
68. 聊天广告 / 垃圾信息过滤
69. 伪热重启：分布式滚动更新方案
70. 返回错误码时，记录完整调用栈和请求协议
71. 数据库备份和时间点恢复
72. 跨服世界聊天
73. 跨服公会/帮派信息展示
75. 底层数据包协议校验
76. 消息篡改检测
77. 负数加正数时的整数溢出
79. 误操作审计日志
80. 浮点数与定点数运算
81. 玩家上线但之前的场景已满
82. 客户端消息过滤
83. protobuf 字段大小超过阈值时告警
84. 进入游戏后立即断线
85. 非 tick 驱动的计时器（TimeMeter）
86. 粒度太细 → 调用层级太深 → 类太多
87. 同一功能维护两份状态是危险的
88. 简单的代码应该一眼看上去就明显正确
89. 玩家未认证就发送非登录消息 —— 处理随机/恶意数据包
90. 跨服状态下切换角色
91. 跨服重连时目标服务器已宕机
92. Protobuf 表字段作为集合类型
93. 服务端主动断开玩家连接
94. 跨服状态下接受队伍邀请
95. 单玩家数据包大小异常时告警
96. 跨服状态下聊天
97. 所有拒绝逻辑路径必须返回面向用户的错误信息（RPC 返回时）
98. 登录队列优先级：已有账号的玩家优先；新玩家引导至新服
99. 新活动上线常导致服务器崩溃 —— 活动设计应支持水平扩展
100. 底层错误日志基础设施
101. 检测单玩家在时间窗口内的异常数据包量
102. 流量高峰处理：活动峰值负载
103. 校验客户端到服务端消息中的字符串长度
104. 最大化场景系统与玩家系统之间的解耦
105. 服务器崩溃时玩家没有下线时间戳
106. 消息优先级队列：高负载时丢弃或延迟低优先级消息（不要求有序的），负载降低后再刷给客户端
107. 分级玩家数据（在线 vs 离线），参考海战项目
108. 检测 protobuf 和数据库字段中的超大数据
109. 快速问题定位：调用栈打印和日志
110. 不使用全局变量 —— 析构顺序不确定
111. 流量画像（例如英雄联盟一场比赛使用的带宽很少）
112. 服务端场景没有"线/频道"概念 —— 分线是客户端的显示约定
113. OOP 统一抽象 vs 算法专项优化：例如背包系统对可叠加和不可叠加物品一视同仁，导致不必要的遍历。为不可叠加路径做特殊处理以提高效率
114. 进度奖励领取状态不应以奖励 ID 为键 —— 策划更改奖励 ID 后领取数据会损坏
115. 50 万玩家同时跨服需要基于队列的准入
116. 所有节点快速重启
117. 函数应小且线性组合。可复用函数不应调用其他可复用函数 —— 那会混淆粒度。最小粒度应是复用单元
124. 代码注入：当开源库强制你继承或定义宏时，那就是注入 —— 优先使用直接调用 API
125. 每次 RPC 失败时记录完整请求协议和错误响应，便于调试
126. 数据分区：哪些数据可以清除、哪些不能（例如能否只清除活动任务数据而不影响主线任务？）
127. 场景切换期间如何处理玩家的在途消息？消息丢失风险
128. 游戏服务器之间的 RPC 调用（GS 到 GS）
129. （回顾性备注）背包和队伍系统没有将基础层和逻辑层分离
130. 功能遥测：追踪玩家实际使用了哪些功能（例如队伍跟随 —— 如果没人用就别再投入时间）
131. 优雅处理加载/保存失败
132. 告警 / 监控系统
133. 数据库访问限流 / 节流
134. 同步 vs 异步事件处理
135. 配置表只存 ID，不存指针
136. SLG 计时器重启后恢复
137. 如果模板变得太复杂，改用代码生成
138. 同一功能内若两个模块可以独立，就拆开。例如：掉落表现 vs 掉落状态——看似相关，实际可以完全解耦
139. 计时器重载（例如哀悼期间，所有计时器统一往后顺延）
140. 不要让同一个表字段在不同系统之间被共用
141. 某些逻辑操作必须是原子的。例如拍卖：当前出价 / 我的出价 / 一口价必须在同一个原子块内一起改。任何一步失败，所有数据都不能改
142. 进副本传送失败时，绝对不能把玩家留在虚空状态
143. 有些东西应该做成工具，而不是写进代码
144. 静态数据 ↔ 动态数据 的转换模式
145. 配置表应避免"一列多值"
146. 基础功能 vs 逻辑复用：把可复用逻辑抽成调用基础组件的工具函数，不要嵌进基础层里
147. 进程之间的内存数据迁移（数据未持久化到 DB）
148. 只有持有者本身才能修改自己的状态。不要让一个玩家的代码直接修改另一个玩家的状态
149. 服务器优雅关闭（扩展版）
150. 副本无敌模式：观察其他玩家的状态
151. NPC 战斗详情 / 副本战斗回放详情
152. 用于操作追踪的分布式链路追踪（UI + 后端）
153. 调用链越少 = bug 越少 = 理解越快。像缩进深度一样：能否一眼看出代码在做什么？能否立刻发现 bug？这是维护成本因子
154. 调用层次浅 → 逻辑追踪和 bug 定位更快
155. 代码应该一眼能读懂
156. Gate 异步并发登录场景
157. Gate 异步并发登录：如果旧 gate 的登出在新 gate 的登录之后才到达 centre，会不会导致登录失败？怎么处理？
158. 如何调试隐晦的代码路径
159. 用一句话总结一段代码，再看它和上下文逻辑是否吻合。如果不吻合，说明可能放错位置。例如：如果一段逻辑只控制显示/隐藏，应该挂在"视图变可见"的钩子上，而不是任意 return 路径里
160. 代码应该展示：在做什么 / 完整流程 / 执行顺序——这样问题才容易找。读不懂的代码大概率有 bug
161. 系统-开发者契约：开发者按规则用，读写结果就应该可预测。可预测保证确定性。不可预测的系统很难用
162. 反复回看自己的代码——能找出问题。借助 ChatGPT 辅助
163. 服务器应该 push 数据给客户端，而不是等客户端来拉——客户端不知道服务器啥时候完成场景切换
164. C++ 开发者应该尽量少用宏——预处理器只是文本替换，没有类型检查，宏 bug 极难追踪
165. 拍卖审核：如果所有客户端在 10:01 同时请求，瞬时负载尖峰。固定时刻的突发流量要专门设计
166. 专用网络线程接收消息：让场景 tick 在网络 I/O 进行时仍能继续，避免内核缓冲区满
167. 允许玩家更换登录区服
168. 一个字段 = 一个含义。不要在不同上下文中给同一字段赋不同语义（例如用 reward-recovery-count = -1 表示"不可找回"）。不同概念用不同字段，类似"一个函数只做一件事"
169. （回顾性备注）以前的代码调用链和回调太多——根本看不出整体流程
170. GUID 复用问题：移动一个物品 = 删除 + 新增 → 每次产生新 GUID。更好的做法是 swap 交换
171. 配置表新增行的热更支持
172. 系统之间尽量解耦——即使业务上相关，代码层面也要独立。复用是 OK 的
173. 每一次重构 / 抽象 / 多态都应该降低复杂度
174. （重复 #154）调用层次浅 → 调试更快
175. 只有真有用例时再用某种技巧——不要为了用模式而用模式
176. 上线时大数据量场景的处理
178. 前置条件 / Precondition 系统
179. 功能解锁 / 条件系统
180. 集中式刷新钩子：例如视图可见时统一刷新 UI 数据（不只是"返回"导航）。基于定时器的刷新是糟糕的（IO 打满 + 数据陈旧）
181. 技术债：调用链深 → bug 难追 → 复杂度增加 → bug 更多
182. 基础功能不能含扩展逻辑；扩展应该调用基础功能
183. 卡在当前逻辑时，退一步彻底换一个思路
184. 二维状态-条件表
185. 二维条件-功能校验表
186. 类不能有指针成员变量
187. 任何抽出来的字节流都应能通过模板直接反序列化为目标类型
187b. UE 风格的相关性同步：越近的物体同步越频繁。延展到登录排队：排在越前面，状态刷新频率越高。UE 还根据物体类型和重要性调整同步频率
188. 选方案前比较两种做法。例如迭代删除：复制后迭代 vs 收集后再删——后者更好（工作集更小）
188b. 客户端-服务器交互：拉优于推。让客户端发请求并控制时机，适应自己的运行环境。这给客户端按需取数据的灵活性
189. CPU 尖峰 / 抖动是潜在性能风险
190. 底层系统不应包含业务逻辑（例如：不要把发包条件塞进网络层）
191. 代码分层规范
192. Protobuf 字段长度校验
193. 不同 game node 上的玩家互发消息
194. 删除数据库某一行
195. 处理单玩家网络异常
196. 游戏中的暂停功能
197. 系统只在加新功能时改动；否则保持不变。其他系统不应影响我的系统
198. MMO 视角切换到队友 / 观战功能
199. 操作玩家的离线数据
200. 服务重启后的数据同步
201. 观战系统
202. 观战时间压缩 / 暂停技术
203. 道具使用中防重复点击：上一次响应未到时再次使用，提示"已在使用"
204. 脏标存储：只在数据真的变了时才持久化
205. 校验消息列表长度
206. 校验客户端发送的数据大小
207. 跨服时尝试性扣款（最终确认需跨服认证）
208. 一个游戏场景服上的玩家直接给另一个场景服上的玩家发消息
209. Golang 登录鉴权
210. 把外网数据导入内网（安全边界）
211. 把单玩家数据拷贝到内网
212. 各种服务器重启场景下的数据同步
213. 服务器优雅关闭（最终版）
214. 用开源限流器做登录排队
215. 任务类型字段必须区分：公会任务有自己的类型枚举，不和每日任务共享。每日任务由每日任务系统处理，不放进基础任务系统
216. 给服务器发信号转储所有线程堆栈 — ✅ 2026-05-12 第一版完成（仅信号处理线程）；后续工作见 #287
217. 玩家生涯：历史操作记录和事件
218. DB 层不应该有业务逻辑——只关心存储。（之前的错误：data_service 在创建角色）
~~219. 无状态微服务的就绪门~~ ✅ 已完成：DependencyGate 抽象在 node.h，Scene/Gate main.cpp 已接入
~~220. 迁移 PR + CI 全绿~~ ✅ 2026-05-10 完成：PR #11 已合并
~~221. 在真实 Linux staging 上跑 1k/2k/5k 压测档~~ ✅ 2026-05-10 工具链就绪：tools/scripts/deploy-staging.sh + 压测模板；2026-05-11 测得 gateway-only 底线
~~222. 把 login_auth_path_total 暴露给 Prometheus + Grafana~~ ✅ 2026-05-10 完成
223. WeChat / QQ provider 真实 OAuth 沙盒 e2e — 🟡 Runbook + 离线 mock 已就绪，阻塞在真 AppId/AppSecret
~~224. legacy-gate-login-enabled 特性开关~~ ✅ 2026-05-10 完成
225. CompleteAllMissions（GM 批量）vs OnMissionCompletion（正常完成）——看似相同，行为不同 — ✅ 2026-05-12：mission.cpp / mission.h 已加差异注释
280. 下线没存储完成时玩家又登录怎么办 — ✅ 2026-05-14：三层防御已落地——同节点 reconnect 已被 EnterScene 撤销 UnregisterPlayer 标记 + 跨节点 reconnect 已被 player_locator 30s lease 阻挡 + save 耗时 > 30s 的极端窗口由 HandlePlayerAsyncSaved 输出 LOG_WARN 让运维可观测。新增 proto 字段 `UnregisterPlayer.logout_initiated_ms` 记录 save 发起时间,新增 API `PlayerLifecycleSystem::IsSaveInFlight(playerId)` 供上层查询
281. P0 收尾(2026-05-14):
    - **#70/#125 错误码统一 hook** — `error_handling.h` 加 `LogErrorContextAndReturn(tag, code, request)`;`SendErrorToClient` / `game_channel.cpp::HandleResponseMessage`(RPC_ERROR 收) / `SendErrorResponse` 都接通了"错误码 + proto 类型 + 请求 ShortDebugString + 堆栈"统一日志
    - **#76 消息篡改 HMAC(第一片)** — `GateTokenPayload.hmac_session_key = 4` 字段 + Go login 端 `crypto/rand` 生成 32 字节 session key;后续工作(gate intake / wire tag / verify / metric)详见 `docs/design/hmac-message-signing.md`
    - **#97 RPC 错误统一 reason** — `return_define.h` 5 个 macros 都加了 `LOG_WARN` 带 `__FUNCTION__` / `__FILE__` / `__LINE__` / code,杜绝静默吞错
    - **#204/#226 proto-compare 驱动 dirty-save** — ✅ 2026-06-03 全套接通: 第一片 (2026-05-14) `cpp/libs/engine/core/utils/proto/proto_dirty_compare.h` 落 `dirty_save::IsEqual()` / `ShouldPersist()`;slice A/B (~2026-05-17) 落 `PlayerLastPersistedSnapshotComp` + `SavePlayerToRedis` 入口 IsEqual fast-path + `HandlePlayerAsyncSaved` 里 `snap.Replace(message)`,probe 顺序保护(R2 fix)防 STRESS_TEST_PROBE 模式静默失效;slice C (2026-06-03) 落 `dirty_save_stats.h` 两个 atomic 计数器 + RedisSystem 30s timer 输出 `[DirtySave] total=X skipped=Y skip_pct=Z%` LOG_INFO,`stress_summarize.ps1` 加 section 2bb 解析。剩 slice D 等 Round 17 跑出实测跳过率(预估 30%-70%,>30% 才算正常工作)。详见 `docs/design/proto-compare-dirty-save.md`。
286. 基于消息 ID 的断线重连续传机制。客户端与服务端为每条业务消息分配单调递增的序列号（message ID）。连接断开重连后，客户端上报本地最后已确认收到的消息 ID，服务端从该 ID 之后的消息开始补发，从而实现"断点续传"式恢复，避免重复推送也避免消息丢失。设计要点：(1) 服务端每会话维护有界环形缓冲（按消息 ID 索引），保留最近 N 条已发出但未必被客户端处理完的消息；超出窗口的消息按业务策略丢弃或降级为"全量拉取"。(2) 客户端定期或按阈值上报已处理的最大消息 ID，服务端据此推进缓冲区低水位、释放内存。(3) 重连请求中携带 `last_seen_msg_id`；服务端比对缓冲区：命中则补发增量，未命中（缓冲区已滚出）则触发全量状态同步并清空客户端缓存。(4) 即便补发与新推送在网络层短暂重叠，客户端也能凭消息 ID 去重。(5) 与现有重连窗口共存：enter_gs_type=3 (RECONNECT, 30s 窗口) 沿用不变；本机制是在重连成功后用于"消息流"层面恢复，而不是会话层面。待补充：消息 ID 命名空间（全局 vs 按会话）、缓冲区大小与内存上限的压测数据、与 Kafka `gate-{gateId}` 顺序保证的衔接。
287. #216 跟进：真正"所有线程"的堆栈 dump。2026-05-12 完成的 #216 第一版只 dump 信号处理线程的栈，加上进程线程总数。要做到名副其实的"打印所有线程堆栈"，还需要：Linux 通过 `pthread_kill(tid, SIGRTMIN+x)` 给每个线程广播一个专用实时信号，各线程在自己的 handler 里抓 `boost::stacktrace` 写到共享缓冲区，主线程收齐后串成一份报告；Windows 用 `OpenThread + SuspendThread + GetThreadContext + StackWalk64`，需要 dbghelp.lib 和符号路径，Windows 主要用于开发机，可以接受相对简陋的实现。风险：在生产挂起所有线程时间过长会让 watchdog/etcd lease 觉得节点死了——控制总耗时 < 200ms，或者在已知卡死时再触发。落地点：`cpp/libs/engine/core/utils/debug/stacktrace_system.h` 已经有第一版的 `DumpProcessStackTraceOnSignal`，扩展那个函数即可。触发 signal 仍走 SIGUSR1（Linux）/ SIGBREAK（Windows）。
288. P1 收尾(2026-05-14)——7 条 P1 一次性走完:
    - **#273 构建版本归档** ✅ 完成 — 新增 `cpp/libs/engine/core/build_info/build_info.h`(`__DATE__`/`__TIME__` + 可注入的 `BUILD_GIT_SHA`/`BUILD_BRANCH` 宏);`node.cpp::Initialize` 启动时打印 banner。
    - **#105 崩溃 logout_time** ✅ 完成 — 在 `node.cpp` 匿名命名空间加 `HandleFatalSignal` + `InstallFatalSignalHandlerOnce`,捕获 SIGSEGV/SIGABRT/SIGFPE/SIGILL,写一份带 wall-clock 毫秒 + 线程总数 + 堆栈的 dump,然后 `SIG_DFL` + `raise` 让 OS 完成 core dump。重入保护用 atomic flag。
    - **#236 非法协议计数+踢** ✅ 完成 — 新增 `cpp/libs/engine/core/message_limiter/illegal_packet_counter.h`(`RegisterAndShouldKill` / `Reset` / `ThresholdFromEnv`);`SessionInfo` 新增 `illegalPacketCount` 字段;`CheckMessageLimit` rate-limit 失败时累计,达 50(env `GATE_ILLEGAL_PACKET_THRESHOLD` 可调)后 `forceClose`。
    - **#68 聊天敏感词(第一片)** ✅ — 新增 `cpp/libs/engine/core/text/sensitive_word_filter.h`(`Load` / `Contains` / `Redact`);chat 业务链尚未存在,接入待 slice C。完整 slice 计划见 `docs/design/chat-sensitive-word-filter.md`。
    - **#250 错误聚合上报(第一片)** ✅ — 新增 `cpp/libs/engine/core/error_reporter/error_reporter.h`(`Buffer::Record/Drain/Snapshot` + 1024-event ring,drop-oldest);本地原语就绪,中央上报通道选型 / HTTP push 待 slice C。完整 slice 计划见 `docs/design/error-reporting.md`。
    - **#152 分布式链路追踪(第一片)** ✅ — 新增 `cpp/libs/engine/core/tracing/trace_context.h`(W3C 兼容的 128-bit TraceId + 64-bit SpanId + traceparent 解析/序列化 + `NewRoot`/`ChildSpan`);log 关联 / gRPC 拦截器 / Kafka header 传播 / OTel 后端选型待 slice A-F。完整 slice 计划见 `docs/design/distributed-tracing.md`。
    - **#207 跨服货币扣款认证** ✅ 设计文档 — 实现阻塞在 #48 跨服重连 + #208 跨场景消息;设计文档把两阶段提交流程、Kafka topic 布局、failure-mode 矩阵都写清楚,见 `docs/design/cross-server-currency-auth.md`。
    - **#204/#226 slice A(snapshot retention 组件)** ✅ — 新增 `cpp/libs/services/scene/player/comp/last_persisted_snapshot_comp.h`(`PlayerLastPersistedSnapshotComp { snapshot, saved_at_ms, Replace, HasSnapshot }`);SavePlayerToRedis fast-path 接入和 Kafka 路径协同待 slice B。
289. Slice A 收尾(2026-05-15)——5 个 slice 一次性推进:
    - **#250 slice A(接现有错误点位)** ✅ — `SendErrorToClient` / `game_channel.cpp::HandleResponseMessage` RPC_ERROR 分支 / `SendErrorResponse` / `client_message_processor.cpp::CheckMessageLimit`(#236 非法包计数)四处都接通了 `error_reporter::Record(code, tag, message)`。`HandleFatalSignal`(#105)**故意没接** — 致命信号路径是 async-signal-unsafe,在那里调 mutex+deque push 风险大,设计文档里写明这是 trade-off。
    - **#152 slice A(TLS trace 上下文 + 日志关联)** ✅ — 新增 `cpp/libs/engine/thread_context/trace_context_tls.{h,cpp}` 提供 `tlsTrace` TLS slot + `ScopedSpan` RAII 子 span + `TLOG_INFO/WARN/ERROR/DEBUG` 宏(在 LOG_ 输出前自动加 `[trace=xxxxxxxx]` 8 字符前缀,grep-friendly)。muduo Logging 没动。RPC entry 自动塞 traceparent / 出 traceparent 待 slice C。
    - **#204/#226 slice B(SavePlayerToRedis fast-path)** ✅ — `SavePlayerToRedis` 入口加了 `dirty_save::IsEqual(*message, *snap->snapshot)` 跳过逻辑;`HandlePlayerAsyncSaved` 成功路径里 `snap.Replace(message)` 更新快照。第一存(无 snapshot)和实体被 Destroy 的情况都正确处理。Kafka DBTask 路径同步跳过尚未做(slice C),目前 fast-path 跳过整个 SavePlayerToRedis 函数 → Kafka 也跳过 → 安全但保守。
    - **#68 slice A+B(词表 + 单例 + reload swap)** ✅ — 新增 `cpp/libs/engine/core/text/sensitive_word_filter_singleton.h`,`sensitive_word_filter::Singleton::{Init, Reload, Snapshot, Contains, Redact, Size}`。源码改成**文件路径驱动**(env `GATE_SENSITIVE_WORDS_PATH` 或 `etc/sensitive_words.txt`)而非 Excel 表 — 目的是和 #102 工作流的 generated/table dirty 文件解耦,迁移到 Excel-driven 是 loader 替换,swap 机制保持不变。Reload 用 atomic shared_ptr swap,在飞 scan 不会被打断。
    - **#76 slice A(gate intake placeholder)** ⚠️ 部分 — `SessionInfo` 加了 `std::string hmacSessionKey` 字段位置;实际从 `GateTokenPayload.hmac_session_key` 取值的代码没接 — 需要 proto codegen 重生成 `cpp/generated/proto/common/base/*.pb.h` 才能取该字段,而 codegen 会和工作树里 #102 流程的 generated/proto dirty 文件冲突。等 #102 commit 后再做,设计文档 hmac-message-signing.md 已记录这个阻塞。
290. Slice C-mini + slice D 收尾(2026-05-15):
    - **#250 slice B(Prometheus exporter)** ⚠️ 降级合并 — cpp 侧没有 prometheus 库依赖,加它是 L 级 cmake/third_party 改动(会拽到 dirty 工作树),不在本轮范围。改成"事件 + 计数同时写入 dump 文件"的 JSONL header line — 三个计数(total/dropped/current)在每次 dump 的文件头里,等以后 cpp prometheus 集成那天再读。
    - **#250 slice D(SIGUSR2 dump-to-file)** ✅ — `error_reporter.h` 加 `DumpSnapshotToFile(path)` / `DumpSnapshotToDefaultPath()`(JSONL 格式,转义 `"\bfnrt + \uXXXX` 控制字符);`node.cpp` 加 Linux 专用 `HandleErrorReporterDumpSignal` + `InstallErrorReporterDumpHandlerOnce`,SIGUSR2 触发写 `logs/error_reporter_dump_<yyyymmdd_HHMMSS>.jsonl`。Windows 无 SIGUSR2,Ctrl+Break(SIGBREAK)同时触发 stack dump + error_reporter dump(在 `HandleDiagnosticSignal` 里附带)。
    - **#152 slice C-mini(RPC entry 自动 install trace)** ✅ — `game_channel.cpp::ProcessMessage`(所有 RPC 处理器的统一入口)在最开头 `tracing::tlsTrace = tracing::NewRoot()`,这样每个 RPC 处理过程里所有 `TLOG_*` 日志都带同一个 trace_id。跨进程 trace 传播(incoming traceparent 解析 / outgoing 写入)等 slice C/D。这一步把"本进程内 trace 一致性"打通了,grep `[trace=xxxxxxxx]` 能拉出一个 RPC 链上所有日志。
291. #76 slice A 收尾(2026-05-16)——#102 已 commit,codegen 安全跑通:
    - **codegen** 已跑(`proto-gen-run`),衍生物干净:`cpp/generated/proto/common/base/message.pb.{h,cc}` 加 `GateTokenPayload::hmac_session_key()` 访问器;`go/proto/common/base/message.pb.go` 加 `HmacSessionKey []byte` 字段;同时补齐之前遗漏的 `go/proto/common/component/player_comp.pb.go` 的 `UnregisterPlayer.logout_initiated_ms`(#280 衍生)+ `generated/proto/{_unified,db,login}/` 三套镜像同步。
    - **Go 端真正赋值** ✅ — `go/login/internal/logic/pkg/loginqueue/gatetoken.go`:`crypto/rand.Read` 生成 32 字节 session key,直接赋给 `payload.HmacSessionKey`(撤掉之前的 placeholder TODO 注释)。`go vet` exit=0 验证。
    - **gate 侧真正 intake** ✅ — `cpp/nodes/gate/handler/rpc/client_message_processor.cpp::HandleClientTokenVerify` 在 expiry 检查通过、`session.verified = true` 之前:`session.hmacSessionKey.assign(payload.hmac_session_key())` + `IllegalPacketCounter::Reset(session.illegalPacketCount)`。空 key 落到空 `std::string` → gate 走 adler32-only 回退,**完全向后兼容**。
    - **message_id 138 (LoginPreGateQueryQueueStatus)** ✅ — 已在你的 `708d54507` commit 里随 #102 提交,本轮 codegen 跑完后**没有**再变动 `proto/message_id.txt`,确认无需我再做。
    - **剩余的 #76 slice B+C+D+E**(wire-format 加 `hmac_tag` 字段、客户端 SDK 配套、gate 端验签、`gate_hmac_mismatch_total` 监控)按 `docs/design/hmac-message-signing.md` 推进 — 这些每条都是独立工作,不阻塞当前服务器跑。
292. 跨服 / 回档 / 合服 现状盘点 + 差距修复方案(2026-05-17):
    - **目标**: 你说"继续做跨服回档合服",我盘点后**没有从零设计**,因为现有基础设施做得比预想完整(`tools/merge_zone/` 已 538 行,`rollback_logic.go` 已 394 行,`zone_data_rollback.md` / `single_player_rollback.md` 已写完)。我转而出"差距分析 + 修复方案"。
    - **现状盘点** ✅ `docs/design/cross-server-rollback-merge-audit.md` — 已盘清:跨服路由(Data Service `RemapHomeZoneForMerge`)、单玩家回档(`RollbackPlayer`)、整 zone 回档(`RollbackZone` 两阶段含孤儿清理)、合服工具(`tools/merge_zone/` 5 步流程 + `dev_tools.ps1 merge-zone` 入口)。**真实差距**列了 12 条按 P0/P1/P2/P3 排序。
    - **跨服回档差距修复** ✅ `docs/design/cross-server-rollback-gap-fixes.md` — 4 个真正的差距:P0-E(MySQL CronJob 备份模板,K8s YAML 草稿)、P1-B(跨服节点崩溃状态回滚 — 推荐扩展 `transaction_log` 加更多 op type + replay 机制 + 物品复制风险三条)、P2-A(跨 zone `RollbackPlayer` GM 工具壳)、P2-C/D(Kafka offset 重置 + `k8s-zone-rollback` 一键脚本)。每条带 slice 拆分。
    - **合服差距修复** ✅ `docs/design/server-merge-gap-fixes.md` — 5 个真实差距:P0-G(玩家昵称冲突 — 推荐 G2 强制改名方案,但**不能新增第 5 种 enter_gs_type**,改用 `force_rename_required` 字段 + 客户端检查)、P0-J(资源全量审计 — 邮件 / 好友 / 拍卖 / 聊天 / 公会申请等是否完整迁移)、P1-I(merge-zone-runbook + checklist)、P2-K(不一致检测脚本)、P3-H(玩家通知)。
    - **本轮不做的事**(诚实标注阻塞): K8s CronJob YAML 实文件(待 ops namespace/secret 命名约定)、`transaction_log` 扩展新 op type(待和后端策划过 op 列表)、`dev_tools.ps1` 加新命令(没法本地跑 K8s 测试)、`PlayerStatusComp` 加 `force_rename_required` 字段(等下次干净 commit 窗口跑 codegen)、客户端 UI 改动(不在我可动范围)、`audit_resources.go` 实现(需先调研 proto/ 资源清单)。
293. Java 版玩家持久收件箱 v1（GM 处置域）收尾（2026-10-19 登记；Java 仓 `D:\luyuan\xuanming-server-mmo`〔2026-12-08 更正：即 `luyuan-java/xuanming-server-mmo` 的本机检出（AGENTS §9 按 GitHub 地址定位，不写死盘符）〕，全部在工作区未提交、PARITY 收件箱行（第 171 行）与本仓 PROGRESS 都还没改；依据设计 `docs/design/player-inbox-service.md` §12、交接 §6.4、PARITY 收件箱行 12 条「Java 落码须对齐」）:
    - **已核对** ✅ 契约不用再同步：game-proto 的收件箱 proto（Ack `scene_node_id = 6`、审计 10–15、FORCE_VOID、VoidMode / force_verdict）与 tip 段已与本仓工作区逐字一致（cea4d88 进库）。
    - **已写、game-inbox 模块编译通过（未写测试、未跑测试）** ✅ game-player-store：`player_state.inbox_ledger = 10` 与共享只读规则 `InboxLedgerRules`（环容量 32 唯一常量）；game-api：`PlayerInboxService` / `SceneInboxService`、group inbox / scene-inbox、`SceneNodeInfo.inbox_consumer_enabled = 11`；game-discovery：`RedisKeys.inboxMaintenanceLeader()`；新模块 game-inbox：mix64 分片、围栏（R = 玩家表 owner_epoch）、入箱（锁内判重先于满箱、ATTACH_DEBT 启动即拒）、Fetch / Ack、VoidItem 普通与 FORCE_MISMATCH 四条件证明、对账（步长 4、16 轮、截断计数、分片 tally、空洞谓词）、提醒退避（30s–30min、node_missing 1 小时落定）、Redis 领导锁、写前门禁（读线上 scene 节点的消费开关）、运维 HTTP `/admin/inbox/players/...`（独立令牌 `GAME_INBOX_ADMIN_TOKEN`）。
    - **已写、未编译** ⚠️ game-scene：`inbox/` 下 InboxRules / InboxLedger / PlayerInboxRuntime / InboxConsumers（只有封锁 / 解封执行器）/ DubboInboxTransport / InboxService（判定顺序、回包闸不过丢副本重拉、Ack InvalidParameter 停用、离场补发、停用域 STALE 不重试）/ SceneInboxProvider；`world/InboxHooks`；ScenePlayer、SceneWorld（新构造重载 + 四个挂点）、PlayerBattleService.clearFreeze、SceneNodeProperties.InboxSettings、SceneRpcServer.export 重载。
    - **剩下的**: (1) SceneNode 装配（建 InboxService、每秒 tick、导出 SceneInboxProvider、目录发布消费开关、加载时校验账本、停服关 transport）与 game-scene application.yaml 的 `inbox:` 段（consumer-enabled: false）；(2) game-data RestoreBuilder 回档保留现档 inbox_ledger（同 blocked_types）+ 用例；(3) 守卫测试登记：NamespaceLiteralGuardTest 的 CODE_IDENTITY（"game-inbox-scene"、"game-scene-inbox"）与 GOLDEN_JDBC_URLS（game-inbox），加进 start-slice 时改 LocalSliceOrderTest / SliceScriptsTest 的进程数；(4) 测试：分片金样（与 Go `TestRowShard` 同值）、围栏 / Ack / 作废 / 证明 / 注册表 / 退避单测、H2 存储用例、scene 状态机用例；(5) 文档：Java `docs/porting/data-ops-spec.md` 欠款段改走收件箱（D13）、architecture.md 模块表、PARITY 第 171 行；(6) 按 Java AGENTS `./mvnw -B clean install` 跑全量测试（本机当时没有 MySQL / Redis / Docker，真库集成没跑）。
    - 详细交接见同组会话笔记 `java-inbox-progress-20261019.md`。
294. **TODO（C++26 正式发布且 Windows/Linux 工具链齐备后）**（2026-11-21 登记）：
    - [ ] **可空借用迁移到 `std::optional<T&>`（P2988R12）**：C++23 及以前不支持引用类型的 `std::optional`，当前统一写 `std::optional<std::reference_wrapper<T>>`。待 Windows（MSVC）与 Linux（GCC / libstdc++）正式工具链均支持 C++26 `std::optional<T&>` 后，将可空借用成员/返回值逐步替换为 `std::optional<T&>`，并同步更新 `docs/rules/engineering-principles.md`、`docs/rules/cpp-runtime-and-build.md` 与 `tools/scripts/tests/test_cpp_no_raw_pointer_member.py` 说明。
    - [ ] **`std::string + std::string_view` 直接拼接**：待双端工具链支持 C++26（P2591R5）后，简化当前为拼接临时包一层的 `std::string(...)`（背景见 `docs/rules/cpp-runtime-and-build.md`）。
    - [ ] **重写现有 C++ 协程写法并迁移到 C++26 标准 `std::execution`（P2300 / P3552 `std::execution::task` / P3149 `counting_scope`）**：（2026-12-23 已先完成中间步：全仓移除 Boost.Cobalt，迁为纯 header-only `boost::asio::awaitable<T>` 并统一收口为 `loop_async::Task<T>` 别名，同步移除了 Cobalt 源码编译项及 Dockerfile 接线）待 Windows（MSVC）与 Linux（GCC / libstdc++）正式工具链齐备后，将当前基于 Boost.Asio `awaitable` 的协程底座与业务协程调用点统一按 C++26 标准写法重写：
      - 底座（`cpp/libs/engine/core/async/loop_task_scope.{h,cpp}`、`coroutine_callback.h`、`cpp/libs/services/scene/core/system/scene_task_scope.{h,cpp}`）：切换 `loop_async::Task<T>` 到 `std::execution::task<T>`，用 muduo `EventLoop` 自定义 Scheduler（保留 `queueInLoop` 投递与 `tracing::ScopedSpan` 恢复）取代 `SceneExecutor`/Asio `execution_context`；用 `std::execution::counting_scope`（`spawn` / `request_stop` / `close`）取代手工维护 `asio::cancellation_signal` 集合；将 `loop_async::AwaitCallback` 改为返回标准 Sender，取消走 `set_stopped` 通道，不再为表达本地停止在外层套 `std::optional<T>`。
      - 业务协程与测试（`etcd_service`、`player_team`、`player_battle`、`player_lifecycle`、`player_scene`、`player_store_client`、`role_admission_system`、`battle_node`、`pve_llm_director`、`scene_node_service`、`id_segment_transport` 及配套单测）：移除 `boost/asio/awaitable.hpp` / `this_coro::cancellation_state` 及每步 `co_await` 后重复的 `!result` + 取消检查样板，无依赖异步步骤按需改用 `std::execution::when_all` 组合；跨 `co_await` 仍保留值语义身份复核（`valid` / `IsSamePlayer` / `try_get`）与“本地停止 vs 远端写入终态”区分。
      - 清理与文档：同步更新 `docs/rules/engineering-principles.md` §11.7 与 `docs/design/scene-node-threading-model.md`（完整工具链探针与回归清单见 `docs/design/team-system.md`「C++ 协程工具链核实与标准 task 迁移」）。
295. **TODO（新地图交付、负责人说开始后再做）客户端整图加载**（2026-11-26 登记）：
    - [ ] 客户端换场景改为目标图整张加载完再切，删掉按视野分片（九宫格）的加载。负责人 2026-11-10 定等新地图做完再改，在此之前客户端不动。
    - [ ] 方案全文在客户端仓 `Docs/QdaoMapDeliveries20261102.md` 末节「整图加载方案」（出图规格、加载流程、删除清单、预算守护、跨仓影响）。文中「9 图 15 套」等数字是 11-11 的盘点，开工时按当时的 catalog 重新核对；先确认每套外观单边 ≤4096，新主城、八仙岛、东海渔村按 sceneId 1/2/3 交付。
    - [ ] 协议不变，两版服务器只跟导航数据：本仓 `tools/navmesh_baker/sync_festival_maps.py` 换成新交接文件的 SHA 与计数，按新 walkmask 重烘 `data/scene_nav_bin/current_maps`；Java 仓按同一批 walkmask 更新 `config-data/navmesh/current_maps`。
296. **TODO（上线前，由负责人 / 法务 / 运维办）官方通行证上线前待办**（2026-11-27 登记；代码都已写完，设计见 `docs/design/official-passport-registration.md` §3.6~§3.10，部署见 `deploy/k8s/passport/README.md`）：
    - [ ] **手机回调改名（等安卓包名 / iOS Bundle ID 定）**：现在是 `xuanming://passport/callback`。RFC 8252 §7.1 要求用反向域名形式（如 `com.<公司>.<游戏>:/passport/callback`），只为不和别的 App 撞名，与安全无关。包名定了之后同批改客户端 `ClientSettings.DefaultMobilePassportRedirectUri`、`deploy/passport/init_data.json` 的 `redirectUris` 与 `tools/scripts/tests/passport_k8s_contract.tests.ps1`（设计稿 §3.8 第 3 条）。
    - [ ] **《用户协议》《隐私政策》正文与地址（法务出）**：出正式包时传给客户端仓 `tools/build_client.ps1 -TermsUrl … -PrivacyUrl …`，部署通行证时传给 `deploy/k8s/passport/render-init-data.ps1`；以后协议改版，把客户端 `PrivacyConsent.CurrentVersion` 加一（设计稿 §3.9）。
    - [ ] **域名与证书**：填 `deploy/k8s/passport/public-entry.yaml` 两个 Ingress 的 `ingressClassName`、域名与证书 Secret，`networkpolicy.yaml` 的 Ingress 控制器 namespace；客户端正式包传 `-GatewayUrl … -PassportOrigin …`。
    - [ ] **发码通道与行为验证码**：Casdoor 后台给 `app-xuanming-game` 挂邮件（或短信）发码通道，图片验证码换成行为验证码（规则保持 `Always`）；供应商密钥不进仓库。
    - [ ] **README「上线前还要人办的」其余各项**：静态资源自托管（`staticBaseUrl`）、要多副本先配 `redisEndpoint`、库备份加密（`cert` 表里有签名私钥）。
    - [ ] **预发环境走一遍**：按 README 第 7 步走注册、登录、找回密码、桌面 / 安卓 / iOS 各一次「官方账号登录」（安卓多试几台国产机与自带浏览器）、改密后被踢下线、授权地址加 `&prompt=none` 回 403；页面缺接口就补进白名单与契约测试。
    - [ ] **验证（交 Gemini）**：按 `docs/handoff/passport-hardening-handoff-20261126.md` 跑生成、编译、单测、契约测试与冒烟；红了保留首错交回 Claude。
    - [ ] **Java 版服务端**：通行证渠道、注销删通行证用户、登录 / 刷新 / 重新认证前的核对与踢线、通行证回调入口，全部只在 Java 仓 `PARITY.md`「2026-11-26 官方通行证」条目登记待做，未写代码；客户端与部署清单两版共用。
297. **TODO（Java 版）主分支 CI 修绿这一路留给 Java 的事**（2026-12-11 登记；负责人定「java 留到 todo」，经过见 `docs/design/smoke-only-defect-gates.md` 第 7 节 A）：
    - [ ] **protobuf 生成物漂移门禁的 Java 一侧**：本仓的门禁（`tools/proto_generator/protogen/internal/protobindingdrift`）只比 Go 与 C++ 的绑定；`generated/code/proto/java`、`java/config_node` 里的表绑定与 Java 版服务端的绑定没人比。照同一思路（protoc 编出描述符集，与生成物内嵌的描述符逐个比对）在 Java 仓加一道。
    - [x] **nacos 镜像固定版本**（2026-12-25 完成：钉到 `v2.5.2` 与摘要，和 Java 用的 `nacos-client` 2.5.1 同一条线；`infra_image_pin_contract.tests.ps1` 加一条，核对本机 compose 的每个镜像都钉到摘要；没起容器验过）：`deploy/docker-compose.yml` 的 `nacos/nacos-server` 原来是 `latest`，它只给 Java 的 `nacos` profile 做 Dubbo 注册中心（`docs/design/infra-reconnect-overview.md`），start_game 不起它。按 Java 版实际用的 Nacos 客户端版本钉住；上游最新发行版是 3.3.1，3.x 与 2.x 的鉴权与端口默认值不同，不要直接钉 latest 当下解析到的那一版。
    - [ ] **官方通行证回调密钥不粘滞**：本仓部署脚本 12-11 补上了「没设 `MMORPG_GATEWAY_PASSPORT_WEBHOOK_SECRET` 就删残留的 Secret `gateway-passport-webhook`」。Java 版做通行证回调入口时（见上面第 296 条最后一项）部署侧照这个口径：关掉的入口不留凭据。
298. **TODO（Java 版）故障演练两轮留给 Java 的事**（2026-12-11 登记；负责人定「java 留到 todo」，经过见 `docs/design/smoke-only-defect-gates.md` 第 7 节 C）：
    - [ ] **只杀网关时清理窗口太长**：核对 Java 版定位服务在「等持有者释放」时的重试节拍。按本仓第二轮的做法改：离场一方在应答里给建议的重试间隔（已等多久就再等多久，钳在 2~30 秒）；调用方按间隔排重试，并在信任边界上钳住；批处理期间的续期不能覆盖已经排好的截止。见本仓 `docs/design/location-release-binding.md` §19.8「第二轮」。
    - [ ] **死实例被反复选中**：Java 版匹配选点的节点熔断按连续次数递增，封顶 300 秒；预检确认登记地址上已是另一个实例时，本副本不再选它。见本仓 `docs/design/battle-instance-loss-early-abort.md` 第 9 节末尾。
    - [ ] **演练**：Java 版的本机演练对照本仓三个场景补齐。要确定地卡住「建房中」，Java 版战斗服按同一安全边界加故障点：只在开发 / 测试运行模式生效、启动时读一次、认不出的名字不开。
    - 对账登记在 Java 仓 `PARITY.md`「2026-12-11 故障演练三个场景」与「2026-12-11 故障演练第二轮」两条。
299. **TODO（Java 版）常驻进程不建表、只读查表限时、收件箱不做启动整表核对**（2026-12-11 登记，同日补全模块清单并加上收件箱一项；负责人定「java 留到 todo」，经过见 `docs/design/xuanming-port-decisions-20260910.md`「D-14 修订(2026-12-11)」与 `docs/design/player-inbox-service.md` §4.2 的 2026-12-11 修订）：
    - [ ] **建表移出常驻启动**：Java 版下列常驻进程启动时仍执行 `PbMysql#syncAll` 或 `ensureSchema()`（建表、只扩不缩地改表、补索引）。按本仓 D-14 改：DDL 只由一次性的迁移入口执行（Java 惯用方式即可，例如独立命令或 Job），常驻进程只读核对表结构，不一致就拒启并给出补救命令。
      - data：`DataConfiguration` → `OpsTables.sync`。
      - friend：`FriendConfiguration` 里的 `syncAll`。
      - guild：`GuildConfiguration` → `GuildTables.sync`；`ActivityConfiguration` → `ActivityTables.sync`；`GuildWarStore`、`GuildJianghuGrudgeService` 的 `ensureSchema()`（`CREATE TABLE IF NOT EXISTS`）。
      - inbox：`InboxConfiguration` → `InboxTables.sync`。
      - mail：`MailConfiguration` → `MailTables.sync`。
      - match：`MatchFeatureConfiguration` 里 `MatchFeatureTables` / `MatchRatingTables` 的同步；`GlobalMatchStore` 构造时的 `syncAll`；`RatingConfiguration` → `BattleCompletionStore.sync`。`GlobalMatchStore` 的 `skipSchemaSync` 只给 H2 单测用，生产构造恒同步，不是开关；`RatingRankOutbox.ensureRankRemovalTable` 只有 H2 单测调用，不在启动路径上。
      - rank：`RankConfiguration` → `RankTables.sync`。
      - team：`TeamConfiguration` → `TeamTables.sync`。
      - trade：`TradeConfiguration` → `TradeTables.sync`。
    - [ ] **只读核对限时**：常驻进程的只读核对整体限时，口径同本仓（30 秒，与 match 启动查表同值；迁移入口不限时）。
    - [ ] **收件箱删掉启动整表核对**：`InboxTables.sync` 里的 `checkRowShards`（`SELECT DISTINCT shard, player_id` 扫整表）照本仓 2026-12-11 的做法删掉，`InboxSql.checkRowShard` 读出断言保留。同一处的 `checkOwnerOriginals` 是无索引条件加 `LIMIT 1`，库里没有坏行时要读完整张条目表，同属启动代价随数据量增长，按同一口径评估。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md`「2026-12-11 常驻进程不建表、只读查表限时」与「2026-12-11 收件箱删掉启动整表核对；补全常驻建表待办的模块清单」两条。
- **配置表文字改为客户端按 ID 查表：Java 版与 Python 版对齐**（C++ 仓 2026-12-11 已做，规则见 [localization-ui-text-system.md](../design/localization-ui-text-system.md) 第九节）
    - [ ] **Java**：同步协议后，`SeasonService`、`AfkPassService`、`SkillCraftService`、`EquipmentCraftService`、`EquipmentDisplay`、`SpiritShopService`、`TrialJournalService` 等不再写已删除的文字字段；补写 `attribute_id`、`socket_config_id`、`crafter_title_id`、`proxy_master_player_id`、`proxy_master_title_id`；灵宠名只发自定义名并拦 `@@i18n:` 前缀；求购单的宗师署名只看 `crafter_player_id`。2026-12-13 又删了 `SeasonWeeklyAffixView` 的 `name`、`description`、`strategy_tip` 与 `SupportSkillPreview.scope`：`SeasonService` 的周词缀和 `game-battle-engine` 的 `SupportEffectRules` 不再写它们。
    - [x] **Python**：已改完（2026-12-25 逐处核过：场景、战斗、帮会、匹配、交易里读配置表文字的地方，只剩开服校验判空和 `@@i18n:` 令牌）。没跑 pytest。
- **go/match 与帮会、交易服不再下发中文展示文字：Java 版对齐**（C++ 仓 2026-12-09～12-18 已做，规则与清单见 [localization-ui-text-system.md](../design/localization-ui-text-system.md) 第八节 8.1、8.11）
    - [ ] **Java `game-match`**：赛季名（`RankedStore`、`TournamentStore`）、残局称谓（`TacticalPuzzleSpecValidator`）、名局录标签（`TournamentRules`）不再下发文字，只发码；排位预设与奖励档位视图只发行 ID；兜底名「参战道友」「观战道友」「道友<ID>」改发空串（`SpectateChatService`、`TournamentSpectateCheerHub`、`JianghuDuelService`、`JianghuDuelStore`、`MatchFeatureConfiguration`），恩怨录空名不覆盖已知名字、缺名不播世界公告；领奖邮件发 `@@i18n:tbl:TournamentReward:<档位>:mail_title|mail_body` 令牌，表里缺字拒绝启动。
    - [ ] **Java 喝彩与观战**：喝彩的人气、冷却与近期队列搬进 Redis 各副本共用（键与 Lua 见第八节 8.5）；本局参战者不能发喝彩；观战房间事实每副本缓存 2 秒。
    - [ ] **Java `game-guild` 与交易**：帮战兜底名改空串（`GuildWarService`）、大事记补帮会号与名单、约战捷报改下发约战本身、灵脉名只发号、无主灵脉守方改成守卫副本模板里的怪物；帮会捐献、商店、活动、里程碑奖励预览、求购单技能名与卷轴名、市场标题、商城 SKU 标题都只发 ID 或发放内容。
    - 改客户端可见协议，客户端已改。对账登记在 Java 仓 `PARITY.md`「2026-12-18 go/match 与帮会、交易服不再下发中文展示文字」。
- **上一局的票在每个要空票的入口当场释放：Java 版对齐**（C++ 仓 2026-12-13 已做，设计见 [cross-zone-matchmaking.md](../design/cross-zone-matchmaking.md) 文末「2026-12-13：建房成功就关整队单，上一局的票当场释放」）
    - [ ] **Java**：`GlobalMatchService.releaseIfEnded` 只在入队、查排队状态和后台轮询三处调用；`MatchEntryAuthority.occupied` / `requireFree` / `requireFreeForTrial` 与 `RolePendingFence` 见到 `match_global_ticket.state<>4` 就算占用，结清的玩家在整队开战、历练、观战、过户等入口要等后台轮询。这些入口在占用判定之前，先对名单上票是 3 的人放一次票：只走 `releaseIfEnded` 里「已有终局 → `store.releaseReady`」这一支（没有终局时查询 battle 节点、ABSENT 就销毁的那一支留给后台轮询）；限时，放不成不影响入口照旧按占用回答。做 12-07「过户挡在途的个人结算」那一条时，过户冻结遇到在途结算同样当场向收件箱确认，不等后台。
    - 整队建房成功就关单这一半 Java 本来就是这样做的，不用改。不涉及客户端契约。对账登记在 Java 仓 `PARITY.md`「2026-12-13 整队建房成功就关单；上一局的票在每个要空票的入口当场释放」。
- **帮战守旗阵按成员真实养成登记：Java 版与 Python 版对齐**（C++ 仓 2026-12-18 已做，设计见 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md) 末节「守旗阵按成员真实养成登记」）
    - [ ] **Java**：场景节点加只读抓拍（契约同 `SceneNodeGrpc/CaptureGarrisonSnapshot`：满血满蓝，不带路由、参战 buff、道具、捕捉格、配表指纹）；`game-guild` 守旗登记在事务之外向场景抓拍本人快照，校验玩家号与 64 KiB 上限，三种操作与权限照 C++ 仓（只能登记本人、帮主长老撤下他人与置顶、其它取值回 `kGuildNoPermission`），冷却与有没有槽位无关，守旗阵写者先锁帮会行，踢人、退帮同一事务删他的槽位，开局读守旗失败不开局；`game-match` 组局时守方的赛季号与周词缀取进攻方这一刻、跨季赛季印不带、清路由道具指纹，守方剧本取置顶成员的选用；`game-battle-engine` 只对托管快照放宽装备与灵宠校验、守方灵宠一直托管；帮战找玩家所在分线的地图清单取灵脉表，不写死图号。
    - [x] **Python**：帮会、组局、引擎三处同上（2026-12-25 补完，没跑用例）。
    - 客户端可见协议只改注释，场景控制面新增一个 RPC，客户端不用改。对账登记在 Java 仓 `PARITY.md`「2026-12-18 帮战守旗阵按成员真实养成登记」。
- **战斗引擎返回 tip 码的函数成功一律回 kSuccess：Java 版对齐**（C++ 仓 2026-12-18 已做，见 `docs/PROGRESS.md` 同日条目；约定见 [tip-code-axis.md](../design/tip-code-axis.md) §2.14）
    - [ ] **Java**：`TurnBattleEngine.java` 的 `submitSurrenderVote`、`updateBattlePrep`、`submitBattlePing` 成功回 `ActionChecks.SUCCESS`，`BattleRoomServiceImpl.java` 三处 `errorTip() != 0` 改与 `SUCCESS` 比较，用例同改；`setActorAuto` 已是 1000。
    - Python 版不用改（2026-12-22 更正，原先登记成要改回 `kSuccess` 是错的）：它全仓一律回 0、按 `if err:` 判，只改这几处反而会让两种成功码并存。
    - 不涉及客户端契约：成功应答照旧不带 `error_message`。对账登记在 Java 仓 `PARITY.md`「2026-12-18 战斗引擎返回 tip 码的函数成功一律回 kSuccess」。
- **战斗之外返回 tip 码的函数成功也一律回 kSuccess：Java 版对齐**（C++ 仓 2026-12-21 已做，见 `docs/PROGRESS.md` 同日条目；约定见 [tip-code-axis.md](../design/tip-code-axis.md) §2.14）
    - [ ] **Java**：`ClassSkillService.checkWritable` 可写回 0，4 个调用方（第 296、343、434、496 行）按 `busy != 0` 判；`SkillCraftService.checkWritable` 回私有 `OK = 0`，5 个调用方（第 282、348、585、690、756 行）按 `busy != OK` 判。改成可写回 `kSuccess` 并与它比较。`OK` 还用在成功应答的 `tip(OK)` 上，改的时候成功应答保持客户端现在看到的样子，别把 1000 写进 `error_message`。`ClassSkillService.busy` 给目录的 `upgrade_block_tip_id` 用，0 = 不阻挡是协议约定，不改。
    - Python 版不用改（2026-12-22 更正，理由同上一条）。它唯一混用两种成功码的 `nodes/scene_buffs.py` 的 `add` 当天已改回 0，约定写在 Python 仓 `docs/rules/naming-and-boundaries.md`。
    - 换角闸两版都不用改：Java 在 `game-login` `EnterGameHandler`、Python 在 `nodes/gate.py` 入口里直接回错误，没有「0 = 放行」的判定函数。不涉及客户端契约。对账登记在 Java 仓 `PARITY.md`「2026-12-21 战斗之外返回 tip 码的函数成功也一律回 kSuccess」。
- **场景「战斗」状态要能离开：Java 版对齐**（C++ 仓与 Python 版 2026-12-22 已做，规则与取舍见 [scene-actor-state-sync-and-client-hfsm-boundary.md](../design/scene-actor-state-sync-and-client-hfsm-boundary.md) §2.1）
    - [ ] **Java**：`SkillService` 放过实时技能就加上 `STATE_COMBAT`，没有任何地方去掉。每个场景步看一次：`CombatEngagementTracker` 里没有交手、`state.cast()` 结算后为空的，去掉这个状态并推给主角；退出原因用「移除」，不是「打断」。冻结中的不动。
    - 不涉及客户端契约，客户端不用改。对账登记在 Java 仓 `PARITY.md` 的「行为互斥表 ActorActionState」一行。
- **冻结期间变了的状态解冻后补推、「战斗」中不能加入跟随：Java 版对齐**（C++ 仓与 Python 版 2026-12-22 已做，规则见 [scene-actor-state-sync-and-client-hfsm-boundary.md](../design/scene-actor-state-sync-and-client-hfsm-boundary.md) §2.2、[team-follow-server-trail.md](../design/team-follow-server-trail.md) §3.4 与 §3.5）
    - [ ] **Java**：`SceneWorld.unfreezeInPlace` 的原地解冻分支里调一次 `SkillService.syncSelfStateFlagsIfChanged`。它冻结时直接返回、不动基线，是对的，只缺解冻后的这一次。
    - [ ] **Java**：`TeamFollowCoordinator.tryAttach` 没查行为互斥表，「战斗」中也接得上，要先按 `ACTOR_ACTION_JOIN_FOLLOW` 查；`TeamFollowService` 同场景那一段在 `tryAttach` 返回 false 之后一律瞬移到队长脚下，要改成声明了跟随的留在原地。
    - 不涉及客户端契约，客户端不用改。对账登记在同一行。
- **回合制战斗五条规则对齐：Java 版与 Python 版**（C++ 仓 2026-12-11～12-18 已做；规则与理由见 [combat-rules.md](../planning/skill-planning/combat-rules.md) 第 1 节末、[class-skills.md](../design/class-skills.md) §6.2、[first-test-parameters.md](../planning/skill-planning/first-test-parameters.md) §7，引擎改动清单见 [平衡报告](../planning/balance-simulation-90pt-report-20261210.md) 〇节 0.3）
    - [ ] **持续伤害对人战缩放**：`Buff.value_basis` 非 0 的持续伤害挂上时快照乘对人战系数（第四轮起 0.25，原 0.3），固定值不乘、打怪不乘（C++ `ApplyConfiguredEffect`）。
    - [ ] **新技能主目标出手前倒下按本技能规则补位**：出手时只要求场上还有合法目标，按副目标策略补满；付气血的技能（11013、11016）不补位、整手作废、不付代价；补位后的首个目标不吃主目标凝锋；一个合法目标都没有时不扣法力、不进冷却、不计次数（C++ `ExecuteConfiguredSkill`）。
    - [ ] **法攻增减益处处生效**：职业法术伤害、职业治疗、法术反击、法术追击、首领法术重击都读增减益后的法攻（C++ `EffectiveMagicAttack`），与物攻同口径。
    - [ ] **职业技能与新技能共用收尾**：直伤落到身上（掉血或被护盾整段接住）花掉「下一次物理/法术攻击」印记，掉了血触发「技能命中后」，治疗技能触发「施放治疗后」（C++ `FinishActiveSkillCast`）；普攻被护盾整段接住同样花印记。
    - [ ] **数据侧，只需核对**：引火毒爆 16006 拆成 160061（中毒）、160062（灼烧）两行，哪种在身引哪种；技能卷合成 16001～16007 补了禁选页签。两版读同一张表，导表后核对引擎对单标签催动与禁选页签的处理与 C++ 一致即可。
    - [x] **Python**：12-22 已改，没跑 pytest；清单见 Python 仓移植文档「基线外的专题对齐」。不涉及客户端契约。对账登记到 Java 仓 `PARITY.md`。
- **12-07 一批跨服务资产改动的独立复核：Java 版对齐**（C++ 仓 2026-12-18 已做，设计见 [fair-monetization-v2-asset-seams.md](../design/fair-monetization-v2-asset-seams.md) §5、[guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md)「灵脉易主与追杀令播报」§10）
    - [ ] **Java**：inbox 入箱判重，赠礼域见到修订号更早的收据按收据答（DUPLICATE 或冲突），不回「原主核不过」；只答不写。
    - [ ] **Java**：赠礼接线时结局映射照 §2.3 的表写：「玩家不存在」按结局未知并打 ERROR；送礼方采信「已过期」要等签发满 7 天加 1 小时。
    - [ ] **Java**：`game-guild` 帮战结算，两方帮的本周进度行一律先锁、按帮会号升序；功臣榜整行写回只在行已锁住之后做。
    - [ ] **Java**（12-19 补，设计见 fair-monetization-v2-asset-seams.md §5.4 的 F5）：场景服资产通道对帮会流上两种免获取封禁的退款（帮徽买断退款、追杀令本金退还）都校验「恰好一条货币、不带物品与宝宝」，不符记终局拒绝；帮会服构造追杀令本金退还的包只装银两。
    - [ ] **Java**（12-19 补，同上 F6）：帮徽买断扣到了账但徽记没置上（帮会已解散 / 编号无效）时，不向全帮推「帮徽已更换」，也不推「没扣成」；有没有置上由终结事务带出来，提示层不靠重读帮会去猜。
    - [ ] **Java**（12-22 补，设计见同文 §5.5 的 F7）：上一条那种情形里，终结事务同时把没解锁的原因写进买断指令行，首次回包与重放都带出来（状态仍是已应用，原因非 0）；后台终结时只给下单人推 `EMBLEM_UNLOCK_REFUNDING`（21），当场终结不推。
    - 前五条不涉及客户端契约；12-22 这一条涉及：推送种类 21、`UnlockGuildEmblemResponse.reason_tip_id` 在已应用时的含义。对账登记在 Java 仓 `PARITY.md`「2026-12-18 独立复核 12-07 一批跨服务资产改动」「2026-12-19 补改」「2026-12-22 补改」三条。
- **第三轮战斗规则与配表：Java 版与 Python 版对齐**（C++ 仓 2026-12-21 已做，规则与取舍见 [balance-round3-rules-20261221.md](../planning/balance-round3-rules-20261221.md)，代码位置见 [battle-balance-round3-engine.md](../design/battle-balance-round3-engine.md)）
    - [ ] **Java**：控制递减。敌方行动控制（状态 1～6）对玩家与宝宝按已落地次数乘 1 / 0.5 / 0.25 / 0，距上次落地满 3 回合清零；乘在装备命中、抗性折算与 5%～85% 夹取之后；免疫时出抵抗事件、不掷骰、不消耗清心与法宝，仍触发「控制结算后」；怪物不记次（C++ `ControlDiminishFactor`、`RecordControlLanded`）。
    - [ ] **Java**：首领试炼分档缩放。`Dungeon.scale_by_entry_level=1` 的首领试炼（类型 1～4、8、12～14，有幻境上下文时不缩放）在人数倍数之后，把首领、护卫、策应卫的气血与力量乘「等级百分比 × 难度百分比」；锚点与困难百分比照 C++ `kEntryLevelScales`（第四轮由 `kBossTrialLevelScales` 改名，并放宽到任何打开开关的副本，见下面第四轮一条）、`kBossTrialHardHealthPct`、`kBossTrialHardStrengthPct`，整数插值、先乘后除；入场等级取玩家最高等级。
    - [ ] **Java**：论剑预设按人数开放。读 `RankedPreset.min_pvp_team_size`，对人局每侧人数小于门槛的预设按 `kInvalidParameter` 拒绝，PvE 不限；规则指纹加 `,team=N`；默认宝宝预设回退 201、`rule_version` 3；表校验拒绝默认预设门槛大于 1；切磋坊公平模板 1V1 不提供 103、203。
    - [ ] **Java**：宝宝自动加点按 `Pet.auto_plan_id` 取宝宝池方案；行缺失或不是宝宝池的行时记错误日志并退回通用方案 4。
    - [ ] **数据侧，只需核对**：Monster 新增 17、18（抓宠本 D4）与 117、118（护卫救援），`101–103` 气血 ×2.6，Dungeon 4 与 109 换怪。两版读同一张表，导表后核对怪物生成与 C++ 一致。
    - [x] **Python**：12-22 已改，没跑 pytest。客户端契约：三张表各多一列、Monster 多四行、`RankedRule` 的默认宝宝预设与规则版本变了；协议只改注释。对账登记到 Java 仓 `PARITY.md`。
- **第四轮战斗规则与配表：Java 版与 Python 版对齐**（C++ 仓 2026-12-22 已做，规则与取舍见 [balance-round4-rules-20261221.md](../planning/balance-round4-rules-20261221.md)，代码位置见 [battle-balance-round4-engine.md](../design/battle-balance-round4-engine.md)）
    - [x] **Python**：12-22～12-24 已照下面的清单改完，没跑 pytest。
    - 12-22 中午两版都有窗口在移植，工作区里已有一部分。下面是定稿后的完整清单，Java 逐条核对。当天上午抄过的有两处后来又改了：等级曲线补了 9 级锚点，护主预设 203 换了加点与条目。
    - [ ] **对人战全局规则**：直接伤害系数 0.3 → 0.25；行动控制（状态 1～6）最多选 1 个目标，每侧都有 3 名及以上玩家时 2 个；放过一个控制技，自己其余的控制技一起进同样的冷却；命中率在夹取 5%～85%、乘控制递减之后再乘 0.8。打怪都不变（C++ `PvpActionControlTargetCap`、`ExecuteConfiguredSkill`、`EquipmentControlRoll`）。
    - [ ] **技能表两列**：`Skill.pvp_damage_pct` 乘本技能的直接伤害与按属性折算的持续伤害，镜像和复制放出来的同一技能也乘；`Skill.pet_pvp_value_pct` 乘宝宝施放的治疗、护盾、持续伤害与回蓝，不乘直接伤害。0 = 不调整，只在对人战生效（C++ `PvpSkillDamageFactor`、`PetPvpSkillValueFactor`）。
    - [ ] **怪物按入场等级缩放**：打开 `Dungeon.scale_by_entry_level` 的副本都缩放，不再限首领试炼；五行幻境照旧不叠加。锚点照 C++ `kEntryLevelScales` 的 10 个，含 1 级（气血 5%、力量 8%）与 9 级（50%、54%）。
    - [ ] **阵法**：五阵数值照 C++ `kFormations`；速度只加人物，不加宝宝。
    - [ ] **论剑预设**：102、103、203 换了招式与加点，`rule_version` 4。程序里的兜底副本照 Go `ranked/catalog.go` 的 `DefaultFallback`（203：体 1、灵 2、力 0、敏 2，条目只有 502 投 20 点）。
    - [ ] **残局工坊禁招改查预设**，代码里不再抄名单：Java `TacticalPuzzleRules.isAllowedPresetSkill`（开局时按玩家快照的技能判）与 `TacticalPuzzleSpecValidator`（保存、发布时查 `RankedPreset` 表）还写着旧招式。Python 版已改。
    - [ ] **数据侧，只需核对**：两版读同一张表，导表后核对生成的怪物与技能和 C++ 一致。动过的有 `Skill`、`Buff`、`Monster`、`Dungeon`、`RankedPreset`、`RankedRule`、`AttributeAutoPlan`，格子清单见补丁脚本 `tools/scripts/battle_balance_round4_xlsx_patch.py`。
    - 客户端契约：协议没有新字段；`Skill` 表多两列，技能与阵法说明、预设内容和 `rule_version` 变了。对账登记到 Java 仓 `PARITY.md`。
- **没开放的职业拿不到调试技能、实时施法不能选别的玩家：Java 版与 Python 版对齐**（C++ 仓 2026-12-24 已做，问题与做法见 [class-skills.md](../design/class-skills.md) §3.3、§3.4）
    - [ ] **先同步 `Class` 表**：5～9 号行已删。两版建角都按这张表判职业在不在，同步之后就建不出来了。
    - [ ] **旧占位技能（1～14）对任何职业都不生效**，发初始技能前先判本职业能不能用。
        - Java：`ClassSkillCatalog.usable` 最后一行「本职业没有职业技能就放行」、`grantSeeds` 给旧占位技能记 0 重的分支。
        - Python：2026-12-25 已改，没跑 pytest。
    - [ ] **实时施法不能选别的玩家**，自己照旧。
        - Java：`SkillService` 判目标那一段现在同场景的玩家都放行；`game-robot` 的 `SkillScenario` 是 A 对 B 施法，改成对自己。
        - Python：2026-12-25 已改，没跑 pytest。同时补上一道漏掉的：回合模型的技能（`battle_model=1`）不能走场景实时施法，C++ 和 Java 早就拦了，Python 原来放行。
    - 不涉及客户端契约。对账登记到 Java 仓 `PARITY.md`。
- **战斗直伤一条路径与幻境奇策口径：Java 版对齐**（C++ 仓 2026-12-22 已做，问题、口径与做法见 [turn-based-battle-server.md](../design/turn-based-battle-server.md) §25）
    - [ ] **Java**：直接伤害一律走 `ConfiguredImpact.damage`，职业治疗一律走 `ConfiguredImpact.heal`。普攻、反震、旧技能（`TurnBattleEngine.java`）、职业技能（`ClassSkillExecution.java`）、首领重击（`EncounterMechanics.dealBossStrike`）里按 `configured.activeFor` / `hasEffects` 的分叉，连同 `applyLegacyDamage` 一起删掉。这样一次补齐三处：伤害事件带 `absorbed`；贡献和试炼直伤按「掉血 + 护盾吸收」算；职业技能也乘战意渐盛（现在只有普攻和旧技能乘）。先过护盾、再按当前气血封顶这一条，Java 本来就对。
    - [ ] **Java**：普攻首段没打掉气血（整段被护盾接住）就不再判连击、反击、反震。`resolveBasicAttackHit` 的简化分支现在一律回 true。
    - [ ] **Java**：有效战斗贡献在真正生效时才记。
        - 护盾、法力护盾挡下伤害时，记给套盾的人（`ConfiguredImpact.java` 扣护盾那一段，现在只记攻击方）。
        - 持续伤害、持续恢复跳出数值时才记（`ConfiguredEffects.java` 与 `BuffEngine.java` 现在挂上持续伤害就记，跳数值时反而不记）。
        - 按标签驱散，真驱掉东西才记（`BuffEngine.java`）；唤灵本身不记（`TurnBattleEngine.java`）。
    - [ ] **Java**：旧式中毒、灼烧跳伤乘战意渐盛，事件带 `absorbed`（`BuffEngine.applyBuffIntervalEffect`）。
    - [ ] **Java**：幻境奇策 601～643 与五行共鸣的战斗效果还没做（见 `PARITY.md`「2026-11-27 五行幻境 V2」）。做的时候照 §25.3 的口径，不要照 C++ 12-22 之前的写法。
    - 誓约与切磋禁控在施加效果时判、控制命中记贡献：Java 已经是这样，不用改。
    - 不涉及客户端契约。对账登记到 Java 仓 `PARITY.md`。
- **核对 Python 版战斗时查出的七处：Java 版还差两处**（C++ 仓与 Python 版 2026-12-24 已做，问题与做法见 [turn-based-battle-server.md](../design/turn-based-battle-server.md) §25.6）
    - [ ] **Java**：游历手记（`TravelPassService`）只在正式排位看 `participated`。现在对所有对人局都看，而 Java 只在正式排位和免费预设局填它，帮战和普通对人局因此一点不给；帮战胜局按普通 PVE 那档 20 点，现在是 30。
    - [ ] **Java**：匹配侧 `OfflineHostedRules.stamp`：本场不许托管、场景却说他托管中时，按不在线让他出局。现在只清掉标记照样开打，战斗节点会因为他没有大厅路由拒绝整局建房，全队都开不了。
    - 其余五处 Java 已经一致：物法易势本来就对；队伍阵法、临阵唤灵的宝宝、战报看配装、场外血蓝，Java 工作区 12-24 已改。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md` 文末。
- **场景进程没了玩家自动回来、清理通知失败尽快重试、etcd 成员坏了自动换走：Java 版对齐**（C++ 仓 2026-12-22 已做，设计见 [scene-node-loss-player-recovery.md](../design/scene-node-loss-player-recovery.md)）
    - [ ] **Java**：网关在场景链路断开时立刻关会话，补 3 秒宽限；宽限里收到新路由的留下。
    - [ ] **Java，先核对**：断线租约清理通知失败后多久重试（要短于 login 替玩家等的时间）；etcd 客户端连着的成员失去 leader 或卡住时会不会换走。
    - 不涉及客户端契约。对账登记到 Java 仓 `PARITY.md` 文末。
- **注销清理分批做、没清完的名单落库、帮会活动进度清旧期：Java 版对齐**（C++ 仓 2026-12-22 已做，设计见 [account-deletion.md](../design/account-deletion.md) §6.1）
    - [ ] **Java，最要紧**：没清完的角色写进库（`account_role_removal`），不要只放在进程内存里。进程一重启就没人记得他还没清完，账号却照样走到「注销完成」。
    - [ ] **Java**：匹配的注销清理、作者删自己的残局，改成一批一个事务。
    - [ ] **Java**：活动进度清旧期。写出新一期时顺手删同一帮、同一活动里 8 天没人写过的旧期，一次最多 10 行；表上先补 `updated_ms` 列。不清的话老帮会解散不掉（前台解散和帮主注销共用 `EconomyTxHooks.deleteGuildActivityProgress`，一行一条语句）。
    - [ ] **Java**：每帮待审申请的校验上限从 500 收到 200（`GuildTableRules.MAX_PENDING_PER_GUILD`），和 C++/Go 版一致。
    - [ ] **Java**（C++ 仓 2026-12-25 已做，§6.1 末尾「发几条语句不能跟着赛季数涨」）：`TournamentPurge` 把他在队的赛季分批清，一批 33 季；最后一批按编号再清一遍总决赛 MVP 的名字。现在全在一个事务里，每季都参加的角色几年后就清不完。
    - [x] **Python**（同上）：2026-12-25 已改，没跑 pytest。问道赛按他在队的赛季分批，一批 33 季；宿敌一条语句取 500 行，再按赛季分组删。
    - [ ] **Java**（C++ 仓 2026-12-25 已做，§6.2「赛季中途注销的人，结算不再给他发奖」）：赛季结算跳过已注销的队员；发助威礼、竞猜礼时先锁住那一批行；注销交队长时看人还在不在，不看名字空不空。现在三处都和 C++ 改之前一样（`TournamentSeasons`、`TournamentPurge.handOver`）。
    - [x] **Python**（同上）：2026-12-25 三处都已改，没跑 pytest。
    - [ ] **Java**（C++ 仓 2026-12-25 已做，§6.2「迟到的战果」）：人已经注销、战果才入账的，不再给他写任何行，也不写他的名字；生死状有一方注销了就不播报。论剑、1V1 与 5V5 等、生死状三处入账现在都不看人还在不在（`RatingStore.applyOnce`、`RankedStore.recordBattleResultInTx`、`JdbcJianghuDuelStore.applyBattleResult`）。下生死战书和应战也要拦（`JdbcJianghuDuelStore` 的 `createInvite`、`mutateInvite`）：先锁双方队长的 `player` 行，有一方没有行就拒绝；`lockCaptain` 不再要，它会给对方插一行空的当日计数。论剑入账的宿敌行也一起改：现在逐对锁、逐对写（`RankedStore.readRivalryRowForUpdate`），5 对 5 要 100 条语句，这段时间 10 个人的 `player` 行都锁着；照 Go 版一条语句读完、一条语句写完，成局读宿敌（`appendRivalryEncounter`）也一样。有一处不能照抄：对手已经注销的一律写空名，不能沿用读出来的旧名字，原因见 `PARITY.md`。
    - [x] **Python**（同上）：2026-12-25 已改，没跑 pytest：三处入账、问道名局合并、下生死战书和应战、宿敌行一条语句读完写完，都照 Go 版。
      - 顺带改了一处基础的：匹配服里没有某个人的护栏行时，原来直接放行，现在先从目录补上再锁；目录读不到就回「服务不可用」。Go 版本来就这样。没有这一步，「先锁护栏行」对从没进过匹配的人等于没锁。设计见 Python 仓移植文档。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md`「2026-12-22 注销清理分批做；没清完的名单要落库」。
- **参赛等级读不到要说读不到、赛季视图下发三个玩法开关、限流表改到现号：Java 版对齐**（C++ 仓 2026-12-22 已做，设计见 [smoke-only-defect-gates.md](../design/smoke-only-defect-gates.md)「第六轮」第 7、8 条）
    - [ ] **Java**：锦标赛建队、应邀补参赛等级校验；读不到等级，或读回来没有这名玩家，都回服务内部错误，不当成 0 级。
    - [ ] **Java**：`TournamentStore.toSeasonView` 填 `warmup_spar_enabled`、`prediction_enabled`、`leyline_ban_enabled`。先同步协议再配新客户端，否则三个按钮会全部不见。
    - [ ] **Java**：C++ 仓重新导表后跑 `ContractSync`，限流表六行才会限到对的消息上。
    - [ ] **Java**：给聊天接上档案读取器（`JdbcChatStore.ProfileReader`，现在只有测试里有）。没接时世界频道的等级门槛和新号私聊限制都不生效。等级没读到要回「服务不可用」，不能当成 0 级；私聊只看建号时刻。口径见 [rename-and-content-safety.md](../design/rename-and-content-safety.md) §7.6。
    - [x] **Python**：12-22 已改。展示资料的等级原来写死成 0，现在从存档库读，没读到就留空，世界频道据此让玩家稍后再发。还差在真数据库上跑一条，命令在 [smoke-only-defect-gates.md](../design/smoke-only-defect-gates.md)「第六轮」第 11 条。
    - 涉及客户端契约（协议三个新字段）和配置表数据。对账登记在 Java 仓 `PARITY.md`「2026-12-22 参赛等级读不到要说读不到」。
- **收件箱拉取不随历史变慢、存档回退在拉取时当场查、定时对账删掉：Java 版对齐**（C++ 仓 2026-12-25 已做，设计见 [player-inbox-service.md](../design/player-inbox-service.md) §4.2、§7.8、§9.3）
    - [ ] **Java**：按玩家读没终结条目的六处，语句里钉住带状态的索引（协议同步后是五列）。
    - [ ] **Java**：换归属后头一次拉取时核对存档水位，水位之上有他确认过的条目就计数并打 ERROR；只报警，不重投。
    - [ ] **Java**：删掉定时对账的两条循环、线程池、两个配置和指标；按玩家的手工对账留着。
    - [ ] **Java**：补一份收件箱告警规则，至少有存档落后、收件箱库落后、分片没人清空载荷三条。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md`「2026-12-25 收件箱」一条。
- **告警读的数停更了也要报：Java 版对齐**（C++ 仓 2026-12-25 已做，设计见 [alert-reading-freshness.md](../design/alert-reading-freshness.md)）
    - [ ] **Java**：后台循环查库算出来的数（匹配、聊天、帮会、邮件、支付、收件箱、审计发件箱），各登记「多久没算出来就算过期」，配一条通用告警。现在读库一直失败时数停在旧值上，没人知道。
    - [ ] **Java**：加一个单测，告警直接读的数没登记「停更了谁会知道」就红。
    - [ ] **Java**：登录排队没人放行要有告警，现在只报放行人数。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md`「2026-12-25 告警读的数停更了也要报」一条。
- **断线重连、停机顺序、依赖重启、登出清理、登记地址：Java 版逐条核对**（C++ 仓 2026-12-25 已做，设计见 [infra-reconnect-overview.md](../design/infra-reconnect-overview.md) §4.2 与 [location-release-binding.md](../design/location-release-binding.md) §21）
    - [ ] **Java，先核对**：滚动更新时，服务是不是先从注册中心摘掉、等在途调用做完、最后才关。关准入（例如 match 停凑单）排在摘掉之前的，要看这段时间新请求会不会被拒。
    - [ ] **Java，先核对**：玩家点「进入游戏」时 scene-manager 正在重启，是替他等几秒，还是当场失败。网关的 `EnterFailure` 只管到场景节点那一段链路。
    - [ ] **Java，先核对**：登出途中进程崩溃，会话没了、位置还在，谁来清、多久清。
    - [ ] **Java**：`game.advertise-host` 缺省是 `127.0.0.1`。容器部署漏配 `GAME_ADVERTISE_HOST` 时，登记的就是它，别的机器会连到自己，而且没有报错。非本机部署时拒绝登记回环地址和 `0.0.0.0`。
    - 不用做：重连间隔。Dubbo 固定 5 秒（`DubboReconnectParameters`），网关到场景节点 0.5～8 秒。
    - 本仓的 Java 网关（`java/gateway_node`）不在此列，它调登录服的重连已随 C++ 仓改好。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md` 文末。
- **灵脉分红到点自动入账、帮战周进度与面板数字：Java 版对齐**（C++ 仓 2026-12-25 已做，问题与做法见 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md)「灵脉分红改成后台入账」一节）
    - [ ] **Java，最要紧**：分红由后台每分钟补一轮，每份同时给帮会资金 +600；`claimDividend` 只管领。现在没人领就不产出，面板永远是「可领 0 份」。
    - [ ] **Java**：占领时分红时钟从那一刻重新起算；换主人之前先给原主人结清。
    - [ ] **Java**：封顶之后时钟照样往前走，多守的时间不攒到下一周。灵脉行的 `dividend_week_key`、`weekly_dividend_count` 两列删掉。
    - [ ] **Java**：总览补今日领赏次数、今日公费追杀张数、距每周重置的时间；切姿态、领分红的回包和总览用同一份视图。
    - [ ] **Java**：「踢馆中」只认占领之后响的警报；一键开战时金脉是自家的就换一座；连胜捷报改用结算事务带出来的连胜数，按 Go 的 `war.StreakAlert` 定报什么。
    - [ ] **Java**：合服之后，帮战的个人态、追杀令、灵脉三张表没人处理（合服作业只改 `player`、`guild`、`trade_listing`）；先打完的一局后结算，保护期和免战冷却不要往回拨。
    - [ ] **Java**：解散帮会时了结没打完的约战（没应的作废，正在打的算对手赢并播收官）；发战书时顺手收掉的旧约战也要播收官。
    - 上周晚到的对局不清本周的数：Java 已经是这样，不用改（`GuildWarStore.lockStateTx`）。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md` 文末。
- **帮战「决胜煞气」从第几回合起由配表定，每层多少由服务端告诉客户端：Java 版对齐**（C++ 仓 2026-12-25 已做，问题与做法见 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md) 文末「决胜煞气」一节）
    - [ ] **Java**：`game-guild` 开战时把 `GuildWarRule.frenzy_start_round` 填进 `GuildWarBattleContext`；`game-battle-engine` 起算回合改读这个值，删掉写死的 12；战斗状态填 `escalation_step_pct`。
    - Python 版：引擎已改；帮会服开战时填这个字段，要等协议同步到 C++ 仓提交后的那一版。
    - 改了客户端可见协议（战斗状态加一个字段），客户端已改。对账登记在 Java 仓 `PARITY.md`「2026-12-25 灵脉分红」一节第 14 条。
- **技能克隆公共场打完没有经验和银两：Java 版对齐**（C++ 仓 2026-12-25 已补表、加校验，来由见 [player-leveling-and-battle-economy-v1.md](../planning/player-leveling-and-battle-economy-v1.md) 的 V13）
    - [ ] **Java**：同步 `BattleProgressionReward` 表（多了第 21、22 行），`BattleProgressionTables.validate()` 加「会发奖励的模式缺行就拒绝启动」。先同步表再上校验，顺序反了场景起不来。
    - Python 版：已改。配表同步之前先借物法易势的两行，奖励数一样；同步之后把 `load_mode_reward_rows` 里那一段删掉。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md` 文末。
- **新赛季头一局，高分段的论剑没有禁招、也不能观摩：Java 版对齐**（C++ 仓 2026-12-25 已改 Go，来由见 [battle-prep-skill-ban-v1.md](../planning/battle-prep-skill-ban-v1.md) §3.1）
    - [ ] **Java**：`game-match` 的 `RankedStore.buildRankedContext` 判禁招门槛、公开观摩和写最高分时，改用各人票上的评分快照（或 `readCarryOverRating`），本季战绩行只读连胜。
    - Python 版：已改。
    - 不涉及客户端契约。对账登记在 Java 仓 `PARITY.md` 文末。
- **写死在代码里的价和时间表挪进配置表：Java 版与 Python 版对齐**（C++ 仓 2026-12-25 已做，来由与做法见 [hardcoded-config-to-tables.md](../design/hardcoded-config-to-tables.md)）
    - [ ] **Java**：灵潮时间表（`game-scene-manager` 的配置项与 `game-scene` 写死的那份）改读 `WorldTideRule`；仓库、编队、收藏、席位四个 60 灵石改读 `UtilityExpandRule`；帮徽价改读 `GuildEmblem`；下发 `BagInfo` 5、6 号字段与 `GuildInfo` 19 号字段。
    - [ ] **Python**：同上。灵潮只有 `nodes/scene_battle.py` 写死的一份；价在 `scene_assets.py`、`scene_pets.py`、`scene_season.py`、`scene_stats.py` 与 `guild/model.py`。
    - 没做之前，新客户端连这两版看不到仓库扩容和帮徽买断的入口，其余照旧。
    - 改了客户端可见协议（三个新字段），客户端已改。对账登记在 Java 仓 `PARITY.md` 文末。
