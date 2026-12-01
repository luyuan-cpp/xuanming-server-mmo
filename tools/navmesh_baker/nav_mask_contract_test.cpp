#include "../../cpp/libs/services/scene/spatial/comp/nav_mask.h"

#include <iostream>
#include <limits>

// 通过公开 Contains/Segment 接口测试玩家路径，不重复其格线算法。
int main(int argc, char** argv)
{
    int failures = 0, checks = 0;
    auto expect = [&](bool ok, const char* message) {
        ++checks;
        if (!ok) { ++failures; std::cerr << "FAIL: " << message << '\n'; }
    };
    NavMask mask;
    mask.columns = mask.rows = 2;
    mask.minX = mask.minZ = mask.effectiveX = mask.effectiveZ = 0;
    mask.width = mask.height = mask.effectiveWidth = mask.effectiveHeight = 4;
    mask.packed = {0x60}; // 西南与东北两个对角平台。
    expect(mask.Valid(), "two-island fixture valid");
    expect(mask.Contains(1,1) && mask.Contains(3,3), "island endpoints valid");
    expect(!mask.Segment(1,1,3,3), "cannot cut a blocked diagonal corner");
    expect(!mask.Segment(3,3,1,1), "reverse diagonal cannot cut corner");
    expect(mask.Segment(0.1,0.1,1.9,1.9), "ordinary in-cell movement valid");
    mask.packed = {0xd0}; // 西南阻挡，其余可走；混合方向穿角也必须同时查两个正交格。
    expect(!mask.Segment(1,3,3,1), "mixed-direction diagonal cannot cut one blocked corner");
    expect(!mask.Segment(3,1,1,3), "reverse mixed-direction diagonal cannot cut one blocked corner");
    mask.packed = {0x70};
    expect(!mask.Segment(1,1,3,3), "northeast move cannot cut one blocked corner");
    expect(!mask.Segment(3,3,1,1), "southwest move cannot cut one blocked corner");
    mask.packed = {0x60};
    expect(!mask.Contains(4,3) && !mask.Contains(3,4), "east and north half-open limits blocked");
    expect(mask.Contains(0,0), "west and south limits included");
    expect(!mask.Contains(std::numeric_limits<double>::quiet_NaN(),1), "NaN rejected");
    expect(!mask.Contains(1,std::numeric_limits<double>::infinity()), "infinity rejected");
    mask.packed = {0xf0};
    expect(mask.Segment(0,0,3.9,3.9), "connected diagonal valid with orthogonal support");
    mask.effectiveX = 0.5; mask.effectiveWidth = 3;
    expect(!mask.Contains(0.49,1) && mask.Contains(0.5,1), "fractional west crop respected");
    expect(!mask.Contains(3.5,1) && mask.Contains(3.499,1), "fractional east crop half open");
    mask.packed = {0xf1};
    expect(!mask.Valid(), "nonzero tail rejected");
    std::cout << "NavMask contract checks=" << checks << " failures=" << failures << '\n';
    return failures ? 1 : 0;
}
