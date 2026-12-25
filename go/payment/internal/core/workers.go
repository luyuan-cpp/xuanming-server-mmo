package core

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/zeromicro/go-zero/core/logx"

	"payment/internal/channel"
	"payment/internal/data"
	"payment/internal/mall"
	paymentpb "proto/payment"
	"shared/authoritysql"
	"shared/drainproof"
	"shared/gaugefresh"
)

// Run 跑后台任务直到 ctx 取消:到点查单与关单、推进商城(付款与修订)、执行商城的退款待办、渠道收尾、补拉渠道历史。
// 只在 stable 副本上跑(发布轨道 §2.5)。多副本同时跑是安全的:每一行都按租约领取,渠道与商城的调用都幂等。
// relay 记账:每一单位工作进出 relay;写库结局未知时挂起排空证明。
func (s *Service) Run(ctx context.Context, relay *drainproof.Session) {
	var wg sync.WaitGroup
	loop := func(interval time.Duration, kick <-chan struct{}, tick func(context.Context)) {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-kick:
			}
			tick(ctx)
		}
	}
	mallPendingReading.Expect(10 * oldestPendingInterval)
	finalizePendingReading.Expect(10 * oldestPendingInterval)
	wg.Add(6)
	go loop(s.opts.Interval, nil, func(c context.Context) { s.sweepIntents(c, relay) })
	go loop(s.opts.Interval, s.kick, func(c context.Context) { s.pushMall(c, relay) })
	go loop(s.opts.RefundPollInterval, nil, func(c context.Context) { s.processRefunds(c, relay) })
	go loop(s.opts.Interval, nil, func(c context.Context) { s.finalize(c, relay) })
	go loop(s.opts.HistoryInterval, nil, func(c context.Context) { s.pollHistory(c, relay) })
	go loop(oldestPendingInterval, nil, s.observeOldestPending)
	wg.Wait()
}

// oldestPendingInterval 是两个「最老未完成」指标的采样间隔。
const oldestPendingInterval = 30 * time.Second

// 两个「最老未完成」指标的新鲜度。读不到时指标停在旧值(刚起来是 0)上,PaymentMallSyncStalled、PaymentFinalizeStalled 不会响,
// 由 GaugeReadingStale 报(docs/design/alert-reading-freshness.md)。
const (
	mallPendingReading     gaugefresh.Reading = "payment.mall_oldest_pending"
	finalizePendingReading gaugefresh.Reading = "payment.finalize_oldest_pending"
)

// observeOldestPending 更新两个「最老未完成」指标,各用各的期限;读不到就保留上一次的值、不记刷新时刻,打日志。
//
// 单独一个循环,不放进推进循环:2026-12-22 之前它和到点扫描共用一个 2 秒期限,又要把未完成的行全读一遍,商城故障久了积压几十万笔,
// 光算指标就用完期限,到点扫描跟着超时返回,一笔都推不动,积压再也消不下去。
func (s *Service) observeOldestPending(ctx context.Context) {
	for _, pending := range []struct {
		what    string
		oldest  func(context.Context) (uint64, error)
		gauge   prometheus.Gauge
		reading gaugefresh.Reading
	}{
		{"the mall", s.store.OldestMallPendingMs, mallOldestPending, mallPendingReading},
		{"channel finalization", s.store.OldestFinalizePendingMs, finalizeOldestPending, finalizePendingReading},
	} {
		read, cancel := context.WithTimeout(ctx, 10*time.Second)
		created, err := pending.oldest(read)
		cancel()
		if err != nil {
			s.logWorkerError(ctx, "reading the oldest payment waiting for "+pending.what, err)
			continue
		}
		waited := 0.0
		if nowMs := uint64(s.now().UnixMilli()); created > 0 && nowMs > created {
			waited = float64(nowMs-created) / 1000
		}
		pending.gauge.Set(waited)
		pending.reading.Refreshed()
	}
}

// unit 把一单位后台工作记进 relay。fn 返回的错误里有「写库结局未知」就挂起:排空证明从此要人工核对。
func unit(relay *drainproof.Session, fn func() error) (err error) {
	if relay != nil {
		finish, enterErr := relay.Enter()
		if enterErr != nil {
			return enterErr
		}
		defer finish()
		defer func() {
			if recovered := recover(); recovered != nil {
				relay.Hold()
				panic(recovered)
			}
			if err != nil && authoritysql.ClassifyOutcome(err) == authoritysql.OutcomeUnknown {
				relay.Hold()
			}
		}()
	}
	return fn()
}

func (s *Service) logWorkerError(ctx context.Context, what string, err error) {
	if err != nil && ctx.Err() == nil && !errors.Is(err, drainproof.ErrClosed) {
		logx.WithContext(ctx).Errorf("[payment] %s failed: %v", what, err)
	}
}

// backoff 是第 attempt 次失败之后的等待:1 秒起翻倍,封顶 max,加 ±20% 抖动,免得多笔同时失败的单子同时重试。
func backoff(attempt uint32, max time.Duration) time.Duration {
	if attempt > 20 {
		attempt = 20
	}
	wait := time.Second << attempt
	if wait <= 0 || wait > max {
		wait = max
	}
	jitter := time.Duration(rand.Int64N(int64(wait)/5 + 1))
	if rand.IntN(2) == 0 {
		return wait - jitter
	}
	return wait + jitter
}

func (s *Service) background(parent context.Context) (context.Context, context.CancelFunc) {
	// 已经开始的一单位工作不随停机信号中断:关停时 closeRelay 会先取消循环,再等在途的工作收尾。
	return context.WithTimeout(context.WithoutCancel(parent), 3*s.opts.BackgroundCallTimeout)
}

// ---------------------------------------------------------------------------
// 查单与关单
// ---------------------------------------------------------------------------

func (s *Service) sweepIntents(ctx context.Context, relay *drainproof.Session) {
	scan, cancel := context.WithTimeout(ctx, 2*time.Second)
	due, err := s.store.DueIntents(scan, uint64(s.now().UnixMilli()), s.opts.Batch)
	cancel()
	if err != nil {
		s.logWorkerError(ctx, "scanning due payment intents", err)
		return
	}
	for _, intent := range due {
		if ctx.Err() != nil {
			return
		}
		intent := intent
		s.logWorkerError(ctx, "checking payment intent "+intent.OrderId, unit(relay, func() error { return s.checkIntent(ctx, intent) }))
	}
}

// checkIntent 后台查一次单。截止前按间隔查;截止加宽限之后关渠道订单、最后查一次,确认没付才关意图;
// 渠道不能查单的(商店、抖音、会话已失效的微信小游戏)到期直接关意图——迟到的付款仍由回调或客户端提交记账。
func (s *Service) checkIntent(parent context.Context, intent *paymentpb.PaymentIntentRecord) error {
	ctx, cancel := s.background(parent)
	defer cancel()
	nowMs := uint64(s.now().UnixMilli())
	lease := nowMs + uint64(s.opts.Lease.Milliseconds())
	claimed, err := s.store.ClaimCheck(ctx, intent, lease, nowMs)
	if err != nil || !claimed {
		return err
	}
	deadline := intent.ExpireMs + uint64(s.opts.CloseGrace.Milliseconds())
	giveUp := intent.ExpireMs + uint64(s.opts.GiveUpAfter.Milliseconds())
	ch, ok := s.channels[paymentpb.PayChannel(intent.Channel)]
	if !ok {
		// 渠道被下掉了(配置关了):过了放弃期限就关掉;之前保留,渠道回来后接着查。
		if nowMs >= giveUp {
			_, err := s.store.CloseIntent(ctx, intent.OrderHi, intent.OrderLo, nowMs)
			return err
		}
		return s.store.ScheduleCheck(ctx, intent, lease, nowMs+uint64(time.Hour.Milliseconds()), nowMs)
	}
	result, queryErr := s.query(ctx, ch, intent)
	unsupported := errors.Is(queryErr, channel.ErrQueryUnsupported)
	if queryErr == nil {
		switch result.State {
		case channel.TradePaid:
			_, err := s.record(ctx, ch, *result.Payment, false)
			return err
		case channel.TradeRefundedOutside:
			_, err := s.record(ctx, ch, *result.Payment, true)
			return err
		case channel.TradeClosed:
			_, err := s.store.CloseIntent(ctx, intent.OrderHi, intent.OrderLo, nowMs)
			return err
		}
	}
	if nowMs >= deadline && (queryErr == nil || unsupported) {
		if !unsupported {
			if err := ch.Close(ctx, mustOutTradeNo(intent.OrderId)); err != nil {
				observeCall(ch.Name(), "close", err)
				return s.store.ScheduleCheck(ctx, intent, lease, nowMs+uint64(backoff(intent.CheckCount, s.opts.CheckInterval).Milliseconds()), nowMs)
			}
			final, err := s.query(ctx, ch, intent)
			if err != nil {
				return s.store.ScheduleCheck(ctx, intent, lease, nowMs+uint64(backoff(intent.CheckCount, s.opts.CheckInterval).Milliseconds()), nowMs)
			}
			switch final.State {
			case channel.TradePaid:
				_, err := s.record(ctx, ch, *final.Payment, false)
				return err
			case channel.TradeRefundedOutside:
				_, err := s.record(ctx, ch, *final.Payment, true)
				return err
			}
		}
		_, err := s.store.CloseIntent(ctx, intent.OrderHi, intent.OrderLo, nowMs)
		if err == nil {
			countIntent(ch.Name(), "closed")
		}
		return err
	}
	if queryErr != nil && !unsupported && nowMs >= giveUp {
		logx.WithContext(ctx).Errorf("[payment] Giving up on querying order %s on %s a day after its deadline; a late payment is still recorded from the channel callback: %v",
			intent.OrderId, ch.Name(), queryErr)
		_, err := s.store.CloseIntent(ctx, intent.OrderHi, intent.OrderLo, nowMs)
		return err
	}
	next := nowMs + uint64(s.opts.CheckInterval.Milliseconds())
	if queryErr != nil && !unsupported {
		next = nowMs + uint64(backoff(intent.CheckCount, s.opts.CheckInterval).Milliseconds())
	}
	if unsupported || (nowMs < deadline && next > deadline) {
		next = max(deadline, nowMs+1) // 不能查单的只在到期时再来一次;能查单的把最后一次对准宽限点
	}
	return s.store.ScheduleCheck(ctx, intent, lease, next, nowMs)
}

func mustOutTradeNo(orderID string) string {
	outTradeNo, _ := data.OutTradeNo(orderID)
	return outTradeNo
}

// ---------------------------------------------------------------------------
// 推进商城
// ---------------------------------------------------------------------------

func (s *Service) pushMall(ctx context.Context, relay *drainproof.Session) {
	nowMs := uint64(s.now().UnixMilli())
	scan, cancel := context.WithTimeout(ctx, 2*time.Second)
	due, err := s.store.DueMallTxns(scan, nowMs, s.opts.Batch)
	cancel()
	if err != nil {
		s.logWorkerError(ctx, "scanning payments due for the mall", err)
		return
	}
	for _, txn := range due {
		if ctx.Err() != nil {
			return
		}
		txn := txn
		s.logWorkerError(ctx, "pushing transaction ..."+tail(txn.TransactionId)+" to the mall", unit(relay, func() error { return s.pushOne(ctx, txn) }))
	}
}

// pushOne 推进一笔付款:商城还没记下的先记账(修订号 0),之后把更大的修订号同步过去(撤销 / 撤销被撤回)。
// 商城明确拒收(400 参数非法、409 与已记下的冲突)是终局,转人工;其余失败按退避重试,一直重试到成功:钱已经收了。
func (s *Service) pushOne(parent context.Context, txn *paymentpb.PaymentTxnRecord) error {
	ctx, cancel := s.background(parent)
	defer cancel()
	nowMs := uint64(s.now().UnixMilli())
	lease := nowMs + uint64(s.opts.Lease.Milliseconds())
	claimed, err := s.store.ClaimMall(ctx, txn, lease, nowMs)
	if err != nil || !claimed {
		return err
	}
	name := channel.NameOf(paymentpb.PayChannel(txn.Channel))
	orderID := data.OrderID(txn.OrderHi, txn.OrderLo)
	retry := func(reason string) error {
		mallPushes.WithLabelValues("retry").Inc()
		return s.store.DeferMall(ctx, txn, lease, nowMs+uint64(backoff(txn.MallAttempts+1, s.opts.MallBackoffMax).Milliseconds()), reason, nowMs)
	}
	callCtx, cancelCall := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
	defer cancelCall()
	if txn.MallState == data.MallPending {
		outcome, err := s.mall.RecordPayment(callCtx, mall.Payment{OrderID: orderID, Channel: name, TransactionID: txn.TransactionId,
			AmountMinor: txn.PaidAmountMinor, Currency: txn.PaidCurrency})
		switch {
		case err == nil && outcome.RefundReason == "":
			mallPushes.WithLabelValues("bound").Inc()
			if err := s.store.SettleMall(ctx, txn, lease, data.MallSync{State: data.MallBound, KeepSyncing: true}, nowMs); err != nil {
				return err
			}
			// 若这笔订单归属付款在首次报给商城前就已被渠道撤销,此时补释放未成年人意图额度。
			if data.Revoked(txn.FactRevision) && (txn.OrderHi != 0 || txn.OrderLo != 0) {
				return s.applyFlip(ctx, txn.OrderHi, txn.OrderLo, data.IntentClosed, nowMs)
			}
			return nil
		case err == nil:
			mallPushes.WithLabelValues("refund_queued").Inc()
			if outcome.RefundReason == "AMOUNT_MISMATCH" || outcome.RefundReason == "CURRENCY_MISMATCH" {
				logx.WithContext(ctx).Errorf("[payment] Mall queued a refund because the channel amount differs from the order: order=%s channel=%s reason=%s",
					orderID, name, outcome.RefundReason)
			}
			if err := s.store.SettleMall(ctx, txn, lease, data.MallSync{State: data.MallRefundQueued, RefundReason: outcome.RefundReason, KeepSyncing: true}, nowMs); err != nil {
				return err
			}
			if data.Revoked(txn.FactRevision) && mall.RefundsOrdersOwnPayment(outcome.RefundReason) && (txn.OrderHi != 0 || txn.OrderLo != 0) {
				return s.applyFlip(ctx, txn.OrderHi, txn.OrderLo, data.IntentClosed, nowMs)
			}
			return nil
		case errors.Is(err, mall.ErrConflict), errors.Is(err, mall.ErrInvalid):
			mallPushes.WithLabelValues("rejected").Inc()
			logx.WithContext(ctx).Errorf("[payment] Mall rejected a payment, manual handling needed: order=%s channel=%s transaction=...%s: %v",
				orderID, name, tail(txn.TransactionId), err)
			return s.store.SettleMall(ctx, txn, lease, data.MallSync{State: data.MallRejected, Revision: txn.MallRevision, LastError: errorClass(err)}, nowMs)
		default:
			return retry(errorClass(err))
		}
	}
	fact := mall.FactPaid
	if data.Revoked(txn.FactRevision) {
		fact = mall.FactRevoked
	}
	acked, err := s.mall.PushRevision(callCtx, mall.Revision{OrderID: orderID, Channel: name, TransactionID: txn.TransactionId, Revision: txn.FactRevision, Fact: fact})
	switch {
	case err == nil && acked >= txn.FactRevision:
		mallPushes.WithLabelValues("revision").Inc()
		return s.store.SettleMall(ctx, txn, lease, data.MallSync{State: txn.MallState, RefundReason: txn.MallRefundReason, Revision: txn.FactRevision, KeepSyncing: true}, nowMs)
	case err == nil:
		logx.WithContext(ctx).Errorf("[payment] Mall acknowledged revision %d for transaction ...%s but reports %d; retrying", txn.FactRevision, tail(txn.TransactionId), acked)
		return retry("mall_revision_behind")
	case errors.Is(err, mall.ErrInvalid):
		mallPushes.WithLabelValues("rejected").Inc()
		logx.WithContext(ctx).Errorf("[payment] Mall rejected revision %d of transaction ...%s as invalid, manual handling needed", txn.FactRevision, tail(txn.TransactionId))
		return s.store.SettleMall(ctx, txn, lease, data.MallSync{State: txn.MallState, RefundReason: txn.MallRefundReason, Revision: txn.MallRevision, LastError: "mall_invalid_revision"}, nowMs)
	default:
		return retry(errorClass(err))
	}
}

// errorClass 是写进 *_last_error 的失败类别:不含请求体、密钥与个人信息。
func errorClass(err error) string {
	var status *mall.StatusError
	var call *channel.CallError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, mall.ErrConflict):
		return "mall_conflict"
	case errors.Is(err, mall.ErrInvalid):
		return "mall_invalid"
	case errors.Is(err, mall.ErrNotFound):
		return "mall_not_found"
	case errors.As(err, &status):
		return "mall_http_" + strconv.Itoa(status.Status)
	case errors.As(err, &call):
		return call.Channel + "_" + call.Op + "_" + strconv.Itoa(call.Status) + "_" + call.Code
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "unreachable"
	}
}

// ---------------------------------------------------------------------------
// 退款
// ---------------------------------------------------------------------------

const refundPollMaxPages = 20

func (s *Service) processRefunds(ctx context.Context, relay *drainproof.Session) {
	cursor := ""
	for pageNum := 0; pageNum < refundPollMaxPages; pageNum++ {
		if ctx.Err() != nil {
			return
		}
		callCtx, cancel := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
		page, err := s.mall.PendingRefunds(callCtx, cursor)
		cancel()
		if err != nil {
			s.logWorkerError(ctx, "polling mall refunds", err)
			return
		}
		for _, item := range page.Entries {
			if ctx.Err() != nil {
				return
			}
			ch, ok := s.byName[item.Channel]
			if !ok {
				continue // 不是本服务的渠道(商城本地联调 mock 等)
			}
			item := item
			s.logWorkerError(ctx, "refunding transaction ..."+tail(item.TransactionID), unit(relay, func() error { return s.refundOne(ctx, ch, item) }))
		}
		if page.NextCursor == "" || len(page.Entries) == 0 {
			return
		}
		cursor = page.NextCursor
	}
}

// refundOne 执行一条商城退款待办。退款单号由被退那笔付款确定性派生,渠道按它去重;退成之后回执商城。
// 渠道退不了(没有开发者退款接口,或明确失败)、或本库查无此单/事实不符的回执商城转人工,不再长期占用待退款页。
func (s *Service) refundOne(parent context.Context, ch channel.Channel, item mall.PendingRefund) error {
	ctx, cancel := s.background(parent)
	defer cancel()
	hi, lo := data.TxnKey(item.TransactionID)
	txn, err := s.store.Txn(ctx, uint32(ch.ID()), hi, lo)
	if errors.Is(err, data.ErrNotFound) {
		logx.WithContext(ctx).Errorf("[payment] Mall asks to refund a payment this service never recorded, handing to manual handling: channel=%s transaction=...%s", ch.Name(), tail(item.TransactionID))
		mallCtx, cancelMall := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
		defer cancelMall()
		return s.closeRefund(mallCtx, ch, item, "TXN_NOT_FOUND")
	}
	if err != nil {
		return err
	}
	if txn.TransactionId != item.TransactionID || txn.PaidAmountMinor != item.AmountMinor || txn.PaidCurrency != item.Currency {
		logx.WithContext(ctx).Errorf("[payment] Mall refund differs from the recorded payment, handing to manual handling: channel=%s transaction=...%s", ch.Name(), tail(item.TransactionID))
		mallCtx, cancelMall := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
		defer cancelMall()
		return s.closeRefund(mallCtx, ch, item, "TXN_FACT_MISMATCH")
	}
	if data.Revoked(txn.FactRevision) && txn.RefundState == data.RefundNone {
		// 渠道已经把这笔钱退给了用户(用户侧退款、作废):不再发起退款。修订推给商城之后,商城把这条待办关成 REVOKED,不再列出。
		return nil
	}
	nowMs := uint64(s.now().UnixMilli())
	if txn.RefundNextMs > nowMs {
		return nil
	}
	outRefundNo := txn.OutRefundNo
	if outRefundNo == "" {
		outRefundNo = data.OutRefundNo(ch.Name(), txn.TransactionId)
	}
	lease := nowMs + uint64(s.opts.Lease.Milliseconds())
	claimed, err := s.store.ClaimRefund(ctx, txn, outRefundNo, lease, nowMs)
	if err != nil || !claimed {
		return err
	}
	retryAt := nowMs + uint64(backoff(txn.RefundAttempts+1, s.opts.RefundBackoffMax).Milliseconds())
	progress := data.RefundProgress{State: txn.RefundState, OutRefundNo: outRefundNo, RefundID: txn.RefundId, RefundMs: txn.RefundMs, NextMs: lease, LastError: txn.RefundLastError}
	if progress.State == data.RefundNone {
		// ClaimRefund 已在库里原子置为 RefundRequested,防止渠道退款回调并发误翻 fact_revision。
		progress.State = data.RefundRequested
	}
	switch txn.RefundState {
	case data.RefundReported:
		// 商城还列着:上次的回执可能没落库,在租约下重发(幂等),冲突则说明商城已终结为 MANUAL/REVOKED。
		mallCtx, cancelMall := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
		err := s.reportRefund(mallCtx, ch, item, txn)
		cancelMall()
		if err != nil && !errors.Is(err, mall.ErrConflict) {
			progress.NextMs, progress.LastError = retryAt, errorClass(err)
			return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
		}
		progress.NextMs = nowMs + uint64(time.Minute.Milliseconds())
		return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
	case data.RefundFailed:
		mallCtx, cancelMall := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
		err := s.closeRefund(mallCtx, ch, item, txn.RefundLastError)
		cancelMall()
		if err != nil && !errors.Is(err, mall.ErrConflict) {
			progress.NextMs = retryAt
			return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
		}
		progress.NextMs = nowMs + uint64(time.Minute.Milliseconds())
		return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
	}
	if progress.State != data.RefundSucceeded {
		chCtx, cancelCh := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
		result, err := ch.Refund(chCtx, channel.RefundRequest{OutTradeNo: txn.OutTradeNo, TransactionID: txn.TransactionId, OutRefundNo: progress.OutRefundNo,
			AmountMinor: txn.PaidAmountMinor, Currency: txn.PaidCurrency, Reason: s.opts.RefundReason, ChannelToken: txn.ChannelToken, ChannelOrderID: txn.ChannelOrderId})
		cancelCh()
		observeCall(ch.Name(), "refund", err)
		switch {
		case err != nil:
			progress.NextMs, progress.LastError = retryAt, errorClass(err)
			return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
		case result.State == channel.RefundProcessing:
			progress.State, progress.NextMs, progress.LastError = data.RefundRequested, retryAt, result.Detail
			refunds.WithLabelValues(ch.Name(), "processing").Inc()
			return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
		case result.State == channel.RefundFailed:
			progress.State, progress.LastError = data.RefundFailed, result.Detail
			refunds.WithLabelValues(ch.Name(), "failed").Inc()
			logx.WithContext(ctx).Errorf("[payment] Refund cannot be done on %s, handing it to manual handling: transaction=...%s detail=%s", ch.Name(), tail(txn.TransactionId), result.Detail)
			mallCtx, cancelMall := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
			closeErr := s.closeRefund(mallCtx, ch, item, result.Detail)
			cancelMall()
			if closeErr != nil && !errors.Is(closeErr, mall.ErrConflict) {
				progress.NextMs = retryAt
			} else {
				progress.NextMs = nowMs + uint64(time.Minute.Milliseconds())
			}
			return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
		default:
			at := result.At
			if at.IsZero() {
				at = s.now()
			}
			progress.State, progress.RefundID, progress.RefundMs, progress.LastError = data.RefundSucceeded, result.RefundID, uint64(at.UnixMilli()), ""
			refunds.WithLabelValues(ch.Name(), "succeeded").Inc()
			if err := s.store.SaveRefund(ctx, txn, lease, progress, nowMs); err != nil {
				return err
			}
		}
	}
	txn.RefundId = progress.RefundID
	if err := s.releaseRefunded(ctx, txn, item.Reason, nowMs); err != nil {
		return err
	}
	mallCtx, cancelMall := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
	err = s.reportRefund(mallCtx, ch, item, txn)
	cancelMall()
	if err != nil {
		if errors.Is(err, mall.ErrConflict) {
			logx.WithContext(ctx).Errorf("[payment] Mall rejected a refund receipt as conflicting (already closed or mismatched), stopping automatic retries: transaction=...%s", tail(txn.TransactionId))
			progress.State, progress.NextMs, progress.LastError = data.RefundReported, nowMs+uint64(time.Hour.Milliseconds()), "mall_conflict"
			return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
		}
		progress.NextMs, progress.LastError = retryAt, errorClass(err)
		return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
	}
	progress.State, progress.NextMs = data.RefundReported, 0
	return s.store.SaveRefund(ctx, txn, lease, progress, nowMs)
}

func (s *Service) reportRefund(ctx context.Context, ch channel.Channel, item mall.PendingRefund, txn *paymentpb.PaymentTxnRecord) error {
	return s.mall.ReportRefund(ctx, mall.Refund{OrderID: item.OrderID, Channel: ch.Name(), PaymentTransactionID: txn.TransactionId,
		TransactionID: txn.RefundId, AmountMinor: txn.PaidAmountMinor, Currency: txn.PaidCurrency})
}

func (s *Service) closeRefund(ctx context.Context, ch channel.Channel, item mall.PendingRefund, reason string) error {
	return s.mall.CloseRefund(ctx, mall.RefundClosure{OrderID: item.OrderID, Channel: ch.Name(), PaymentTransactionID: item.TransactionID, Reason: closeReason(reason)})
}

// closeReason 把渠道给的失败说明收成商城接受的原因码([A-Za-z0-9_.:-],至多 64 字节):别的字符换成下划线,超长截断,空的给 CHANNEL_REFUND_FAILED。
func closeReason(detail string) string {
	out := make([]byte, 0, min(len(detail), 64))
	for i := 0; i < len(detail) && len(out) < 64; i++ {
		c := detail[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '.', c == ':', c == '-':
			out = append(out, c)
		default:
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "CHANNEL_REFUND_FAILED"
	}
	return string(out)
}

// ---------------------------------------------------------------------------
// 渠道收尾(Google consume)
// ---------------------------------------------------------------------------

func (s *Service) finalize(ctx context.Context, relay *drainproof.Session) {
	nowMs := uint64(s.now().UnixMilli())
	scan, cancel := context.WithTimeout(ctx, 2*time.Second)
	due, err := s.store.DueFinalize(scan, nowMs, s.opts.Batch)
	cancel()
	if err != nil {
		s.logWorkerError(ctx, "scanning payments due for channel finalization", err)
		return
	}
	for _, txn := range due {
		if ctx.Err() != nil {
			return
		}
		txn := txn
		s.logWorkerError(ctx, "finalizing transaction ..."+tail(txn.TransactionId), unit(relay, func() error { return s.finalizeOne(ctx, txn) }))
	}
}

func (s *Service) finalizeOne(parent context.Context, txn *paymentpb.PaymentTxnRecord) error {
	ctx, cancel := s.background(parent)
	defer cancel()
	nowMs := uint64(s.now().UnixMilli())
	lease := nowMs + uint64(s.opts.Lease.Milliseconds())
	claimed, err := s.store.ClaimFinalize(ctx, txn, lease, nowMs)
	if err != nil || !claimed {
		return err
	}
	if data.Revoked(txn.FactRevision) {
		// 付款已被渠道撤销/作废,不再继续尝试消耗。
		return s.store.SaveFinalize(ctx, txn, lease, data.FinalizeFailed, 0, nowMs)
	}
	ch, ok := s.channels[paymentpb.PayChannel(txn.Channel)]
	finalizer, can := ch.(channel.Finalizer)
	if !ok || !can {
		return s.store.SaveFinalize(ctx, txn, lease, data.FinalizePending, nowMs+uint64(time.Hour.Milliseconds()), nowMs)
	}
	callCtx, cancelCall := context.WithTimeout(ctx, s.opts.BackgroundCallTimeout)
	err = finalizer.Finalize(callCtx, txn.ProductId, txn.ChannelToken)
	cancelCall()
	observeCall(ch.Name(), "finalize", err)
	if err != nil {
		var call *channel.CallError
		if errors.As(err, &call) && call.RejectsPurchase() {
			logx.WithContext(ctx).Errorf("[payment] Channel %s permanently rejected finalizing transaction ...%s (http %d); stopping retries", ch.Name(), tail(txn.TransactionId), call.Status)
			return s.store.SaveFinalize(ctx, txn, lease, data.FinalizeFailed, 0, nowMs)
		}
		var attempts uint32
		if nowMs > txn.CreatedMs {
			attempts = uint32((nowMs - txn.CreatedMs) / 60000) // 按记账后过去的分钟数退避,三天的期限内会重试很多次
		}
		return s.store.SaveFinalize(ctx, txn, lease, data.FinalizePending, nowMs+uint64(backoff(min(attempts, 10), 10*time.Minute).Milliseconds()), nowMs)
	}
	return s.store.SaveFinalize(ctx, txn, lease, data.FinalizeDone, 0, nowMs)
}

// ---------------------------------------------------------------------------
// 补拉渠道历史
// ---------------------------------------------------------------------------

// historyOverlap 给每次补拉向前重叠 5 分钟,覆盖 Google 作废列表 / Apple 通知历史的传播延迟(通知处理全幂等)。
const historyOverlap = 5 * time.Minute

func (s *Service) pollHistory(ctx context.Context, relay *drainproof.Session) {
	for _, ch := range s.channels {
		poller, ok := ch.(channel.HistoryPoller)
		if !ok || ctx.Err() != nil {
			continue
		}
		ch := ch
		s.logWorkerError(ctx, "polling "+ch.Name()+" history", unit(relay, func() error { return s.pollOne(ctx, ch, poller) }))
	}
}

// pollOne 领渠道游标的租约,从上次拉到的时刻(带重叠窗口)补拉到现在,逐条按回调处理;全部处理成功才推进游标。
// 遵循停机信号(parent)且单轮有界(25s),保证优雅停机与维护排空证明在 1 分钟内干净收尾,并用独立短超时释放游标租约。
func (s *Service) pollOne(parent context.Context, ch channel.Channel, poller channel.HistoryPoller) error {
	pollCtx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	var raw [8]byte
	if _, err := cryptoRandRead(raw[:]); err != nil {
		return err
	}
	owner := binary.LittleEndian.Uint64(raw[:]) | 1
	releaseCursor := func(nextMs uint64) error {
		advCtx, cancelAdv := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer cancelAdv()
		return s.store.AdvanceCursor(advCtx, uint32(ch.ID()), owner, nextMs, uint64(s.now().UnixMilli()))
	}
	now := s.now()
	nowMs := uint64(now.UnixMilli())
	cursorMs, claimed, err := s.store.ClaimCursor(pollCtx, uint32(ch.ID()), owner, uint64(now.Add(-s.opts.HistoryLookback).UnixMilli()),
		nowMs+uint64((90*time.Second).Milliseconds()), nowMs)
	if err != nil || !claimed {
		return err
	}
	from := time.UnixMilli(int64(cursorMs)).Add(-historyOverlap)
	notes, through, err := poller.PollHistory(pollCtx, from)
	if err != nil {
		observeCall(ch.Name(), "history", err)
		_ = releaseCursor(cursorMs)
		return err
	}
	for _, note := range notes {
		if parent.Err() != nil {
			_ = releaseCursor(cursorMs)
			return parent.Err()
		}
		if err := s.HandleNotification(pollCtx, ch, note); err != nil {
			_ = releaseCursor(cursorMs)
			return err
		}
	}
	return releaseCursor(uint64(through.UnixMilli()))
}

var cryptoRandRead = cryptorand.Read

// ---------------------------------------------------------------------------
// 指标(低基数:标签只有渠道名、动作与结论,不带玩家、订单、交易号)
// ---------------------------------------------------------------------------

var (
	channelCalls = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "payment", Name: "channel_calls_total",
		Help: "Channel API call results by channel, op and outcome (ok|rejected|error). ok means success; rejected means the channel explicitly returned a failure; error means a transport failure or timeout."}, []string{"channel", "op", "outcome"})
	notifications = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "payment", Name: "notifications_total",
		Help: "Channel callback handling results by channel and outcome (handled|rejected|retry). handled means processed; rejected means the signature or envelope check failed; retry means this service failed to process it and needs the channel to resend."}, []string{"channel", "outcome"})
	intents = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "payment", Name: "intents_total",
		Help: "Payment intents by channel and outcome (created|prepared|closed). created means newly created; prepared means the client launch parameters were signed and issued; closed means closed on expiry."}, []string{"channel", "outcome"})
	facts = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "payment", Name: "facts_total",
		Help: "Payment facts by channel and outcome (recorded|duplicate|orphan|conflict|revoked|reinstated|store_error). recorded means newly booked; duplicate means a repeated report; orphan means sent to manual handling; conflict means different content under the same transaction ID; revoked and reinstated mean the channel flipped the payment; store_error means the database write failed."}, []string{"channel", "outcome"})
	mallPushes = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "payment", Name: "mall_pushes_total",
		Help: "Results of advancing payments to the mall by outcome (bound|refund_queued|revision|rejected|retry). bound and refund_queued mean booked; revision means a revision was synced; rejected means the mall refused it and it went to manual handling; retry means it will be retried later."}, []string{"outcome"})
	refunds = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "payment", Name: "refunds_total",
		Help: "Channel refund results by channel and outcome (succeeded|processing|failed). succeeded means refunded; processing means still in progress; failed means it cannot be refunded and went to manual handling."}, []string{"channel", "outcome"})
	mallOldestPending = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: "payment", Name: "mall_oldest_pending_seconds",
		Help: "How long the oldest payment in the database waiting to be synced to the mall has been waiting (first bookings and revision syncs included, rows in backoff included). Alert when it exceeds 10 minutes (payment-recharge.md §15)."})
	finalizeOldestPending = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: "payment", Name: "finalize_oldest_pending_seconds",
		Help: "How long the oldest payment in the database waiting for channel finalization (Google consume) has been waiting. Alert when it exceeds 24 hours (a purchase not acknowledged within three days is refunded automatically; payment-recharge.md §15)."})
	registerOnce sync.Once
)

// RegisterMetrics 把指标登记到默认注册表(domainhost 的 /metrics 输出它)。只调一次;用例不调,计数照常可用。
func RegisterMetrics() {
	registerOnce.Do(func() {
		prometheus.MustRegister(channelCalls, notifications, intents, facts, mallPushes, refunds, mallOldestPending, finalizeOldestPending, minorGate)
	})
}

func observeCall(name, op string, err error) {
	var call *channel.CallError
	switch {
	case err == nil:
		channelCalls.WithLabelValues(name, op, "ok").Inc()
	case errors.As(err, &call):
		channelCalls.WithLabelValues(name, op, "rejected").Inc()
	default:
		channelCalls.WithLabelValues(name, op, "error").Inc()
	}
}

func countIntent(name, outcome string) { intents.WithLabelValues(name, outcome).Inc() }

func countFact(name, outcome string) { facts.WithLabelValues(name, outcome).Inc() }

// ObserveNotification 记一次回调的处理结论(notify 包用)。
func ObserveNotification(name, outcome string) { notifications.WithLabelValues(name, outcome).Inc() }
