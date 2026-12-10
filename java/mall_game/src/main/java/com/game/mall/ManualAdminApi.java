package com.game.mall;

import java.util.List;

/** 官方商城与人民币寄售的人工单(MANUAL)查询与受控处置契约。 */
public final class ManualAdminApi {
    private ManualAdminApi() {}

    /** 查询人工待办分页参数；各游标均可省略或为空串，limit 缺省 50、上限 100。 */
    public record ListQuery(String afterOrderId, String afterListingId, String afterRefundCursor, int limit) {}

    /** 状态为 MANUAL(7) 的订单诊断视图(含官方交付/扣回与寄售/冻结收入上下文)。 */
    public record ManualOrder(
        String orderId,
        String buyerId,
        long skuId,
        int quantity,
        long amountMinor,
        String currency,
        int paymentRevision,
        String deliveryStatus,
        Integer reversalRevision,
        String reversalStatus,
        String consignmentListingId,
        String consignmentState,
        Long incomeNetFen,
        Long incomeReservedFen,
        Long incomePaidFen,
        Long incomeForfeitedFen,
        Long incomeAvailableMs) {}

    /** 状态为 MANUAL 的退款待办诊断视图。 */
    public record ManualRefund(
        String orderId,
        String channel,
        String transactionId,
        long amountMinor,
        String currency,
        CommerceApi.RefundReason reason,
        String closeReason,
        int paymentRevision,
        String paymentFact) {}

    /** 状态为 MANUAL 的寄售单与对应卖家收入视图。 */
    public record ManualConsignment(
        String listingId,
        String sellerPlayerId,
        long marketZone,
        String assetKind,
        String title,
        long priceFen,
        String currentOrderId,
        String orderState,
        Long incomeNetFen,
        Long incomeReservedFen,
        Long incomePaidFen,
        Long incomeForfeitedFen,
        Long incomeAvailableMs) {}

    /** 三类人工待办的分页汇总。 */
    public record Summary(
        List<ManualOrder> orders,
        List<ManualRefund> refunds,
        String nextRefundCursor,
        List<ManualConsignment> consignments) {}

    /**
     * 处置官方订单(skuId > 0, status = 7 MANUAL)。
     * <p>交付有没有到账只有 trade 的合同知道,所以商城不单方面下「已交付」或「退款」的结论
     * (旧的 CREATE_REFUND 与 MARK_DELIVERED 已删,数据覆写审计 r2 第 5 轮及其复核):先在 trade 把合同推出人工
     * (commercefix 的 resume / reissue / refund / close-as-is),再在这里收敛,由 trade 回执定结局。
     * action 取值:
     * - RETRY_DELIVERY: 仅限无扣回待办、交付待办 MANUAL(trade 转人工)。清除 trade 的 MANUAL 交付回执、交付待办 -> PENDING、
     *   订单 7 -> DELIVERY_PENDING(1),由 trade 按合同现状重新回执(DELIVERED 订单 2、REFUND_PENDING 建退款待办订单 5、仍在人工再回 MANUAL);
     * - RETRY_REVERSAL: 扣回待办 MANUAL -> PENDING、清除非终局 MANUAL 回执并置订单 REVERSING(8)，由 trade 重新拉取收敛
     *   (撤销被撤回的偶数修订号,trade 补发到账后回 DELIVERED);
     * - MARK_REVERSED: 仅限奇数修订号扣回 MANUAL，收敛为 REVERSED(9)。付款被撤销是商城收到的渠道事实,
     *   用在 trade 核销(撤销了却扣不回)、回执一直是 MANUAL 的订单上。
     */
    public record ResolveOrder(String requestId, String orderId, String action, String reason, AdminApproval approval)
        implements AdminApproval.Command {
        /** 不带批准记录(系统内部与单测)。 */
        public ResolveOrder(String requestId, String orderId, String action, String reason) { this(requestId, orderId, action, reason, null); }
    }

    /**
     * 处置人工退款待办(commerce_refund_intent.status = MANUAL)。
     * action 取值:
     * - RETRY_REFUND: 仅限原付款仍为 PAID，待办 MANUAL -> PENDING(清空 close_reason)，本单退款订单 7 -> 5；
     * - MARK_REFUNDED: 凭渠道线下退款流水 externalRefundId 记入 commerce_refund_receipt 并置 REFUNDED，本单退款订单 7 -> 6；
     * - MARK_REVOKED: 确认渠道侧已退还/撤销，置 REVOKED(不写退款回执)，本单退款订单 7 -> 6。
     */
    public record ResolveRefund(
        String requestId,
        String orderId,
        String channel,
        String paymentTransactionId,
        String action,
        String externalRefundId,
        String reason,
        AdminApproval approval) implements AdminApproval.Command {
        /** 不带批准记录(系统内部与单测)。 */
        public ResolveRefund(String requestId, String orderId, String channel, String paymentTransactionId, String action,
            String externalRefundId, String reason) {
            this(requestId, orderId, channel, paymentTransactionId, action, externalRefundId, reason, null);
        }
    }

    /**
     * 处置人工寄售单(commerce_consignment.state = MANUAL)及冻结卖家收入。
     * action 取值:
     * - RETRY_DELIVERY: 仅限绑定付款仍为 PAID、交付没有结局(交付待办 MANUAL 即 trade 转人工，或 REVOKED 即撤款时被商城拦下、之后撤款又被撤回)，
     *   清除 trade 的 MANUAL 交付回执、交付待办 -> PENDING、寄售 MANUAL -> SOLD、关联订单 7 -> 1，由 trade 按合同现状重新回执
     *   (DELIVERED 记卖家收入、REFUND_PENDING 建退款待办并退回托管、仍在人工则再回 MANUAL)；
     * - RETURN_TO_SELLER: 仅限尚未生成卖家收入(未交付买家)且绑定付款已被渠道撤销(REVOKED，钱已回到买家)，作废未完成交付待办，
     *   寄售 MANUAL -> RETURNING(由 trade 退还托管资产)，关联订单 7 -> 9；付款仍 PAID 时拒绝，改用 RETRY_DELIVERY；
     * - UNFREEZE_INCOME: 仅限已生成卖家收入且处于冻结(available_ms = Long.MAX_VALUE)且仍有未结余款，解冻为当前时刻可提现，寄售 MANUAL -> SOLD，关联订单 7 -> 2；
     * - FORFEIT_INCOME: 仅限已生成卖家收入且无在途提现预留(reserved_fen = 0)，将剩余未付净额计入 forfeited_fen 并永久冻结，寄售 MANUAL -> FORFEITED，关联订单 7 -> 9。
     */
    public record ResolveConsignment(String requestId, String listingId, String action, String reason, AdminApproval approval)
        implements AdminApproval.Command {
        /** 不带批准记录(系统内部与单测)。 */
        public ResolveConsignment(String requestId, String listingId, String action, String reason) { this(requestId, listingId, action, reason, null); }
    }

    /**
     * 逐单争议冻结 / 释放卖家收益(与 RmbConsignmentStore.withdraw 共用账号锁 commerce_seller_guard)。
     * action 取值:
     * - FREEZE_DISPUTE: 按 amountFen 冻结尚未预留/未出款/未没收的可用净额并登记 caseId，阻止该部分提现；
     * - RELEASE_DISPUTE: 释放已冻结的 amountFen（全部释放后清空 dispute_case_id），恢复按原冷静期可提现。
     */
    public record ResolveIncomeDispute(
        String requestId,
        String orderId,
        String action,
        long amountFen,
        String caseId,
        String reason,
        AdminApproval approval) implements AdminApproval.Command {
        /** 不带批准记录(系统内部与单测)。 */
        public ResolveIncomeDispute(String requestId, String orderId, String action, long amountFen, String caseId, String reason) {
            this(requestId, orderId, action, amountFen, caseId, reason, null);
        }
    }

    /** 人工单处置结果，按 (actor, requestId) 幂等持久化在 commerce_admin_command；后台下发时 requestId 就是批准号。 */
    public record Resolution(
        String targetType,
        String targetId,
        String action,
        String resultingState,
        String reason,
        long resolvedAtMs) {}
}
