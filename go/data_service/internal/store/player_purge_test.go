package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// 删角收尾清数据的编排(player_purge.go)。目录各步用 flowSteps,参与者用 fakeFences;真库上的对应用例在 *_tidb_test.go。

// projectionRemoval 是一次摘公开条目的入参。
type projectionRemoval struct {
	player   uint64
	homeZone uint32
}

// recordedProjections 记下每一次摘公开条目;fail 非 nil 时每次都回它。
type recordedProjections struct {
	removed []projectionRemoval
	fail    error
}

func (p *recordedProjections) RemoveRole(_ context.Context, player uint64, homeZone uint32) error {
	p.removed = append(p.removed, projectionRemoval{player, homeZone})
	return p.fail
}

// noProjections 什么也不摘:只测目录一侧的真库用例用它。
type noProjections struct{}

func (noProjections) RemoveRole(context.Context, uint64, uint32) error { return nil }

// purgeFlowStore 配好参与者与公开条目的记录器,玩家 11 已是墓碑,归属区是 1。
func purgeFlowStore() (*AccountDirectoryStore, *flowSteps, *fakeFences, *recordedProjections) {
	s, steps := newFlowStore(2)
	fences, projections := &fakeFences{}, &recordedProjections{}
	s.ConfigureFenceCoordinator(fences)
	s.ConfigureRemovedRoleProjections(projections)
	steps.routed(11)
	steps.setOwner(11, "", 2, 0)
	return s, steps, fences, projections
}

func TestPurgeRemovedRoleTakesPublicEntriesDown(t *testing.T) {
	ctx := context.Background()
	s, steps, fences, projections := purgeFlowStore()
	require.NoError(t, s.purgeRemovedRole(ctx, 11))
	require.Equal(t, []projectionRemoval{{player: 11, homeZone: 1}}, projections.removed)
	require.Len(t, fences.purged, 1)

	delete(steps.routes, 11)
	require.NoError(t, s.purgeRemovedRole(ctx, 11))
	require.Equal(t, projectionRemoval{player: 11}, projections.removed[1], "没有路由行:没进过场,归属区给 0")
}

// 公开条目没摘掉,这一轮收尾就不算完:小表那一行留着,后台重来。排在参与者前面,参与者一直清不完也不耽误别人看不到他。
func TestPurgeRemovedRoleIsUnfinishedUntilPublicEntriesAreGone(t *testing.T) {
	ctx := context.Background()
	s, _, fences, projections := purgeFlowStore()
	projections.fail = errFlow
	require.ErrorIs(t, s.purgeRemovedRole(ctx, 11), errFlow)
	require.Empty(t, fences.purged)

	s, _, fences, projections = purgeFlowStore()
	fences.purgeFails = true
	require.Error(t, s.purgeRemovedRole(ctx, 11))
	require.Len(t, projections.removed, 1, "参与者没清完,公开条目也已经摘了")

	s, steps, fences, projections := purgeFlowStore()
	steps.fail["readRoute"] = []error{errFlow}
	require.ErrorIs(t, s.purgeRemovedRole(ctx, 11), errFlow, "归属区读不到就不知道摊位在哪个区")
	require.Empty(t, projections.removed)
	require.Empty(t, fences.purged)

	s, _, fences, _ = purgeFlowStore()
	s.ConfigureRemovedRoleProjections(nil)
	require.Error(t, s.purgeRemovedRole(ctx, 11), "漏接线要报出来,不能当成没有东西要摘")
	require.Empty(t, fences.purged)
}

func TestPurgeRemovedRoleNeverTouchesALivingRole(t *testing.T) {
	ctx := context.Background()
	s, steps, fences, projections := purgeFlowStore()
	steps.setOwner(11, "owner", 1, 0)
	require.Error(t, s.purgeRemovedRole(ctx, 11))
	require.Empty(t, projections.removed)
	require.Empty(t, fences.purged)
}
