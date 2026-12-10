package authority

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"match/internal/config"
	"match/internal/ratingrule"
)

// 不保存或打印密钥；同一事务域的撮合口径只准入一次，不让新副本覆盖旧策略。
// 全局运行配置已由go-zero补齐默认值；独立旧状态机的零值配置不能冒充生产策略。
func (s *Store) EnsureGlobalPolicy(ctx context.Context, c config.Config) error {
	if len(s.Secret) < 32 || c.GlobalMatch.CrossRegionWaitSeconds == 0 || c.GlobalMatch.HardLatencyMs == 0 || c.GlobalMatch.ProbeTTLSeconds == 0 || c.RatingToleranceBase <= 0 || c.RatingToleranceStepSeconds <= 0 || c.RatingToleranceStepDelta <= 0 || c.RatingToleranceMax <= 0 || c.RatingToleranceMaxWaitSeconds <= 0 || c.ChallengeTTLSeconds <= 0 {
		return errors.New("global matchmaking policy not normalized")
	}
	parts := []string{"match-global-policy/v1", strconv.FormatUint(uint64(c.GlobalMatch.CrossRegionWaitSeconds), 10), strconv.FormatUint(uint64(c.GlobalMatch.HardLatencyMs), 10), strconv.FormatUint(uint64(c.GlobalMatch.ProbeTTLSeconds), 10), strconv.FormatBool(c.RatingEnabled), strconv.FormatInt(c.RatingToleranceBase, 10), strconv.FormatInt(c.RatingToleranceStepSeconds, 10), strconv.FormatInt(c.RatingToleranceStepDelta, 10), strconv.FormatInt(c.RatingToleranceMax, 10), strconv.FormatInt(c.RatingToleranceMaxWaitSeconds, 10), strconv.FormatInt(c.ChallengeTTLSeconds, 10)}
	parts = append(parts, "team-atomic-unit-home/v2", strconv.FormatBool(c.Team.AllowCrossZone), strconv.FormatBool(c.Team.FillQueueDisabled),
		strconv.Itoa(config.TeamCapacity), strconv.FormatUint(config.TeamApplicationTTLMs, 10), strconv.Itoa(config.TeamMaxApplications),
		strconv.FormatUint(config.TeamInviteTTLMs, 10), strconv.Itoa(config.TeamMaxInvitesPerTeam), strconv.Itoa(config.TeamMaxPendingInvitesPerInvitee), strconv.Itoa(config.TeamIdleTTLSeconds))
	// 范围树逐级放宽阈值是提交点规则（claimTx 用它复核），各副本必须一致。
	// 模板目录（PlayMode / Dungeon / ZoneGroup 表）不进指纹：改表滚动生效，不需要停全部副本。
	parts = append(parts, "scope-tree/v1", strconv.FormatUint(uint64(c.GlobalMatch.ScopeGroupAfterSeconds), 10), strconv.FormatUint(uint64(c.GlobalMatch.ScopeGlobalAfterSeconds), 10))
	// 计分组排（2026-11-05）：提交点按计分模式集合决定复不复核组内极差，按组队加成算整队的队伍分（requireRatedSpread），
	// 各副本必须一致。车队差放宽步长是质量规则，不进指纹。
	parts = append(parts, "rated-unit-spread/v1", ratingrule.FingerprintKey(), strconv.FormatUint(uint64(c.GlobalMatch.PartyRatingBonusPerMember), 10))
	// 人数档真人 PVP 的组队限制（2026-11-05）：开战提交事务按它复核组队成员评分差（RequirePartyRatingGapTx）；
	// v1 同时标记「每侧 5 人不收 4 人队」这条代码规则（team.CheckPvpPartySize），改规则要升版本号。
	parts = append(parts, "pvp-party-rules/v1", strconv.FormatUint(uint64(c.GlobalMatch.PartyRatingGapMax), 10))
	// 论剑排位硬上限分差窗口（docs/design/ranked-play-season-ui-candidate.md §2.3）：PVP_TEAM 永不退化为 +Inf。
	parts = append(parts, "ranked-spread-cap/v1")
	mac := hmac.New(sha256.New, s.Secret)
	_, _ = mac.Write([]byte(strings.Join(parts, "\n")))
	digest := mac.Sum(nil)
	const policyMismatch = "global match transaction domain policy mismatch; stop all replicas before a controlled adjustment, the process must not overwrite it automatically"
	// 策略行写过一次就不再变,重启只读。启动撞上闸门冻结时读能过、写不能,写资格是一次性的,不能因为搬库窗口让进程起不来。
	var current []byte
	err := s.DB.QueryRowContext(ctx, "SELECT contract_digest FROM match_global_policy WHERE policy_id=1").Scan(&current)
	if err == nil {
		if !bytes.Equal(current, digest) {
			return errors.New(policyMismatch)
		}
		s.TeamConfig, s.ratingCurve = c.Team, ratingrule.CurveOf(c)
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "INSERT IGNORE INTO match_global_policy(policy_id,contract_digest) VALUES(1,?)", digest); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, "SELECT contract_digest FROM match_global_policy WHERE policy_id=1 FOR UPDATE").Scan(&current); err != nil {
		return err
	}
	if !bytes.Equal(current, digest) {
		return errors.New(policyMismatch)
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.TeamConfig, s.ratingCurve = c.Team, ratingrule.CurveOf(c)
	return nil
}
