package clientplayerloginlogic

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"login/internal/svc"
	base "proto/common/base"
	db "proto/common/database"
	loginpb "proto/login"
	"shared/accountdirectory"
	"shared/generated/pb/table"
)

func TestRemovedAppearanceCannotEnterOrAppearInResponse(t *testing.T) {
	for _, removedID := range []string{
		"04_mountain_guardian_boy",
		"06_thunder_caster_boy",
		"08_alchemy_prodigy_boy",
		"17_ghost_script_calligrapher_boy",
	} {
		t.Run(removedID, func(t *testing.T) {
			roles := []*base.AccountSimplePlayer{
				{PlayerId: identityPlayerID, Name: "removed", AppearanceId: removedID},
				{PlayerId: 7002, Name: "legacy", AppearanceId: ""},
				{PlayerId: 7003, Name: "other", AppearanceId: "00_reference_topright_boy"},
			}
			h := newEnterWiringHarness(t, roles, nil)
			resp, err := h.l.EnterGame(&loginpb.EnterGameRequest{PlayerId: identityPlayerID})
			require.NoError(t, err)
			require.Equal(t, uint32(table.LoginError_kLoginEnterGameGuid), resp.GetErrorMessage().GetId())
			require.EqualValues(t, 0, h.locator.setSessionCalls.Load())
			require.EqualValues(t, 0, h.locator.reconnectCalls.Load())
			projected := buildRoleList(context.Background(), nil, true, roles)
			require.Len(t, projected, 2)
			require.Equal(t, uint64(7002), projected[0].GetPlayer().GetPlayerId())
			require.Equal(t, uint64(7003), projected[1].GetPlayer().GetPlayerId())
			createResp := &loginpb.CreatePlayerResponse{}
			appendRoleList(createResp, &db.UserAccounts{SimplePlayers: &base.AccountSimplePlayerList{Players: roles}})
			require.Len(t, createResp.GetPlayers(), 2)
			require.Len(t, roles, 3)
		})
	}
}

// 下面是「按副本拒绝之前先向存档对账」的用例(removed_appearance_recheck.go)。

const (
	removedAppearanceForTest = "04_mountain_guardian_boy"
	currentAppearanceForTest = "00_reference_topright_boy"
)

// roleAppearanceProjection 是 data_service 外观投影的替身:committed 是存档里已提交的外观,
// 投影把目录替身里的副本改成它,与真实实现一样只认存档、不认调用方带来的值。
type roleAppearanceProjection struct {
	directory *testDirectory
	committed map[uint64]string
	err       error
	calls     []uint64
}

func (p *roleAppearanceProjection) ProjectRoleAppearance(_ context.Context, player uint64, _ string) (bool, error) {
	p.calls = append(p.calls, player)
	if p.err != nil {
		return false, p.err
	}
	committed := p.committed[player]
	p.directory.mu.Lock()
	defer p.directory.mu.Unlock()
	owned := p.directory.owners[player]
	if owned == nil || committed == "" || owned.Role.AppearanceId == committed {
		return false, nil
	}
	owned.Role.AppearanceId = committed
	return true, nil
}

// EnterGame:副本停在删除名单里的旧外观上、存档里是现役外观时,对账之后放行;存档里也是删除名单里的外观才拒绝;
// 对不上账按目录故障拒绝这一次,不说成「没有这名角色」;别人账号的角色不替它对账。
func TestEnterGameRechecksRemovedAppearanceCopyAgainstTheSave(t *testing.T) {
	staleRole := func() []*base.AccountSimplePlayer {
		return []*base.AccountSimplePlayer{{PlayerId: identityPlayerID, ClassId: 3, Name: "云中君", AppearanceId: removedAppearanceForTest}}
	}
	newHarness := func(t *testing.T, committed string) (*enterWiringHarness, *roleAppearanceProjection) {
		h := newEnterWiringHarness(t, staleRole(), nil)
		projection := &roleAppearanceProjection{
			directory: fixtureDirectory(t, h.rdb),
			committed: map[uint64]string{identityPlayerID: committed},
		}
		h.l.svcCtx.RoleAppearances = projection
		return h, projection
	}

	t.Run("stale copy is corrected and the role enters", func(t *testing.T) {
		h, projection := newHarness(t, currentAppearanceForTest)
		h.runEnterGame(t)
		require.Equal(t, []uint64{identityPlayerID}, projection.calls)
		require.NotZero(t, h.locator.setSessionCalls.Load())
		owned, err := fixtureDirectory(t, h.rdb).Lookup(context.Background(), identityPlayerID)
		require.NoError(t, err)
		require.Equal(t, currentAppearanceForTest, owned.GetRole().GetAppearanceId())
	})

	t.Run("save also holds the removed appearance", func(t *testing.T) {
		h, projection := newHarness(t, removedAppearanceForTest)
		resp, err := h.l.EnterGame(&loginpb.EnterGameRequest{PlayerId: identityPlayerID})
		require.NoError(t, err)
		require.Equal(t, uint32(table.LoginError_kLoginEnterGameGuid), resp.GetErrorMessage().GetId())
		require.Equal(t, []uint64{identityPlayerID}, projection.calls)
		require.EqualValues(t, 0, h.locator.setSessionCalls.Load())
	})

	t.Run("recheck failure refuses this attempt as a directory fault", func(t *testing.T) {
		h, projection := newHarness(t, currentAppearanceForTest)
		projection.err = accountdirectory.ErrUnavailable
		resp, err := h.l.EnterGame(&loginpb.EnterGameRequest{PlayerId: identityPlayerID})
		require.NoError(t, err)
		require.Equal(t, uint32(table.LoginError_kLoginAccountDataLoadFailed), resp.GetErrorMessage().GetId())
		require.EqualValues(t, 0, h.locator.setSessionCalls.Load())
	})

	t.Run("a role of another account is not rechecked", func(t *testing.T) {
		h, projection := newHarness(t, currentAppearanceForTest)
		fixtureDirectory(t, h.rdb).seed("acct-someone-else", staleRole()...)
		resp, err := h.l.EnterGame(&loginpb.EnterGameRequest{PlayerId: identityPlayerID})
		require.NoError(t, err)
		require.Equal(t, uint32(table.LoginError_kLoginEnterGameGuid), resp.GetErrorMessage().GetId())
		require.Empty(t, projection.calls)
	})
}

// Login 的角色列表:有角色的副本落在删除名单里才对账;副本被改正后列表里重新出现这名角色;
// 对账或重读没成时列表照旧(那名角色这一次不列出),登录不受影响。
func TestRoleListRechecksRemovedAppearanceCopies(t *testing.T) {
	const account = "acct-role-list-recheck"
	const staleID, otherID = uint64(8101), uint64(8102)
	seeded := func(t *testing.T) (*testDirectory, []*base.AccountSimplePlayer) {
		t.Helper()
		d := newTestDirectory()
		d.seed(account,
			&base.AccountSimplePlayer{PlayerId: staleID, Name: "stale", AppearanceId: removedAppearanceForTest},
			&base.AccountSimplePlayer{PlayerId: otherID, Name: "other", AppearanceId: currentAppearanceForTest})
		players, err := d.Read(context.Background(), account, false)
		require.NoError(t, err)
		return d, players.GetPlayers()
	}
	listedIDs := func(players []*base.AccountSimplePlayer) []uint64 {
		ids := []uint64{}
		for _, w := range buildRoleList(context.Background(), nil, true, players) {
			ids = append(ids, w.GetPlayer().GetPlayerId())
		}
		return ids
	}

	t.Run("stale copy is corrected and the role is listed again", func(t *testing.T) {
		d, players := seeded(t)
		projection := &roleAppearanceProjection{directory: d, committed: map[uint64]string{staleID: currentAppearanceForTest}}
		sc := &svc.ServiceContext{AccountDirectory: d, RoleAppearances: projection}
		got := rolesAfterRemovedAppearanceRecheck(context.Background(), sc, account, players)
		require.Equal(t, []uint64{staleID}, projection.calls)
		require.Equal(t, []uint64{staleID, otherID}, listedIDs(got))
		require.Equal(t, currentAppearanceForTest, got[0].GetAppearanceId())
	})

	t.Run("save also holds the removed appearance", func(t *testing.T) {
		d, players := seeded(t)
		projection := &roleAppearanceProjection{directory: d, committed: map[uint64]string{staleID: removedAppearanceForTest}}
		sc := &svc.ServiceContext{AccountDirectory: d, RoleAppearances: projection}
		got := rolesAfterRemovedAppearanceRecheck(context.Background(), sc, account, players)
		require.Equal(t, []uint64{staleID}, projection.calls)
		require.Equal(t, []uint64{otherID}, listedIDs(got))
	})

	t.Run("recheck failure keeps the list as it was", func(t *testing.T) {
		d, players := seeded(t)
		projection := &roleAppearanceProjection{directory: d, err: accountdirectory.ErrUnavailable}
		sc := &svc.ServiceContext{AccountDirectory: d, RoleAppearances: projection}
		got := rolesAfterRemovedAppearanceRecheck(context.Background(), sc, account, players)
		require.Equal(t, []uint64{otherID}, listedIDs(got))
	})

	t.Run("reread failure keeps the list as it was", func(t *testing.T) {
		d, players := seeded(t)
		projection := &roleAppearanceProjection{directory: d, committed: map[uint64]string{staleID: currentAppearanceForTest}}
		d.readErr = errors.New("directory read is down")
		sc := &svc.ServiceContext{AccountDirectory: d, RoleAppearances: projection}
		got := rolesAfterRemovedAppearanceRecheck(context.Background(), sc, account, players)
		require.Equal(t, []uint64{staleID}, projection.calls)
		require.Equal(t, []uint64{otherID}, listedIDs(got))
	})

	t.Run("no removed copy means no call at all", func(t *testing.T) {
		d := newTestDirectory()
		d.seed(account, &base.AccountSimplePlayer{PlayerId: otherID, Name: "other", AppearanceId: currentAppearanceForTest})
		players, err := d.Read(context.Background(), account, false)
		require.NoError(t, err)
		projection := &roleAppearanceProjection{directory: d}
		sc := &svc.ServiceContext{AccountDirectory: d, RoleAppearances: projection}
		got := rolesAfterRemovedAppearanceRecheck(context.Background(), sc, account, players.GetPlayers())
		require.Empty(t, projection.calls)
		require.Equal(t, []uint64{otherID}, listedIDs(got))
	})

	t.Run("without a projector the copy decides", func(t *testing.T) {
		d, players := seeded(t)
		got := rolesAfterRemovedAppearanceRecheck(context.Background(), &svc.ServiceContext{AccountDirectory: d}, account, players)
		require.Equal(t, []uint64{otherID}, listedIDs(got))
	})
}
