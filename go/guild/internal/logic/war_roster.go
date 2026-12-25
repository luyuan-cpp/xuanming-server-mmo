package logic

// 帮战开局的参战资格与名单:谁能被点、双方各上哪几个人(规则 docs/planning/guild-play-v2.md §2.1,
// 取舍 docs/planning/guild-play-v2-implementation-plan.md「参战名单规则」)。
// 判定都是纯函数;要用的事实由 playerTeams 与 loadWarPlayers 一批读齐,候选再多、队伍再大,每样都只读一次。

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/zeromicro/go-zero/core/collection"
	"github.com/zeromicro/go-zero/core/logx"

	"guild/internal/constants"
	"guild/internal/data"
	"guild/internal/war"
	dspb "proto/data_service"
	friendpb "proto/friend"
	pb "proto/guild"
	matchpb "proto/match"
	tablepb "shared/generated/pb/table"
)

// ── 一名玩家的参战资格 ────────────────────────────────────────

// warLevel 是一名玩家的等级对照参战门槛的结论。没读到单独算一种:既不能当他够格,也不能当他不够格。
type warLevel uint8

const (
	warLevelUnread warLevel = iota
	warLevelTooLow
	warLevelReached
)

// warPlayer 是判一名玩家能不能参战要用到的全部事实。
type warPlayer struct {
	Guild          data.PlayerGuild // GuildID 为 0 = 没入帮
	SameZone       bool             // 他的帮与发起人的帮同区(合服后按最终区)
	Level          warLevel
	Peace          bool
	OpenChallenge  bool // 挂牌迎战
	ProtectUntilMs uint64
	BattleID       uint64      // 0 = 没在打
	Scene          playerScene // SceneID 为 0 = 不在线
	LeylineID      uint32      // 正站在本区哪座灵脉的图上,0 = 不在
}

func (l *GuildLogic) newWarPlayer(zoneID uint32, guild data.PlayerGuild, stance *pb.GuildWarPlayerStateRecord, scene playerScene, battleID uint64, level warLevel) warPlayer {
	player := warPlayer{
		Guild:          guild,
		SameZone:       l.repo.SameZone(guild.ZoneID, zoneID),
		Level:          level,
		Peace:          stance.GetPeaceMode() != 0,
		OpenChallenge:  stance.GetOpenChallenge() != 0,
		ProtectUntilMs: stance.GetProtectUntilMs(),
		BattleID:       battleID,
		Scene:          scene,
	}
	if leyline, ok := war.LeylineByScene(scene.ConfigID); ok && l.repo.SameZone(scene.ZoneID, zoneID) {
		player.LeylineID = leyline.ID
	}
	return player
}

func (p warPlayer) inSafeZone() bool { return war.IsSafeZoneScene(p.Scene.ConfigID) }

// challengeableRemotely:能不能隔空点他。挂着「迎战」的,或者带着战意站在本区灵脉图上的可以;其余的人只能在身边当面点。
func (p warPlayer) challengeableRemotely() bool {
	return p.Scene.SceneID != 0 && !p.Peace && (p.OpenChallenge || p.LeylineID != 0)
}

// exempt:规则不许把他拖进帮战 —— 没入帮、没到等级门槛,或开着和平免战。
func (p warPlayer) exempt() bool {
	return p.Guild.GuildID == 0 || p.Level == warLevelTooLow || p.Peace
}

// warSelfTip 判发起人自己能不能开战,0 = 能。「你正在战斗中」「请先进入场景」借 match 的提示码(码在 Tip 表里全仓单轴):
// 帮战自己的码说的都是「目标」,回给他等于把他自己说成对手,客户端还会弹出「去观战」。
func warSelfTip(self warPlayer) uint32 {
	switch {
	case self.BattleID != 0:
		return uint32(tablepb.MatchError_kMatchInBattle)
	case self.Scene.SceneID == 0:
		return uint32(tablepb.MatchError_kMatchNotInScene)
	case self.Peace:
		return constants.ErrWarSelfPeaceMode
	case self.Level == warLevelTooLow:
		return constants.ErrWarLevelTooLow
	case self.Level == warLevelUnread:
		return constants.ErrWarServiceBusy
	}
	return 0
}

// warTargetTip 判 self 能不能按 kind 点中 target,0 = 能。只看被点的这一个人,他的队友由 defendersOf 判。
//
// 当面点(FIELD_PLAYER):两人在同一条分线上,都不在主城。
// 追杀榜(BOUNTY):目标不在主城;要么追到同一条分线上,要么他正开着能隔空点的状态。
// 面板点人、一键开战与约战直打:目标正开着能隔空点的状态,站在哪里都行。
func warTargetTip(kind pb.GuildWarTargetKind, self, target warPlayer, nowMs uint64) uint32 {
	switch {
	case target.Guild.GuildID != 0 && target.Guild.GuildID == self.Guild.GuildID:
		return constants.ErrWarSameGuild
	case target.Scene.SceneID == 0, target.Guild.GuildID == 0, !target.SameZone, target.Level == warLevelTooLow:
		return constants.ErrWarTargetOffline // 这个码的意思是「已离线或不在可挑战状态」
	case target.Level == warLevelUnread:
		return constants.ErrWarServiceBusy
	case target.Peace:
		return constants.ErrWarTargetPeaceMode
	}
	sameChannel := self.Scene.SceneID == target.Scene.SceneID
	switch kind {
	case pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FIELD_PLAYER:
		if self.inSafeZone() || target.inSafeZone() {
			return constants.ErrWarSafeZone
		}
		if !sameChannel {
			return constants.ErrWarTargetOffline
		}
	case pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_BOUNTY:
		if target.inSafeZone() {
			return constants.ErrWarSafeZone
		}
		if !sameChannel && !target.challengeableRemotely() {
			return constants.ErrWarTargetOffline
		}
	default:
		if !target.challengeableRemotely() {
			return constants.ErrWarTargetOffline
		}
	}
	switch {
	case nowMs < target.ProtectUntilMs:
		return constants.ErrWarTargetProtected
	case target.BattleID != 0:
		return constants.ErrWarTargetInBattle
	}
	return 0
}

// ── 双方名单 ──────────────────────────────────────────────

// warRefusal 是不开局的答复:提示码、因为谁、他正在打哪一局(没在打为 0)。TipID 为 0 = 没有拒绝。
type warRefusal struct {
	TipID      uint32
	OffenderID uint64
	BattleID   uint64
}

// warRoster 是一局真人帮战的名单。
type warRoster struct {
	Attackers       []uint64 // 发起人排第一
	Defenders       []uint64 // 被点的人排第一
	DefenderGuildID uint64
	OnSite          bool   // 当面点的(双方在同一条分线上);false = 隔空点名
	LeylineID       uint32 // 当面点时双方所在的灵脉,0 = 普通野外
}

// attackersOf 定进攻方名单:没组队就是本人;组着队时只有队长能点,全队一起上。
// 队友都要同帮、够等级、没开免战,当面点人时还要在同一条分线上。离线和正在打的队友由 match 开局前逐人核。
func attackersOf(players map[uint64]warPlayer, team *matchpb.PlayerTeam, selfID uint64, onSite bool) ([]uint64, warRefusal) {
	attackers := []uint64{selfID}
	if team == nil {
		return attackers, warRefusal{}
	}
	if team.GetLeaderId() != selfID {
		return nil, warRefusal{TipID: uint32(tablepb.TeamError_kTeamNotLeader)} // 复用组队的「只有队长可以执行此操作」
	}
	self := players[selfID]
	for _, id := range team.GetMemberIds() {
		mate := players[id]
		switch {
		case id == selfID:
			continue
		case mate.Guild.GuildID != self.Guild.GuildID, mate.exempt(), onSite && mate.Scene.SceneID != self.Scene.SceneID:
			return nil, warRefusal{TipID: constants.ErrWarTeamInvalid, OffenderID: id}
		case mate.Level == warLevelUnread:
			return nil, warRefusal{TipID: constants.ErrWarServiceBusy}
		}
		attackers = append(attackers, id)
	}
	return attackers, warRefusal{}
}

// defendersOf 定防守方名单。跟着被点的人一起上的,是他此刻在一块的队友:当面点时在同一条分线上的,隔空点名时在线的。
//
// 在一块的队友里有人没入帮、没到门槛、开着免战,或是进攻方的同帮,整局不开。
// 不在一块的队友不拉进来,也不拦着:不然队里挂一个没入帮的小号,就永远没人点得动他。
// 隔空点名时,自己没开着能隔空点的状态的队友也不拉,他没答应过被隔空拉走。
// 第三个帮的队友同样不拉也不拦:一局帮战的奖励、战功和榜单只记攻守两个帮,他进来了没有账可记。
func defendersOf(players map[uint64]warPlayer, team *matchpb.PlayerTeam, targetID, attackerGuildID uint64, onSite bool, nowMs uint64) ([]uint64, warRefusal) {
	defenders := []uint64{targetID}
	target := players[targetID]
	for _, id := range team.GetMemberIds() {
		mate := players[id]
		if id == targetID || mate.Scene.SceneID == 0 || (onSite && mate.Scene.SceneID != target.Scene.SceneID) {
			continue
		}
		switch {
		case mate.exempt(), mate.Guild.GuildID == attackerGuildID:
			return nil, warRefusal{TipID: constants.ErrWarTeamInvalid, OffenderID: id}
		case mate.Level == warLevelUnread:
			return nil, warRefusal{TipID: constants.ErrWarServiceBusy}
		case mate.Guild.GuildID != target.Guild.GuildID, !onSite && !mate.challengeableRemotely():
			continue
		case nowMs < mate.ProtectUntilMs:
			return nil, warRefusal{TipID: constants.ErrWarTargetProtected, OffenderID: id}
		case mate.BattleID != 0:
			return nil, warRefusal{TipID: constants.ErrWarTargetInBattle, OffenderID: id, BattleID: mate.BattleID}
		}
		defenders = append(defenders, id)
	}
	return defenders, warRefusal{}
}

// resolveWarRoster 判 selfID 按 kind 点 targetID 能不能开局,能开就给出双方名单。发起人自己的资格由 warSelfTip 判。
func resolveWarRoster(kind pb.GuildWarTargetKind, selfID, targetID uint64, teams map[uint64]*matchpb.PlayerTeam, players map[uint64]warPlayer, nowMs uint64) (warRoster, warRefusal) {
	self, target := players[selfID], players[targetID]
	if tipID := warTargetTip(kind, self, target, nowMs); tipID != 0 {
		return warRoster{}, warRefusal{TipID: tipID, OffenderID: targetID, BattleID: target.BattleID}
	}
	roster := warRoster{
		DefenderGuildID: target.Guild.GuildID,
		// 从追杀榜点一个不能隔空点的人,就是追到了他身边。
		OnSite: kind == pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FIELD_PLAYER ||
			(kind == pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_BOUNTY && !target.challengeableRemotely()),
	}
	var refusal warRefusal
	if roster.Attackers, refusal = attackersOf(players, teams[selfID], selfID, roster.OnSite); refusal.TipID != 0 {
		return warRoster{}, refusal
	}
	if roster.Defenders, refusal = defendersOf(players, teams[targetID], targetID, self.Guild.GuildID, roster.OnSite, nowMs); refusal.TipID != 0 {
		return warRoster{}, refusal
	}
	if roster.OnSite {
		roster.LeylineID = target.LeylineID
		// 普通野外路上最多比对方多一个人;灵脉图上不限。
		if roster.LeylineID == 0 && len(roster.Attackers) > len(roster.Defenders)+1 {
			return warRoster{}, warRefusal{TipID: constants.ErrWarTeamSizeExceedsRoadLimit}
		}
	}
	return roster, warRefusal{}
}

// warStartRefusal 把 match 不开局的原因换成给发起人(attackers 的第一个)的答复。问题出在他自己身上就说他自己,出在队友身上说
// 「队伍里有人不行」,都不说成目标不行。
func warStartRefusal(resp *matchpb.StartGuildWarBattleResponse, attackers []uint64) warRefusal {
	refusal := warRefusal{TipID: constants.ErrWarServiceBusy, OffenderID: resp.GetOffenderPlayerId(), BattleID: resp.GetOffenderBattleId()}
	var selfTip, targetTip uint32
	switch resp.GetReject() {
	case matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_IN_BATTLE:
		selfTip, targetTip = uint32(tablepb.MatchError_kMatchInBattle), constants.ErrWarTargetInBattle
	case matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_NOT_READY: // 在排别的队,或还没进到地图里;发起人在不在地图里已由 warSelfTip 判过
		selfTip, targetTip = uint32(tablepb.MatchError_kMatchAlreadyQueued), constants.ErrWarTargetOffline
	case matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_OFFLINE: // 请求就是他发来的,查出他离线只可能是会话正在换,让他稍后再试
		selfTip, targetTip = constants.ErrWarServiceBusy, constants.ErrWarTargetOffline
	default:
		return refusal
	}
	switch {
	case refusal.OffenderID == attackers[0]:
		refusal.TipID = selfTip
	case slices.Contains(attackers, refusal.OffenderID):
		refusal.TipID = constants.ErrWarTeamInvalid
	default:
		refusal.TipID = targetTip
	}
	return refusal
}

// pickLeyline 定去攻哪座灵脉的旗,第二个返回值非 0 = 不打。
//
// 约战直打只打对手(opponentGuildID)占着的那座:打别家的不计入约战。
// 其余按 leylineID 打,为 0 时打当期金脉。那座是自家的回「同帮」;一键开战只求马上有架打,换一座,先看金脉。
func pickLeyline(leylines []*pb.GuildWarLeylineRecord, kind pb.GuildWarTargetKind, leylineID, goldID uint32, guildID, opponentGuildID uint64) (*pb.GuildWarLeylineRecord, uint32) {
	find := func(want func(*pb.GuildWarLeylineRecord) bool) *pb.GuildWarLeylineRecord {
		if i := slices.IndexFunc(leylines, want); i >= 0 {
			return leylines[i]
		}
		return nil
	}
	if kind == pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FEUD_OPPONENT {
		if theirs := find(func(r *pb.GuildWarLeylineRecord) bool { return r.GetOwnerGuildId() == opponentGuildID }); theirs != nil {
			return theirs, 0
		}
		return nil, constants.ErrWarTargetOffline // 「不在可挑战状态」:他们没人挂牌,也没占着灵脉
	}
	if leylineID == 0 {
		leylineID = goldID
	}
	picked := find(func(r *pb.GuildWarLeylineRecord) bool { return r.GetLeylineId() == leylineID })
	if picked == nil {
		return nil, constants.ErrWarLeylineNotFound
	}
	if picked.GetOwnerGuildId() != guildID {
		return picked, 0
	}
	if kind == pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_QUICK_AUTO {
		notOurs := func(r *pb.GuildWarLeylineRecord) bool { return r.GetOwnerGuildId() != guildID }
		if gold := find(func(r *pb.GuildWarLeylineRecord) bool { return r.GetLeylineId() == goldID && notOurs(r) }); gold != nil {
			return gold, 0
		}
		if other := find(notOurs); other != nil {
			return other, 0
		}
	}
	return nil, constants.ErrWarSameGuild
}

// ── 追杀令的发布资格 ──────────────────────────────────────────

// bountyGrievanceWindowMs:近多久里打赢过本帮的人可以被本帮发追杀令,与仇敌录同一个窗口。
const bountyGrievanceWindowMs uint64 = 24 * 3600 * 1000

// bountyTargetTip 判能不能对 target 发追杀令,0 = 能。只看他此刻的身份,过节见 bountyGrievance。
func bountyTargetTip(target warPlayer, guildID uint64) uint32 {
	switch {
	case target.Guild.GuildID != 0 && target.Guild.GuildID == guildID:
		return constants.ErrWarSameGuild
	case target.Guild.GuildID == 0, !target.SameZone, target.Level == warLevelTooLow:
		return constants.ErrWarBountyInvalidTarget
	case target.Level == warLevelUnread:
		return constants.ErrWarServiceBusy
	}
	return 0
}

// warSide 是一局帮战里的一方。昵称是结算时的快照,与 IDs 按下标对应,查不到的是空串。
type warSide struct {
	GuildID uint64
	IDs     []uint64
	Names   []string
}

// first 是这一方的首人:发起人,或被点的那个人。没有真人的一方(守旗阵、灵脉守卫)返回 0。
func (s warSide) first() (playerID uint64, name string) {
	if len(s.IDs) == 0 {
		return 0, ""
	}
	if len(s.Names) > 0 {
		name = s.Names[0]
	}
	return s.IDs[0], name
}

// lostBattleSides 给出 guildID 输掉的一局里赢的一方与输的一方;这个帮没输(赢、平、没参战)时两方都为空。
func lostBattleSides(battle *pb.GuildWarBattleRecord, guildID uint64) (winner, loser warSide) {
	var sum warBattleSummary
	if json.Unmarshal(battle.GetSummaryPayload(), &sum) != nil {
		return warSide{}, warSide{}
	}
	attacker := warSide{GuildID: battle.GetAttackerGuildId(), IDs: sum.AttackerIDs, Names: sum.AttackerNames}
	defender := warSide{GuildID: battle.GetDefenderGuildId(), IDs: sum.DefenderIDs, Names: sum.DefenderNames}
	switch {
	case battle.GetOutcome() == 1 && defender.GuildID == guildID:
		return attacker, defender
	case battle.GetOutcome() == 2 && attacker.GuildID == guildID:
		return defender, attacker
	}
	return warSide{}, warSide{}
}

// bountyGrievance 在 battles 里找本帮与 targetID 的过节:beatUs = 他赢过本帮,beatViewer = 那几局里 playerID 也在场(受害者本人)。
func bountyGrievance(battles []*pb.GuildWarBattleRecord, guildID, targetID, playerID uint64) (beatUs, beatViewer bool) {
	for _, battle := range battles {
		winner, loser := lostBattleSides(battle, guildID)
		if slices.Contains(winner.IDs, targetID) {
			beatUs = true
			beatViewer = beatViewer || slices.Contains(loser.IDs, playerID)
		}
	}
	return beatUs, beatViewer
}

// warEnemy 是仇敌录里的一条:赢过本帮的一局里,赢方的首人和输方的首人。
type warEnemy struct {
	Battle     *pb.GuildWarBattleRecord
	PlayerID   uint64
	PlayerName string
	GuildID    uint64 // 那一局他代表的帮
	VictimID   uint64 // 本帮没有真人在场(守旗阵被踢)时为 0
	VictimName string
}

// recentEnemies 从对局(新的在前)里列出仇敌录,每名敌人只留最近的一局。
func recentEnemies(battles []*pb.GuildWarBattleRecord, guildID uint64) []warEnemy {
	var enemies []warEnemy
	for _, battle := range battles {
		winner, loser := lostBattleSides(battle, guildID)
		enemyID, enemyName := winner.first()
		if enemyID == 0 || winner.GuildID == 0 || slices.ContainsFunc(enemies, func(e warEnemy) bool { return e.PlayerID == enemyID }) {
			continue
		}
		victimID, victimName := loser.first()
		enemies = append(enemies, warEnemy{
			Battle: battle, PlayerID: enemyID, PlayerName: enemyName, GuildID: winner.GuildID, VictimID: victimID, VictimName: victimName,
		})
	}
	return enemies
}

// friendLookupTimeout 是问一次好友服的期限。
const friendLookupTimeout = time.Second

// areFriends 问好友服两人此刻是不是好友。没接好友服、问不到都是错误:当成「不是好友」,好友之间就能互挂追杀令对刷赏金。
func (l *GuildLogic) areFriends(ctx context.Context, a, b uint64) (bool, error) {
	if l.war.Friends == nil {
		return false, errors.New("friend service is not configured")
	}
	lookup, cancel := context.WithTimeout(ctx, friendLookupTimeout)
	defer cancel()
	resp, err := l.war.Friends.BatchCheckSocialRelations(lookup, &friendpb.BatchCheckSocialRelationsRequest{
		SideAPlayerIds: []uint64{a}, SideBPlayerIds: []uint64{b},
	})
	if err != nil {
		return false, err
	}
	if tipID := resp.GetErrorMessage().GetId(); tipID != 0 {
		return false, fmt.Errorf("friend service answered tip %d", tipID)
	}
	return resp.GetAllAreFriends(), nil
}

// ── 收益递减按人数 ────────────────────────────────────────────

// inFrozenOrder 把 players 排成开战时冻结的次序,发起人 / 被点的人在前;不在冻结名单里的留在后面。
// 结果事件里的名单按角色号升序,直接取第一个会认错首人:连胜悬赏、破旗首功和追杀令都只看首人。
func inFrozenOrder(players, frozen []uint64) []uint64 {
	position := func(id uint64) int {
		if i := slices.Index(frozen, id); i >= 0 {
			return i
		}
		return len(frozen)
	}
	ordered := slices.Clone(players)
	slices.SortStableFunc(ordered, func(a, b uint64) int { return cmp.Compare(position(a), position(b)) })
	return ordered
}

// mostRepeatedPairing 在近期对局里数这一局每一对对手交过几次手(谁攻谁守都算),取最多的那一对。
// 不是「有任意两人打过就算一场」:那样五人队每一局都会撞上别人打过的,一起玩的人越多越拿不到收益。
func mostRepeatedPairing(battles []*pb.GuildWarBattleRecord, attackers, defenders []uint64) uint32 {
	var most uint32
	met := make(map[[2]uint64]uint32)
	for _, battle := range battles {
		var sum warBattleSummary
		if json.Unmarshal(battle.GetSummaryPayload(), &sum) != nil {
			continue
		}
		for _, a := range attackers {
			for _, d := range defenders {
				if (slices.Contains(sum.AttackerIDs, a) && slices.Contains(sum.DefenderIDs, d)) ||
					(slices.Contains(sum.AttackerIDs, d) && slices.Contains(sum.DefenderIDs, a)) {
					met[[2]uint64{a, d}]++
					most = max(most, met[[2]uint64{a, d}])
				}
			}
		}
	}
	return most
}

// mostSiegesByOneAttacker 在近期打同一座守旗阵的对局里数这一局每名攻方上过几场,取最多的那个人。
func mostSiegesByOneAttacker(sieges []*pb.GuildWarBattleRecord, attackers []uint64) uint32 {
	var most uint32
	fought := make(map[uint64]uint32)
	for _, siege := range sieges {
		var sum warBattleSummary
		if json.Unmarshal(siege.GetSummaryPayload(), &sum) != nil {
			continue
		}
		for _, a := range attackers {
			if slices.Contains(sum.AttackerIDs, a) {
				fought[a]++
				most = max(most, fought[a])
			}
		}
	}
	return most
}

// ── 一批玩家的事实 ────────────────────────────────────────────

// playerTeams 一次读一批玩家各自的队伍,没组队的不在结果里。读不到是错误:当成没组队,就会把一整队人拆开打。
func (l *GuildLogic) playerTeams(ctx context.Context, playerIDs []uint64) (map[uint64]*matchpb.PlayerTeam, error) {
	if len(playerIDs) == 0 {
		return nil, nil
	}
	if l.war.Match == nil {
		return nil, errors.New("match service is not configured")
	}
	lookup, cancel := context.WithTimeout(ctx, l.war.MatchBudget)
	defer cancel()
	resp, err := l.war.Match.ReadPlayerTeams(lookup, &matchpb.ReadPlayerTeamsRequest{PlayerIds: playerIDs})
	if err != nil {
		return nil, fmt.Errorf("read teams of %d players: %w", len(playerIDs), err)
	}
	if resp.GetReject() != matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_NONE {
		return nil, fmt.Errorf("read teams of %d players: match answered %s", len(playerIDs), resp.GetReject())
	}
	return resp.GetTeams(), nil
}

// withTeammates 是 playerIDs 与他们全部队友,去重升序。
func withTeammates(playerIDs []uint64, teams map[uint64]*matchpb.PlayerTeam) []uint64 {
	everyone := slices.Clone(playerIDs)
	for _, team := range teams {
		everyone = append(everyone, team.GetMemberIds()...)
	}
	slices.Sort(everyone)
	return slices.Compact(everyone)
}

// loadWarPlayers 一次读齐一批玩家的参战事实。等级读不到只记成 warLevelUnread,由各处按自己的用途处理;别的读不到都报错。
func (l *GuildLogic) loadWarPlayers(ctx context.Context, zoneID uint32, playerIDs []uint64) (map[uint64]warPlayer, error) {
	guilds, err := l.repo.GuildsOfPlayers(ctx, playerIDs)
	if err != nil {
		return nil, err
	}
	stances, err := l.war.Repo.PlayerWarStances(ctx, playerIDs)
	if err != nil {
		return nil, fmt.Errorf("read stances of %d players: %w", len(playerIDs), err)
	}
	scenes, err := l.playerScenesOf(ctx, zoneID, playerIDs...)
	if err != nil {
		return nil, err
	}
	battles, err := l.battleLocksOf(ctx, playerIDs...)
	if err != nil {
		return nil, err
	}
	levels := l.warLevelsOf(ctx, playerIDs)
	players := make(map[uint64]warPlayer, len(playerIDs))
	for _, id := range playerIDs {
		players[id] = l.newWarPlayer(zoneID, guilds[id], stances[id], scenes[id], battles[id], levels[id])
	}
	return players, nil
}

const (
	// warLevelLookupTimeout 是一次等级批量读的期限。
	warLevelLookupTimeout = time.Second
	// 到过门槛的人在本进程里记多久、最多记多少个。等级只升不降,会让记录过时的只有回档,所以不永久记。
	warLevelCacheTTL   = time.Hour
	warLevelCacheLimit = 100_000
)

func newReachedLevelCache() *collection.Cache {
	cache, err := collection.NewCache(warLevelCacheTTL, collection.WithName("guild_war_reached_levels"), collection.WithLimit(warLevelCacheLimit))
	if err != nil { // 只有常量写错才会失败
		panic(fmt.Errorf("guild: create reached level cache: %w", err))
	}
	return cache
}

// warLevelsOf 一次读一批玩家的等级够不够参战门槛(GuildWarRule.min_level)。等级取自 data_service 的展示资料,
// 也就是最近一次落盘的等级;升级当场就会落盘。
//
// 读失败、回包里没有他,都是 warLevelUnread,不按 0 级判:开局与发追杀令回「服务繁忙」,面板只把按钮置灰。
// 到过门槛的人记在本进程里不再问:野外每个人每隔几秒就来问一次附近的人,而他们绝大多数早过了门槛。
func (l *GuildLogic) warLevelsOf(ctx context.Context, playerIDs []uint64) map[uint64]warLevel {
	minLevel := war.DefaultMinLevel
	if configured := l.warRule().GetMinLevel(); configured > 0 {
		minLevel = configured
	}
	cacheKey := func(id uint64) string { return fmt.Sprintf("%d:%d", minLevel, id) } // 门槛随配表热更,旧门槛的记录不算数
	levels := make(map[uint64]warLevel, len(playerIDs))
	var asked []uint64
	for _, id := range playerIDs {
		if _, reached := l.war.reachedLevels.Get(cacheKey(id)); reached {
			levels[id] = warLevelReached
		} else {
			asked = append(asked, id)
		}
	}
	if len(asked) == 0 {
		return levels
	}
	if l.war.Display == nil {
		logx.WithContext(ctx).Error("[GuildWar] player levels cannot be read: data_service client is not configured")
		return levels
	}
	lookup, cancel := context.WithTimeout(ctx, warLevelLookupTimeout)
	defer cancel()
	resp, err := l.war.Display.BatchGetPlayerDisplay(lookup, &dspb.BatchGetPlayerDisplayRequest{PlayerIds: asked})
	if err != nil {
		logx.WithContext(ctx).Errorf("[GuildWar] read levels of %d players failed: %v", len(asked), err)
		return levels
	}
	for _, id := range asked {
		display := resp.GetPlayers()[id]
		switch {
		case display == nil: // 没读到,留成 warLevelUnread
		case display.GetLevel() < minLevel:
			levels[id] = warLevelTooLow
		default:
			levels[id] = warLevelReached
			l.war.reachedLevels.Set(cacheKey(id), struct{}{})
		}
	}
	return levels
}
