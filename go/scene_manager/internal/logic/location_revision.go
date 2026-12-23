package logic

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	dspb "proto/data_service"
	smpb "proto/scene_manager"
	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/redisslot"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var errLocationProjectionCorrupt = errors.New("scene location projection is corrupt")

// 原PB毒数据沿既有清理契约处理；新sidecar损坏不能被当成清理成功，调用方必须保留原任务。
var errLocationRevisionProjectionCorrupt = errors.New("scene location original revision tag is corrupt")

func locationRevisionKey(player uint64) string {
	return redisslot.LocationRevisionKey(player)
}

// locationSnapshotKeys 是 luaReadLocationSnapshot 的 KEYS,全部在玩家自己的 slot 上(scene_keys_contract_test.go)。
func locationSnapshotKeys(player uint64) []string {
	return []string{getPlayerLocationKey(player), locationRevisionKey(player)}
}

func locationRevisionFloorKey(player uint64) string {
	return redisslot.LocationRevisionFloorKey(player)
}
func revisionText(revision uint64) string { return fmt.Sprintf("%020d", revision) }
func optionalRevisionText(revision uint64) string {
	if revision == 0 {
		return ""
	}
	return revisionText(revision)
}
func locationRevisionTag(revision uint64, raw string) string {
	if revision == 0 || raw == "" {
		return ""
	}
	return fmt.Sprintf("%s:%x", revisionText(revision), sha256.Sum256([]byte(raw)))
}

func taggedLocationRevision(tag, raw string) (uint64, error) {
	if tag == "" {
		return 0, nil
	}
	if len(tag) != 85 || tag[20] != ':' {
		return 0, fmt.Errorf("location original revision tag is corrupt")
	}
	revision, err := strconv.ParseUint(tag[:20], 10, 64)
	if err != nil || revision == 0 || tag != locationRevisionTag(revision, raw) {
		return 0, fmt.Errorf("location original revision does not match the raw location")
	}
	return revision, nil
}

// floor只表示已观察的SQL修订下界，不是角色授权。20位十进制串比较不经Lua double。
const luaObserveLocationRevision = `
local floor = redis.call('GET', KEYS[1])
if floor ~= false and (string.len(floor) ~= 20 or string.find(floor, '%D')) then return -1 end
if floor ~= false and floor > ARGV[1] then return 0 end
redis.call('SET', KEYS[1], ARGV[1])
return 1
`

// lookupRole 强读角色目录,拿到的一定是在册角色的当前归属。目录里没有这名角色(已永久移除,或者目录库被清空)时回 NotFound,
// 与「这会儿读不到」(Unavailable)分开:前者重试多少次都一样。
func lookupRole(ctx context.Context, sc *svc.ServiceContext, player uint64) (*dspb.AccountRoleOwnership, error) {
	if sc.RoleDirectory == nil {
		return nil, status.Error(codes.Unavailable, "the read-only role directory dependency is not ready")
	}
	// enter_scene_stage_seconds{stage="role_lookup"} 只量这一次 RPC(不论结局);口径(zone_id 恒为 0、含 LeaveScene)见 EnterSceneStageRoleLookup。
	lookupStart := time.Now()
	role, err := sc.RoleDirectory.Lookup(ctx, player)
	metrics.ObserveEnterSceneStage(0, metrics.EnterSceneStageRoleLookup, time.Since(lookupStart))
	if status.Code(err) == codes.NotFound {
		return nil, status.Error(codes.NotFound, "the role directory has no such role")
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, "role directory strong read failed")
	}
	if role == nil || role.Role == nil || role.Role.PlayerId != player || role.Account == "" || role.OwnerRevision == 0 {
		return nil, status.Error(codes.FailedPrecondition, "the role directory answered with an unusable ownership record")
	}
	return role, nil
}

// lookupPlaceableRole 是进场用的 lookupRole:还要求角色此刻能进场,挂牌出售的不能。离场不要用它,见 LeaveScene。
func lookupPlaceableRole(ctx context.Context, sc *svc.ServiceContext, player uint64) (*dspb.AccountRoleOwnership, error) {
	role, err := lookupRole(ctx, sc, player)
	if err == nil && role.TradeListingId != 0 {
		return nil, status.Error(codes.FailedPrecondition, "the role's current ownership cannot be used for scene placement")
	}
	return role, err
}

func observeCurrentRevision(sc *svc.ServiceContext, player, revision uint64) error {
	result, err := playerRedisEval(sc, luaObserveLocationRevision, []string{locationRevisionFloorKey(player)}, revisionText(revision))
	if err != nil {
		return err
	}
	if fmt.Sprint(result) != "1" {
		return status.Error(codes.FailedPrecondition, "the scene projection has already observed a newer owner revision, or its floor is corrupt")
	}
	return nil
}

const luaReadLocationSnapshot = `return {redis.call('GET',KEYS[1]) or '',redis.call('GET',KEYS[2]) or ''}`

func getPlayerLocationSnapshot(sc *svc.ServiceContext, player uint64) (*smpb.PlayerLocation, string, string, error) {
	out, err := playerRedisEval(sc, luaReadLocationSnapshot, locationSnapshotKeys(player))
	if err != nil {
		return nil, "", "", err
	}
	items, ok := out.([]interface{})
	if !ok || len(items) != 2 {
		return nil, "", "", fmt.Errorf("location snapshot result is invalid")
	}
	raw, tag := fmt.Sprint(items[0]), fmt.Sprint(items[1])
	if raw == "" {
		return nil, "", tag, nil
	}
	loc := &smpb.PlayerLocation{}
	if err := proto.Unmarshal([]byte(raw), loc); err != nil {
		return nil, "", "", fmt.Errorf("%w: %v", errLocationProjectionCorrupt, err)
	}
	if _, err := taggedLocationRevision(tag, raw); err != nil {
		return nil, "", "", fmt.Errorf("%w: %v", errLocationRevisionProjectionCorrupt, err)
	}
	return loc, raw, tag, nil
}

// 已知旧修订的调度缓存可以修复；无标签不能从当前目录补权，继续走既有holder正证协议。
func locationForRevision(sc *svc.ServiceContext, player, revision uint64) (*smpb.PlayerLocation, string, string, error) {
	loc, raw, tag, err := getPlayerLocationSnapshot(sc, player)
	if err != nil || loc == nil {
		return loc, raw, tag, err
	}
	previous, err := taggedLocationRevision(tag, raw)
	if err != nil {
		return nil, "", "", err
	}
	if previous == 0 || previous == revision {
		return loc, raw, tag, nil
	}
	if previous > revision {
		return nil, "", "", errOwnerEpochConflict
	}
	outcome, err := deletePlayerLocationGuardedWithTag(sc, player, raw, loc.ZoneId, loc.SceneId, leaveDeleteModeAny, 0, tag, revision)
	if err != nil {
		return nil, "", "", err
	}
	if outcome != leaveOutcomeDeleted && outcome != leaveOutcomeAlreadyGone {
		return nil, "", "", errOwnerEpochConflict
	}
	return nil, "", "", nil
}

// 可选参数仅兼容直接Lua/无目录测试夹具；全部生产落点显式传非零原R与观察tag。
const luaPlacementRevisionCheck = `
local requested_revision = ARGV[6]
if requested_revision ~= nil and requested_revision ~= '' then
    if redis.call('GET',KEYS[5]) ~= requested_revision then return 0 end
    local tag = redis.call('GET',KEYS[4]) or ''
    if redis.call('GET',KEYS[2]) == ARGV[2] and tag == ARGV[7] then
    elseif tag ~= ARGV[8] then return 0 end
end
`
const luaWritePlacementRevision = `
if requested_revision ~= nil and requested_revision ~= '' and ARGV[7] ~= '' then
    redis.call('SET',KEYS[4],ARGV[7])
elseif KEYS[4] ~= nil then
    redis.call('DEL',KEYS[4])
end
`

func restoreRevisionTag(placed placedLocation, raw string) string {
	if raw == "" || placed.previousTag == "" {
		return ""
	}
	text, _, ok := strings.Cut(placed.previousTag, ":")
	if !ok {
		return ""
	}
	r, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return ""
	}
	return locationRevisionTag(r, raw)
}
