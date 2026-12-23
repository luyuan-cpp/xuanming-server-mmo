package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"player_inbox/internal/config"
	"player_inbox/internal/data"
	"player_inbox/internal/server"

	base "proto/common/base"
	inboxpb "proto/player_inbox"

	"schemamigrate"

	"shared/killswitch"

	"github.com/zeromicro/go-zero/core/logx/logtest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// chainUnary 按 gRPC 的语义把一组一元拦截器串成一个 handler:切片里第一个是最外层(与 trade 的同名测试相同)。
func chainUnary(interceptors []grpc.UnaryServerInterceptor, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) grpc.UnaryHandler {
	next := handler
	for i := len(interceptors) - 1; i >= 0; i-- {
		cur, downstream := interceptors[i], next
		next = func(ctx context.Context, req any) (any, error) {
			return cur(ctx, req, info, downstream)
		}
	}
	return next
}

// TestResolveMatchProducerDoesNotRefuseStartup 钉住 2026-10-30 的取舍(评审 B-2):白名单含 BATTLE 而 Match 密钥
// 缺失 / 不足 32 字节时不拒启(k8s_deploy.ps1 只在全球匹配启用时注入它),但启动打一条 ERROR、gauge 置 0,
// 两个 Battle 方法回 Unavailable;有效密钥则就绪、gauge 置 1、不打 ERROR。白名单没有 BATTLE 时缺键只记 INFO。
func TestResolveMatchProducerDoesNotRefuseStartup(t *testing.T) {
	const validSecret = "fixture-only-match-inbox-secret-000000000000"
	battle := []string{"PLAYER_INBOX_MSG_BATTLE_SETTLEMENT"}
	gmOnly := []string{"PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN"}
	cases := []struct {
		name      string
		types     []string
		secret    string
		wantReady bool
		wantError bool // 启动时那条 ERROR
	}{
		{"启用BATTLE+缺键", battle, "", false, true},
		{"启用BATTLE+密钥过短", battle, "short-match-secret", false, true},
		{"启用BATTLE+有效键", battle, validSecret, true, false},
		{"未启用BATTLE+缺键", gmOnly, "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := logtest.NewCollector(t)
			var gauge []bool
			getenv := func(name string) string {
				if name != server.MatchProducerSecretEnv {
					t.Fatalf("只应读 %s,读了 %s", server.MatchProducerSecretEnv, name)
				}
				return tc.secret
			}
			producer, err := resolveMatchProducer(tc.types, getenv, func(ready bool) { gauge = append(gauge, ready) })
			if err != nil {
				t.Fatalf("缺 Match 密钥不能拒启: %v", err)
			}
			if producer.Ready() != tc.wantReady || len(gauge) != 1 || gauge[0] != tc.wantReady {
				t.Fatalf("ready=%v gauge=%v, want %v", producer.Ready(), gauge, tc.wantReady)
			}
			if logged := strings.Contains(logs.String(), server.MatchProducerSecretEnv+" is missing"); logged != tc.wantError {
				t.Fatalf("启动 ERROR 出现=%v, want %v:\n%s", logged, tc.wantError, logs.String())
			}
			if tc.wantReady {
				return
			}
			s := server.NewPlayerInboxServer(nil, time.Second, server.SceneCaller{}, producer)
			req := &inboxpb.BattleSettlementInboxRequest{PlayerId: 11, BattleId: 21}
			if _, err := s.EnqueueBattleSettlement(context.Background(), req); status.Code(err) != codes.Unavailable {
				t.Fatalf("EnqueueBattleSettlement 应回 Unavailable: %v", err)
			}
			if _, err := s.LookupBattleSettlement(context.Background(), req); status.Code(err) != codes.Unavailable {
				t.Fatalf("LookupBattleSettlement 应回 Unavailable: %v", err)
			}
		})
	}
	if _, err := resolveMatchProducer([]string{"NOT_A_TYPE"}, func(string) string { return validSecret }, func(bool) {}); err == nil {
		t.Fatal("白名单解析失败应返回错误")
	}
}

// TestUnaryChainGatesAdminMethods:链长 4(grpcstats / killswitch / 运维鉴权 / serverbase);
// 运维方法没口令 → PermissionDenied 且 handler 不执行;带对口令放行;scene 的 Fetch 不受口令影响。
func TestUnaryChainGatesAdminMethods(t *testing.T) {
	logtest.Discard(t)
	const token = "0123456789abcdef-main-test"
	chain := buildUnaryInterceptors(killswitch.New(killswitch.Config{}), token)
	if len(chain) != 4 {
		t.Fatalf("拦截器链长度应为 4,实际 %d", len(chain))
	}
	call := func(method string, md metadata.MD) (bool, error) {
		called := false
		ctx := context.Background()
		if md != nil {
			ctx = metadata.NewIncomingContext(ctx, md)
		}
		h := chainUnary(chain, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
			called = true
			return &inboxpb.GmSanctionPlayerResponse{}, nil
		})
		_, err := h(ctx, nil)
		return called, err
	}
	if called, err := call(inboxpb.PlayerInboxAdmin_GmSanctionPlayer_FullMethodName, nil); called || status.Code(err) != codes.PermissionDenied {
		t.Fatalf("没口令: called=%v err=%v", called, err)
	}
	if called, err := call(inboxpb.PlayerInboxAdmin_GmSanctionPlayer_FullMethodName, metadata.Pairs(server.AdminTokenMetadataKey, token)); !called || err != nil {
		t.Fatalf("带对口令: called=%v err=%v", called, err)
	}
	if called, err := call(inboxpb.PlayerInbox_FetchItems_FullMethodName, nil); !called || err != nil {
		t.Fatalf("Fetch 不经口令: called=%v err=%v", called, err)
	}
}

// TestKillSwitchShortCircuitsBeforeAdminAuth:命中关停规则时直接 Unavailable,连鉴权都不做(killswitch 在鉴权之外层)。
func TestKillSwitchShortCircuitsBeforeAdminAuth(t *testing.T) {
	logtest.Discard(t)
	ks := killswitch.New(killswitch.Config{})
	ks.SetRules(map[string]killswitch.Rule{
		strings.TrimPrefix(inboxpb.PlayerInboxAdmin_VoidItem_FullMethodName, "/"): {Deny: true, Reason: "单测"},
	})
	chain := buildUnaryInterceptors(ks, "")
	h := chainUnary(chain, &grpc.UnaryServerInfo{FullMethod: inboxpb.PlayerInboxAdmin_VoidItem_FullMethodName},
		func(context.Context, any) (any, error) { return nil, errors.New("handler must not run") })
	if _, err := h(context.Background(), nil); status.Code(err) != codes.Unavailable {
		t.Fatalf("命中关停应 Unavailable(先于鉴权的 PermissionDenied),got %v", err)
	}
}

func TestNodeInfoValueMatchesRegistryContract(t *testing.T) {
	raw, err := nodeInfoValueBuilder(2, "10.0.0.9", 50950, 1_700_000_000)(7, "uuid-inbox-test")
	if err != nil {
		t.Fatalf("BuildValue 失败: %v", err)
	}
	var mirror struct {
		NodeId       uint32 `json:"nodeId"`
		NodeType     uint32 `json:"nodeType"`
		ZoneId       uint32 `json:"zoneId"`
		NodeUuid     string `json:"nodeUuid"`
		ProtocolType uint32 `json:"protocolType"`
		GrpcEndpoint struct {
			Ip   string `json:"ip"`
			Port uint32 `json:"port"`
		} `json:"grpcEndpoint"`
	}
	if err := json.Unmarshal(raw, &mirror); err != nil {
		t.Fatalf("NodeInfo protojson 无法解析: %v\n%s", err, raw)
	}
	if uint32(base.ENodeType_PlayerInboxNodeService) != 30 {
		t.Fatalf("PlayerInboxNodeService 枚举值应为 30,实际 %d", base.ENodeType_PlayerInboxNodeService)
	}
	if mirror.NodeId != 7 || mirror.ZoneId != 2 || mirror.NodeUuid != "uuid-inbox-test" || mirror.NodeType != 30 ||
		mirror.ProtocolType != uint32(base.ENodeProtocolType_PROTOCOL_GRPC) ||
		mirror.GrpcEndpoint.Ip != "10.0.0.9" || mirror.GrpcEndpoint.Port != 50950 {
		t.Fatalf("NodeInfo = %+v", mirror)
	}
	if got := base.ENodeType_name[int32(nodeType)] + ".rpc"; got != "PlayerInboxNodeService.rpc" {
		t.Fatalf("注册前缀应为 PlayerInboxNodeService.rpc(scene 按它发现),实际 %q", got)
	}
}

func TestValidateMigrationFlags(t *testing.T) {
	if err := validateMigrationFlags(false, true); err == nil {
		t.Error("-allow-modify 不带 -migrate 必须拒绝")
	}
	for _, ok := range [][2]bool{{false, false}, {true, false}, {true, true}} {
		if err := validateMigrationFlags(ok[0], ok[1]); err != nil {
			t.Errorf("validateMigrationFlags(%v, %v) = %v", ok[0], ok[1], err)
		}
	}
}

type fakeSchemaRunner struct {
	report schemamigrate.Report
	err    error
	calls  int
	opts   schemamigrate.Options
}

func (f *fakeSchemaRunner) run(_ context.Context, _ *sql.DB, opts schemamigrate.Options) (schemamigrate.Report, error) {
	f.calls++
	f.opts = opts
	return f.report, f.err
}

// TestEnsureSchema 钉住常驻启动的查表策略(D-14 第 4 条,同 go/trade):AutoMigrate=true 在任何 I/O 前拒启;
// 省略 / false 只跑只读 Plan,出错、需人工项、有待执行语句都拒启,干净才通过。
// ensureSchema 的参数里没有 Up,常驻路径发不出 DDL 由签名保证,这里不另测。
func TestEnsureSchema(t *testing.T) {
	logtest.Discard(t)
	yes, no := true, false
	auto := config.Config{Schema: config.SchemaConf{AutoMigrate: &yes}}
	planOnly := config.Config{Schema: config.SchemaConf{AutoMigrate: &no}}

	plan := &fakeSchemaRunner{}
	if err := ensureSchema(context.Background(), nil, auto, plan.run); err == nil || plan.calls != 0 {
		t.Fatalf("AutoMigrate=true 必须在 plan 前拒绝: err=%v plan=%d", err, plan.calls)
	}
	if opts := schemaOptions(); opts.Database != data.DatabaseName || len(opts.Tables) != 5 {
		t.Fatalf("迁移选项 = %+v,应断言独占库并包含五张表(收件箱三张 + 赠礼退款 + 赠礼账本)", opts)
	}
	plan = &fakeSchemaRunner{report: schemamigrate.Report{Manual: []string{"type drift"}}}
	if err := ensureSchema(context.Background(), nil, planOnly, plan.run); err == nil || plan.calls != 1 {
		t.Fatalf("出现需人工项必须拒启: err=%v plan=%d", err, plan.calls)
	}
	plan = &fakeSchemaRunner{err: errors.New("dial tcp: connection refused")}
	if err := ensureSchema(context.Background(), nil, planOnly, plan.run); err == nil || plan.calls != 1 {
		t.Fatalf("Plan 出错必须拒启: err=%v plan=%d", err, plan.calls)
	}
	plan = &fakeSchemaRunner{report: schemamigrate.Report{Statements: []string{"CREATE TABLE ..."}}}
	err := ensureSchema(context.Background(), nil, planOnly, plan.run)
	if err == nil || !strings.Contains(err.Error(), migrateRemedyCommand) {
		t.Fatalf("plan 不干净必须拒启并带补救命令: %v", err)
	}
	plan = &fakeSchemaRunner{}
	if err := ensureSchema(context.Background(), nil, planOnly, plan.run); err != nil || plan.calls != 1 {
		t.Fatalf("plan 干净应通过并只跑一次 plan: err=%v plan=%d", err, plan.calls)
	}
}

// missingIndexMessage 是缺索引那一项的文案样本。判断只按结构化类别,文案只用来核对错误里带上了原文。
const missingIndexMessage = "missing index (not created automatically): table player_inbox_stream lacks index idx_player_inbox_stream_0 declared in proto"

// missingIndexReport 是 schemamigrate 报出一条缺普通索引时的报告形状:结构化项进 Findings,同一条文案进 Warnings。
func missingIndexReport() schemamigrate.Report {
	return schemamigrate.Report{
		Warnings: []string{missingIndexMessage},
		Findings: []schemamigrate.Finding{{Kind: schemamigrate.FindingMissingIndex,
			Table: "player_inbox_stream", Index: "idx_player_inbox_stream_0", Message: missingIndexMessage}},
	}
}

// TestMissingIndexIsBlocking 钉住「缺普通索引即拒启」在 player_inbox 的落实(2026-12-18 补齐,与 friend / guild / mail / rank / trade / payment 同一口径)。
// schemamigrate 对已存在的表不补建普通索引、只记 Warning,而 Warning 不进 Clean() 也不进 ExitCode:
// 不升级的话常驻带着缺索引的表起来,按分片取行退化成整片扫描;-migrate 的 Job 也绿着结束。
func TestMissingIndexIsBlocking(t *testing.T) {
	logtest.Discard(t)
	err := missingIndexError(missingIndexReport())
	if err == nil || !strings.Contains(err.Error(), missingIndexMessage) || !strings.Contains(err.Error(), data.DatabaseName) {
		t.Fatalf("缺索引必须返回带告警原文与库名的错误: %v", err)
	}
	// 判断只看结构化类别:多余列告警、只有文案没有缺索引项的报告都不拒启。
	extraColumn := schemamigrate.Report{Warnings: []string{"extra column"},
		Findings: []schemamigrate.Finding{{Kind: schemamigrate.FindingExtraColumn, Table: "player_inbox_stream", Column: "legacy_col", Message: "extra column"}}}
	if missingIndexError(extraColumn) != nil || missingIndexError(schemamigrate.Report{Warnings: []string{missingIndexMessage}}) != nil {
		t.Fatal("没有缺索引项的报告不得拒启")
	}

	no := false
	plan := &fakeSchemaRunner{report: missingIndexReport()}
	if err := ensureSchema(context.Background(), nil, config.Config{Schema: config.SchemaConf{AutoMigrate: &no}}, plan.run); err == nil {
		t.Fatal("常驻启动遇到缺索引必须拒启")
	}

	openMySQL := func(config.MySQLConf) (*sql.DB, error) {
		// sql.Open 只创建连接池;假 Up 不发查询,整个测试不连接数据库。
		return sql.Open("mysql", "test@tcp(127.0.0.1:1)/"+data.DatabaseName)
	}
	for _, tc := range []struct {
		name   string
		report schemamigrate.Report
		err    error
		want   int
	}{
		{name: "干净", want: schemamigrate.ExitOK},
		{name: "只有多余列告警照常成功", report: extraColumn, want: schemamigrate.ExitOK},
		{name: "缺索引升级成需人工", report: missingIndexReport(), want: schemamigrate.ExitManual},
		// 迁移本身已经失败时,缺索引不得把退出码改成 4:失败(1)比需人工(4)更要紧。
		{name: "出错且缺索引仍按出错", report: missingIndexReport(), err: errors.New("ddl failed"), want: schemamigrate.ExitFailed},
	} {
		up := &fakeSchemaRunner{report: tc.report, err: tc.err}
		if got := runMigration(config.Config{}, false, openMySQL, up.run); got != tc.want || up.calls != 1 {
			t.Fatalf("%s: 退出码应为 %d,实际 %d(Up 跑了 %d 次)", tc.name, tc.want, got, up.calls)
		}
	}
}
