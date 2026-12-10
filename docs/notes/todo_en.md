# Engineering TODO / Design Notes

1. Behavior tracking v3
2. Rate-limit frequent message sending
3. Player behavior audit log — traceable operation chain per player
4. All lists must have upper bounds; warn when a threshold is exceeded
5. Warn when database fields grow too large
6. Gold exploit statistics — two rollback measures: (1) alerting system, (2) clawback system
7. When a room match is cancelled, return the original player to the front of the queue to avoid longer wait times
8. (Duplicate of #2) Rate-limit frequent message sending
9. Client data is untrusted — validate item counts for negative values
10. Auto-battle and follow logic runs server-side
11. Team system should carry extra state flags so messages don't need to be forwarded between servers
12. Base components provide only basic functionality; higher layers wrap higher-level features — layer by layer, don't pile everything into one layer
13. Only persist character data when it has actually changed
14. Framework should be simple enough that junior devs can write server code
15. Every operation should have a timestamp (for future replay/spectating support)
16. MMO spectating and replay
17. Avoid sending duplicate data
18. (Delete this todo)
19. Multi-language branching via a Unity tool for auto-switching
20. Team communication should go through message passing
21. Graceful server shutdown
22. Distributed social features: moments, friends, messaging, chat, community
23. Long background → client/server version mismatch → prompt version update on reconnect?
24. Account registration flow: wait for full download before entering the game
25. Can table IDs use uint64?
26. Test protocol packet modification
27. Production issue triage: how to quickly locate problems (e.g., IO saturation from an activity loop, or CPU saturation with no responsiveness)
28. User behavior analytics: track which features players use during testing (operation stats)
29. Error codes and user-facing tips must not be conflated
30. Movement synchronization
31. MySQL connection loss: will data queued for storage during the disconnect window be lost?
32. RPC connection interruption handling
33. Red envelope (hongbao) feature
34. Quiz / trivia feature
35. Voting feature
36. Client-side Lua hot-reload
39. Handle individual player bandwidth saturation
40. Handle server-wide bandwidth saturation
41. Single-player rollback (data restore for one player)
42. Circular reference detection in config tables
43. Server services should validate all preconditions before executing logic
44. Long disconnection while another account is already online; resume after e.g. 2 days offline
45. Character slot exhaustion during server merge
46. Evicting player data from Redis cache
47. No raw pointers in C++ objects
48. Cross-server reconnection
49. Global (all-server) leaderboard
50. Don't show "too frequent" warning after a success response
51. National memorial days: shift activity schedule by one day
52. After N reconnection attempts, require full re-login
53. Logic layering / separation of concerns
58. Force-modify player data (admin tool)
59. Clawback system for exploited resources
60. When logic is unclear, add comments first, then refine them into code
61. Mesh-topology node architecture
62. After cross-server crash, player doesn't return to origin server
64. All services should auto-recover after restart (like Honor of Kings)
65. Client-server version negotiation
66. Wrap binary-stream responses from third-party APIs into typed deserialization, so each consumer doesn't parse raw bytes
67. State machine / behavior tree / FSM patterns
68. Chat advertisement / spam filtering
69. Pseudo-hot-restart: distributed rolling update solution
70. When an error code is returned, log the full stack trace and request protocol
71. Database backup and point-in-time recovery
72. Cross-server world chat
73. Cross-server guild/clan info display
75. Low-level packet protocol validation
76. Message tampering detection
77. Integer overflow when adding negative to positive numbers
79. Accidental-operation audit log
80. Floating-point vs fixed-point arithmetic
81. Player returns online but previous scene is full
82. Client-side message filter
83. Warn if protobuf field size exceeds threshold
84. Disconnect immediately after entering the game
85. Non-tick-based timers (TimeMeter)
86. Too fine granularity → too deep call hierarchy → too many classes
87. Maintaining two copies of state for the same feature is dangerous
88. Simple code should be obviously correct at a glance
89. Player sends non-login messages without being authenticated — handle random/malicious packets
90. Character switching during cross-server play
91. Cross-server reconnect while the target server is down
92. Protobuf table field as a set type
93. Server drops the player connection
94. Accept team invitation during cross-server play
95. Warn on abnormally large per-player packet sizes
96. Chat during cross-server play
97. All rejected logic paths must return a user-facing error message (on RPC return)
98. Login queue priority: boost players with existing accounts; redirect new players to new servers
99. New activity launches often crash servers — design activities to scale horizontally
100. Low-level error logging infrastructure
101. Detect abnormal packet volume per-player over a time window
102. Traffic spike handling: activity peak load
103. Validate string length in client-to-server messages
104. Maximize decoupling between scene and player systems
105. Player has no logout timestamp if the server crashes
106. Message priority queue: under high load, drop or defer low-priority messages (that don't require ordering), then flush them to client when load subsides
107. Tiered player data (online vs offline), like the naval battles project
108. Detect oversized data in both protobuf and database fields
109. Fast issue localization: stack trace printing and logging
110. No global variables — destruction order is undefined
111. Traffic profiling (e.g., a League of Legends match uses very little bandwidth)
112. Server scenes have no "line/channel" concept — lines are a client-side display convention
113. OOP uniform abstraction vs algorithm-specific optimization: e.g., bag system treated stackable and non-stackable items identically, causing unnecessary iteration. Special-case the non-stackable path for efficiency
114. Progress reward claim status should NOT be keyed by reward ID — if a designer changes the reward ID, claim data breaks
115. 500K players crossing servers simultaneously need queue-based admission
116. Fast restart for all nodes
117. Functions should be small and compose linearly. Reusable functions should not call other reusable functions — that confuses granularity. The minimum granularity should be the unit of reuse
124. Code injection: when an open-source lib forces you to inherit or define a macro, that's injection — prefer direct-call APIs
125. Log the full request protocol and error response for every failed RPC, for easier debugging
126. Data partitioning: which data can be cleared vs not (e.g., can we wipe only event-quest data without touching main quests?)
127. How to handle in-flight player messages during scene transitions? Message loss risk
128. RPC calls between game servers (GS-to-GS)
129. (Retroactive note) Bag and team systems didn't separate base layer from logic layer
130. Feature telemetry: track which features players actually use (e.g., team follow — if nobody uses it, stop investing time)
131. Handle load/save failures gracefully
132. Alerting / monitoring system
133. Database access rate limiting / throttling
134. Sync vs async event handling
135. Config tables must store IDs only, never pointers
136. SLG timer restoration after restart
137. If templates get too complex, use code generation instead
138. If two modules within the same feature can be independent, separate them. E.g., loot presentation vs loot state — they look related but can be fully decoupled
139. Timer reload (e.g., during a memorial period, shift all timers forward)
140. Don't share the same table field across different systems
141. Some logic operations should be atomic. E.g., auction: current bid / my bid / buy-now must all change in one atomic block. If any step fails, no data should change
142. Teleport failure into an instance must not leave the player in a void state
143. Some things should be tools, not code
144. Static data ↔ dynamic data conversion patterns
145. Config tables should avoid multi-value columns
146. Base functionality vs logic reuse: extract reusable logic into utility functions that call base components, don't embed it in the base layer
147. In-memory data migration between processes (data not persisted to DB)
148. Only the owning entity should mutate its own state. Don't let one player's code directly modify another player's state
149. Graceful server shutdown (expanded)
150. Instance god-mode: observe other players' state
151. NPC combat detail / instance combat replay detail
152. Distributed tracing for operation tracking (UI + backend)
153. Fewer call chains = fewer bugs = faster comprehension. Like indentation depth: can you see what the code does at a glance? Can you spot a bug immediately? This is a maintenance cost factor
154. Shallow call hierarchies → faster logic tracing and bug hunting
155. Code should be readable at a glance
156. Gate async concurrent login case
157. Gate async concurrent login: if old gate's logout arrives at centre after new gate's login, does login fail? How to handle?
158. How to debug obscure code paths
159. Summarize a code block in one sentence, then check if it matches surrounding logic. If not, it might be misplaced. E.g., if logic only controls show/hide, wire it from the "view becomes visible" hook, not from arbitrary return paths
160. Code should reveal: what it does, the full flow, the execution order — so problems are easy to find. Unreadable code probably has bugs
161. System-developer contract: if devs follow the rules, read/write results are predictable. Predictability ensures determinism. An unpredictable system is hard to use
162. Review your own code repeatedly — you'll find issues. Use ChatGPT to assist
163. Server should push data to client, not wait for client to request it — client doesn't know when server finishes scene transition
164. C++ devs should minimize macro usage — preprocessor just does text substitution with no type checking, and macro bugs are hard to trace
165. Auction review: if all clients request at 10:01 AM, instantaneous load spike. Plan for burst traffic at fixed times
166. Dedicated network thread for receiving messages: allows scene tick to continue while network I/O proceeds, preventing kernel buffer saturation
167. Allow players to change their login region/server
168. One field = one meaning. Don't overload a field with different semantics in different contexts (e.g., using reward-recovery-count = -1 to mean "non-recoverable"). Use separate fields for separate concepts, like "one function does one thing"
169. (Retroactive note) Previous code had too many call chains and callbacks — couldn't see the flow at a glance
170. GUID recycling: moving an item = delete + add → generates new GUID each time. Better to swap
171. Hot-reload support for new config table rows
172. Decouple systems as much as possible — even if they look related, make them independent at the code level. Reuse is still fine
173. Every refactoring / abstraction / polymorphism should reduce complexity
174. (Duplicate of #154) Shallow call hierarchies → faster debugging
175. Apply techniques only when there's a real use case — don't use patterns just to use them
176. Handle large data volumes at launch time
178. Prerequisites / precondition system
179. Feature unlock / condition system
180. Centralized refresh hook: e.g., always refresh UI data when a view becomes visible (not just on "back" navigation). Timer-based refresh is bad (IO saturation + stale data)
181. Tech debt: deep call chains → hard to trace bugs → more complexity → more bugs
182. Base features must not include extension logic; extensions should call base features
183. When stuck in current logic, step back and try a completely different approach
184. 2D state-condition table
185. 2D condition-feature validation table
186. Classes must not have pointer member variables
187. Any extracted byte stream should be directly deserializable into the target type via template
187b. UE-style relevancy sync: closer objects get more frequent updates. Extend to login queue: higher position = faster status refresh rate. UE also varies sync rate by object type and importance
188. Compare two approaches before choosing. E.g., for iterator-delete: copy-and-iterate vs collect-then-delete — the latter is better (smaller working set)
188b. Client-server interaction: prefer pull over push. Let client send requests and control timing, adapting to its runtime environment. This gives client flexibility to fetch only what it needs
189. CPU spike / jitter poses latent performance risk
190. Low-level systems should not contain business logic (e.g., don't put send-packet conditions in the network layer)
191. Code layering discipline
192. Protobuf field length validation
193. Players on different game nodes sending messages to each other
194. Delete a specific database row
195. Handle individual player network anomalies
196. Pause functionality in games
197. A system should only change when new features are added; otherwise it stays stable. Other systems should never affect mine
198. MMO camera switch to teammate / spectate feature
199. Operating on a player's offline data
200. Data sync after service restart
201. Spectating system
202. Spectate time compression / pause technology
203. "Item already in use" prompt when using an item before previous response arrives
204. Dirty-flag storage: only persist when data has actually changed
205. Validate message list lengths
206. Validate client-sent data sizes
207. Tentative currency deduction (cross-server auth required for final confirmation)
208. Player on one game-scene server sending message directly to a player on another game-scene server
209. Golang login authentication
210. Importing external network data into internal network (security boundary)
211. Copying single-player data into internal network
212. Data sync for various server restart scenarios
213. Graceful server shutdown (final)
214. Login queue using open-source rate limiter
215. Quest type fields must be distinct: guild quests get their own type enum, not shared with daily quest enum. Daily quests should be handled by the daily quest system, not the base quest system
216. Send a signal to server to dump all thread stack traces — ✅ 2026-05-12 first version (signal-handling thread only); see #287 for follow-up
217. Player career: historical operation records and events
218. DB layer should have no business logic — it should only care about storage. (Previous mistake: DB service was creating characters)
~~219. Stateless microservice readiness gate~~ ✅ Done: DependencyGate in node.h, Scene/Gate main.cpp integrated
~~220. Migration PR + CI all green~~ ✅ Done 2026-05-10: PR #11 merged
~~221. Run 1k/2k/5k stress tier~~ ✅ Tooling ready 2026-05-10: tools/scripts/deploy-staging.sh + stress template; gateway-only floor measured 2026-05-11
~~222. Expose login_auth_path_total to Prometheus + Grafana~~ ✅ Done 2026-05-10
223. WeChat / QQ provider real-OAuth sandbox e2e — 🟡 Runbook + offline-mock ready, blocked on real AppId/AppSecret
~~224. legacy-gate-login-enabled feature flag~~ ✅ Done 2026-05-10
225. CompleteAllMissions (GM bulk) vs OnMissionCompletion (normal completion) — looks similar, behaves differently. — ✅ 2026-05-12: divergence comments added in mission.cpp / mission.h
280. Re-login while previous logout's save not yet flushed — ✅ 2026-05-14: three-layer defense shipped — same-node reconnect cleared by EnterScene dropping the UnregisterPlayer marker; cross-node reconnect gated by player_locator 30s lease; save-outran-lease (extreme >30s window) now logs LOG_WARN from HandlePlayerAsyncSaved. New proto field `UnregisterPlayer.logout_initiated_ms` records save-initiation time; new API `PlayerLifecycleSystem::IsSaveInFlight(playerId)` exposes the saving state for callers.
281. P0 wrap-up (2026-05-14):
    - **#70/#125 unified error-code hook** — `error_handling.h` gained `LogErrorContextAndReturn(tag, code, request)`; `SendErrorToClient` / `game_channel.cpp::HandleResponseMessage` (RPC_ERROR receive) / `SendErrorResponse` all wired to log "error_code + proto type + request ShortDebugString + stack" uniformly.
    - **#76 message-tampering HMAC (first slice)** — `GateTokenPayload.hmac_session_key = 4` field + Go login generates 32-byte session key via `crypto/rand`. Follow-ups (gate intake / wire tag / verify / metric) in `docs/design/hmac-message-signing.md`.
    - **#97 unified RPC error reason** — 5 macros in `return_define.h` (`RETURN_ON_ERROR` / `RETURN_FALSE_ON_ERROR` / `SET_ERROR_IF_FAILURE` / `RETURN_IF_TRUE` / `CHECK_REQUEST_PRECONDITIONS` / `CHECK_PLAYER_REQUEST`) all gain `LOG_WARN` with `__FUNCTION__ / __FILE__ / __LINE__ / code`, no more silent error swallowing.
    - **#204/#226 proto-compare-driven dirty-save (first slice)** — new `cpp/libs/engine/core/utils/proto/proto_dirty_compare.h` wrapping `MessageDifferencer::Equals` as `dirty_save::IsEqual()` / `ShouldPersist()`. Follow-ups (snapshot retention component / SavePlayerToRedis fast-path / metric) in `docs/design/proto-compare-dirty-save.md`.
286. Message-ID-based resume-on-reconnect mechanism. Client and server assign monotonically increasing sequence numbers (message IDs) to each business message. After reconnect, the client reports the last acknowledged message ID, and the server replays from there. Design points: (1) bounded ring buffer per session, indexed by message ID, retains the most recent N sent messages, drops or downgrades to "full pull" when out of window; (2) periodic client ACK advances the buffer low-water mark and frees memory; (3) reconnect handshake carries `last_seen_msg_id` — server compares against buffer: hit → replay delta, miss (rolled out) → trigger full-state sync and clear client cache; (4) idempotent dedup by message ID, even if replay overlaps with new pushes; (5) coexists with existing 30s reconnect window (enter_gs_type=3) — operates at the message-stream layer, not session layer. TBD: ID namespace (global vs per-session), buffer-size stress data, alignment with Kafka `gate-{gateId}` ordering.
287. #216 follow-up: actual all-thread stack dump. The 2026-05-12 first version only dumps the signal-handling thread plus the process-wide thread count. True all-thread dumping requires: Linux uses `pthread_kill(tid, SIGRTMIN+x)` to broadcast a dedicated realtime signal; each thread captures `boost::stacktrace` in its own handler into a shared buffer; the main thread collects results. Windows uses `OpenThread + SuspendThread + GetThreadContext + StackWalk64` (needs dbghelp.lib + symbol paths); Windows builds are dev-machine convenience, simpler implementation acceptable. Risk: suspending all threads too long makes watchdog/etcd lease think the node is dead — keep total time < 200ms, or only trigger on confirmed hang. Landing point: `cpp/libs/engine/core/utils/debug/stacktrace_system.h` already has `DumpProcessStackTraceOnSignal` first version; extend that function. Trigger signal stays SIGUSR1 (Linux) / SIGBREAK (Windows).
288. P1 wrap-up (2026-05-14) — all seven P1s closed in one pass:
    - **#273 build version archival** ✅ done — new `cpp/libs/engine/core/build_info/build_info.h` (`__DATE__`/`__TIME__` + injectable `BUILD_GIT_SHA`/`BUILD_BRANCH` macros); `node.cpp::Initialize` prints the banner at startup.
    - **#105 crash logout_time** ✅ done — added `HandleFatalSignal` + `InstallFatalSignalHandlerOnce` in the `node.cpp` anonymous namespace, catches SIGSEGV/SIGABRT/SIGFPE/SIGILL, writes a wall-clock-ms + thread-count + stack-trace dump, then `SIG_DFL` + `raise` so the OS produces the usual core dump. Re-entry guarded with an atomic flag.
    - **#236 illegal-packet counter + kick** ✅ done — new `cpp/libs/engine/core/message_limiter/illegal_packet_counter.h` (`RegisterAndShouldKill` / `Reset` / `ThresholdFromEnv`); `SessionInfo` gains `illegalPacketCount`; `CheckMessageLimit` increments on rate-limit failure and `forceClose` at 50 (env `GATE_ILLEGAL_PACKET_THRESHOLD` tunable).
    - **#68 chat sensitive-word filter (first slice)** ✅ — new `cpp/libs/engine/core/text/sensitive_word_filter.h` (`Load` / `Contains` / `Redact`); chat business chain doesn't exist yet, integration waits for slice C. Full slice plan in `docs/design/chat-sensitive-word-filter.md`.
    - **#250 error aggregation (first slice)** ✅ — new `cpp/libs/engine/core/error_reporter/error_reporter.h` (`Buffer::Record/Drain/Snapshot` + 1024-event ring, drop-oldest); local primitive ready, central reporting backend choice / HTTP push wait for slice C. Full slice plan in `docs/design/error-reporting.md`.
    - **#152 distributed tracing (first slice)** ✅ — new `cpp/libs/engine/core/tracing/trace_context.h` (W3C-compatible 128-bit TraceId + 64-bit SpanId + traceparent parse/serialize + `NewRoot`/`ChildSpan`); log correlation / gRPC interceptor / Kafka header propagation / OTel backend choice wait for slices A–F. Full slice plan in `docs/design/distributed-tracing.md`.
    - **#207 cross-server currency deduction auth** ✅ design doc only — implementation blocked on #48 (cross-server reconnect) + #208 (cross-scene messaging); design captures the 2PC flow, Kafka topic layout, and failure-mode matrix. See `docs/design/cross-server-currency-auth.md`.
    - **#204/#226 slice A (snapshot retention component)** ✅ — new `cpp/libs/services/scene/player/comp/last_persisted_snapshot_comp.h` (`PlayerLastPersistedSnapshotComp { snapshot, saved_at_ms, Replace, HasSnapshot }`); SavePlayerToRedis fast-path integration + Kafka path coordination wait for slice B.
289. Slice A wrap-up (2026-05-15) — five slices advanced in one pass:
    - **#250 slice A (wire existing error sites)** ✅ — `SendErrorToClient` / `game_channel.cpp::HandleResponseMessage` RPC_ERROR branch / `SendErrorResponse` / `client_message_processor.cpp::CheckMessageLimit` (#236 illegal-packet counter) four sites now call `error_reporter::Record(code, tag, message)`. `HandleFatalSignal` (#105) is **deliberately NOT wired** — that path is async-signal-unsafe; calling mutex+deque push from a signal handler trades a recoverable crash for a deadlock. Documented as a trade-off in error-reporting.md.
    - **#152 slice A (TLS trace context + log correlation)** ✅ — new `cpp/libs/engine/thread_context/trace_context_tls.{h,cpp}` provides the `tlsTrace` TLS slot + `ScopedSpan` RAII child-span helper + `TLOG_INFO/WARN/ERROR/DEBUG` macros that auto-prepend `[trace=xxxxxxxx]` (8-char prefix, grep-friendly) before the log message. muduo Logging is untouched. Auto-install of traceparent at RPC entry / propagation outbound waits for slice C.
    - **#204/#226 slice B (SavePlayerToRedis fast-path)** ✅ — `SavePlayerToRedis` entry now does `dirty_save::IsEqual(*message, *snap->snapshot)` and skips when equal; `HandlePlayerAsyncSaved` calls `snap.Replace(message)` after a successful save to refresh the snapshot. First-save (no snapshot) and post-Destroy paths both handled. Kafka DBTask skip path: by skipping the whole `SavePlayerToRedis` function, Kafka emission is skipped too — safe but conservative; per-table fine-grained skip is slice C.
    - **#68 slice A+B (word source + singleton + reload swap)** ✅ — new `cpp/libs/engine/core/text/sensitive_word_filter_singleton.h`, `sensitive_word_filter::Singleton::{Init, Reload, Snapshot, Contains, Redact, Size}`. Source-of-truth shipped as **file-path driven** (env `GATE_SENSITIVE_WORDS_PATH` or `etc/sensitive_words.txt`) rather than Excel-table — intentional decoupling from the in-flight #102 working tree's generated/table dirty files; migration to Excel-driven is a loader swap, the singleton mechanism unchanged. Reload uses atomic shared_ptr swap; in-flight scans complete safely on their own snapshot.
    - **#76 slice A (gate intake placeholder)** ⚠️ partial — `SessionInfo` gained `std::string hmacSessionKey` as the field placement; actual extraction from `GateTokenPayload.hmac_session_key` is NOT wired because it requires regenerating `cpp/generated/proto/common/base/*.pb.h` and that codegen would collide with the in-flight #102 working tree's generated/proto dirty files. Deferred until #102 commits and the working tree is clean. Blocker documented in hmac-message-signing.md.
290. Slice C-mini + slice D wrap-up (2026-05-15):
    - **#250 slice B (Prometheus exporter)** ⚠️ downgraded + merged — cpp side has no prometheus library dependency; adding one is an L-tier cmake/third_party change (would drag dirty working-tree files), out of scope for this slice. Replaced with "events + counters land in the dump file together" via a JSONL header line — three counters (total/dropped/current) sit at the head of each dump, ready for a future cpp-prometheus integration to consume.
    - **#250 slice D (SIGUSR2 dump-to-file)** ✅ — `error_reporter.h` gains `DumpSnapshotToFile(path)` / `DumpSnapshotToDefaultPath()` (JSONL format, escapes `"\bfnrt + \uXXXX` control chars); `node.cpp` adds Linux-only `HandleErrorReporterDumpSignal` + `InstallErrorReporterDumpHandlerOnce`, SIGUSR2 triggers a write to `logs/error_reporter_dump_<yyyymmdd_HHMMSS>.jsonl`. Windows has no SIGUSR2, so Ctrl+Break (SIGBREAK) triggers both the stack dump and the error_reporter dump (piggy-backed in `HandleDiagnosticSignal`).
    - **#152 slice C-mini (RPC entry auto-install trace)** ✅ — `game_channel.cpp::ProcessMessage` (unified entry for every RPC handler dispatch) now runs `tracing::tlsTrace = tracing::NewRoot()` first, so every `TLOG_*` log inside a single RPC handler carries the same trace_id. Cross-process trace propagation (incoming traceparent parse / outgoing write) waits for slices C/D. This step closes "in-process trace consistency" — grep `[trace=xxxxxxxx]` pulls all logs belonging to one RPC chain.
291. #76 slice A wrap-up (2026-05-16) — #102 committed, codegen safe to run:
    - **codegen** ran (`proto-gen-run`) cleanly: `cpp/generated/proto/common/base/message.pb.{h,cc}` gains `GateTokenPayload::hmac_session_key()` accessor; `go/proto/common/base/message.pb.go` gains `HmacSessionKey []byte` field; also picks up the previously-missed `go/proto/common/component/player_comp.pb.go` `UnregisterPlayer.logout_initiated_ms` (#280 derivative) + sync of `generated/proto/{_unified,db,login}/` three mirror dirs.
    - **Go side actual assignment** ✅ — `go/login/internal/logic/pkg/loginqueue/gatetoken.go`: `crypto/rand.Read` generates a 32-byte session key, assigned directly to `payload.HmacSessionKey` (placeholder TODO comment removed). `go vet` exit=0 verified.
    - **Gate-side actual intake** ✅ — `cpp/nodes/gate/handler/rpc/client_message_processor.cpp::HandleClientTokenVerify` after expiry check passes and before `session.verified = true`: `session.hmacSessionKey.assign(payload.hmac_session_key())` + `IllegalPacketCounter::Reset(session.illegalPacketCount)`. Empty key drops to an empty `std::string` → gate falls back to adler32-only path → **fully backward compatible**.
    - **message_id 138 (LoginPreGateQueryQueueStatus)** ✅ — already in your `708d54507` commit with the #102 series. This round's codegen did NOT re-modify `proto/message_id.txt`, confirming no further action needed.
    - **Remaining #76 slices B+C+D+E** (wire-format `hmac_tag` field, client SDK matching, gate-side verify, `gate_hmac_mismatch_total` metric) follow `docs/design/hmac-message-signing.md` — each is independent work, none blocks the server running today.
292. Cross-server / rollback / server-merge audit + gap-fix proposals (2026-05-17):
    - **Goal**: You said "继续做跨服回档合服". After surveying I realized **not to design from scratch** — existing infra is more complete than expected (`tools/merge_zone/` is already 538 lines, `rollback_logic.go` is 394 lines, `zone_data_rollback.md` / `single_player_rollback.md` already written). I pivoted to "gap analysis + fix proposals".
    - **Audit** ✅ `docs/design/cross-server-rollback-merge-audit.md` — surveyed: cross-server routing (Data Service `RemapHomeZoneForMerge`), single-player rollback (`RollbackPlayer`), full-zone rollback (`RollbackZone` two-phase incl. orphan cleanup), merge tooling (`tools/merge_zone/` 5-step flow + `dev_tools.ps1 merge-zone` entry). **Real gaps** listed in 12 items prioritized P0/P1/P2/P3.
    - **Cross-server rollback gap-fixes** ✅ `docs/design/cross-server-rollback-gap-fixes.md` — 4 real gaps: P0-E (MySQL backup CronJob K8s YAML template), P1-B (cross-server node crash state rollback — recommend extending `transaction_log` with more op types + replay mechanism + 3 item-dup risks), P2-A (cross-zone `RollbackPlayer` GM tool wrapper), P2-C/D (Kafka offset reset + `k8s-zone-rollback` one-button script). Each with slice breakdown.
    - **Server-merge gap-fixes** ✅ `docs/design/server-merge-gap-fixes.md` — 5 real gaps: P0-G (nickname conflict — recommend G2 forced-rename, but **cannot add a 5th `enter_gs_type` value** per CLAUDE.md §9, so use `force_rename_required` flag + client-side check), P0-J (resource audit — verify mail / friend / auction / chat / guild-application etc. all migrate), P1-I (merge-zone-runbook + checklist), P2-K (inconsistency detection script), P3-H (player notice).
    - **Honestly NOT done in this round** (blockers documented): K8s CronJob YAML files (waiting for ops namespace/secret conventions), `transaction_log` op-type extension (waiting for backend/designer agreement on op list), `dev_tools.ps1` new commands (can't validate K8s locally), `PlayerStatusComp.force_rename_required` field (waiting for next clean codegen window), client UI changes (out of scope), `audit_resources.go` implementation (needs proto/ resource survey first).
293. Finish the Java version of the persistent player inbox v1 (GM sanction domain) (logged 2026-10-19; Java repo `D:\luyuan\xuanming-server-mmo` 〔2026-12-08 correction: the local checkout of `luyuan-java/xuanming-server-mmo`; associated repos are located by GitHub address, not by drive path (AGENTS §9)〕, everything uncommitted in the working tree; the PARITY inbox row (line 171) and this repo's PROGRESS are not updated yet; sources: `docs/design/player-inbox-service.md` §12, handoff §6.4, the 12 "Java must align" items in the PARITY inbox row):
    - **Verified** ✅ No contract re-sync needed: game-proto's inbox protos (Ack `scene_node_id = 6`, audit fields 10–15, FORCE_VOID, VoidMode / force_verdict) and the tip segment already match this repo's working tree byte for byte (landed in cea4d88).
    - **Written, game-inbox module compiles (no tests written or run)** ✅ game-player-store: `player_state.inbox_ledger = 10` plus shared read-only `InboxLedgerRules` (ring capacity 32 as the single constant); game-api: `PlayerInboxService` / `SceneInboxService`, groups inbox / scene-inbox, `SceneNodeInfo.inbox_consumer_enabled = 11`; game-discovery: `RedisKeys.inboxMaintenanceLeader()`; new module game-inbox: mix64 sharding, fencing (R = player table owner_epoch), enqueue (in-lock dedup before the full check, ATTACH_DEBT rejected at startup), Fetch / Ack, VoidItem normal and FORCE_MISMATCH four-condition proof, reconcile (stride 4, 16 rounds, truncation counter, per-shard tally, gap predicate), notify backoff (30s–30min, node_missing settles after 1 hour), Redis leader lease, write-time gate (reads live scene nodes' consumer flag), admin HTTP `/admin/inbox/players/...` (own token `GAME_INBOX_ADMIN_TOKEN`).
    - **Written, not compiled** ⚠️ game-scene: `inbox/` InboxRules / InboxLedger / PlayerInboxRuntime / InboxConsumers (block / unblock executors only) / DubboInboxTransport / InboxService (decision order, drop-and-refetch when the gate fails on reply, halt on Ack InvalidParameter, best-effort ack on leave, no retry on STALE for halted domains) / SceneInboxProvider; `world/InboxHooks`; ScenePlayer, SceneWorld (new constructor overload + four hook points), PlayerBattleService.clearFreeze, SceneNodeProperties.InboxSettings, SceneRpcServer.export overload.
    - **Remaining**: (1) SceneNode wiring (build InboxService, 1 s tick, export SceneInboxProvider, publish the consumer flag in the node directory, validate the ledger on load, close the transport on shutdown) and the `inbox:` block in game-scene application.yaml (consumer-enabled: false); (2) game-data RestoreBuilder keeps the current inbox_ledger on rollback (same as blocked_types) + test; (3) guard-test registrations: NamespaceLiteralGuardTest CODE_IDENTITY ("game-inbox-scene", "game-scene-inbox") and GOLDEN_JDBC_URLS (game-inbox); if added to start-slice, bump the process count in LocalSliceOrderTest / SliceScriptsTest; (4) tests: shard golden values (same as Go `TestRowShard`), fence / ack / void / proof / registry / backoff unit tests, H2 store cases, scene state-machine cases; (5) docs: fix the debt section of Java `docs/porting/data-ops-spec.md` to go through the inbox (D13), architecture.md module table, PARITY line 171; (6) run `./mvnw -B clean install` per the Java AGENTS (no MySQL / Redis / Docker on this machine at the time, so real-DB integration was not run).
    - Detailed handoff: sibling-session note `java-inbox-progress-20261019.md`.
