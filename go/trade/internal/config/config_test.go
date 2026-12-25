package config

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	basepb "proto/common/base"
	"shared/clusterredis"
	"shared/currencytype"
	"shared/playerredis"
	"trade/internal/data"

	"github.com/zeromicro/go-zero/core/conf"
	"github.com/zeromicro/go-zero/core/service"
	"github.com/zeromicro/go-zero/zrpc"
)

const etcYaml = "../../etc/trade.yaml"

// TestEtcYamlContractValues 钉住 etc/trade.yaml 的关键值。段名 / 键名写错时 go-zero 会静默保持零值
// (例如 IdSegment 拼错 → 号段悄悄关掉),这里是编译进测试二进制的第二道网。
func TestEtcYamlContractValues(t *testing.T) {
	var c Config
	if err := conf.Load(etcYaml, &c); err != nil {
		t.Fatalf("load %s: %v", etcYaml, err)
	}
	if c.Name != "trade.rpc" {
		t.Errorf("Name = %q, want trade.rpc", c.Name)
	}
	if _, port, err := c.ListenHostPort(); err != nil || port != 50800 {
		t.Errorf("ListenOn = %q (port=%d err=%v), want port 50800", c.ListenOn, port, err)
	}
	if c.Etcd.Key != "" {
		t.Errorf("Etcd.Key = %q, want empty (D-13)", c.Etcd.Key)
	}
	if c.Timeout < MinRpcTimeoutMs || c.Timeout > MaxRpcTimeoutMs {
		t.Errorf("Timeout = %d, want [%d, %d]", c.Timeout, MinRpcTimeoutMs, MaxRpcTimeoutMs)
	}
	if c.MetricsListenAddr != ":9230" {
		t.Errorf("MetricsListenAddr = %q, want :9230", c.MetricsListenAddr)
	}
	if c.Mode != service.DevMode {
		t.Errorf("Mode = %q, want dev (go-zero 默认 pro 会让 SeedListing 在本地不可用)", c.Mode)
	}
	if c.ZoneId != 1 {
		t.Errorf("ZoneId = %d, want 1", c.ZoneId)
	}
	if c.DataServiceRpc.Etcd.Key != "dataservice.rpc" {
		t.Errorf("DataServiceRpc.Etcd.Key = %q, want dataservice.rpc", c.DataServiceRpc.Etcd.Key)
	}
	if !c.DataServiceRpc.NonBlock {
		t.Error("DataServiceRpc.NonBlock must be true: 建客户端不等 data_service,有上限的等待在 svc.LoadMergedZones")
	}
	if !c.IdSegment.Enabled {
		t.Errorf("IdSegment = %+v, want Enabled=true", c.IdSegment)
	}
	if c.Market.Scope != ScopeGlobal {
		t.Errorf("Market.Scope = %q, want global: opening the asset channel refuses a per-zone market", c.Market.Scope)
	}
	if c.Market.MaxPageSize != 20 || c.Market.DefaultPageSize != 20 || c.Market.MaxPage != 100 ||
		c.Market.MaxFavoritesPerPlayer != 100 {
		t.Errorf("Market = %+v, want 20/20/100/100", c.Market)
	}
	if c.MySQL.DBName != data.DatabaseName {
		t.Errorf("MySQL.DBName = %q, want %q", c.MySQL.DBName, data.DatabaseName)
	}
	if c.AutoMigrateRequested() {
		t.Error("本地dev也必须显式迁移，常驻默认仅核对表结构")
	}
	// 唤醒频道与选主锁在控制集群上(没写 PlayerRedis 时位置键 player:{id}:location 也在这里,DB 0)。
	// 段名写错会被 go-zero 当未知键忽略 → Addrs 空 → Validate 拒绝起服,这里先在测试里点名。
	if len(c.ControlRedis.Addrs) == 0 {
		t.Error("ControlRedis.Addrs 为空:段名写错(必须逐字是 ControlRedis)或整段漏写")
	}
	if c.ControlRedis.DB != 0 {
		t.Errorf("ControlRedis.DB = %d, want 0(位置键所在库;Redis Cluster 只有 DB 0)", c.ControlRedis.DB)
	}
	// 连接池上限要显式写正整数:k8s_deploy.ps1 把它镜像进 ConfigMap 并要求正整数,Redis 连接总账读同一个键。
	if c.ControlRedis.PoolSizePerNode <= 0 {
		t.Errorf("ControlRedis.PoolSizePerNode = %d, want > 0(Redis 连接总账按它记账)", c.ControlRedis.PoolSizePerNode)
	}
	// 资产通道默认关闭,本地这份也不例外 —— 这份 yaml 是最容易被整份抄去别的环境的一份。
	// 要在本机验托管时才临时改 true,并先让 start_game.ps1 注入两把开发密钥;
	// 改完记得改回来,否则这条断言会红(这就是它存在的目的:让"开着"必须是一次自觉的决定)。
	if c.AssetOp.Enabled {
		t.Error("AssetOp.Enabled 必须是 false:资产通道默认关闭,本地 yaml 被整份抄走也带不走一个打开的开关")
	}
	if c.AssetOp.SecretEnv != AssetOpSecretEnvPrefix+"TRADE" {
		t.Errorf("AssetOp.SecretEnv = %q, want %sTRADE(段名 / 键名写错会被 go-zero 当未知键忽略)",
			c.AssetOp.SecretEnv, AssetOpSecretEnvPrefix)
	}
	if c.AssetOp.Secret != "" {
		t.Error("AssetOp.Secret 必须留空:密钥只从环境变量读,绝不进仓库")
	}
	// 悬赏求书求购单随资产通道一起缺省关闭;表目录键写错会被 go-zero 当未知键忽略、落回缺省值,这里点名。
	if c.Commerce.WantedSkillBook.Enabled {
		t.Error("Commerce.WantedSkillBook.Enabled 必须是 false:它依赖默认关闭的资产通道")
	}
	if c.TableDir != "../../generated/tables" {
		t.Errorf("TableDir = %q, want ../../generated/tables(与 match / mail 同一个导表产物目录)", c.TableDir)
	}
}

// 悬赏求书求购单(kind 7)开关的两个前提:资产通道开着、有表目录;关着时两样都不查。
func TestWantedSkillBookRequiresAssetChannelAndTables(t *testing.T) {
	c := validConfig()
	c.Commerce.WantedSkillBook.Enabled = true
	c.TableDir = "../../generated/tables"
	if c.Validate() == nil {
		t.Fatal("资产通道关着时不得打开求购单:悬赏银两和书都托管不了")
	}
	c.AssetOp = AssetOpConf{Enabled: true, SecretEnv: AssetOpSecretEnvPrefix + "TRADE"}
	if err := c.Validate(); err != nil {
		t.Fatalf("资产通道开着、有表目录应通过校验: %v", err)
	}
	c.TableDir = " "
	if c.Validate() == nil {
		t.Fatal("没有表目录不得打开求购单:发榜校验不了技能")
	}
	c.Commerce.WantedSkillBook.Enabled = false
	c.AssetOp = AssetOpConf{}
	if err := c.Validate(); err != nil {
		t.Fatalf("求购单关着时不查资产通道与表目录: %v", err)
	}
}

// TestEtcYamlHasNoAssetOpSecretValue 机械守住"密钥不进仓库":yaml 里只许出现**变量名**,
// 不许出现 `Secret:` 这个键。Validate 会在运行期拒启,这里让它在测试期就红 ——
// 密钥一旦提交进 git 历史,删掉一行是补不回来的。
func TestEtcYamlHasNoAssetOpSecretValue(t *testing.T) {
	raw, err := os.ReadFile(etcYaml)
	if err != nil {
		t.Fatalf("read %s: %v", etcYaml, err)
	}
	if regexp.MustCompile(`(?m)^\s*Secret:`).MatchString(string(raw)) {
		t.Error("yaml 里出现了 `Secret:` 键:资产通道密钥只能由部署侧经环境变量注入(§4.32)")
	}
	if !regexp.MustCompile(`(?m)^AssetOp:`).MatchString(string(raw)) {
		t.Error("缺少顶层 `AssetOp:` 段:三处键名(yaml / config.go / k8s ConfigMap)必须逐字一致")
	}
}

// TestAssetOpSectionAbsentMeansDisabled 钉住"整段缺失 = 关闭"。
//
// 这是整个默认关闭机制的地基:go-zero 不会下钻一个整段 optional 且未出现的嵌套结构,
// 所以 AssetOp 段没写时 Enabled 就是零值 false。SchemaConf.AutoMigrate 正是被这条坑过
// (才改用 *bool),这里反过来依赖它 —— 依赖就要有测试钉住,否则哪天换了加载器,
// "没配置"会静默变成"开着"。
func TestAssetOpSectionAbsentMeansDisabled(t *testing.T) {
	raw, err := os.ReadFile(etcYaml)
	if err != nil {
		t.Fatalf("read %s: %v", etcYaml, err)
	}
	// 去掉 `AssetOp:` 与它下面的缩进行;段上方的注释是顶格 `#`,留着无害。
	stripped := regexp.MustCompile(`(?m)^AssetOp:\r?\n(?:[ \t]+.*\r?\n?)*`).ReplaceAllString(string(raw), "")
	if strings.Contains(stripped, "\nAssetOp:") || strings.HasPrefix(stripped, "AssetOp:") {
		t.Fatal("AssetOp 段没被去干净,本用例失去意义")
	}

	path := filepath.Join(t.TempDir(), "trade.yaml")
	if err := os.WriteFile(path, []byte(stripped), 0o600); err != nil {
		t.Fatalf("write temp yaml: %v", err)
	}
	var c Config
	if err := conf.Load(path, &c); err != nil {
		t.Fatalf("缺 AssetOp 段的配置必须能加载(整段可缺失): %v", err)
	}
	if c.AssetOp.Enabled {
		t.Error("没写 AssetOp 段时 Enabled 必须是 false")
	}
}

// TestEtcYamlZoneRewriteAnchors 钉住 go_services.ps1 -Zone 改写依赖的 yaml 形状(契约 §7):
// 顶层单行 ListenOn / MetricsListenAddr,且文件里第一处(也是唯一一处)ZoneId 是顶层键。
// 形状一变,派生 yaml 就静默不位移端口 / 不改 zone。
func TestEtcYamlZoneRewriteAnchors(t *testing.T) {
	raw, err := os.ReadFile(etcYaml)
	if err != nil {
		t.Fatalf("read %s: %v", etcYaml, err)
	}
	text := string(raw)

	if !regexp.MustCompile(`(?m)^ListenOn:\s*[^:\s]+:\d+\s*$`).MatchString(text) {
		t.Error("缺少顶层单行 `ListenOn: host:port`")
	}
	if !regexp.MustCompile(`(?m)^MetricsListenAddr:\s*"?[^:"\s]*:9230"?\s*$`).MatchString(text) {
		t.Error("缺少顶层单行 `MetricsListenAddr: \":9230\"`")
	}
	// 缩进组只收空格 / 制表符:写成 \s* 会在多行模式下跨过前一个空行吞进换行符,把顶层键误判成嵌套键。
	zoneLines := regexp.MustCompile(`(?m)^([ \t]*)ZoneId:[ \t]*\d+[ \t]*\r?$`).FindAllStringSubmatch(text, -1)
	if len(zoneLines) != 1 {
		t.Fatalf("ZoneId 应只出现一次,实际 %d 次", len(zoneLines))
	}
	if zoneLines[0][1] != "" {
		t.Error("唯一的 ZoneId 必须是顶层键(-Zone 只改写第一处 ZoneId)")
	}
	// 顶层不许出现名为 Redis 的段:zrpc.RpcServerConf 已经有同名字段,conf.MustLoad 会直接报
	// "conflict key Redis" 起不来。控制集群一律写成 ControlRedis(与 config.Config 同名)。
	if regexp.MustCompile(`(?m)^Redis:`).MatchString(text) {
		t.Error("顶层不能有 `Redis:` 段:与 zrpc.RpcServerConf 的同名字段冲突,加载期报 conflict key Redis")
	}
	if !regexp.MustCompile(`(?m)^ControlRedis:`).MatchString(text) {
		t.Error("缺少顶层 `ControlRedis:` 段:资产通道订阅落地唤醒,没写 PlayerRedis 时还按 player:{id}:location 定位玩家所在 scene")
	}
}

// validConfig 是一份能通过 Validate 的最小配置,负向用例在它上面逐项改坏。
func validConfig() Config {
	c := Config{
		ZoneId:   1,
		LeaseTTL: 60,
		MySQL: MySQLConf{
			Host: "127.0.0.1:3306", User: "appuser", DBName: data.DatabaseName,
			MaxOpenConn: 20, MaxIdleConn: 5,
		},
		DataServiceRpc: zrpc.RpcClientConf{Target: "127.0.0.1:9000"},
		Market: MarketConf{
			Scope: ScopeGlobal, DefaultPageSize: 20, MaxPageSize: 20, MaxPage: 100, MaxFavoritesPerPlayer: 100,
		},
		// 控制集群必填:资产通道订阅落地唤醒,没写 PlayerRedis 时还靠 player:{id}:location 找玩家所在 scene。
		ControlRedis: clusterredis.Config{Addrs: []string{"127.0.0.1:6379"}},
	}
	c.ListenOn = "127.0.0.1:50800"
	c.Timeout = 4000
	c.Etcd.Hosts = []string{"127.0.0.1:2379"}
	c.IdSegment.Enabled = true
	return c
}

func TestValidate(t *testing.T) {
	base := validConfig()
	if err := base.Validate(); err != nil {
		t.Fatalf("基准配置应通过校验: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(c *Config)
	}{
		{"ZoneId=0", func(c *Config) { c.ZoneId = 0 }},
		{"ListenOn 为空", func(c *Config) { c.ListenOn = "" }},
		{"ListenOn 端口非法", func(c *Config) { c.ListenOn = "127.0.0.1:0" }},
		{"Timeout=0", func(c *Config) { c.Timeout = 0 }},
		{"Timeout<1000", func(c *Config) { c.Timeout = 999 }},
		{"Timeout>4000", func(c *Config) { c.Timeout = 4001 }},
		{"Etcd.Hosts 为空", func(c *Config) { c.Etcd.Hosts = nil }},
		{"Etcd.Key 非空", func(c *Config) { c.Etcd.Key = "trade.rpc" }},
		{"LeaseTTL=0", func(c *Config) { c.LeaseTTL = 0 }},
		{"MySQL.Host 为空", func(c *Config) { c.MySQL.Host = "" }},
		{"MySQL.User 为空", func(c *Config) { c.MySQL.User = "" }},
		{"MySQL.DBName 为空", func(c *Config) { c.MySQL.DBName = "" }},
		{"MySQL.DBName 指向别的库", func(c *Config) { c.MySQL.DBName = "mmorpg" }},
		{"MySQL.MaxOpenConn=0", func(c *Config) { c.MySQL.MaxOpenConn = 0 }},
		{"DataServiceRpc 无目标", func(c *Config) { c.DataServiceRpc = zrpc.RpcClientConf{} }},
		{"IdSegment 未启用", func(c *Config) { c.IdSegment.Enabled = false }},
		{"Market.Scope 为空", func(c *Config) { c.Market.Scope = "" }},
		{"Market.Scope 未知", func(c *Config) { c.Market.Scope = "region" }},
		{"DefaultPageSize=0", func(c *Config) { c.Market.DefaultPageSize = 0 }},
		{"MaxPageSize=0", func(c *Config) { c.Market.MaxPageSize = 0 }},
		{"MaxPage=0", func(c *Config) { c.Market.MaxPage = 0 }},
		{"MaxFavoritesPerPlayer=0", func(c *Config) { c.Market.MaxFavoritesPerPlayer = 0 }},
		{"DefaultPageSize>MaxPageSize", func(c *Config) { c.Market.DefaultPageSize = 21 }},
		{"ControlRedis.Addrs 为空", func(c *Config) { c.ControlRedis.Addrs = nil }},
		{"ControlRedis.PoolSizePerNode 为负", func(c *Config) { c.ControlRedis.PoolSizePerNode = -1 }},
		{"ControlRedis.PasswordEnv(口令变量名只写 SharedRedisPasswordEnv)", func(c *Config) { c.ControlRedis.PasswordEnv = "X" }},
		// 密钥写进配置文件 = 泄漏,不看开关一律拒。
		{"AssetOp.Secret 非空(通道关着也拒)", func(c *Config) { c.AssetOp.Secret = "any-value-at-all" }},
		{"AssetOp.Secret 非空(通道开着)", func(c *Config) {
			c.AssetOp = AssetOpConf{Enabled: true, SecretEnv: AssetOpSecretEnvPrefix + "TRADE", Secret: "x"}
		}},
		// 开着却说不清密钥从哪来:scene 会一律回 27008,必须在启动期就点名。
		{"AssetOp 开着但 SecretEnv 为空", func(c *Config) { c.AssetOp.Enabled = true }},
		{"AssetOp 开着但 SecretEnv 不是资产密钥变量", func(c *Config) {
			c.AssetOp = AssetOpConf{Enabled: true, SecretEnv: "MMORPG_MYSQL_PASSWORD"}
		}},
		// 手滑把密钥值贴进 SecretEnv:形状过不了(真密钥含小写 / 连字符)。
		{"AssetOp 的 SecretEnv 被填成了密钥值", func(c *Config) {
			c.AssetOp = AssetOpConf{Enabled: true, SecretEnv: "some-lowercase-value-with-dashes-0000"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.mutate(&c)
			if err := c.Validate(); err == nil {
				t.Fatal("应被 Validate 拒绝")
			}
		})
	}
}

// TestAssetOpEnabledAcceptsSecretEnv:开关打开 + 合法的密钥变量名 = 通过校验。
// 校验只管"来源说得清",密钥到底存不存在由装配层(svc.NewServiceContext)在启动期判:
// 配置对象读不到环境变量,把两件事混在一处会让单测被跑测机器的环境左右。
func TestAssetOpEnabledAcceptsSecretEnv(t *testing.T) {
	c := validConfig()
	c.Market.Scope = ScopeGlobal
	c.AssetOp = AssetOpConf{Enabled: true, SecretEnv: AssetOpSecretEnvPrefix + "TRADE"}
	if err := c.Validate(); err != nil {
		t.Fatalf("开关打开 + 合法变量名应通过校验: %v", err)
	}
}

func TestCommerceWriteRequiresGlobalTiDBAndValidItemIDs(t *testing.T) {
	c := validConfig()
	c.Market.Scope = ScopeZone
	c.AssetOp = AssetOpConf{Enabled: true, SecretEnv: AssetOpSecretEnvPrefix + "TRADE"}
	if c.Validate() == nil {
		t.Fatal("分区市场不得启用全服经济写面")
	}
	c.Market.Scope = ScopeGlobal
	c.Commerce.ItemConfigs = []uint32{10, 0}
	if c.Validate() == nil {
		t.Fatal("模板 ID 0 不得进白名单")
	}
	c.Commerce.ItemConfigs = []uint32{10}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

// TestValidateNeverEchoesAssetOpSecret:配置里误贴的密钥不得出现在错误文本里。
// 错误会被原样打进启动日志,回显等于把密钥从配置文件搬进日志(AGENTS §11.3)。
func TestValidateNeverEchoesAssetOpSecret(t *testing.T) {
	const pasted = "pasted-secret-must-not-appear-in-any-error-text"

	t.Run("贴进 Secret", func(t *testing.T) {
		c := validConfig()
		c.AssetOp = AssetOpConf{Secret: pasted}
		err := c.Validate()
		if err == nil {
			t.Fatal("AssetOp.Secret 非空必须被拒")
		}
		if strings.Contains(err.Error(), pasted) {
			t.Error("错误文本里出现了密钥值")
		}
	})

	// SecretEnv 只该填**环境变量名**,而"手滑把密钥值贴进来"正是这条分支最常见的触发原因。
	// 所以它和 Secret 一样不许回显 —— 只钉 Secret 那半边,等于给密钥留了另一条进日志的路。
	t.Run("贴进 SecretEnv", func(t *testing.T) {
		c := validConfig()
		c.AssetOp = AssetOpConf{Enabled: true, SecretEnv: pasted}
		err := c.Validate()
		if err == nil {
			t.Fatal("SecretEnv 形状不符必须被拒")
		}
		if strings.Contains(err.Error(), pasted) {
			t.Error("错误文本里出现了被误贴进 SecretEnv 的密钥值")
		}
	})
}

// TestRequestBudget 钉住整请求业务预算:严格小于服务端 Timeout(给 in-band 回包留余量),
// 且 Validate 放行的最小 Timeout 下仍为正。
func TestRequestBudget(t *testing.T) {
	c := validConfig()
	if got, want := c.RequestBudget(), 3500*time.Millisecond; got != want {
		t.Errorf("Timeout=4000 时 RequestBudget = %v, want %v", got, want)
	}

	c.Timeout = MinRpcTimeoutMs
	if err := c.Validate(); err != nil {
		t.Fatalf("Timeout=%d 应通过校验: %v", MinRpcTimeoutMs, err)
	}
	if got := c.RequestBudget(); got <= 0 || got >= time.Duration(c.Timeout)*time.Millisecond {
		t.Errorf("Timeout=%d 时 RequestBudget = %v, want (0, Timeout)", c.Timeout, got)
	}
}

func TestAutoMigrateRequested(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name string
		v    *bool
		want bool
	}{
		{"没写 = 只读核对", nil, false},
		{"显式 true", &yes, true},
		{"显式 false", &no, false},
	}
	for _, tc := range cases {
		c := Config{Schema: SchemaConf{AutoMigrate: tc.v}}
		if got := c.AutoMigrateRequested(); got != tc.want {
			t.Errorf("%s: AutoMigrateRequested = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIsRelaxedMode(t *testing.T) {
	for mode, want := range map[string]bool{
		service.DevMode:  true,
		service.TestMode: true,
		service.RtMode:   false,
		service.PreMode:  false,
		service.ProMode:  false,
		"":               false,
	} {
		if got := IsRelaxedMode(mode); got != want {
			t.Errorf("IsRelaxedMode(%q) = %v, want %v", mode, got, want)
		}
	}
}

func TestMarketScopeEnum(t *testing.T) {
	if (MarketConf{Scope: ScopeZone}).ScopeEnum().String() != "MARKET_SCOPE_ZONE" {
		t.Error("zone 应映射为 MARKET_SCOPE_ZONE")
	}
	if (MarketConf{Scope: ScopeGlobal}).ScopeEnum().String() != "MARKET_SCOPE_GLOBAL" {
		t.Error("global 应映射为 MARKET_SCOPE_GLOBAL")
	}
}

// 没写 PlayerRedis.Addrs:玩家域指向 ControlRedis 那一个实例;写了就完全按它来;Cluster 没写种子拒启。
func TestEffectivePlayerRedis(t *testing.T) {
	c := validConfig()
	c.ControlRedis = clusterredis.Config{Addrs: []string{"shared:6379"}, Password: "shared-secret"}
	got := c.EffectivePlayerRedis()
	if len(got.Addrs) != 1 || got.Addrs[0] != "shared:6379" || got.Password != "shared-secret" || got.PoolSizePerNode != redisFallbackPoolSize {
		t.Fatalf("没写 Addrs 应指向 ControlRedis: %+v", got)
	}
	c.ControlRedis.PoolSizePerNode = 9
	if got := c.EffectivePlayerRedis(); got.PoolSizePerNode != 9 {
		t.Errorf("连接池应跟 ControlRedis.PoolSizePerNode: %+v", got)
	}

	c.PlayerRedis = playerredis.Config{Addrs: []string{"a:7000", "b:7000"}, Cluster: true}
	got = c.EffectivePlayerRedis()
	if len(got.Addrs) != 2 || !got.Cluster || got.Password != "" {
		t.Fatalf("写了 Addrs 应完全按它来: %+v", got)
	}

	c.PlayerRedis = playerredis.Config{Cluster: true}
	if err := c.Validate(); err == nil {
		t.Error("Cluster=true 没写种子地址应拒绝")
	}
}

// 交易白名单只点名取值表常量:银两、灵石可交易;绑定灵石禁售;表外的值(下一个新币种、越界值)一律不可交易。
// svc 装配人民币寄售与配置校验调的是同一个函数,这里一处钉住。
func TestIsTradableCurrencyIsGoldAndDiamondOnly(t *testing.T) {
	for _, c := range []uint32{currencytype.Gold, currencytype.Diamond} {
		if !IsTradableCurrency(c) {
			t.Errorf("IsTradableCurrency(%d) = false, want true", c)
		}
	}
	for _, c := range []uint32{currencytype.BindDiamond, currencytype.BindGold, uint32(len(basepb.CurrencyType_name)), math.MaxUint32} {
		if IsTradableCurrency(c) {
			t.Errorf("IsTradableCurrency(%d) = true, want false", c)
		}
	}
}

func TestPlayerTradeGuardConfigValidation(t *testing.T) {
	base := func() Config {
		c := validConfig()
		c.Market.Scope = ScopeGlobal
		c.AssetOp.Enabled = true
		c.AssetOp.SecretEnv = AssetOpSecretEnvPrefix + "TRADE"
		return c
	}

	c := base()
	c.Commerce.PlayerTrade.Mode = "strict_consumables"
	if err := c.Validate(); err != nil {
		t.Fatalf("strict_consumables should be valid: %v", err)
	}

	c = base()
	c.Commerce.PlayerTrade.Mode = "acquaintance_locked"
	c.Commerce.PlayerTrade.MaxReferenceDeviationPct = 50
	if err := c.Validate(); err == nil {
		t.Error("acquaintance_locked must be refused until the friend lookup and the item lock exist")
	}

	c = base()
	c.Commerce.PlayerTrade.Mode = "unknown_mode"
	if err := c.Validate(); err == nil {
		t.Error("unknown player trade mode must fail validation")
	}

	c = base()
	c.Commerce.PlayerTrade.Mode = "strict_consumables"
	c.Commerce.PlayerTrade.MaxReferenceDeviationPct = 100
	if err := c.Validate(); err == nil {
		t.Error("MaxReferenceDeviationPct >= 100 must fail validation")
	}
}

func TestSellerCreditConfigValidation(t *testing.T) {
	base := func() Config {
		c := validConfig()
		c.Market.Scope = ScopeGlobal
		c.AssetOp.Enabled = true
		c.AssetOp.SecretEnv = AssetOpSecretEnvPrefix + "TRADE"
		return c
	}

	c := base()
	c.Commerce.SellerCredit = SellerCreditConf{
		ReviewWindowMs:                  7 * 24 * 3600 * 1000,
		PairScoreWindowMs:               7 * 24 * 3600 * 1000,
		MaxScoredReviewsPerPairInWindow: 1,
		MinScoreAmountMinor:             100,
		PostEnvChangeScoreCooldownMs:    24 * 3600 * 1000,
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid SellerCredit config should pass: %v", err)
	}

	c = base()
	c.Commerce.SellerCredit.MaxScoredReviewsPerPairInWindow = 11
	if err := c.Validate(); err == nil {
		t.Error("MaxScoredReviewsPerPairInWindow > 10 must fail validation")
	}

	c = base()
	c.Commerce.SellerCredit.PostEnvChangeScoreCooldownMs = 31 * 24 * 3600 * 1000
	if err := c.Validate(); err == nil {
		t.Error("PostEnvChangeScoreCooldownMs > 30 days must fail validation")
	}
}
