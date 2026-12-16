package logic

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"guild/internal/data"
	"guild/internal/war"
	battlepb "proto/battle"
	pb "proto/guild"
)

// 灵脉易主与追杀令播报(docs/planning/guild-play-v2-implementation-plan.md 末节「灵脉易主与追杀令播报」)。不连库。

const alertTestNowMs uint64 = 1_800_000_000_000

// recordingWarAlertNotifier 记下每一次 NotifyWarAlert;GuildChanged 推送走嵌入的 NoopNotifier。
type recordingWarAlertNotifier struct {
	NoopNotifier
	alerts     []*pb.GuildWarAlertS2C
	recipients [][]uint64
}

func (r *recordingWarAlertNotifier) NotifyWarAlert(_ context.Context, alert *pb.GuildWarAlertS2C, recipients []uint64) {
	r.alerts = append(r.alerts, alert)
	r.recipients = append(r.recipients, recipients)
}

// 旗势结果按 war.ApplyBannerImpact 真算(攻方帮 100、真人 PvP、非金脉),只有主人真的换了才播,种类与收件帮随结局走。
func TestLeylineOwnerChangeAlertOnlyWhenTheOwnerChanged(t *testing.T) {
	const attacker, holder uint64 = 100, 300
	impact := func(owner uint64, hp uint32, shieldUntil uint64, ownsOther, gone, attackerWon bool) *war.BannerDelta {
		d := war.ApplyBannerImpact(nil, alertTestNowMs, owner, hp, shieldUntil, attacker, ownsOther, gone, attackerWon, true, false)
		return &d
	}
	cases := []struct {
		name       string
		delta      *war.BannerDelta
		wantKind   pb.GuildWarAlertKind // UNSPECIFIED = 不播
		wantGuilds []uint64
		wantDefSet bool
	}{
		{"破别帮的旗占领", impact(holder, 1, 0, false, false, true), pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_LEYLINE_CAPTURED, []uint64{attacker, holder}, true},
		{"打无主灵脉守卫占领", impact(0, 1, 0, false, false, true), pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_LEYLINE_CAPTURED, []uint64{attacker, 0}, false},
		{"已占别座:破旗回归无主", impact(holder, 1, 0, true, false, true), pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_LEYLINE_RETURNED_UNOWNED, []uint64{attacker, holder}, true},
		{"攻方帮开战后已解散:破旗回归无主", impact(holder, 1, 0, false, true, true), pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_LEYLINE_RETURNED_UNOWNED, []uint64{attacker, holder}, true},
		{"只扣旗势", impact(holder, war.DefaultLeylineMaxBannerHP, 0, false, false, true), pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_UNSPECIFIED, nil, false},
		{"护盾期内", impact(holder, 1, alertTestNowMs+1, false, false, true), pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_UNSPECIFIED, nil, false},
		{"守方赢回旗势", impact(holder, 500, 0, false, false, false), pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_UNSPECIFIED, nil, false},
		{"已占别座打无主灵脉守卫:仍是无主", impact(0, 1, 0, true, false, true), pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_UNSPECIFIED, nil, false},
		{"本局不动旗势", nil, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_UNSPECIFIED, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alert, guildIDs := leylineOwnerChangeAlert(tc.delta, 2, 9001, attacker, "攻方帮", "守方帮")
			if tc.wantKind == pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_UNSPECIFIED {
				assert.Nil(t, alert)
				assert.Nil(t, guildIDs)
				return
			}
			require.NotNil(t, alert)
			assert.Equal(t, tc.wantKind, alert.GetKind())
			assert.Equal(t, tc.wantGuilds, guildIDs)
			assert.Equal(t, uint32(2), alert.GetLeylineId())
			assert.Equal(t, uint32(34), alert.GetSceneConfigId(), "2 号灵脉在瀑布镇")
			assert.Equal(t, uint64(9001), alert.GetBattleId())
			assert.Equal(t, "攻方帮", alert.GetAttackerGuildName())
			assert.Equal(t, attacker, alert.GetAttackerGuildId())
			if tc.wantDefSet {
				assert.Equal(t, "守方帮", alert.GetDefenderGuildName())
				assert.Equal(t, holder, alert.GetDefenderGuildId())
			} else {
				assert.Empty(t, alert.GetDefenderGuildName(), "无主灵脉的守方是灵脉守卫,不是帮")
				assert.Zero(t, alert.GetDefenderGuildId(), "帮号 0 = 灵脉守卫,客户端按它显示本地化名字")
			}
		})
	}
}

// 追杀令去向按 war.ResolveBounty 真算:销单 / 撕单播 BOUNTY_RESOLVED,反杀一名追兵播 BOUNTY_COUNTER_KILL,其余不播。
// 收件帮恒为发单帮与本局攻守两帮;actor 是追兵、target 是目标(名字与号都带)。
func TestBountyOutcomeAlertFollowsTheCommittedResolution(t *testing.T) {
	const (
		zone                                  uint32 = 7
		issuerGuild, hunterGuild, targetGuild uint64 = 91, 92, 93
		hunter, otherHunter, target, bountyID uint64 = 9201, 9202, 9301, 77001
		battleID                              uint64 = 5001
		tear                                  uint32 = 2
	)
	bounty := func(counterKills uint32, lastCounterAttacker uint64) *pb.GuildWarBountyRecord {
		return &pb.GuildWarBountyRecord{
			BountyId: bountyID, ZoneId: zone, IssuerGuildId: issuerGuild, IssuerPlayerId: 9101,
			TargetPlayerId: target, TargetGuildId: targetGuild,
			Tier: uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER), EscrowSilver: 4501, PublicBoard: 1,
			Status:       uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE),
			CounterKills: counterKills, LastCounterAttackerId: lastCounterAttacker,
			ExpiresAtMs: alertTestNowMs + 3_600_000,
		}
	}
	facts := func(hunterWon bool) war.BountyFacts {
		return war.BountyFacts{
			WarBattleKind: pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_BOUNTY_HUNT, ZoneID: zone,
			HunterGuildID: hunterGuild, HunterID: hunter, TargetID: target,
			HunterWon: hunterWon, TargetWon: !hunterWon, CounterKillTear: tear, NowMs: alertTestNowMs,
		}
	}
	gw := &battlepb.GuildWarBattleContext{BountyId: bountyID, AttackerGuildId: hunterGuild, DefenderGuildId: targetGuild}
	build := func(res war.BountyResolution) (*pb.GuildWarAlertS2C, []uint64) {
		return bountyOutcomeAlert(res, tear, issuerGuild, gw, battleID, hunter, target, "追兵帮", "目标帮", "追兵", "目标")
	}
	assertCommon := func(t *testing.T, alert *pb.GuildWarAlertS2C, guildIDs []uint64) {
		t.Helper()
		require.NotNil(t, alert)
		assert.Equal(t, []uint64{issuerGuild, hunterGuild, targetGuild}, guildIDs)
		assert.Equal(t, bountyID, alert.GetBountyId())
		assert.Equal(t, battleID, alert.GetBattleId())
		assert.Equal(t, "追兵帮", alert.GetAttackerGuildName())
		assert.Equal(t, "目标帮", alert.GetDefenderGuildName())
		assert.Equal(t, "追兵", alert.GetActorName())
		assert.Equal(t, "目标", alert.GetTargetName())
		// 名字的主人随播报下发,名字查不到(空串)时客户端按号补占位。
		assert.Equal(t, hunterGuild, alert.GetAttackerGuildId())
		assert.Equal(t, targetGuild, alert.GetDefenderGuildId())
		assert.Equal(t, hunter, alert.GetActorPlayerId())
		assert.Equal(t, target, alert.GetTargetPlayerId())
	}

	t.Run("追杀成功销单", func(t *testing.T) {
		alert, guildIDs := build(war.ResolveBounty(bounty(0, 0), facts(true)))
		assertCommon(t, alert, guildIDs)
		assert.Equal(t, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_BOUNTY_RESOLVED, alert.GetKind())
		assert.Equal(t, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED, alert.GetBountyStatus())
		assert.Equal(t, uint64(4501), alert.GetRewardSilver(), "托管全给追兵")
		assert.Zero(t, alert.GetCounterKills())
	})
	t.Run("反杀够数撕单", func(t *testing.T) {
		alert, guildIDs := build(war.ResolveBounty(bounty(1, otherHunter), facts(false)))
		assertCommon(t, alert, guildIDs)
		assert.Equal(t, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_BOUNTY_RESOLVED, alert.GetKind())
		assert.Equal(t, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_TORN_BY_TARGET, alert.GetBountyStatus())
		assert.Equal(t, uint64(2250), alert.GetRewardSilver(), "目标没收托管的一半(向下取整)")
	})
	t.Run("反杀一名追兵、未到撕单数", func(t *testing.T) {
		alert, guildIDs := build(war.ResolveBounty(bounty(0, 0), facts(false)))
		assertCommon(t, alert, guildIDs)
		assert.Equal(t, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_BOUNTY_COUNTER_KILL, alert.GetKind())
		assert.Equal(t, uint32(1), alert.GetCounterKills())
		assert.Equal(t, tear, alert.GetCounterKillTear())
		assert.Equal(t, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_UNSPECIFIED, alert.GetBountyStatus(), "仍挂单,不填结局")
		assert.Zero(t, alert.GetRewardSilver())
	})
	t.Run("同一名追兵再被反杀:反杀数不加,不播", func(t *testing.T) {
		alert, guildIDs := build(war.ResolveBounty(bounty(1, hunter), facts(false)))
		assert.Nil(t, alert)
		assert.Nil(t, guildIDs)
	})
	t.Run("本局没动追杀令(没挂钩或整笔不转移)", func(t *testing.T) {
		alert, guildIDs := build(war.BountyResolution{})
		assert.Nil(t, alert)
		assert.Nil(t, guildIDs)
	})
}

// 推给几个帮的全体成员:帮号去重、0 跳过,一条播报只推一次;成员列表读帮会缓存。没装配帮战播报的推送器时什么都不推、不 panic。
func TestNotifyWarAlertToGuildsPushesEachGuildOnce(t *testing.T) {
	repo, mr := newCacheOnlyRepo(t)
	seedGuild(t, mr, data.GuildData{GuildID: 92, Name: "追兵帮", ZoneID: 7,
		Members: []data.MemberData{{PlayerID: 9201}, {PlayerID: 9202}}}, 10)
	seedGuild(t, mr, data.GuildData{GuildID: 93, Name: "目标帮", ZoneID: 7,
		Members: []data.MemberData{{PlayerID: 9301}}}, 10)
	rec := &recordingWarAlertNotifier{}
	l := NewGuildLogic(repo, nil, nil, &fakeHomeZones{zone: 7}, WithNotifier(rec))
	alert := &pb.GuildWarAlertS2C{Kind: pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_LEYLINE_CAPTURED}

	l.notifyWarAlertToGuilds(context.Background(), alert, 92, 0, 93, 92)
	require.Len(t, rec.alerts, 1, "一条播报只推一次")
	assert.Same(t, alert, rec.alerts[0])
	assert.ElementsMatch(t, []uint64{9201, 9202, 9301}, rec.recipients[0], "同一个帮出现两次只取一次成员")

	silent := NewGuildLogic(repo, nil, nil, &fakeHomeZones{zone: 7})
	assert.NotPanics(t, func() { silent.notifyWarAlertToGuilds(context.Background(), alert, 92, 93) })
}
