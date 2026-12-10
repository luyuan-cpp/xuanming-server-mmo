//go:build integration

package inbox

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"player_inbox/internal/constants"

	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	inboxpb "proto/player_inbox"
	rfpb "proto/role_fence"
	"shared/rolefence"
	"shared/serviceauth"
)

// 删角与 Battle 结算(docs/design/account-deletion.md §6.2,2026-12-07):删角不再被 Battle 结算条目挡住,墓碑之后收尾作废它,
// Match 在墓碑之后重投原件时按永久收据或「角色已删除」得到终局。

const battleDomain = inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT

// battleOriginalOf 是 Match 签发的一局结算原件,原归属取夹具目录的默认主人(inbox-fixture-<id>、修订 1)。
func battleOriginalOf(t *testing.T, player, battle uint64, payload *battlepb.BattleSettlementData) *inboxpb.BattleSettlementInboxRequest {
	t.Helper()
	payload.PlayerId, payload.BattleId = player, battle
	return &inboxpb.BattleSettlementInboxRequest{PlayerId: player, BattleId: battle, ExpectedOwnerAccount: "inbox-fixture-" + strconv.FormatUint(player, 10),
		ExpectedOwnerRevision: 1, IssuedAtMs: testNowMs, SettlementPayload: marshal(t, payload)}
}

// insertRawBattleItem 写一条 Battle 结算条目(Match 生产方,请求号即 battle_id)。
func (e *itEnv) insertRawBattleItem(t *testing.T, player, seq uint64, state uint32) {
	t.Helper()
	_, err := e.db.Exec("INSERT INTO "+itemTable+" ("+itemColumns+") VALUES ("+placeholders(25)+")",
		RowShard(player), player, uint32(battleDomain), seq, uint32(inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_BATTLE_SETTLEMENT),
		uint32(inboxpb.PlayerInboxProducerKind_PLAYER_INBOX_PRODUCER_MATCH), seq, make([]byte, 32), []byte{}, state,
		0, 0, 0, 0, 0, 0, 0, 0, testNowMs, testNowMs, testNowMs, "", "", "seller", 1)
	if err != nil {
		t.Fatal(err)
	}
}

// 挂起全集:Battle 结算域还没执行的条目挡过户(结算属于原主人,要先执行),不挡删角(含申请注销时的试探用的删角令牌);
// 同一人还有 GM 处置域的挂起条目时照旧挡删角;Battle 结算域里未指定、未知状态的行收尾不知道怎么终结,照旧挡删角。
func TestIntegrationBattleItemsBlockTransferButNotRemoval(t *testing.T) {
	e := openIntegration(t)
	e.insertRawBattleItem(t, 31, 1, uint32(statePending))
	if out := e.prepareFreeze(t, 31, 88); out.Clean || out.Blocker != roleBlockerItem {
		t.Fatalf("Battle 条目应挡过户: %+v", out)
	}
	if out := e.prepareFreeze(t, 31, rolefence.RemovalToken(31)); !out.Clean {
		t.Fatalf("Battle 条目不挡删角: %+v", out)
	}

	e.insertRawBattleItem(t, 32, 1, uint32(statePending))
	e.insertRawItem(t, 32, 2, uint32(statePending))
	if out := e.prepareFreeze(t, 32, rolefence.RemovalToken(32)); out.Clean || out.Blocker != roleBlockerItem {
		t.Fatalf("GM 域条目照旧挡删角: %+v", out)
	}

	for index, state := range []uint32{0, 99} { // 未指定、未知
		player := uint64(33 + index)
		e.insertRawBattleItem(t, player, 1, state)
		if out := e.prepareFreeze(t, player, rolefence.RemovalToken(player)); out.Clean || out.Blocker != roleBlockerItem {
			t.Fatalf("Battle 域 state=%d 照旧挡删角: %+v", state, out)
		}
	}
}

// 墓碑之后 Match 重投 Battle 结算原件,Enqueue 与 Lookup 同答:
//   - 墓碑之前入过箱的一局按收据答:收尾之前 PENDING;收尾作废之后 VOIDED(finalized_by = ROLE_REMOVAL,载荷与原账号已清);
//   - 从没入过箱的一局回 kPlayerInboxRoleRemoved、seq 0,不建条目;
//   - 同局不同正文、原修订号不符仍是永久原件冲突。
//
// 删角的准备令牌只是冻结,照旧是可重试的错误;墓碑推送丢了时副本还冻着,自愈之后同样认出墓碑。收尾重跑幂等。
func TestIntegrationBattleSettlementAfterRemovalAnswersFromReceiptOrRoleRemoved(t *testing.T) {
	e := openIntegration(t)
	ctx := itCtx(t)
	const player = uint64(8931)
	delivered := battleOriginalOf(t, player, 9301, &battlepb.BattleSettlementData{Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_DRAW, GoldGain: 5})
	never := battleOriginalOf(t, player, 9302, &battlepb.BattleSettlementData{Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_DRAW, GoldGain: 7})
	first, err := e.store.EnqueueBattleSettlement(ctx, delivered)
	if err != nil || first.GetErrorMessage().GetId() != 0 || first.Seq == 0 || first.State != statePending {
		t.Fatalf("入箱: %+v %v", first, err)
	}

	e.push(t, player, "inbox-fixture-8931", 1, rolefence.RemovalToken(player))
	if _, err = e.store.EnqueueBattleSettlement(ctx, never); !errors.Is(err, ErrOriginalRole) || errors.Is(err, ErrRoleRemoved) || errors.Is(err, ErrBattleSettlementOriginal) {
		t.Fatalf("删角准备期只是冻结,应回可重试的错误: %v", err)
	}
	tombstone := e.directory.set(player, "", 2, 0) // 只改目录:墓碑推送丢了,副本还停在冻结态

	calls := map[string]func(context.Context, *inboxpb.BattleSettlementInboxRequest) (*inboxpb.BattleSettlementInboxResponse, error){
		"Enqueue": e.store.EnqueueBattleSettlement,
		"Lookup":  e.store.LookupBattleSettlement,
	}
	requireAnswers := func(stage string, state inboxpb.PlayerInboxItemState) {
		t.Helper()
		for name, call := range calls {
			got, err := call(ctx, delivered)
			if err != nil || got.GetErrorMessage().GetId() != 0 || got.Seq != first.Seq || got.State != state || !bytes.Equal(got.ContentSha256, first.ContentSha256) {
				t.Fatalf("%s %s: 入过箱的一局按收据答: %+v %v", stage, name, got, err)
			}
			got, err = call(ctx, never)
			if err != nil || got.GetErrorMessage().GetId() != constants.ErrRoleRemoved || got.Seq != 0 || got.State != inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_UNSPECIFIED {
				t.Fatalf("%s %s: 没入过箱的一局回角色已删除: %+v %v", stage, name, got, err)
			}
			changed := battleOriginalOf(t, player, delivered.BattleId, &battlepb.BattleSettlementData{Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_DRAW, GoldGain: 6})
			if _, err = call(ctx, changed); !errors.Is(err, ErrBattleSettlementOriginal) {
				t.Fatalf("%s %s: 同局不同正文是永久冲突: %v", stage, name, err)
			}
			foreign := proto.Clone(delivered).(*inboxpb.BattleSettlementInboxRequest)
			foreign.ExpectedOwnerRevision = 2
			if _, err = call(ctx, foreign); !errors.Is(err, ErrBattleSettlementOriginal) {
				t.Fatalf("%s %s: 原修订号不符是永久冲突: %v", stage, name, err)
			}
		}
		var rows int
		if err := e.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+itemTable+" WHERE `shard`=? AND `player_id`=?", RowShard(player), player).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("%s: 已删除的角色不能再建条目: %d %v", stage, rows, err)
		}
	}
	requireAnswers("墓碑之后、收尾之前", statePending)

	server, err := rolefence.NewParticipantServer(e.db, RolePending, RolePurge, inboxFenceCoordinatorSecret)
	if err != nil {
		t.Fatal(err)
	}
	for round := 1; round <= 2; round++ {
		in := &rfpb.PurgeRemovedRoleRequest{State: tombstone}
		if err = serviceauth.Sign(rfpb.RoleFenceParticipant_PurgeRemovedRole_FullMethodName, in, rolefence.CoordinatorCaller, inboxFenceCoordinatorSecret, uint64(time.Now().UnixMilli())); err != nil {
			t.Fatal(err)
		}
		if out, err := server.PurgeRemovedRole(ctx, in); err != nil || out.GetRetry() {
			t.Fatalf("第 %d 次收尾: %+v %v", round, out, err)
		}
		item, err := readItem(ctx, e.db, RowShard(player), player, battleDomain, first.Seq)
		if err != nil || item.GetState() != uint32(inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED) ||
			item.GetFinalizedBy() != uint32(inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_ROLE_REMOVAL) ||
			len(item.GetPayload()) != 0 || item.GetOwnerAccount() != "" || item.GetOwnerRevision() != 1 || !bytes.Equal(item.GetContentSha256(), first.ContentSha256) {
			t.Fatalf("第 %d 次收尾: Battle 条目应作废并去标识,留原修订号与摘要: %+v %v", round, item, err)
		}
	}
	requireAnswers("收尾之后", inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_VOIDED)
}
