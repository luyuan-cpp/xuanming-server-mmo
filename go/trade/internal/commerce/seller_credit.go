package commerce

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"

	dspb "proto/data_service"
	"shared/rolefence"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// SellerReviewRating 是买家对真实已完成托管交易给出的店铺评价档位。
type SellerReviewRating uint8

const (
	SellerRatingUnspecified SellerReviewRating = 0
	SellerRatingPositive    SellerReviewRating = 1 // 好评
	SellerRatingNeutral     SellerReviewRating = 2 // 中评
	SellerRatingNegative    SellerReviewRating = 3 // 差评
)

// SellerRiskTier 是卖家信用派生的风控与额度档位。
type SellerRiskTier string

const (
	SellerRiskTierRestricted       SellerRiskTier = "restricted"         // 有核实违约/拒付或低分受限
	SellerRiskTierNewOrTransferred SellerRiskTier = "new_or_transferred" // 新店或刚过户换人重算保护期
	SellerRiskTierStandard         SellerRiskTier = "standard"           // 正常稳定卖家
	SellerRiskTierTrusted          SellerRiskTier = "trusted"            // 高信誉老店（挂单上限更高，见 listing_limit.go）
)

const (
	DefaultSellerInitialScore      uint32 = 60
	DefaultSellerInitialStarTenths uint32 = 30 // 3.0 星
	DefaultReviewWindowMs          uint64 = 7 * 24 * 3600 * 1000
	DefaultPairScoreWindowMs       uint64 = 7 * 24 * 3600 * 1000
	DefaultMaxScoredPairReviews           = 1
	positiveDelta                         = 2
	negativePenalty                       = 6
	violationPenalty                      = 25
	maxKnownSellerDevices                 = 8 // 常用设备最多记几台,最久没用过的先挤掉
	// maxKnownSellerNetworks 是常用网段最多记几个。家用宽带隔几天换一次地址、手机流量几乎每次都换,记少了会把正常卖家当成异地。
	maxKnownSellerNetworks = 32
	// pairReviewScanRows 是判「同一买家近期评过没有」时最多往回看的评价条数。大卖家一周的评价没有上界,不能每来一条就全读一遍。
	// 只看这么多不影响结果:净 20 条好评信用分就到顶,同一买家两次评价之间隔了这么多条,多计一条改变不了什么。
	pairReviewScanRows = 200
)

// sellerCreditClearedTotal 每清 0 一份信用加一。突然变多要看是有人批量卖号,还是正常卖家被误清(运营商改了地址段之类)。
var sellerCreditClearedTotal = promauto.With(prometheus.DefaultRegisterer).NewCounter(prometheus.CounterOpts{
	Subsystem: "trade",
	Name:      "seller_credit_cleared_total",
	Help:      "Seller credit profiles cleared because an unfamiliar device showed up on an unfamiliar network. A sudden rise means either accounts being sold in bulk or honest sellers being cleared by mistake.",
})

// RoleOwnershipLookup 查询角色当前权威持有账号与单调递增的过户修订号 owner_revision。
// 生产装配直接复用 RoleTradeAuthority.Lookup。
type RoleOwnershipLookup interface {
	Lookup(ctx context.Context, playerID uint64) (*dspb.AccountRoleOwnership, error)
}

// SellerCreditKey 用 (角色 ID, 归属修订号) 指明一任持有者。评价按它归档；档案每名角色只有一行，存现任的，
// 角色发生过户后 owner_revision 递增，档案整行换成新主人的初始信用，杜绝“买高分老号行骗”。
type SellerCreditKey struct {
	SellerPlayerID uint64
	OwnerRevision  uint64
}

// SellerCreditProfile 是某角色在当前持有周期内的对外店铺评分档案。
// LastIP、KnownDevices、KnownNetworks、Cleared 只在服务端用,不下发给任何玩家,不进日志与指标标签。
type SellerCreditProfile struct {
	SellerPlayerID       uint64
	OwnerAccount         string
	OwnerRevision        uint64
	OwnershipChanged     bool   // true 表示曾发生换人/过户，历史信用已清零重算
	OwnershipChangedAtMs uint64 // 最近一次换人重算时刻（毫秒）
	EpochStartedAtMs     uint64
	CompletedOrders      uint64
	PositiveReviews      uint64
	NeutralReviews       uint64
	NegativeReviews      uint64
	ViolationCount       uint64
	EnvCreditCleared     bool     // true 表示检测到异地陌生新设备登录（私下卖号/借号/盗号风险），历史正面信用已直接清 0
	EnvResetCount        uint64   // 本持有周期内触发异地换机清 0 的次数
	LastEnvChangedAtMs   uint64   // 最近一次触发异地换机清 0 的时刻（毫秒）
	LastIP               string   // 最近一次来源地址
	KnownDevices         []string // 常用设备的摘要,最近用过的在最后,最多 maxKnownSellerDevices 台;过户、异地换机时重来
	KnownNetworks        []string // 常用网段(networkOf),最近用过的在最后,最多 maxKnownSellerNetworks 个;过户、异地换机时重来
	Cleared              ClearedSellerCredit
	CreditScore          uint32 // [0, 100]
	StarRatingTenths     uint32 // [10, 50] => 1.0★ ~ 5.0★
	PositiveRateBps      uint32 // [0, 10000] 万分比好评率
	RiskTier             SellerRiskTier
}

// ClearedSellerCredit 是这一任里异地换机清 0 时清掉的东西,误清时凭它补回(RestoreClearedCredit)。
// 数目是累加的:误清之后主人换回旧设备会再清一次,只留最近一次的话,真正攒下的那份就被冲掉了。
// JSON 键名就是 trade_seller_credit.cleared_credit_json 里的键名,改名等于改存储格式。
type ClearedSellerCredit struct {
	CompletedOrders uint64             `json:"completed_orders,omitempty"`
	PositiveReviews uint64             `json:"positive_reviews,omitempty"`
	NeutralReviews  uint64             `json:"neutral_reviews,omitempty"`
	KnownDevices    []string           `json:"known_devices,omitempty"`
	KnownNetworks   []string           `json:"known_networks,omitempty"`
	LastRestore     SellerCreditRuling `json:"last_restore,omitzero"` // 最近一次补回的依据,AtMs 为 0 表示没补回过
}

// keep 把档案里马上要清掉的那些并进留底。
func (c *ClearedSellerCredit) keep(p SellerCreditProfile) {
	c.CompletedOrders += p.CompletedOrders
	c.PositiveReviews += p.PositiveReviews
	c.NeutralReviews += p.NeutralReviews
	c.KnownDevices = mergeRecent(c.KnownDevices, p.KnownDevices, maxKnownSellerDevices)
	c.KnownNetworks = mergeRecent(c.KnownNetworks, p.KnownNetworks, maxKnownSellerNetworks)
}

// SellerEnvironmentEvent 是卖家一次进游戏或挂货时的来源,取自 gate 签名的会话(SessionDetails),不收客户端在请求里自报的。
type SellerEnvironmentEvent struct {
	SellerPlayerID uint64
	OwnerAccount   string
	OwnerRevision  uint64
	IP             string // 公网来源地址,看不到时为空
	DeviceID       string // 设备标识的摘要,没报时为空
	ObservedAtMs   uint64
	// ExistingOnly:没有档案就不登记。进游戏时用:从没卖过东西的人不为此建行,也不留下他的地址和设备。
	ExistingOnly bool
}

// CompletedTradeFact 描述一笔经官方托管真实完成的交易事实。BuyerIP、BuyerDeviceID 是评价那一刻买家会话的来源,只有评价用。
type CompletedTradeFact struct {
	ContractID          uint64
	SellerPlayerID      uint64
	SellerAccount       string
	SellerOwnerRevision uint64
	BuyerPlayerID       uint64
	BuyerAccount        string
	BuyerIP             string
	BuyerDeviceID       string
	AmountMinor         uint64
	SettledAtMs         uint64
}

// SellerReviewRequest 是买家在评价窗口内提交的一次店铺评价。
type SellerReviewRequest struct {
	Trade   CompletedTradeFact
	Rating  SellerReviewRating
	Comment string
}

// SellerReviewRecord 是持久化保存的单笔评价凭证,一张合同最多一条。
type SellerReviewRecord struct {
	ContractID          uint64
	SellerPlayerID      uint64
	SellerOwnerRevision uint64
	BuyerPlayerID       uint64
	BuyerAccount        string
	BuyerIP             string
	BuyerDeviceID       string
	Rating              SellerReviewRating
	CountedForScore     bool // 因同 IP/同设备、防刷分窗口或低于最低计分金额时为 false（留痕但不涨分）
	Comment             string
	CreatedAtMs         uint64
}

// ContractSeller 是一张合同的卖家:角色,以及卖出时持有它的账号与归属修订号。
type ContractSeller struct {
	PlayerID      uint64
	Account       string
	OwnerRevision uint64
}

// SellerCreditRuling 是一次人工改信用的依据:谁、为什么、什么时候,谁批准的。JSON 键名见 ClearedSellerCredit。
type SellerCreditRuling struct {
	AtMs       uint64 `json:"at_ms"`
	Operator   string `json:"operator"`
	Reason     string `json:"reason"`
	Approver   string `json:"approver,omitempty"` // 与 ApprovalID 同空同有:没经双人复核(本机开发)时都为空
	ApprovalID string `json:"approval_id,omitempty"`
}

// replays 表示 r 与早先那一次是同一个批准号:是同一次处置的重放,不再改动。没有批准号的认不出重放。
func (r SellerCreditRuling) replays(earlier SellerCreditRuling) bool {
	return r.ApprovalID != "" && r.ApprovalID == earlier.ApprovalID
}

func (r SellerCreditRuling) String() string {
	return fmt.Sprintf("at_ms=%d operator=%q approval_id=%q", r.AtMs, r.Operator, r.ApprovalID)
}

// SellerViolationRecord 是一条经核实的卖家违约、欺诈或拒付凭证,一张合同最多一条。
type SellerViolationRecord struct {
	ContractID uint64
	Seller     ContractSeller
	Ruling     SellerCreditRuling // 登记的依据
	Revocation SellerCreditRuling // 撤销的依据,AtMs 为 0 表示没有撤销
}

// SellerCreditOutcome 是一次人工改信用的结果。
type SellerCreditOutcome struct {
	Before, After SellerCreditProfile // 这名角色现任的档案,改之前与改之后;不影响现任时两份相同
	// Replayed 非空:同一个批准号早就执行过,这次什么都没改,它是当时记下的依据。
	Replayed *SellerCreditRuling
}

// SellerCreditPolicy 控制防刷分窗口、最低有效计分门槛与异地换机清零后的防突击好评冷静期。
type SellerCreditPolicy struct {
	ReviewWindowMs                  uint64
	PairScoreWindowMs               uint64
	MaxScoredReviewsPerPairInWindow int
	MinScoreAmountMinor             uint64
	// PostEnvChangeScoreCooldownMs 卖家触发异地换机清 0 后的一段防刷分冷静期内，新好评不涨分（0 表示关闭）。
	PostEnvChangeScoreCooldownMs uint64
}

func (p SellerCreditPolicy) normalized() SellerCreditPolicy {
	if p.ReviewWindowMs == 0 {
		p.ReviewWindowMs = DefaultReviewWindowMs
	}
	if p.PairScoreWindowMs == 0 {
		p.PairScoreWindowMs = DefaultPairScoreWindowMs
	}
	if p.MaxScoredReviewsPerPairInWindow <= 0 {
		p.MaxScoredReviewsPerPairInWindow = DefaultMaxScoredPairReviews
	}
	return p
}

// SellerCreditStore 是卖家信用的存储。读档案不用开事务;改动只能在 Tx 或 InTx 给出的 SellerCreditTx 里做。
type SellerCreditStore interface {
	// Profile 读这名角色的档案。没有过成交、评价、违约与环境记录的角色没有档案,回 nil。
	Profile(ctx context.Context, sellerPlayerID uint64) (*SellerCreditProfile, error)
	// Tx 开一笔事务:先按 ID 升序锁住 players 各自的角色护栏行,有一名已删就拒绝,再跑 body。body 可能重跑,先重置自己的输出。
	Tx(ctx context.Context, players []uint64, body func(SellerCreditTx) error) error
	// InTx 并进调用方的事务(合同结案、角色过户)。调用方已锁住卖家的角色护栏行。
	InTx(tx *sql.Tx) SellerCreditTx
}

// SellerCreditTx 是一笔事务里的信用读写。卖家的护栏行已锁住,改同一份档案的人都在那里排队,
// 所以「读档案、算、写整行」不会互相覆盖;评价、违约的去重行与档案同时提交,不会只写进一半。
type SellerCreditTx interface {
	Profile(ctx context.Context, sellerPlayerID uint64) (*SellerCreditProfile, error)
	SaveProfile(ctx context.Context, profile SellerCreditProfile) error
	// ReviewByContract 读这张合同的评价,没有评过回 nil。
	ReviewByContract(ctx context.Context, contractID uint64) (*SellerReviewRecord, error)
	// CountPairScoredReviews 统计窗口内来自同一买家账号、同一买家 IP 或同一买家设备的已计分评价数，防多小号同机/同网刷分。
	// 只看这一任持有者最近的 pairReviewScanRows 条评价。
	CountPairScoredReviews(ctx context.Context, key SellerCreditKey, buyerKey, buyerIP, buyerDeviceID string, sinceMs, nowMs uint64) (int, error)
	SaveReview(ctx context.Context, rec SellerReviewRecord) error
	// ViolationByContract 读这张合同的违约凭证,没有登记过回 nil。
	ViolationByContract(ctx context.Context, contractID uint64) (*SellerViolationRecord, error)
	// SaveViolation 登记一条。这张合同已经有了就报错,不覆盖。
	SaveViolation(ctx context.Context, rec SellerViolationRecord) error
	// SaveRevocation 给这张合同的违约凭证记上撤销的依据,登记时的内容不动。没有登记过、已经撤销过都报错。
	SaveRevocation(ctx context.Context, contractID uint64, ruling SellerCreditRuling) error
	// ForgetBuyer 抹掉这名角色作为买家写过的评价里的账号、IP、设备与评语,合同号与评分留着:角色换主或删除时用。
	// 一单一条,越积越多,所以一次只抹一批还没抹过的,没抹完回 more=true。keepAccount 写的不动:换主时传新主人的账号,删角传空。
	ForgetBuyer(ctx context.Context, buyerPlayerID uint64, keepAccount string) (more bool, err error)
}

// SellerCreditService 维护类店铺卖家信用评分，并在角色官方过户换人时强制清空、异地换陌生新设备时直接清 0 并严格防刷分。
type SellerCreditService struct {
	Store     SellerCreditStore
	Ownership RoleOwnershipLookup
	Policy    SellerCreditPolicy
}

func normalizeEnvToken(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// networkOf 是来源地址所在的网段:IPv4 前 24 位,IPv6 前 48 位,认不出的地址回空。判「换没换地方」按网段比,不按完整地址比:
// 家用宽带重拨、手机流量每次拿到的地址都不同,按完整地址比,卖家在家开一台新电脑就可能被清 0。
func networkOf(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	bits := 24
	if addr.Is6() {
		bits = 48
	}
	network, err := addr.Prefix(bits)
	if err != nil {
		return ""
	}
	return network.String()
}

// rememberRecent 把 value 放到最后(已经有的挪过去),超过 limit 时丢掉最久没用过的。不改传进来的切片;value 为空时原样回。
func rememberRecent(values []string, value string, limit int) []string {
	if value == "" {
		return values
	}
	out := make([]string, 0, len(values)+1)
	for _, v := range values {
		if v != value {
			out = append(out, v)
		}
	}
	out = append(out, value)
	return out[max(0, len(out)-limit):]
}

// mergeRecent 把 newer 依次接到 older 后面,规则同 rememberRecent。
func mergeRecent(older, newer []string, limit int) []string {
	for _, value := range newer {
		older = rememberRecent(older, value, limit)
	}
	return older
}

func newInitialProfile(playerID uint64, account string, revision uint64, changed bool, nowMs uint64) SellerCreditProfile {
	p := SellerCreditProfile{
		SellerPlayerID:   playerID,
		OwnerAccount:     account,
		OwnerRevision:    revision,
		OwnershipChanged: changed,
		EpochStartedAtMs: nowMs,
		CreditScore:      DefaultSellerInitialScore,
		StarRatingTenths: DefaultSellerInitialStarTenths,
		RiskTier:         SellerRiskTierNewOrTransferred,
	}
	if changed {
		p.OwnershipChangedAtMs = nowMs
	}
	return p
}

func recomputeCreditMetrics(p *SellerCreditProfile) {
	baseScore := int64(DefaultSellerInitialScore)
	if p.EnvCreditCleared {
		// 异地陌生新设备触发直接清 0 后，新起点基准为 0（而非回弹到 60），必须重新从 0 积累真实好评。
		baseScore = 0
	}
	score := baseScore +
		int64(p.PositiveReviews)*positiveDelta -
		int64(p.NegativeReviews)*negativePenalty -
		int64(p.ViolationCount)*violationPenalty
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	p.CreditScore = uint32(score)

	totalRated := p.PositiveReviews + p.NeutralReviews + p.NegativeReviews
	if totalRated > 0 {
		p.PositiveRateBps = uint32((p.PositiveReviews * 10000) / totalRated)
	} else {
		p.PositiveRateBps = 0
	}

	if !p.EnvCreditCleared && totalRated == 0 && p.ViolationCount == 0 {
		p.StarRatingTenths = DefaultSellerInitialStarTenths
	} else {
		p.StarRatingTenths = 10 + (p.CreditScore*40+50)/100
	}

	switch {
	case p.ViolationCount > 0 || p.CreditScore < 40:
		p.RiskTier = SellerRiskTierRestricted
	case p.CompletedOrders < 5 || (p.OwnershipChanged && p.CompletedOrders < 10) || (p.EnvCreditCleared && p.CompletedOrders < 10):
		p.RiskTier = SellerRiskTierNewOrTransferred
	case p.CompletedOrders >= 20 && p.CreditScore >= 85 && p.PositiveRateBps >= 9500:
		p.RiskTier = SellerRiskTierTrusted
	default:
		p.RiskTier = SellerRiskTierStandard
	}
}

// epochProfile 给出 revision 这一任持有者的档案。没有档案就按初始信用算一份,只算不写:档案在第一次改动时才落库,
// 查看别人的信用不会给他建行。stored 属于更晚的一任时,这件事是前任的:回现任的档案与 current=false,调用方不能改它。
func epochProfile(stored *SellerCreditProfile, playerID uint64, account string, revision, nowMs uint64) (profile SellerCreditProfile, current bool) {
	switch {
	case stored == nil:
		return newInitialProfile(playerID, account, revision, revision > 1, nowMs), true
	case stored.OwnerRevision > revision:
		return *stored, false
	case stored.OwnerRevision < revision, stored.OwnerAccount != account:
		// 换了人,从初始信用重新积累。修订号没变而账号变了是异常或后台修复,同样按换人处理。
		return newInitialProfile(playerID, account, revision, true, nowMs), true
	}
	return *stored, true
}

func loadEpochProfile(ctx context.Context, credit SellerCreditTx, playerID uint64, account string, revision, nowMs uint64) (profile SellerCreditProfile, current bool, err error) {
	stored, err := credit.Profile(ctx, playerID)
	if err != nil {
		return SellerCreditProfile{}, false, err
	}
	profile, current = epochProfile(stored, playerID, account, revision, nowMs)
	return profile, current, nil
}

// OnCharacterTransferredTx 在过户结案的同一笔事务里把这名角色的信用换成新主人的初始档案(含环境基线与扣分计数)并标记换人重算。
// 一名角色只有一行档案,前任的账号、地址、设备与常用网段随之覆盖掉。他用这名角色写过的评价在这之前已经抹过(ForgetFormerBuyer)。
func (s *SellerCreditService) OnCharacterTransferredTx(ctx context.Context, tx *sql.Tx, playerID uint64, newAccount string, newOwnerRevision uint64, nowMs uint64) error {
	if s == nil || s.Store == nil {
		return errors.New("seller credit store is not wired")
	}
	if playerID == 0 || newAccount == "" || newOwnerRevision == 0 {
		return ErrInvalid
	}
	return s.Store.InTx(tx).SaveProfile(ctx, newInitialProfile(playerID, newAccount, newOwnerRevision, true, nowMs))
}

// ForgetFormerBuyer 在过户提交之后、结案之前抹掉前任用这名角色写过的评价里的个人信息,新主人写的不动。
// 一批一笔事务,抹完才回;中途失败的话已抹的不重来,下一次从剩下的接着抹。角色冻结之后前任写不进新的评价,所以抹得完。
func (s *SellerCreditService) ForgetFormerBuyer(ctx context.Context, playerID uint64, newAccount string) error {
	if s == nil || s.Store == nil {
		return errors.New("seller credit store is not wired")
	}
	if playerID == 0 || newAccount == "" {
		return ErrInvalid
	}
	for more := true; more; {
		if err := s.Store.Tx(ctx, []uint64{playerID}, func(credit SellerCreditTx) (err error) {
			more, err = credit.ForgetBuyer(ctx, playerID, newAccount)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// RecordSellerEnvironment 登记卖家一次来源(网络与设备),在陌生网络上出现陌生设备时把信用清 0(docs/design/jubaozhai-market.md §15.13):
//   - 第一次只记基线;
//   - 用过的设备换到任何网络:不影响,新网段记成常用(坐高铁回家、出差、切 5G / Wi-Fi);
//   - 没见过的设备出现在常用网段:不影响,设备记成常用(家里手机换电脑、在家换新手机);
//   - 没见过的设备出现在没见过的网段(私下卖号、外地借号、盗号换机):成交、好评、中评与信用分清 0,常用设备与网段只留这一次的;
//     差评与违约保留,不让人借换机洗掉黑历史。清掉的留底(Cleared),误清了由 RestoreClearedCredit 补回。
//
// 来源没变时只有一次按主键的读,不开事务。
func (s *SellerCreditService) RecordSellerEnvironment(ctx context.Context, ev SellerEnvironmentEvent) (profile SellerCreditProfile, cleared bool, err error) {
	if s == nil || s.Store == nil {
		return SellerCreditProfile{}, false, errors.New("seller credit service is not wired")
	}
	ip := normalizeEnvToken(ev.IP)
	device := normalizeEnvToken(ev.DeviceID)
	if ev.SellerPlayerID == 0 || ev.OwnerRevision == 0 || ev.OwnerAccount == "" || (ip == "" && device == "") {
		return SellerCreditProfile{}, false, ErrInvalid
	}
	stored, err := s.Store.Profile(ctx, ev.SellerPlayerID)
	if err != nil {
		return SellerCreditProfile{}, false, err
	}
	if stored == nil && ev.ExistingOnly {
		return SellerCreditProfile{}, false, nil
	}
	profile, current := epochProfile(stored, ev.SellerPlayerID, ev.OwnerAccount, ev.OwnerRevision, ev.ObservedAtMs)
	if !current { // 前任的会话迟到了,与现任的信用无关
		return profile, false, nil
	}
	if changed, _ := applyEnvironment(&profile, ip, device, ev.ObservedAtMs); !changed {
		return profile, false, nil
	}
	// 上面是不加锁算的,只用来跳过没变的那些;要写就锁住之后重新读、重新算。
	err = s.Store.Tx(ctx, []uint64{ev.SellerPlayerID}, func(credit SellerCreditTx) error {
		cleared = false
		var current bool
		var loadErr error
		profile, current, loadErr = loadEpochProfile(ctx, credit, ev.SellerPlayerID, ev.OwnerAccount, ev.OwnerRevision, ev.ObservedAtMs)
		if loadErr != nil || !current {
			return loadErr
		}
		var updated bool
		updated, cleared = applyEnvironment(&profile, ip, device, ev.ObservedAtMs)
		if !updated {
			return nil
		}
		return credit.SaveProfile(ctx, profile)
	})
	if err != nil {
		return SellerCreditProfile{}, false, err
	}
	if cleared {
		sellerCreditClearedTotal.Inc()
	}
	return profile, cleared, nil
}

// applyEnvironment 把一次来源记进档案,规则见 RecordSellerEnvironment。updated 表示档案变了要存,cleared 表示这次触发了清 0。
func applyEnvironment(profile *SellerCreditProfile, ip, device string, observedAtMs uint64) (updated, cleared bool) {
	if ip != "" && ip != profile.LastIP {
		profile.LastIP = ip
		updated = true
	}
	if device == "" {
		// 没报设备就不判,也不把这个网段记成常用:只有常用设备才能带进新网段,不然先不报设备登一次、再正常登录就绕过去了。
		return updated, false
	}
	network := networkOf(ip)
	strangeDevice := len(profile.KnownDevices) > 0 && !slices.Contains(profile.KnownDevices, device)
	strangeNetwork := network != "" && len(profile.KnownNetworks) > 0 && !slices.Contains(profile.KnownNetworks, network)
	if strangeDevice && strangeNetwork {
		profile.Cleared.keep(*profile)
		profile.CompletedOrders = 0
		profile.PositiveReviews = 0
		profile.NeutralReviews = 0
		// 刻意不清空 NegativeReviews 与 ViolationCount，防止劣迹账号借异地换机洗白黑历史。
		profile.EnvCreditCleared = true
		profile.EnvResetCount++
		profile.LastEnvChangedAtMs = observedAtMs
		profile.KnownDevices, profile.KnownNetworks = nil, nil
		recomputeCreditMetrics(profile)
		cleared = true
	}
	devices := rememberRecent(profile.KnownDevices, device, maxKnownSellerDevices)
	networks := rememberRecent(profile.KnownNetworks, network, maxKnownSellerNetworks)
	updated = updated || !slices.Equal(devices, profile.KnownDevices) || !slices.Equal(networks, profile.KnownNetworks)
	profile.KnownDevices, profile.KnownNetworks = devices, networks
	return updated, cleared
}

// GetProfile 返回卖家在当前权威持有者周期下的店铺信用档案。
// 每次查询均校验 RoleOwnershipLookup，角色一旦换人立即自动切换到全新清空档案。
// 只读:没有档案的卖家按初始信用算一份回去,不写库。这时不知道当任从哪天开始,时刻给 0,客户端显示成未知,不拿查看的时刻顶替。
func (s *SellerCreditService) GetProfile(ctx context.Context, sellerPlayerID uint64) (SellerCreditProfile, error) {
	if s == nil || s.Store == nil || s.Ownership == nil {
		return SellerCreditProfile{}, errors.New("seller credit service is not wired")
	}
	if sellerPlayerID == 0 {
		return SellerCreditProfile{}, ErrInvalid
	}
	owned, err := s.Ownership.Lookup(ctx, sellerPlayerID)
	if err != nil {
		return SellerCreditProfile{}, err
	}
	if owned == nil || owned.OwnerRevision == 0 || owned.Account == "" {
		return SellerCreditProfile{}, ErrConflict
	}
	stored, err := s.Store.Profile(ctx, sellerPlayerID)
	if err != nil {
		return SellerCreditProfile{}, err
	}
	profile, _ := epochProfile(stored, sellerPlayerID, owned.Account, owned.OwnerRevision, 0)
	return profile, nil
}

// check 核一笔成交事实是否齐全,并拒绝自己买自己的。
func (f CompletedTradeFact) check() error {
	if f.ContractID == 0 || f.SellerPlayerID == 0 || f.BuyerPlayerID == 0 || f.SellerOwnerRevision == 0 || f.SellerAccount == "" {
		return ErrInvalid
	}
	if f.SellerPlayerID == f.BuyerPlayerID || (f.BuyerAccount != "" && f.SellerAccount == f.BuyerAccount) {
		return ErrSelf
	}
	return nil
}

// RecordCompletedTradeTx 在合同结案的同一笔事务里给卖家加一笔真实成交。一张合同从没结案变成结案只发生一次,成交数随它一起提交:
// 不需要按订单去重的行,也不会合同结了、这一笔却没记上。合同属于前任时(角色已过户)不记到现任头上。
func (s *SellerCreditService) RecordCompletedTradeTx(ctx context.Context, tx *sql.Tx, fact CompletedTradeFact) error {
	if s == nil || s.Store == nil {
		return errors.New("seller credit service is not wired")
	}
	if err := fact.check(); err != nil {
		return err
	}
	credit := s.Store.InTx(tx)
	profile, current, err := loadEpochProfile(ctx, credit, fact.SellerPlayerID, fact.SellerAccount, fact.SellerOwnerRevision, fact.SettledAtMs)
	if err != nil || !current {
		return err
	}
	profile.CompletedOrders++
	recomputeCreditMetrics(&profile)
	return credit.SaveProfile(ctx, profile)
}

// SubmitReview 处理买家对已完成托管订单的一次评价：
// - 绑定原成交时的 SellerOwnerRevision，角色过户后的迟到评价只留痕，绝不污染新持有者信用；
// - 禁止同账号自评、禁止重复改评刷分、强制评价窗口期；
// - 防刷分：买卖双方同 IP/同设备、或同一买家账号/IP/设备在 7 天窗口内超限、或低于最低计分金额、或处于换环境后好评冷静期时，一律留痕但不计分。
func (s *SellerCreditService) SubmitReview(ctx context.Context, in SellerReviewRequest, nowMs uint64) (rec SellerReviewRecord, profile SellerCreditProfile, replayed bool, err error) {
	if s == nil || s.Store == nil {
		return SellerReviewRecord{}, SellerCreditProfile{}, false, errors.New("seller credit service is not wired")
	}
	t := in.Trade
	if in.Rating != SellerRatingPositive && in.Rating != SellerRatingNeutral && in.Rating != SellerRatingNegative {
		return SellerReviewRecord{}, SellerCreditProfile{}, false, ErrInvalid
	}
	if err := t.check(); err != nil {
		return SellerReviewRecord{}, SellerCreditProfile{}, false, err
	}
	policy := s.Policy.normalized()
	if nowMs < t.SettledAtMs || nowMs-t.SettledAtMs > policy.ReviewWindowMs {
		return SellerReviewRecord{}, SellerCreditProfile{}, false, ErrEnded
	}
	// 买家的护栏行一起锁:评价行存着他的账号,删角清理跑过之后不能再写进去。
	err = s.Store.Tx(ctx, []uint64{t.SellerPlayerID, t.BuyerPlayerID}, func(credit SellerCreditTx) error {
		var bodyErr error
		rec, profile, replayed, bodyErr = submitReviewTx(ctx, credit, policy, in, nowMs)
		return bodyErr
	})
	if err != nil {
		return SellerReviewRecord{}, SellerCreditProfile{}, false, err
	}
	return rec, profile, replayed, nil
}

func submitReviewTx(ctx context.Context, credit SellerCreditTx, policy SellerCreditPolicy, in SellerReviewRequest, nowMs uint64) (rec SellerReviewRecord, profile SellerCreditProfile, replayed bool, err error) {
	t := in.Trade
	profile, current, err := loadEpochProfile(ctx, credit, t.SellerPlayerID, t.SellerAccount, t.SellerOwnerRevision, nowMs)
	if err != nil {
		return rec, profile, false, err
	}
	prior, err := credit.ReviewByContract(ctx, t.ContractID)
	if err != nil {
		return rec, profile, false, err
	}
	if prior != nil {
		if prior.Rating != in.Rating || prior.BuyerPlayerID != t.BuyerPlayerID || prior.SellerPlayerID != t.SellerPlayerID {
			return rec, profile, false, ErrReplay
		}
		return *prior, profile, true, nil
	}

	buyerKey := t.BuyerAccount
	if buyerKey == "" {
		buyerKey = "player:" + strconv.FormatUint(t.BuyerPlayerID, 10)
	}
	buyerIP := normalizeEnvToken(t.BuyerIP)
	buyerDev := normalizeEnvToken(t.BuyerDeviceID)

	var windowStart uint64
	if nowMs > policy.PairScoreWindowMs {
		windowStart = nowMs - policy.PairScoreWindowMs
	}
	key := SellerCreditKey{SellerPlayerID: t.SellerPlayerID, OwnerRevision: t.SellerOwnerRevision}
	pairCount, err := credit.CountPairScoredReviews(ctx, key, buyerKey, buyerIP, buyerDev, windowStart, nowMs)
	if err != nil {
		return rec, profile, false, err
	}

	// 0) 卖出这一单的主人已经不是现任:只留痕。
	counted := current
	// 1) 买卖双方同 IP 或同设备互评：防自开小号或工作室同机刷分。设备和卖家全部常用设备比;地址只和他最近一次的比,
	// 手机流量的出口地址许多人共用,和他用过的地址都比一遍会误伤真买家。
	if (buyerIP != "" && buyerIP == profile.LastIP) || (buyerDev != "" && slices.Contains(profile.KnownDevices, buyerDev)) {
		counted = false
	}
	// 2) 低于最低计分金额的好评不涨分（防 1 银两刷五星）。
	if in.Rating == SellerRatingPositive && t.AmountMinor < policy.MinScoreAmountMinor {
		counted = false
	}
	// 3) 同一买家账号、同一买家 IP 或同一买家设备在 7 天窗口内超出计分次数上限。
	if pairCount >= policy.MaxScoredReviewsPerPairInWindow {
		counted = false
	}
	// 4) 卖家触发异地换机清 0 后进入防刷分冷静期时，短期突击好评不涨分。
	if in.Rating == SellerRatingPositive && policy.PostEnvChangeScoreCooldownMs > 0 &&
		profile.LastEnvChangedAtMs > 0 && nowMs >= profile.LastEnvChangedAtMs &&
		nowMs-profile.LastEnvChangedAtMs < policy.PostEnvChangeScoreCooldownMs {
		counted = false
	}

	rec = SellerReviewRecord{
		ContractID:          t.ContractID,
		SellerPlayerID:      t.SellerPlayerID,
		SellerOwnerRevision: t.SellerOwnerRevision,
		BuyerPlayerID:       t.BuyerPlayerID,
		BuyerAccount:        buyerKey,
		BuyerIP:             buyerIP,
		BuyerDeviceID:       buyerDev,
		Rating:              in.Rating,
		CountedForScore:     counted,
		Comment:             strings.TrimSpace(in.Comment),
		CreatedAtMs:         nowMs,
	}
	if err := credit.SaveReview(ctx, rec); err != nil {
		return rec, profile, false, err
	}
	if !counted {
		return rec, profile, false, nil
	}
	switch in.Rating {
	case SellerRatingPositive:
		profile.PositiveReviews++
	case SellerRatingNeutral:
		profile.NeutralReviews++
	case SellerRatingNegative:
		profile.NegativeReviews++
	}
	recomputeCreditMetrics(&profile)
	return rec, profile, false, credit.SaveProfile(ctx, profile)
}

// applyRuling 是三种人工改信用的共同外壳:锁住卖家,读出这名角色现任的档案,交给 body 判断、修改与保存。
// current 表示卖出那张合同的人就是现任。
func (s *SellerCreditService) applyRuling(ctx context.Context, seller ContractSeller, ruling SellerCreditRuling, body func(credit SellerCreditTx, current bool, out *SellerCreditOutcome) error) (SellerCreditOutcome, error) {
	if s == nil || s.Store == nil {
		return SellerCreditOutcome{}, errors.New("seller credit service is not wired")
	}
	if seller.PlayerID == 0 || seller.OwnerRevision == 0 || seller.Account == "" || ruling.AtMs == 0 {
		return SellerCreditOutcome{}, ErrInvalid
	}
	var out SellerCreditOutcome
	err := s.Store.Tx(ctx, []uint64{seller.PlayerID}, func(credit SellerCreditTx) error {
		profile, current, err := loadEpochProfile(ctx, credit, seller.PlayerID, seller.Account, seller.OwnerRevision, ruling.AtMs)
		if err != nil {
			return err
		}
		out = SellerCreditOutcome{Before: profile, After: profile}
		return body(credit, current, &out)
	})
	if err != nil {
		return SellerCreditOutcome{}, err
	}
	return out, nil
}

// RecordViolation 给合同的卖家记一次经人工核实的违约、欺诈或恶意拒付:扣信用分、降到受限档,凭证留底。违约的是前任时(角色已过户)
// 只留凭证,不扣现任的分。一张合同最多一条:登记过的拒绝,撤销过的也不能再登记。execute 为 false 时只试算(同样加锁)。
func (s *SellerCreditService) RecordViolation(ctx context.Context, contractID uint64, seller ContractSeller, ruling SellerCreditRuling, execute bool) (SellerCreditOutcome, error) {
	return s.applyRuling(ctx, seller, ruling, func(credit SellerCreditTx, current bool, out *SellerCreditOutcome) error {
		prior, err := credit.ViolationByContract(ctx, contractID)
		switch {
		case err != nil:
			return err
		case prior != nil && ruling.replays(prior.Ruling):
			out.Replayed = &prior.Ruling
			return nil
		case prior != nil && prior.Revocation.AtMs != 0:
			return notAllowed("the violation of contract %d was recorded and then revoked (%s), one contract takes at most one", contractID, prior.Revocation)
		case prior != nil:
			return notAllowed("a violation is already recorded for contract %d (%s), one contract takes at most one", contractID, prior.Ruling)
		}
		if current {
			out.After.ViolationCount++
			recomputeCreditMetrics(&out.After)
		}
		if !execute {
			return nil
		}
		if err := credit.SaveViolation(ctx, SellerViolationRecord{ContractID: contractID, Seller: seller, Ruling: ruling}); err != nil || !current {
			return err
		}
		return credit.SaveProfile(ctx, out.After)
	})
}

// RevokeViolation 撤销登记错的那一次违约:凭证留着,标上撤销的依据;当初扣的是现任,就把那一次还给他。前任的(角色已过户)不动现任的分。
// 登记之后合同的卖家又改绑过(redirect)的,也没有谁的分要还:改绑只在原来那名角色已换主、已删之后才做。
func (s *SellerCreditService) RevokeViolation(ctx context.Context, contractID uint64, seller ContractSeller, ruling SellerCreditRuling, execute bool) (SellerCreditOutcome, error) {
	return s.applyRuling(ctx, seller, ruling, func(credit SellerCreditTx, current bool, out *SellerCreditOutcome) error {
		violation, err := credit.ViolationByContract(ctx, contractID)
		switch {
		case err != nil:
			return err
		case violation == nil:
			return notAllowed("no violation is recorded for contract %d", contractID)
		case ruling.replays(violation.Revocation):
			out.Replayed = &violation.Revocation
			return nil
		case violation.Revocation.AtMs != 0:
			return notAllowed("the violation of contract %d is already revoked (%s)", contractID, violation.Revocation)
		}
		counted := current && violation.Seller == seller && out.Before.ViolationCount > 0
		if counted {
			out.After.ViolationCount--
			recomputeCreditMetrics(&out.After)
		}
		if !execute {
			return nil
		}
		if err := credit.SaveRevocation(ctx, contractID, ruling); err != nil || !counted {
			return err
		}
		return credit.SaveProfile(ctx, out.After)
	})
}

// RestoreClearedCredit 把误清的信用补回去,用在核实过这一任从头到尾是同一个人之后(换了设备又搬了家、运营商改了地址段)。
// 清掉的成交、好评、中评加回现在的数目,信用分重新从 60 分的基准算,冷静期结束;原来的常用设备与网段也并回来,
// 不然他一用回旧设备又会被清一次。差评与违约从没清过,不动。
// resetCount 是操作人看过的清 0 次数:之后又清过一次,来的可能已经是别人,要重新核实。
func (s *SellerCreditService) RestoreClearedCredit(ctx context.Context, seller ContractSeller, resetCount uint64, ruling SellerCreditRuling, execute bool) (SellerCreditOutcome, error) {
	return s.applyRuling(ctx, seller, ruling, func(credit SellerCreditTx, current bool, out *SellerCreditOutcome) error {
		cleared := out.Before.Cleared
		switch {
		case !current:
			return notAllowed("role %d has changed hands since this contract, start from a contract sold by its current owner", seller.PlayerID)
		case ruling.replays(cleared.LastRestore):
			out.Replayed = &cleared.LastRestore
			return nil
		case !out.Before.EnvCreditCleared:
			return notAllowed("the credit of seller %d is not cleared", seller.PlayerID)
		case out.Before.EnvResetCount != resetCount:
			return fmt.Errorf("%w (the credit of seller %d has been cleared %d times, the operator reviewed %d)", ErrManualVersionChanged, seller.PlayerID, out.Before.EnvResetCount, resetCount)
		}
		profile := &out.After
		profile.CompletedOrders += cleared.CompletedOrders
		profile.PositiveReviews += cleared.PositiveReviews
		profile.NeutralReviews += cleared.NeutralReviews
		profile.KnownDevices = mergeRecent(cleared.KnownDevices, profile.KnownDevices, maxKnownSellerDevices)
		profile.KnownNetworks = mergeRecent(cleared.KnownNetworks, profile.KnownNetworks, maxKnownSellerNetworks)
		profile.EnvCreditCleared, profile.LastEnvChangedAtMs = false, 0
		profile.Cleared = ClearedSellerCredit{LastRestore: ruling}
		recomputeCreditMetrics(profile)
		if !execute {
			return nil
		}
		return credit.SaveProfile(ctx, *profile)
	})
}

func noOpenViolation(contractID uint64) error {
	return fmt.Errorf("contract %d has no violation record left to revoke", contractID)
}

// EnvResetCount 不加锁读这名角色这一任被清 0 的次数,没有档案回 0。给操作人看,补回时要原样带回来。
func (s *SellerCreditService) EnvResetCount(ctx context.Context, sellerPlayerID uint64) (uint64, error) {
	if s == nil || s.Store == nil {
		return 0, errors.New("seller credit service is not wired")
	}
	profile, err := s.Store.Profile(ctx, sellerPlayerID)
	if err != nil || profile == nil {
		return 0, err
	}
	return profile.EnvResetCount, nil
}

// MemorySellerCreditStore 是线程安全的内存实现，供单元测试与隔离原型演练使用。Tx 之间互斥,不回滚。
type MemorySellerCreditStore struct {
	txMu       sync.Mutex
	mu         sync.Mutex
	profiles   map[uint64]SellerCreditProfile
	reviews    map[uint64]SellerReviewRecord
	violations map[uint64]SellerViolationRecord
}

func NewMemorySellerCreditStore() *MemorySellerCreditStore {
	return &MemorySellerCreditStore{
		profiles:   map[uint64]SellerCreditProfile{},
		reviews:    map[uint64]SellerReviewRecord{},
		violations: map[uint64]SellerViolationRecord{},
	}
}

func (m *MemorySellerCreditStore) Tx(_ context.Context, _ []uint64, body func(SellerCreditTx) error) error {
	m.txMu.Lock()
	defer m.txMu.Unlock()
	return body(m)
}

func (m *MemorySellerCreditStore) InTx(*sql.Tx) SellerCreditTx { return m }

func (m *MemorySellerCreditStore) Profile(_ context.Context, sellerPlayerID uint64) (*SellerCreditProfile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.profiles[sellerPlayerID]
	if !ok {
		return nil, nil
	}
	return &p, nil
}

func (m *MemorySellerCreditStore) SaveProfile(_ context.Context, profile SellerCreditProfile) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.profiles[profile.SellerPlayerID] = profile
	return nil
}

func (m *MemorySellerCreditStore) ReviewByContract(_ context.Context, contractID uint64) (*SellerReviewRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.reviews[contractID]
	if !ok {
		return nil, nil
	}
	return &r, nil
}

func (m *MemorySellerCreditStore) CountPairScoredReviews(_ context.Context, key SellerCreditKey, buyerKey, buyerIP, buyerDeviceID string, sinceMs, nowMs uint64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, r := range m.reviews {
		if r.SellerPlayerID != key.SellerPlayerID || r.SellerOwnerRevision != key.OwnerRevision ||
			!r.CountedForScore || r.CreatedAtMs < sinceMs || r.CreatedAtMs > nowMs {
			continue
		}
		sameBuyer := r.BuyerAccount == buyerKey ||
			(buyerIP != "" && r.BuyerIP != "" && r.BuyerIP == buyerIP) ||
			(buyerDeviceID != "" && r.BuyerDeviceID != "" && r.BuyerDeviceID == buyerDeviceID)
		if sameBuyer {
			count++
		}
	}
	return count, nil
}

func (m *MemorySellerCreditStore) SaveReview(_ context.Context, rec SellerReviewRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reviews[rec.ContractID] = rec
	return nil
}

func (m *MemorySellerCreditStore) ForgetBuyer(_ context.Context, buyerPlayerID uint64, keepAccount string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	forgotten := 0
	for contractID, r := range m.reviews {
		if r.BuyerPlayerID != buyerPlayerID || r.BuyerAccount == "" || r.BuyerAccount == keepAccount {
			continue
		}
		if forgotten == rolefence.PurgeBatchRows {
			return true, nil
		}
		r.BuyerAccount, r.BuyerIP, r.BuyerDeviceID, r.Comment = "", "", "", ""
		m.reviews[contractID] = r
		forgotten++
	}
	return false, nil
}

func (m *MemorySellerCreditStore) ViolationByContract(_ context.Context, contractID uint64) (*SellerViolationRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.violations[contractID]
	if !ok {
		return nil, nil
	}
	return &v, nil
}

func (m *MemorySellerCreditStore) SaveViolation(_ context.Context, rec SellerViolationRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.violations[rec.ContractID]; exists {
		return fmt.Errorf("contract %d already has a violation record", rec.ContractID)
	}
	m.violations[rec.ContractID] = rec
	return nil
}

func (m *MemorySellerCreditStore) SaveRevocation(_ context.Context, contractID uint64, ruling SellerCreditRuling) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, exists := m.violations[contractID]
	if !exists || rec.Revocation.AtMs != 0 {
		return noOpenViolation(contractID)
	}
	rec.Revocation = ruling
	m.violations[contractID] = rec
	return nil
}
