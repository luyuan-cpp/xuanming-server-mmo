package logic

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	smpb "proto/scene_manager"
	"scene_manager/internal/config"
	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/handofffence"
	"shared/ownerepoch"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
)

// ---------------------------------------------------------------------------
// 玩家归属 epoch(owner_epoch)与交接落盘标记(handoff)—— scene_manager 侧
//
// 两把键的格式契约在 shared/ownerepoch(Go 与 C++ 两边一字不差)。本文件只放
// scene_manager 自己的读写:
//
//  1. 铸造 + CAS 写 location 的 Lua(placePlayerLocation 用)。铸造值取墙钟地板 max(观察值 + 1, 当前毫秒)
//     (docs/design/zone-redis-regression-guard-20261022.md §4.3.1 G3a),并越过存档观察值(mintTargetEpoch);铸造 EVAL 与紧随的 WAITAOF 走
//     svc.OwnerEpochMint 的同一条连接,确认落盘之后才把新 epoch 交给路由 / 重定向(§4.3.2 G3b);
//  2. 路由 / 重定向投递失败(含铸造没确认落盘)后的**单调**回滚(GO-2 根治,cross-zone-scene-travel.md §12.8):
//     location 退回本次写入之前的值,铸造过的 epoch 再 INCR 一格(铸出 M → M+1),从不退回旧值;
//     凭标记铸造的回滚以「所凭标记原样还在」为前提,同时在恢复出的 location 里写回滚回执、把
//     标记转写到新 epoch。例外 keep:没铸造的落点,以及同物理节点 epoch 0 的铸造(§12.6.9(c)),
//     只退 location、epoch 键不动;
//  3. 换手门第二道:handoff 标记比对(cross-zone-scene-travel.md CZ-4)。
//
// 不变量(scene-owner-reentry-barrier.md §3.3):epoch 只在 EnterScene 这一个
// 闸口推进,而且**只在持有者真的换了的时候**推进:首次落点、过了换手门的跨节点
// 交接、放行跨 zone 交接、等待落点的第二条腿。新值随路由事件带给目标节点;C++
// 存盘用 Lua 比对「缓存值 == Redis 当前值」,老 epoch 的写一律被拒。
// epoch 只升不降:铸造取 max(观察值 + 1, 存档观察值 + 1, 当前毫秒墙钟)(G3a 墙钟地板;存档观察值见 mintTargetEpoch),
// 路由失败的回滚 INCR 一格;任何值都不会被
// 铸两次(补种只按 location 记录值补回缺失的键,见 enterscenelogic.go sameNodeZeroMint 一段)。墙钟地板让 zone Redis
// 回退之后的第一次铸造越过回退前的一切铸造(前提:SM 副本间时钟偏差小于「回退前最后一次铸造」到「回退后第一次铸造」的
// 间隔),不会把回退前已经发给某个节点的值再铸一次给另一个节点。前提不成立(墙钟落后)时,新持有者的认领被写权行拒绝,
// scene 把写权行的代次报回来(存档观察值),下一次铸造越过它(player-save-direct-commit.md §9 第 8 条第三款)。除下面「唯一例外」里的同节点 epoch 0
// 铸造外,bump 回滚是另一种「持有者没换也推进」的情形:它让被回滚掉的那个值作废,仍持有玩家的源 scene
// 凭 location 里的回滚回执采纳新值。
// 因为铸造不再是「恰好 +1」,任何判据都不得依赖「铸造恰好前进一格」或「回滚之后恰好比标记 epoch 大 2」:
// 铸造的重放识别比的是本请求自己算出的目标值(ARGV[9]);C++ 源端采纳回滚只要求回滚后的 epoch ≥ 标记 epoch + 2
// (player_lifecycle.h travel_outcome::ClassifyOwnership、ResumeTravelAfterRevocation 与 handoff_sql_barrier.h 的
// kResumeFenceLua)。
//
// 持有者没换就不许推进 —— 同节点换图、同落点重连、dev 旁路下无标记的跨节点
// 交接都只做「epoch 不变才写 location」的 CAS。原因:持有节点要等 Kafka → gate →
// PlayerEnterGameNode 才知道新值,这段窗口(几十 ms 到秒级)里它任何一次周期 /
// 退出存盘都会被 C++ 的 CAS 拒掉,继而把**合法持有者**当成被废黜、不存盘销毁
// 实体(踢人 + 回档)。Go 这边写 location 也走同一把 epoch 的 CAS,两条通道不
// 各写各的。
//
// 唯一例外(2026-09-21,cross-zone-scene-travel.md §12.6.9):同物理节点、location 记的 epoch 是 0 时也铸造。
// 键读到 0 是从未铸造过的存量玩家;键读到 M ≠ 0 是上一次这种铸造 keep 回滚留下的、可能没确认落盘的值,同样再铸一次,
// 不把它原样下发(2026-11-12,zone-redis-regression-guard-20261022.md §4.3.4;同落点重连这时下发 location 记的 0)。
// 上面「窗口内存盘被拒」的前提是持有节点缓存着非 0 值;缓存为 0 时 C++ 走不带 guard 的旧 Save,新值拒不了它。不铸的话
// 这类玩家一直停在 0,帮会 B4c 的资产 RPC 对 epoch==0 一律回 RETRY。键读到 0 而 location 记着 N≠0(键被单独淘汰)时
// 不铸造,先按 N 补种(SET NX)。推导与残余见 enterscenelogic.go 的 sameNodeZeroMint。
// ---------------------------------------------------------------------------

// luaLocationExpectCheck 是两段落点 Lua 共用的「location 原文期望」检查(scene-enter-chain-residuals.md §5.2 ③),
// 拼进 luaMintEpochAndSetLocation / luaSetLocationIfEpoch,只在这一处定义:
//
//	ARGV[4] = 模式:"missing"(location 必须不存在)/ "present"(location 必须逐字节等于 ARGV[5])/
//	          缺省、空串或 "any"(不检查,只供测试夹具与 UpdatePlayerLocation)
//	ARGV[5] = present 时的期望原文 —— 本次 EnterScene 开头观察到的 location 原文
//
// 不符返回 0(与 epoch CAS 失败同一个返回值,调用方都翻成 errOwnerEpochConflict → 19,Redis 一个字节都没改)。
// 未知模式按不符处理(fail-closed):Go 侧只发上面三种,出现别的值说明 Lua 与 Go 的约定被改岔了。
//
// 为什么要比原文:没有它时,A 在 B 更新身份之前完成观察与身份判定,之后仍能用同一个 epoch 覆盖掉 B 写入的
// 身份,身份判定就形同虚设;首次落点(missing)同理,观察时没有 location、提交前被别人写入也要拒。
// 现有直接 EVAL 两段脚本、只传 3 个 ARGV 的测试按缺省 = any 照常通过。
const luaLocationExpectCheck = `
local expect_mode = ARGV[4]
if expect_mode == "missing" then
    if redis.call("EXISTS", KEYS[2]) == 1 then
        return 0
    end
elseif expect_mode == "present" then
    if redis.call("GET", KEYS[2]) ~= ARGV[5] then
        return 0
    end
elseif expect_mode ~= nil and expect_mode ~= "" and expect_mode ~= "any" then
    return 0
end
`

// luaMintEpochAndSetLocation:「当前 epoch == ARGV[1] 且 location 符合期望才把 epoch 设成 ARGV[9] 并写 location」。
//
//	KEYS[1] = player:{id}:owner_epoch
//	KEYS[2] = player:{id}:location
//	KEYS[3] = player:{id}:handoff
//	ARGV[1] = 调用方读到的当前 epoch(规范十进制;键不存在按 "0")
//	ARGV[2] = 已带上新 epoch(= ARGV[9])的 PlayerLocation 字节
//	ARGV[3] = 本次放行所凭的 handoff 标记原文;空串 = 本次不凭标记(首次落点 / 等待落点)
//	ARGV[4] / ARGV[5] = location 原文期望,见 luaLocationExpectCheck
//	ARGV[6..8] = 位置修订,见 luaPlacementRevisionCheck
//	ARGV[9] = 本次要铸出的 epoch(规范十进制),由 Go 按 max(ARGV[1] + 1, 当前毫秒) 一次算好(mintTargetEpoch,
//	          G3a 墙钟地板)。Go 先算、Lua 只校验并 SET:location 字节在 EVAL 之前就已带上这个值,两边必须同值;
//	          重发的 EVAL 带的是同一份 ARGV,重放识别才比得上。
//
// ARGV[9] 的校验(luaMintTargetCheck)最先做:必须是规范十进制、严格大于 ARGV[1]、不超过 2^53 − 2
// (maxMintedOwnerEpoch,回滚再 +1 仍在 Lua double 的精确范围内)。全程按十进制串比较,不经 Lua double。
// 不合格回 error_reply、一个字节都不写:说明 Go 与 Lua 的约定被改岔了,不能猜一个值铸下去。
//
// 分支顺序:目标值校验 → epoch 比对(含下面的重放识别,放在原文检查之前、保持不变)→ location 期望 → 标记比对 → SET + SET。
// 返回新 epoch(= ARGV[9]);epoch CAS 不过或 location 已不是观察时那一份返回 0;标记已不是预检时那一份返回 -1。
// 失败都什么都不改,返回值集合与加原文期望之前相同。键不存在时 GET 给 false,与 "0" 归一后比对(首次铸造)。
// 回滚只 INCR、从不把键退回旧值(见 luaRollbackPlayerPlacement),而下一次铸造至少是当前值 + 1,所以不存在「回滚之后
// 再铸出同一个值」。
//
// 重放识别(epoch CAS 不过、`return 0` 之前那一段):铸造走 svc.OwnerEpochMint,EVAL 结果未知(传输错误)时
// 它会在新连接上把**同一条** EVAL(连同 WAITAOF)原样重发(svc/owner_epoch_mint.go EvalAndConfirm,最多 3 次)。
// 首发其实已经执行(epoch 已是 ARGV[9]、location 已写成 ARGV[2])、只是应答丢了时,重发在这里读到 cur ≠ ARGV[1],
// 原本会回 0 被当成「并发推进」(errOwnerEpochConflict → 19):状态已经推进,调用方却既不发
// 重定向 / 路由、也不回滚 —— 与「推重定向失败 + 回滚失败」同一个终态(源端静默销毁实体、
// 客户端挂在哑连接上),但只需要一次 Redis 读超时。所以在回 0 之前再认一次「本请求已生效」:
//
//	ARGV[3] 非空(本请求凭标记放行)且 cur == ARGV[9] 且 location == ARGV[2] 且标记仍 == ARGV[3]
//
// 满足就返回 **-cur**(cur == 本请求本该铸出的新 epoch;取负只为让调用方区分「重放识别命中」与
// 「首发成功」以便计数,decodeMintReply 还原后按铸造成功继续:扣旧场景人数、发重定向 / 路由)。
// 负值不会与 -1(标记已撤回)/ 0(epoch 冲突)撞:凭标记放行时观察到的 epoch ≥ 1(epoch 为 0 的
// 标记从不写出),新 epoch > 观察值 ≥ 1,取负 ≤ -2;万一真有 epoch 0 的标记,-1 会被读成「已撤回」,
// 是拒绝方向,不会误放行。三条合起来能证明是本请求自己的写入:epoch 恰好是本请求算出的目标值;location 原文带
// UpdateTime 与完整目标;标记仍是本请求所凭的那一份(源端的原子取证脚本删掉本族标记之后不再认,与上面
// 「标记检查与铸造同一原子步骤」的承诺一致 —— 源端删标记后读 epoch / location 做裁决,此时识别与否都不
// 改变它的结论,只影响本请求回 0 还是回成功)。本请求的落点已被 bump 回滚之后(epoch 已是
// ARGV[9]+1),原样重发同样回 0:目标值对不上,不会把回滚掉的落点重新认成已生效。
//
// 识别命中时把 owner_epoch 原值 SET 回去一次(值不变,该键没有 TTL):重发走的是新连接,紧随的 WAITAOF 等的是
// 「本连接最后一次写」的复制偏移(Redis call() 只在命令产生传播时更新 client woff)。只读的识别分支不传播,
// 新连接的 woff 停在 0,WAITAOF 会立即回满份数,而首发那次铸造其实未必落盘。原值写回让本连接的偏移越过首发
// 的写,WAITAOF 的确认才覆盖它(AOF 与复制流都是单一有序日志)。
//
// 不带标记的铸造(首次落点 / 等待落点)**不做**识别,维持回 0:UpdateTime 是秒级,同一秒内
// 目标相同的两个并发请求序列化字节完全一样,没有标记就区分不开「我已生效」与「别人抢先写了
// 同样的值」。残余:凭**同一份**标记、同一秒、同一目标的两个并发请求(只有上游重复提交才会
// 出现)两个都会被判成功 —— 归属终态正是两者都想要的那一个,代价是旧场景人数多扣一次、
// 重定向 / 路由多发一条(客户端与 gate 对重复 124 去重)。
// 比较全按串:cur 被写坏(非数字)时与 ARGV[1]、ARGV[9] 都不等,照旧回 0。返回值 tonumber(ARGV[9]) 经 Lua double
// 转成 Redis 整数,ARGV[9] ≤ 2^53 − 2 保证精确。
//
// 标记为什么要在这段 Lua 里再比一次:源 scene 等应答超时(或收到失败应答)后要决定
// 「解冻继续玩」还是「我已被放行、销毁实体」。它的做法是在一段原子脚本里先删掉本次交接这一族
// 标记(按 saved_at_ms 认,含回滚转写出来的那份)、再读 owner_epoch 与 location(§12.8)——
// 只要标记检查与铸造是同一个原子步骤,删除之后就不可能再有凭这份标记的放行,于是「epoch 没变」
// 就严格等价于「没被放行」;被回滚时 epoch 变成铸出值 + 1(≥ 标记 epoch + 2),另由 location 里的回滚回执证明(见
// luaRollbackPlayerPlacement)。若只在预检里读标记,一个卡了很久的 EnterScene 可以在源端解冻
// 之后才铸造,同一名玩家在两个 zone 同时活着。
const luaMintEpochAndSetLocation = luaMintTargetCheck + luaPlacementRevisionCheck + `
local cur = redis.call("GET", KEYS[1])
if cur == false then
    cur = "0"
end
if cur ~= ARGV[1] then
    if ARGV[3] ~= "" and cur == ARGV[9]
        and redis.call("GET", KEYS[2]) == ARGV[2]
        and redis.call("GET", KEYS[3]) == ARGV[3] then
        redis.call("SET", KEYS[1], cur)
        return -tonumber(cur)
    end
    return 0
end
` + luaLocationExpectCheck + `
if ARGV[3] ~= "" and redis.call("GET", KEYS[3]) ~= ARGV[3] then
    return -1
end
redis.call("SET", KEYS[1], ARGV[9])
redis.call("SET", KEYS[2], ARGV[2])
` + luaWritePlacementRevision + `
return tonumber(ARGV[9])
`

// maxMintedOwnerEpoch 是铸造目标值的上限 2^53 − 2:铸造与回滚的返回值经 Lua double 转成 Redis 整数,回滚在
// 铸出值上再 INCR 一格(≤ 2^53 − 1),两者都要在 double 的精确整数范围内。当前毫秒约 1.8e12,离上限很远;
// 超过它只可能是注入的时钟单位错了(纳秒级)或 epoch 被写坏。luaMintTargetCheck 里的字面量与它同值。
const maxMintedOwnerEpoch uint64 = 1<<53 - 2

// errOwnerEpochMintTargetOutOfRange:算出的铸造目标值超过 maxMintedOwnerEpoch(观察值已到上限,或注入的墙钟单位
// 不对)。在任何 Redis 写之前返回,调用方按通用落点错误回 3。
var errOwnerEpochMintTargetOutOfRange = errors.New("owner epoch mint target out of range")

// mintTargetEpoch 算本次铸造要写下的 epoch:target = max(observed + 1, storeObserved + 1, nowMs)。
//   - nowMs 是 G3a 墙钟地板(docs/design/zone-redis-regression-guard-20261022.md §4.3.1),svc.OwnerEpochMinter.NowMs() 的
//     Unix 毫秒,单测注入固定值。
//   - storeObserved 是 scene 报回来的「存档写权行上见过的代次」(ownerepoch.StoreObservedKey,没有按 0):认领被 go/db 以
//     STALE_OWNER / NOT_HOLDER 拒绝时应答里写权行的 owner_epoch。新铸的值必须越过它,否则这名玩家下一次认领还会被拒。
//     zone Redis 回退、铸造的墙钟又落后于丢掉的那次铸造时,只靠墙钟地板会一直铸出写权行已经越过的值
//     (docs/design/player-save-direct-commit.md §9 第 8 条第三款)。这就是 Lamport / HLC 的接收规则:
//     别处见过更大的代次,发号方下一次发号先越过它。代次仍然只由 scene_manager 在这里推进。
//
// clockBehind 为 true 表示墙钟没起作用(nowMs 不大于 observed 与 storeObserved 中较大的那个,只能取它 + 1):
// 稳态下 observed 是上一次铸造取的墙钟,所以它多半说明铸造的 SM 副本之间有时钟偏差;同一毫秒内回滚之后马上重试
// (observed = 铸出值 + 1 > nowMs)也会命中,属正常。只计数,不拒绝:+1 仍然单调。
//
// 目标值超过 maxMintedOwnerEpoch 时返回 errOwnerEpochMintTargetOutOfRange(fail-closed,不截断成一个猜出来的值)。
func mintTargetEpoch(observed, storeObserved, nowMs uint64) (target uint64, clockBehind bool, err error) {
	known := max(observed, storeObserved)
	if known >= maxMintedOwnerEpoch {
		return 0, false, fmt.Errorf("%w: observed=%d store_observed=%d max=%d", errOwnerEpochMintTargetOutOfRange,
			observed, storeObserved, maxMintedOwnerEpoch)
	}
	target = known + 1
	if nowMs > target {
		target = nowMs
	}
	if target > maxMintedOwnerEpoch {
		return 0, false, fmt.Errorf("%w: wall clock %dms exceeds max=%d (clock unit?)", errOwnerEpochMintTargetOutOfRange, nowMs, maxMintedOwnerEpoch)
	}
	return target, nowMs <= known, nil
}

// luaMintTargetCheck 校验铸造目标值 ARGV[9](见 luaMintEpochAndSetLocation):ARGV[1] 是规范十进制("0" 或无前导零),
// ARGV[9] 是无前导零的正十进制、严格大于 ARGV[1]、不超过 maxMintedOwnerEpoch。按串比较:规范十进制先比长度、
// 等长再逐字节比,不经 Lua double;也不用 Lua 的 `<` 比串 —— Lua 5.1 的串比较走 strcoll,Redis 启动时按环境
// 设了 LC_COLLATE(与 C++ handoff_sql_barrier.h kFenceLuaHelpers 的 bytecmp 同一个理由)。不合格回 error_reply,
// 在任何读写之前。
const luaMintTargetCheck = `
local function owner_epoch_dec_gt(a, b)
    if #a ~= #b then
        return #a > #b
    end
    for i = 1, #a do
        local x, y = string.byte(a, i), string.byte(b, i)
        if x ~= y then
            return x > y
        end
    end
    return false
end
local mint_target = ARGV[9]
if type(ARGV[1]) ~= "string" or not (ARGV[1] == "0" or string.match(ARGV[1], "^[1-9]%d*$"))
    or type(mint_target) ~= "string" or not string.match(mint_target, "^[1-9]%d*$")
    or not owner_epoch_dec_gt(mint_target, ARGV[1])
    or owner_epoch_dec_gt(mint_target, "9007199254740990") then
    return redis.error_reply("owner epoch mint target invalid")
end
`

// luaSetLocationIfEpoch:「当前 epoch == ARGV[1] 且 location 符合期望才写 location」,**不铸造**。
// 持有者没换的落点(同节点换图、dev 旁路下无标记的跨节点交接、samePlacement 的身份写)用它:location 里
// 记的 epoch 就是 ARGV[1] 本身。KEYS / ARGV 布局与 luaMintEpochAndSetLocation 相同(ARGV[3] 不用)。
//
// 分支顺序:epoch 不符返回 0 → location 已逐字节等于 ARGV[2] 返回 1 → location 期望不符返回 0 → SET 并返回 1。
// 第二步是 go-redis 原样重发 EVAL 时的幂等:首发已写、应答丢了,重发看到的 location 已是本次要写的值,
// 不再等于观察原文;不先认它,重发会被原文期望误拒成 19。状态与「本次写入」逐字节相同,认成功不会多改任何东西。
//
// 返回 1 = 已写(或已是要写的值);0 = epoch 被并发推进,或 location 已不是观察时那一份,什么都没改。
// 不能像铸造版那样返回 epoch 本身:期望值为 0(旧版从未铸造)时成功与冲突就分不开了。
const luaSetLocationIfEpoch = luaPlacementRevisionCheck + `
local cur = redis.call("GET", KEYS[1])
if cur == false then
    cur = "0"
end
if cur ~= ARGV[1] then
    return 0
end
if redis.call("GET", KEYS[2]) == ARGV[2] and (requested_revision == nil or requested_revision == '' or redis.call('GET',KEYS[4]) == ARGV[7]) then
    return 1
end
` + luaLocationExpectCheck + `
redis.call("SET", KEYS[2], ARGV[2])
` + luaWritePlacementRevision + `
return 1
`

// luaRollbackPlayerPlacement:推路由 / 重定向失败后撤掉本次落点(GO-2 根治,cross-zone-scene-travel.md
// §12.8)。location 退回本次写入之前的值;owner_epoch **只进不退**。
//
// 记号:下文 N 是源端持有(本次观察到)的 epoch,"N+1" 指本次铸出的值,"N+2" 指它再 +1 的回滚值。G3a 墙钟地板之后
// 铸出值是 max(N+1, 当前毫秒),不一定恰好是 N+1;本段推理只用到「铸出值 > N」与「回滚值 = 铸出值 + 1」,与此无关。
//
//	KEYS[1] = player:{id}:location
//	KEYS[2] = player:{id}:owner_epoch
//	KEYS[3] = player:{id}:handoff
//	KEYS[4] = player:{id}:location_revision(§16 位置修订侧车,随 location 一起退回)
//	KEYS[5] = player:{id}:location_revision_floor(只比不写)
//	KEYS[6] = player:{id}:handoff_fence(只读 handoff_fence 字段;不凭标记的 bump 必须给)
//	ARGV[1] = 本次写入的 location 精确字节(当前值必须仍是它)
//	ARGV[2] = 回滚后的 location 字节;空串 = 本次之前没有 location,DEL
//	ARGV[3] = 本次落点写进 location 的 epoch(当前值必须仍是它;键不存在按 "0")
//	ARGV[4] = "bump":本次铸造过,回滚再 INCR 一格(N+1 → N+2);
//	          "keep":本次没铸造,或同物理节点 epoch 0 的铸造,epoch 键不动
//	ARGV[5] = 本次铸造所凭的 handoff 标记原文;空串 = 不凭标记
//	ARGV[6] = 转写后的标记 "{N+2}:{原标记冒号后的原文}";空串 = 不转写(不凭标记 / keep)
//	ARGV[7] = 转写标记的 TTL 秒数(ownerepoch.HandoffTTL)
//	ARGV[8..10] = 本次落点核过的修订地板 / 本次写下的侧车原文 / 回滚后要恢复的侧车原文(location_revision.go)
//	ARGV[11..14] = 作废用,只有「铸造结果未知」的 bump 回滚才给(见下「作废」),其余调用不传:
//	          ARGV[11] 本次铸造观察到的 epoch(规范十进制;不传或空串 = 不作废)
//	          ARGV[12] 本次铸造观察到的 location 原文(空串 = 当时没有 location)
//	          ARGV[13] 本次铸造观察到的修订侧车原文(空串 = 没有)
//	          ARGV[14] 回滚之后的 epoch(= ARGV[3] + 1 的规范十进制,Go 侧算好,不经 Lua double)
//
// ARGV[2] 由调用方预先算好(planRouteRollback):bump 时恢复出的 location 已带 owner_epoch = N+2 与
// rollback_receipt = ARGV[5];keep 时是旧 location 的原字节。
//
// 返回值:
//
//	-after(≤ -2) bump 已回滚,after 是 INCR 的结果(必等于 ARGV[3]+1,Go 侧仍交叉校验);
//	1            keep 已回滚;
//	2            bump 已经回滚过(go-redis 重发,见下「重放识别」);
//	3            凭标记铸造,但所凭标记已不是那一份:**一个字节都不动**,保留本次落点;
//	4            不凭标记铸造,但交接资格原件已属于 N+1(目标节点已在 N+1 下登记):**一个字节都不动**,保留本次落点;
//	5            不凭标记铸造,资格原件比 N+1 新或写坏了(协议写者写不出,数据被动过):不当证据,**一个字节都不动**;
//	6            作废,不凭标记:首发没生效,已直接写成回滚之后的状态(epoch = ARGV[14],location = ARGV[2]);
//	7            作废,凭标记:首发没生效,所凭标记已删掉(或本来就不在了),epoch 与 location **一个字节都不动**;
//	0            location 或 epoch 已被并发请求推进,什么都没改(否则会覆盖后来者刚提交的归属)。
//
// 为什么 epoch 不退回旧值(旧写法把键 SET 回 N,两条已确认伤害):
//   - 伤害 1:「kafka-go 报错但 broker 其实已投递」时,目标节点 B 拿着 N+1 认领,写权行的代次抬到 N+1;
//     代次只升不降,回滚后仍持有玩家的源端以 N 发出的存盘被永久判 stale;
//   - 伤害 2:下一次铸造又铸出 N+1,同一个值被铸两次 —— 幽灵 B 手里的 N+1 与下一任持有者的 N+1 一样,
//     只剩写权行的实例号能分开两者。
//
// 单调回滚之后,回滚后的任何合法持有者(采纳了 N+2 的源端,或之后任何新落点)手里的 epoch 都大于任何被
// 回滚掉的值。代价:源端手里的 N 也过期了,它必须凭回执采纳 N+2 才能继续持有(见下)。
//
// 为什么凭标记的回滚要求标记原样还在(伤害 3,令牌互斥):目标节点载入前的入场登记(C++ handoff_sql_barrier.h
// kRegisterFenceLua)先核对 owner_epoch == N+1、再登记资格原件并删掉继承来的标记;载入时的 A2′(kConfirmFenceLua,只读)
// 再核对登记的原件仍是现任,确认之后才建实体。登记与这里是同一 Redis 上的原子 Lua,只能先后执行:登记在先 → 标记已删,
// 这里回 3、归属留在 B,源端读到 (N+1, 指向 B) 销毁自己;这里在先 → epoch 已是 N+2,登记回 -1,B 拒建实体、
// 认领不了 N+1。「报错但已投递」不再造成双持有与回档。同一条也收住「回滚晚于源端取证」:源端原子删掉本族标记之后,
// 迟到的回滚只能回 3。
//
// 为什么不凭标记的回滚要先看交接资格原件(伤害 4,没有 location 的现任):首次落点、第二条腿、死节点接管
// 没有交接标记可查。目标节点 B 在建实体、认领存档之前,先跑入场登记(C++ handoff_sql_barrier.h
// kRegisterFenceLua):核对 owner_epoch == N+1,再把 N+1 代的资格原件写进 handoff_fence(role_admission_system.cpp
// 登记成功才 Activate → 认领)。原件的代次只升不降(登记拒更小的代次,交接采纳只会抬高,冻结 / 撤销 / 释放 /
// 取证这些写者都按 sameholder 保持代次不变)。所以这里与登记同样只能先后执行:
// 登记在先 → 原件已属于 N+1,这里回 4、归属留在 B(location 仍指向 B,之后的
// 换图 / 重登按 B 是持有者走换手门);这里在先 → epoch 已是 N+2,登记回 -1,B 认领不了 N+1。
// 以前不看原件,登记在先时回滚照样 INCR 并删掉 location:B 拿着 N+1 认领了写权行、却没有 location,
// 下一次换图 / 重登按首次落点铸新代次,B 最后一次提交之后的进度被新认领围掉(§12.8 第十三节残余,已收口)。
// 判据与无资格持有者撤销(unqualified_holder_revoke.go decideUnqualifiedRevoke)同口径:原件缺失或代次 < N+1
// 才算「没有任何进程在 N+1 下登记过」;原件写坏或比 N+1 新(协议写者写不出,只能是 Redis 被回退 / 手工改过)
// 时不当证据,回 5,一个字节都不写(fail-closed:证明不了就不做可能造出无 location 现任的那一步),由告警转人工
// 核对。原件按 C++ 的 fence() 解析(luaCppHandoffFenceHelpers),与登记脚本同一口径。
// 凭标记的回滚不需要这一步:登记成功会在同一段 Lua 里删掉标记,标记原样还在就说明写下它之后没有任何
// 登记成功过,令牌已经互斥。
//
// 回执与转写 —— 源端怎么知道自己被回滚了:
//   - 回执 = 所凭标记原文,写在恢复出的 location 里(PlayerLocation.rollback_receipt),与 INCR 同一段
//     Lua 原子落地。源 scene 的 ResolveTravelOutcome 只认与自己本次标记原文逐字节相同的回执,并且先在
//     同一原子脚本里删掉本次交接这一族标记,才采纳 N+2;
//   - 标记转写成 "{N+2}:{同一 saved_at_ms}":它说的「t 时刻的状态已落盘、持有者不再写」依然为真。源端
//     落到销毁侧(应答与取证都迟到、玩家重登)时,改派 / 重登凭它过换手门(marker.Epoch == 观察值),
//     不会卡在 18;后缀逐字节不变,源端按 saved_at_ms 的本族删除才删得到它。
//
// 分支顺序与写入纪律(改之前必读,任何一条被改掉都会重新打开「带着活标记解冻」的回档口子):
//   - 先比 location 与 epoch,再查令牌。首发回 -after 之后源端可能随即删掉转写标记,重发必须走到
//     「重放识别」回 2,不能因为标记不在了变成 3;
//   - 只在原标记原样还在时转写;**重放分支一个字节都不写**,尤其不重写转写标记 —— 否则源端删除之后,
//     一次迟到的重发会把标记重新写活;
//   - 源端必须用原子脚本删掉本族标记之后才能采纳;应答里的 owner_epoch_after_rollback 永不作为采纳凭证。
//
// 重放识别(返回 2):对同一条 EVAL 的原样重发(历史上 go-zero 客户端 MaxRetries=3 会自动重发;现在的共享连接池
// playerredis MaxRetries=-1 不自动重发,保留它防日后换回会重发的客户端)。首发已执行时状态是 (epoch = ARGV[3]+1, location = ARGV[2])。
// 两段回执的落盘确认不靠这里:回滚只走共享连接池,确认另由铸造通道上的 luaConfirmPendingRollback 写回原值后等 WAITAOF。能同时造出这两样的只有本请求自己的回滚:ARGV[2] 里带着
// N+2 与旧 UpdateTime,凭标记时还带唯一的回执;铸造只写 UpdateTime = now 的新字节,造不出 ARGV[2](本请求
// 铸造 EVAL 的重发在回滚之后到达时,epoch 已是它观察值 +2,铸造 Lua 回 0,也不写)。
// ARGV[2] 为空(DEL)时的误报要「首发从未执行 + 别人铸出 ARGV[3]+1 + LeaveScene 又删掉 location」同时成立,
// 后果只是人数多还一次(已登记的残余,LeaveScene 要等约 30s 的断线租约)。
// keep 回滚永不返回 2:另一个不铸造的落点在同一秒把同一 scene/node/zone/epoch 写回,字节与 ARGV[2] 完全
// 相同(UpdateTime 秒级,多副本间还有时钟偏差),证明不了是本请求所为,误报会让调用方多还一次人数。
//
// tonumber 比较:epoch 远小于 2^53,双精度下精确;cur 被写坏(非数字)时得 nil,比较为假,回 0。
//
// 作废(返回 6 / 7,2026-11-12,zone-redis-regression-guard-20261022.md §4.3.5)—— 只对铸造结果未知的 bump 回滚:
// 结果未知时首发可能还没到 Redis:卡在连接里,或 Redis 停顿期间与本脚本一起排在各自的连接上、恢复之后谁先执行不一定。
// 只按「已生效」回滚的话,首发晚于本脚本执行时回滚 CAS 不过,首发随后照样生效,留下一条没人知道的落点。所以走到最后
// (状态既不是本次落点,也不是回滚之后)时,再认一次「状态还是本次铸造观察到的那一份」(epoch == ARGV[11]、
// location == ARGV[12]、侧车 == ARGV[13]);是,就让迟到的首发再也过不了它自己的 CAS:
//   - 不凭标记(首次落点 / 第二条腿 / 死节点接管):直接写成回滚之后的状态,epoch 越过铸出值(ARGV[14])。首发比的是
//     「epoch == 观察值」,从此不成立。终态与「生效了再回滚」完全相同,重发照样走上面的重放识别回 2。这几种落点没有
//     持有者,抬 epoch 不伤任何人。不看交接资格原件:铸出值从未进过 Redis,不可能有节点在它之下登记过。
//   - 凭标记(跨节点 / 跨 zone 交接):只删掉所凭的标记。首发要求标记原样还在,删掉之后它回 -1。epoch 与 location 不动:
//     源端仍持有玩家,手里的 epoch 仍然有效,收到 7 之后取证读到「epoch 没变」照常解冻(它取证时自己也会删这份标记)。
//     不抬 epoch:抬了源端就得凭回执采纳,回执又要等落盘确认,而铸造通道刚出过错,多半确认不了,白踢一次线。
//     标记已经不在(源端先取证 / 撤回了)同样回 7:首发一样过不了标记比对。
//   - keep(同节点 epoch 0 的铸造)不作废:持有节点可能已经缓存了铸出值,抬 epoch 会废黜它。调用方不给 ARGV[11]。
//
// 于是本脚本与迟到的首发谁先执行都收得住:首发在先,上面的回滚分支撤掉它;本脚本在先,作废,首发写不进去。
// 状态被别的请求改过(既不是观察到的那一份,也不是本次落点)照旧回 0。侧车只在作废分支里才认观察到的那一份(ARGV[13]),
// 回滚与重放识别两个分支对侧车的要求不变。
const luaRollbackPlayerPlacement = luaCppHandoffFenceHelpers + `
local void_epoch = ARGV[11]
local void_requested = void_epoch ~= nil and void_epoch ~= ''
local tag_is_placement, tag_is_observed = true, true
if ARGV[8] ~= nil and ARGV[8] ~= '' then
    if redis.call('GET',KEYS[5]) ~= ARGV[8] then return 0 end
    local tag = redis.call('GET',KEYS[4]) or ''
    tag_is_placement = tag == ARGV[9] or tag == ARGV[10]
    tag_is_observed = void_requested and tag == ARGV[13]
    if not tag_is_placement and not tag_is_observed then return 0 end
end
local loc = redis.call("GET", KEYS[1])
local cur = redis.call("GET", KEYS[2])
if cur == false then
    cur = "0"
end
local function restore_location()
    if ARGV[2] == "" then
        redis.call("DEL", KEYS[1])
    else
        redis.call("SET", KEYS[1], ARGV[2])
    end
    if KEYS[4] ~= nil then
        if ARGV[10] ~= nil and ARGV[10] ~= '' then redis.call('SET',KEYS[4],ARGV[10])
        else redis.call('DEL',KEYS[4]) end
    end
end
if tag_is_placement and loc == ARGV[1] and cur == ARGV[3] then
    if ARGV[5] ~= "" and redis.call("GET", KEYS[3]) ~= ARGV[5] then
        return 3
    end
    if ARGV[4] == "bump" and ARGV[5] == "" then
        if KEYS[6] == nil or not uint(ARGV[3]) then
            return redis.error_reply("ROUTE_ROLLBACK fence shape")
        end
        local raw = redis.call("HGET", KEYS[6], "handoff_fence")
        if raw ~= false then
            local held = fence(raw)
            if not held then
                return 5
            end
            local order = cmp(held.e, ARGV[3])
            if order == 0 then
                return 4
            end
            if order > 0 then
                return 5
            end
        end
    end
    local after = 0
    if ARGV[4] == "bump" then
        after = redis.call("INCR", KEYS[2])
    end
    restore_location()
    if ARGV[6] ~= "" then
        redis.call("SET", KEYS[3], ARGV[6], "EX", ARGV[7])
    end
    if ARGV[4] == "bump" then
        return -after
    end
    return 1
end
if tag_is_placement and ARGV[4] == "bump" and tonumber(cur) == tonumber(ARGV[3]) + 1 then
    if (ARGV[2] == "" and loc == false) or (ARGV[2] ~= "" and loc == ARGV[2]) then
        return 2
    end
end
if void_requested and tag_is_observed and ARGV[4] == "bump" and cur == void_epoch and (loc or "") == ARGV[12] then
    if ARGV[5] ~= "" then
        if redis.call("GET", KEYS[3]) == ARGV[5] then
            redis.call("DEL", KEYS[3])
        end
        return 7
    end
    if ARGV[14] == nil or ARGV[14] == "" then
        return redis.error_reply("ROUTE_ROLLBACK void shape")
    end
    redis.call("SET", KEYS[2], ARGV[14])
    restore_location()
    return 6
end
return 0
`

// rollbackPlayerPlacement 的结果标签(scene_manager_enter_scene_rollback_total{outcome}):
//
//	rolled_back / already_rolled_back / superseded / redis_error  见 rollbackPlayerPlacement;
//	marker_gone  凭标记铸造的回滚发现所凭标记已不是那一份(目标节点 A2′ 已消费令牌、源端已取证或撤回),
//	             一个字节都没动,本次落点保留;
//	target_registered 不凭标记铸造的回滚发现目标节点已在本次铸出的代次下登记(Kafka 报错但已投递),
//	             一个字节都没动,本次落点保留;
//	fence_not_proof 不凭标记铸造的回滚读到比本次铸出值新、或写坏了的交接资格原件,不当证据,一个字节都没动;
//	plan_error   回滚计划构造失败(planRouteRollback,按构造不可达),没有回滚;
//	voided       铸造结果未知、首发没生效、不凭标记:已直接写成回滚之后的状态,迟到的首发 CAS 不过;
//	marker_voided 铸造结果未知、首发没生效、凭标记:所凭标记已删掉(或已不在),epoch 与 location 没动。
const (
	rollbackOutcomeRolledBack        = "rolled_back"
	rollbackOutcomeAlreadyRolledBack = "already_rolled_back"
	rollbackOutcomeSuperseded        = "superseded"
	rollbackOutcomeRedisError        = "redis_error"
	rollbackOutcomeMarkerGone        = "marker_gone"
	rollbackOutcomeTargetRegistered  = "target_registered"
	rollbackOutcomeFenceNotProof     = "fence_not_proof"
	rollbackOutcomePlanError         = "plan_error"
	rollbackOutcomeVoided            = "voided"
	rollbackOutcomeMarkerVoided      = "marker_voided"
)

// errOwnerEpochConflict 表示落点 CAS 失败:epoch 或 location 被并发推进 —— 有并发的 EnterScene 抢先推进了
// epoch,或 location 原文在本次观察之后被改写 / 删除(luaLocationExpectCheck)。Redis 未被改动,调用方翻成
// constants.ErrOwnerEpochConflict(可重试)。
var errOwnerEpochConflict = errors.New("owner epoch advanced by a concurrent EnterScene")

// errOwnerEpochMintNotDurable 表示铸造已经写进 zone Redis 内存(epoch 与 location 都已推进),但 WAITAOF 没有确认
// 它落盘:份数不足、等满超时、WAITAOF 被拒或回复读失败(docs/design/zone-redis-regression-guard-20261022.md §4.3.2)。
// 与其余落点错误不同,placePlayerLocation 返回它时 placedLocation **有效**,调用方必须按「推路由失败」收尾:不推
// 路由 / 重定向,用这份 placed 走 rollbackPlacementAfterPushFailure(两段回执的单调回滚),回 ErrKafkaRoute(可重试)。
// 新 epoch 不得交给任何节点:Redis 崩溃或切主丢掉它时,缓存着它的持有者手里的代次 Redis 已经不认识 —— 之后它的交接
// 标记写不出来(C++ kPublishMarkDirectLua 要求 owner_epoch 等于缓存值),而从 Redis 推进的下一次铸造会造出另一个持有者,
// 旧持有者在新持有者认领之后的第一笔存盘被写权行拒为 STALE_OWNER,丢掉上次存盘以来的进度。回滚出来的值同理,
// 所以它也要确认落盘之后才许源端采纳(§4.3.4)。
// 用 errors.Is 判;具体原因在包装链里,只进日志。忘了特判它的调用方落进通用错误分支(回 3、不回滚、不发路由),
// 新 epoch 照样没交出去,方向是 fail-closed。
var errOwnerEpochMintNotDurable = errors.New("owner epoch mint not confirmed durable")

// errOwnerEpochMintResultUnknown 表示铸造 EVAL 的结果未知,首发可能已经生效,也可能没有。两种来源:svc 报
// ErrOwnerEpochMintResultUnknown(传输错误之后重发耗尽、预算不够、重发被拒等);或在新连接上重发之后回了 0 / -1 ——
// 不凭标记的铸造认不出自己的写,凭标记时源端可能在两次发送之间撤回或取证删掉了标记。
// 与 errOwnerEpochMintNotDurable 一样,placePlayerLocation 返回它时 placedLocation **有效**,是这次计划写下的落点。
// 调用方不推路由 / 重定向,先用它回滚或作废(rollbackOrVoidUnknownMint):生效了就按原字节撤掉,铸出的值作废、一次都没下发;
// 还没生效就把迟到的首发作废;状态已被并发改写则什么都不改。再按之后的 location 退人数,回 ErrKafkaRoute。以前这里回 19 / 3、不回滚:生效了的那次
// 落点(没确认落盘的值、指向从未载入玩家的目标)留在 Redis 里,之后的同落点重连会原样下发它
// (zone-redis-regression-guard-20261022.md §4.3.4)。
var errOwnerEpochMintResultUnknown = errors.New("owner epoch mint result unknown")

// errOwnerEpochMinterMissing:svcCtx.OwnerEpochMint 为 nil(生产恒非 nil,servicecontext.go)。不退回 go-zero 上无确认
// 的铸造,一个字节都不写,调用方按通用落点错误回 3。
var errOwnerEpochMinterMissing = errors.New("owner epoch minter not configured; refusing to mint without durability confirmation")

// ownerEpochMintRouteReserveSlack:给铸造截止时间时,在 Kafka 同步写超时之外再给回滚 Lua 与回包留的时间。
const ownerEpochMintRouteReserveSlack = 300 * time.Millisecond

// ownerEpochMintContext 给铸造(EVAL + WAITAOF)一个比请求更早的截止时间:请求截止 − (Kafka 同步写超时 + 余量)。
//
// 铸造之后还要同步推一次路由 / 重定向(kafka.Writer 的 WriteTimeout,不受请求 ctx 约束),失败再跑回滚 Lua。
// WAITAOF 若把请求预算用光,推路由失败的应答就赶不上 zrpc 服务端超时:调用方只拿到 DeadlineExceeded,
// C++ 源 scene 按「结果未知」冻满 30s 看门狗(scene_manager_service.yaml Timeout 注释的不等式)。
// svc 的 EvalAndConfirm 再按这个截止算 WAITAOF 的等待上限(min(配置值, 剩余 − 100ms)),不够 1ms 就一条都不发
// (svc.ErrOwnerEpochMintNotSent)。请求没有截止时间(测试夹具、无超时的调用方)时原样返回,WAITAOF 按配置值等。
func ownerEpochMintContext(ctx context.Context, c *config.Config) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, deadline.Add(-(c.EffectiveKafkaWriteTimeout() + ownerEpochMintRouteReserveSlack)))
}

// observeMintDurability 把一次**已写进 Redis** 的铸造的落盘结论翻成 placePlayerLocation 的返回:Disabled / Confirmed
// 返回 nil;NotDurable / Error 返回包装了 errOwnerEpochMintNotDurable 的错误。两项份数都配 0(Disabled)时不计指标。
func observeMintDurability(result svc.MintEvalResult) error {
	switch result.Durability {
	case svc.MintDurabilityDisabled:
		return nil
	case svc.MintDurabilityConfirmed:
		metrics.ObserveOwnerEpochMintDurable(metrics.OwnerEpochMintDurableConfirmed, result.Elapsed)
		return nil
	case svc.MintDurabilityNotDurable:
		metrics.ObserveOwnerEpochMintDurable(metrics.OwnerEpochMintDurableNotDurable, result.Elapsed)
	default:
		metrics.ObserveOwnerEpochMintDurable(metrics.OwnerEpochMintDurableError, result.Elapsed)
	}
	return fmt.Errorf("%w: %v", errOwnerEpochMintNotDurable, result.DurableErr)
}

// errHandoffWithdrawn 表示预检时读到的 handoff 标记在落点那一刻已经不在(或被换过):
// 源 scene 撤回了交接(应答超时 / 玩家取消),它即将解冻继续持有玩家。Redis 未被改动,
// 调用方翻成 constants.ErrHandoffPending(可重试)。
var errHandoffWithdrawn = errors.New("handoff marker withdrawn by the source scene")

// currentOwnerEpoch 读当前归属 epoch,不铸造。键不存在返回 0(旧版 / 从未分配)。
// 值损坏(非十进制整数)按错误返回:那是存储被写坏,不是可以猜的状态。
func currentOwnerEpoch(svcCtx *svc.ServiceContext, playerID uint64) (uint64, error) {
	raw, err := playerRedisGet(svcCtx, ownerepoch.OwnerEpochKey(playerID))
	if err != nil {
		return 0, err
	}
	return ownerepoch.ParseEpoch(raw)
}

// storeObservedOwnerEpoch 读 scene 报回来的「存档写权行上见过的代次」(ownerepoch.StoreObservedKey),铸造要越过它
// (mintTargetEpoch)。键不存在返回 0。读失败按错误返回:铸造随之按通用落点错误回 3,Redis 一个字节都没改。
// 值不是十进制只打 ERROR、按 0 处理:这把键只决定 Redis 回退之后多快恢复,不参与任何围栏判定(写权的围栏是 TiDB
// 写权行),坏值不该把这名玩家挡在门外;下一次认领被拒时 scene 会用正确的值盖掉它。
func storeObservedOwnerEpoch(svcCtx *svc.ServiceContext, playerID uint64) (uint64, error) {
	raw, err := playerRedisGet(svcCtx, ownerepoch.StoreObservedKey(playerID))
	if err != nil {
		return 0, err
	}
	epoch, parseErr := ownerepoch.ParseEpoch(raw)
	if parseErr != nil {
		logx.Errorf("[OwnerEpochMint] player=%d store-observed owner_epoch %q is not a decimal number; ignored: %v", playerID, raw, parseErr)
		return 0, nil
	}
	return epoch, nil
}

// rollbackMode 是回滚对 owner_epoch 键的处理方式,即回滚 Lua 的 ARGV[4]。
type rollbackMode uint8

const (
	// rollbackModeKeep:epoch 键不动,location 按旧的原字节退回。用于本次没铸造的落点(同物理节点换图、
	// dev 旁路),以及同物理节点 epoch 0 的铸造(§12.6.9(c):路由的目标就是持有节点本身,投递成功时它
	// 缓存的就是铸出值,再 INCR 会废黜合法持有者)。
	rollbackModeKeep rollbackMode = iota
	// rollbackModeBump:本次铸造过(N → N+1),回滚再 INCR 一格到 N+2,只升不降。
	rollbackModeBump
)

// String 是 Lua 实参与日志里的写法,两边必须一致。
func (m rollbackMode) String() string {
	if m == rollbackModeBump {
		return "bump"
	}
	return "keep"
}

// routeRollbackPlan 是一次路由失败回滚要交给 Lua 的全部内容,由 planRouteRollback 一次算好。
// 首发与 go-redis 的原样重发用的是同一份字节 —— 重放识别靠 location 与 restoredRaw 逐字节相等。
type routeRollbackPlan struct {
	mode rollbackMode
	// restoredRaw 是回滚后的 location 原文;"" = DEL(本次之前没有 location)。
	restoredRaw string
	// epochAfter 是回滚后 owner_epoch 的值:bump = placed.epoch+1;keep = placed.epoch。
	epochAfter uint64
	// requiredMarker 是本次铸造所凭的 handoff 标记原文;"" = 不凭标记。Lua 里它必须原样还在才回滚,
	// bump 时它也就是写进恢复出的 location 的回滚回执。
	requiredMarker string
	// forwardMarker 只在 bump 且凭标记时非空:"{epochAfter}:" + requiredMarker 第一个冒号之后的**原文**。
	forwardMarker string
	// finalRaw 只在两段回执时非空(planRouteRollbackWith 的 pendingReceipt 为真、且是凭标记的 bump):此时 restoredRaw 里写的
	// 是待确认回执(ownerepoch.PendingRollbackReceipt(requiredMarker)),finalRaw 是同一条 location 只把回执换成正式回执
	// (requiredMarker)的原文。回滚确认落盘之后由 upgradeRollbackReceipt 按 CAS 把 restoredRaw 改成它
	// (docs/design/zone-redis-regression-guard-20261022.md §4.3.4)。
	finalRaw string
	// voidUnapplied 只在铸造结果未知的回滚里为真(rollbackOrVoidUnknownMint):状态还是本次铸造观察到的那一份时,同一段脚本
	// 把迟到的首发作废(luaRollbackPlayerPlacement「作废」)。只对 bump 成立,而且要有观察原文可比(placed.observedKnown)。
	voidUnapplied bool
}

// planRouteRollback 决定路由 / 重定向失败后怎么撤掉本次落点(取代旧的 rollbackEpochFor:旧写法把 epoch
// 退回旧值,会同值重铸并让合法持有者的存盘被永久判 stale,见 luaRollbackPlayerPlacement)。
//
//   - old / oldRaw:本次 EnterScene 开头读到的旧 location 与其原文(陈旧 zone / 死节点接管时调用方已把两者
//     一起清空,回滚 = DEL);oldZoneID:调用方按位置记录(没有 zone_id 的历史记录按 ownZoneOfScene)解析出的旧 zone,是权威值。
//   - requiredMarker:本次铸造所凭的 handoff 标记原文(placementGuard.requiredMarker)。
//   - keepMintedEpoch:同物理节点 epoch 0 的铸造(enterscenelogic.go sameNodeZeroMint)。
//
// keep(!placed.minted 或 keepMintedEpoch):restoredRaw = oldRaw 原字节,epochAfter = placed.epoch。epoch 从不
// 回退、也不会把同一个值铸两次,与单调方案一致。
//
// bump(其余铸造过的落点):epochAfter = placed.epoch+1(placed.epoch ≥ 1,所以 ≥ 2)。old == nil(首次落点、
// 死节点接管、陈旧 zone)时 restoredRaw = "",回滚 = DEL;old != nil 时克隆旧 location、改下面三处后 Marshal
// 一次(首发与 go-redis 重发用同一份字节):
//   - OwnerEpoch = epochAfter:同节点落点的补种按 location 记录值补回缺失的键,这里必须写新值,否则键被
//     淘汰后补种会把单调性写坏;
//   - RollbackReceipt = requiredMarker:总是覆盖,不凭标记时就清掉旧回执;
//   - ZoneId 为 0 时回填 oldZoneID:不回填的话,C++ 判「location 指回本节点本 zone」必失败,只能多销毁一次
//     (顺带的语义变化:之后的 samePlacement 判定对这条记录从「按跨节点 fail-closed」变成按权威 zone 判)。
//
// UpdateTime 与 PendingSceneConfId 原样保留,等待落点的有效期判断不受影响。
//
// forwardMarker 冒号后的部分按原文字节拼,不经 ParseHandoff / String 重新格式化:转写标记与原标记的
// saved_at_ms 后缀必须逐字节相同,C++ 源端按后缀删除本族标记才认得出它。
//
// 返回 error 的情况按构造都不可达;调用方记 plan_error、不回滚、不退人数(fail-closed:本次落点留在 Redis,
// 源端取证读到 epoch 已变、location 不指回自己,走销毁侧):
//   - old 与 oldRaw 不成对;
//   - keep 却凭标记(令牌互斥只对 bump 成立:keep 不 INCR,A2′ 拦不住已投递的目标节点);
//   - 铸造过的落点 epoch 为 0;
//   - bump 凭标记却没有旧 location(凭标记放行必有旧 location);
//   - 所凭标记解析不了;
//   - 恢复出的 location 序列化失败。
func planRouteRollback(old *smpb.PlayerLocation, oldRaw string, oldZoneID uint32, placed placedLocation,
	requiredMarker string, keepMintedEpoch bool) (routeRollbackPlan, error) {
	return planRouteRollbackWith(old, oldRaw, oldZoneID, placed, requiredMarker, keepMintedEpoch, false)
}

// planRouteRollbackWith 是 planRouteRollback 的本体。pendingReceipt 为真(两段回执,§4.3.4;生产的回滚一律如此,
// rollbackPlacementAfterPushFailure)时,凭标记的 bump 在恢复出的 location 里写待确认回执,并另备一份只差回执的正式原文
// finalRaw;不凭标记或 keep 的计划与 pendingReceipt 无关(没有回执,恢复出的 location 不会被源端凭回执采纳)。
// pendingReceipt 为假(planRouteRollback)只剩单测在用:按正式回执的形状直接验回滚 Lua 本身。
func planRouteRollbackWith(old *smpb.PlayerLocation, oldRaw string, oldZoneID uint32, placed placedLocation,
	requiredMarker string, keepMintedEpoch bool, pendingReceipt bool) (routeRollbackPlan, error) {
	if (old == nil) != (oldRaw == "") {
		return routeRollbackPlan{}, fmt.Errorf("decoded old location and its raw bytes do not pair up: old_nil=%v raw_len=%d", old == nil, len(oldRaw))
	}
	if !placed.minted || keepMintedEpoch {
		if requiredMarker != "" {
			return routeRollbackPlan{}, fmt.Errorf("a keep rollback cannot rely on handoff marker %q", requiredMarker)
		}
		return routeRollbackPlan{mode: rollbackModeKeep, restoredRaw: oldRaw, epochAfter: placed.epoch}, nil
	}
	if placed.epoch == 0 {
		return routeRollbackPlan{}, errors.New("a minted placement epoch cannot be 0")
	}
	plan := routeRollbackPlan{mode: rollbackModeBump, epochAfter: placed.epoch + 1, requiredMarker: requiredMarker}
	if requiredMarker != "" {
		if old == nil {
			return routeRollbackPlan{}, fmt.Errorf("the mint that relied on handoff marker %q has no old location", requiredMarker)
		}
		if _, err := ownerepoch.ParseHandoff(requiredMarker); err != nil {
			return routeRollbackPlan{}, fmt.Errorf("parse the handoff marker the mint relied on: %w", err)
		}
		_, savedAtText, _ := strings.Cut(requiredMarker, ":")
		plan.forwardMarker = strconv.FormatUint(plan.epochAfter, 10) + ":" + savedAtText
	}
	if old == nil {
		return plan, nil
	}
	restored := proto.Clone(old).(*smpb.PlayerLocation)
	restored.OwnerEpoch = plan.epochAfter
	restored.RollbackReceipt = requiredMarker
	if restored.ZoneId == 0 {
		restored.ZoneId = oldZoneID
	}
	data, err := proto.Marshal(restored)
	if err != nil {
		return routeRollbackPlan{}, fmt.Errorf("marshal rolled-back location: %w", err)
	}
	plan.restoredRaw = string(data)
	if pendingReceipt && requiredMarker != "" {
		// 两段回执:先落待确认形态,确认落盘之后再按 CAS 换成上面这份正式原文。两份只差回执,其余字节同源。
		plan.finalRaw = plan.restoredRaw
		restored.RollbackReceipt = ownerepoch.PendingRollbackReceipt(requiredMarker)
		pendingData, err := proto.Marshal(restored)
		if err != nil {
			return routeRollbackPlan{}, fmt.Errorf("marshal location with a pending rollback receipt: %w", err)
		}
		plan.restoredRaw = string(pendingData)
	}
	return plan, nil
}

// rollbackVerdict 是一次回滚 EVAL 返回值的解读。
type rollbackVerdict struct {
	// outcome 取 rollbackOutcome*,原样计入 scene_manager_enter_scene_rollback_total。
	outcome string
	// restored = location 此刻已处于回滚后的状态,调用方据此退人数。
	restored bool
	// echo 填进 EnterSceneResponse.owner_epoch_after_rollback;0 = 本应答不对 epoch 做任何断言。
	echo uint64
	// drift = 返回值与计划的模式 / epoch 对不上:Lua 与 Go 的约定被改岔了。仍按已回滚处理(Lua 确实走了
	// 回滚分支),但不回显 epoch。
	drift bool
}

// classifyRollbackReply 把 luaRollbackPlayerPlacement 的返回值翻成结论。纯函数,单测见 TestClassifyRollbackReply。
//
//	≤ -2  bump 且 -signed == epochAfter → rolled_back,回显 epochAfter;否则 rolled_back + drift,不回显
//	1     rolled_back;bump 计划收到 1 记 drift
//	2     bump → already_rolled_back,回显 epochAfter;keep 按构造不可能 → 与未知值同归 redis_error
//	3     marker_gone,没回滚
//	4     不凭标记的 bump → target_registered,没回滚;其余计划按构造不可能 → redis_error
//	5     不凭标记的 bump → fence_not_proof,没回滚;其余计划按构造不可能 → redis_error
//	6     要求作废、不凭标记 → voided:状态已是回滚之后的那一份(restored),回显 epochAfter;其余计划 → redis_error
//	7     要求作废、凭标记 → marker_voided:epoch 与 location 没动(不算 restored),不回显;其余计划 → redis_error
//	0     superseded,没回滚
//	其余  redis_error(结果未知),没回滚 —— 不混进 superseded,那会把约定漂移藏成「并发推进」
func classifyRollbackReply(signed int64, plan routeRollbackPlan) rollbackVerdict {
	bump := plan.mode == rollbackModeBump
	switch {
	case signed <= -2:
		if bump && uint64(-signed) == plan.epochAfter {
			return rollbackVerdict{outcome: rollbackOutcomeRolledBack, restored: true, echo: plan.epochAfter}
		}
		return rollbackVerdict{outcome: rollbackOutcomeRolledBack, restored: true, drift: true}
	case signed == 1:
		return rollbackVerdict{outcome: rollbackOutcomeRolledBack, restored: true, drift: bump}
	case signed == 2 && bump:
		return rollbackVerdict{outcome: rollbackOutcomeAlreadyRolledBack, restored: true, echo: plan.epochAfter}
	case signed == 3:
		return rollbackVerdict{outcome: rollbackOutcomeMarkerGone}
	case signed == 4 && bump && plan.requiredMarker == "":
		return rollbackVerdict{outcome: rollbackOutcomeTargetRegistered}
	case signed == 5 && bump && plan.requiredMarker == "":
		return rollbackVerdict{outcome: rollbackOutcomeFenceNotProof}
	case signed == 6 && bump && plan.voidUnapplied && plan.requiredMarker == "":
		return rollbackVerdict{outcome: rollbackOutcomeVoided, restored: true, echo: plan.epochAfter}
	case signed == 7 && bump && plan.voidUnapplied && plan.requiredMarker != "":
		return rollbackVerdict{outcome: rollbackOutcomeMarkerVoided}
	case signed == 0:
		return rollbackVerdict{outcome: rollbackOutcomeSuperseded}
	default:
		return rollbackVerdict{outcome: rollbackOutcomeRedisError}
	}
}

// rollbackPlacementKeys 是 luaRollbackPlayerPlacement 的 KEYS,全部在玩家自己的 slot 上(scene_keys_contract_test.go)。
func rollbackPlacementKeys(playerID uint64) []string {
	return []string{getPlayerLocationKey(playerID), ownerepoch.OwnerEpochKey(playerID), ownerepoch.HandoffKey(playerID), locationRevisionKey(playerID), locationRevisionFloorKey(playerID), handofffence.Key(playerID)}
}

// rollbackPlayerPlacement 按计划执行回滚 Lua(location 退回、铸造过的 epoch 再前进一格、凭标记时写回执并
// 转写标记),返回 (restored, echo):
//
//	rolled_back          本次执行完成了回滚                                → true;bump 回显 epochAfter
//	already_rolled_back  go-redis 重发时首发已经回滚过(见 Lua)             → true(人数照还,否则漏还);回显 epochAfter
//	marker_gone          凭标记铸造,所凭标记已不是那一份,什么都没动       → false
//	target_registered    不凭标记铸造,目标节点已在铸出值下登记,什么都没动 → false
//	fence_not_proof      不凭标记铸造,资格原件比铸出值新或写坏,什么都没动 → false
//	superseded           位置或 epoch 已被并发请求推进,什么都没动          → false
//	redis_error          Redis 出错(玩家域句柄不自动重发),或返回值无法解读  → false
//
// target_registered 与 marker_gone 是同一种终态:路由其实已投递,目标节点在当前代下持有玩家,location 正指向它,
// 人数也正对应它;调用方照回 ErrKafkaRoute(可重试),之后的重试 / 重登按「location 指向目标节点」走既有路径
// (同落点重连、原场景接回,或换到别处时过换手门)。
// fence_not_proof 时 location 留在本次落点上,资格原件要人工核对(runbook),与 plan_error 一样告警。
//
// restored 决定调用方要不要把人数也退回去;echo 只进 ErrKafkaRoute 应答供日志排障,**绝不是采纳凭证**。
// 每种结果计一次 scene_manager_enter_scene_rollback_total{outcome},日志统一前缀 [RouteRollback]。
//
// marker_gone 之后本次落点留在 Redis(B 或等待落点上,epoch = N+1)。两种来源的终态都自洽:目标节点的 A2′
// 已消费令牌 → 玩家在目标节点正常游戏;源端已取证 / 撤回 → 源端读到 (N+1, 不指回自己) 自行销毁,location
// 停在从未载入的目标上(与「回滚晚于源端取证」同一终态)。分辨方法:查目标节点有没有 inherit /
// HandlePlayerAsyncLoaded 日志,以及源 scene 的裁决日志(runbook)。
//
// redis_error 时本函数不知道回滚执行了没有(读超时那一类可能已执行),Redis 里可能留着本次
// 落点:epoch 已推进、location 指向新落点 / 等待落点。有意**不做应用层重试**:
//   - 持续出错时再试多半同样失败,只会把 handler 往源端看门狗(30s)推;
//   - zrpc 服务端超时之后,这次应答本来就到不了源端;
//   - 回滚晚于源端裁决落地更糟:location 会指回一个已经不在的实体(凭标记的回滚会因标记已被源端删掉而回
//     marker_gone,不凭标记的没有这层保护)。
//
// redis_error 之后谁来收尾,取决于调用点(两者都由源端的原子取证脚本 —— 删本族标记 + 读 epoch / location ——
// 裁决。回滚实际没执行时判成「已被放行」,走下面两支;读超时一类、回滚其实已执行时,凭标记的那一支留下了
// 回执,源端凭回执采纳解冻(判定表 B5),下面两支都不发生):
//   - 跨 zone 第一条腿(handleCrossZoneRedirect):源 scene 会重置客户端(失败 tip + 踢线 34),
//     玩家重登落到等待落点;
//   - 同 zone 路由失败(rollbackEnterSceneAfterRouteFailure):源端**不**重置客户端,源实体被
//     销毁而 gate 会话仍绑在源节点上 —— 玩家挂在哑连接上,要等客户端自己断线重登(已知限制,
//     cross-zone-scene-travel.md §12)。
func rollbackPlayerPlacement(svcCtx *svc.ServiceContext, log logx.Logger, playerID uint64,
	placed placedLocation, plan routeRollbackPlan) (restored bool, echo uint64) {
	result, err := playerRedisEval(svcCtx, luaRollbackPlayerPlacement, rollbackPlacementKeys(playerID), rollbackPlacementArgs(placed, plan)...)
	verdict := judgeRollbackResult(log, playerID, placed, plan, result, err)
	return verdict.restored, verdict.echo
}

// rollbackPlacementArgs 是 luaRollbackPlayerPlacement 的 ARGV(布局见脚本注释),首发与重发用同一份。
// 作废用的 ARGV[11..14] 只在 plan.voidUnapplied 时追加;不追加时脚本读到 nil,作废分支整段不走。
func rollbackPlacementArgs(placed placedLocation, plan routeRollbackPlan) []any {
	args := []any{placed.raw, plan.restoredRaw, strconv.FormatUint(placed.epoch, 10), plan.mode.String(),
		plan.requiredMarker, plan.forwardMarker, strconv.FormatInt(int64(ownerepoch.HandoffTTL.Seconds()), 10),
		optionalRevisionText(placed.revision), placed.tag, restoreRevisionTag(placed, plan.restoredRaw)}
	if plan.voidUnapplied {
		args = append(args, strconv.FormatUint(placed.observedEpoch, 10), placed.observedRaw, placed.previousTag,
			strconv.FormatUint(plan.epochAfter, 10))
	}
	return args
}

// judgeRollbackResult 把一次回滚 EVAL 的结果(回复或错误)翻成 rollbackVerdict,计 scene_manager_enter_scene_rollback_total
// 并打 [RouteRollback] 日志。rollbackPlayerPlacement 与 rollbackPlacementAfterPushFailure 共用,结论口径只有这一份。
// err 非 nil 时按 redis_error(结果未知)处理。
func judgeRollbackResult(log logx.Logger, playerID uint64, placed placedLocation, plan routeRollbackPlan,
	result any, err error) rollbackVerdict {
	if err != nil {
		metrics.ObserveEnterSceneRollback(rollbackOutcomeRedisError)
		log.Errorf("[RouteRollback] outcome=%s Redis error rolling back player location/epoch; execution uncertain, arrival may remain: player=%d mode=%s epoch=%d epoch_after=%d required_marker=%q err=%v",
			rollbackOutcomeRedisError, playerID, plan.mode, placed.epoch, plan.epochAfter, plan.requiredMarker, err)
		return rollbackVerdict{outcome: rollbackOutcomeRedisError}
	}
	signed, parseErr := strconv.ParseInt(fmt.Sprint(result), 10, 64)
	if parseErr != nil {
		metrics.ObserveEnterSceneRollback(rollbackOutcomeRedisError)
		log.Errorf("[RouteRollback] outcome=%s rollback Lua result not an integer; treating outcome as unknown: player=%d mode=%s epoch=%d reply=%v",
			rollbackOutcomeRedisError, playerID, plan.mode, placed.epoch, result)
		return rollbackVerdict{outcome: rollbackOutcomeRedisError}
	}
	verdict := classifyRollbackReply(signed, plan)
	metrics.ObserveEnterSceneRollback(verdict.outcome)
	if verdict.drift {
		log.Errorf("[RouteRollback] Rollback Lua result differs from plan (Lua and Go contract diverged); treating as rolled back without returning epoch: player=%d mode=%s epoch=%d epoch_after=%d reply=%d",
			playerID, plan.mode, placed.epoch, plan.epochAfter, signed)
	}
	switch verdict.outcome {
	case rollbackOutcomeRolledBack:
		if plan.mode == rollbackModeBump && !verdict.drift {
			log.Infof("[RouteRollback] outcome=%s mode=%s player=%d epoch=%d->%d receipt=%q forwarded=%q",
				rollbackOutcomeRolledBack, plan.mode, playerID, placed.epoch, plan.epochAfter, plan.requiredMarker, plan.forwardMarker)
		}
	case rollbackOutcomeAlreadyRolledBack:
		log.Infof("[RouteRollback] outcome=%s first rollback already applied (go-redis resent); treating as rolled back: player=%d mode=%s epoch=%d->%d",
			rollbackOutcomeAlreadyRolledBack, playerID, plan.mode, placed.epoch, plan.epochAfter)
	case rollbackOutcomeMarkerGone:
		// go-zero logx 没有 WARN 级,用 Error 级让它在日志台上与 Kafka 失败那一行排在一起。
		log.Errorf("[RouteRollback] outcome=%s required handoff marker gone (target consumed token, or source scene confirmed / withdrew it); retaining arrival without player-count decrement: player=%d epoch=%d required_marker=%q",
			rollbackOutcomeMarkerGone, playerID, placed.epoch, plan.requiredMarker)
	case rollbackOutcomeTargetRegistered:
		log.Errorf("[RouteRollback] outcome=%s target scene already registered under the minted epoch (route was delivered despite the Kafka error); retaining arrival without player-count decrement: player=%d epoch=%d",
			rollbackOutcomeTargetRegistered, playerID, placed.epoch)
	case rollbackOutcomeFenceNotProof:
		log.Errorf("[RouteRollback] outcome=%s handoff_fence is ahead of the minted epoch or malformed (data inconsistency); not rolling back, arrival remains in Redis: player=%d epoch=%d",
			rollbackOutcomeFenceNotProof, playerID, placed.epoch)
	case rollbackOutcomeSuperseded:
		log.Errorf("[RouteRollback] outcome=%s concurrent request advanced player location or epoch; skipping stale-state overwrite and player-count rollback: player=%d mode=%s epoch=%d",
			rollbackOutcomeSuperseded, playerID, plan.mode, placed.epoch)
	case rollbackOutcomeVoided:
		log.Errorf("[RouteRollback] outcome=%s mint with an unknown result had not applied; wrote the rolled-back state so a late first attempt fails its CAS: player=%d observed_epoch=%d epoch_after=%d",
			rollbackOutcomeVoided, playerID, placed.observedEpoch, plan.epochAfter)
	case rollbackOutcomeMarkerVoided:
		log.Errorf("[RouteRollback] outcome=%s mint with an unknown result had not applied; removed the handoff marker it relied on so a late first attempt is refused, epoch and location untouched: player=%d observed_epoch=%d required_marker=%q",
			rollbackOutcomeMarkerVoided, playerID, placed.observedEpoch, plan.requiredMarker)
	default:
		log.Errorf("[RouteRollback] outcome=%s rollback Lua returned value outside contract; treating outcome as unknown: player=%d mode=%s epoch=%d reply=%d",
			verdict.outcome, playerID, plan.mode, placed.epoch, signed)
	}
	return verdict
}

// ---------------------------------------------------------------------------
// 两段回执(docs/design/zone-redis-regression-guard-20261022.md §4.3.4)
//
// 铸造没确认落盘(errOwnerEpochMintNotDurable)时本次落点按推送失败单调回滚,回滚写下的 epoch(铸出值 + 1)同样只在
// Redis 内存里。确认不足多半正是刷盘或副本落后,随后切主会把铸造与回滚一起丢掉;源端若已凭回执采纳了它、再随强制存盘
// 把写权行抬上去,就成了 Redis 不认识的持有者 —— 正是落盘确认要防的状态,只是换了受害者。所以这一处回滚分两段:
//  1. 回滚照旧走共享连接池,恢复出的 location 带待确认回执,立即生效(不排在铸造通道后面:副本落后时铸造通道的连接
//     正被等满的 WAITAOF 占着,而 not_durable 恰好在这时成批出现);
//  2. 再经铸造通道发 luaConfirmPendingRollback(原样复核并把 owner_epoch 原值写回一次),同一条连接紧跟 WAITAOF;
//     确认落盘之后才按 CAS 把回执改成正式回执。源端只凭正式回执采纳(判定表 B5),见到待确认回执按 B5′ 收口、不采纳。
//
// 待确认回执还在 Redis 里时,它所在 location 记的 epoch 不得交给任何节点:EnterScene 在不铸造就下发这个值之前
// (同落点重连、同物理节点换图、dev 旁路)先经 confirmPendingRollbackLocation 确认落盘并改写成正式回执,确认不了就不下发。
// 推路由失败的回滚同样两段:铸造确认过,回滚写下的却是另一个值,它的落盘要单独确认(rollbackPlacementAfterPushFailure)。
// ---------------------------------------------------------------------------

// errOwnerEpochNotConfirmed:确认一个已经写进 Redis 的 owner_epoch 落盘时,WAITAOF 没确认到要求的份数,或 WAITAOF 本身出错。
// 两处会遇到:location 带待确认回执(第 3d 步),或不铸造就要下发的 epoch 没有已确认位点(ensureOwnerEpochConfirmed)。
// 确认脚本只把 owner_epoch 原值写回,状态一个字节都没变;调用方回 ErrKafkaRoute(可重试),不下发 epoch。
var errOwnerEpochNotConfirmed = errors.New("owner epoch not confirmed durable")

// ownerEpochRollbackConfirmContext 给回滚之后的落盘确认(确认脚本 + WAITAOF)一个截止:请求截止前留
// ownerEpochMintRouteReserveSlack 给改写回执与回包。走到回滚时不会再推路由,剩下的时间都可以给它:铸造没确认落盘时
// 大约还有 Kafka 同步写超时那么多;推路由失败时要看 Kafka 用掉了多少,写满超时、铸造又等得久时可能不足 1ms,确认就不发,
// 回执留在待确认形态(源端按 B5′ 收口)。请求没有截止时原样返回。
func ownerEpochRollbackConfirmContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, deadline.Add(-ownerEpochMintRouteReserveSlack))
}

// luaConfirmPendingRollback:落盘确认之前的「原样复核 + 原值写回」。
//
//	KEYS[1] = player:{id}:owner_epoch   KEYS[2] = player:{id}:location   KEYS[3] = player:{id}:location_revision
//	ARGV[1] = 期望的 owner_epoch(规范十进制)   ARGV[2] = 期望的 location 原文   ARGV[3] = 期望的修订标签原文('' = 侧车不存在)
//
// 三把键都原样未变时把 owner_epoch 原值 SET 回去一次(值不变,该键没有 TTL)并返回 1;任一变了返回 0,一个字节都不写。
// 写回是为了让紧随的 WAITAOF 有东西可等:WAITAOF 等的是本连接最后一次写的复制偏移,只读的脚本不传播,新连接上的 WAITAOF
// 会立即回满份数。写回的偏移排在那次回滚之后,AOF 与复制流都是单一有序日志,它落盘说明回滚写下的 epoch 与 location 也已
// 落盘。只经铸造通道发(svc.OwnerEpochMinter.EvalAndConfirm),结果未知时的重发同样只写回原值。
const luaConfirmPendingRollback = `
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if redis.call('GET', KEYS[2]) ~= ARGV[2] then return 0 end
if (redis.call('GET', KEYS[3]) or '') ~= ARGV[3] then return 0 end
redis.call('SET', KEYS[1], ARGV[1])
return 1
`

// luaUpgradeRollbackReceipt:回滚确认落盘之后,把 location 里的待确认回执改成正式回执。
//
//	KEYS 同 luaConfirmPendingRollback
//	ARGV[1] = 期望的 owner_epoch   ARGV[2] = 带待确认回执的 location 原文   ARGV[3] = 它对应的修订标签('' = 侧车不存在)
//	ARGV[4] = 只把回执换成正式回执的 location 原文   ARGV[5] = 它对应的修订标签(ARGV[3] 为空时也为空)
//
// 返回 1 = 已改写;2 = 已经是正式回执(重复确认,什么都不写);0 = epoch、location 或侧车已不是期望的那一份,什么都不写。
// 修订标签是 location 原文的摘要(locationRevisionTag),改了原文必须同时改它,否则之后读 location 会判投影损坏。
// 本脚本不等落盘:回滚写下的 epoch 在调用之前已确认落盘;改写本身丢了,location 退回待确认回执,只会让源端不采纳、
// 下一次下发这条 location 记的 epoch 之前再确认一次,方向是 fail-closed。
const luaUpgradeRollbackReceipt = `
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
local loc = redis.call('GET', KEYS[2])
local tag = redis.call('GET', KEYS[3]) or ''
if loc == ARGV[4] and tag == ARGV[5] then return 2 end
if loc ~= ARGV[2] or tag ~= ARGV[3] then return 0 end
redis.call('SET', KEYS[2], ARGV[4])
if ARGV[5] ~= '' then redis.call('SET', KEYS[3], ARGV[5]) end
return 1
`

// rollbackReceiptKeys 是 luaConfirmPendingRollback / luaUpgradeRollbackReceipt 的 KEYS,全部在玩家自己的 slot 上。
func rollbackReceiptKeys(playerID uint64) []string {
	return []string{ownerepoch.OwnerEpochKey(playerID), getPlayerLocationKey(playerID), locationRevisionKey(playerID)}
}

// durabilityAllowsReceipt 报告这次 WAITAOF 的结论是否允许把回执改成正式回执:确认到份数;或两项份数都配 0(落盘确认关闭,
// 铸造本身也不等,这里不比铸造更严)。
func durabilityAllowsReceipt(d svc.MintDurability) bool {
	return d == svc.MintDurabilityConfirmed || d == svc.MintDurabilityDisabled
}

// rollbackPlacementAfterPushFailure 撤掉一次没能交出去的落点:推路由 / 重定向失败,或铸造没确认落盘(不推)。
// 四个调用点共用:同 zone 第 6c 步与第 7 步、跨 zone 第一条腿的两处。ctx 是请求 ctx。返回 (restored, echo),见 rollbackPlayerPlacement。
//
//   - 计划构造失败记 plan_error 并返回 (false, 0):不回滚、不退人数、不回显;
//   - 回滚本身一律走共享连接池,不依赖铸造通道有没有空闲连接;
//   - 不凭标记的 bump、keep:恢复出的 location 没有回执,源端不会凭它采纳,到此为止;
//   - 凭标记的 bump:恢复出的 location 带待确认回执,回滚生效之后再由 confirmRollbackReceipt 经铸造通道确认落盘,
//     确认了才改成正式回执。没确认、预算不够(推路由用掉了大半请求预算时常见)、取不到连接、出错、改写落败都留在
//     待确认形态,源端不采纳(B5′),下一次要下发这条 location 记的 epoch 时(EnterScene 第 3d 步)再确认。
//     铸造本身确认过(推路由失败)也一样:回滚写下的是另一个值,它的落盘要单独确认。
func rollbackPlacementAfterPushFailure(ctx context.Context, svcCtx *svc.ServiceContext, log logx.Logger, playerID uint64,
	old *smpb.PlayerLocation, oldRaw string, oldZoneID uint32, placed placedLocation,
	requiredMarker string, keepMintedEpoch bool) (restored bool, echo uint64) {
	return rollbackPlacement(ctx, svcCtx, log, playerID, old, oldRaw, oldZoneID, placed, requiredMarker, keepMintedEpoch, false)
}

// rollbackOrVoidUnknownMint 收尾一次结果未知的铸造(errOwnerEpochMintResultUnknown):首发可能已经生效,也可能还没到 Redis。
// 同一段回滚脚本原子地二选一(luaRollbackPlayerPlacement):
//
//   - 状态已是本次落点 = 首发生效了:按 rollbackPlacementAfterPushFailure 同一套回滚(凭标记的 bump 走两段回执);
//   - 状态还是本次铸造观察到的那一份 = 首发没生效:作废,让迟到的首发再也过不了它的 CAS(voided / marker_voided);
//   - 两者都不是 = 被别的请求改过:什么都不改(superseded)。
//
// 所以回滚与迟到的首发谁先在 Redis 上执行都收得住。作废只对 bump 做,并且要有观察原文可比:同节点 epoch 0 的铸造(keep)、
// 原文期望为 any 的落点(测试夹具)退化成只回滚。返回值同 rollbackPlacementAfterPushFailure:voided 时 location 已是回滚
// 之后的状态(restored = true),marker_voided 时 location 没动(restored = false)。
//
// 残余:本函数这条 EVAL 自己一个字节都没到 Redis(连接都拿不到)时,首发之后仍可能生效,留下一条没确认落盘的落点。它不会被
// 原样下发:不铸造就下发 epoch 之前有已确认位点那道闸(ensureOwnerEpochConfirmed)。
func rollbackOrVoidUnknownMint(ctx context.Context, svcCtx *svc.ServiceContext, log logx.Logger, playerID uint64,
	old *smpb.PlayerLocation, oldRaw string, oldZoneID uint32, placed placedLocation,
	requiredMarker string, keepMintedEpoch bool) (restored bool, echo uint64) {
	return rollbackPlacement(ctx, svcCtx, log, playerID, old, oldRaw, oldZoneID, placed, requiredMarker, keepMintedEpoch, true)
}

// rollbackPlacement 是上面两个入口的本体;voidUnapplied 为真时在回滚计划上打开作废(见 rollbackOrVoidUnknownMint)。
func rollbackPlacement(ctx context.Context, svcCtx *svc.ServiceContext, log logx.Logger, playerID uint64,
	old *smpb.PlayerLocation, oldRaw string, oldZoneID uint32, placed placedLocation,
	requiredMarker string, keepMintedEpoch bool, voidUnapplied bool) (restored bool, echo uint64) {
	plan, err := planRouteRollbackWith(old, oldRaw, oldZoneID, placed, requiredMarker, keepMintedEpoch, true)
	if err != nil {
		metrics.ObserveEnterSceneRollback(rollbackOutcomePlanError)
		log.Errorf("[RouteRollback] outcome=%s rollback plan construction failed (unreachable by construction); no rollback or player-count decrement, arrival remains in Redis: player=%d epoch=%d minted=%v required_marker=%q err=%v",
			rollbackOutcomePlanError, playerID, placed.epoch, placed.minted, requiredMarker, err)
		return false, 0
	}
	plan.voidUnapplied = voidUnapplied && plan.mode == rollbackModeBump && placed.observedKnown
	result, evalErr := playerRedisEval(svcCtx, luaRollbackPlayerPlacement, rollbackPlacementKeys(playerID), rollbackPlacementArgs(placed, plan)...)
	verdict := judgeRollbackResult(log, playerID, placed, plan, result, evalErr)
	if plan.finalRaw == "" || !verdict.restored || verdict.drift {
		// 没有回执要确认:不凭标记 / keep(含不凭标记的作废 voided);或回滚 Lua 没动 location(marker_gone / target_registered /
		// fence_not_proof / superseded / redis_error,以及只删标记的 marker_voided);或返回值与计划对不上(drift,约定被改岔了,
		// 不改回执,fail-closed)。
		return verdict.restored, verdict.echo
	}
	confirmCtx, cancel := ownerEpochRollbackConfirmContext(ctx)
	defer cancel()
	_, _ = confirmRollbackReceipt(confirmCtx, svcCtx, log, metrics.OwnerEpochRollbackReceiptSiteRollback, playerID, plan.epochAfter,
		plan.restoredRaw, restoreRevisionTag(placed, plan.restoredRaw), plan.finalRaw, restoreRevisionTag(placed, plan.finalRaw))
	return verdict.restored, verdict.echo
}

// confirmRollbackReceipt 是两段回执的第二段:经铸造通道发 luaConfirmPendingRollback(三把键原样未变时把 owner_epoch 原值写回
// 一次),同一条连接紧跟 WAITAOF;确认落盘之后按 CAS 把回执改成正式回执(upgradeRollbackReceipt)。两个调用点共用:
// not_durable 之后的回滚(site=rollback,回滚已经经共享连接池生效)与 EnterScene 下发前的确认(site=enter)。
//
// 写回原值的偏移排在那次回滚之后(回滚在调用之前就已执行完),AOF 与复制流都是单一有序日志,它落盘说明回滚写下的
// epoch 与 location 也已落盘 —— 回滚走的是哪条连接无所谓。
//
// 计 owner_epoch_rollback_receipt_total{site},返回记下的 result;err 非 nil 时回执留在待确认形态:
//   - errOwnerEpochConflict:三把键之一已变(复核或改写时);
//   - errOwnerEpochNotConfirmed:没确认到份数 / WAITAOF 出错;
//   - svc.ErrOwnerEpochMintNotSent、errOwnerEpochMinterMissing:一条都没发(预算不够、取不到连接、没装铸造通道);
//   - 其余:Redis 错误、结果未知或约定被改岔。
//
// 除了确认成功之后的那次改写与已确认位点,状态一个字节都没变(确认脚本只把 owner_epoch 原值写回)。
// 前半段(确认落盘、记位点)是 confirmOwnerEpochDurable,与不铸造下发之前的那道闸共用。
func confirmRollbackReceipt(ctx context.Context, svcCtx *svc.ServiceContext, log logx.Logger, site string, playerID, epoch uint64,
	pendingRaw, pendingTag, finalRaw, finalTag string) (string, error) {
	fail := func(result string, err error) (string, error) {
		metrics.ObserveOwnerEpochRollbackReceipt(site, result)
		log.Errorf("[RollbackReceipt] site=%s pending rollback receipt not confirmed durable; it stays pending (source will not adopt, its epoch is not routed): player=%d epoch=%d result=%s err=%v",
			site, playerID, epoch, result, err)
		return result, err
	}
	if result, err := confirmOwnerEpochDurable(ctx, svcCtx, playerID, epoch, pendingRaw, pendingTag); err != nil {
		return fail(result, err)
	}
	switch outcome := upgradeRollbackReceipt(svcCtx, log, site, playerID, epoch, pendingRaw, pendingTag, finalRaw, finalTag); outcome {
	case metrics.OwnerEpochRollbackReceiptConfirmed:
		return outcome, nil
	case metrics.OwnerEpochRollbackReceiptSuperseded:
		return outcome, errOwnerEpochConflict
	default:
		return outcome, errors.New("pending rollback receipt upgrade failed")
	}
}

// upgradeRollbackReceipt 在回滚(或观察到的待确认回滚)确认落盘之后,把 location 的待确认回执按 CAS 改成正式回执
// (luaUpgradeRollbackReceipt,走共享连接池),计 owner_epoch_rollback_receipt_total{site},返回记下的 result:
// confirmed(本次改写,或此前已改写)/ superseded(epoch、location 或侧车已变,什么都没写)/ error。
func upgradeRollbackReceipt(svcCtx *svc.ServiceContext, log logx.Logger, site string, playerID, epoch uint64,
	pendingRaw, pendingTag, finalRaw, finalTag string) string {
	result, err := playerRedisEval(svcCtx, luaUpgradeRollbackReceipt, rollbackReceiptKeys(playerID),
		strconv.FormatUint(epoch, 10), pendingRaw, pendingTag, finalRaw, finalTag)
	outcome := metrics.OwnerEpochRollbackReceiptError
	switch {
	case err != nil:
		log.Errorf("[RollbackReceipt] site=%s Redis error upgrading the pending receipt; it stays pending (fail-closed): player=%d epoch=%d err=%v",
			site, playerID, epoch, err)
	case fmt.Sprint(result) == "1" || fmt.Sprint(result) == "2":
		outcome = metrics.OwnerEpochRollbackReceiptConfirmed
		log.Infof("[RollbackReceipt] site=%s rollback confirmed durable; receipt upgraded to final: player=%d epoch=%d", site, playerID, epoch)
	case fmt.Sprint(result) == "0":
		outcome = metrics.OwnerEpochRollbackReceiptSuperseded
		log.Errorf("[RollbackReceipt] site=%s location, revision tag or epoch changed before the receipt upgrade; nothing written: player=%d epoch=%d",
			site, playerID, epoch)
	default:
		log.Errorf("[RollbackReceipt] site=%s receipt upgrade Lua returned value outside contract; receipt stays pending: player=%d epoch=%d reply=%v",
			site, playerID, epoch, result)
	}
	metrics.ObserveOwnerEpochRollbackReceipt(site, outcome)
	return outcome
}

// confirmPendingRollbackLocation 是 EnterScene 在**不铸造**就下发观察到的 epoch 之前的确认。只对带待确认回执的 location
// 调用(调用方用 ownerepoch.IsPendingRollbackReceipt 判);loc / raw / tag / epoch 都来自本次 EnterScene 开头的同一次观察。
//
// 确认与改写都交给 confirmRollbackReceipt(铸造通道上写回原值 + WAITAOF,确认之后 CAS 改成正式回执),这里只算出
// 正式回执那份 location 原文与修订标签。
//
// 成功时返回改写之后的 location、原文与修订标签,调用方用它们替换本次观察:后面的落点 CAS、同落点身份写都以它为期望。
// 失败一律不下发 epoch,除了成功时那次改写,状态一个字节都没变(确认脚本只写回原值):
//   - errOwnerEpochConflict:三把键之一在观察之后变了,或改写时变了(调用方回 19,可重试);
//   - errOwnerEpochNotConfirmed:没确认到份数 / WAITAOF 出错(回 7);
//   - svc.ErrOwnerEpochMintNotSent、errOwnerEpochMinterMissing:一条都没发(回 3);
//   - 其余:Redis 错误、结果未知或约定被改岔(回 ErrRedis)。
//
// 截止按铸造同一口径推出(ownerEpochMintContext):确认之后还要同步推路由。
func confirmPendingRollbackLocation(ctx context.Context, svcCtx *svc.ServiceContext, log logx.Logger, playerID uint64,
	loc *smpb.PlayerLocation, raw, tag string, epoch uint64) (*smpb.PlayerLocation, string, string, error) {
	final, ok := ownerepoch.FinalRollbackReceipt(loc.GetRollbackReceipt())
	if !ok {
		return loc, raw, tag, nil
	}
	site := metrics.OwnerEpochRollbackReceiptSiteEnter
	fail := func(result string, err error) (*smpb.PlayerLocation, string, string, error) {
		metrics.ObserveOwnerEpochRollbackReceipt(site, result)
		log.Errorf("[RollbackReceipt] site=%s pending rollback receipt not confirmed; its owner_epoch is not routed: player=%d epoch=%d result=%s err=%v",
			site, playerID, epoch, result, err)
		return nil, "", "", err
	}
	revision, err := taggedLocationRevision(tag, raw)
	if err != nil {
		return fail(metrics.OwnerEpochRollbackReceiptError, fmt.Errorf("pending rollback receipt: %w", err))
	}
	upgraded := proto.Clone(loc).(*smpb.PlayerLocation)
	upgraded.RollbackReceipt = final
	data, err := proto.Marshal(upgraded)
	if err != nil {
		return fail(metrics.OwnerEpochRollbackReceiptError, fmt.Errorf("pending rollback receipt: marshal final location: %w", err))
	}
	finalRaw := string(data)
	finalTag := locationRevisionTag(revision, finalRaw)
	mintCtx, cancel := ownerEpochMintContext(ctx, &svcCtx.Config)
	defer cancel()
	if _, err := confirmRollbackReceipt(mintCtx, svcCtx, log, site, playerID, epoch, raw, tag, finalRaw, finalTag); err != nil {
		return nil, "", "", err
	}
	return upgraded, finalRaw, finalTag, nil
}

// ---------------------------------------------------------------------------
// 已确认位点(docs/design/zone-redis-regression-guard-20261022.md §4.3.5)
//
// G3b 要守的只有一句话:一个 owner_epoch 值,确认落盘之后才许交给节点。铸造的落点在本请求里就确认了(EVAL 与 WAITAOF 同一条
// 连接)。不铸造的落点(同落点重连、同物理节点换图、dev 旁路)下发的是观察到的值,以前默认「它在铸造当时确认过」。铸造没
// 走完时这个默认不成立,而留下来的状态与正常落点逐字节相同,事后分不出来:
//   - 铸造写进了 Redis,落盘没确认,回滚又没做成(Redis 出错,或所凭标记已被源端取走);
//   - 铸造写进了 Redis,scene_manager 在确认之前退出了;
//   - 铸造结果未知,收尾的回滚一个字节都没到 Redis,首发之后才生效。
//
// 所以把「确认过」记成一件事实:ownerepoch.ConfirmedKey 存已确认落盘的那个值。拿到确认的地方写它(铸造之后、回滚之后的
// 落盘确认之后、下面这道闸自己确认之后);不铸造就下发之前读它,恰好等于要下发的值才直接下发,否则先确认。
// 缺省是「没确认」:键缺失、过期、读失败、值对不上都走确认。所以位点丢了、或以后新增的写者忘了写它,只会多确认一次,
// 不会把没确认的值放出去;写位点也就不需要等落盘、不需要 CAS。
// ---------------------------------------------------------------------------

// markOwnerEpochConfirmed 记下「epoch 这个值的那次写已确认落盘」。调用方必须刚拿到它的确认(WAITAOF 满足,或落盘确认整个关闭)。
// 写失败只打日志:位点没记上,下一次不铸造的下发会再确认一次。epoch 为 0(从未铸造)不记。
func markOwnerEpochConfirmed(svcCtx *svc.ServiceContext, playerID, epoch uint64) {
	if epoch == 0 {
		return
	}
	if err := playerRedisSetex(svcCtx, ownerepoch.ConfirmedKey(playerID), strconv.FormatUint(epoch, 10),
		int(ownerepoch.ConfirmedTTL.Seconds())); err != nil {
		logx.Errorf("[OwnerEpochConfirmed] failed to record the confirmed owner_epoch; the next unminted hand-out will confirm it again: player=%d epoch=%d err=%v",
			playerID, epoch, err)
	}
}

// ownerEpochMarkedConfirmed 报告已确认位点是否恰好等于 epoch。读失败按「没确认」算(调用方随后走确认,那一步自己会把
// Redis 故障报出来),所以不返回 error。
func ownerEpochMarkedConfirmed(svcCtx *svc.ServiceContext, playerID, epoch uint64) bool {
	raw, err := playerRedisGet(svcCtx, ownerepoch.ConfirmedKey(playerID))
	if err != nil {
		logx.Errorf("[OwnerEpochConfirmed] failed to read the confirmed owner_epoch; treating it as unconfirmed: player=%d epoch=%d err=%v",
			playerID, epoch, err)
		return false
	}
	return raw == strconv.FormatUint(epoch, 10)
}

// confirmOwnerEpochDurable 确认「owner_epoch = epoch、location = raw、修订侧车 = tag」这一份状态已经落盘,确认之后记下已确认位点。
// 经铸造通道发 luaConfirmPendingRollback(三把键原样未变时把 owner_epoch 原值写回一次),同一条连接紧跟 WAITAOF:写回的偏移
// 排在产生这份状态的那次写之后,AOF 与复制流都是单一有序日志,它落盘说明那次写也落盘了。
//
// 返回 (result, err):result 取 metrics.OwnerEpochRollbackReceipt*,由调用方按自己的 site 计数。err 非 nil 时状态一个字节都没变:
//   - errOwnerEpochConflict(superseded):三把键之一已不是期望的那一份;
//   - errOwnerEpochNotConfirmed(pending):没确认到份数 / WAITAOF 出错;
//   - svc.ErrOwnerEpochMintNotSent、errOwnerEpochMinterMissing(not_sent):一条都没发;
//   - 其余(error):Redis 错误、结果未知或约定被改岔。
//
// 两项份数都配 0(落盘确认关闭)时照样算确认:铸造本身也不等,这里不比铸造更严。
func confirmOwnerEpochDurable(ctx context.Context, svcCtx *svc.ServiceContext, playerID, epoch uint64, raw, tag string) (string, error) {
	if svcCtx.OwnerEpochMint == nil {
		return metrics.OwnerEpochRollbackReceiptNotSent, errOwnerEpochMinterMissing
	}
	res, err := svcCtx.OwnerEpochMint.EvalAndConfirm(ctx, luaConfirmPendingRollback, rollbackReceiptKeys(playerID),
		strconv.FormatUint(epoch, 10), raw, tag)
	if err != nil {
		if errors.Is(err, svc.ErrOwnerEpochMintNotSent) {
			return metrics.OwnerEpochRollbackReceiptNotSent, err
		}
		return metrics.OwnerEpochRollbackReceiptError, err
	}
	switch fmt.Sprint(res.Reply) {
	case "1":
	case "0":
		return metrics.OwnerEpochRollbackReceiptSuperseded, errOwnerEpochConflict
	default:
		return metrics.OwnerEpochRollbackReceiptError,
			fmt.Errorf("owner epoch confirm Lua returned value outside contract: %v", res.Reply)
	}
	if !durabilityAllowsReceipt(res.Durability) {
		return metrics.OwnerEpochRollbackReceiptPending, fmt.Errorf("%w: %v", errOwnerEpochNotConfirmed, res.DurableErr)
	}
	markOwnerEpochConfirmed(svcCtx, playerID, epoch)
	return metrics.OwnerEpochRollbackReceiptConfirmed, nil
}

// ensureOwnerEpochConfirmed 是不铸造就把观察到的 epoch 交给节点之前的那道闸(EnterScene 第 3e 步)。raw / tag 是本次
// EnterScene 开头观察到的 location 原文与修订侧车,epoch 是要下发的值(非 0)。
//
// 已确认位点恰好等于 epoch:直接放行,只多一次读。否则当场确认(confirmOwnerEpochDurable),确认了才放行。
// 失败时不下发 epoch,状态一个字节都没变,错误清单同 confirmOwnerEpochDurable;调用方用 rejectUnconfirmedOwnerEpoch 翻成应答。
// 截止按铸造同一口径推出(ownerEpochMintContext):确认之后还要同步推路由。
//
// 计 owner_epoch_rollback_receipt_total{site="handout"}。健康时这里几乎不走确认:铸造确认之后位点随即记下。
func ensureOwnerEpochConfirmed(ctx context.Context, svcCtx *svc.ServiceContext, log logx.Logger, playerID, epoch uint64, raw, tag string) error {
	if ownerEpochMarkedConfirmed(svcCtx, playerID, epoch) {
		return nil
	}
	site := metrics.OwnerEpochRollbackReceiptSiteHandout
	mintCtx, cancel := ownerEpochMintContext(ctx, &svcCtx.Config)
	defer cancel()
	result, err := confirmOwnerEpochDurable(mintCtx, svcCtx, playerID, epoch, raw, tag)
	metrics.ObserveOwnerEpochRollbackReceipt(site, result)
	if err != nil {
		log.Errorf("[OwnerEpochConfirmed] site=%s observed owner_epoch has no confirmed mark and could not be confirmed durable; it is not routed: player=%d epoch=%d result=%s err=%v",
			site, playerID, epoch, result, err)
		return err
	}
	log.Infof("[OwnerEpochConfirmed] site=%s observed owner_epoch had no confirmed mark; confirmed durable before routing: player=%d epoch=%d",
		site, playerID, epoch)
	return nil
}

// handoffVerdict 是一次 handoff 标记比对的结论。
type handoffVerdict struct {
	// committed = 源 scene 已为当前 epoch 写出落盘标记,可以放行。
	committed bool
	// epoch 是拿来比对的 owner_epoch —— 调用方在本次 EnterScene 开头观察到的值。
	epoch uint64
	// marker 是读到的标记原文(日志用;空串 = 没有标记)。
	marker string
}

// checkHandoffCommitted 读 player:{id}:handoff,判定「源 scene 是否已经把
// observedEpoch 这一归属代际的最终态落地」。
//
// 判据只有一条:handoff.epoch == observedEpoch。标记里的 epoch 是源 scene 存盘
// 时持有的值,等于观察值才能证明是**当前持有者本人**在落地之后写的;小于它是
// 更早一代留下的旧标记(标记 EX 300s,过时的会自然消失,但比对不能靠 TTL)。
// 路由失败回滚转写出来的标记("{N+2}:{同一 saved_at_ms}",见 luaRollbackPlayerPlacement)按同一条判据
// 放行,判据不改:它说的「t 时刻的状态已落盘、持有者不再写」依然为真(源 scene 仍冻结,或已被判销毁);
// 源端凭回执采纳 N+2 之前,会在同一原子脚本里先删掉它。
//
// observedEpoch 必须是调用方在本次 EnterScene 开头读到的那个值,并且**原样**作为
// 后面落点 Lua 的 CAS 期望值。预检与落点锚在同一个 epoch 上,才谈得上「预检之后
// 被并发请求推进 → 落点被拒」;若落点时重新 GET,两个并发 EnterScene 会各自读到
// 对方推进后的值、各自 CAS 成功,同一名玩家被派到两个节点(gameplay 层双主)。
//
// 标记缺失 / 写坏 / 读失败,一律不放行(fail-closed)。读失败额外返回 err,让
// 调用方按 Redis 故障而不是「源未落盘」回复。
//
// epoch == 0(旧版写入的 location,侧车键从未铸造)不做特殊放宽:源 scene 手里
// 缓存的也是 0,它落盘后写出的标记就是 "0:{ms}",同样能比对通过;没有标记就
// 说明它还没落盘,与非 0 代际的语义完全一致。
func checkHandoffCommitted(svcCtx *svc.ServiceContext, playerID uint64, observedEpoch uint64) (handoffVerdict, error) {
	markerRaw, err := playerRedisGet(svcCtx, ownerepoch.HandoffKey(playerID))
	if err != nil {
		return handoffVerdict{}, fmt.Errorf("read handoff marker: %w", err)
	}
	verdict := handoffVerdict{epoch: observedEpoch, marker: markerRaw}
	marker, parseErr := ownerepoch.ParseHandoff(markerRaw)
	if parseErr != nil {
		if !errors.Is(parseErr, ownerepoch.ErrNoHandoff) {
			// 标记被写坏了:没有可信证据,不放行。它会随 TTL 消失,或被源 scene
			// 下一次落盘覆盖;这里只能大声报,不能猜。
			logx.Errorf("[Handoff] Invalid marker format; treating as not persisted: player=%d raw=%q err=%v", playerID, markerRaw, parseErr)
		}
		return verdict, nil
	}
	verdict.committed = marker.Epoch == observedEpoch
	return verdict, nil
}
