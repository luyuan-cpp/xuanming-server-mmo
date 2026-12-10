package logic

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"guild/internal/war"
	pb "proto/guild"
)

// 约战到点后、结算宽限内还没收官:面板不再展示为进行中,发战书按钮冷却到收官时刻(收官前 IssueFeud 会拒)。
func TestFeudPanelOfHidesASettlingFeudAndHoldsTheIssueButton(t *testing.T) {
	const endsAt uint64 = 10_000_000
	settleAt := war.FeudSettleAtMs(endsAt)
	active := &pb.GuildWarFeudRecord{FeudId: 1, Status: uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE), EndsAtMs: endsAt}
	pending := &pb.GuildWarFeudRecord{FeudId: 2, Status: uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_PENDING), AcceptDeadlineMs: endsAt}

	view, next := feudPanelOf(nil, endsAt, 0)
	assert.Nil(t, view)
	assert.Zero(t, next)

	view, next = feudPanelOf(active, endsAt-1, 0)
	if assert.NotNil(t, view, "到点前照常展示") {
		assert.Equal(t, uint64(1), view.GetFeudId())
	}
	assert.Zero(t, next)

	view, next = feudPanelOf(active, endsAt, 0)
	assert.Nil(t, view, "到点后不再展示为进行中")
	assert.Equal(t, settleAt, next, "发战书冷却到收官时刻")

	_, next = feudPanelOf(active, endsAt, settleAt+1)
	assert.Equal(t, settleAt+1, next, "本帮自己的发书冷却更晚就用它")

	view, next = feudPanelOf(pending, endsAt+1, 0)
	assert.NotNil(t, view, "待应战的战书没有 ends_at,照常展示")
	assert.Zero(t, next)
}
