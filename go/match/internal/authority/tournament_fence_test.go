package authority

// 群仙问道赛与角色护栏、注销(docs/design/account-deletion.md §6.2)的用例。头一个只看源码,直接跑;
// 其余带真库,要 MATCH_IT_TIDB,没设则跳过。

import (
	"context"
	"database/sql"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"
	rfpb "proto/role_fence"
	"shared/rolefence"
	"shared/rolefence/fencetest"
)

// 玩家的每笔写入开了事务,第一步就得锁本人的护栏副本。漏了锁或锁晚了,注销清完他的数据以后仍可能又落下一行。
// 新加的入口漏了会在这里点名;确实只读的登记到 readOnly。
func TestTournamentPlayerWritesLockTheFenceFirst(t *testing.T) {
	readOnly := []string{"LoadTournamentOverview", "ListTournamentStandings", "LoadTournamentPredictionBoard"}
	file, err := parser.ParseFile(token.NewFileSet(), "tournament.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	named := func(expr ast.Expr, names ...string) bool {
		id, ok := expr.(*ast.Ident)
		return ok && slices.Contains(names, id.Name)
	}
	checked := 0
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || slices.Contains(readOnly, fn.Name.Name) || !slices.ContainsFunc(fn.Type.Params.List, func(p *ast.Field) bool {
			return slices.ContainsFunc(p.Names, func(id *ast.Ident) bool { return named(id, "playerID", "captainID", "actorID") })
		}) {
			continue
		}
		first := "" // 头一个用到事务(或绕开事务直接写)的调用
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || first != "" {
				return true
			}
			name, usesTx := "", slices.ContainsFunc(call.Args, func(arg ast.Expr) bool { return named(arg, "tx") })
			switch f := call.Fun.(type) {
			case *ast.Ident:
				name = f.Name
			case *ast.SelectorExpr:
				name, usesTx = f.Sel.Name, usesTx || named(f.X, "tx")
			}
			if (usesTx && name != "Rollback") || name == "ExecContext" {
				first = name
			}
			return true
		})
		if first == "" {
			continue
		}
		checked++
		require.Contains(t, []string{"lockActor", "captureChallengeOriginals"}, first, "%s 没有先锁本人的护栏副本", fn.Name.Name)
	}
	require.GreaterOrEqual(t, checked, 13, "参数改了名,写入口就逃过了这条检查")
}

// tournamentFenceActor 给 player 写一份护栏副本,返回带他原身份的请求 ctx。
func tournamentFenceActor(t *testing.T, s *Store, player uint64) context.Context {
	t.Helper()
	ctx, account := context.Background(), fmt.Sprintf("tournament-%d", player)
	fencetest.Seed(t, ctx, s.DB, player, account, 1)
	return nativeRoleActor(t, ctx, player, account, 1)
}

// 发邀要在对方名下写一行:对方不存在或已注销就拒,不留行。一个人同时至多 tournamentPendingInviteCap 张待应答邀请,
// 过期的不算,本队重发不占新名额。发邀的人自己注销以后也写不进去。
func TestTournamentTiDBInviteChecksTheInviteeAndTheCap(t *testing.T) {
	s := nativeRoleStore(t)
	const captain, rival, invitee, removed, missing = uint64(9401), uint64(9402), uint64(9403), uint64(9404), uint64(9405)
	ctx, rivalCtx := tournamentFenceActor(t, s, captain), tournamentFenceActor(t, s, rival)
	tournamentFenceActor(t, s, invitee)
	tournamentFenceActor(t, s, removed)
	fencetest.Update(t, ctx, s.DB, removed, "", 2, 0)
	_, err := s.CreateTournamentSquad(ctx, captain, "队长", 1, "邀请甲队", 1, 941)
	require.NoError(t, err)
	_, err = s.CreateTournamentSquad(rivalCtx, rival, "队长", 1, "邀请乙队", 1, 942)
	require.NoError(t, err)

	for _, player := range []uint64{removed, missing} {
		_, err = s.InviteTournamentMember(ctx, captain, player, "")
		require.ErrorIs(t, err, ErrTournamentInviteeNotFound)
		require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_invite WHERE invitee_player_id=?", player))
	}

	seasonID := tournamentTestSeason(t, s, captain).GetSeasonId()
	inviteFrom := func(squadID, expiresMs uint64) {
		insertPendingFixture(t, s, "match_tournament_invite", &pb.MatchTournamentInviteRecord{
			SquadId: squadID, InviteePlayerId: invitee, SeasonId: seasonID, InviterPlayerId: 1, State: 1, CreatedMs: 1, ExpiresMs: expiresMs})
	}
	inviteFrom(8000, 1)
	for i := uint64(1); i < tournamentPendingInviteCap; i++ {
		inviteFrom(8000+i, math.MaxInt64)
	}
	for range 2 {
		_, err = s.InviteTournamentMember(ctx, captain, invitee, "")
		require.NoError(t, err, "连本队这张正好到上限;本队重发是同一张")
	}
	_, err = s.InviteTournamentMember(rivalCtx, rival, invitee, "")
	require.ErrorIs(t, err, ErrTournamentInviteLimit)

	fencetest.Update(t, ctx, s.DB, captain, "", 2, 0)
	_, _, err = s.LeaveTournamentSquad(ctx, captain, 0)
	require.ErrorIs(t, err, ErrOriginalPlayer)
}

// purgeTournamentTestPlayer 走注销收尾里锦标赛的两步(RoleFencePurge 还清别的表),一批一个事务,清完为止。
// 和真的收尾一样,每一批先把墓碑合并进护栏副本。
func purgeTournamentTestPlayer(s *Store, player uint64) error {
	batch := func() (bool, error) {
		ctx := context.Background()
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		if _, err = rolefence.Apply(ctx, tx, &rfpb.RoleFenceState{PlayerId: player, OwnerRevision: 1, Version: 1, HomeZone: 1}); err != nil {
			return false, err
		}
		more, err := purgeTournamentSeasonsTx(ctx, tx, player)
		if err == nil && !more {
			more, err = purgeTournamentTx(ctx, tx, player)
		}
		if err != nil {
			return false, err
		}
		return more, tx.Commit()
	}
	for {
		if more, err := batch(); err != nil || !more {
			return err
		}
	}
}

// 注销交接:草稿队按退队处理,腾出名额,走光了就解散、放出队名;已报名的队名单不动,走的是队长就把队长交给还在的队友。
// 之前两种队都只清名字:草稿队留着一个不在的人占名额,队长注销的队再没人能报名、按开始。
func TestTournamentTiDBPurgeHandsTheSquadOver(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	squadRow := func(squadID uint64) *pb.MatchTournamentSquadRecord {
		squad, err := scanTournamentSquad(s.DB.QueryRowContext(ctx, "SELECT "+tournamentSquadCols+" FROM match_tournament_squad WHERE squad_id=?", squadID))
		require.NoError(t, err)
		return squad
	}

	_, err := s.CreateTournamentSquad(ctx, 9510, "队长", 1, "交接草稿队", 1, 951)
	require.NoError(t, err)
	joinTournamentTestSquad(t, s, 951, 9510, 9511)
	require.NoError(t, purgeTournamentTestPlayer(s, 9510))
	require.Equal(t, uint64(9511), squadRow(951).GetCaptainPlayerId())
	require.Equal(t, uint32(1), squadRow(951).GetMemberCount())
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_member WHERE player_id=9510"))
	require.NoError(t, purgeTournamentTestPlayer(s, 9511))
	require.Equal(t, uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_DISBANDED), squadRow(951).GetState())
	_, err = s.CreateTournamentSquad(ctx, 9512, "队长", 1, "交接草稿队", 1, 952)
	require.NoError(t, err, "解散的队把队名放出来了")

	registerTournamentTestSquad(t, s, 953, 9530)
	// 9532 入队时没查到名字。还在不在看的是护栏副本,不是名字空不空,不然队长就交给了同样没有名字的 9531。
	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_member SET player_name='' WHERE player_id=9532")
	require.NoError(t, err)
	require.NoError(t, purgeTournamentTestPlayer(s, 9531))
	require.NoError(t, purgeTournamentTestPlayer(s, 9530))
	require.Equal(t, uint64(9532), squadRow(953).GetCaptainPlayerId(), "9531 排在前面但也注销了,交给还在的 9532")
	require.Equal(t, uint32(3), squadRow(953).GetMemberCount(), "报名以后名单锁定")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_member WHERE player_id=9530 AND player_name='' AND role=?",
		uint32(pb.TournamentMemberRole_TOURNAMENT_MEMBER_ROLE_STARTER)))
	_, err = s.UpdateTournamentSquadEmblem(ctx, 9532, 2)
	require.NoError(t, err, "接任的人能行使队长的权")
}

// 注销清理与切阶段、超时裁决、淘汰赛战果同一个锁序,都先锁赛季。它等赛季行的时候手里不能有对局行,不然两边互等成死锁。
func TestTournamentTiDBPurgeTakesTheSeasonBeforeMatches(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const mvp = uint64(9550)
	final, season, _ := tournamentTestFinal(t, s, 954, mvp, 9_950_000)
	_, err := s.DB.ExecContext(ctx, "UPDATE match_tournament_match SET mvp_player_id=?,mvp_player_name='队长' WHERE match_id=?", mvp, final.GetMatchId())
	require.NoError(t, err)
	// 成员行上的名字先清掉,分批清赛季的那一步(purgeTournamentSeasonsTx)就没有事做,等赛季行的是要改对局行的这一步(purgeTournamentTx)。
	_, err = s.DB.ExecContext(ctx, "UPDATE match_tournament_member SET player_name='' WHERE player_id=?", mvp)
	require.NoError(t, err)

	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = scanTournamentSeason(tx.QueryRowContext(ctx, "SELECT "+tournamentSeasonCols+" FROM match_tournament_season WHERE season_id=? FOR UPDATE", season.GetSeasonId()))
	require.NoError(t, err)
	purged := make(chan error, 1)
	go func() { purged <- purgeTournamentTestPlayer(s, mvp) }()
	select {
	case err = <-purged:
		t.Fatalf("赛季行还锁着,清理就过去了: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	_, err = queryTournamentMatchTx(ctx, tx, "SELECT "+tournamentMatchCols+" FROM match_tournament_match WHERE match_id=? FOR UPDATE", final.GetMatchId())
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, <-purged)
	require.Empty(t, tournamentTestMatch(t, s, final.GetMatchId()).GetMvpPlayerName())
}

// 战果要写本场 MVP 的名字,这名玩家正好在注销:清理先清了成员行、还没提交,战果就等它,读到空名字,写成 #编号。
// 不等的话读到的是旧名字,而清理看不见这条没提交的 MVP,已注销的人的名字就留在对局上了。
// MVP 用第三队的人:热身打到一半退队、进了别的队就是这样,两边锁的战队不同,只在成员行上碰头。
func TestTournamentTiDBResultWaitsForTheMvpsPurge(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const mvp, battleID = uint64(9570), uint64(77_101)
	spec := readyTournamentTestQualifier(t, s, 956, 9560, 9_960_000)
	require.NotContains(t, []uint64{spec.SquadAId, spec.SquadBId}, uint64(958), "9570 是 958 队的队长,这支队没配上")
	require.True(t, bindTournamentTestLaunch(t, s, spec.MatchID, spec.GameIndex, spec.ReadyMs, battleID))

	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	more, err := purgeTournamentSeasonsTx(ctx, tx, mvp)
	require.NoError(t, err)
	require.True(t, more)
	applied := make(chan error, 1)
	go func() {
		_, err := s.ApplyTournamentBattleResult(ctx, &kafkapb.BattleResultEvent{BattleId: battleID, Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN,
			Settlements: []*battlepb.BattleSettlementData{{PlayerId: mvp, TotalDamageDealt: 1000}}}, 0)
		applied <- err
	}()
	select {
	case err = <-applied:
		t.Fatalf("清理还没提交,战果就写完了: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, tx.Commit())
	require.NoError(t, <-applied)
	require.Equal(t, fmt.Sprintf("#%d", mvp), tournamentTestMatch(t, s, spec.MatchID).GetMvpPlayerName())
}

// 赛季中途注销的人还留在名册上,结算不能再给他发名次奖:没有人能领,他的收尾已经做完,那一行就一直留在库里。队友照发。
func TestTournamentTiDBSettlementSkipsRemovedMembers(t *testing.T) {
	s := testStore(t)
	const removed = uint64(9581)
	_, season, ids := tournamentTestFinal(t, s, 960, 9580, 9_970_000)
	require.NoError(t, purgeTournamentTestPlayer(s, removed))
	require.NoError(t, s.AdvanceTournamentSeason(context.Background(), season.GetSettleStartMs(), ids))
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, tournamentTestSeason(t, s, 9580).GetStage())
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_reward WHERE player_id=?", removed))
	require.Equal(t, 5, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_reward"), "两队六人,其余五人照发")
}

// 结算发助威礼、竞猜礼时,那个人正好在注销:收尾删了他的助威行、竞猜者行,还没提交。结算要等它,看到行没了就不发。
// 不等的话,照着它已经删掉的行又写进一条奖励,而收尾删奖励时还看不见这一条,就一直留在库里。
func TestTournamentTiDBSettlementWaitsForSpectatorPurges(t *testing.T) {
	s := testStore(t)
	setTournamentTestBatches(t, tournamentSweepBatchSize) // 要等两次收尾,只放宽一拍的时间预算
	ctx := context.Background()
	const cheerer, predictor, stays = uint64(9601), uint64(9602), uint64(9603)
	final, season, ids := tournamentTestFinal(t, s, 970, 9610, 9_980_000)
	for _, player := range []uint64{cheerer, stays} {
		insertPendingFixture(t, s, "match_tournament_cheer", &pb.MatchTournamentCheerRecord{SeasonId: season.GetSeasonId(), PlayerId: player, SquadId: final.GetSquadAId()})
	}
	for _, player := range []uint64{predictor, stays} {
		insertPendingFixture(t, s, "match_tournament_predictor", &pb.MatchTournamentPredictorRecord{SeasonId: season.GetSeasonId(), PlayerId: player, HitCount: s.TournamentCatalog().Rule().GetPredictionRewardMinHits()})
	}

	var purges []*sql.Tx // 结算先发助威礼、再发竞猜礼,依次在这两笔收尾上等
	for _, player := range []uint64{cheerer, predictor} {
		tx, err := s.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		more, err := purgeTournamentTx(ctx, tx, player)
		require.NoError(t, err)
		require.False(t, more)
		purges = append(purges, tx)
	}
	settled := make(chan error, 1)
	go func() { settled <- s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids) }()
	for _, purge := range purges {
		select {
		case err := <-settled:
			t.Fatalf("收尾还没提交,结算就做完了: %v", err)
		case <-time.After(500 * time.Millisecond):
		}
		require.NoError(t, purge.Commit())
	}
	require.NoError(t, <-settled)
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_reward WHERE player_id IN(?,?)", cheerer, predictor))
	require.Equal(t, 2, countRows(t, s, "SELECT COUNT(*) FROM match_tournament_reward WHERE player_id=?", stays), "没注销的人两份都有")
}
