package logic

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/ownerepoch"
)

// judgedDeadLocation 是 LeaveScene 判出 owner_dead 时读到的那一份 location。判死释放按它的代次围写权行;
// 持有实例在别的节点上仍在册时,还按它核对等待时长与原文。
type judgedDeadLocation struct {
	epoch  uint64 // location 记的代次 E,调用方保证非 0;写权行围到 E + 1
	nodeID string // 判死的节点号(location 的 node_id)
	raw    string // location 原文:围在别的节点上的持有实例之前,按它再核一次 location 没变
	// waited 登记或读取这份 location 的等待计时(noteLeaveReleaseWait,Redis 服务端时钟),返回已经等了多久。
	// 只在持有实例在册、又占着别的节点号时才调,其余路径不碰计时键。
	waited func() time.Duration
}

// releaseDeadPlayerStoreHolder 在 LeaveScene 判出 owner_dead 之后、删 location 之前释放判死持有者的存档写权
// (docs/design/player-save-direct-commit.md §5.5)。返回 nil = 已释放或没有东西要释放,调用方接着删 location;
// 返回错误 = 保留 location,清理重试。
//
// 三步与交易判死(data_service account_role_dead_holder.go fenceDeadTradeHolders)同一口径,顺序要严格:
//
//  1. data_service 普通读写权行,记下 (E, H, claim_seq)。没有写权行,或代次已比 location 这一代新(新的持有者认领过了):
//     没有东西要释放。
//  2. H 非空时向 etcd 做一次线性一致读,看 H 在不在册、占着哪个节点号(freshRegistryInstances,与 GO-3 顶替判定共用一份,
//     见 owner_replaced.go)。复核做不成不释放,回 Unavailable。H 为空(建角初行、已被判死释放过)没有要复核的进程,
//     直接走第 3 步:释放还要挡住可能在途的认领。
//     - H 不在册:走第 3 步。
//     - H 在册,占着判死的那个节点号,或认不出它占哪个号:判死已经过时。判死看的是本副本的注册表镜像,镜像可能滞后;持有进程
//     也可能失租后按原节点号、原 UUID 重注册回来(ReRegisterExistingNode),玩家同节点重连复用实体接着玩 —— 这时释放会把
//     在线玩家踢掉,丢掉他判死之后的进度。不释放,回 FailedPrecondition(与「没拿到释放证据」同一类,player_locator 保留
//     清理任务重试,不记成故障)。
//     - H 在册,占着别的节点号:判死节点在认领之前就死了,写权行停在仍然活着的上一任上,典型是交接源(交接不 release)。
//     这份 location 的等待计时走过无资格撤销的宽限(UnqualifiedHolderRevokeGraceSeconds)之后,用一条 MGET 同时读 location
//     与交接标记:location 原文没变、也没有比 location 这一代旧的交接标记,才走第 3 步;否则回 FailedPrecondition。
//  3. data_service 在存档库事务里比较并写:写权行还是第 1 步读到的那一份、代次不比 location 这一代新,才抬到 location 这一代 + 1、
//     清持有者、置 released=1;变了回 FailedPrecondition,下一次重试重读、重新复核。
//
// 第 1 步排在第 2 步前面是第 3 步比较并写的依据:第 2 步看到 H 不在册,H 之后的任何一次认领(要先重注册才进得了场)都晚于第 1 步,
// claim_seq 必然变了,第 3 步什么都不做。玩家同节点重登时 (E, H) 写回原值,只有 claim_seq 变,所以三列一起比。
//
// 在别的节点上的上一任为什么在这两个条件下就能围(论证全文见 location-release-binding.md §18.5):
//   - 铸出 location 这一代 E 时,scene_manager 已判 E 之前的持有者出局,本该由判死节点在 E 下的认领把它围住。判死节点没认领就死了,
//     第 3 步就是那次延后的认领。
//   - 不经认领、按比写权行新的代次存盘,因而会被第 3 步踢掉的,只有采纳了交接回滚的交接源。它采纳要凭回滚写进 location 的回执;
//     回滚(luaRollbackPlayerPlacement)要求铸出 E 时所凭的那份交接标记原样还在。那份标记的代次比 E 旧,而写标记的脚本都要求
//     owner_epoch 等于标记自己的代次(C++ kPublishMarkDirectLua / kCredentialMarkLua),E 铸出之后 owner_epoch 只进不退,
//     比 E 旧的标记不会再被写出来。
//   - 所以同一刻读到 location 还是这一份(回滚没发生过)、比 E 旧的标记也已经没了(过期,或被交接源取证时删掉;此后回滚做不成),
//     交接源就再也采纳不到这次回滚。两项必须是同一刻读的,所以用一条 MGET。
//   - 宽限只管节奏(交接还在途时先不动),正确性不依赖它,也不依赖哪一方的时钟,与无资格撤销(§17.4)同一口径。
//
// 第 2 步之后、第 3 步提交之前 H 重注册、玩家同节点重连**复用实体**:换了客户端的复用先以本次路由的代次认领一次
// (C++ HandleEnterGameNode 第 4 步,2026-12-09),claim_seq 加 1,第 3 步的比较并写落空;第 3 步先落地的,认领被拒,
// 实体当场销毁,玩家重登从库里载入(player-save-direct-commit.md §9 第 13 条「补全」)。
// 没有重连(同一次登录接着用,或者角色留在节点上没人接)时释放照样落地、挡住它,两层收口(§5.5、§9 第 13 条):
//   - 持有者存活租约(holder_lease.go,2026-11-12):失租的持有进程在身份不确认期间给内存里的每名玩家续租,LeaveScene 的
//     释放判定(judgeHolderRelease)看到租约就不判 owner_dead,走不到本函数;重注册之后最后一次续的租约还会留到过期
//     (至多 15 秒),盖住本副本镜像滞后的那一段。
//   - 租约续不上(玩家域 Redis 对那个节点也不可达)时释放照样落地,由持有节点的恢复尾段发现(2026-12-08,C++
//     player_lifecycle.cpp kIdentityRecoveryTailSec):身份恢复之后补存按原节奏再跑一段,最后一轮没有改动也强制写一笔,
//     被拒就把实体按被废黜销毁。丢失上限仍是补存间隔(5 秒),与身份不确认期间同一个数。
//
// 尾段长度按「第 3 步最晚在本服务 zrpc Timeout 到期时发出」定(dead_holder_release_crosslang_test.go 守着),所以第 3 步
// 必须用请求 ctx:改成 context.Background() 之类不带截止时刻的 ctx,在途的释放就没有上界,尾段盖不住。
func releaseDeadPlayerStoreHolder(ctx context.Context, svcCtx *svc.ServiceContext, playerID uint64, judged judgedDeadLocation) error {
	result, err := releaseDeadPlayerStoreHolderOnce(ctx, svcCtx, playerID, judged)
	metrics.ObserveDeadHolderRelease(result)
	return err
}

// deadHolderReleaseKeepsLocation 报告 releaseDeadPlayerStoreHolder 的错误是不是「还不能释放」:持有实例在判死节点上在册,
// 在别的节点上而宽限没走完、location 已变或旧的交接标记还在,或写权行在复核之后变了。这些都是正常等待,调用方按 Info 记、保留 location 重试;
// 其余错误才是故障。
func deadHolderReleaseKeepsLocation(err error) bool {
	return status.Code(err) == codes.FailedPrecondition
}

// releaseDeadPlayerStoreHolderOnce 是上面三步的本体,另外回一个结果标签(metrics.DeadHolderRelease*,低基数)。
func releaseDeadPlayerStoreHolderOnce(ctx context.Context, svcCtx *svc.ServiceContext, playerID uint64,
	judged judgedDeadLocation) (string, error) {
	fence := svcCtx.PlayerStoreDeadHolders
	if fence == nil {
		return metrics.DeadHolderReleaseError, status.Error(codes.Unavailable, "player store dead-holder fence is not configured; keeping the location")
	}
	read, err := fence.ReadPlayerStoreHolder(ctx, playerID)
	if err != nil {
		return metrics.DeadHolderReleaseError, err
	}
	if !read.GetFound() {
		return metrics.DeadHolderReleaseNoRow, nil
	}
	seen := read.GetHolder()
	if seen == nil {
		return metrics.DeadHolderReleaseError, status.Errorf(codes.Unavailable,
			"data_service reported a player store holder row for player %d without its columns", playerID)
	}
	if seen.GetOwnerEpoch() > judged.epoch {
		return metrics.DeadHolderReleaseNewerOwner, nil
	}
	released := metrics.DeadHolderReleaseReleased
	if holder := string(seen.GetHolderInstance()); holder != "" {
		instances, err := freshRegistryInstances(ctx, svcCtx)
		if err != nil {
			return metrics.DeadHolderReleaseRegistryUnavailable, status.Errorf(codes.Unavailable,
				"re-checking holder instance %s of player %d in etcd failed; not releasing: %v", holder, playerID, err)
		}
		if holderNode, present := instances[holder]; present {
			// 它在册:本副本对它的消失记录(若有)已经过时,作废(与 playerLocationOwnerReplaced 的镜像滞后分支同一处理),
			// 之后再消失时屏障重新起算。
			forgetInstanceGoneObservation(holder)
			if holderNode == "" || holderNode == judged.nodeID {
				return metrics.DeadHolderReleaseHolderOnJudgedNode, status.Errorf(codes.FailedPrecondition,
					"%s: player=%d holder instance %s is registered on node %q, judged-dead node is %s; not releasing its player store claim (owner_epoch=%d location_epoch=%d)",
					holderReleasePendingMessage, playerID, holder, holderNode, judged.nodeID, seen.GetOwnerEpoch(), judged.epoch)
			}
			if result, err := holderElsewhereReleasable(svcCtx, playerID, judged, holder, holderNode); err != nil {
				return result, err
			}
			released = metrics.DeadHolderReleaseReleasedHolderElsewhere
		}
	}
	// 只用请求 ctx:持有节点恢复尾段的长度按它的截止时刻定(见上面 releaseDeadPlayerStoreHolder 的注释)。
	err = fence.ReleaseDeadPlayerStoreHolderIfUnchanged(ctx, playerID, judged.epoch, seen)
	switch {
	case err == nil:
		return released, nil
	case deadHolderReleaseKeepsLocation(err):
		return metrics.DeadHolderReleaseRowChanged, err
	default:
		return metrics.DeadHolderReleaseError, err
	}
}

// holderElsewhereReleasable 判在别的节点上仍在册的上一任现在能不能围(上面第 2 步第三种):这份 location 的等待计时走过无资格撤销
// 的宽限之后,同一刻读到 location 原文没变、也没有比 location 这一代旧的交接标记(写坏的标记按还在算)。论证见文件头。
// 能围回 ("", nil);不能围回结果标签与 FailedPrecondition;读 Redis 失败回 Unavailable。
// 宽限没走完时带重试提示:宽限还剩多久就多久之后再来(钳在上下限之间,见 leave_release.go 的 holderReleaseRetryMin)。
func holderElsewhereReleasable(svcCtx *svc.ServiceContext, playerID uint64, judged judgedDeadLocation, holder, holderNode string) (string, error) {
	grace := svcCtx.Config.EffectiveUnqualifiedHolderRevokeGrace()
	if waited := judged.waited(); waited < grace {
		return metrics.DeadHolderReleaseHolderElsewhereWaiting, withRetryDelay(status.Newf(codes.FailedPrecondition,
			"%s: player=%d holder instance %s is registered on node %s, not on the judged-dead node %s; its player store claim is released only after the %s grace (waited %s, location_epoch=%d)",
			holderReleasePendingMessage, playerID, holder, holderNode, judged.nodeID, grace, waited.Truncate(time.Second), judged.epoch),
			clampHolderReleaseRetry(grace-waited))
	}
	// 两个键都在玩家自己的 slot 上,一条 MGET 就是同一刻的读。
	values, err := svcCtx.PlayerRedis.MGet(context.Background(), getPlayerLocationKey(playerID), ownerepoch.HandoffKey(playerID)).Result()
	if err != nil {
		return metrics.DeadHolderReleaseError, status.Errorf(codes.Unavailable,
			"re-reading the location and handoff marker of player %d before releasing holder instance %s failed; not releasing: %v", playerID, holder, err)
	}
	if current, _ := values[0].(string); current != judged.raw {
		return metrics.DeadHolderReleaseLocationChanged, status.Errorf(codes.FailedPrecondition,
			"%s: player=%d location changed after the grace; not releasing the player store claim of holder instance %s on node %s (location_epoch=%d)",
			holderReleasePendingMessage, playerID, holder, holderNode, judged.epoch)
	}
	if marker, _ := values[1].(string); marker != "" {
		if handoff, err := ownerepoch.ParseHandoff(marker); err != nil || handoff.Epoch < judged.epoch {
			return metrics.DeadHolderReleaseHandoffMarkerPresent, status.Errorf(codes.FailedPrecondition,
				"%s: player=%d handoff marker %q is older than location_epoch=%d or malformed; the handoff may still be rolled back and adopted by holder instance %s on node %s, not releasing its player store claim",
				holderReleasePendingMessage, playerID, marker, judged.epoch, holder, holderNode)
		}
	}
	return "", nil
}
