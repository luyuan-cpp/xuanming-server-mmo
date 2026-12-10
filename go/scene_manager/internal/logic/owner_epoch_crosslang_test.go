package logic

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gproto "google.golang.org/protobuf/proto"

	"proto/scene_manager"
	"scene_manager/internal/svc"
	"shared/ownerepoch"
)

// ---------------------------------------------------------------------------
// 跨语言 Lua 金样(GO-2 根治,cross-zone-scene-travel.md §12.8)
//
// GO-2 的安全性建立在三段跑在同一个 Redis 上的原子 Lua 之间的先后关系上,它们分属两种语言:
//
//   - scene_manager 的回滚 luaRollbackPlayerPlacement(本包 owner_epoch.go,直接引用包内常量);
//   - 目标 scene 的入场登记 kRegisterFenceLua(登记时删继承标记)与载入时的 A2′ 确认 kConfirmFenceLua(只读,只回 0 / -1,
//     C++ handoff_sql_barrier.h;2026-12-07 删掉别名 kLuaInheritClear,见 cross-zone-scene-travel.md
//     「2026-12-07 A2′ 结果码收口与 M7 退役」);
//   - 源 scene 的原子取证 kJudgeOutcomeLua(C++ handoff_sql_barrier.h;2026-12-08 删掉 player_lifecycle.h 里的别名
//     kLuaJudgeTravelOutcome,原件已被别人取代时改为不写、只回读数)。本文件的副本仍叫 cppLuaJudgeTravelOutcome。
//
// C++ 那两段没有 Go 侧的生成物,这里**逐字复制**,在 miniredis 上与 Go 的回滚 / 铸造 Lua 一起跑:
// 锁住「A2′ 与回滚互斥」「取证只删本族标记并读得到回执」这两条跨语言契约。
// **修改须两边同步**:改了 C++ 的任何一段,必须同步改这里的副本(TestHandoffFenceScriptCopiesMatchCpp
// 在仓库完整时会逐字比对并报出漂移;只拷了 go/ 的构建环境里找不到 C++ 源码则跳过比对)。
// C++ 的交接脚本都不带 "#!lua"(共享前导 kFenceLuaHelpers),副本与 C++ 逐字相同。只读副本 / MISCONF / OOM 下取证
// 中止、什么也不写,靠的是撤资格那一处无条件写(C++ player_lifecycle.h 的 travel_outcome 段);miniredis 模拟不了
// 这些状态,那一条性质只能靠 runbook H1c 实跑验证。
// ---------------------------------------------------------------------------

// C++ 单一 helper + 具名脚本的逐字金样；读取器只接受这些固定原始字面量。
const cppHandoffFenceHelpers = `
local function bytecmp(a,b)
    if #a~=#b then if #a>#b then return 1 else return -1 end end
    for i=1,#a do
        local x,y=string.byte(a,i),string.byte(b,i)
        if x~=y then if x>y then return 1 else return -1 end end
    end
    return 0
end
local function uint(s, zero)
    if type(s)~='string' or #s==0 or #s>20 or not string.match(s,'^%d+$') then return false end
    if s=='0' then return zero==true end
    if string.sub(s,1,1)=='0' then return false end
    return bytecmp(s,'18446744073709551615')<=0
end
local function cmp(a,b)
    return bytecmp(a,b)
end
local function plus2(s)
    local out,carry='',2
    for i=#s,1,-1 do
        local value=string.byte(s,i)-48+carry
        out=string.char(48+value%10)..out
        carry=math.floor(value/10)
    end
    if carry>0 then out=string.char(48+carry)..out end
    if not uint(out) then return nil end
    return out
end
local function nonce(s,zero)
    return type(s)=='string' and #s==32 and not string.find(s,'[^0-9a-f]')
        and (zero or s~=string.rep('0',32))
end
local function fence(s)
    if type(s)~='string' then return nil end
    local e,i,n,a,k,t=string.match(s,'^([^|]*)|([^|]*)|([^|]*)|([^|]*)|([^|]*)|([^|]*)$')
    if not uint(e) or not uint(n,true) or not nonce(a,true) or not nonce(t)
        or #i>256 or string.find(i,'[%c%s]') or (k~='H' and k~='F' and k~='R') then return nil end
    if n=='0' then
        if k~='R' or i~='' or a~=string.rep('0',32) then return nil end
    elseif i=='' or a==string.rep('0',32) then return nil end
    return {e=e,i=i,n=n,a=a,k=k,t=t}
end
local function sameholder(a,b)
    return a.e==b.e and a.i==b.i and a.n==b.n and a.a==b.a
end
local function types3()
    if (#KEYS~=3 and #KEYS~=4) or KEYS[1]==KEYS[2] or KEYS[1]==KEYS[3] or KEYS[2]==KEYS[3] then return false end
    for i,key in ipairs(KEYS) do
        if key=='' then return false end
        for j=1,i-1 do if key==KEYS[j] then return false end end
    end
    local b=redis.call('TYPE',KEYS[2]).ok
    local m=redis.call('TYPE',KEYS[3]).ok
    return redis.call('TYPE',KEYS[1]).ok=='string' and (b=='none' or b=='hash')
        and (m=='none' or m=='string') and (b=='none' or redis.call('PTTL',KEYS[2])==-1)
end
local function prior()
    local raw=redis.call('HGET',KEYS[2],'handoff_fence')
    if raw==false then return '',nil end
    local parsed=fence(raw)
    if not parsed then return nil,nil end
    return raw,parsed
end
local function marker(s,e)
    local owner,time=string.match(s or '','^(%d+):(%d+)$')
    return owner==e and uint(time)
end
`
const cppLuaConfirmFence = cppHandoffFenceHelpers + `
if #ARGV~=2 or not types3() then return redis.error_reply('HANDOFF confirm shape') end
local expected=fence(ARGV[2])
local raw=prior()
if not expected or expected.k~='H' or expected.e~=ARGV[1] or raw==nil then return redis.error_reply('HANDOFF confirm record') end
if redis.call('GET',KEYS[1])~=ARGV[1] or raw~=ARGV[2] then return -1 end
return 0
`
const cppLuaRegisterFence = cppHandoffFenceHelpers + `
if #ARGV~=3 or not types3() then return redis.error_reply('HANDOFF register shape') end
local candidate=fence(ARGV[2])
local raw,old=prior()
if not uint(ARGV[1]) or not candidate or candidate.k~='H' or candidate.e~=ARGV[1] or raw==nil then
    return redis.error_reply('HANDOFF register record') end
if redis.call('GET',KEYS[1])~=ARGV[1] then return -1 end
if raw==ARGV[2] then return 1 end
if raw~=ARGV[3] then return -2 end
if old then
    local order=cmp(candidate.e,old.e)
    if order<0 or (order==0 and (old.n=='0' or candidate.i~=old.i or cmp(candidate.n,old.n)<=0)) then return -2 end
end
local mark=redis.call('GET',KEYS[3])
if mark then
    local e,t=string.match(mark,'^(%d+):(%d+)$')
    if not uint(e) or not uint(t) or cmp(e,candidate.e)>0 then return redis.error_reply('HANDOFF register marker') end
end
redis.call('HSET',KEYS[2],'handoff_fence',ARGV[2])
if mark then redis.call('DEL',KEYS[3]) end
return 1
`
const cppLuaJudgeTravelOutcome = cppHandoffFenceHelpers + `
if #KEYS~=4 or #ARGV~=4 then return redis.error_reply('HANDOFF outcome shape') end
-- 将前三键映射为 owner/barrier/mark，第四键是只读 location。
local location=KEYS[4]
if redis.call('TYPE',location).ok~='none' and redis.call('TYPE',location).ok~='string' then
    return redis.error_reply('HANDOFF location type') end
if not types3() then return redis.error_reply('HANDOFF outcome keys') end
local held,published,next=fence(ARGV[1]),fence(ARGV[2]),fence(ARGV[3])
local raw=prior()
if not held or not published or not next or raw==nil or not sameholder(held,published)
    or not sameholder(held,next) or held.k~='H' or next.k~='R'
    or (published.k~='F' and ARGV[2]~=ARGV[1]) or (published.k=='F' and published.t==held.t)
    or next.t==held.t or next.t==published.t then return redis.error_reply('HANDOFF outcome record') end
local owner=redis.call('GET',KEYS[1])
if not uint(owner) then return redis.error_reply('HANDOFF outcome owner') end
if raw~=ARGV[1] and raw~=ARGV[2] and raw~=ARGV[3] then return {owner,redis.call('GET',location)} end
local mark=redis.call('GET',KEYS[3])
if mark then
    local e,t=string.match(mark,'^(%d+):(%d+)$')
    if not uint(e) or not uint(t) then return redis.error_reply('HANDOFF outcome marker') end
end
local stamp=string.match(mark or '', '^%d+:(%d+)$')
redis.call('HSET',KEYS[2],'handoff_fence',ARGV[3])
if stamp==ARGV[4] then redis.call('DEL',KEYS[3]) end
return {owner,redis.call('GET',location)}
`
const cppLuaRevokeFence = cppHandoffFenceHelpers + `
if #ARGV~=4 or not types3() then return redis.error_reply('HANDOFF revoke shape') end
local held,published,next=fence(ARGV[1]),fence(ARGV[2]),fence(ARGV[3])
local raw=prior()
if not held or not published or not next or raw==nil or held.k~='H'
    or not sameholder(held,published) or not sameholder(held,next)
    or (published.k~='F' and ARGV[2]~=ARGV[1]) or (published.k=='F' and published.t==held.t)
    or (next.k~='H' and next.k~='R') or next.t==held.t or next.t==published.t then
    return redis.error_reply('HANDOFF revoke record') end
local owner=redis.call('GET',KEYS[1])
if not uint(owner) then return redis.error_reply('HANDOFF revoke owner') end
if next.k=='H' and owner~=held.e then return 0 end
if raw~=ARGV[1] and raw~=ARGV[2] and raw~=ARGV[3] then return 0 end
local mark=redis.call('GET',KEYS[3])
if mark then
    local e,t=string.match(mark,'^(%d+):(%d+)$')
    if not uint(e) or not uint(t) then return redis.error_reply('HANDOFF revoke marker') end
end
local stamp=string.match(mark or '', '^%d+:(%d+)$')
redis.call('HSET',KEYS[2],'handoff_fence',ARGV[3])
if mark and ARGV[4]~='' and stamp==ARGV[4] then redis.call('DEL',KEYS[3]) end
return 1
`
const cppLuaReleaseFence = cppHandoffFenceHelpers + `
if #ARGV~=5 or not types3() then return redis.error_reply('HANDOFF release shape') end
local held,next=fence(ARGV[4]),fence(ARGV[5])
local raw=prior()
if not held or not next or raw==nil or held.k~='H' or next.k~='F' or not sameholder(held,next)
    or held.t==next.t or held.e~=ARGV[1] or not marker(ARGV[2],ARGV[1]) or ARGV[3]~='300' then
    return redis.error_reply('HANDOFF release record') end
if redis.call('GET',KEYS[1])~=ARGV[1] then return 0 end
if raw==ARGV[5] then return 1 end
if raw~=ARGV[4] then return -2 end
redis.call('HSET',KEYS[2],'handoff_fence',ARGV[5])
redis.call('SET',KEYS[3],ARGV[2],'EX',ARGV[3])
return 1
`

// 会话结束凭证(location-release-binding.md §3.3,2026-10-23):原件来自 scene 的 HGET 观察,H / F / R 皆可。
const cppLuaCredentialFence = cppHandoffFenceHelpers + `
if #ARGV~=5 or not types3() then return redis.error_reply('HANDOFF credential shape') end
local observed,next=fence(ARGV[4]),fence(ARGV[5])
local raw=prior()
if not observed or not next or raw==nil or next.k~='F' or not sameholder(observed,next)
    or observed.t==next.t or observed.e~=ARGV[1] or not marker(ARGV[2],ARGV[1]) or ARGV[3]~='300' then
    return redis.error_reply('HANDOFF credential record') end
if redis.call('GET',KEYS[1])~=ARGV[1] then return 0 end
if raw==ARGV[5] then return 1 end
if raw~=ARGV[4] then return -2 end
redis.call('HSET',KEYS[2],'handoff_fence',ARGV[5])
redis.call('SET',KEYS[3],ARGV[2],'EX',ARGV[3])
return 1
`
const cppLuaPublishFence = cppHandoffFenceHelpers + `
if #ARGV~=5 or not types3() then return redis.error_reply('HANDOFF_SQL shape') end
local held,next=fence(ARGV[4]),fence(ARGV[5])
local raw=prior()
if not held or not next or raw==nil or held.k~='H' or next.k~='F' or not sameholder(held,next)
    or held.t==next.t or held.e~=ARGV[1] or not marker(ARGV[2],ARGV[1]) or ARGV[3]~='300' then
    return redis.error_reply('HANDOFF_SQL record') end
if redis.call('GET',KEYS[1])~=ARGV[1] then return -1 end
if raw==ARGV[5] then return 1 end
if raw~=ARGV[4] then return -2 end
redis.call('HSET',KEYS[2],'handoff_fence',ARGV[5])
redis.call('SET',KEYS[3],ARGV[2],'EX',ARGV[3])
return 1
`
const cppLuaResumeFence = cppHandoffFenceHelpers + `
if #KEYS~=4 or #ARGV~=4 then return redis.error_reply('HANDOFF resume shape') end
local location=KEYS[4]
local t=redis.call('TYPE',location).ok
if t~='none' and t~='string' then return redis.error_reply('HANDOFF resume location') end
if not types3() then return redis.error_reply('HANDOFF resume keys') end
local old,next=fence(ARGV[1]),fence(ARGV[2])
local raw=prior()
if not old or not next or raw==nil or old.k~='R' or next.k~='H'
    or old.i~=next.i or old.n~=next.n or old.a~=next.a or old.t==next.t
    or next.e~=ARGV[3] or (next.e~=old.e and (plus2(old.e)==nil or cmp(next.e,plus2(old.e))<0)) then return redis.error_reply('HANDOFF resume record') end
if redis.call('GET',KEYS[1])~=ARGV[3] or (redis.call('GET',location) or '')~=ARGV[4] then return 0 end
if redis.call('EXISTS',KEYS[3])~=0 then return 0 end
if raw==ARGV[2] then return 1 end
if raw~=ARGV[1] then return 0 end
redis.call('HSET',KEYS[2],'handoff_fence',ARGV[2])
return 1
`

const cppLuaCancelRegistration = cppHandoffFenceHelpers + `
if #ARGV~=4 or not types3() then return redis.error_reply('HANDOFF cancel registration shape') end
local candidate,next=fence(ARGV[2]),fence(ARGV[4])
local raw,old=prior()
if not uint(ARGV[1]) or not candidate or not next or raw==nil or candidate.e~=ARGV[1]
    or candidate.k~='H' or next.k~='R' or not sameholder(candidate,next) or candidate.t==next.t then
    return redis.error_reply('HANDOFF cancel registration record') end
local owner=redis.call('GET',KEYS[1])
if not uint(owner) or cmp(owner,candidate.e)<0 then return redis.error_reply('HANDOFF cancel registration owner') end
if raw==ARGV[4] then return 1 end
if raw~=ARGV[2] then
    if raw~=ARGV[3] then return 0 end
    if old then
        local order=cmp(candidate.e,old.e)
        if order<0 or (order==0 and (old.n=='0' or candidate.i~=old.i or cmp(candidate.n,old.n)<=0)) then return 0 end
    end
end
local mark=redis.call('GET',KEYS[3])
if mark then
    local e,t=string.match(mark,'^(%d+):(%d+)$')
    if not uint(e) or not uint(t) then return redis.error_reply('HANDOFF cancel registration marker') end
end
redis.call('HSET',KEYS[2],'handoff_fence',ARGV[4])
return 1
`

var crossLangRepoRoot = filepath.Join("..", "..", "..", "..")

func cppFenceRaw(t *testing.T, source, name string) string {
	t.Helper()
	start := strings.Index(source, name+" = ")
	require.GreaterOrEqual(t, start, 0, name)
	start += len(name + " = ")
	raw := strings.Index(source[start:], "R\"(")
	require.GreaterOrEqual(t, raw, 0, name)
	start += raw + 3
	end := strings.Index(source[start:], ")\";")
	require.GreaterOrEqual(t, end, 0, name)
	return source[start : start+end]
}
func TestHandoffFenceScriptCopiesMatchCpp(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(crossLangRepoRoot, "cpp/libs/services/scene/player/system/handoff_sql_barrier.h"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("仅Go源码包无C++源；行为金样仍执行")
	}
	require.NoError(t, err)
	source := strings.ReplaceAll(string(data), "\r\n", "\n")
	prefix := cppFenceRaw(t, source, "kFenceLuaHelpers")
	require.Equal(t, cppHandoffFenceHelpers, prefix)
	require.Equal(t, cppLuaCancelRegistration, prefix+cppFenceRaw(t, source, "kCancelRegistrationLua"))
	require.Equal(t, cppLuaConfirmFence, prefix+cppFenceRaw(t, source, "kConfirmFenceLua"), "kConfirmFenceLua")
	require.Equal(t, cppLuaRegisterFence, prefix+cppFenceRaw(t, source, "kRegisterFenceLua"), "kRegisterFenceLua")
	require.Equal(t, cppLuaJudgeTravelOutcome, prefix+cppFenceRaw(t, source, "kJudgeOutcomeLua"), "kJudgeOutcomeLua")
	require.Equal(t, cppLuaRevokeFence, prefix+cppFenceRaw(t, source, "kRevokeFenceLua"), "kRevokeFenceLua")
	require.Equal(t, cppLuaReleaseFence, prefix+cppFenceRaw(t, source, "kReleaseMarkLua"), "kReleaseMarkLua")
	require.Equal(t, cppLuaCredentialFence, prefix+cppFenceRaw(t, source, "kCredentialMarkLua"), "kCredentialMarkLua")
	require.Equal(t, cppLuaPublishFence, prefix+cppFenceRaw(t, source, "kPublishMarkDirectLua"), "kPublishMarkDirectLua")
	require.Equal(t, cppLuaResumeFence, prefix+cppFenceRaw(t, source, "kResumeFenceLua"), "kResumeFenceLua")
}

// 令牌互斥(§12.8 第六节):目标节点 B 的入场登记(登记时删继承标记)与 scene_manager 的凭标记回滚是同一 Redis 上的
// 两段原子 Lua,只能先后执行,两种先后都不会出现双持有;A2′ 确认只读,在登记之后核对登记的原 H 仍是现任。
func TestMarkedRollbackAndRegistrationAreMutuallyExclusive(t *testing.T) {
	log := NewEnterSceneLogic(context.Background(), &svc.ServiceContext{}).Logger

	// setup 摆出「源节点 10 持有 epoch 1、已写标记 1:…;凭它铸出 2,落点是节点 20(目标 B)」,返回落点与回滚计划。
	setup := func(t *testing.T, playerID uint64) (*svc.ServiceContext, *miniredis.Miniredis, placedLocation, routeRollbackPlan) {
		t.Helper()
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, 7381, "10", testZoneId))
		require.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
		oldRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		oldLoc, err := GetPlayerLocation(context.Background(), sc, playerID)
		require.NoError(t, err)
		writeHandoffMarker(t, sc, playerID, 1)
		marker, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
		placed, err := placePlayerLocation(sc, playerID, 7382, "20", testZoneId,
			placementGuard{observedEpoch: 1, mint: true, requiredMarker: marker})
		require.NoError(t, err)
		require.Equal(t, uint64(2), placed.epoch)
		plan, err := planRouteRollback(oldLoc, oldRaw, testZoneId, placed, marker, false)
		require.NoError(t, err)
		require.Equal(t, "3:1757000000000", plan.forwardMarker)
		return sc, mr, placed, plan
	}
	// registerAndConfirm 以 N 依次执行 C++ 的入场登记与 A2′ 确认:登记没回 1 就返回登记的结果码,否则返回确认的结果码(0 / -1)。
	registerAndConfirm := func(t *testing.T, sc *svc.ServiceContext, playerID uint64, n uint64) string {
		t.Helper()
		owner := strconv.FormatUint(n, 10)
		fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", playerID)
		held := owner + "|destination|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("b", 32)
		prior, _ := playerRedisHget(sc, fenceKey, "handoff_fence")
		keys := []string{ownerepoch.OwnerEpochKey(playerID), fenceKey, ownerepoch.HandoffKey(playerID)}
		result, err := playerRedisEval(sc, cppLuaRegisterFence, keys, owner, held, prior)
		require.NoError(t, err)
		if fmt.Sprint(result) != "1" {
			return fmt.Sprint(result)
		}
		result, err = playerRedisEval(sc, cppLuaConfirmFence, keys, owner, held)
		require.NoError(t, err)
		return fmt.Sprint(result)
	}

	t.Run("registration_first_consumes_the_token", func(t *testing.T) {
		const playerID = uint64(6381)
		sc, mr, placed, plan := setup(t, playerID)

		// B 载入(N = 2):登记核对 owner_epoch 通过、删掉代际 1 的标记,A2′ 确认回 0。
		assert.Equal(t, "0", registerAndConfirm(t, sc, playerID, 2))
		assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)))

		markerGoneBefore := enterSceneRollbackCount(t, rollbackOutcomeMarkerGone)
		restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.False(t, restored, "令牌已被 B 消费:回滚一个字节都不动")
		assert.Equal(t, uint64(0), echo, "没回滚就不回显")
		assert.Equal(t, markerGoneBefore+1, enterSceneRollbackCount(t, rollbackOutcomeMarkerGone))
		assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "归属留在 B")
		raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		assert.Equal(t, placed.raw, raw, "location 仍是本次落点:源端取证读到 (2, 指向 B) 自行销毁")
		assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)), "marker_gone 不写转写标记")
	})

	t.Run("rollback_first_makes_registration_refuse", func(t *testing.T) {
		const playerID = uint64(6382)
		sc, mr, placed, plan := setup(t, playerID)

		restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		require.True(t, restored)
		require.Equal(t, uint64(3), echo)

		// 迟到投递的路由让 B 载入(N = 2):owner_epoch 已是 3,登记回 -1,B 拒建实体、认领不了 2。
		assert.Equal(t, "-1", registerAndConfirm(t, sc, playerID, 2))
		forwarded, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
		assert.Equal(t, plan.forwardMarker, forwarded, "核对不过一个标记都不删:转写标记留给源端取证 / 改派")
		assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID))

		// 源端之后按回滚后的 epoch 重载(同落点重连,N = 3)时,登记删掉转写标记(代际恰是 N),A2′ 确认回 0。
		assert.Equal(t, "0", registerAndConfirm(t, sc, playerID, 3))
		assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)))
	})
}

// 资格互斥(数据一致性保障地图 §6.2 第 7 条):不凭标记的铸造没有交接标记可查,目标节点 B 的入场登记
// (kRegisterFenceLua,登记成功之后才认领存档)与 scene_manager 的回滚是同一 Redis 上的两段原子 Lua,只能先后
// 执行。登记在先 → 回滚回 4、一个字节都不动,B 是有 location 的现任;回滚在先 → epoch 已前进,登记回 -1,
// B 认领不了铸出的那一代。两种先后都不会留下「没有 location 的现任」。
func TestUnmarkedRollbackAndRegistrationAreMutuallyExclusive(t *testing.T) {
	log := NewEnterSceneLogic(context.Background(), &svc.ServiceContext{}).Logger

	// setup 摆出「没有任何 location,首次落点在节点 20(目标 B)铸出 1」,返回落点与回滚计划(bump、不凭标记)。
	setup := func(t *testing.T, playerID uint64) (*svc.ServiceContext, *miniredis.Miniredis, placedLocation, routeRollbackPlan) {
		t.Helper()
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		placed, err := placePlayerLocation(sc, playerID, 7390, "20", testZoneId, placementGuard{observedEpoch: 0, mint: true})
		require.NoError(t, err)
		require.Equal(t, uint64(1), placed.epoch)
		plan, err := planRouteRollback(nil, "", testZoneId, placed, "", false)
		require.NoError(t, err)
		require.Equal(t, rollbackModeBump, plan.mode)
		require.Empty(t, plan.requiredMarker)
		return sc, mr, placed, plan
	}
	// register 以 N 执行一次 C++ 的入场登记(逐字副本),返回结果码:1 = 登记成功,-1 = owner_epoch 不是 N。
	register := func(t *testing.T, sc *svc.ServiceContext, playerID uint64, n uint64) string {
		t.Helper()
		owner := strconv.FormatUint(n, 10)
		fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", playerID)
		held := owner + "|destination|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("b", 32)
		prior, _ := playerRedisHget(sc, fenceKey, "handoff_fence")
		keys := []string{ownerepoch.OwnerEpochKey(playerID), fenceKey, ownerepoch.HandoffKey(playerID)}
		result, err := playerRedisEval(sc, cppLuaRegisterFence, keys, owner, held, prior)
		require.NoError(t, err)
		return fmt.Sprint(result)
	}

	t.Run("registration_first_keeps_the_placement", func(t *testing.T) {
		const playerID = uint64(6391)
		sc, _, placed, plan := setup(t, playerID)

		// B 收到「报错但已投递」的路由,在回滚之前登记成功(之后它会以 1 认领存档)。
		require.Equal(t, "1", register(t, sc, playerID, 1))

		registeredBefore := enterSceneRollbackCount(t, rollbackOutcomeTargetRegistered)
		restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.False(t, restored, "B 已在 1 下登记:回滚一个字节都不动")
		assert.Zero(t, echo, "没回滚就不回显")
		assert.Equal(t, registeredBefore+1, enterSceneRollbackCount(t, rollbackOutcomeTargetRegistered))
		assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "归属留在 B")
		raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		assert.Equal(t, placed.raw, raw, "location 仍指向 B:之后的换图 / 重登按 B 是持有者走换手门")
	})

	t.Run("rollback_first_makes_registration_refuse", func(t *testing.T) {
		const playerID = uint64(6392)
		sc, mr, placed, plan := setup(t, playerID)

		restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		require.True(t, restored)
		require.Equal(t, uint64(2), echo)

		// 迟到投递的路由让 B 登记(N = 1):owner_epoch 已是 2,登记回 -1,B 不 Activate、认领不了 1。
		assert.Equal(t, "-1", register(t, sc, playerID, 1))
		assert.False(t, mr.Exists(fmt.Sprintf("player:{%d}:handoff_fence", playerID)), "登记被拒:一个原件都没写")
		assert.False(t, mr.Exists(getPlayerLocationKey(playerID)), "本次之前没有 location:回滚 = DEL")
		assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	})
}

// 源端原子取证(§12.8 3.1):只删本次交接这一族标记(原标记与回滚转写出来的那份),别人的不碰;
// 同一段脚本里读到的 location 带着与本次标记原文逐字节相同的回滚回执。
func TestSourceJudgeScriptDeletesOnlyItsOwnLineageAndSeesReceipt(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const savedAt = "1757000000000"
	judge := func(t *testing.T, playerID uint64) []any {
		t.Helper()
		fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", playerID)
		held := "5|source|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("b", 32)
		published := strings.Replace(held, "|H|"+strings.Repeat("b", 32), "|F|"+strings.Repeat("c", 32), 1)
		revoked := strings.Replace(held, "|H|"+strings.Repeat("b", 32), "|R|"+strings.Repeat("d", 32), 1)
		if !mr.Exists(ownerepoch.OwnerEpochKey(playerID)) {
			require.NoError(t, mr.Set(ownerepoch.OwnerEpochKey(playerID), "5"))
		}
		mr.HSet(fenceKey, "handoff_fence", published)
		result, err := playerRedisEval(sc, cppLuaJudgeTravelOutcome,
			[]string{ownerepoch.OwnerEpochKey(playerID), fenceKey, ownerepoch.HandoffKey(playerID), getPlayerLocationKey(playerID)},
			held, published, revoked, savedAt)
		require.NoError(t, err)
		reply, ok := result.([]any)
		require.True(t, ok, "应答必须是数组,实际 %T", result)
		require.Len(t, reply, 2, "两元素:owner_epoch、location")
		return reply
	}

	t.Run("deletes_only_its_own_lineage", func(t *testing.T) {
		cases := []struct {
			mark    string
			deleted bool
		}{
			{"5:" + savedAt, true},
			{"7:" + savedAt, true},
			{"6:1757000009999", false},
			{"5:" + savedAt + "1", false},
		}
		for i, c := range cases {
			playerID := uint64(6391 + i)
			require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.HandoffKey(playerID), c.mark))
			judge(t, playerID)
			assert.Equal(t, !c.deleted, mr.Exists(ownerepoch.HandoffKey(playerID)), "mark=%s", c.mark)
		}
	})

	t.Run("missing_keys_are_nil_not_errors", func(t *testing.T) {
		reply := judge(t, 6397)
		assert.Equal(t, "5", reply[0], "资格要求有效原owner，缺location仍可取证")
		assert.Nil(t, reply[1], "location 缺键:nil(C++ 按解析失败)")
	})

	t.Run("rollback_receipt_is_visible_after_lineage_delete", func(t *testing.T) {
		const playerID = uint64(6398)
		marker := "5:" + savedAt
		old := &scene_manager.PlayerLocation{
			SceneId: 7398, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 5, UpdateTime: 1_757_000_000,
		}
		oldBytes, err := gproto.Marshal(old)
		require.NoError(t, err)
		require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), string(oldBytes)))
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "5"))
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.HandoffKey(playerID), marker))

		// 凭 "5:t" 铸出 6(落点节点 20),推路由失败:bump 回滚到 7,回执 "5:t",标记转写成 "7:t"。
		placed, err := placePlayerLocation(sc, playerID, 7399, "20", testZoneId,
			placementGuard{observedEpoch: 5, mint: true, requiredMarker: marker})
		require.NoError(t, err)
		require.Equal(t, uint64(6), placed.epoch)
		plan, err := planRouteRollback(old, string(oldBytes), testZoneId, placed, marker, false)
		require.NoError(t, err)
		restored, echo := rollbackPlayerPlacement(sc, NewEnterSceneLogic(context.Background(), sc).Logger, playerID, placed, plan)
		require.True(t, restored)
		require.Equal(t, uint64(7), echo)
		forwarded, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
		require.Equal(t, "7:"+savedAt, forwarded)

		reply := judge(t, playerID)
		assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)), "转写标记与原标记同一族:一并删掉")
		assert.Equal(t, "7", reply[0])
		locRaw, ok := reply[1].(string)
		require.True(t, ok, "location 必须是字符串,实际 %T", reply[1])
		assert.Equal(t, plan.restoredRaw, locRaw)
		loc := &scene_manager.PlayerLocation{}
		require.NoError(t, gproto.Unmarshal([]byte(locRaw), loc))
		assert.Equal(t, marker, loc.RollbackReceipt,
			"回执 == 本次标记原文:C++ 按 HandoffRedisValue(markEpoch, requestedAtMs) 逐字节比对")
		assert.Equal(t, uint64(7), loc.OwnerEpoch, "location 记的 epoch 与键一致(ClassifyOwnership 的交叉校验)")
		assert.Equal(t, "10", loc.NodeId, "location 指回源节点")
		assert.Equal(t, testZoneId, loc.ZoneId)

		// 源端采纳之后,任何凭这一族标记的铸造都过不了门:标记已被取证原子删掉(铸造 Lua 回 -1)。
		result, err := playerRedisEval(sc, luaMintEpochAndSetLocation,
			[]string{ownerepoch.OwnerEpochKey(playerID), getPlayerLocationKey(playerID), ownerepoch.HandoffKey(playerID)},
			mintLuaArgs("7", "late-bytes", "7:"+savedAt)...)
		require.NoError(t, err)
		assert.Equal(t, "-1", fmt.Sprint(result))
		assert.Equal(t, "7", ownerEpochRaw(t, sc, playerID))
	})

	// 铸造结果未知而首发还没生效:scene_manager 的作废只删掉所凭的标记(owner_epoch.go luaRollbackPlayerPlacement「作废」,
	// zone-redis-regression-guard-20261022.md §4.3.5)。源端随后取证:标记已不在不算错,读到的 epoch 没变、location 仍指回
	// 自己且没有回执 —— C++ 按「归属没变」解冻(ClassifyOwnership 最先判 epoch 没变)。
	t.Run("marker_voided_by_scene_manager_reads_as_unchanged", func(t *testing.T) {
		const playerID = uint64(6399)
		marker := "5:" + savedAt
		old := &scene_manager.PlayerLocation{
			SceneId: 7400, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 5, UpdateTime: 1_757_000_000,
		}
		oldBytes, err := gproto.Marshal(old)
		require.NoError(t, err)
		oldRaw := string(oldBytes)
		require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), oldRaw))
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "5"))
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.HandoffKey(playerID), marker))

		// 本该凭 "5:t" 铸出 6 的那次铸造还没到 Redis;收尾的回滚带着作废参数先到。
		placed := placedLocation{epoch: 6, minted: true, raw: "planned-bytes",
			observedEpoch: 5, observedRaw: oldRaw, observedKnown: true}
		plan, err := planRouteRollbackWith(old, oldRaw, testZoneId, placed, marker, false, true)
		require.NoError(t, err)
		plan.voidUnapplied = true
		result, err := playerRedisEval(sc, luaRollbackPlayerPlacement, rollbackPlacementKeys(playerID), rollbackPlacementArgs(placed, plan)...)
		require.NoError(t, err)
		require.Equal(t, "7", fmt.Sprint(result))
		require.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)), "所凭的标记被删掉")

		reply := judge(t, playerID)
		assert.Equal(t, "5", reply[0], "epoch 没变:源端手里的值仍然有效")
		locRaw, ok := reply[1].(string)
		require.True(t, ok, "location 必须是字符串,实际 %T", reply[1])
		assert.Equal(t, oldRaw, locRaw, "location 原样:指回源节点,没有回执")
	})

	// 目标节点已登记(原件已被别人取代)而源端漏收了应答:取证不撤别人的资格、不删任何标记,只回同形读数;
	// C++ 按 owner_epoch 已前进判为已放行(cross-zone-scene-travel.md「2026-12-08 取证脚本:原件已被取代只回读数」)。
	t.Run("superseded_holder_returns_readings_without_any_write", func(t *testing.T) {
		const playerID = uint64(6400)
		fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", playerID)
		held := "5|source|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("b", 32)
		published := strings.Replace(held, "|H|"+strings.Repeat("b", 32), "|F|"+strings.Repeat("c", 32), 1)
		revoked := strings.Replace(held, "|H|"+strings.Repeat("b", 32), "|R|"+strings.Repeat("d", 32), 1)
		targetHolder := "6|target|1|" + strings.Repeat("e", 32) + "|H|" + strings.Repeat("f", 32)
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "6"))
		require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), "target-location"))
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.HandoffKey(playerID), "5:"+savedAt))
		mr.HSet(fenceKey, "handoff_fence", targetHolder)
		before := mr.Dump()

		result, err := playerRedisEval(sc, cppLuaJudgeTravelOutcome,
			[]string{ownerepoch.OwnerEpochKey(playerID), fenceKey, ownerepoch.HandoffKey(playerID), getPlayerLocationKey(playerID)},
			held, published, revoked, savedAt)
		require.NoError(t, err, "被取代是正常结局,不是 ERROR")
		reply, ok := result.([]any)
		require.True(t, ok, "应答必须是数组,实际 %T", result)
		require.Len(t, reply, 2, "与撤资格成功同形:owner_epoch、location")
		assert.Equal(t, "6", reply[0], "owner_epoch 已前进:C++ 判为已放行一族")
		assert.Equal(t, "target-location", reply[1])
		assert.Equal(t, before, mr.Dump(), "别人的资格、本族标记与其余键一个字节都不动")
	})
}

func TestHandoffFenceRejectsLateRegistrationPublishAndRevocation(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const id = uint64(63991)
	fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", id)
	keys := []string{ownerepoch.OwnerEpochKey(id), fenceKey, ownerepoch.HandoffKey(id)}
	require.NoError(t, mr.Set(keys[0], "7"))
	makeFence := func(e, s, n, a, k, token string) string {
		return strings.Join([]string{e, s, n, strings.Repeat(a, 32), k, strings.Repeat(token, 32)}, "|")
	}
	held := makeFence("7", "scene", "1", "a", "H", "b")
	newer := makeFence("7", "scene", "2", "c", "H", "d")
	eval := func(script string, args ...any) string {
		t.Helper()
		v, err := playerRedisEval(sc, script, keys, args...)
		require.NoError(t, err)
		return fmt.Sprint(v)
	}
	require.Equal(t, "1", eval(cppLuaRegisterFence, "7", held, ""))
	require.Equal(t, "1", eval(cppLuaRegisterFence, "7", newer, held))
	// 旧加载 HGET 故意晚到，取得的是新 prior；提交时 N 下限仍必须拒绝旧加载。
	before := mr.Dump()
	require.Equal(t, "-2", eval(cppLuaRegisterFence, "7", held, newer))
	require.Equal(t, before, mr.Dump())
	require.Equal(t, "-2", eval(cppLuaRegisterFence, "7", makeFence("7", "scene", "2", "e", "H", "f"), newer))
	require.Equal(t, "-2", eval(cppLuaRegisterFence, "7", makeFence("7", "other", "3", "a", "H", "b"), newer))
	published := makeFence("7", "scene", "2", "c", "F", "e")
	revoked := makeFence("7", "scene", "2", "c", "R", "f")
	require.False(t, mr.Exists(keys[2]))
	require.Equal(t, "1", eval(cppLuaRevokeFence, newer, published, revoked, "1000"))
	before = mr.Dump()
	require.Equal(t, "-2", eval(cppLuaRegisterFence, "7", newer, revoked), "同N不能在撤销后复活")
	require.Equal(t, "-2", eval(cppLuaReleaseFence, "7", "7:1000", "300", newer, published), "原H已撤销:资格被取代")
	require.Equal(t, "-2", eval(cppLuaPublishFence, "7", "7:1000", "300", newer, published))
	require.Equal(t, before, mr.Dump(), "mark缺席时撤资格也须挡住迟到SET")
	// 已知恢复floor保N；未知floor同E无资格，新SM owner推进后才可建立新instance。
	unknown := "7||0|" + strings.Repeat("0", 32) + "|R|" + strings.Repeat("a", 32)
	mr.HSet(fenceKey, "handoff_fence", unknown)
	require.Equal(t, "-2", eval(cppLuaRegisterFence, "7", makeFence("7", "scene", "99", "a", "H", "b"), unknown))
	require.NoError(t, mr.Set(keys[0], "8"))
	require.Equal(t, "1", eval(cppLuaRegisterFence, "8", makeFence("8", "new-instance", "1", "a", "H", "b"), unknown))
}

func TestPendingRegistrationCancellationPreventsLateRegisterEvenWithoutMark(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const id = uint64(63992)
	fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", id)
	keys := []string{ownerepoch.OwnerEpochKey(id), fenceKey, ownerepoch.HandoffKey(id)}
	require.NoError(t, mr.Set(keys[0], "7"))
	held := "7|scene|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("b", 32)
	revoked := "7|scene|1|" + strings.Repeat("a", 32) + "|R|" + strings.Repeat("c", 32)
	v, err := playerRedisEval(sc, cppLuaCancelRegistration, keys, "7", held, "", revoked)
	require.NoError(t, err)
	require.Equal(t, "1", fmt.Sprint(v))
	before := mr.Dump()
	v, err = playerRedisEval(sc, cppLuaRegisterFence, keys, "7", held, "")
	require.NoError(t, err)
	require.Equal(t, "-2", fmt.Sprint(v))
	require.Equal(t, before, mr.Dump())
	require.False(t, mr.Exists(keys[2]))
	require.Equal(t, revoked, mr.HGet(fenceKey, "handoff_fence"))
}

// 墙钟地板(zone-redis-regression-guard-20261022.md §4.3.1)之后,B5 的回滚 epoch 只保证 ≥ 原 epoch + 2(铸出毫秒值、
// 回滚再 +1)。恢复脚本(C++ kResumeFenceLua 副本)必须接受 ≥ +2 的目标、拒绝 +1 及更小(不可能是回滚值),
// 拒绝时 handoff_fence 一个字节都不改。比较按十进制串(cmp),不经 Lua double。
func TestResumeFenceAcceptsRollbackEpochAtLeastPlusTwo(t *testing.T) {
	for _, tc := range []struct {
		target string
		ok     bool
	}{
		{"9", true},
		{"1760000000001", true},
		{"8", false},
		{"6", false},
	} {
		t.Run(tc.target, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			const id = uint64(63995)
			fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", id)
			keys := []string{ownerepoch.OwnerEpochKey(id), fenceKey, ownerepoch.HandoffKey(id), getPlayerLocationKey(id)}
			require.NoError(t, mr.Set(keys[0], tc.target))
			require.NoError(t, mr.Set(keys[3], "original-location"))
			revoked := "7|scene|1|" + strings.Repeat("a", 32) + "|R|" + strings.Repeat("d", 32)
			candidate := tc.target + "|scene|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("e", 32)
			mr.HSet(fenceKey, "handoff_fence", revoked)

			v, err := playerRedisEval(sc, cppLuaResumeFence, keys, revoked, candidate, tc.target, "original-location")
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, "1", fmt.Sprint(v))
				assert.Equal(t, candidate, mr.HGet(fenceKey, "handoff_fence"))
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "HANDOFF resume record")
			assert.Equal(t, revoked, mr.HGet(fenceKey, "handoff_fence"), "拒绝时不改资格")
		})
	}
}

func TestStableHandoffTransitionCandidateRecoversLostReplies(t *testing.T) {
	for _, target := range []string{"7", "9"} {
		t.Run(target, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			const id = uint64(63993)
			fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", id)
			keys := []string{ownerepoch.OwnerEpochKey(id), fenceKey, ownerepoch.HandoffKey(id), getPlayerLocationKey(id)}
			require.NoError(t, mr.Set(keys[0], target))
			require.NoError(t, mr.Set(keys[3], "original-location"))
			held := "7|scene|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("b", 32)
			frozen := "7|scene|1|" + strings.Repeat("a", 32) + "|F|" + strings.Repeat("c", 32)
			revoked := "7|scene|1|" + strings.Repeat("a", 32) + "|R|" + strings.Repeat("d", 32)
			candidate := target + "|scene|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("e", 32)
			mr.HSet(fenceKey, "handoff_fence", revoked)
			for i := 0; i < 2; i++ {
				v, err := playerRedisEval(sc, cppLuaResumeFence, keys, revoked, candidate, target, "original-location")
				require.NoError(t, err)
				require.Equal(t, "1", fmt.Sprint(v))
			}
			// 已提交但首回包被调用方丢弃，再重放原candidate成功；旧H无法借新状态发布。
			// owner 未变(7)时旧 H 已被恢复出的 candidate 取代 → -2;owner 已推进到 9 时先按 owner 拒 → 0。
			wantRelease := "-2"
			if target != "7" {
				wantRelease = "0"
			}
			before := mr.Dump()
			v, err := playerRedisEval(sc, cppLuaReleaseFence, keys[:3], "7", "7:1000", "300", held, frozen)
			require.NoError(t, err)
			require.Equal(t, wantRelease, fmt.Sprint(v))
			require.Equal(t, before, mr.Dump())
		})
	}
}

func TestHandoffDamagedOwnershipAndMarkerRejectBeforeAnyMutation(t *testing.T) {
	for _, bad := range []string{"owner", "mark", "revoked-published", "other-held-published", "same-token-published"} {
		t.Run(bad, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			const id = uint64(63994)
			fenceKey := fmt.Sprintf("player:{%d}:handoff_fence", id)
			keys := []string{ownerepoch.OwnerEpochKey(id), fenceKey, ownerepoch.HandoffKey(id), getPlayerLocationKey(id)}
			held := "7|scene|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("b", 32)
			frozen := "7|scene|1|" + strings.Repeat("a", 32) + "|F|" + strings.Repeat("c", 32)
			revoked := "7|scene|1|" + strings.Repeat("a", 32) + "|R|" + strings.Repeat("d", 32)
			require.NoError(t, mr.Set(keys[0], "7"))
			mr.HSet(fenceKey, "handoff_fence", frozen)
			published := frozen
			switch bad {
			case "owner":
				require.NoError(t, mr.Set(keys[0], "18446744073709551616"))
			case "mark":
				require.NoError(t, mr.Set(keys[2], "bad"))
			case "revoked-published":
				published = "7|scene|1|" + strings.Repeat("a", 32) + "|R|" + strings.Repeat("e", 32)
			case "other-held-published":
				published = "7|scene|1|" + strings.Repeat("a", 32) + "|H|" + strings.Repeat("e", 32)
			case "same-token-published":
				published = "7|scene|1|" + strings.Repeat("a", 32) + "|F|" + strings.Repeat("b", 32)
			}
			mr.HSet(fenceKey, "handoff_fence", published)
			before := mr.Dump()
			_, err := playerRedisEval(sc, cppLuaJudgeTravelOutcome, keys, held, published, revoked, "1000")
			require.Error(t, err)
			require.Equal(t, before, mr.Dump())
			_, err = playerRedisEval(sc, cppLuaRevokeFence, keys[:3], held, published, revoked, "1000")
			require.Error(t, err)
			require.Equal(t, before, mr.Dump())
		})
	}
}

// r2-lc#1 / r2-lc#2(data-overwrite-rollback-audit-r2-20261019.md §3.6):zone Redis 存活探测摘掉无应答的旧连接后,
// 内核仍可能把旧连接上未确认的标记写重传到 Redis,晚于新连接上的取证 / 同节点重载登记才执行。这里按 Redis 实际执行
// 顺序重放(迟到的那一条最后执行),断言 scene_manager 的两个消费方 —— 换手门 checkHandoffCommitted 与 LeaveScene
// 的释放证据 markerReleasesEpoch —— 在新持有期间都拿不到当前代际的标记。拒绝只靠 handoff_fence 原件的
// CAS,不看墙钟、不看连接顺序。C++ 侧用两条真实连接的同序复现见
// CurrencyTest.HandoffMarkFramesDelayedOnReplacedConnectionCannotReviveCredentialAgainstRealRedis。
func TestLateMarkWritesFromReplacedConnectionNeverOpenHandoffGate(t *testing.T) {
	const epoch = uint64(5)
	makeFence := func(generation, admission, state, token string) string {
		return strings.Join([]string{"5", "scene-x", generation, strings.Repeat(admission, 32), state, strings.Repeat(token, 32)}, "|")
	}
	setup := func(t *testing.T, id uint64) (*svc.ServiceContext, *miniredis.Miniredis, []string) {
		t.Helper()
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		keys := []string{ownerepoch.OwnerEpochKey(id), fmt.Sprintf("player:{%d}:handoff_fence", id),
			ownerepoch.HandoffKey(id), getPlayerLocationKey(id)}
		require.NoError(t, mr.Set(keys[0], "5"))
		return sc, mr, keys
	}
	eval := func(t *testing.T, sc *svc.ServiceContext, script string, keys []string, args ...any) any {
		t.Helper()
		v, err := playerRedisEval(sc, script, keys, args...)
		require.NoError(t, err)
		return v
	}
	requireGateClosed := func(t *testing.T, sc *svc.ServiceContext, mr *miniredis.Miniredis, id uint64) {
		t.Helper()
		require.False(t, mr.Exists(ownerepoch.HandoffKey(id)), "新持有期间不得出现当前代际的标记")
		verdict, err := checkHandoffCommitted(sc, id, epoch)
		require.NoError(t, err)
		require.False(t, verdict.committed, "换手门放行 = 不存盘就铸 E+1,目标读到冻结时的父快照")
		raw, _ := playerRedisGet(sc, ownerepoch.HandoffKey(id))
		require.False(t, markerReleasesEpoch(raw, epoch), "LeaveScene 不得把迟到标记当释放证据删 location")
	}

	t.Run("lc1_publish_lands_after_judge_unchanged", func(t *testing.T) {
		const id = uint64(63995)
		sc, mr, keys := setup(t, id)
		held, published := makeFence("1", "a", "H", "b"), makeFence("1", "a", "F", "c")
		revoked, resumed := makeFence("1", "a", "R", "d"), makeFence("1", "a", "H", "e")
		mr.HSet(keys[1], "handoff_fence", held)
		require.NoError(t, mr.Set(keys[3], "location-bytes"))
		// ① 最终存盘已提交,BeginTravelHandoff 的 kPublishMarkDirectLua("5:1000")还滞留在旧连接里。
		// ② 重连后看门狗在新连接上取证:标记尚未到达、owner 未变 → kUnchanged;同一脚本已把资格原子撤成 R。
		reply, ok := eval(t, sc, cppLuaJudgeTravelOutcome, keys, held, published, revoked, "1000").([]any)
		require.True(t, ok)
		require.Equal(t, "5", reply[0])
		// ③ ResumeTravelAfterRevocation:R → 新 H 确认后才解冻。
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaResumeFence, keys, revoked, resumed, "5", "location-bytes")))
		// ④ 旧连接上的发布此刻才执行:原 H 已不是现任资格,拒绝且不改任何字节。
		before := mr.Dump()
		require.Equal(t, "-2", fmt.Sprint(eval(t, sc, cppLuaPublishFence, keys[:3], "5", "5:1000", "300", held, published)))
		require.Equal(t, before, mr.Dump())
		requireGateClosed(t, sc, mr, id)
		// 解冻后的新持有者自己的下一次交接照常放行:围栏只拒旧资格,不伤活性。
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaPublishFence, keys[:3], "5", "5:2000", "300", resumed,
			makeFence("1", "a", "F", "f"))))
		verdict, err := checkHandoffCommitted(sc, id, epoch)
		require.NoError(t, err)
		require.True(t, verdict.committed)
	})

	// A1′、改派、改派踢线前补写都走同一段 kReleaseMarkLua,只消费各自缓存的原 H;这里以 A1′ 为代表
	// (A2′ 放弃补写 2026-12-07 随 M7 退役,见 cross-zone-scene-travel.md「2026-12-07 A2′ 结果码收口与 M7 退役」)。
	t.Run("lc2_release_lands_after_same_node_reload", func(t *testing.T) {
		const id = uint64(63996)
		sc, mr, keys := setup(t, id)
		held, released := makeFence("1", "a", "H", "b"), makeFence("1", "a", "F", "c")
		reloaded := makeFence("2", "7", "H", "8") // 同节点短重连:同 E、同 S,SQL 确认的新 admission generation
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaRegisterFence, keys[:3], "5", held, "")))
		// ① 退出存盘落地,A1′("5:1000")滞留在旧连接里,实体随即销毁。
		// ② 玩家 30s 内短重连回同一节点:不铸新 epoch,新连接上登记 N=2(原子清继承标记)并确认。
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaRegisterFence, keys[:3], "5", reloaded, held)))
		require.Equal(t, "0", fmt.Sprint(eval(t, sc, cppLuaConfirmFence, keys[:3], "5", reloaded)))
		// ③ 旧 A1′ 此刻才执行:-2 = 原 H 已被新登记轮换,未写,不改任何字节。
		before := mr.Dump()
		require.Equal(t, "-2", fmt.Sprint(eval(t, sc, cppLuaReleaseFence, keys[:3], "5", "5:1000", "300", held, released)))
		require.Equal(t, before, mr.Dump())
		require.Equal(t, reloaded, mr.HGet(keys[1], "handoff_fence"))
		requireGateClosed(t, sc, mr, id)
	})

	// 会话结束凭证(location-release-binding.md §3.3,2026-10-23):本节点完全不持有时没有缓存的原 H,scene 先 HGET 读现任
	// 原件、核对(本进程实例 / 期望 E / 仍完全不持有)之后以它 CAS(kCredentialMarkLua)。读到原件之后 CAS 帧滞留在旧连接、
	// 期间同节点短重连登记新 N:迟到的凭证必回 -2,新持有期间换手门与 LeaveScene 都拿不到证据。
	t.Run("session_ended_credential_lands_after_same_node_reload", func(t *testing.T) {
		const id = uint64(63997)
		sc, mr, keys := setup(t, id)
		held, released := makeFence("1", "a", "H", "b"), makeFence("1", "a", "F", "c")
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaRegisterFence, keys[:3], "5", held, "")))
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaReleaseFence, keys[:3], "5", "5:1000", "300", held, released)))
		mr.Del(keys[2]) // A1′ 的标记 TTL 到期,location 仍指向本节点
		// ① 会话结束释放到达,本节点完全不持有:HGET 读到原件 F,凭证 CAS 帧滞留在旧连接。
		observed := mr.HGet(keys[1], "handoff_fence")
		require.Equal(t, released, observed)
		// ② 玩家短重连回同一节点:新连接上登记 N=2 并确认。
		reloaded := makeFence("2", "7", "H", "8")
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaRegisterFence, keys[:3], "5", reloaded, observed)))
		require.Equal(t, "0", fmt.Sprint(eval(t, sc, cppLuaConfirmFence, keys[:3], "5", reloaded)))
		// ③ 迟到的凭证帧此刻才执行:原件已被轮换,-2,不改任何字节。
		before := mr.Dump()
		require.Equal(t, "-2", fmt.Sprint(eval(t, sc, cppLuaCredentialFence, keys[:3], "5", "5:2000", "300",
			observed, makeFence("1", "a", "F", "d"))))
		require.Equal(t, before, mr.Dump())
		require.Equal(t, reloaded, mr.HGet(keys[1], "handoff_fence"))
		requireGateClosed(t, sc, mr, id)
	})

	// 反面:持有节点活着而不持有(A1′ 写过、标记已过期),拿不到凭证时 location 永远删不掉(§15 起等待超时不授权删除)。
	// 凭证以读到的本节点原件 F 写出后,换手门放行、LeaveScene 拿到 E 代释放证据。
	t.Run("session_ended_credential_releases_idle_holder", func(t *testing.T) {
		const id = uint64(63998)
		sc, mr, keys := setup(t, id)
		held, released := makeFence("1", "a", "H", "b"), makeFence("1", "a", "F", "c")
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaRegisterFence, keys[:3], "5", held, "")))
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaReleaseFence, keys[:3], "5", "5:1000", "300", held, released)))
		mr.Del(keys[2])
		requireGateClosed(t, sc, mr, id)
		observed := mr.HGet(keys[1], "handoff_fence")
		require.Equal(t, "1", fmt.Sprint(eval(t, sc, cppLuaCredentialFence, keys[:3], "5", "5:2000", "300",
			observed, makeFence("1", "a", "F", "d"))))
		verdict, err := checkHandoffCommitted(sc, id, epoch)
		require.NoError(t, err)
		require.True(t, verdict.committed)
		raw, _ := playerRedisGet(sc, ownerepoch.HandoffKey(id))
		require.True(t, markerReleasesEpoch(raw, epoch))
	})
}

// 待确认回执的前缀是跨语言契约(zone-redis-regression-guard-20261022.md §4.3.4):scene_manager 写,C++ 源端取证按它
// 认出「回滚还没确认落盘」、不采纳(判定表 B5′)。拼错一个字符,C++ 会把待确认回执当成别人的回执,判成 B7 销毁且不踢线。
func TestPendingRollbackReceiptPrefixMatchesCpp(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(crossLangRepoRoot, "cpp/libs/services/scene/player/comp/player_ownership_comp.h"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("仅Go源码包无C++源")
	}
	require.NoError(t, err)
	require.Contains(t, string(data), `kPendingRollbackReceiptPrefix = "`+ownerepoch.PendingRollbackReceiptPrefix+`";`)
}

// 存档观察代次由 C++ scene 在认领被拒时写(player_ownership::kRecordStoreObservedOwnerEpochLua),scene_manager 铸造时读
// (storeObservedOwnerEpoch,docs/design/player-save-direct-commit.md §9 第 8 条第三款)。取 C++ 原文在 miniredis 上跑:
// 只升不降,先比位数再逐字节比大小,坏的旧值直接盖掉,坏的入参报错、什么都不写;写下的值 scene_manager 读得回来。
func TestStoreObservedOwnerEpochScriptKeepsTheMax(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(crossLangRepoRoot, "cpp/libs/services/scene/player/comp/player_ownership_comp.h"))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("仅Go源码包无C++源")
	}
	require.NoError(t, err)
	script := cppFenceRaw(t, string(data), "kRecordStoreObservedOwnerEpochLua")
	require.Contains(t, string(data), `kOwnerEpochStoreObservedTtlSec = "604800";`)

	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6931)
	key := ownerepoch.StoreObservedKey(playerID)
	record := func(epoch string) (any, error) {
		return playerRedisEval(sc, script, []string{key}, epoch, "604800")
	}
	requireRecorded := func(epoch string, want int64, stored string) {
		t.Helper()
		got, err := record(epoch)
		require.NoError(t, err, epoch)
		require.Equal(t, want, got, epoch)
		raw, err := mr.Get(key)
		require.NoError(t, err)
		require.Equal(t, stored, raw, epoch)
	}

	requireRecorded("100", 1, "100")
	require.Equal(t, 7*24*time.Hour, mr.TTL(key), "EX 7 天")
	requireRecorded("99", 0, "100")
	requireRecorded("100", 0, "100")
	requireRecorded("101", 1, "101")
	requireRecorded("1000", 1, "1000")
	requireRecorded("18446744073709551615", 1, "18446744073709551615")
	for _, bad := range []string{"18446744073709551616", "0", "007", "-1", "", "12a", "1e3"} {
		_, err := record(bad)
		require.ErrorContains(t, err, "OWNER_EPOCH_STORE_OBSERVED bad epoch", bad)
	}
	raw, err := mr.Get(key)
	require.NoError(t, err)
	require.Equal(t, "18446744073709551615", raw, "坏的入参什么都没写")

	require.NoError(t, mr.Set(key, "garbage"))
	requireRecorded("5", 1, "5")
	got, err := storeObservedOwnerEpoch(sc, playerID)
	require.NoError(t, err)
	require.Equal(t, uint64(5), got)
}
