package svc

import (
	"context"
	"errors"
	"time"

	battlepb "proto/battle"
	scenepb "proto/scene"
	"shared/scenenode"
)

// garrisonCaptureTimeout 是一次守旗阵抓拍 RPC 的上限:scene 同步组一份快照,与单次资产 RPC 同一量级(assetop.DefaultCallTimeout)。
const garrisonCaptureTimeout = 800 * time.Millisecond

// GarrisonSnapshots 把帮战守旗阵登记的抓拍发到玩家此刻所在的 scene 节点(SceneNodeGrpc/CaptureGarrisonSnapshot,只读),
// 实现 logic.GarrisonSnapshotSource。定位件取自资产通道(AssetPipeline.SceneLocator),不另起一套节点镜像。无状态,可并发调用。
type GarrisonSnapshots struct {
	Locator *scenenode.Locator
}

// CaptureGarrisonSnapshot:tipID 非 0 是 scene 的业务拒绝(调用方原样回给客户端);err 非 nil 是定位或 RPC 故障,
// 其中 scenenode.IsNoHolder(err) 表示此刻没有节点持有这名玩家(跨区落点在途等),稍后重试。
func (g GarrisonSnapshots) CaptureGarrisonSnapshot(ctx context.Context, playerID uint64) (*battlepb.BattlePlayerSnapshot, uint32, error) {
	if g.Locator == nil {
		return nil, 0, errors.New("guild: garrison snapshot source has no scene locator")
	}
	target, err := g.Locator.Resolve(ctx, playerID)
	if err != nil {
		return nil, 0, err
	}
	callCtx, cancel := context.WithTimeout(ctx, garrisonCaptureTimeout)
	defer cancel()
	resp, err := target.Client.CaptureGarrisonSnapshot(callCtx, &scenepb.CaptureGarrisonSnapshotRequest{PlayerId: playerID})
	if err != nil {
		return nil, 0, err
	}
	if tip := resp.GetErrorMessage().GetId(); tip != 0 {
		return nil, tip, nil
	}
	return resp.GetSnapshot(), 0, nil
}
