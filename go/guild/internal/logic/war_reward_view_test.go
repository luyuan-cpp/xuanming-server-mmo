package logic

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"guild/internal/war"
	pb "proto/guild"
)

// 帮战结算页按查看者取值,与同对手 / 同守旗阵递减计数(docs/planning/guild-play-v2-implementation-plan.md「帮战奖励数值对齐策划表」)。不连库。

const (
	viewAtkGuild uint64 = 100
	viewDefGuild uint64 = 300
	viewAtk1     uint64 = 1001 // 攻方首人
	viewAtk2     uint64 = 1002
	viewDef1     uint64 = 3001 // 守方首人
	viewDef2     uint64 = 3002 // 负方没过防挂机门槛
)

// viewTestBattle:攻方胜。攻方每人基础 80 / 3,000 / 30,攻方帮资金 400 + 攻方首人破旗首功的 800 = 1,200;守方每人 35 / 1,200 / 12,
// 守方帮资金 150;攻方首人另拿破旗首功 120 / 5,000 / 50。
func viewTestBattle() (*pb.GuildWarBattleRecord, *warBattleSummary) {
	rec := &pb.GuildWarBattleRecord{
		AttackerGuildId: viewAtkGuild, DefenderGuildId: viewDefGuild, Outcome: 1,
		AttackerContribution: 80, AttackerSilver: 3000, AttackerFunds: 1200, AttackerMerit: 30,
		DefenderContribution: 35, DefenderSilver: 1200, DefenderFunds: 150, DefenderMerit: 12,
		JackpotContribution: 120, JackpotSilver: 5000, JackpotMerit: 50,
		BountyOutcomeTag: war.BountyTagBannerBreak,
	}
	sum := &warBattleSummary{
		AttackerIDs:  []uint64{viewAtk1, viewAtk2},
		DefenderIDs:  []uint64{viewDef1, viewDef2},
		NoBaseReward: []uint64{viewDef2},
	}
	return rec, sum
}

func TestViewWarBattleResultGivesEachViewerOnlyWhatTheyGot(t *testing.T) {
	rec, sum := viewTestBattle()
	defenderBase := warResultView{OnDefenderSide: true, Contribution: 35, Silver: 1200, GuildFunds: 150, Merit: 12}
	cases := []struct {
		name          string
		viewer, guild uint64
		want          warResultView
	}{
		{"胜方首人:基础加全部额外奖励,横幅归他", viewAtk1, viewAtkGuild, warResultView{OnAttackerSide: true,
			Contribution: 200, Silver: 8000, GuildFunds: 1200, Merit: 80,
			JackpotContribution: 120, JackpotSilver: 5000, OutcomeTag: war.BountyTagBannerBreak}},
		{"胜方其余参战者:只有基础,没有横幅", viewAtk2, viewAtkGuild, warResultView{OnAttackerSide: true,
			Contribution: 80, Silver: 3000, GuildFunds: 1200, Merit: 30}},
		{"负方首人:负方基础,不沾胜方横幅", viewDef1, viewDefGuild, defenderBase},
		{"没过防挂机门槛的参战者:本人 0,只看到本帮资金", viewDef2, viewDefGuild, warResultView{OnDefenderSide: true, GuildFunds: 150}},
		{"没参战的本帮成员:只看到本帮资金", 1003, viewAtkGuild, warResultView{OnAttackerSide: true, GuildFunds: 1200}},
		{"参战后换了帮:按参战名单定一方", viewDef1, 500, defenderBase},
		{"与这一局无关的人:什么都看不到", 9999, 500, warResultView{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, viewWarBattleResult(rec, sum, tc.viewer, tc.guild))
		})
	}

	defenderWon := proto.Clone(rec).(*pb.GuildWarBattleRecord)
	defenderWon.Outcome = 2
	assert.Equal(t, war.BountyTagBannerBreak, viewWarBattleResult(defenderWon, sum, viewDef1, viewDefGuild).OutcomeTag, "守方胜:横幅归守方首人")
	assert.Zero(t, viewWarBattleResult(defenderWon, sum, viewAtk1, viewAtkGuild).JackpotSilver)

	draw := proto.Clone(rec).(*pb.GuildWarBattleRecord)
	draw.Outcome = 3
	got := viewWarBattleResult(draw, sum, viewAtk1, viewAtkGuild)
	assert.Zero(t, got.OutcomeTag, "平局没有胜方首人,不给横幅")
	assert.Equal(t, uint64(80), got.Contribution)
}

// 超出周额度少拿的银两:从本人实得里减掉并单独报出来,横幅上的银两不会比实得还多;同队没被扣的人不受影响。快照先编解码一遍再看。
func TestViewWarBattleResultSubtractsSilverOverTheWeeklyCap(t *testing.T) {
	rec, sum := viewTestBattle()
	sum.SilverOverCap = map[uint64]uint64{viewAtk1: 5600, viewDef1: 1200}
	payload, err := json.Marshal(sum)
	require.NoError(t, err)
	var stored warBattleSummary
	require.NoError(t, json.Unmarshal(payload, &stored))

	winner := viewWarBattleResult(rec, &stored, viewAtk1, viewAtkGuild)
	assert.Equal(t, []uint64{2400, 5600, 2400}, []uint64{winner.Silver, winner.SilverOverCap, winner.JackpotSilver}, "基础 3,000 加破旗 5,000,少拿 5,600")
	assert.Equal(t, []uint64{200, 80}, []uint64{winner.Contribution, winner.Merit}, "帮贡和战功不受额度限制")
	assert.Equal(t, war.BountyTagBannerBreak, winner.OutcomeTag)

	teammate := viewWarBattleResult(rec, &stored, viewAtk2, viewAtkGuild)
	assert.Equal(t, []uint64{3000, 0}, []uint64{teammate.Silver, teammate.SilverOverCap})
	loser := viewWarBattleResult(rec, &stored, viewDef1, viewDefGuild)
	assert.Equal(t, []uint64{0, 1200}, []uint64{loser.Silver, loser.SilverOverCap})
}

// 递减按近期对局里最常见的一对对手(谁攻谁守都算)、来得最多的一名攻方算;同队的人各打各的,不会加在一起。
func TestCountBattlesForDiminishing(t *testing.T) {
	battle := func(attackers, defenders []uint64) *pb.GuildWarBattleRecord {
		payload, err := json.Marshal(warBattleSummary{AttackerIDs: attackers, DefenderIDs: defenders})
		require.NoError(t, err)
		return &pb.GuildWarBattleRecord{SummaryPayload: payload}
	}
	battles := []*pb.GuildWarBattleRecord{
		battle([]uint64{1, 2}, []uint64{3}), // 1 攻 3
		battle([]uint64{3}, []uint64{1}),    // 3 攻 1:反方向也算
		battle([]uint64{1}, []uint64{4}),    // 别的对手
		battle([]uint64{2}, []uint64{3}),    // 1 不在场
		battle([]uint64{1}, nil),            // 守旗阵:守方是 AI
		{SummaryPayload: []byte("{bad")},    // 摘要解析不了的不算
	}
	assert.Equal(t, uint32(2), mostRepeatedPairing(battles, []uint64{1}, []uint64{3}))
	assert.Equal(t, uint32(2), mostRepeatedPairing(battles, []uint64{3}, []uint64{1}))
	assert.Zero(t, mostRepeatedPairing(battles, []uint64{1}, []uint64{5}))
	assert.Equal(t, uint32(2), mostRepeatedPairing(battles, []uint64{1, 2}, []uint64{3, 4}), "1-3、2-3 各两场,1-4 一场,不是五场")
	assert.Equal(t, uint32(3), mostSiegesByOneAttacker(battles, []uint64{1}))
	assert.Equal(t, uint32(3), mostSiegesByOneAttacker(battles, []uint64{2, 1}))
	assert.Zero(t, mostSiegesByOneAttacker(battles, []uint64{4}), "只当过守方")
}
