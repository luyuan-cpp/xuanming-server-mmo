package logic

// 参战名单规则(war_roster.go):谁能被点、双方各上哪几个人、谁能发追杀令。全是纯函数,不连库。

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"guild/internal/constants"
	"guild/internal/data"
	"guild/internal/war"
	base "proto/common/base"
	dspb "proto/data_service"
	friendpb "proto/friend"
	pb "proto/guild"
	matchpb "proto/match"
	tablepb "shared/generated/pb/table"
)

const (
	rosterNowMs uint64 = 1_700_000_000_000

	ourGuild, theirGuild, thirdGuild uint64 = 10, 20, 30

	kindField  = pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FIELD_PLAYER
	kindLive   = pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LIVE_PLAYER
	kindBounty = pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_BOUNTY
	kindQuick  = pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_QUICK_AUTO
	kindSiege  = pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LEYLINE_GARRISON
	kindFeud   = pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FEUD_OPPONENT
)

// 下面几个改动用来在一名够格的玩家身上只改要测的那一项。
type change func(*warPlayer)

func peace(p *warPlayer)        { p.Peace = true }
func open(p *warPlayer)         { p.OpenChallenge = true }
func guildless(p *warPlayer)    { p.Guild.GuildID = 0 }
func otherZone(p *warPlayer)    { p.SameZone = false }
func lowLevel(p *warPlayer)     { p.Level = warLevelTooLow }
func levelUnread(p *warPlayer)  { p.Level = warLevelUnread }
func offline(p *warPlayer)      { p.Scene = playerScene{} }
func otherChannel(p *warPlayer) { p.Scene.SceneID++ }
func inMainCity(p *warPlayer)   { p.Scene.ConfigID = war.SafeZoneSceneConfigID }
func onLeyline(p *warPlayer)    { p.LeylineID = 2 }
func protected(p *warPlayer)    { p.ProtectUntilMs = rosterNowMs + 1 }
func fighting(p *warPlayer)     { p.BattleID = 5001 }
func ofGuild(id uint64) change  { return func(p *warPlayer) { p.Guild.GuildID = id } }

// fighter 是一名够等级、带着战意、站在普通野外的玩家。
func fighter(guildID uint64, changes ...change) warPlayer {
	p := warPlayer{Guild: data.PlayerGuild{GuildID: guildID}, SameZone: true, Level: warLevelReached, Scene: playerScene{ZoneID: 1, SceneID: 500}}
	for _, apply := range changes {
		apply(&p)
	}
	return p
}

func TestWarTargetTip(t *testing.T) {
	for name, tc := range map[string]struct {
		kind   pb.GuildWarTargetKind
		self   []change
		target []change
		want   uint32
	}{
		"当面点":         {kind: kindField},
		"当面点,不在一条分线":  {kind: kindField, target: []change{otherChannel}, want: constants.ErrWarTargetOffline},
		"当面点,在主城":     {kind: kindField, self: []change{inMainCity}, target: []change{inMainCity}, want: constants.ErrWarSafeZone},
		"面板点没挂牌的人":    {kind: kindLive, want: constants.ErrWarTargetOffline},
		"面板点挂牌的人":     {kind: kindLive, target: []change{open, otherChannel}},
		"面板点挂牌的人,在主城": {kind: kindLive, target: []change{open, inMainCity}},
		"面板点灵脉图上的人":   {kind: kindLive, target: []change{onLeyline, otherChannel}},
		"一键开战同面板点人":   {kind: kindQuick, want: constants.ErrWarTargetOffline},
		"约战直打同面板点人":   {kind: kindFeud, target: []change{open, otherChannel}},
		"追杀,追到身边":     {kind: kindBounty},
		"追杀,隔着分线":     {kind: kindBounty, target: []change{otherChannel}, want: constants.ErrWarTargetOffline},
		"追杀,他挂着牌":     {kind: kindBounty, target: []change{open, otherChannel}},
		"追杀,他躲在主城":    {kind: kindBounty, target: []change{open, inMainCity}, want: constants.ErrWarSafeZone},
		"同帮":          {kind: kindField, target: []change{ofGuild(ourGuild)}, want: constants.ErrWarSameGuild},
		"没入帮":         {kind: kindField, target: []change{guildless}, want: constants.ErrWarTargetOffline},
		"别区的帮":        {kind: kindLive, target: []change{open, otherZone}, want: constants.ErrWarTargetOffline},
		"没到门槛":        {kind: kindField, target: []change{lowLevel}, want: constants.ErrWarTargetOffline},
		"等级没读到":       {kind: kindField, target: []change{levelUnread}, want: constants.ErrWarServiceBusy},
		"离线":          {kind: kindLive, target: []change{open, offline}, want: constants.ErrWarTargetOffline},
		"和平免战":        {kind: kindField, target: []change{peace}, want: constants.ErrWarTargetPeaceMode},
		"战后保护":        {kind: kindLive, target: []change{open, protected}, want: constants.ErrWarTargetProtected},
		"正在打":         {kind: kindField, target: []change{fighting}, want: constants.ErrWarTargetInBattle},
	} {
		assert.Equal(t, tc.want, warTargetTip(tc.kind, fighter(ourGuild, tc.self...), fighter(theirGuild, tc.target...), rosterNowMs), name)
	}
}

func TestWarSelfTip(t *testing.T) {
	for want, self := range map[uint32]warPlayer{
		0:                             fighter(ourGuild),
		constants.ErrWarSelfPeaceMode: fighter(ourGuild, peace),
		constants.ErrWarLevelTooLow:   fighter(ourGuild, lowLevel),
		constants.ErrWarServiceBusy:   fighter(ourGuild, levelUnread),
		uint32(tablepb.MatchError_kMatchInBattle):   fighter(ourGuild, fighting),
		uint32(tablepb.MatchError_kMatchNotInScene): fighter(ourGuild, offline),
	} {
		assert.Equal(t, want, warSelfTip(self))
	}
}

// 1、2、3 是一队(1 是队长),11、12、13 是一队(11 是队长)。1 号点 11 号。
func TestResolveWarRoster(t *testing.T) {
	ours := &matchpb.PlayerTeam{LeaderId: 1, MemberIds: []uint64{1, 2, 3}}
	theirs := &matchpb.PlayerTeam{LeaderId: 11, MemberIds: []uint64{12, 11, 13}}
	both := map[uint64]*matchpb.PlayerTeam{1: ours, 11: theirs}
	type overrides map[uint64][]change
	for name, tc := range map[string]struct {
		kind      pb.GuildWarTargetKind
		teams     map[uint64]*matchpb.PlayerTeam
		players   overrides
		attackers []uint64
		defenders []uint64
		leylineID uint32
		refusal   warRefusal
	}{
		"单挑":            {kind: kindField, attackers: []uint64{1}, defenders: []uint64{11}},
		"两队当面打":         {kind: kindField, teams: both, attackers: []uint64{1, 2, 3}, defenders: []uint64{11, 12, 13}},
		"灵脉图上记下灵脉":      {kind: kindField, players: overrides{11: {onLeyline}}, attackers: []uint64{1}, defenders: []uint64{11}, leylineID: 2},
		"被点的人开着免战":      {kind: kindBounty, players: overrides{11: {onLeyline, peace}}, refusal: warRefusal{TipID: constants.ErrWarTargetPeaceMode, OffenderID: 11}},
		"被点的人正在打":       {kind: kindField, players: overrides{11: {fighting}}, refusal: warRefusal{TipID: constants.ErrWarTargetInBattle, OffenderID: 11, BattleID: 5001}},
		"不是队长":          {kind: kindField, teams: map[uint64]*matchpb.PlayerTeam{1: {LeaderId: 2, MemberIds: []uint64{1, 2}}}, refusal: warRefusal{TipID: uint32(tablepb.TeamError_kTeamNotLeader)}},
		"队友是别帮的":        {kind: kindField, teams: both, players: overrides{3: {ofGuild(thirdGuild)}}, refusal: warRefusal{TipID: constants.ErrWarTeamInvalid, OffenderID: 3}},
		"队友开着免战":        {kind: kindField, teams: both, players: overrides{2: {peace}}, refusal: warRefusal{TipID: constants.ErrWarTeamInvalid, OffenderID: 2}},
		"队友没到门槛":        {kind: kindField, teams: both, players: overrides{2: {lowLevel}}, refusal: warRefusal{TipID: constants.ErrWarTeamInvalid, OffenderID: 2}},
		"队友等级没读到":       {kind: kindField, teams: both, players: overrides{2: {levelUnread}}, refusal: warRefusal{TipID: constants.ErrWarServiceBusy}},
		"队友不在一条分线":      {kind: kindField, teams: both, players: overrides{2: {otherChannel}}, refusal: warRefusal{TipID: constants.ErrWarTeamInvalid, OffenderID: 2}},
		"面板点人不要求队友在身边":  {kind: kindLive, teams: both, players: overrides{2: {otherChannel}, 11: {open}}, attackers: []uint64{1, 2, 3}, defenders: []uint64{11}},
		"对方队里有没入帮的":     {kind: kindField, teams: both, players: overrides{12: {guildless}}, refusal: warRefusal{TipID: constants.ErrWarTeamInvalid, OffenderID: 12}},
		"对方队里有我们的人":     {kind: kindField, teams: both, players: overrides{13: {ofGuild(ourGuild)}}, refusal: warRefusal{TipID: constants.ErrWarTeamInvalid, OffenderID: 13}},
		"对方队友离线或不在身边不算": {kind: kindField, teams: both, players: overrides{12: {guildless, offline}, 13: {peace, otherChannel}, 3: {}}, refusal: warRefusal{TipID: constants.ErrWarTeamSizeExceedsRoadLimit}},
		"灵脉图上不限人数差":     {kind: kindField, teams: both, players: overrides{11: {onLeyline}, 12: {offline}, 13: {otherChannel}}, attackers: []uint64{1, 2, 3}, defenders: []uint64{11}, leylineID: 2},
		"第三个帮的队友不拉也不拦":  {kind: kindField, teams: both, players: overrides{12: {ofGuild(thirdGuild)}}, attackers: []uint64{1, 2, 3}, defenders: []uint64{11, 13}},
		"隔空只拉同样挂牌的队友":   {kind: kindLive, teams: both, players: overrides{11: {open}, 12: {open}}, attackers: []uint64{1, 2, 3}, defenders: []uint64{11, 12}},
		"对方队友在保护期":      {kind: kindField, teams: both, players: overrides{12: {protected}}, refusal: warRefusal{TipID: constants.ErrWarTargetProtected, OffenderID: 12}},
		"对方队友正在打":       {kind: kindField, teams: both, players: overrides{13: {fighting}}, refusal: warRefusal{TipID: constants.ErrWarTargetInBattle, OffenderID: 13, BattleID: 5001}},
	} {
		players := map[uint64]warPlayer{}
		for _, id := range []uint64{1, 2, 3} {
			players[id] = fighter(ourGuild, tc.players[id]...)
		}
		for _, id := range []uint64{11, 12, 13} {
			players[id] = fighter(theirGuild, tc.players[id]...)
		}
		roster, refusal := resolveWarRoster(tc.kind, 1, 11, tc.teams, players, rosterNowMs)
		assert.Equal(t, tc.refusal, refusal, name)
		if tc.refusal.TipID == 0 {
			assert.Equal(t, warRoster{
				Attackers: tc.attackers, Defenders: tc.defenders, DefenderGuildID: theirGuild, OnSite: tc.kind == kindField, LeylineID: tc.leylineID,
			}, roster, name)
		}
	}
}

func TestWarStartRefusalBlamesTheRightSide(t *testing.T) {
	const inBattle, offline, notReady = matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_IN_BATTLE,
		matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_OFFLINE, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_NOT_READY
	for name, tc := range map[string]struct {
		reject   matchpb.ActivityBattleReject
		offender uint64
		want     uint32
	}{
		"对方刚被抢进战斗": {inBattle, 11, constants.ErrWarTargetInBattle},
		"对方离线":     {offline, 11, constants.ErrWarTargetOffline},
		"对方在排别的队":  {notReady, 11, constants.ErrWarTargetOffline},
		"自己的队友在打":  {inBattle, 2, constants.ErrWarTeamInvalid},
		"自己的队友在排队": {notReady, 2, constants.ErrWarTeamInvalid},
		"自己正在打":    {inBattle, 1, uint32(tablepb.MatchError_kMatchInBattle)},
		"自己在排别的队":  {notReady, 1, uint32(tablepb.MatchError_kMatchAlreadyQueued)},
		"自己的会话正在换": {offline, 1, constants.ErrWarServiceBusy},
		"match 故障": {matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_INTERNAL, 0, constants.ErrWarServiceBusy},
	} {
		got := warStartRefusal(&matchpb.StartGuildWarBattleResponse{Reject: tc.reject, OffenderPlayerId: tc.offender, OffenderBattleId: 9}, []uint64{1, 2})
		assert.Equal(t, warRefusal{TipID: tc.want, OffenderID: tc.offender, BattleID: 9}, got, name)
	}
}

func TestPickLeyline(t *testing.T) {
	const gold = 2
	for name, tc := range map[string]struct {
		kind    pb.GuildWarTargetKind
		leyline uint32    // 点名哪座,0 = 没点名
		owners  [3]uint64 // 1、2、3 号灵脉的占领帮,0 = 无主
		want    uint32    // 攻哪座
		wantTip uint32
	}{
		"点名哪座打哪座":        {kind: kindSiege, leyline: 1, owners: [3]uint64{theirGuild}, want: 1},
		"没点名就打金脉":        {kind: kindSiege, owners: [3]uint64{theirGuild}, want: gold},
		"没有这座":           {kind: kindSiege, leyline: 9, wantTip: constants.ErrWarLeylineNotFound},
		"点到自家的":          {kind: kindSiege, leyline: 1, owners: [3]uint64{ourGuild}, wantTip: constants.ErrWarSameGuild},
		"一键开战,金脉是自家的":    {kind: kindQuick, owners: [3]uint64{theirGuild, ourGuild}, want: 1},
		"一键开战点到自家的,先看金脉": {kind: kindQuick, leyline: 1, owners: [3]uint64{ourGuild}, want: gold},
		"一键开战,全是自家的":     {kind: kindQuick, owners: [3]uint64{ourGuild, ourGuild, ourGuild}, wantTip: constants.ErrWarSameGuild},
		"约战对手占着的那座":      {kind: kindFeud, leyline: 1, owners: [3]uint64{thirdGuild, thirdGuild, theirGuild}, want: 3},
		"约战对手没占灵脉":       {kind: kindFeud, leyline: 1, owners: [3]uint64{thirdGuild, 0, ourGuild}, wantTip: constants.ErrWarTargetOffline},
	} {
		var leylines []*pb.GuildWarLeylineRecord
		for i, owner := range tc.owners {
			leylines = append(leylines, &pb.GuildWarLeylineRecord{LeylineId: uint32(i + 1), OwnerGuildId: owner})
		}
		picked, tip := pickLeyline(leylines, tc.kind, tc.leyline, gold, ourGuild, theirGuild)
		assert.Equal(t, tc.wantTip, tip, name)
		assert.Equal(t, tc.want, picked.GetLeylineId(), name)
	}
}

func TestInFrozenOrder(t *testing.T) {
	assert.Equal(t, []uint64{7, 3, 5}, inFrozenOrder([]uint64{3, 5, 7}, []uint64{7, 3, 5}), "发起人角色号最大,照样排第一")
	assert.Equal(t, []uint64{7, 3, 5}, inFrozenOrder([]uint64{3, 5, 7}, []uint64{7}), "没冻结进名单的留在后面,次序不变")
	assert.Equal(t, []uint64{3, 5}, inFrozenOrder([]uint64{3, 5}, nil))
}

// 仇敌录与发追杀令看同一批败局:只认赢过本帮的那一方,受害者本人是输方在场的人。
func TestBountyGrievanceAndEnemies(t *testing.T) {
	battle := func(id, attackerGuild, defenderGuild uint64, outcome uint32, attackers, defenders []uint64) *pb.GuildWarBattleRecord {
		payload, err := json.Marshal(warBattleSummary{AttackerIDs: attackers, DefenderIDs: defenders, AttackerNames: []string{"攻方首人"}, DefenderNames: []string{"守方首人"}})
		require.NoError(t, err)
		return &pb.GuildWarBattleRecord{BattleId: id, AttackerGuildId: attackerGuild, DefenderGuildId: defenderGuild, Outcome: outcome, SummaryPayload: payload}
	}
	battles := []*pb.GuildWarBattleRecord{
		battle(1, theirGuild, ourGuild, 1, []uint64{11, 12}, []uint64{1}),
		battle(2, ourGuild, theirGuild, 2, []uint64{2}, []uint64{11}),    // 又输给 11 号:仇敌录只留最近的那一局
		battle(3, thirdGuild, ourGuild, 1, []uint64{21}, nil),            // 守旗阵被踢:没有在场的受害者
		battle(4, ourGuild, theirGuild, 1, []uint64{1}, []uint64{13}),    // 我们赢
		battle(5, theirGuild, thirdGuild, 1, []uint64{14}, []uint64{21}), // 与本帮无关
		battle(6, ourGuild, 0, 2, []uint64{1}, nil),                      // 输给灵脉守卫
	}
	for target, want := range map[uint64][2]bool{
		11: {true, true}, 12: {true, true}, 21: {true, false}, 13: {false, false}, 14: {false, false},
	} {
		beatUs, beatMe := bountyGrievance(battles, ourGuild, target, 1)
		assert.Equal(t, want, [2]bool{beatUs, beatMe}, "target %d", target)
	}
	assert.Equal(t, []warEnemy{
		{Battle: battles[0], PlayerID: 11, PlayerName: "攻方首人", GuildID: theirGuild, VictimID: 1, VictimName: "守方首人"},
		{Battle: battles[2], PlayerID: 21, PlayerName: "攻方首人", GuildID: thirdGuild},
	}, recentEnemies(battles, ourGuild))

	for want, target := range map[uint32]warPlayer{
		0:                                   fighter(theirGuild, peace, offline),
		constants.ErrWarSameGuild:           fighter(ourGuild),
		constants.ErrWarBountyInvalidTarget: fighter(theirGuild, lowLevel),
		constants.ErrWarServiceBusy:         fighter(theirGuild, levelUnread),
	} {
		assert.Equal(t, want, bountyTargetTip(target, ourGuild))
	}
	assert.Equal(t, constants.ErrWarBountyInvalidTarget, bountyTargetTip(fighter(0), ourGuild))
	assert.Equal(t, constants.ErrWarBountyInvalidTarget, bountyTargetTip(fighter(theirGuild, otherZone), ourGuild))
}

// stubWarLevels 替 data_service 报等级;不在表里的人 = 没读到。
type stubWarLevels struct {
	levels map[uint64]uint32
	err    error
	asked  [][]uint64
}

func (s *stubWarLevels) BatchGetPlayerDisplay(_ context.Context, in *dspb.BatchGetPlayerDisplayRequest, _ ...grpc.CallOption) (*dspb.BatchGetPlayerDisplayResponse, error) {
	s.asked = append(s.asked, in.GetPlayerIds())
	resp := &dspb.BatchGetPlayerDisplayResponse{Players: map[uint64]*dspb.PlayerDisplay{}}
	for _, id := range in.GetPlayerIds() {
		if level, ok := s.levels[id]; ok {
			resp.Players[id] = &dspb.PlayerDisplay{Level: level}
		}
	}
	return resp, s.err
}

// 等级没读到是单独一种结论,不能落成「没到门槛」或「够了」;到过门槛的人不再问第二次,没到的下次还问。
func TestWarLevelsOf(t *testing.T) {
	levels := &stubWarLevels{levels: map[uint64]uint32{1: war.DefaultMinLevel, 2: war.DefaultMinLevel - 1}}
	l := NewGuildLogic(nil, nil, nil, nil, WithWar(WarDeps{Repo: &data.WarRepo{}, Display: levels}))
	got := l.warLevelsOf(context.Background(), []uint64{1, 2, 3})
	assert.Equal(t, []warLevel{warLevelReached, warLevelTooLow, warLevelUnread}, []warLevel{got[1], got[2], got[3]})

	levels.err = errors.New("data_service is down")
	got = l.warLevelsOf(context.Background(), []uint64{1, 2})
	assert.Equal(t, []warLevel{warLevelReached, warLevelUnread}, []warLevel{got[1], got[2]})
	assert.Equal(t, [][]uint64{{1, 2, 3}, {2}}, levels.asked)
	l.warLevelsOf(context.Background(), []uint64{1})
	assert.Len(t, levels.asked, 2, "都到过门槛就不发请求")
}

// stubWarFriends 替好友服。
type stubWarFriends struct {
	resp *friendpb.BatchCheckSocialRelationsResponse
	err  error
}

func (s *stubWarFriends) BatchCheckSocialRelations(context.Context, *friendpb.BatchCheckSocialRelationsRequest, ...grpc.CallOption) (*friendpb.BatchCheckSocialRelationsResponse, error) {
	return s.resp, s.err
}

// 好友关系问不到时必须报错:当成「不是好友」,好友之间就能互挂追杀令。
func TestAreFriendsFailsClosed(t *testing.T) {
	ask := func(friends SocialRelationReader) (bool, error) {
		return (&GuildLogic{war: &WarDeps{Friends: friends}}).areFriends(context.Background(), 1, 2)
	}
	for _, want := range []bool{true, false} {
		got, err := ask(&stubWarFriends{resp: &friendpb.BatchCheckSocialRelationsResponse{AllAreFriends: want}})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for name, friends := range map[string]SocialRelationReader{
		"没接好友服": nil,
		"调用失败":  &stubWarFriends{err: errors.New("friend is down")},
		"带内提示码": &stubWarFriends{resp: &friendpb.BatchCheckSocialRelationsResponse{ErrorMessage: &base.TipInfoMessage{Id: 1}}},
	} {
		_, err := ask(friends)
		assert.Error(t, err, name)
	}
}
