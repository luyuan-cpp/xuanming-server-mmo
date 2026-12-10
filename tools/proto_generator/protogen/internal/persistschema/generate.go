package persistschema

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"go.uber.org/zap"
	"google.golang.org/protobuf/types/descriptorpb"

	"protogen/internal"
	_config "protogen/internal/config"
	"protogen/internal/utils"
	"protogen/logger"
)

// Generate 是流水线入口:比对台账、发号,写回台账与 C++ / Go 产物。违反规则时整个生成失败(Fatal),
// 不写任何文件 —— 让违规的 proto 改动在生成期就被拦下,而不是等上线后丢字段。
// 依赖 GenerateAllInOneDescriptor 已把描述符载入 internal.FdSet。
func Generate(wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		paths := _config.Global.Paths
		gen, err := run(paths.PersistSchemaLedgerFile, paths.PersistSchemaCppHeaderFile, paths.PersistSchemaGoFile, internal.FdSet.GetFile())
		if err != nil {
			logger.Global.Fatal("Persist schema ledger check failed", zap.Error(err))
		}
		logger.Global.Info("Persist schema generation finished", zap.Uint32("persist_schema_gen", gen))
	}()
}

func run(ledgerPath, cppPath, goPath string, files []*descriptorpb.FileDescriptorProto) (uint32, error) {
	if ledgerPath == "" || cppPath == "" || goPath == "" {
		return 0, errors.New("generator config is missing persist_schema_ledger_file / persist_schema_cpp_header_file / persist_schema_go_file")
	}
	data, err := os.ReadFile(ledgerPath)
	if err != nil {
		// 台账不自动新建:缺台账多半是误删,自动重建基线会把所有字段重新记成世代 1,发号历史就没了。
		return 0, fmt.Errorf("read ledger %s; the ledger is never recreated automatically, restore it from version control: %w", ledgerPath, err)
	}
	old, err := ParseLedger(data)
	if err != nil {
		return 0, fmt.Errorf("parse ledger %s: %w", ledgerPath, err)
	}
	schema := CollectSchema(files)
	if len(schema.PlayerTables) == 0 {
		return 0, errors.New("no player table marked with OptionIsPlayerDatabase in the descriptors; the descriptors are not loaded or the option was misread, refusing to change the ledger")
	}
	result := Apply(old, schema)
	for _, note := range result.Notes {
		logger.Global.Warn("Persist schema note", zap.String("note", note))
	}
	if len(result.Errors) > 0 {
		return 0, fmt.Errorf("%d violations of the player persist field rules (docs/design/mixed-version-persist-field-protection.md §3.1 / §3.2):\n%s",
			len(result.Errors), strings.Join(result.Errors, "\n"))
	}
	if result.Changed {
		if err := utils.WriteFileIfChanged(ledgerPath, result.Ledger.Format()); err != nil {
			return 0, fmt.Errorf("write back ledger %s: %w", ledgerPath, err)
		}
	}
	retired, err := RetiredFieldsOf(result.Ledger.Retired)
	if err != nil {
		return 0, fmt.Errorf("invalid retired line in the ledger: %w", err)
	}
	if err := utils.WriteFileIfChanged(cppPath, RenderCppHeader(result.Gen, schema, retired)); err != nil {
		return 0, fmt.Errorf("write C++ output %s: %w", cppPath, err)
	}
	if err := utils.WriteFileIfChanged(goPath, RenderGo(result.Gen)); err != nil {
		return 0, fmt.Errorf("write Go output %s: %w", goPath, err)
	}
	return result.Gen, nil
}

// SealLedgerFile 把 ledgerPath 处的台账封存到当前最大世代并写回(发布前运行,docs/ops/release-checklist.md §2.1 ①)。
// 只读写台账,不读描述符、不写产物:封存的是台账里已经发出去的号。proto 改了却还没生成时,下一次生成按封存核对:
// active 下新字段拿新世代、发布预检要求重新封存;引导期新字段并进世代 1,生成直接失败。
// 已封存到最大世代时不写文件,changed 为 false。
func SealLedgerFile(ledgerPath string) (Seal, bool, error) {
	if ledgerPath == "" {
		return Seal{}, false, errors.New("generator config is missing persist_schema_ledger_file")
	}
	data, err := os.ReadFile(ledgerPath)
	if err != nil {
		return Seal{}, false, fmt.Errorf("read ledger %s: %w", ledgerPath, err)
	}
	ledger, err := ParseLedger(data)
	if err != nil {
		return Seal{}, false, fmt.Errorf("parse ledger %s: %w", ledgerPath, err)
	}
	sealed, seal, changed, err := SealLedger(ledger)
	if err != nil {
		return Seal{}, false, fmt.Errorf("seal ledger %s: %w", ledgerPath, err)
	}
	if changed {
		if err := utils.WriteFileIfChanged(ledgerPath, sealed.Format()); err != nil {
			return Seal{}, false, fmt.Errorf("write back ledger %s: %w", ledgerPath, err)
		}
	}
	return seal, changed, nil
}

// VerifyLedgerFile 只核不写:台账能解析,全部封存记录都成立,且已封存到最大世代;返回最后一条封存。
// 发布预检 release_preflight.ps1 的 release.persist_schema.sealed 调用它。只比世代号不够:合并带进同世代的行之后,
// 封存已经被违反,最大世代却仍等于最后一条封存的世代(2026-11-05 评审)。
// 不读描述符:台账与 proto 是否一致由生成本身保证,发布前先跑一次生成并确认台账无改动(release-checklist §2.1 ①)。
func VerifyLedgerFile(ledgerPath string) (Seal, error) {
	if ledgerPath == "" {
		return Seal{}, errors.New("generator config is missing persist_schema_ledger_file")
	}
	data, err := os.ReadFile(ledgerPath)
	if err != nil {
		return Seal{}, fmt.Errorf("read ledger %s: %w", ledgerPath, err)
	}
	ledger, err := ParseLedger(data)
	if err != nil {
		return Seal{}, fmt.Errorf("parse ledger %s: %w", ledgerPath, err)
	}
	if violations := SealViolations(ledger.Entries, ledger.Seals); len(violations) > 0 {
		return Seal{}, fmt.Errorf("ledger %s violates its seal records: %s", ledgerPath, strings.Join(violations, ";"))
	}
	n := len(ledger.Seals)
	if n == 0 {
		return Seal{}, fmt.Errorf("ledger %s has never been sealed: run dev_tools.ps1 -Command persist-schema-seal before release", ledgerPath)
	}
	last := ledger.Seals[n-1]
	if last.Gen != ledger.MaxGen() {
		return last, fmt.Errorf("ledger %s max generation %d is not sealed yet (last sealed generation %d): run dev_tools.ps1 -Command persist-schema-seal before release",
			ledgerPath, ledger.MaxGen(), last.Gen)
	}
	return last, nil
}
