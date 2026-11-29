# 阻挡点贴近寻路（Approach Pathfinding）技术设计方案

> 日期：2026-11-28  
> 适用仓库：`mmorpg-client`（Unity 客户端）、`xuanming-server-mmo-cpp`（C++ 权威服务端）、`xuanming-server-mmo`（Java 并行服务端）、`xuanming-server-mmo-python`（Python 服务端）  
> 关联文档：[场景导航网格管线](scene-navmesh-pipeline.md)

---

## 1. 需求分析

### 1.1 问题现象
在经典回合制 MMORPG 中，玩家点击湖泊中心、建筑屋顶、山体障碍、地图边界外或不连通的对岸时，角色应自动走向**从玩家当前位置可达的连通区域内，离鼠标点击点欧氏距离最近的可走点**（点湖心→走最近岸边；点屋顶→走最近屋檐/门口；点孤岛对岸→走己方最近岸边），且点击地面反馈光圈应落在最终实际可走的落点上。

当前项目存在以下缺口：
1. **客户端栅格导航（`TianyongNavigationGrid`，覆盖当前全部在线正式地图）**：原有 `FindNearestWalkable` 搜索半径写死 8 格（月汐湾仅 4 米，主城/青岚镇/水车庭院仅 8 米），按方形环取首个命中格（非真欧氏最近，偏向左下角），且不判断连通性（命中孤岛格会导致 A\* 返回空路径，角色原地不动）；同时其 A\* `open` 列表为线性扫描，在 `island`（587×427）等大图遇到不可达搜索时有单帧卡顿风险。
2. **客户端手绘 NavMesh 导航（`AuthoredNavMeshNavigation`，地图 `26000` / `26008`）**：`FindPath` 严格拒绝非可走目标与 `PathPartial`，点击任何阻挡即弹「目标不可到达」。
3. **服务端（C++ / Java / Python）**：玩家点击寻路虽然跑在客户端，但服务端后续的怪物 AI 追击、NPC 交互靠拢、组队/任务自动寻路、机器人自动化测试均会遇到“目标偏移点落进墙体/阻挡/对岸孤岛”的场景，需要在三套服务端提供口径一致的贴近寻路能力。

### 1.2 核心约束与非目标
- **绝不放松现有防穿墙与精确契约**：
  - `ValidateMove` / `trace`（反作弊移动裁决）继续严格沿直线截断在撞墙前（回缩 `0.05m`），绝不自动吸附穿墙。
  - 精确 `FindPath` / `findPath` / `find_path`（以及组队归队跨孤岛拒绝校验 `sameConnectedDomain`）保持严格语义，不可达时仍返回空/失败。
  - 客户端 `TryFindNearestWalkable`（服务端非法纠偏脱困）保持既有有界搜索，不破坏远距离越界回出生点的既定契约。
- **零协议改动**：玩家点击移动仍由客户端产出合法路径点并沿既有 `MoveStartC2S` / `MoveSyncC2S` / `MoveStopC2S` 上报，所有路段严格满足可走与线段无阻挡，不会触发服务端 `MoveAck` 回拉。
- **双形态兼容**：客户端实现严格纯主线程零线程池、零额外第三方依赖，兼容微信/抖音小游戏（WebGL2）与 iOS/Android App（IL2CPP）。

---

## 2. 思想分析

### 2.1 为什么采用“双接口并存（严格 + 贴近）”
寻路在游戏里天然承担两种截然不同的业务意图：
1. **精确校验型（Strict）**：“两点是否真的连通？角色能否精确到达此点？”——用于防外挂校验、跨孤岛传送门禁、导航烘焙回归验真。失败必须 fail-closed。
2. **意图靠拢型（Approach）**：“玩家/AI 想去这个方向或靠近这个物体，即使目标点本身在障碍里，也请走到我能到达的离它最近的地方。”——用于鼠标点地、AI 追击贴边、NPC/交互物靠近。

将两者拆成 `FindPath` 与 `FindApproachPath`，既保留了安全边界的零回归，又让调用方意图一目了然（遵循单一职责与 fail-closed 原则）。

### 2.2 Recast/Detour 的原理解构与避坑
在 Recast/Detour 中，“点阻挡走最近可走点”并非单个黑盒接口，而是由 **`findNearestPoly` + `findPath(DT_PARTIAL_RESULT)` + `closestPointOnPoly` + `findStraightPath`** 组合完成；但在工程实践中直接套用有两大经典陷阱：
1. **Detour `findNearestPoly` 128 多边形硬截断**：查看本仓 `third_party/ue5navmesh/Private/Detour/DetourNavMeshQuery.cpp` 第 1084 行可见 `dtPolyRef polys[128]`，当阻挡区很大、传入较大的 `extents` 时，`queryPolygons` 只会截取遍历顺序前 128 个多边形并丢弃真正最近的多边形。
2. **孤岛吸附偏移**：若 `findNearestPoly` 命中不连通的孤岛多边形 `P_island`，再调用 `findPath` 的 `DT_PARTIAL_RESULT` 只是朝 `P_island` 逼近，在非凸海峡/L 形孤岛场景下未必是离原始点击点 `T` 欧氏距离最近的点。

**本质解法**：**加载期预计算连通分量 + 查询期在起点连通分量内做无截断几何最近点投影**。
- 预计算只在地图加载时执行一次，内存仅为每格/每面一个 `int` 编号，运行期纯只读（天然满足多线程/并发只读复用与 Actor 状态隔离）。
- 查询期先 O(1) 判定快速路径（目标可走且同连通域直接走原 `FindPath`），只有命中阻挡或异域时才在起点所属连通域内求全局欧氏最近点。

---

## 3. 设计分析与最终方案

### 3.1 栅格位图模式（客户端 `TianyongNavigationGrid` + C++ `strictMask` + Java `CurrentMapNavigation` + Python `mask`）

1. **加载期 4-连通域预标记**：
   - 对所有有效可走格执行 BFS，写入 `domainIds[row * cols + col]`（不可走为 `0`，连通域编号从 `1` 递增）。
   - **数学等价性证明**：客户端 A\* 虽然允许 8 方向移动，但对角移动严格要求两个相邻正交格同时可走（禁穿角）。因此任意合法对角步 `(x,z)->(x+1,z+1)` 必然存在等价的 4-邻两步 `(x,z)->(x+1,z)->(x+1,z+1)`，**8-邻无穿角的可达等价类与 4-连通分量严格一致**。
2. **连通域内欧氏保界环扩（Exact Euclidean Expanding-Ring Search）**：
   - 取目标点 `T` 对应的种子格 `(cx, cz)`（越界时夹持到 `[0..W-1, 0..H-1]`），令 `startDomain = domainIds[startCell]`。
   - 按切比雪夫环半径 `r = 0, 1, 2, ...` 向外扩展，遍历环上位于网格边界内的格：
     - 仅考察 `domainIds[cell] == startDomain` 的格，计算该格中心世界坐标到原始 `T` 的水平欧氏距离平方 `distSq`；
     - 若 `distSq < bestDistSq`，或 `|distSq - bestDistSq| <= eps` 且离 `start` 更近（**等距平局破除：优先不绕背**），更新 `bestCell` 与 `bestDistSq`；
     - **几何提前终止下界**：由于环 `r` 上任意格中心与被夹持种子格的坐标差在至少一个轴上 `>= r` 格，一旦找到首个合法候选并满足 `(r - 1) * cellSize > sqrt(bestDistSq)`（考虑 `T` 与种子格心偏移，直接以环到 `T` 的精确轴向最小距离平方 `ringMinDistSq > bestDistSq` 判定更严谨），即可证明后续更大环不可能出现更近格，立即停止！
   - 性能：常规点阻挡（半径 5~20 格）只检查百至千格（< 0.02 ms）；即使点击全图最远孤岛，最坏情况也只扫描一次整型数组（~0.5 ms）。
3. **落点与路径合法性**：
   - 目标在有效区内且同连通域且可走：保留精确目标点 `T`；
   - 目标阻挡/越界/孤岛：取 `bestCell` 的有效格中心 `CellToWorld(bestCell)`（天然距阻挡边界至少半格，避开胶囊体擦边与服务端 `ValidateMove` 边界误差）；
   - 若 `bestCell == startCell` 且起点到格心距离极小（`<= 0.05m`），返回单点 `[start]` 表示已处于最近可达位；
   - 客户端 `TianyongNavigationGrid` 将 A\* `open` 列表从 O(N) 线性查找替换为纯数组二叉最小堆，消除大图路径搜索卡顿。

### 3.2 NavMesh / Recast 模式（C++ `dtNavMesh` + Java `ServerNavMeshQuery` + Python `NavigationMesh` + Unity `AuthoredNavMeshNavigation`）

1. **C++（`NavComp` + `NavQuerySystem::FindApproachPath`）**：
   - `LoadNavFile` 在 `navMesh` 加载完成后一次性遍历全部 tile 和多边形邻接边（含跨 tile portal 边），BFS 写入 `NavComp::polyDomainIds`（`std::unordered_map<dtPolyRef, int>`，零裸指针）。
   - 查询 `FindApproachPath(nav, from, to, outPath)`：
     - 校验 `from` 与 `to` 为有限坐标；`SnapToMesh(nav, from)` 拿到 `startRef`、`startPos` 及 `startDomain`。
     - 若 `nav.strictMask`：走 §3.1 的 `maskDomainIds` 欧氏保界环扩 + `FindPath`（并保留 `FindVersionedMaskPath` 兜底）。
     - 若非 `strictMask`（`authoredFlat` 或传统 Detour 网格）：
       - 快速路径：若 `to` 可直接 `SnapNav` 且 `polyDomainIds[endRef] == startDomain`，直接走 `FindPath`。
       - 否则遍历 `navMesh` 的所有 tile，先用 tile AABB `(header->bmin, header->bmax)` 到 `targetNav` 的最小水平/三维距离平方剪枝；对未剪枝 tile 内所有 `polyDomainIds[ref] == startDomain` 的多边形，调用 `navQuery.closestPointOnPoly(ref, targetNav, cand)`（`authoredFlat` 强制校验 `authoredBounds` 与 `groundY`），取欧氏距离最小者（等距优先离 `startPos` 更近）。
       - **边界防擦墙内缩**：由于 `closestPointOnPoly` 落点位于多边形外边界线上，浮点舍入可能导致 `SnapNav` 或 `raycast` 误判越界；若直接对 `bestPt` 寻路失败，则沿 `bestPt -> 多边形重心` 按 `{0.02, 0.05, 0.1, 0.2}` 试探内缩点并寻路，确保输出路径每段均可通过 `ValidateMove`！
2. **Java（`NavMeshQuery` / `ServerNavMeshQuery` + `CurrentMapNavigation`）**：
   - `NavMeshQuery` 构造时预计算 `surfaceDomains`（面连通域映射，仅走合法可通行邻边），新增 `nearestReachablePoint(long startReference, Vec3 target, Filter filter)`，遍历 `orderedSurfaces` 按 AABB 剪枝求同连通域精确最近地表点（本身不截断 128 面）。
   - `ServerNavMeshQuery` 新增 `findApproachPath(Position from, Position to)`：先 `place(from)`，快速路径走原 `findPath`，否则调 `nearestReachablePoint`（并在边界微内缩兜底）后寻路。
   - `CurrentMapNavigation` 复用已有的 `connectedDomains` 字段，新增 `findNearestReachable(Vec3 from, Vec3 target)` 与 `findApproachPath(Vec3 from, Vec3 target)`（欧氏保界环扩 + 最小堆 A\* + 格线拉直平滑，所有段保证 `trace` 不被阻挡）。
3. **Python（`NavigationMesh.find_approach_path`）**：
   - 加载时预计算 `_mask_domains`（4-连通）与 `_poly_domains`（portal 连通），逻辑与 C++ 一一对齐：快路径走 `find_path`，否则在起点连通域内求欧氏最近点并校验每段 `validate_move`。
4. **Unity 手绘地图（`AuthoredNavMeshNavigation.FindApproachPath`）**：
   - `Activate()` 时懒构建（随 `Deactivate/Dispose` 释放）基于 `NavMesh.CalculateTriangulation()` 的扁平三角网连通分量（顶点按 1mm 量化焊接，识别共享边邻接），先找到包含 `start` 的连通分量；
   - 查询时优先走原 `FindPath(start, target)`；若失败则在起点连通分量内计算 `target` 到每个三角形的精确最近点（按离 `target` 距离排序取前若干候选），对候选点及微小内缩点校验 `IsWalkable` 后走原 `FindPath(start, safePoint)`（自动通过 `NavMesh.Raycast` 逐段验真）；若三角网为空则退化到分级半径 `NavMesh.SamplePosition` + `NavMesh.CalculatePath(PathPartial)` 兜底。
   - `TianyongPlayerController.PlanPath` 改为调用 `_navigation.FindApproachPath(feet, feetDestination)`：返回 `Count >= 2` 正常寻路并在 `_path[^1]` 放点击光圈；返回 `Count == 1` 表示已位于最近可达点，静默停步不弹错误 Toast；仅 `Count == 0` 且 `IsAuthoredFlat` 时提示「目标不可到达」。

---

## 4. 漏洞分析（边界与风险排查）

| 序号 | 潜在漏洞 / 风险 | 根因 | 防护措施 |
|---|---|---|---|
| 1 | 跨孤岛瞬移/反外挂逻辑被放宽 | 若直接修改 `FindPath` 或 `ValidateMove`，`TeleportWithinScene` 或移动校验会错误放行不可达点 | 严守“双接口并存”，原 `FindPath` / `ValidateMove` / `TryFindNearestWalkable` 一字不动，仅新增 `FindApproachPath` |
| 2 | Detour `findNearestPoly` 128 多边形截断 | `DetourNavMeshQuery.cpp` 内固定 `polys[128]` 栈数组，大搜索盒会漏掉真正最近的多边形 | C++/Java/Python 均在起点连通域内按 tile/surface AABB 剪枝精确遍历，不依赖大半径 `findNearestPoly` |
| 3 | 贴墙边缘点浮点误差导致寻路或步进被拒 | `closestPointOnPoly` 返回多边形外边线精确点，遇 `<=0.02m` 容差或 `Raycast` 容易误判出界 | 栅格用有效格中心（自带安全裕度）；NavMesh 对边线落点沿多边形重心试探微小内缩并经 `FindPath` / `ValidateMove` 二次验真 |
| 4 | 玩家已站在最近可达岸边再点湖心 | 起点与最近落点重合（路径仅 1 点），若按“寻路失败”处理会误弹「目标不可到达」 | 区分“已达最近点（`Count == 1`）”与“非法起点/无路径（`Count == 0`）”，前者静默停步，不弹报错 |
| 5 | 环扩搜索在地图外点击时多跑越界循环或漏判最近点 | 点击坐标超出地图矩形时，直接用 `rawTarget` 格号会越界；用 `margin=2f` 过早裁剪会偏移方向 | 搜索种子格夹持在 `[0..W-1, 0..H-1]`，距离计算始终用未偏移的目标点坐标，环终止条件使用点到环边界的精确最小距离下界 |
| 6 | 大图（如 `island` 587×427）WebGL 单线程卡顿 | 原 `TianyongNavigationGrid` A\* 用 `List<Vector2Int>` O(N) 扫描选最小 f | 替换为纯数组二叉最小堆（O(log N)），且先做 O(1) 连通域验证保证不会对不可达目标做全图盲搜 |
| 7 | `TianyongPlayerController` 边界 2m 夹持导致走不到贴边落点 | `MoveInDirection` 对 `TianyongNavigationGrid` 有 `ClampToMap(..., 2f)` | `PlanPath` 维持既有的 `ClampToMap(feetDestination, 2f)`，使点击点与电机夹持口径一致，不会贴边原地踏步 |
| 8 | C++ 裸指针成员门禁 / 坐标换轴错误 | `NavComp` 若存 `const dtMeshTile*` 成员会触发 `no-raw-pointer-member` 门禁；服务器 Z-up 与导航 Y-up 易混淆 | `NavComp` 仅存 `std::vector<int>` 与 `std::unordered_map<dtPolyRef, int>` 值容器；全部坐标转换收口在 `nav_query.cpp` 的 `ToNav`/`ToServer` |

---

## 5. 步骤分析与执行步骤

1. **文档落盘**：写入本设计文档并执行 `python tools/scripts/gen_docs_index.py` 更新索引。
2. **Unity 客户端（`mmorpg-client`）**：
   - `IMapNavigation.cs` 新增 `FindApproachPath`；
   - `TianyongNavigationGrid.cs` 增加 4-连通域预计算、最小堆 A\* 与欧氏保界环扩 `FindApproachPath`；
   - `AuthoredNavMeshNavigation.cs` 增加基于三角网连通分量投影 + `CalculatePath` 兜底的 `FindApproachPath`；
   - `TianyongPlayerController.cs` 在 `PlanPath` 接入 `FindApproachPath` 并区分 `Count == 1` 与 `Count == 0`；
   - 在 `TianyongNavigationGridTests.cs` 与 `AuthoredNavMeshNavigationTests.cs` 补充大阻挡、欧氏最近、孤岛、边界外与原严格契约回归单测；
   - 运行 `pwsh -File tools/client_compile_check.ps1` 验证编译通过。
3. **C++ 服务端（`xuanming-server-mmo-cpp`）**：
   - `nav_comp.h` 增加 `maskDomainIds` 与 `polyDomainIds`；
   - `navigation.cpp` 在加载网格/掩码后预计算连通域；
   - `nav_query.h/.cpp` 新增 `NavQuerySystem::FindApproachPath`（兼顾 `strictMask`、`authoredFlat` 与传统 `dtNavMesh`）；
   - `festival_navigation_test.cpp` 补充大阻挡/孤岛/越界/每段 `ValidateMove` 校验单测；
   - 运行 `test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`，串行构建 `scene` + `bag_test` 并运行 gtest。
4. **Java 服务端（`xuanming-server-mmo`）**：
   - `NavMeshQuery.java` 增加连通域预计算与 `nearestReachablePoint`；`ServerNavMeshQuery.java` 增加 `findApproachPath`；
   - `CurrentMapNavigation.java` 复用 `connectedDomains` 增加 `findNearestReachable` 与 `findApproachPath`；
   - 补齐 `ServerNavMeshQueryTest.java` 与 `CurrentMapNavigationTest.java` 单测；
   - 运行 `./mvnw.cmd -B -pl game-navigation,game-scene -am test` 并更新 `PARITY.md`。
5. **Python 服务端（`xuanming-server-mmo-python`）**：
   - `src/xuanming/data/navigation.py` 增加连通域预计算与 `find_approach_path`；
   - `tests/test_navigation.py` 补充大阻挡/孤岛/严格契约回归单测；
   - 运行 `pytest tests/test_navigation.py`。
