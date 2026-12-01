#include "nav_query.h"

#include <algorithm>
#include <array>
#include <cmath>
#include <deque>
#include <limits>
#include <utility>

#include "Detour/DetourNavMeshQuery.h"

#include "modules/scene/comp/scene_comp.h"
#include "proto/scene/scene_info.pb.h"
#include "spatial/comp/nav_comp.h"
#include "spatial/constants/nav.h"
#include "spatial/manager/scene_nav.h"
#include "thread_context/ecs_context.h"
#include "table/code/basescene_table.h"

namespace
{

// 吸附搜索范围(导航坐标系):水平 ±2m、垂直 ±4m。
// 水平给到 2m 是容忍客户端 mask 格粒度(2m)带来的边界误差;
// 垂直放宽是因为服务器侧 z(高度)在平面场景里恒为 0 附近。
constexpr dtReal kSnapExtents[3] = {2.0, 4.0, 2.0};

// raycast 途径多边形缓冲。天墉城 400x300 对角线也用不满,溢出时
// Detour 返回 DT_BUFFER_TOO_SMALL,按撞墙保守处理。
constexpr int kMaxRaycastPolys = 256;

// 撞墙后从阻挡点往回缩的距离,避免 clamp 出的位置恰好骑在网格边缘、
// 下一次吸附落到墙对面。
constexpr dtReal kHitPullback = 0.05;
// Unity 碰撞地面顶面 -0.05m 加 CharacterController skinWidth 会改变脚底 Y；
// 只容忍有限地面偏移，接受后统一投影为服务器地平面，水平精度仍为 2cm。
constexpr dtReal kFestivalGroundTolerance = 0.2;

struct NavVec
{
	dtReal v[3];
};

// 服务器 Z-up → 导航(Unity)Y-up,见 nav_query.h 头注释。
NavVec ToNav(const Location& in)
{
	return NavVec{{in.y(), in.z(), in.x()}};
}

void ToServer(const dtReal* nav, Location& out)
{
	out.set_x(nav[2]);
	out.set_y(nav[0]);
	out.set_z(nav[1]);
}

bool SnapNav(NavComp& nav, const NavVec& in, dtPolyRef& outRef, NavVec& outPos)
{
	if (!std::isfinite(in.v[0]) || !std::isfinite(in.v[1]) || !std::isfinite(in.v[2]) ||
		(nav.strictMask && (!nav.mask.Contains(in.v[0], in.v[2]) ||
		 std::abs(in.v[1]) > kFestivalGroundTolerance)) ||
		(nav.authoredFlat && (!nav.authoredBounds.Contains(in.v[0], in.v[2]) ||
		 std::abs(in.v[1] - nav.authoredBounds.groundY) > 0.02))) return false;
	const dtQueryFilter filter;
	outRef = 0;
	const dtStatus status = nav.navQuery.findNearestPoly(
		in.v, kSnapExtents, &filter, &outRef, outPos.v);
	bool accepted = dtStatusSucceed(status) && outRef != 0 && (!nav.strictMask ||
		(nav.mask.Contains(outPos.v[0], outPos.v[2]) && std::abs(outPos.v[0] - in.v[0]) <= 0.02 &&
		 std::abs(outPos.v[2] - in.v[2]) <= 0.02 && std::abs(outPos.v[1]) <= 0.02));
	if (accepted && nav.authoredFlat)
		accepted = nav.authoredBounds.Contains(outPos.v[0], outPos.v[2]) &&
			std::abs(outPos.v[0] - in.v[0]) <= 0.02 && std::abs(outPos.v[1] - in.v[1]) <= 0.02 &&
			std::abs(outPos.v[2] - in.v[2]) <= 0.02 &&
			std::abs(outPos.v[1] - nav.authoredBounds.groundY) <= 0.02;
	if (accepted && nav.strictMask) outPos.v[1] = 0;
	return accepted;
}

// 新版小网格的 Detour 漏斗可令边界拐点穿出严格位图。只有 Detour 已证实拓扑连通，
// 才沿同一份位图尝试四邻格心路线；每一段仍必须通过正式移动的位图与 Detour 射线校验。
bool FindVersionedMaskPath(NavComp& nav, const Location& start, const Location& end,
	std::vector<Location>& outPath)
{
	const auto& mask = nav.mask;
	const int total = mask.columns * mask.rows;
	constexpr int kMaxSearchCells = 1048576;
	if (total > kMaxSearchCells) return false;

	auto index = [&mask](const Location& point) {
		const int col = static_cast<int>(std::floor((point.y() - mask.minX) / mask.cellSize));
		const int row = mask.rows - 1 - static_cast<int>(std::floor((point.x() - mask.minZ) / mask.cellSize));
		return row * mask.columns + col;
	};
	const int first = index(start), goal = index(end);
	Location accepted;
	if (first == goal)
	{
		if (!NavQuerySystem::ValidateMove(nav, start, end, accepted)) return false;
		outPath = {start, end};
		return true;
	}

	auto location = [&](int cell, Location& point) {
		if (cell == first) { point = start; return true; }
		if (cell == goal) { point = end; return true; }
		double x0, x1, z0, z1;
		if (!mask.CellBounds(cell % mask.columns, cell / mask.columns, x0, x1, z0, z1)) return false;
		point.set_x((z0 + z1) / 2);
		point.set_y((x0 + x1) / 2);
		point.set_z(0);
		return true;
	};
	std::vector<int> parent(total, -1);
	std::deque<int> pending{first};
	parent[first] = first;
	constexpr std::array<std::pair<int,int>, 4> kSteps{{{1,0}, {-1,0}, {0,1}, {0,-1}}};
	while (!pending.empty() && parent[goal] == -1)
	{
		const int current = pending.front();
		pending.pop_front();
		Location point;
		if (!location(current, point)) continue;
		for (const auto& [dx, dy] : kSteps)
		{
			const int col = current % mask.columns + dx, row = current / mask.columns + dy;
			if (!mask.Cell(col, row)) continue;
			const int next = row * mask.columns + col;
			if (parent[next] != -1) continue;
			Location target;
			if (!location(next, target) || !NavQuerySystem::ValidateMove(nav, point, target, accepted)) continue;
			parent[next] = current;
			pending.push_back(next);
		}
	}
	if (parent[goal] == -1) return false;
	for (int cell = goal; cell != first; cell = parent[cell])
	{
		Location point;
		if (!location(cell, point)) { outPath.clear(); return false; }
		outPath.push_back(point);
	}
	outPath.push_back(start);
	std::reverse(outPath.begin(), outPath.end());
	return true;
}

constexpr double kApproachArrivalEpsilonSq = 0.05 * 0.05;
constexpr size_t kMaxApproachCandidates = 8;

struct ApproachPolyCandidate
{
	dtPolyRef ref = 0;
	NavVec point{};
	NavVec centroid{};
	double distSq = 0;
	double startDistSq = 0;
};

bool IsFiniteLocation(const Location& loc)
{
	return std::isfinite(loc.x()) && std::isfinite(loc.y()) && std::isfinite(loc.z());
}

double HorizontalDistSqServer(const Location& a, const Location& b)
{
	const double dx = a.x() - b.x();
	const double dy = a.y() - b.y();
	return dx * dx + dy * dy;
}

double NavDistSq(const NavVec& a, const NavVec& b, bool flatOnly)
{
	const double dx = a.v[0] - b.v[0];
	const double dz = a.v[2] - b.v[2];
	if (flatOnly) return dx * dx + dz * dz;
	const double dy = a.v[1] - b.v[1];
	return dx * dx + dy * dy + dz * dz;
}

double TileAabbDistSq(const NavVec& p, const dtReal* bmin, const dtReal* bmax, bool flatOnly)
{
	auto axisGap = [](double v, double lo, double hi) {
		return v < lo ? lo - v : (v > hi ? v - hi : 0.0);
	};
	const double gx = axisGap(p.v[0], bmin[0], bmax[0]);
	const double gz = axisGap(p.v[2], bmin[2], bmax[2]);
	if (flatOnly) return gx * gx + gz * gz;
	const double gy = axisGap(p.v[1], bmin[1], bmax[1]);
	return gx * gx + gy * gy + gz * gz;
}

void BuildMaskDomains(NavComp& nav)
{
	nav.maskDomainIds.clear();
	if (!nav.strictMask || !nav.mask.ValidGeometry()) return;
	const int cols = nav.mask.columns;
	const int rows = nav.mask.rows;
	const size_t total = static_cast<size_t>(cols) * static_cast<size_t>(rows);
	nav.maskDomainIds.assign(total, 0);
	std::vector<int> queue;
	queue.reserve(total);
	int nextLabel = 0;
	auto isDomainCell = [&nav](int col, int row) {
		double x0, x1, z0, z1;
		return nav.mask.Cell(col, row) && nav.mask.CellBounds(col, row, x0, x1, z0, z1);
	};
	constexpr std::array<std::pair<int, int>, 4> kDirs{{{1, 0}, {-1, 0}, {0, 1}, {0, -1}}};
	for (int row = 0; row < rows; ++row)
	{
		for (int col = 0; col < cols; ++col)
		{
			const size_t startIdx = static_cast<size_t>(row) * cols + col;
			if (nav.maskDomainIds[startIdx] != 0 || !isDomainCell(col, row)) continue;
			nav.maskDomainIds[startIdx] = ++nextLabel;
			queue.clear();
			queue.push_back(static_cast<int>(startIdx));
			for (size_t q = 0; q < queue.size(); ++q)
			{
				const int cur = queue[q];
				const int cc = cur % cols;
				const int cr = cur / cols;
				for (const auto& [dc, dr] : kDirs)
				{
					const int nc = cc + dc;
					const int nr = cr + dr;
					if (!isDomainCell(nc, nr)) continue;
					const size_t nextIdx = static_cast<size_t>(nr) * cols + nc;
					if (nav.maskDomainIds[nextIdx] != 0) continue;
					nav.maskDomainIds[nextIdx] = nextLabel;
					queue.push_back(static_cast<int>(nextIdx));
				}
			}
		}
	}
}

void BuildPolyDomains(NavComp& nav)
{
	nav.polyDomainIds.clear();
	const dtNavMesh& mesh = nav.navMesh;
	const dtQueryFilter filter;
	std::vector<dtPolyRef> queue;
	int nextLabel = 0;
	for (int tileIndex = 0; tileIndex < mesh.getMaxTiles(); ++tileIndex)
	{
		const dtMeshTile* tile = mesh.getTile(tileIndex);
		if (!tile || !tile->header) continue;
		const dtPolyRef base = mesh.getPolyRefBase(tile);
		for (int p = 0; p < tile->header->polyCount; ++p)
		{
			const dtPoly* poly = &tile->polys[p];
			if (poly->getType() != DT_POLYTYPE_GROUND) continue;
			const dtPolyRef startRef = base | static_cast<dtPolyRef>(p);
			if (!filter.passFilter(startRef, tile, poly)) continue;
			if (nav.polyDomainIds.find(startRef) != nav.polyDomainIds.end()) continue;

			nav.polyDomainIds.emplace(startRef, ++nextLabel);
			queue.clear();
			queue.push_back(startRef);
			for (size_t q = 0; q < queue.size(); ++q)
			{
				const dtPolyRef curRef = queue[q];
				const dtMeshTile* curTile = nullptr;
				const dtPoly* curPoly = nullptr;
				if (dtStatusFailed(mesh.getTileAndPolyByRef(curRef, &curTile, &curPoly)) ||
					!curTile || !curPoly) continue;
				unsigned int linkIdx = curPoly->firstLink;
				while (linkIdx != DT_NULL_LINK)
				{
					const dtLink& link = mesh.getLink(curTile, linkIdx);
					linkIdx = link.next;
					if (!link.ref) continue;
					if (nav.polyDomainIds.find(link.ref) != nav.polyDomainIds.end()) continue;
					const dtMeshTile* neiTile = nullptr;
					const dtPoly* neiPoly = nullptr;
					if (dtStatusFailed(mesh.getTileAndPolyByRef(link.ref, &neiTile, &neiPoly)) ||
						!neiTile || !neiPoly) continue;
					if (neiPoly->getType() != DT_POLYTYPE_GROUND ||
						!filter.passFilter(link.ref, neiTile, neiPoly)) continue;
					nav.polyDomainIds.emplace(link.ref, nextLabel);
					queue.push_back(link.ref);
				}
			}
		}
	}
}

bool FindNearestReachableMaskCell(const NavComp& nav, int startDomain,
	const NavVec& startNav, const NavVec& targetNav, int& outCol, int& outRow)
{
	const auto& mask = nav.mask;
	const int cols = mask.columns;
	const int rows = mask.rows;
	const double tx = targetNav.v[0];
	const double tz = targetNav.v[2];
	const int seedCol = std::clamp(
		static_cast<int>(std::floor((tx - mask.minX) / mask.cellSize)), 0, cols - 1);
	const int seedRow = std::clamp(
		rows - 1 - static_cast<int>(std::floor((tz - mask.minZ) / mask.cellSize)), 0, rows - 1);
	const int maxRadius = std::max(
		std::max(seedCol, cols - 1 - seedCol),
		std::max(seedRow, rows - 1 - seedRow));

	const double outsideX = tx < mask.effectiveX ? mask.effectiveX - tx
		: (tx > mask.effectiveX + mask.effectiveWidth ? tx - (mask.effectiveX + mask.effectiveWidth) : 0.0);
	const double outsideZ = tz < mask.effectiveZ ? mask.effectiveZ - tz
		: (tz > mask.effectiveZ + mask.effectiveHeight ? tz - (mask.effectiveZ + mask.effectiveHeight) : 0.0);

	bool found = false;
	double bestDistSq = std::numeric_limits<double>::infinity();
	double bestStartDistSq = std::numeric_limits<double>::infinity();
	int bestCol = -1;
	int bestRow = -1;

	auto evaluate = [&](int col, int row) {
		const size_t idx = static_cast<size_t>(row) * cols + col;
		if (idx >= nav.maskDomainIds.size() || nav.maskDomainIds[idx] != startDomain) return;
		double x0, x1, z0, z1;
		if (!mask.CellBounds(col, row, x0, x1, z0, z1)) return;
		const double cx = (x0 + x1) * 0.5;
		const double cz = (z0 + z1) * 0.5;
		const double dx = cx - tx;
		const double dz = cz - tz;
		const double distSq = dx * dx + dz * dz;
		const double sx = cx - startNav.v[0];
		const double sz = cz - startNav.v[2];
		const double startDistSq = sx * sx + sz * sz;
		if (!found || distSq < bestDistSq - 1e-6 ||
			(std::abs(distSq - bestDistSq) <= 1e-6 && startDistSq < bestStartDistSq))
		{
			found = true;
			bestDistSq = distSq;
			bestStartDistSq = startDistSq;
			bestCol = col;
			bestRow = row;
		}
	};

	for (int r = 0; r <= maxRadius; ++r)
	{
		if (found && r > 0)
		{
			double minVertXGap = std::numeric_limits<double>::infinity();
			if (seedCol + r < cols)
				minVertXGap = std::min(minVertXGap, std::max(0.0, mask.minX + (seedCol + r) * mask.cellSize - tx));
			if (seedCol - r >= 0)
				minVertXGap = std::min(minVertXGap, std::max(0.0, tx - (mask.minX + (seedCol - r + 1) * mask.cellSize)));

			// NavMask 行号自北向南递增：row 增大对应 Z 减小，row 减小对应 Z 增大。
			double minHorizZGap = std::numeric_limits<double>::infinity();
			if (seedRow + r < rows)
				minHorizZGap = std::min(minHorizZGap, std::max(0.0, tz - (mask.minZ + (rows - (seedRow + r)) * mask.cellSize)));
			if (seedRow - r >= 0)
				minHorizZGap = std::min(minHorizZGap, std::max(0.0, mask.minZ + (rows - 1 - (seedRow - r)) * mask.cellSize - tz));

			const double vertMinSq = std::isinf(minVertXGap) ? std::numeric_limits<double>::infinity()
				: minVertXGap * minVertXGap + outsideZ * outsideZ;
			const double horizMinSq = std::isinf(minHorizZGap) ? std::numeric_limits<double>::infinity()
				: outsideX * outsideX + minHorizZGap * minHorizZGap;
			if (std::min(vertMinSq, horizMinSq) > bestDistSq + 1e-6) break;
		}

		if (r == 0)
		{
			evaluate(seedCol, seedRow);
			continue;
		}

		const int minCol = std::max(0, seedCol - r);
		const int maxCol = std::min(cols - 1, seedCol + r);
		const int minRow = std::max(0, seedRow - r + 1);
		const int maxRow = std::min(rows - 1, seedRow + r - 1);

		if (seedRow - r >= 0)
			for (int c = minCol; c <= maxCol; ++c) evaluate(c, seedRow - r);
		if (seedRow + r < rows)
			for (int c = minCol; c <= maxCol; ++c) evaluate(c, seedRow + r);
		if (seedCol - r >= 0)
			for (int rw = minRow; rw <= maxRow; ++rw) evaluate(seedCol - r, rw);
		if (seedCol + r < cols)
			for (int rw = minRow; rw <= maxRow; ++rw) evaluate(seedCol + r, rw);
	}

	if (!found) return false;
	outCol = bestCol;
	outRow = bestRow;
	return true;
}

bool ValidatePathSegments(NavComp& nav, const std::vector<Location>& path)
{
	if (path.empty()) return false;
	Location accepted;
	for (size_t i = 1; i < path.size(); ++i)
	{
		if (!NavQuerySystem::ValidateMove(nav, path[i - 1], path[i], accepted))
		{
			return false;
		}
	}
	return true;
}

// Detour findStraightPath 的漏斗拐点紧贴多边形外顶点，ValidateMove 的射线可能判定擦墙。
// 当某段未过 ValidateMove 时，对中间拐点做微小邻域试探拉离墙角，确保整条路径每段合法。
bool RepairCornerGrazes(NavComp& nav, std::vector<Location>& path)
{
	if (ValidatePathSegments(nav, path)) return true;
	if (path.size() <= 2) return false;

	constexpr std::array<double, 4> kRadii{{0.05, 0.12, 0.25, 0.4}};
	constexpr double kPi = 3.14159265358979323846;
	Location accepted;
	for (size_t i = 1; i + 1 < path.size(); ++i)
	{
		if (NavQuerySystem::ValidateMove(nav, path[i - 1], path[i], accepted) &&
			NavQuerySystem::ValidateMove(nav, path[i], path[i + 1], accepted))
		{
			continue;
		}
		const Location orig = path[i];
		bool fixed = false;
		for (double r : kRadii)
		{
			for (int a = 0; a < 16 && !fixed; ++a)
			{
				const double rad = a * (kPi / 8.0);
				Location cand = orig;
				cand.set_x(orig.x() + std::sin(rad) * r);
				cand.set_y(orig.y() + std::cos(rad) * r);
				if (nav.authoredFlat) cand.set_z(nav.authoredBounds.groundY);
				Location snapped;
				if (!NavQuerySystem::SnapToMesh(nav, cand, snapped)) continue;
				if (NavQuerySystem::ValidateMove(nav, path[i - 1], snapped, accepted) &&
					NavQuerySystem::ValidateMove(nav, snapped, path[i + 1], accepted))
				{
					path[i] = snapped;
					fixed = true;
				}
			}
			if (fixed) break;
		}
	}
	return ValidatePathSegments(nav, path);
}

}  // namespace

bool NavQuerySystem::RequiresNavigation(const uint32_t sceneConfigId)
{
	const auto* row = BaseSceneTableManager::Instance().FindByIdSilent(sceneConfigId).first;
	return row != nullptr && NavContractForPath(row->nav_bin_file()) != NavDataContract::Legacy;
}

bool NavQuerySystem::MissingRequiredNavigation(const entt::entity player)
{
	const auto* binding = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
	if (!binding || binding->sceneEntity == entt::null) return false;
	const auto* scene = tlsEcs.sceneRegistry.try_get<SceneInfoComp>(binding->sceneEntity);
	return scene && RequiresNavigation(scene->scene_config_id()) &&
		SceneNavManager::Instance().Get(scene->scene_config_id()) == nullptr;
}

NavComp* NavQuerySystem::GetNavForPlayer(const entt::entity player)
{
	const auto* sceneEntityComp = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
	if (!sceneEntityComp || sceneEntityComp->sceneEntity == entt::null)
	{
		return nullptr;
	}
	const auto* sceneInfo =
		tlsEcs.sceneRegistry.try_get<SceneInfoComp>(sceneEntityComp->sceneEntity);
	if (!sceneInfo)
	{
		return nullptr;
	}
	return SceneNavManager::Instance().Get(sceneInfo->scene_config_id());
}

bool NavQuerySystem::SnapToMesh(NavComp& nav, const Location& in, Location& out)
{
	dtPolyRef ref = 0;
	NavVec snapped{};
	if (!SnapNav(nav, ToNav(in), ref, snapped))
	{
		return false;
	}
	ToServer(snapped.v, out);
	return true;
}

bool NavQuerySystem::ValidateMove(NavComp& nav, const Location& from, const Location& to,
	Location& clamped)
{
	clamped = from;
	if (nav.strictMask && (!std::isfinite(to.z()) || std::abs(to.z()) > kFestivalGroundTolerance ||
		!nav.mask.Segment(from.y(), from.x(), to.y(), to.x()))) return false;
	if (nav.authoredFlat && (!std::isfinite(to.z()) ||
		std::abs(to.z() - nav.authoredBounds.groundY) > 0.02 ||
		!nav.authoredBounds.Contains(to.y(), to.x()))) return false;
	dtPolyRef startRef = 0;
	NavVec startPos{};
	if (!SnapNav(nav, ToNav(from), startRef, startPos))
	{
		return false;
	}

	const NavVec endPos = ToNav(to);
	const dtQueryFilter filter;
	dtReal t = 0;
	dtReal hitNormal[3] = {0, 0, 0};
	dtPolyRef visited[kMaxRaycastPolys];
	int visitedCount = 0;
	const dtStatus status = nav.navQuery.raycast(startRef, startPos.v, endPos.v,
		&filter, &t, hitNormal, visited, &visitedCount, kMaxRaycastPolys);
	if (dtStatusFailed(status) || (status & DT_BUFFER_TOO_SMALL))
	{
		// 查询本身失败(含 buffer 溢出):保守当作从起点就被挡。
		ToServer(startPos.v, clamped);
		return false;
	}

	// 起点恰好落在相邻多边形共边/共顶点上时，findNearestPoly 可能选到背向射线的一侧，
	// 令 Detour raycast 首步因浮点误差返回 t=0；只在零推进时从紧贴同一点(≤0.1mm)的共边多边形重试。
	if (t <= 0.0)
	{
		constexpr dtReal kSharedEdgeExtents[3] = {0.02, 0.2, 0.02};
		constexpr int kMaxSharedPolys = 16;
		dtPolyRef nearby[kMaxSharedPolys];
		int nearbyCount = 0;
		if (dtStatusSucceed(nav.navQuery.queryPolygons(startPos.v, kSharedEdgeExtents, &filter,
			nearby, &nearbyCount, kMaxSharedPolys)))
		{
			for (int i = 0; i < nearbyCount; ++i)
			{
				if (nearby[i] == startRef) continue;
				NavVec altStart{};
				if (dtStatusFailed(nav.navQuery.closestPointOnPoly(nearby[i], startPos.v, altStart.v)))
					continue;
				if (std::abs(altStart.v[0] - startPos.v[0]) > 1e-4 ||
					std::abs(altStart.v[2] - startPos.v[2]) > 1e-4 ||
					std::abs(altStart.v[1] - startPos.v[1]) > 0.02)
					continue;
				dtReal altT = 0;
				dtReal altNormal[3] = {0, 0, 0};
				int altVisitedCount = 0;
				const dtStatus altStatus = nav.navQuery.raycast(nearby[i], altStart.v, endPos.v,
					&filter, &altT, altNormal, visited, &altVisitedCount, kMaxRaycastPolys);
				if (dtStatusFailed(altStatus) || (altStatus & DT_BUFFER_TOO_SMALL)) continue;
				if (altT > t)
				{
					t = altT;
					std::copy(std::begin(altNormal), std::end(altNormal), hitNormal);
					startPos = altStart;
					if (t > 1.0) break;
				}
			}
		}
	}

	// Detour 约定:未撞墙时 t 为"极大值"(> 1),撞墙时 t∈[0,1)。
	if (t > 1.0)
	{
		// 全程无阻挡。终点吸附一次拿到网格上的合法高度。
		dtPolyRef endRef = 0;
		NavVec snappedEnd{};
		if (SnapNav(nav, endPos, endRef, snappedEnd))
		{
			ToServer(snappedEnd.v, clamped);
			return true;
		}
		// 射线可达但终点吸附不到(贴边浮点误差):按撞在终点前处理。
	}

	// 阻挡点:from + (to-from)*t,再往回缩 kHitPullback 防骑墙。
	const dtReal hitT = t > 1.0 ? 1.0 : t;
	NavVec hit{};
	dtReal dir[3] = {endPos.v[0] - startPos.v[0], endPos.v[1] - startPos.v[1],
		endPos.v[2] - startPos.v[2]};
	const dtReal len = std::sqrt(dir[0] * dir[0] + dir[1] * dir[1] + dir[2] * dir[2]);
	const dtReal pullbackT = len > kHitPullback ? hitT - kHitPullback / len : 0.0;
	const dtReal finalT = pullbackT > 0.0 ? pullbackT : 0.0;
	for (int i = 0; i < 3; ++i)
	{
		hit.v[i] = startPos.v[i] + dir[i] * finalT;
	}

	dtPolyRef hitRef = 0;
	NavVec snappedHit{};
	if (SnapNav(nav, hit, hitRef, snappedHit))
	{
		ToServer(snappedHit.v, clamped);
	}
	else
	{
		ToServer(startPos.v, clamped);
	}
	return false;
}

bool NavQuerySystem::FindPath(NavComp& nav, const Location& from, const Location& to,
	std::vector<Location>& outPath)
{
	outPath.clear();

	dtPolyRef startRef = 0;
	dtPolyRef endRef = 0;
	NavVec startPos{};
	NavVec endPos{};
	if (!SnapNav(nav, ToNav(from), startRef, startPos) ||
		!SnapNav(nav, ToNav(to), endRef, endPos))
	{
		return false;
	}

	const dtQueryFilter filter;
	dtQueryResult pathResult;
	const dtStatus pathStatus = nav.navQuery.findPath(startRef, endRef,
		startPos.v, endPos.v, std::numeric_limits<dtReal>::max(), &filter,
		pathResult, nullptr);
	if (dtStatusFailed(pathStatus) || pathResult.size() == 0)
	{
		return false;
	}
	// DT_PARTIAL_RESULT(终点不可达,给出最近可达路径)也照常返回,
	// 调用方按"走到最近可达点"处理 —— 与客户端 FindNearestWalkable 语义一致。

	std::vector<dtPolyRef> polys(pathResult.size());
	pathResult.copyRefs(polys.data(), static_cast<int>(polys.size()));
	if ((nav.strictMask || nav.authoredFlat) &&
		((pathStatus & (DT_PARTIAL_RESULT | DT_OUT_OF_NODES)) || polys.back() != endRef)) return false;

	dtQueryResult straight;
	const dtStatus straightStatus = nav.navQuery.findStraightPath(
		startPos.v, endPos.v, polys.data(), static_cast<int>(polys.size()), straight);
	if (dtStatusFailed(straightStatus) || straight.size() == 0)
	{
		return false;
	}

	outPath.reserve(straight.size());
	for (int i = 0; i < straight.size(); ++i)
	{
		Location point;
		ToServer(straight.getPos(i), point);
		if (nav.authoredFlat && (!nav.authoredBounds.Contains(point.y(), point.x()) ||
			std::abs(point.z() - nav.authoredBounds.groundY) > 0.02))
		{ outPath.clear(); return false; }
		outPath.push_back(point);
	}
	if (nav.strictMask)
	{
		for (size_t i = 1; i < outPath.size(); ++i)
			if (!nav.mask.Segment(outPath[i-1].y(), outPath[i-1].x(), outPath[i].y(), outPath[i].x()))
			{
				outPath.clear();
				if (!nav.versionedMask) return false;
				Location startPoint, endPoint;
				ToServer(startPos.v, startPoint);
				ToServer(endPos.v, endPoint);
				return FindVersionedMaskPath(nav, startPoint, endPoint, outPath);
			}
	}
	return true;
}

void NavQuerySystem::PrecomputeDomains(NavComp& nav)
{
	if (nav.strictMask)
	{
		BuildMaskDomains(nav);
	}
	BuildPolyDomains(nav);
}

bool NavQuerySystem::FindApproachPath(NavComp& nav, const Location& from, const Location& to,
	std::vector<Location>& outPath)
{
	outPath.clear();
	if (!IsFiniteLocation(from) || !IsFiniteLocation(to))
	{
		return false;
	}

	dtPolyRef startRef = 0;
	NavVec startPos{};
	if (!SnapNav(nav, ToNav(from), startRef, startPos))
	{
		return false;
	}
	Location startServer;
	ToServer(startPos.v, startServer);

	if (nav.strictMask)
	{
		const size_t expectedCells = static_cast<size_t>(nav.mask.columns) * nav.mask.rows;
		if (nav.maskDomainIds.size() != expectedCells)
		{
			BuildMaskDomains(nav);
		}
		const int startCol = static_cast<int>(std::floor((startPos.v[0] - nav.mask.minX) / nav.mask.cellSize));
		const int startRow = nav.mask.rows - 1 - static_cast<int>(std::floor((startPos.v[2] - nav.mask.minZ) / nav.mask.cellSize));
		if (startCol < 0 || startRow < 0 || startCol >= nav.mask.columns || startRow >= nav.mask.rows)
		{
			return false;
		}
		const int startDomain = nav.maskDomainIds[static_cast<size_t>(startRow) * nav.mask.columns + startCol];
		if (startDomain == 0)
		{
			return false;
		}

		// 快速路径:目标本身可走且与起点同连通域。
		if (nav.mask.Contains(to.y(), to.x()) && std::abs(to.z()) <= kFestivalGroundTolerance)
		{
			const int toCol = static_cast<int>(std::floor((to.y() - nav.mask.minX) / nav.mask.cellSize));
			const int toRow = nav.mask.rows - 1 - static_cast<int>(std::floor((to.x() - nav.mask.minZ) / nav.mask.cellSize));
			const size_t toIdx = static_cast<size_t>(toRow) * nav.mask.columns + toCol;
			if (toIdx < nav.maskDomainIds.size() && nav.maskDomainIds[toIdx] == startDomain)
			{
				Location flatTo = to;
				flatTo.set_z(0);
				if (HorizontalDistSqServer(startServer, flatTo) <= kApproachArrivalEpsilonSq)
				{
					outPath.push_back(startServer);
					return true;
				}
				if (FindPath(nav, startServer, flatTo, outPath))
				{
					return true;
				}
				if (FindVersionedMaskPath(nav, startServer, flatTo, outPath))
				{
					return true;
				}
			}
		}

		int bestCol = -1;
		int bestRow = -1;
		if (!FindNearestReachableMaskCell(nav, startDomain, startPos, ToNav(to), bestCol, bestRow))
		{
			return false;
		}
		double x0, x1, z0, z1;
		if (!nav.mask.CellBounds(bestCol, bestRow, x0, x1, z0, z1))
		{
			return false;
		}
		Location resolvedTarget;
		resolvedTarget.set_x((z0 + z1) * 0.5);
		resolvedTarget.set_y((x0 + x1) * 0.5);
		resolvedTarget.set_z(0);

		if (bestCol == startCol && bestRow == startRow)
		{
			if (HorizontalDistSqServer(startServer, resolvedTarget) <= kApproachArrivalEpsilonSq)
			{
				outPath.push_back(startServer);
				return true;
			}
			Location accepted;
			if (ValidateMove(nav, startServer, resolvedTarget, accepted))
			{
				outPath = {startServer, accepted};
				return true;
			}
			outPath.push_back(startServer);
			return true;
		}

		if (FindPath(nav, startServer, resolvedTarget, outPath))
		{
			return true;
		}
		return FindVersionedMaskPath(nav, startServer, resolvedTarget, outPath);
	}

	// 非 strictMask（手绘 authoredFlat 或传统 Detour 网格）:
	// 加载期连通域 + 全 tile AABB 剪枝精确投影，绕开 Detour findNearestPoly 的 128 多边形截断。
	if (nav.polyDomainIds.empty())
	{
		BuildPolyDomains(nav);
	}
	const auto startDomainIt = nav.polyDomainIds.find(startRef);
	if (startDomainIt == nav.polyDomainIds.end() || startDomainIt->second == 0)
	{
		return false;
	}
	const int startDomain = startDomainIt->second;

	dtPolyRef directRef = 0;
	NavVec directPos{};
	if (SnapNav(nav, ToNav(to), directRef, directPos))
	{
		const auto directIt = nav.polyDomainIds.find(directRef);
		if (directIt != nav.polyDomainIds.end() && directIt->second == startDomain)
		{
			Location directServer;
			ToServer(directPos.v, directServer);
			if (HorizontalDistSqServer(startServer, directServer) <= kApproachArrivalEpsilonSq &&
				std::abs(startServer.z() - directServer.z()) <= 0.05)
			{
				outPath.push_back(startServer);
				return true;
			}
			if (FindPath(nav, startServer, directServer, outPath) && RepairCornerGrazes(nav, outPath))
			{
				return true;
			}
			outPath.clear();
		}
	}

	NavVec targetNav = ToNav(to);
	if (nav.authoredFlat)
	{
		targetNav.v[1] = nav.authoredBounds.groundY;
	}

	std::vector<ApproachPolyCandidate> candidates;
	candidates.reserve(kMaxApproachCandidates + 1);
	const dtNavMesh& mesh = nav.navMesh;
	for (int tileIndex = 0; tileIndex < mesh.getMaxTiles(); ++tileIndex)
	{
		const dtMeshTile* tile = mesh.getTile(tileIndex);
		if (!tile || !tile->header) continue;
		if (candidates.size() == kMaxApproachCandidates &&
			TileAabbDistSq(targetNav, tile->header->bmin, tile->header->bmax, nav.authoredFlat) >
				candidates.back().distSq + 1e-6)
		{
			continue;
		}
		const dtPolyRef base = mesh.getPolyRefBase(tile);
		for (int p = 0; p < tile->header->polyCount; ++p)
		{
			const dtPoly* poly = &tile->polys[p];
			if (poly->getType() != DT_POLYTYPE_GROUND || poly->vertCount < 3) continue;
			const dtPolyRef ref = base | static_cast<dtPolyRef>(p);
			const auto domIt = nav.polyDomainIds.find(ref);
			if (domIt == nav.polyDomainIds.end() || domIt->second != startDomain) continue;

			NavVec closest{};
			if (dtStatusFailed(nav.navQuery.closestPointOnPoly(ref, targetNav.v, closest.v))) continue;
			if (nav.authoredFlat &&
				(!nav.authoredBounds.Contains(closest.v[0], closest.v[2]) ||
				 std::abs(closest.v[1] - nav.authoredBounds.groundY) > 0.02))
			{
				continue;
			}

			const double distSq = NavDistSq(closest, targetNav, nav.authoredFlat);
			const double startDistSq = NavDistSq(closest, startPos, nav.authoredFlat);
			if (candidates.size() == kMaxApproachCandidates &&
				distSq > candidates.back().distSq + 1e-6)
			{
				continue;
			}

			NavVec centroid{{0, 0, 0}};
			for (int vi = 0; vi < poly->vertCount; ++vi)
			{
				const dtReal* v = &tile->verts[poly->verts[vi] * 3];
				centroid.v[0] += v[0];
				centroid.v[1] += v[1];
				centroid.v[2] += v[2];
			}
			const double invCount = 1.0 / poly->vertCount;
			centroid.v[0] *= invCount;
			centroid.v[1] *= invCount;
			centroid.v[2] *= invCount;
			if (nav.authoredFlat)
			{
				centroid.v[1] = nav.authoredBounds.groundY;
			}

			candidates.push_back(ApproachPolyCandidate{ref, closest, centroid, distSq, startDistSq});
			std::sort(candidates.begin(), candidates.end(),
				[](const ApproachPolyCandidate& a, const ApproachPolyCandidate& b) {
					if (std::abs(a.distSq - b.distSq) > 1e-6) return a.distSq < b.distSq;
					return a.startDistSq < b.startDistSq;
				});
			if (candidates.size() > kMaxApproachCandidates)
			{
				candidates.pop_back();
			}
		}
	}

	constexpr std::array<double, 5> kInsets{{0.0, 0.02, 0.05, 0.1, 0.2}};
	for (const auto& cand : candidates)
	{
		const double dx = cand.centroid.v[0] - cand.point.v[0];
		const double dy = cand.centroid.v[1] - cand.point.v[1];
		const double dz = cand.centroid.v[2] - cand.point.v[2];
		const double len = std::sqrt(dx * dx + dy * dy + dz * dz);

		for (size_t i = 0; i <= kInsets.size(); ++i)
		{
			NavVec probe = cand.point;
			if (i == kInsets.size())
			{
				probe = cand.centroid;
			}
			else if (kInsets[i] > 0.0)
			{
				if (len <= kInsets[i]) continue;
				const double ratio = kInsets[i] / len;
				probe.v[0] = cand.point.v[0] + dx * ratio;
				probe.v[1] = cand.point.v[1] + dy * ratio;
				probe.v[2] = cand.point.v[2] + dz * ratio;
			}
			if (nav.authoredFlat)
			{
				probe.v[1] = nav.authoredBounds.groundY;
			}

			dtPolyRef probeRef = 0;
			NavVec snapped{};
			if (!SnapNav(nav, probe, probeRef, snapped)) continue;
			Location probeServer;
			ToServer(snapped.v, probeServer);
			if (HorizontalDistSqServer(startServer, probeServer) <= kApproachArrivalEpsilonSq &&
				std::abs(startServer.z() - probeServer.z()) <= 0.05)
			{
				outPath.push_back(startServer);
				return true;
			}
			if (FindPath(nav, startServer, probeServer, outPath) && RepairCornerGrazes(nav, outPath))
			{
				return true;
			}
			outPath.clear();
		}
	}

	return false;
}
