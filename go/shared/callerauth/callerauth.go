// Package callerauth 给 gate 发往 Go 服务的**会话身份声明**(x-session-detail-bin)加签名闸门。
//
// 使用方:login 自己的适配器(go/login/internal/logic/pkg/callerauth),以及在线域
// chat / friend / guild / trade / match / mail / rank 经 GateInterceptor 装配的同一验签器。
// 在线域的原账号只认验签原件里的 authenticated_account(shared/roleidentity 的入口准入 EntryInterceptor
// 与 SessionOwnership 只读验签原件),不读登录 Redis。整条链路见 docs/design/gate-online-identity.md。
//
// # 修的是什么洞
//
// 各服务原本从 gRPC metadata 取 `x-session-detail-bin`,
// base64 解码 + proto.Unmarshal 成 SessionDetails 之后**直接写进 ctx 当可信
// 身份用**,全程没有任何校验。后果:任何能连到服务 gRPC 端口的进程
// (同集群里任意 Pod、任意被攻陷的边车、任意能穿到内网的人)都可以自称是
// 任意会话的任意玩家,进而调 Disconnect / LeaveGame / EnterGame 或在线业务操纵别人的档。
// 这不是「缺一层防御」,是**根本没有认证**。
//
// # 修法
//
// gate 必须用自己的 Ed25519 私钥(RFC 8032)对身份声明签名,验证方只持公钥。
// 公钥签不出名:任何一个验证方被攻破,都冒充不了 gate 去调别的服务
// (2026-11-11 起;之前是全体共用一把 HMAC 密钥,见 docs/design/gate-online-identity.md §10.1)。
// canonical 串把下面这些全绑进去,少一样都会留下可利用的缝:
//
//	行1  版本前缀      钉死算法与串格式,将来换版本不会被降级重放
//	行2  调用方标识    知道是谁在声明(可选白名单)
//	行3  目标方法全名  防「拿 Disconnect 的签名去调 EnterGame」的跨方法重放
//	行4  主体摘要      sha256(SessionDetails 原始字节),绑死声明的是哪个会话/玩家
//	行5  毫秒时间戳    配合 MaxClockSkew 划出重放时间窗
//	行6  随机 nonce    时间窗内的重放由 nonce 表拦掉
//
// 具体串形(LF 分隔,**末尾无换行**):
//
//	mmorpg-gate-identity/v2\n
//	<caller>\n
//	<fullMethod>\n
//	<lowercase-hex(sha256(subject))>\n
//	<timestampMs 十进制>\n
//	<nonce>
//
//	signature = lowercase-hex( Ed25519-Sign(gate 私钥, canonical) )   // 64 字节,128 个十六进制字符
//
// 密钥:gate 读 SigningKeyEnv(32 字节种子),验证方读 PublicKeysEnv(公钥列表,轮换期新旧并列),见 keys.go。
//
// # 上游怎么接(cpp gate / Java gateway 照这个实现)
//
// 除既有的 `x-session-detail-bin` 外,再挂四个纯 ASCII 的 metadata:
//
//	x-caller-id     调用方标识,如 "gate"
//	x-caller-ts     毫秒时间戳,十进制
//	x-caller-nonce  每次调用现取的随机串(建议 16 字节随机数转 hex)
//	x-caller-sig    上面 canonical 串的 Ed25519 签名,十六进制小写
//
// ⚠️ `x-session-detail-bin` 的取值口径**保持不动**:仍然是
// base64(SessionDetails 序列化字节)。gRPC 对 `-bin` 后缀的 key 自己还会再套
// 一层 base64,所以线上实际是双层编码 —— 这是既有行为,别去「优化」它,
// 改了会和 cpp gate 对不上。canonical 里的 subject 用的是**解码后的原始
// proto 字节**,签验双方各自在自己这侧拿到的都是同一串字节。
//
// # 边界
//
// nonce 表是**进程内**的。多副本部署时,理论上同一条签名可以在时间窗内
// 重放到另一个副本。这里刻意不上共享 nonce 存储:每个 RPC 加一次 Redis 往返会把
// 热路径的 P99 直接抬上去,而时间窗(默认 30s)+ 方法绑定 + 主体绑定
// 已经把可利用面压到「同一条签名在 30s 内对另一个副本重复同一个方法同一个
// 会话」。前提是先截获签名头,这一面在网络层闭合(Pod 间透明加密与端口白名单,
// docs/design/gate-online-identity.md §10.2、§10.3),不在签名上加层。
package callerauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// canonicalVersion 是 canonical 串的第一行,钉死串格式与算法。
// 换算法必须换这个前缀,让旧签名验不过去,免得被降级重放:v1 是 HMAC-SHA256(已删除),
// v2 是 Ed25519。C++ gate(cpp/libs/engine/core/security/caller_auth.h)写的是同一条字面量。
const canonicalVersion = "mmorpg-gate-identity/v2"

// gRPC metadata key。全小写 —— gRPC 会把 key 统一小写,写成大写会取不到。
const (
	// MetaSessionDetail 是既有的身份声明载体,取值 = base64(SessionDetails 字节)。
	MetaSessionDetail = "x-session-detail-bin"
	// MetaCaller 是调用方标识。
	MetaCaller = "x-caller-id"
	// MetaTimestamp 是毫秒时间戳(十进制)。
	MetaTimestamp = "x-caller-ts"
	// MetaNonce 是本次调用的随机串。
	MetaNonce = "x-caller-nonce"
	// MetaSignature 是 canonical 串的 Ed25519 签名,十六进制小写(128 个字符)。
	MetaSignature = "x-caller-sig"
)

// nonce 长度约束。太短会让 nonce 空间小到能撞、也能被穷举预占;
// 太长白占 nonce 表内存。16~128 个可见字符是个宽松又够用的区间。
const (
	minNonceLen = 16
	maxNonceLen = 128
)

// 校验失败的原因。全部导出是为了让拦截器能按原因打不同的日志/指标,
// 也让测试能精确断言到底是哪一步拒的。
var (
	ErrMissingCaller    = errors.New("missing caller identity x-caller-id")
	ErrCallerNotAllowed = errors.New("caller not in the AllowedCallers allowlist")
	ErrMissingSignature = errors.New("identity claim has no signature")
	ErrBadSignature     = errors.New("signature verification failed")
	ErrBadTimestamp     = errors.New("timestamp format invalid")
	ErrClockSkew        = errors.New("timestamp outside the allowed skew window")
	ErrBadNonce         = errors.New("nonce missing or length invalid")
	ErrReplay           = errors.New("nonce already used (replay)")
	ErrBadPayload       = errors.New("identity claim cannot be decoded")
)

// Reason 把一个错误压成**低基数**的指标 label。
// 绝不能把原始错误信息当 label(基数会炸,仓库 CLAUDE.md §9)。
func Reason(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrMissingCaller):
		return "missing_caller"
	case errors.Is(err, ErrCallerNotAllowed):
		return "caller_not_allowed"
	case errors.Is(err, ErrMissingSignature):
		return "missing_signature"
	case errors.Is(err, ErrBadSignature):
		return "bad_signature"
	case errors.Is(err, ErrBadTimestamp):
		return "bad_timestamp"
	case errors.Is(err, ErrClockSkew):
		return "clock_skew"
	case errors.Is(err, ErrBadNonce):
		return "bad_nonce"
	case errors.Is(err, ErrReplay):
		return "replay"
	case errors.Is(err, ErrBadPayload):
		return "bad_payload"
	default:
		return "other"
	}
}

// Signer 是签名侧只需要的能力:对 canonical 串出签名。生产里唯一的签名方是 C++ gate;
// Go 侧的实现(Ed25519Signer)只给测试与密钥工具用,Go 服务都不持私钥。
type Signer interface {
	Sign(data []byte) []byte
}

// KeySet 是验签侧只需要的能力:用公钥集合核一条签名,轮换期集合里新旧公钥并列(PublicKeys 实现了它)。
// 验证方只持公钥,持公钥签不出名,这是 2026-11-11 换掉共用 HMAC 密钥的原因(gate-online-identity.md §10.1)。
type KeySet interface {
	Verify(signature, data []byte) bool
}

// Canonical 拼出待签名串。签验两侧必须逐字节一致,所以它是这个包里
// **唯一**允许出现串格式知识的地方。
//
// subject 传 SessionDetails 的**原始序列化字节**(不是 base64 文本)。
func Canonical(caller, fullMethod string, subject []byte, timestampMs int64, nonce string) []byte {
	sum := sha256.Sum256(subject)
	var b strings.Builder
	b.Grow(len(canonicalVersion) + len(caller) + len(fullMethod) + len(nonce) + 96)
	b.WriteString(canonicalVersion)
	b.WriteByte('\n')
	b.WriteString(caller)
	b.WriteByte('\n')
	b.WriteString(fullMethod)
	b.WriteByte('\n')
	b.WriteString(hex.EncodeToString(sum[:]))
	b.WriteByte('\n')
	b.WriteString(strconv.FormatInt(timestampMs, 10))
	b.WriteByte('\n')
	b.WriteString(nonce)
	return []byte(b.String())
}

// SignCanonical 算出可以直接放进 x-caller-sig 的十六进制小写签名。
func SignCanonical(s Signer, caller, fullMethod string, subject []byte, timestampMs int64, nonce string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("callerauth: no key available for signing")
	}
	mac := s.Sign(Canonical(caller, fullMethod, subject, timestampMs, nonce))
	if len(mac) == 0 {
		return "", fmt.Errorf("callerauth: key not configured, refusing to sign with an empty key")
	}
	return hex.EncodeToString(mac), nil
}

// NewNonce 生成一个 32 字符的十六进制 nonce(16 字节随机)。
// 用 crypto/rand:nonce 可预测等于重放防线作废。
func NewNonce() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("callerauth: generate nonce failed: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// NowMillis 是签名时间戳的取值口径,单独抽出来免得两侧各写一份。
func NowMillis() int64 { return time.Now().UnixMilli() }

// encodeSubject 把 SessionDetails 原始字节编成 x-session-detail-bin 的取值。
// 口径必须与拦截器的解码侧完全对称(标准 base64,带 padding)。
func encodeSubject(subject []byte) string {
	return base64.StdEncoding.EncodeToString(subject)
}

// formatMillis 是 x-caller-ts 的取值口径:十进制、无前导零、无单位后缀。
func formatMillis(ms int64) string { return strconv.FormatInt(ms, 10) }
