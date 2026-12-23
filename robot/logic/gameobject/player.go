package gameobject

import (
	"context"
	"math/rand"
	"sync"
	"time"

	"go.uber.org/zap"

	"proto/battle"
	"proto/scene"
)

// Player represents a robot's in-game player state.
type Player struct {
	ID uint64

	featureSequence  uint64
	featureSnapshots map[uint32]FeatureSnapshot

	mu             sync.RWMutex
	entityID       uint64   // own entt entity in scene
	knownEntities  []uint64 // all visible entities (including self)
	ownedSkillIDs  []uint32 // skills returned by ListSkills
	sceneID        uint64
	sceneConfigID  uint32
	sceneEnterCnt  int
	skillAckCnt    int
	skillUsedCnt   int
	lastSkillError string
	inCombat       bool // 主角此刻有没有「战斗」行为状态
	combatExitCnt  int  // 「战斗」状态离开过几次

	sceneReady     chan struct{} // closed when first NotifyEnterScene arrives
	sceneReadyOnce sync.Once

	skillsReady     chan struct{} // closed when ListSkills response arrives
	skillsReadyOnce sync.Once

	// currency state populated by GetCurrencyListResponse / GmAddCurrencyResponse.
	// values mirrors CurrencyComp.values (slot index = currency type id).
	// lastBalanceAfter is whatever the most recent GmAddCurrency / GmDeductCurrency
	// returned, useful when the scenario only cares about a single type round-trip.
	currencyValues       []uint64
	currencyHasList      bool // GetCurrencyListResponse seen at least once
	lastBalanceAfter     uint64
	lastBalanceAfterSeen bool
	currencyListReady    chan struct{} // closed on first GetCurrencyListResponse
	currencyListReadyOne sync.Once
	currencyAddReady     chan struct{} // closed on first GmAddCurrencyResponse
	currencyAddReadyOne  sync.Once

	// ---- 战斗冒烟(battle-smoke)状态:参战侧 ----
	// battleId 由 NotifyBattleStart 写入;battleStart/battleEnd 是一次性广播
	// 通道(close 即广播),照 sceneReady 的惯例做懒初始化 + sync.Once 保护。
	battleId        uint64        // 当前对局 id(NotifyBattleStart 记录)
	endedBattleId   uint64        // 最近一次被接受的 NotifyBattleEnd 所属对局 id(InBattle 用;0 = 还没结束过)
	battleOutcome   int32         // 战斗结果(EBattleOutcome,NotifyBattleEnd 记录)
	turnCount       int           // 收到的 NotifyTurnResult 条数(参战视角回合数)
	battleStart     chan struct{} // NotifyBattleStart 到达时 close
	battleStartOnce sync.Once
	battleEnd       chan struct{} // NotifyBattleEnd 到达时 close
	battleEndOnce   sync.Once

	// battleEndPush 是当前对局的整条结束推送(经验、银两等结算收益),只经 SignalBattleEndPush 记录。
	battleEndPush *battle.BattleEndS2C

	// battleAssigned 是战斗直连的落点分配(NotifyBattleAssigned / 补签应答记录),
	// openBattleDirectConn 等它拿 host:port + 票据。与 battleStart 同一套惯例:
	// 懒初始化通道 + sync.Once 广播。补签(RequestBattleTicket)会再次 Signal,
	// 那时通道已关,只更新快照——等待方本来就只关心"最新一份分配"。
	battleAssignedInfo *battle.BattleAssignedS2C
	battleAssigned     chan struct{}
	battleAssignedOnce sync.Once

	// ---- 战斗冒烟(battle-smoke)状态:观战侧 ----
	spectateBattleId      uint64        // 正在观战的对局 id(NotifySpectateState 记录)
	spectateObservers     uint32        // 观战人数(NotifySpectateState 记录)
	spectateStateCount    int           // 收到的 NotifySpectateState 条数(含心跳 161)
	spectateTurnCount     int           // 收到的 NotifySpectateTurnResult 条数(观战视角回合数)
	spectateLastTurnRound uint32        // 最近一次收到的 158 回合号
	spectateEndReason     int32         // 观战结束原因(ESpectateEndReason,NotifySpectateEnd 记录)
	spectateEndReceived   bool          // 是否已收到 NotifySpectateEnd
	spectateFrameSeq      int           // 161/158/166 到达顺序单调序号
	spectateFirstStateSeq int           // 首次 161 序号(0=未到)
	spectateFirstTurnSeq  int           // 首次 158 序号(0=未到)
	spectateEndSeq        int           // 166 序号(0=未到)
	spectateState         chan struct{} // 首个 NotifySpectateState 到达时 close
	spectateStateOnce     sync.Once
	spectateEnd           chan struct{} // NotifySpectateEnd 到达时 close
	spectateEndOnce       sync.Once

	// ---- 属性加点冒烟(attribute-smoke)状态 ----
	// 面板是服务器唯一真相:每个写操作的响应都带全量面板,这里只存最近一份。
	// attrPanel 用 chan 广播"面板已到",照 sceneReady 的懒初始化 + sync.Once 惯例;
	// 但与战斗不同,属性面板会反复刷新,所以额外用 attrPanelSeq 让等待方能区分
	// "拿到的是这次请求的新面板"还是"上一次留下的旧面板"。
	attrPanel       *scene.AttributePanelInfo
	attrPanelSeq    uint64
	attrPanelMsg    uint32            // 最近一份面板的来源消息号(响应 = 请求号;主动推送 = 170)
	attrLastTip     uint32            // 最近一次属性 RPC 的 error_message.id(0 = 成功)
	attrSuggested   map[uint32]uint32 // 最近一次自动加点建议(dimension_id → 目标已分配)
	attrSuggestPool uint32
	attrReady       chan struct{} // 首份面板到达时 close
	attrReadyOnce   sync.Once

	// ---- 宝宝冒烟(pet-smoke)状态 ----
	// 与属性面板同一套路:列表是服务器唯一真相,写操作的响应都带全量列表;
	// petListSeq 让等待方区分"这次请求的新列表"与"上次留下的旧列表",
	// petListMsg 记来源消息号,避免主动推送(NotifyPetListChanged)被当成响应消费。
	petList        *scene.PetListInfo
	petListSeq     uint64
	petListMsg     uint32
	petLastTip     uint32            // 最近一次宝宝 RPC 的 error_message.id(0 = 成功)
	petSuggested   map[uint32]uint32 // 最近一次自动加点建议(dimension_id → 目标已分配)
	petSuggestPet  uint64
	petLastGranted uint64 // 最近一次 GmGrantPet 返回的 pet_id

	// ---- 分线目录冒烟(channel-smoke)状态 ----
	// NotifySceneInfo(31)是 SceneInfoC2S(43)的数据通道(43 的应答类型是 Empty):当前场景信息,
	// 大世界线上还带分线目录(docs/design/world-channel-switch.md §3.1)。只存最近一份。
	// 它会反复刷新,所以照属性面板的做法配一个自增序号,让等待方能区分
	// "这次请求带回来的推送"与"上一次留下的旧推送"。
	sceneInfoPush    *scene.SceneInfoS2C
	sceneInfoPushSeq uint64
}

// NewPlayer creates a Player with an initialized scene-ready channel.
func NewPlayer(id uint64) *Player {
	return &Player{
		ID:                id,
		sceneReady:        make(chan struct{}),
		skillsReady:       make(chan struct{}),
		currencyListReady: make(chan struct{}),
		currencyAddReady:  make(chan struct{}),
	}
}

func (p *Player) ensureSceneReadyChannel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sceneReady == nil {
		p.sceneReady = make(chan struct{})
	}
}

// SetEntityID sets the player's own entity ID.
func (p *Player) SetEntityID(id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.entityID = id
	for _, e := range p.knownEntities {
		if e == id {
			return
		}
	}
	p.knownEntities = append(p.knownEntities, id)
}

// GetEntityID returns the player's own entity ID.
func (p *Player) GetEntityID() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.entityID
}

// SetSceneInfo updates the player's current scene snapshot.
func (p *Player) SetSceneInfo(sceneID uint64, sceneConfigID uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sceneID != 0 && p.sceneID != sceneID {
		p.entityID = 0
		p.knownEntities = nil
	}
	p.sceneID = sceneID
	p.sceneConfigID = sceneConfigID
	p.sceneEnterCnt++
}

// SignalSceneReady marks the player as having entered a scene.
func (p *Player) SignalSceneReady() {
	p.ensureSceneReadyChannel()
	p.sceneReadyOnce.Do(func() { close(p.sceneReady) })
}

// WaitSceneReady blocks until the scene is ready or the context is cancelled.
func (p *Player) WaitSceneReady(ctx context.Context) error {
	p.ensureSceneReadyChannel()
	select {
	case <-p.sceneReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Player) GetSceneID() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sceneID
}

func (p *Player) GetSceneConfigID() uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sceneConfigID
}

func (p *Player) GetSceneEnterCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sceneEnterCnt
}

// SetSceneInfoPush 记录服务器下发的 NotifySceneInfo(每收到一条调一次,序号随之自增)。
// push 由调用方每条消息新建(handler 的 unmarshalAndCall 每次 New 一份),这里只存指针不拷贝,
// 读出方不得修改它。
func (p *Player) SetSceneInfoPush(push *scene.SceneInfoS2C) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sceneInfoPush = push
	p.sceneInfoPushSeq++
}

// GetSceneInfoPush 返回最近一份 NotifySceneInfo 与它的序号(序号 0 = 还没收到过)。
// 等"这次请求带回来的推送":发请求前记下序号,之后轮询到序号变大(与 GetAttributePanel 同一用法)。
func (p *Player) GetSceneInfoPush() (*scene.SceneInfoS2C, uint64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sceneInfoPush, p.sceneInfoPushSeq
}

// AddEntity adds an entity to the known list.
func (p *Player) AddEntity(id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.knownEntities {
		if e == id {
			return
		}
	}
	p.knownEntities = append(p.knownEntities, id)
}

// RemoveEntity removes an entity from the known list.
func (p *Player) RemoveEntity(id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, e := range p.knownEntities {
		if e == id {
			p.knownEntities = append(p.knownEntities[:i], p.knownEntities[i+1:]...)
			return
		}
	}
}

// RemoveEntities removes multiple entities from the known list.
func (p *Player) RemoveEntities(ids []uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	removeSet := make(map[uint64]struct{}, len(ids))
	for _, id := range ids {
		removeSet[id] = struct{}{}
	}
	filtered := p.knownEntities[:0]
	for _, e := range p.knownEntities {
		if _, ok := removeSet[e]; !ok {
			filtered = append(filtered, e)
		}
	}
	p.knownEntities = filtered
}

// GetRandomEntity returns a random known entity ID, or 0 if none.
func (p *Player) GetRandomEntity() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.knownEntities) == 0 {
		return p.entityID
	}
	return p.knownEntities[rand.Intn(len(p.knownEntities))]
}

func (p *Player) NoteSkillResponse(err string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == "" {
		p.skillAckCnt++
		p.lastSkillError = ""
		return
	}
	p.lastSkillError = err
}

func (p *Player) NoteSkillUsed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.skillUsedCnt++
}

func (p *Player) GetSkillStats() (ackCount, usedCount int, lastErr string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.skillAckCnt, p.skillUsedCnt, p.lastSkillError
}

// NoteActionStateMask 记下服务端推来的主角行为状态位图(位 i = eActorState(i),0 号位是「战斗」)。
func (p *Player) NoteActionStateMask(mask uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inCombat := mask&1 != 0
	if p.inCombat && !inCombat {
		p.combatExitCnt++
	}
	p.inCombat = inCombat
}

func (p *Player) GetCombatExitCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.combatExitCnt
}

// SetOwnedSkillIDs sets the player's owned skill IDs and signals skills ready.
func (p *Player) SetOwnedSkillIDs(ids []uint32) {
	p.mu.Lock()
	p.ownedSkillIDs = ids
	p.mu.Unlock()
	p.SignalSkillsReady()
}

// SignalSkillsReady marks the player's skill list as received.
func (p *Player) SignalSkillsReady() {
	p.skillsReadyOnce.Do(func() { close(p.skillsReady) })
}

// WaitSkillsReady blocks until the skill list is received or the context is cancelled.
func (p *Player) WaitSkillsReady(ctx context.Context) error {
	select {
	case <-p.skillsReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// GetOwnedSkillIDs returns a copy of the player's owned skill IDs.
func (p *Player) GetOwnedSkillIDs() []uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.ownedSkillIDs) == 0 {
		return nil
	}
	out := make([]uint32, len(p.ownedSkillIDs))
	copy(out, p.ownedSkillIDs)
	return out
}

// SetCurrencyValues records the full CurrencyComp.values slice from a
// GetCurrencyListResponse, then signals currencyListReady so a scenario can
// proceed only after the initial balance snapshot lands.
func (p *Player) SetCurrencyValues(values []uint64) {
	p.mu.Lock()
	if values == nil {
		p.currencyValues = nil
	} else {
		p.currencyValues = make([]uint64, len(values))
		copy(p.currencyValues, values)
	}
	p.currencyHasList = true
	p.mu.Unlock()
	p.currencyListReadyOne.Do(func() { close(p.currencyListReady) })
}

// GetCurrencyValue returns the balance at slot `typeID` (CurrencyType enum).
// Returns (0, false) if no GetCurrencyListResponse has landed yet, or the
// slot is out of range.
func (p *Player) GetCurrencyValue(typeID uint32) (uint64, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !p.currencyHasList {
		return 0, false
	}
	idx := int(typeID)
	if idx < 0 || idx >= len(p.currencyValues) {
		return 0, true // list seen, slot just empty (proto repeated may be short)
	}
	return p.currencyValues[idx], true
}

// SetLastBalanceAfter records balance_after from a GmAddCurrencyResponse /
// GmDeductCurrencyResponse, and signals currencyAddReady on first call so a
// scenario can wait for the GM RPC to round-trip.
func (p *Player) SetLastBalanceAfter(balance uint64) {
	p.mu.Lock()
	p.lastBalanceAfter = balance
	p.lastBalanceAfterSeen = true
	p.mu.Unlock()
	p.currencyAddReadyOne.Do(func() { close(p.currencyAddReady) })
}

// GetLastBalanceAfter returns the most recent GmAddCurrency / GmDeductCurrency
// balance_after; second return is false if no GM response has been seen yet.
func (p *Player) GetLastBalanceAfter() (uint64, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.lastBalanceAfter, p.lastBalanceAfterSeen
}

// ResetCurrencyListReady re-arms the currencyListReady channel so the
// next WaitCurrencyListReady call blocks until the *next* GetCurrencyList
// response arrives. The currency-crash-window scenario calls this before
// each round-trip so a single session can sample the balance multiple
// times. Safe to call from any goroutine.
func (p *Player) ResetCurrencyListReady() {
	p.mu.Lock()
	p.currencyListReady = make(chan struct{})
	p.currencyListReadyOne = sync.Once{}
	p.currencyHasList = false
	p.currencyValues = nil
	p.mu.Unlock()
}

// ResetCurrencyAddReady is the GmAddCurrency twin of ResetCurrencyListReady.
func (p *Player) ResetCurrencyAddReady() {
	p.mu.Lock()
	p.currencyAddReady = make(chan struct{})
	p.currencyAddReadyOne = sync.Once{}
	p.lastBalanceAfterSeen = false
	p.lastBalanceAfter = 0
	p.mu.Unlock()
}

// WaitCurrencyListReady blocks until SetCurrencyValues is called or ctx
// is cancelled. Used after sending GetCurrencyListRequest.
func (p *Player) WaitCurrencyListReady(ctx context.Context) error {
	p.mu.RLock()
	ch := p.currencyListReady
	p.mu.RUnlock()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitCurrencyAddReady blocks until SetLastBalanceAfter fires (= a
// GmAddCurrencyResponse landed) or ctx is cancelled.
func (p *Player) WaitCurrencyAddReady(ctx context.Context) error {
	p.mu.RLock()
	ch := p.currencyAddReady
	p.mu.RUnlock()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ---------------------------------------------------------------------------
// 战斗冒烟(battle-smoke)信号:参战侧
// 通道全部懒初始化(ensureXxxChannel),Signal/Wait 双侧都先 ensure,
// 保证任意调用顺序下都不会对 nil channel 做 select/close。
// ---------------------------------------------------------------------------

func (p *Player) ensureBattleStartChannel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.battleStart == nil {
		p.battleStart = make(chan struct{})
	}
}

func (p *Player) ensureBattleEndChannel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.battleEnd == nil {
		p.battleEnd = make(chan struct{})
	}
}

// SignalBattleStart 记录对局 id 并广播"战斗已开始"。由 NotifyBattleStart
// handler 调用;重复到达只生效一次(sync.Once)。
func (p *Player) SignalBattleStart(battleId uint64) {
	p.ensureBattleStartChannel()
	p.mu.Lock()
	p.battleId = battleId
	p.mu.Unlock()
	p.battleStartOnce.Do(func() { close(p.battleStart) })
}

// WaitBattleStart 阻塞等待 NotifyBattleStart,返回对局 id。
func (p *Player) WaitBattleStart(ctx context.Context) (uint64, error) {
	p.ensureBattleStartChannel()
	p.mu.RLock()
	ch := p.battleStart
	p.mu.RUnlock()
	select {
	case <-ch:
		return p.GetBattleId(), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (p *Player) ensureBattleAssignedChannel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.battleAssigned == nil {
		p.battleAssigned = make(chan struct{})
	}
}

// SignalBattleAssigned 记录战斗直连的落点分配并广播。由 NotifyBattleAssigned
// (battle 主动推)和 RequestBattleTicket 的补签应答共同调用;nil 分配忽略,
// 免得等待方拿到一份空落点还以为拿到了票据。
func (p *Player) SignalBattleAssigned(assigned *battle.BattleAssignedS2C) {
	if assigned == nil {
		return
	}
	p.ensureBattleAssignedChannel()
	p.mu.Lock()
	p.battleAssignedInfo = assigned
	p.mu.Unlock()
	p.battleAssignedOnce.Do(func() { close(p.battleAssigned) })
}

// WaitBattleAssigned 阻塞等待落点分配,返回最近一份(补签会覆盖)。
func (p *Player) WaitBattleAssigned(ctx context.Context) (*battle.BattleAssignedS2C, error) {
	p.ensureBattleAssignedChannel()
	p.mu.RLock()
	ch := p.battleAssigned
	p.mu.RUnlock()
	select {
	case <-ch:
		return p.GetBattleAssigned(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// GetBattleAssigned 返回最近一份落点分配(nil = 还没收到)。
func (p *Player) GetBattleAssigned() *battle.BattleAssignedS2C {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.battleAssignedInfo
}

// GetBattleId 返回 NotifyBattleStart 记录的对局 id(0 = 尚未开战)。
func (p *Player) GetBattleId() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.battleId
}

// SignalBattleEnd 记录战斗结果并广播"战斗已结束"。由 NotifyBattleEnd
// handler 调用;outcome 为 EBattleOutcome 的数值。
//
// 按 battle_id 过滤:玩家登录时 scene 会把离线期间结束的**上一局**结算以
// BattleEndS2C 补推给客户端(离线挂起结算),它先于本进程的 NotifyBattleStart 到达。
// 不过滤的话这条陈旧结束会提前关掉 battleEnd 通道,WaitBattleEnd 在新局刚开始时就
// 返回"0 回合结束"(2026-09-02 跨 zone 冒烟复跑实测)。只接受与当前对局一致的结束;
// 尚未开战(battleId==0)时收到的结束一律视为陈旧,只记录不广播。
func (p *Player) SignalBattleEnd(battleId uint64, outcome int32) {
	p.ensureBattleEndChannel()
	p.mu.Lock()
	current := p.battleId
	if battleId != 0 && current != battleId {
		p.mu.Unlock()
		zap.L().Info("[robot] ignore stale BattleEnd",
			zap.Uint64("end_battle_id", battleId), zap.Uint64("current_battle_id", current))
		return
	}
	p.battleOutcome = outcome
	p.endedBattleId = current
	p.mu.Unlock()
	p.battleEndOnce.Do(func() { close(p.battleEnd) })
}

// SignalBattleEndPush 同 SignalBattleEnd,另外留下整条推送(经验、银两等结算收益),供冒烟断言。
// 陈旧的结束(不是当前对局的)不留,判据与 SignalBattleEnd 相同。两者都只在收包协程上调用,中间不会插进新的开战。
func (p *Player) SignalBattleEndPush(push *battle.BattleEndS2C) {
	p.mu.Lock()
	if push.GetBattleId() == 0 || push.GetBattleId() == p.battleId {
		p.battleEndPush = push
	}
	p.mu.Unlock()
	p.SignalBattleEnd(push.GetBattleId(), int32(push.GetOutcome()))
}

// BattleEndPush 返回当前对局经 SignalBattleEndPush 记下的结束推送;没收到时为 nil。
func (p *Player) BattleEndPush() *battle.BattleEndS2C {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.battleEndPush
}

// InBattle 报告最近一次 NotifyBattleStart 的那一局是否还没收到它自己的 NotifyBattleEnd。
// 只比对局 id、不看一次性广播通道,所以同一个会话打多局时也成立(压测 join_queue 动作用:战斗里不再入队)。
// 结束推送丢了时会一直为 true,该机器人从此只记「in battle」,不再入队;服务端的入队校验不依赖这里。
func (p *Player) InBattle() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.battleId != 0 && p.endedBattleId != p.battleId
}

// WaitBattleEnd 阻塞等待 NotifyBattleEnd,返回战斗结果(EBattleOutcome 数值)。
func (p *Player) WaitBattleEnd(ctx context.Context) (int32, error) {
	p.ensureBattleEndChannel()
	p.mu.RLock()
	ch := p.battleEnd
	p.mu.RUnlock()
	select {
	case <-ch:
		p.mu.RLock()
		defer p.mu.RUnlock()
		return p.battleOutcome, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// AddTurnResult 参战视角回合计数 +1(每收到一条 NotifyTurnResult 调一次)。
func (p *Player) AddTurnResult() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.turnCount++
}

// GetTurnCount 返回参战视角收到的回合结算条数。
func (p *Player) GetTurnCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.turnCount
}

// ---------------------------------------------------------------------------
// 战斗冒烟(battle-smoke)信号:观战侧
// ---------------------------------------------------------------------------

func (p *Player) ensureSpectateStateChannel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.spectateState == nil {
		p.spectateState = make(chan struct{})
	}
}

func (p *Player) ensureSpectateEndChannel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.spectateEnd == nil {
		p.spectateEnd = make(chan struct{})
	}
}

// SignalSpectateState 记录观战对局 id / 观战人数并广播"观战快照已到"。
// 由 NotifySpectateState handler 调用;后续快照仍会刷新数据,但只广播一次。
func (p *Player) SignalSpectateState(battleId uint64, observerCount uint32) {
	p.ensureSpectateStateChannel()
	p.mu.Lock()
	p.spectateBattleId = battleId
	p.spectateObservers = observerCount
	p.spectateStateCount++
	p.spectateFrameSeq++
	if p.spectateFirstStateSeq == 0 {
		p.spectateFirstStateSeq = p.spectateFrameSeq
	}
	p.mu.Unlock()
	p.spectateStateOnce.Do(func() { close(p.spectateState) })
}

// GetSpectateStateCount 返回收到的 NotifySpectateState(161) 总条数(含重发/心跳)。
func (p *Player) GetSpectateStateCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.spectateStateCount
}

// WaitSpectateState 阻塞等待首个 NotifySpectateState,返回观战对局 id。
func (p *Player) WaitSpectateState(ctx context.Context) (uint64, error) {
	p.ensureSpectateStateChannel()
	p.mu.RLock()
	ch := p.spectateState
	p.mu.RUnlock()
	select {
	case <-ch:
		p.mu.RLock()
		defer p.mu.RUnlock()
		return p.spectateBattleId, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// GetSpectateObserverCount 返回最近一次 NotifySpectateState 里的观战人数。
func (p *Player) GetSpectateObserverCount() uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.spectateObservers
}

// AddSpectateTurnResult 观战视角回合计数 +1(每收到一条 NotifySpectateTurnResult 调一次)。
func (p *Player) AddSpectateTurnResult() {
	p.AddSpectateTurnRound(0)
}

// AddSpectateTurnRound 记录观战回合结算及回合号,用于校验 161→158→166 顺序。
func (p *Player) AddSpectateTurnRound(roundIndex uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.spectateTurnCount++
	if roundIndex > p.spectateLastTurnRound {
		p.spectateLastTurnRound = roundIndex
	}
	p.spectateFrameSeq++
	if p.spectateFirstTurnSeq == 0 {
		p.spectateFirstTurnSeq = p.spectateFrameSeq
	}
}

// GetSpectateTurnCount 返回观战视角收到的回合结算条数。
func (p *Player) GetSpectateTurnCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.spectateTurnCount
}

// SignalSpectateEnd 记录观战结束原因并广播"观战已结束"。
// 由 NotifySpectateEnd handler 调用;reason 为 ESpectateEndReason 的数值。
func (p *Player) SignalSpectateEnd(reason int32) {
	p.ensureSpectateEndChannel()
	p.mu.Lock()
	p.spectateEndReason = reason
	p.spectateEndReceived = true
	p.spectateFrameSeq++
	if p.spectateEndSeq == 0 {
		p.spectateEndSeq = p.spectateFrameSeq
	}
	p.mu.Unlock()
	p.spectateEndOnce.Do(func() { close(p.spectateEnd) })
}

// HasSpectateEnd 非阻塞查询是否已收到 NotifySpectateEnd(166) 及其结束原因。
func (p *Player) HasSpectateEnd() (int32, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.spectateEndReason, p.spectateEndReceived
}

// GetSpectateFrameOrder 返回首次收到 161、158、166 的到达序号(0 表示未收到)。
func (p *Player) GetSpectateFrameOrder() (firstStateSeq, firstTurnSeq, endSeq int) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.spectateFirstStateSeq, p.spectateFirstTurnSeq, p.spectateEndSeq
}

// WaitSpectateEnd 阻塞等待 NotifySpectateEnd,返回观战结束原因。
func (p *Player) WaitSpectateEnd(ctx context.Context) (int32, error) {
	p.ensureSpectateEndChannel()
	p.mu.RLock()
	ch := p.spectateEnd
	p.mu.RUnlock()
	select {
	case <-ch:
		p.mu.RLock()
		defer p.mu.RUnlock()
		return p.spectateEndReason, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// playerMap is a concurrent-safe map of player ID → *Player.
type playerMap struct {
	mu sync.RWMutex
	m  map[uint64]*Player
}

// PlayerList is the global player registry used by message handlers.
var PlayerList = &playerMap{m: make(map[uint64]*Player)}

func (pm *playerMap) Get(id uint64) (*Player, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	p, ok := pm.m[id]
	return p, ok
}

func (pm *playerMap) Set(id uint64, p *Player) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.m[id] = p
}

func (pm *playerMap) Delete(id uint64) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	delete(pm.m, id)
}

// ---------------------------------------------------------------------------
// 属性加点冒烟(attribute-smoke)信号
// ---------------------------------------------------------------------------

func (p *Player) ensureAttrChannel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.attrReady == nil {
		p.attrReady = make(chan struct{})
	}
}

// SetAttributePanel 记录服务器下发的全量面板(每个属性 RPC 的响应与主动推送都会调)。
// seq 自增,让等待方能等到"比某个时刻更新"的那一份;messageId 记来源,让等待方只认
// "本次请求的响应"——GmSetPlayerLevel 会先推一份(170)再回响应(175),不带来源就会错位消费。
func (p *Player) SetAttributePanel(panel *scene.AttributePanelInfo, tipId uint32, messageId uint32) {
	p.ensureAttrChannel()
	p.mu.Lock()
	p.attrLastTip = tipId
	if panel != nil {
		p.attrPanel = panel
		p.attrPanelSeq++
		p.attrPanelMsg = messageId
	}
	p.mu.Unlock()
	if panel != nil {
		p.attrReadyOnce.Do(func() { close(p.attrReady) })
	}
}

// SetAttributeSuggestion 记录自动加点建议(只算不落,不动面板)。
func (p *Player) SetAttributeSuggestion(poolId uint32, suggested map[uint32]uint32, tipId uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attrSuggestPool = poolId
	p.attrSuggested = suggested
	p.attrLastTip = tipId
}

// GetAttributeSuggestion 返回最近一次自动加点建议。
func (p *Player) GetAttributeSuggestion() (uint32, map[uint32]uint32) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.attrSuggestPool, p.attrSuggested
}

// GetAttributePanel 返回最近一份面板与它的序号(序号用于等待"更新的一份")。
func (p *Player) GetAttributePanel() (*scene.AttributePanelInfo, uint64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.attrPanel, p.attrPanelSeq
}

// GetAttributePanelSource 返回最近一份面板的来源消息号(响应 = 请求号;推送 = 170)。
func (p *Player) GetAttributePanelSource() uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.attrPanelMsg
}

// GetAttributeLastTip 返回最近一次属性 RPC 的 tip id(0 = 成功)。
func (p *Player) GetAttributeLastTip() uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.attrLastTip
}

// WaitAttributePanelAfter 等到面板序号超过 sinceSeq 的那一份(传 0 即"等第一份")。
// 轮询而非条件变量:冒烟脚本用,50ms 粒度足够,省一套 sync.Cond 状态。
func (p *Player) WaitAttributePanelAfter(ctx context.Context, sinceSeq uint64) (*scene.AttributePanelInfo, uint64, error) {
	p.ensureAttrChannel()
	for {
		p.mu.RLock()
		panel, seq := p.attrPanel, p.attrPanelSeq
		p.mu.RUnlock()
		if panel != nil && seq > sinceSeq {
			return panel, seq, nil
		}
		select {
		case <-ctx.Done():
			return nil, seq, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// ---------------------------------------------------------------------------
// 宝宝(pet-smoke)
// ---------------------------------------------------------------------------

// SetPetList 记录服务器下发的全量宝宝列表(每个宝宝 RPC 的响应与主动推送都会调)。
// tipId != 0 时服务器不填 pets,这里只记 tip,列表保持上一份不动 —— 与属性面板同口径。
func (p *Player) SetPetList(list *scene.PetListInfo, tipId uint32, messageId uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.petLastTip = tipId
	if list != nil {
		p.petList = list
		p.petListSeq++
		p.petListMsg = messageId
	}
}

// SetPetSuggestion 记录自动加点建议(只算不落,不动列表)。
func (p *Player) SetPetSuggestion(petId uint64, suggested map[uint32]uint32, tipId uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.petSuggestPet = petId
	p.petSuggested = suggested
	p.petLastTip = tipId
}

// SetPetGranted 记录 GmGrantPet 新发宝宝的 pet_id(0 = 本次没发出来)。
func (p *Player) SetPetGranted(petId uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.petLastGranted = petId
}

// GetPetList 返回最近一份宝宝列表与它的序号。
func (p *Player) GetPetList() (*scene.PetListInfo, uint64) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.petList, p.petListSeq
}

// GetPetListSource 返回最近一份列表的来源消息号(响应 = 请求号;推送 = NotifyPetListChanged)。
func (p *Player) GetPetListSource() uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.petListMsg
}

// GetPetLastTip 返回最近一次宝宝 RPC 的 tip id(0 = 成功)。
func (p *Player) GetPetLastTip() uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.petLastTip
}

// GetPetSuggestion 返回最近一次自动加点建议。
func (p *Player) GetPetSuggestion() (uint64, map[uint32]uint32) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.petSuggestPet, p.petSuggested
}

// GetPetGranted 返回最近一次 GmGrantPet 的 pet_id。
func (p *Player) GetPetGranted() uint64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.petLastGranted
}

// ResetPetWaiters 清掉上一步残留的列表/建议/tip,让下一次等待只认新到的那一份。
func (p *Player) ResetPetWaiters() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.petLastTip = 0
	p.petSuggested = nil
	p.petSuggestPet = 0
	p.petLastGranted = 0
	return p.petListSeq
}
