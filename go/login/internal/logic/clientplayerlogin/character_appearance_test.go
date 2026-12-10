package clientplayerloginlogic

import (
	"testing"

	"login/internal/logic/pkg/homezone"
	pbbase "proto/common/base"
	loginpb "proto/login"
	"shared/generated/pb/table"
	gametable "shared/generated/table"
)

func TestCharacterAppearanceRejectsRemovedAndMalformedIDs(t *testing.T) {
	for _, id := range []string{
		"", "00_reference_topright_boy", "01_ice_sword_girl",
	} {
		if !validCharacterAppearance(id) {
			t.Fatalf("初始可选建角身份被拒绝: %q", id)
		}
	}
	nonStarterUnlockable := []string{
		"02_fire_talisman_boy", "03_lotus_healer_girl", "05_celestial_musician_girl",
		"09_bamboo_archer_girl", "10_crimson_spear_girl", "15_water_dragon_scholar_boy",
	}
	for _, id := range nonStarterUnlockable {
		if validCharacterAppearance(id) {
			t.Fatalf("需游戏内解锁的非初始身份不应允许新建角色: %q", id)
		}
		if !retiredCharacterAppearance(id) {
			t.Fatalf("非初始现役身份应允许已提交建角的精确丢响应重试: %q", id)
		}
	}
	for _, id := range []string{
		"04_mountain_guardian_boy", "06_thunder_caster_boy", "08_alchemy_prodigy_boy", "17_ghost_script_calligrapher_boy",
		"07_moon_shadow_assassin_girl", "14_short_hair_snow_summoner_girl", "20_star_formation_master_girl",
		"11_removed", "04", "05_celestial_musician_girl/../other", " 05_celestial_musician_girl",
	} {
		if validCharacterAppearance(id) {
			t.Fatalf("非法或删除身份被放行: %q", id)
		}
	}
	for _, removed := range []string{
		"04_mountain_guardian_boy", "06_thunder_caster_boy",
		"08_alchemy_prodigy_boy", "17_ghost_script_calligrapher_boy",
	} {
		if retiredCharacterAppearance(removed) {
			t.Fatalf("彻底删除的外观不能通过退役角色重试入口恢复: %q", removed)
		}
	}
}

func TestRetiredAppearanceOnlyReturnsExistingExactRetry(t *testing.T) {
	for _, id := range []string{
		"02_fire_talisman_boy", "05_celestial_musician_girl",
		"07_moon_shadow_assassin_girl", "14_short_hair_snow_summoner_girl", "20_star_formation_master_girl",
	} {
		t.Run(id, func(t *testing.T) {
			fake := &fakeRegisterClient{}
			h := newCreatePlayerHarnessWithNames(t, homezone.New(fake, 0, 0, 0), fake)
			// 将发号器设为不可用，证明拒绝与兼容重试都能在发号前完成。
			h.l.svcCtx.PlayerIDMinter = nil
			directory := fixtureDirectory(t, h.rdb)
			role := &pbbase.AccountSimplePlayer{PlayerId: 42, Gender: 2, Name: "OldHero", AppearanceId: id, ZoneId: 3}
			directory.seed("other-account", role)

			assertRejected := func(name string, gender uint32) {
				t.Helper()
				response, err := h.l.CreatePlayer(&loginpb.CreatePlayerRequest{Name: name, Gender: gender, AppearanceId: id})
				if err != nil || response.GetErrorMessage().GetId() != uint32(table.LoginError_kLoginUnknownError) || len(response.GetPlayers()) != 0 {
					t.Fatalf("退役外观的新建或错配未拒绝: %v %v", response, err)
				}
			}
			assertRejected("OldHero", 2)

			directory.seed(hzAccount, role,
				&pbbase.AccountSimplePlayer{PlayerId: 43}, &pbbase.AccountSimplePlayer{PlayerId: 44},
				&pbbase.AccountSimplePlayer{PlayerId: 45}, &pbbase.AccountSimplePlayer{PlayerId: 46})
			assertRejected("NewHero", 2)
			assertRejected("oldhero", 2)
			assertRejected("OldHero", 1)
			assertRejected("", 2)

			response, err := h.l.CreatePlayer(&loginpb.CreatePlayerRequest{Name: " ＯｌｄＨｅｒｏ ", Gender: 2, AppearanceId: id})
			got := response.GetPlayers()
			if err != nil || response.GetErrorMessage().GetId() != 0 || len(got) != 5 ||
				got[0].GetPlayer().GetPlayerId() != role.GetPlayerId() ||
				got[0].GetPlayer().GetZoneId() != role.GetZoneId() ||
				got[0].GetPlayer().GetAppearanceId() != id {
				t.Fatalf("退役外观的已提交重试未原样返回: %v %v", response, err)
			}
			if len(fake.events) != 0 || len(storedPlayers(t, h.ctx, h.rdb)) != 5 {
				t.Fatalf("重试触发了新建写入: %v", fake.events)
			}
		})
	}
}

func TestCreateRetryRequiresSameAppearance(t *testing.T) {
	players := []*pbbase.AccountSimplePlayer{{PlayerId: 1, ClassId: 3, Gender: 1, AppearanceId: "05_celestial_musician_girl"}}
	if !isLostResponseRetry(players, 1, 3, 1, "05_celestial_musician_girl") {
		t.Fatal("同一次建角重试应保留已创建身份")
	}
	if isLostResponseRetry(players, 1, 3, 1, "06_thunder_caster_boy") || isLostResponseRetry(players, 1, 3, 1, "") {
		t.Fatal("相同职业性别不能代替外观身份")
	}
}

func TestCreatePlayerAppearanceIsSavedInAccountAndResponse(t *testing.T) {
	fake := &fakeRegisterClient{}
	h := newCreatePlayerHarnessWithNames(t, homezone.New(fake, 0, 0, 0), fake)
	rejected, err := h.l.CreatePlayer(&loginpb.CreatePlayerRequest{AppearanceId: "05_celestial_musician_girl"})
	if err != nil || rejected.GetErrorMessage().GetId() != uint32(table.LoginError_kLoginUnknownError) {
		t.Fatalf("非初始形象的新建角应被拒绝: %v %v", rejected, err)
	}
	response, err := h.l.CreatePlayer(&loginpb.CreatePlayerRequest{AppearanceId: "01_ice_sword_girl"})
	if err != nil || response.GetErrorMessage().GetId() != 0 {
		t.Fatalf("建角失败: %v %v", err, response.GetErrorMessage())
	}
	players := storedPlayers(t, h.ctx, h.rdb)
	if len(players) != 1 || players[0].GetAppearanceId() != "01_ice_sword_girl" {
		t.Fatalf("账号持久化丢失外观: %v", players)
	}
	if len(response.GetPlayers()) != 1 || response.GetPlayers()[0].GetPlayer().GetAppearanceId() != players[0].GetAppearanceId() {
		t.Fatal("选角响应与已保存人物身份不一致")
	}
}

// 删除名单(removedCharacterAppearance)里只能是 CharacterAppearance 表里已经没有的外观。名单里四个外观的表行上线前就删了,
// 建角白名单不收,scene 切换外观按表校验也不收,所以上线清档之后不会有存档落在名单里,按名单隐藏角色、拒绝进游戏挡不住
// 任何正常角色(docs/design/role-appearance-directory-projection.md §1、§5 残余 5)。表里还在的外观要停用是「下架」:
// enabled 置 0,已经持有的照常展示,不进这个名单。把现役外观加进名单会挡住它的全部持有者,那是新的玩法决定,
// 要先按设计文档给这些角色定迁移;这条断言让这种改动不会悄悄发生。
// 前置:导表器已跑过(generated/tables/characterappearance.json 存在)。
func TestDeletedCharacterAppearancesHaveNoTableRow(t *testing.T) {
	const tableDir = "../../../../../generated/tables"
	appearances := gametable.NewCharacterAppearanceTableManager()
	if err := appearances.Load(tableDir, false); err != nil {
		t.Fatalf("load CharacterAppearance from %s (run the table exporter first): %v", tableDir, err)
	}
	rows := appearances.FindAll()
	if len(rows) == 0 {
		t.Fatalf("CharacterAppearance 表是空的: %s", tableDir)
	}
	for _, row := range rows {
		if removedCharacterAppearance(row.GetAppearanceId()) {
			t.Fatalf("删除名单里出现了表里还在的外观 %q(id=%d):停用现役外观请把 enabled 置 0,不要加进删除名单",
				row.GetAppearanceId(), row.GetId())
		}
	}
}
