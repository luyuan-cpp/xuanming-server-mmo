package main

// craft-proxy-smoke 场景:两个新号在同一个区,走一遍「宗师开摊 → 别人找他代制技能书」。
//
// 盯的是下单那一刻服务端拿谁的摊位条款成交(docs/design/craft-proxy-offline-and-support-enhance.md §8「下单现读目录」):
// 点名了宗师的制书请求在 scene 入口先现读组队权威、再现读摊位目录里这名宗师的条目,然后才执行;宗师不在本节点时
// (下线了,或者在别的 scene 上)只认这次现读到的条目。这条链在节点层,没有单测宿主,这里是它唯一的自动化运行证据。
// 宗师下线之后的那几步同时证明:开摊时写进目录的条目真的落到了 Redis(同一文档 §7)。
//
// 步骤(任一步不符,打印 CRAFT_PROXY_SMOKE_FAIL 与步骤名,以退出码 1 结束):
//
//	1. 宗师号 M、买家号 B 登录(每次新建账号,不受上一轮影响),各读一次制书状态。
//	2. B 找还没开摊的 M 代制 → kEquipProxyMasterUnavailable;找一个不存在的玩家号代制 → 同一个码
//	   (请求照样走入口现读那条路;读到「他没有摊位」和没读到都是这个答复,所以这一步只说明没有条目时不会成交,
//	   「真的读到了条目」的证据在第 7、8 步)。
//	3. M 用 GM 发的残页和银两亲自制书,直到制卷熟练度到宗师档(每制一本熟练度 +1)。
//	4. M 开摊,制书代工费 craftProxySmokeScrollFee → 回包里摊位已开、费率对得上。
//	5. B 拉摊位列表 → 有 M,制书费对得上,制卷档位是宗师。
//	6. M 在线时,B 带「最多付 费率 − 1」下单 → kEquipProxyFeeChanged(条款取自本节点上 M 的实体)。
//	7. M 正式下线(发 LeaveGame 并等回包)。B 重复第 6 步的请求,直到答复是 kEquipProxyFeeChanged:M 已不在本节点,
//	   这个答复只能来自现读到的目录条目(M 的实体还在退出途中时,答复是 kEquipProxyMasterUnavailable,继续等)。
//	8. B 备好一本的残页和银两,带「最多付 费率」下单 → 成交:书上署的是 M,B 的银两正好少了「制书价 + 费率」。
//	9. B 把第 8 步的请求原样重发 → replayed,银两不再变(带键的重发在入口照样先读再执行,由请求号台账按重放作答)。
//	10. M 重新登录、收摊;B 再下单 → kEquipProxyMasterUnavailable。
//
// 第 7 步凭什么说条款来自目录:服务端不给别的玩家「某人已下线」的信号,靠的是 M 的下线方式。
//   - gate 把 LeaveGame 发往 login 之前,先替这条会话通知 scene 立即退出(gate_scene_entry::OnClientLeaveGame)。
//     所以 LeaveGame 的回包到手时,退出通知早已发出;B 此后发的请求排在它后面(两人在同一个 gate 上时走同一条
//     gate → scene 连接,先后有保证;同区多个 gate 时靠 craftProxySmokeMasterExitSettle 这一秒)。
//   - 退出一开始,M 的实体就不可写,下单被拒成 kEquipProxyMasterUnavailable(不回退到目录);实体销毁之后,
//     条款只能来自这次现读到的目录条目。M 在第 10 步之前不再登录,实体不会回来。
//   所以回包之后拿到的 kEquipProxyFeeChanged 只可能出自目录。
//   不发 LeaveGame 直接断开不行:scene 按断线保留把角色留在原地 25 秒(connection_lost_hold.h),这期间实体照常可写,
//   下单走的是本节点实体那一支,场景会照样通过,却什么也没测到。所以 M 的下线必须等到 LeaveGame 的回包。
//
// 这条冒烟测不到的:宗师在**另一个** scene 节点上改了条款,本节点的下一单立刻按新条款成交。默认起服每个区只有
// 一个 scene(tools/scripts/lib/smoke_gate.ps1 的清单说明)。买家所在的节点分不出「宗师在别的节点」和「宗师不在线」,
// 走的是同一段代码,所以这里用下线走到它。
//
// 数值:制一本要多少残页、多少银两,从服务端回的卷宗目录里读;到宗师要制多少本,由「制到档位变成宗师为止」决定。
// 写死的只有本场景自己选的代工费与宗师档位号(协议里的枚举值)。
//
// 前置:本地起服;scene 为 dev 运行模式、放行 GM 客户端消息(cpp/nodes/gate/SECURITY.md §3);match 在线
// (入口现读组队权威;读不到也照常派发,只是每条代制请求多等一个读超时)。

import (
	"fmt"
	"os"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/common/base"
	"proto/login"
	"proto/scene"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/metrics"

	tiptable "shared/generated/pb/table"
)

const (
	craftProxySmokeRpcTimeout = 10 * time.Second
	// 同一个消息号连发时的间隔:gate 对写类消息按消息号限流(5 次 / 秒),被限流的回包不会来(同 guildSmokeSameIdCooldown)。
	// 300 毫秒一发,任意一秒里最多 4 发。
	craftProxySmokeSameIdGap = 300 * time.Millisecond
	// 本场景给宗师定的制书代工费。合法区间由服务端定(equip_craft_quality_rules.h 的 kProxyFeeMinGold..kProxyFeeMaxGold,
	// 现为 50..100);区间改得不含它时,开摊那一步会回 kSkillProxyFeeInvalid,到时改这里。
	craftProxySmokeScrollFee uint64 = 60
	// SkillCraftMasterySnapshot.tier:1 学徒、2 巧匠、3 宗师。只有宗师能开摊。
	craftProxySmokeMasterTier uint32 = 3
	// 每次给宗师号补银两,够制这么多本(少发几次 GM 请求)。
	craftProxySmokeGoldBatchCrafts uint64 = 20
	// 宗师的 LeaveGame 回包到手之后再等这么久才问:同区有多个 gate 时,买家的请求和宗师的退出通知不在同一条连接上,
	// 留一秒让退出通知先到 scene(见文件头第 7 步的说明;与 syncSmokeLeaveSettle 同值)。
	craftProxySmokeMasterExitSettle = time.Second
	// 宗师的实体从 scene 上消失最多等这么久(退出要先存盘)。
	craftProxySmokeMasterGoneTimeout = 20 * time.Second
	craftProxySmokeMasterGonePoll    = 500 * time.Millisecond
)

var (
	craftProxySmokeTipMasterUnavailable = uint32(tiptable.EquipError_kEquipProxyMasterUnavailable)
	craftProxySmokeTipFeeChanged        = uint32(tiptable.EquipError_kEquipProxyFeeChanged)
)

// RunCraftProxySmoke 是 main.go `mode: craft-proxy-smoke` 的入口。
func RunCraftProxySmoke(cfg *config.Config) {
	if err := runCraftProxySmoke(cfg); err != nil {
		zap.L().Error("CRAFT_PROXY_SMOKE_FAIL", zap.Error(err))
		_ = zap.L().Sync()
		os.Exit(1)
	}
}

type craftProxySmokeResponse interface {
	proto.Message
	GetErrorMessage() *base.TipInfoMessage
}

// craftProxySmokeBot 是场景里的一个机器人:一条连接,加上只等自己回包的调用器。
type craftProxySmokeBot struct {
	bot    *battleSmokeBot
	caller *smokeCaller
	stats  *metrics.Stats
}

func craftProxySmokeLogin(cfg *config.Config, account string, stats *metrics.Stats) (*craftProxySmokeBot, error) {
	bot, err := battleSmokeLogin(cfg, account, stats)
	if err != nil {
		return nil, err
	}
	return &craftProxySmokeBot{bot: bot, caller: newSmokeCaller(bot.gc, stats, account, craftProxySmokeRpcTimeout, nil), stats: stats}, nil
}

func (b *craftProxySmokeBot) playerID() uint64 { return b.bot.gc.PlayerId }

// leave 正式下线:发 LeaveGame、等到回包再断开(同 currencyTopupLeave)。回包到手 = gate 已经通知 scene 立即退出;
// 不等回包就断开的话,LeaveGame 可能没送到,scene 只看到断线,会把角色留在原地等重连(文件头第 7 步的说明)。
func (b *craftProxySmokeBot) leave() error {
	tip, err := b.caller.call(game.ClientPlayerLoginLeaveGameMessageId, &login.LeaveGameRequest{}, &login.LoginEmptyResponse{})
	gameobject.PlayerList.Delete(b.bot.gc.PlayerId)
	b.bot.gc.Close()
	if err != nil {
		return fmt.Errorf("LeaveGame: %w", err)
	}
	if tip != 0 {
		return fmt.Errorf("LeaveGame rejected: tip=%d", tip)
	}
	return nil
}

// call 发一个请求,返回服务端给的提示码:gate / 路由服写在信封上的,或者 handler 写在响应体里的;0 = 受理。
func (b *craftProxySmokeBot) call(messageID uint32, request proto.Message, response craftProxySmokeResponse) (uint32, error) {
	envelopeTip, err := b.caller.call(messageID, request, response)
	if err != nil {
		return 0, err
	}
	if envelopeTip != 0 {
		return envelopeTip, nil
	}
	return response.GetErrorMessage().GetId(), nil
}

func (b *craftProxySmokeBot) craftingState() (*scene.SkillCraftingStateSnapshot, error) {
	response := &scene.GetSkillCraftingStateResponse{}
	tip, err := b.call(game.SceneSkillClientPlayerGetSkillCraftingStateMessageId, &scene.GetSkillCraftingStateRequest{}, response)
	if err != nil {
		return nil, err
	}
	if tip != 0 || response.GetState() == nil {
		return nil, fmt.Errorf("GetSkillCraftingState rejected or empty: tip=%d", tip)
	}
	return response.GetState(), nil
}

// grantItems 用 GM 往背包发 count 件 configID。GmGrantItem 一次最多发 equipForgeGrantMaxCount 件,多了分几次。
func (b *craftProxySmokeBot) grantItems(configID, count uint32) error {
	for count > 0 {
		batch := count
		if batch > uint32(equipForgeGrantMaxCount) {
			batch = uint32(equipForgeGrantMaxCount)
		}
		tip, err := b.call(game.SceneBagClientPlayerGmGrantItemMessageId,
			&scene.GmGrantItemRequest{ConfigId: configID, Count: batch}, &scene.GmGrantItemResponse{})
		if err != nil {
			return err
		}
		if tip != 0 {
			return fmt.Errorf("GmGrantItem(config=%d count=%d) rejected: tip=%d (GM messages need the scene in dev run mode)", configID, batch, tip)
		}
		count -= batch
		time.Sleep(craftProxySmokeSameIdGap)
	}
	return nil
}

func (b *craftProxySmokeBot) addGold(amount uint64) error {
	_, err := gmAddGold(b.bot.gc, b.bot.player, b.stats, int64(amount), craftProxySmokeRpcTimeout)
	return err
}

// craft 发一次制书请求,返回提示码(0 = 成交或重放)与回包。
func (b *craftProxySmokeBot) craft(request *scene.CraftSkillBookRequest) (uint32, *scene.CraftSkillBookResponse, error) {
	response := &scene.CraftSkillBookResponse{}
	tip, err := b.call(game.SceneSkillClientPlayerCraftSkillBookMessageId, request, response)
	return tip, response, err
}

// expectRejected 发一条代制请求,要求它被拒成 wantTip。
func (b *craftProxySmokeBot) expectRejected(request *scene.CraftSkillBookRequest, wantTip uint32) error {
	tip, _, err := b.craft(request)
	if err != nil {
		return err
	}
	if tip != wantTip {
		return fmt.Errorf("proxy order (master=%d max_fee=%d) returned tip=%d, expected %d",
			request.GetProxyMasterPlayerId(), request.GetMaxProxyFeeGold(), tip, wantTip)
	}
	return nil
}

func (b *craftProxySmokeBot) setStall(request *scene.SetCraftProxyStallRequest) (*scene.SkillCraftingStateSnapshot, error) {
	response := &scene.SetCraftProxyStallResponse{}
	tip, err := b.call(game.SceneSkillClientPlayerSetCraftProxyStallMessageId, request, response)
	if err != nil {
		return nil, err
	}
	if tip != 0 || response.GetState() == nil {
		return nil, fmt.Errorf("SetCraftProxyStall(open=%v scroll_fee=%d) rejected or empty: tip=%d", request.GetOpen(), request.GetProxyScrollFeeGold(), tip)
	}
	return response.GetState(), nil
}

// becomeScrollMaster 让 b 亲自制书,直到制卷熟练度到宗师档,返回最后的状态与制了多少本。
// 残页和银两不够时按目录里这本卷宗的随机拓印价现发;每制一本熟练度应当正好加 1,不加或者请求被拒就报错,
// 所以循环一定会停(书架也只放得下有限本,放满了服务端会拒)。
func (b *craftProxySmokeBot) becomeScrollMaster(scroll *scene.SkillScrollCatalogInfo, state *scene.SkillCraftingStateSnapshot) (*scene.SkillCraftingStateSnapshot, int, error) {
	crafted := 0
	for state.GetScrollMastery().GetTier() < craftProxySmokeMasterTier {
		fragmentsShort := state.GetFragmentOwned() < uint64(scroll.GetRandomFragmentCount())
		goldShort := state.GetGoldBalance() < scroll.GetRandomGoldCost()
		if fragmentsShort {
			if err := b.grantItems(scroll.GetFragmentItemId(), uint32(equipForgeGrantMaxCount)); err != nil {
				return nil, crafted, err
			}
		}
		if goldShort {
			if err := b.addGold(scroll.GetRandomGoldCost() * craftProxySmokeGoldBatchCrafts); err != nil {
				return nil, crafted, err
			}
		}
		if fragmentsShort || goldShort {
			// 发完重读:够不够只认服务端报的持有量。
			refreshed, err := b.craftingState()
			if err != nil {
				return nil, crafted, err
			}
			if refreshed.GetFragmentOwned() < uint64(scroll.GetRandomFragmentCount()) || refreshed.GetGoldBalance() < scroll.GetRandomGoldCost() {
				return nil, crafted, fmt.Errorf("after GM grants the master still cannot afford one craft: fragments=%d (need %d) gold=%d (need %d)",
					refreshed.GetFragmentOwned(), scroll.GetRandomFragmentCount(), refreshed.GetGoldBalance(), scroll.GetRandomGoldCost())
			}
			state = refreshed
		}
		expBefore := state.GetScrollMastery().GetExp()
		tip, response, err := b.craft(&scene.CraftSkillBookRequest{
			Mode:             scene.CraftSkillBookRequest_RANDOM_REGULAR,
			ScrollId:         scroll.GetScrollId(),
			ExpectedRevision: state.GetScrollCraftRevision(),
			ClientRequestId:  smokeClientRequestKey(),
		})
		if err != nil {
			return nil, crafted, err
		}
		if tip != 0 || response.GetState() == nil {
			return nil, crafted, fmt.Errorf("self craft number %d rejected or empty: tip=%d", crafted+1, tip)
		}
		state = response.GetState()
		if got := state.GetScrollMastery().GetExp(); got != expBefore+1 {
			return nil, crafted, fmt.Errorf("self craft number %d left scroll mastery exp at %d, expected %d", crafted+1, got, expBefore+1)
		}
		crafted++
		time.Sleep(craftProxySmokeSameIdGap)
	}
	return state, crafted, nil
}

// craftProxySmokeRegularScroll 从服务端回的卷宗目录里挑第一本能随机拓印的常规卷宗(目录只列启用的)。
func craftProxySmokeRegularScroll(state *scene.SkillCraftingStateSnapshot) *scene.SkillScrollCatalogInfo {
	for _, scroll := range state.GetScrolls() {
		if scroll.GetRarityTier() == 0 && scroll.GetRandomFragmentCount() > 0 {
			return scroll
		}
	}
	return nil
}

// craftProxySmokeOrder 组一条「找 masterID 代制一本(随机拓印),最多付 maxFee」的请求。每次调用换一个新的请求键。
func craftProxySmokeOrder(scroll *scene.SkillScrollCatalogInfo, revision, masterID, maxFee uint64) *scene.CraftSkillBookRequest {
	return &scene.CraftSkillBookRequest{
		Mode:                scene.CraftSkillBookRequest_RANDOM_REGULAR,
		ScrollId:            scroll.GetScrollId(),
		ExpectedRevision:    revision,
		ClientRequestId:     smokeClientRequestKey(),
		ProxyMasterPlayerId: masterID,
		MaxProxyFeeGold:     maxFee,
	}
}

func runCraftProxySmoke(cfg *config.Config) error {
	// 本地 Docker 共享口令由运行环境注入,不写进冒烟配置或日志(同 pet-acquisition-smoke)。
	if password := os.Getenv("LOGIN_DEV_PASSWORD_SHARED_SECRET"); password != "" {
		local := *cfg
		local.Password = password
		cfg = &local
	}
	loginTestCfg = cfg
	stats := metrics.NewStats()
	stamp := time.Now().UnixMilli()
	masterAccount := fmt.Sprintf("robot_98%d1", stamp)
	buyerAccount := fmt.Sprintf("robot_98%d2", stamp)
	const fee = craftProxySmokeScrollFee

	// master 在第 7 步到第 10 步之间是 nil(下线了)。
	var master, buyer *craftProxySmokeBot
	stallOpen := false
	defer func() {
		// 中途失败时尽量把摊位收掉:宗师号每次新建,留着的条目没有人会再去收,会一直挂在开发区的摊位列表里。
		if stallOpen {
			if master == nil {
				master, _ = craftProxySmokeLogin(cfg, masterAccount, stats)
			}
			if master != nil {
				_, _ = master.setStall(&scene.SetCraftProxyStallRequest{Open: false})
			}
		}
		for _, bot := range []*craftProxySmokeBot{master, buyer} {
			if bot != nil {
				_ = bot.leave()
			}
		}
	}()

	// ---- 步骤 1:登录,读状态 ----
	var err error
	if master, err = craftProxySmokeLogin(cfg, masterAccount, stats); err != nil {
		return fmt.Errorf("1-login master: %w", err)
	}
	if buyer, err = craftProxySmokeLogin(cfg, buyerAccount, stats); err != nil {
		return fmt.Errorf("1-login buyer: %w", err)
	}
	masterID := master.playerID()
	masterState, err := master.craftingState()
	if err != nil {
		return fmt.Errorf("1-state master: %w", err)
	}
	scroll := craftProxySmokeRegularScroll(masterState)
	if scroll == nil {
		return fmt.Errorf("1-state master: the scroll catalog (%d scrolls) has no regular scroll with a random-craft price", len(masterState.GetScrolls()))
	}
	buyerState, err := buyer.craftingState()
	if err != nil {
		return fmt.Errorf("1-state buyer: %w", err)
	}
	craftCost := scroll.GetRandomGoldCost()

	// ---- 步骤 2:没有摊位的宗师、不存在的宗师 ----
	unknownID := masterID + 1
	if unknownID == buyer.playerID() {
		unknownID++
	}
	for _, target := range []struct {
		step     string
		masterID uint64
	}{{"2-no-stall", masterID}, {"2-unknown-master", unknownID}} {
		order := craftProxySmokeOrder(scroll, buyerState.GetScrollCraftRevision(), target.masterID, fee)
		if err := buyer.expectRejected(order, craftProxySmokeTipMasterUnavailable); err != nil {
			return fmt.Errorf("%s: %w", target.step, err)
		}
		time.Sleep(craftProxySmokeSameIdGap)
	}

	// ---- 步骤 3:M 制书到宗师 ----
	masterState, selfCrafts, err := master.becomeScrollMaster(scroll, masterState)
	if err != nil {
		return fmt.Errorf("3-master: %w", err)
	}
	zap.L().Info("[craft-proxy-smoke] master reached the master tier",
		zap.Uint64("master", masterID), zap.Int("self_crafts", selfCrafts), zap.Uint32("scroll_exp", masterState.GetScrollMastery().GetExp()))

	// ---- 步骤 4:开摊 ----
	opened, err := master.setStall(&scene.SetCraftProxyStallRequest{Open: true, ProxyScrollFeeGold: fee})
	if err != nil {
		return fmt.Errorf("4-open: %w", err)
	}
	stallOpen = true
	if !opened.GetProxyStallOpen() || opened.GetProxyScrollFeeGold() != fee {
		return fmt.Errorf("4-open: state after opening open=%v scroll_fee=%d, expected true / %d", opened.GetProxyStallOpen(), opened.GetProxyScrollFeeGold(), fee)
	}

	// ---- 步骤 5:买家看得到这个摊位 ----
	stalls := &scene.ListCraftProxyStallsResponse{}
	if tip, err := buyer.call(game.SceneSkillClientPlayerListCraftProxyStallsMessageId, &scene.ListCraftProxyStallsRequest{}, stalls); err != nil || tip != 0 {
		return fmt.Errorf("5-list: tip=%d err=%v", tip, err)
	}
	var listed *scene.CraftProxyStallInfo
	for _, stall := range stalls.GetStalls() {
		if stall.GetMasterPlayerId() == masterID {
			listed = stall
		}
	}
	if listed == nil || listed.GetProxyScrollFeeGold() != fee || listed.GetScrollMasteryTier() < craftProxySmokeMasterTier {
		return fmt.Errorf("5-list: master %d listed=%v scroll_fee=%d scroll_tier=%d among %d stalls, expected listed with fee %d and tier >= %d",
			masterID, listed != nil, listed.GetProxyScrollFeeGold(), listed.GetScrollMasteryTier(), len(stalls.GetStalls()), fee, craftProxySmokeMasterTier)
	}

	// ---- 步骤 6:宗师在线,愿付上限低于报价 ----
	if err := buyer.expectRejected(craftProxySmokeOrder(scroll, buyerState.GetScrollCraftRevision(), masterID, fee-1), craftProxySmokeTipFeeChanged); err != nil {
		return fmt.Errorf("6-online-fee-cap: %w", err)
	}

	// ---- 步骤 7:宗师下线,条款只能来自现读的目录条目 ----
	// leave 不论成败都已经关了连接:先置空,收尾时才不会拿这条死连接再下线一次。
	leaveErr := master.leave()
	master = nil
	if leaveErr != nil {
		return fmt.Errorf("7-master-leave: %w", leaveErr)
	}
	time.Sleep(craftProxySmokeMasterExitSettle)
	masterGoneDeadline := time.Now().Add(craftProxySmokeMasterGoneTimeout)
	for {
		tip, _, err := buyer.craft(craftProxySmokeOrder(scroll, buyerState.GetScrollCraftRevision(), masterID, fee-1))
		if err != nil {
			return fmt.Errorf("7-offline-fee-cap: %w", err)
		}
		if tip == craftProxySmokeTipFeeChanged {
			break
		}
		if tip != craftProxySmokeTipMasterUnavailable {
			return fmt.Errorf("7-offline-fee-cap: tip=%d, expected kEquipProxyFeeChanged(%d)", tip, craftProxySmokeTipFeeChanged)
		}
		if !time.Now().Before(masterGoneDeadline) {
			return fmt.Errorf("7-offline-fee-cap: still kEquipProxyMasterUnavailable %s after the master left: either the master's entity "+
				"never finished exiting, or the stall directory has no usable entry for master %d (look for [CraftProxyDir] in the scene log)",
				craftProxySmokeMasterGoneTimeout, masterID)
		}
		time.Sleep(craftProxySmokeMasterGonePoll)
	}

	// ---- 步骤 8:成交 ----
	if err := buyer.grantItems(scroll.GetFragmentItemId(), scroll.GetRandomFragmentCount()); err != nil {
		return fmt.Errorf("8-prepare: %w", err)
	}
	if err := buyer.addGold(craftCost + fee); err != nil {
		return fmt.Errorf("8-prepare: %w", err)
	}
	if buyerState, err = buyer.craftingState(); err != nil {
		return fmt.Errorf("8-prepare: %w", err)
	}
	goldBefore := buyerState.GetGoldBalance()
	if goldBefore < craftCost+fee {
		return fmt.Errorf("8-prepare: buyer gold=%d after the GM grant, expected at least %d", goldBefore, craftCost+fee)
	}
	wantGold := goldBefore - craftCost - fee
	order := craftProxySmokeOrder(scroll, buyerState.GetScrollCraftRevision(), masterID, fee)
	tip, traded, err := buyer.craft(order)
	if err != nil {
		return fmt.Errorf("8-trade: %w", err)
	}
	if tip != 0 {
		return fmt.Errorf("8-trade: proxy order with max_fee=%d rejected: tip=%d", fee, tip)
	}
	book := traded.GetCraftedBook()
	if traded.GetReplayed() || book.GetBookId() == 0 || book.GetCrafterPlayerId() != masterID || traded.GetState().GetGoldBalance() != wantGold {
		return fmt.Errorf("8-trade: replayed=%v book=%d crafter=%d gold=%d, expected a new book signed by master %d and gold %d (= %d - craft %d - fee %d)",
			traded.GetReplayed(), book.GetBookId(), book.GetCrafterPlayerId(), traded.GetState().GetGoldBalance(), masterID, wantGold, goldBefore, craftCost, fee)
	}

	// ---- 步骤 9:原样重发,按重放作答 ----
	tip, replay, err := buyer.craft(order)
	if err != nil {
		return fmt.Errorf("9-replay: %w", err)
	}
	if tip != 0 || !replay.GetReplayed() || replay.GetCraftedBook().GetBookId() != book.GetBookId() || replay.GetState().GetGoldBalance() != wantGold {
		return fmt.Errorf("9-replay: tip=%d replayed=%v book=%d gold=%d, expected a replay of book %d with gold still %d",
			tip, replay.GetReplayed(), replay.GetCraftedBook().GetBookId(), replay.GetState().GetGoldBalance(), book.GetBookId(), wantGold)
	}

	// ---- 步骤 10:宗师回来收摊 ----
	if master, err = craftProxySmokeLogin(cfg, masterAccount, stats); err != nil {
		return fmt.Errorf("10-relogin master: %w", err)
	}
	if master.playerID() != masterID {
		return fmt.Errorf("10-relogin master: player id changed from %d to %d", masterID, master.playerID())
	}
	closed, err := master.setStall(&scene.SetCraftProxyStallRequest{Open: false})
	if err != nil {
		return fmt.Errorf("10-close: %w", err)
	}
	stallOpen = false
	if closed.GetProxyStallOpen() {
		return fmt.Errorf("10-close: the stall is still open after closing it")
	}
	if err := buyer.expectRejected(craftProxySmokeOrder(scroll, traded.GetState().GetScrollCraftRevision(), masterID, fee), craftProxySmokeTipMasterUnavailable); err != nil {
		return fmt.Errorf("10-closed-stall: %w", err)
	}

	zap.L().Info("CRAFT_PROXY_SMOKE_OK",
		zap.Uint64("master", masterID), zap.Uint64("buyer", buyer.playerID()), zap.Int("master_self_crafts", selfCrafts),
		zap.Uint64("fee", fee), zap.Uint64("craft_cost", craftCost), zap.Uint64("book", book.GetBookId()), zap.Uint64("buyer_gold", wantGold))
	return nil
}
