package com.game.gateway.grpc;

import com.game.gateway.config.LoginGrpcProperties;
import com.game.gateway.dto.AccountDeletionResponse;
import com.game.gateway.dto.LoginResponse;
import com.google.protobuf.CodedInputStream;
import com.google.protobuf.CodedOutputStream;
import io.grpc.CallOptions;
import io.grpc.ClientInterceptor;
import io.grpc.ManagedChannel;
import io.grpc.ManagedChannelBuilder;
import io.grpc.MethodDescriptor;
import io.grpc.Status;
import io.grpc.StatusRuntimeException;
import io.grpc.stub.ClientCalls;
import io.micrometer.core.instrument.binder.grpc.ObservationGrpcClientInterceptor;
import io.micrometer.observation.ObservationRegistry;
import jakarta.annotation.PostConstruct;
import jakarta.annotation.PreDestroy;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.boot.context.properties.EnableConfigurationProperties;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Component;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

/**
 * Thin gRPC client for {@code go/login}'s {@code ClientPlayerLogin.Login} RPC.
 *
 * <p><b>Design choice — no protoc-generated Java classes.</b> The gateway
 * already has hundreds of proto files in {@code proto/}; pulling them all
 * into the Java build (or carefully selecting just login.proto and its
 * imports) creates a heavy dependency on the C++/Go-centric proto pipeline.
 *
 * <p>Instead we hand-code the wire format for two messages
 * ({@code LoginRequest} and {@code LoginResponse}) using the protobuf-java
 * runtime that's already on the classpath. Field tags and types come straight
 * from {@code proto/login/login.proto}. As long as the proto fields stay
 * additive (which is the wire-format contract), this client keeps working
 * across upgrades. Any breaking field change shows up at runtime in
 * {@code parseResponse} — same blast radius as a generated stub anyway.
 *
 * <p>Channel lifecycle: one persistent {@link ManagedChannel} per endpoint,
 * created at startup and reused for every call (HTTP/2 multiplexing). This
 * is the same long-lived-connection contract the C++ {@code GrpcChannelCache}
 * holds for cpp gate→login.
 *
 * <p>链路追踪(docs/design/distributed-tracing.md §7):静态通道与 etcd 动态通道都挂同一个
 * {@link ObservationGrpcClientInterceptor}。调用时在当前观测(HTTP 请求的 span)下开 client span,
 * 往 metadata 写 {@code traceparent},login 侧 go-zero 接着同一条 trace。新增建通道的地方必须一起挂。
 */
@Component
@EnableConfigurationProperties(LoginGrpcProperties.class)
public class LoginRpcClient {

    private static final Logger log = LoggerFactory.getLogger(LoginRpcClient.class);

    /** Fully-qualified names from proto/login/login.proto.
     *
     * The proto file declares {@code package loginpb;} (carried by the
     * Go output's {@code FullMethodName} constants), so the on-wire service
     * name must be {@code loginpb.ClientPlayerLogin}. Without the package
     * prefix, go-zero's grpc server returns UNIMPLEMENTED.
     */
    private static final String SERVICE = "loginpb.ClientPlayerLogin";
    private static final String METHOD_LOGIN         = SERVICE + "/Login";
    private static final String METHOD_REFRESH_TOKEN = SERVICE + "/RefreshToken";

    /** Pre-gate service: gate selection + login queue (added 2026-05). */
    private static final String PREGATE_SERVICE      = "loginpb.LoginPreGate";
    private static final String METHOD_ASSIGN_GATE   = PREGATE_SERVICE + "/AssignGate";
    private static final String METHOD_QUEUE_STATUS  = PREGATE_SERVICE + "/QueryQueueStatus";
    /** 本区角色总数(2026-11-12,角色上限守卫用)。 */
    private static final String METHOD_ZONE_ROLE_COUNT = PREGATE_SERVICE + "/GetZoneRoleCount";
    /** 账号注销的申请与撤销(2026-11-19,docs/design/account-deletion.md §4.2、§4.4)。 */
    private static final String METHOD_REQUEST_ACCOUNT_DELETION = PREGATE_SERVICE + "/RequestAccountDeletion";
    private static final String METHOD_CANCEL_ACCOUNT_DELETION  = PREGATE_SERVICE + "/CancelAccountDeletion";
    /** 实名提交(2026-11-19,docs/design/real-name-anti-addiction.md §5.2)。 */
    private static final String METHOD_SUBMIT_REAL_NAME = PREGATE_SERVICE + "/SubmitRealName";
    /** 官方通行证回调转发(2026-11-26,docs/design/official-passport-registration.md §3.7)。 */
    private static final String METHOD_HANDLE_PASSPORT_EVENT = PREGATE_SERVICE + "/HandlePassportEvent";

    private final LoginGrpcProperties props;
    /** 每个通道都挂的出站追踪拦截器(见类注释);注册表是 NOOP 时它原样放行,不做任何事。 */
    private final ClientInterceptor traceInterceptor;
    private final List<ManagedChannel> channels = new ArrayList<>();
    /**
     * Zone-aware routing map: {@code zoneId -> channel}. Populated when an
     * endpoint is configured as {@code "<zoneId>=host:port"}; left empty when
     * all endpoints are bare {@code host:port}. Bare endpoints are only valid
     * for truly zone-less calls such as RefreshToken.
     *
     * <p><b>Why zone-aware routing matters.</b> Each {@code login.rpc} instance
     * watches only its own zone's gate registrations in etcd
     * (prefix {@code GateNodeService.rpc/zone/{ZoneId}/...}). A pure
     * round-robin client therefore has a 2-in-3 chance of dispatching a
     * {@code zone_id=1} AssignGate to a {@code z2_login} or {@code z3_login},
     * which sees zero gate candidates for that zone and replies
     * {@code "no gate available for requested zone"}. Stress run 2026-05-24
     * caught this on the first 3-zone × 15000 attempt — see
     * {@code docs/stress/stress-3zone-2026-05-23-postmortem.md §I}.
     */
    private final Map<Integer, ManagedChannel> channelByZone = new LinkedHashMap<>();
    private final AtomicInteger rr = new AtomicInteger();

    // ── etcd 动态发现(多节点部署)────────────────────────────────
    //
    // LoginNodeDiscovery 周期性把 etcd 里 LoginNodeService.rpc/ 的注册结果
    // 通过 updateDynamicEndpoints() 推进来。动态池优先于静态配置:同一 zone
    // 有多个 login 实例时按轮询分摊;etcd 里没有该 zone 的注册时回落到
    // 静态 channelByZone(兼容纯静态配置的旧部署)。

    /** endpoint("host:port") -> 动态发现创建的 channel(创建一次,复用)。 */
    private final ConcurrentHashMap<String, ManagedChannel> dynamicChannels = new ConcurrentHashMap<>();

    /** zone -> 动态 channel 列表。整表原子替换,读方无锁。 */
    private volatile Map<Integer, List<ManagedChannel>> dynamicByZone = Map.of();

    private final MethodDescriptor<LoginRequestProto, LoginResponseProto> loginMethod;
    private final MethodDescriptor<RefreshTokenRequestProto, RefreshTokenResponseProto> refreshTokenMethod;
    private final MethodDescriptor<AssignGateRequestProto, AssignGateResponseProto> assignGateMethod;
    private final MethodDescriptor<QueryQueueStatusRequestProto, QueryQueueStatusResponseProto> queueStatusMethod;
    private final MethodDescriptor<ZoneRoleCountRequestProto, ZoneRoleCountResponseProto> zoneRoleCountMethod;
    private final MethodDescriptor<AccountDeletionRequestProto, AccountDeletionResponseProto> requestAccountDeletionMethod;
    private final MethodDescriptor<CancelAccountDeletionRequestProto, AccountDeletionResponseProto> cancelAccountDeletionMethod;
    private final MethodDescriptor<SubmitRealNameRequestProto, SubmitRealNameResponseProto> submitRealNameMethod;
    private final MethodDescriptor<PassportEventRequestProto, PassportEventResponseProto> handlePassportEventMethod;

    public LoginRpcClient(LoginGrpcProperties props, ObservationRegistry observationRegistry) {
        this.props = props;
        this.traceInterceptor = new ObservationGrpcClientInterceptor(observationRegistry);
        this.loginMethod = MethodDescriptor.<LoginRequestProto, LoginResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_LOGIN)
                .setRequestMarshaller(new LoginRequestMarshaller())
                .setResponseMarshaller(new LoginResponseMarshaller())
                .build();
        this.refreshTokenMethod = MethodDescriptor.<RefreshTokenRequestProto, RefreshTokenResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_REFRESH_TOKEN)
                .setRequestMarshaller(new RefreshTokenRequestMarshaller())
                .setResponseMarshaller(new RefreshTokenResponseMarshaller())
                .build();
        this.assignGateMethod = MethodDescriptor.<AssignGateRequestProto, AssignGateResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_ASSIGN_GATE)
                .setRequestMarshaller(new AssignGateRequestMarshaller())
                .setResponseMarshaller(new AssignGateResponseMarshaller())
                .build();
        this.queueStatusMethod = MethodDescriptor.<QueryQueueStatusRequestProto, QueryQueueStatusResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_QUEUE_STATUS)
                .setRequestMarshaller(new QueryQueueStatusRequestMarshaller())
                .setResponseMarshaller(new QueryQueueStatusResponseMarshaller())
                .build();
        this.zoneRoleCountMethod = MethodDescriptor.<ZoneRoleCountRequestProto, ZoneRoleCountResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_ZONE_ROLE_COUNT)
                .setRequestMarshaller(new ZoneRoleCountRequestMarshaller())
                .setResponseMarshaller(new ZoneRoleCountResponseMarshaller())
                .build();
        this.requestAccountDeletionMethod = MethodDescriptor.<AccountDeletionRequestProto, AccountDeletionResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_REQUEST_ACCOUNT_DELETION)
                .setRequestMarshaller(new AccountDeletionRequestMarshaller())
                .setResponseMarshaller(new AccountDeletionResponseMarshaller())
                .build();
        this.cancelAccountDeletionMethod = MethodDescriptor.<CancelAccountDeletionRequestProto, AccountDeletionResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_CANCEL_ACCOUNT_DELETION)
                .setRequestMarshaller(new CancelAccountDeletionRequestMarshaller())
                .setResponseMarshaller(new AccountDeletionResponseMarshaller())
                .build();
        this.submitRealNameMethod = MethodDescriptor.<SubmitRealNameRequestProto, SubmitRealNameResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_SUBMIT_REAL_NAME)
                .setRequestMarshaller(new SubmitRealNameRequestMarshaller())
                .setResponseMarshaller(new SubmitRealNameResponseMarshaller())
                .build();
        this.handlePassportEventMethod = MethodDescriptor.<PassportEventRequestProto, PassportEventResponseProto>newBuilder()
                .setType(MethodDescriptor.MethodType.UNARY)
                .setFullMethodName(METHOD_HANDLE_PASSPORT_EVENT)
                .setRequestMarshaller(new PassportEventRequestMarshaller())
                .setResponseMarshaller(new PassportEventResponseMarshaller())
                .build();
    }

    @PostConstruct
    void start() {
        String[] eps = props.getEndpoints().split(",");
        for (String raw : eps) {
            String ep = raw.trim();
            if (ep.isEmpty()) continue;

            // Two accepted shapes:
            //   "host:port"            — bare endpoint, joins the round-robin pool only
            //   "<zoneId>=host:port"   — also indexed by zone for zone-aware routing
            // Mixing both is allowed: zone-tagged endpoints route all zone-bound
            // calls, unzoned ones only serve RefreshToken (which has no zone).
            Integer zoneTag = null;
            int eq = ep.indexOf('=');
            if (eq > 0) {
                String prefix = ep.substring(0, eq).trim();
                try {
                    zoneTag = Integer.parseInt(prefix);
                } catch (NumberFormatException nfe) {
                    log.warn("login.grpc endpoint zone prefix not a number, ignoring zone tag: {}", ep);
                    zoneTag = null;
                }
                ep = ep.substring(eq + 1).trim();
            }

            String[] hp = ep.split(":");
            if (hp.length != 2) {
                log.warn("login.grpc endpoint malformed, skipped: {}", ep);
                continue;
            }
            // keepAliveWithoutCalls 必须是 false —— 空闲时发 ping 会被服务端当成滥用踢断。
            //
            // 对端是 go-zero(grpc-go)的 zrpc server,全仓没有配任何
            // keepalive.EnforcementPolicy,即沿用 grpc-go 默认强制策略。它的 handlePing
            // 在「无 active stream 且 !PermitWithoutStream」时,只要距上次 ping 不足
            // defaultPingTimeout(**2 小时**)就记一次 strike;而 strike 只有服务端真正
            // 写 header/data 时才清零(PING ACK 不算)。strike 超过 maxPingStrikes=2 就发
            // GOAWAY(ENHANCE_YOUR_CALM, "too_many_pings") 并关连接。
            // 于是任何一条空闲约两分钟的 channel 都会被反复踢断,grpc-java 收到
            // too_many_pings 后还会按 AtomicBackoff 把 keepAliveTime 永久翻倍,
            // 几次之后探活间隔被顶到实际失效 —— 恰好毁掉这几行想要的能力。
            //
            // ⚠️ 注意「把 keepAliveTime 提到 5 分钟」修不了:空闲分支比的是 2 小时那个常量,
            // 不是 MinTime(5min)。只有停掉空闲 ping(本行),或在服务端显式设
            // KeepaliveEnforcementPolicy{PermitWithoutStream: true} 才行 —— 后者要改
            // Go 侧 zrpc 启动参数,两端口径得一起动,这里先按单端安全的做法收口。
            //
            // 停掉空闲探活不会留下盲区:go-zero 服务端本就设了 MaxConnectionIdle=5min
            // 会主动关空闲连接,且每个调用都有 timeout-ms 的 deadline,死连接在下一次
            // 真实调用时即被发现并重连。
            ManagedChannel ch = ManagedChannelBuilder.forAddress(hp[0], Integer.parseInt(hp[1]))
                    .usePlaintext()
                    .keepAliveTime(30, TimeUnit.SECONDS)
                    .keepAliveTimeout(10, TimeUnit.SECONDS)
                    .keepAliveWithoutCalls(false)
                    .intercept(traceInterceptor)
                    .build();
            channels.add(ch);
            if (zoneTag != null) {
                ManagedChannel prev = channelByZone.put(zoneTag, ch);
                if (prev != null) {
                    log.warn("login.grpc duplicate zone tag {} — overriding previous channel", zoneTag);
                }
                log.info("login.rpc channel up (zone={}): {}", zoneTag, ep);
            } else {
                log.info("login.rpc channel up: {}", ep);
            }
        }
        if (channels.isEmpty()) {
            log.warn("LoginRpcClient has no endpoints; /api/login will fail");
        }
    }

    @PreDestroy
    void stop() {
        var all = new ArrayList<>(channels);
        all.addAll(dynamicChannels.values());
        for (var ch : all) {
            ch.shutdown();
            try {
                ch.awaitTermination(5, TimeUnit.SECONDS);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
            }
        }
    }

    /**
     * 用 etcd 发现结果整体替换动态路由表(由 {@link LoginNodeDiscovery}
     * 周期调用)。endpoint 形如 {@code host:port};已存在的 channel 复用,
     * 新出现的创建,从 etcd 消失的关停回收。调用方保证 etcd 查询失败时
     * 不调用本方法(保留 last-known-good 路由)。
     */
    public void updateDynamicEndpoints(Map<Integer, List<String>> endpointsByZone) {
        Map<Integer, List<ManagedChannel>> next = new LinkedHashMap<>();
        Set<String> live = new HashSet<>();
        for (var entry : endpointsByZone.entrySet()) {
            List<ManagedChannel> chs = new ArrayList<>();
            for (String ep : entry.getValue()) {
                if (ep == null || ep.isBlank()) continue;
                live.add(ep);
                ManagedChannel ch = dynamicChannels.computeIfAbsent(ep, this::buildDynamicChannel);
                if (ch != null) chs.add(ch);
            }
            if (!chs.isEmpty()) next.put(entry.getKey(), chs);
        }
        dynamicByZone = next;

        // 回收 etcd 里已消失的节点。grpc shutdown() 是优雅关闭,在途调用
        // 会完成;新路由表已不含该 channel,不会再被选中。
        for (var it = dynamicChannels.entrySet().iterator(); it.hasNext(); ) {
            var entry = it.next();
            if (!live.contains(entry.getKey())) {
                it.remove();
                entry.getValue().shutdown();
                log.info("login.rpc dynamic channel retired: {}", entry.getKey());
            }
        }
    }

    /**
     * 断线的通道每轮(缺省 5 秒)都马上重连一次。grpc-java 的重连间隔会一路翻到 2 分钟,login 已经起来了,
     * 玩家登录还要再失败一两分钟。连着的通道不受影响(docs/design/infra-reconnect-overview.md §4.2 R21)。
     */
    @Scheduled(fixedDelayString = "${login.grpc.discovery-interval-ms:5000}")
    void reconnectBrokenChannels() {
        channels.forEach(ManagedChannel::resetConnectBackoff);
        dynamicChannels.values().forEach(ManagedChannel::resetConnectBackoff);
    }

    /** 当前动态路由表快照(仅测试/观测用)。 */
    public Map<Integer, Integer> dynamicRoutingSnapshot() {
        Map<Integer, Integer> out = new LinkedHashMap<>();
        for (var e : dynamicByZone.entrySet()) out.put(e.getKey(), e.getValue().size());
        return out;
    }

    private ManagedChannel buildDynamicChannel(String ep) {
        int colon = ep.lastIndexOf(':');
        if (colon <= 0 || colon == ep.length() - 1) {
            log.warn("login.rpc dynamic endpoint malformed, skipped: {}", ep);
            return null;
        }
        final int port;
        try {
            port = Integer.parseInt(ep.substring(colon + 1));
        } catch (NumberFormatException nfe) {
            log.warn("login.rpc dynamic endpoint port malformed, skipped: {}", ep);
            return null;
        }
        // keepAliveWithoutCalls 必须是 false,理由见 start() 里静态通道的注释:go-zero 服务端沿用 grpc-go 缺省强制策略,
        // 空闲时发 ping 会被当成滥用、以 too_many_pings 踢断,grpc-java 随后还会把探活间隔永久翻倍。
        // 8-10 修静态通道时这里还不存在,8-17 新增动态通道时又写回了 true;etcd 发现开着时走的正是这条通道
        // (docs/design/infra-reconnect-overview.md §4 R16)。
        ManagedChannel ch = ManagedChannelBuilder.forAddress(ep.substring(0, colon), port)
                .usePlaintext()
                .keepAliveTime(30, TimeUnit.SECONDS)
                .keepAliveTimeout(10, TimeUnit.SECONDS)
                .keepAliveWithoutCalls(false)
                .intercept(traceInterceptor)
                .build();
        log.info("login.rpc dynamic channel up: {}", ep);
        return ch;
    }

    /**
     * Zone-aware Login: routes to the {@code login.rpc} instance that watches
     * gates for the given zone. A missing zone mapping is a configuration error
     * and never falls back to another zone.
     */
    public LoginResponseProto login(LoginRequestProto req, int zoneId) {
        // Login 可能创建账号壳并签发 access/refresh token。响应丢失时结果
        // 不确定；没有幂等键就自动重试会重复执行这些副作用。
        return unaryCall(loginMethod, req, zoneId, true, false);
    }

    /** Calls {@code ClientPlayerLogin.RefreshToken}. Throws on terminal failure. */
    public RefreshTokenResponseProto refreshToken(RefreshTokenRequestProto req) {
        // RefreshToken 是一次性轮换:服务端每次成功调用都会签发新 access/refresh 对
        // 并原子删除旧 refresh token。login 有重放宽限窗口(TokenConfig.RefreshReuseGrace,
        // 缺省 30s):窗口内拿同一旧 token 重放,只要新 refresh 还没用过,就原样返回同一对;
        // 窗口外重放已轮换的旧 token 被当作泄漏信号,吊销那次登录的整条令牌线
        // (docs/design/dual-token-authentication.md)。
        // 网关仍不自动重试:窗口可能被配成 0,那时重试就是一次窗口外重用,会把刚签出的
        // 那一对连同整条线一起吊销。失败直接上抛,重试留给客户端(在窗口内拿原 token 重发)。
        return unaryCall(refreshTokenMethod, req, 0, false, false);
    }

    /**
     * Zone-aware AssignGate: see {@link #login(LoginRequestProto, int)} for
     * routing semantics.
     */
    public AssignGateResponseProto assignGate(AssignGateRequestProto req, int zoneId) {
        // AssignGate 可能入队/放行账号并签发 Gate token，因此不是纯读。
        return unaryCall(assignGateMethod, req, zoneId, true, false);
    }

    /**
     * Zone-aware QueryQueueStatus: when the queue token was issued by a
     * specific zone's login, the status poll has to come back to the same
     * instance — otherwise the lookup can't find the queue entry.
     */
    public QueryQueueStatusResponseProto queryQueueStatus(QueryQueueStatusRequestProto req, int zoneId) {
        // QueryQueueStatus 也不是纯读：轮询已放行条目可能消费/推进队列状态，
        // 并返回新签发的 Gate 连接材料。
        return unaryCall(queueStatusMethod, req, zoneId, true, false);
    }

    /**
     * 本区一共建过多少角色({@code LoginPreGate.GetZoneRoleCount},2026-11-12,RoleCapacityGuard 用):login 转问
     * data_service,按合服之后的最终区算,删角不减。按区选路、没有该区的通道直接失败,不跨区兜底(login 也会拒绝别区的问)。
     * 纯读,UNAVAILABLE / DEADLINE_EXCEEDED 按 {@code login.grpc.retry} 重试,可能落到同区另一个实例。
     * 读不到时抛异常(StatusRuntimeException / IllegalStateException),从不返回一个兜底的 0。
     */
    public long getZoneRoleCount(int zoneId) {
        return unaryCall(zoneRoleCountMethod, new ZoneRoleCountRequestProto(zoneId), zoneId, true, true).roles;
    }

    /**
     * 申请注销({@code LoginPreGate.RequestAccountDeletion}):与 Login 同一个按区选路器,没有该区的通道直接失败,不跨区兜底。
     * 与 Login 一样不自动重试:请求里的第三方凭据与 Apple 授权码是一次性的,结局未知时重放会被渠道当成已用过,
     * 把可能已经受理的申请回成「需要重新授权」。失败原样上抛,重试留给客户端(重新认证后重发)。
     */
    public AccountDeletionResponseProto requestAccountDeletion(AccountDeletionRequestProto req, int zoneId) {
        return unaryCall(requestAccountDeletionMethod, req, zoneId, true, false);
    }

    /**
     * 撤销注销({@code LoginPreGate.CancelAccountDeletion}):选路同上。服务端幂等,但沿用 Login 的口径不自动重试,
     * 失败原样上抛,客户端拿同一个 access token 重发是安全的。
     */
    public AccountDeletionResponseProto cancelAccountDeletion(CancelAccountDeletionRequestProto req, int zoneId) {
        return unaryCall(cancelAccountDeletionMethod, req, zoneId, true, false);
    }

    /**
     * 实名提交({@code LoginPreGate.SubmitRealName}):选路同 Login。不自动重试:每次提交都占账号当天的一次名额,
     * 客户端看到失败再决定是否重提。
     */
    public SubmitRealNameResponseProto submitRealName(SubmitRealNameRequestProto req, int zoneId) {
        return unaryCall(submitRealNameMethod, req, zoneId, true, false);
    }

    /**
     * 官方通行证回调({@code LoginPreGate.HandlePassportEvent},docs/design/official-passport-registration.md §3.7):
     * 令牌存在全地域共用的登录域,任一 login 都能处理,不按区选路。服务端只拿回调找人、按通行证此刻的状态处理,幂等,可以重试。
     */
    public PassportEventResponseProto handlePassportEvent(byte[] payload) {
        return unaryCall(handlePassportEventMethod, new PassportEventRequestProto(payload), 0, false, true);
    }

    private <Q, R> R unaryCall(
            MethodDescriptor<Q, R> method,
            Q req,
            int zoneId,
            boolean zoneRequired,
            boolean retrySafe) {
        if (zoneRequired && zoneId <= 0) {
            throw new IllegalArgumentException("login.rpc zone-aware call requires a positive zone id: "
                    + method.getFullMethodName());
        }

        int attempts = retrySafe ? 1 + Math.max(0, props.getRetry()) : 1;
        StatusRuntimeException last = null;
        for (int i = 0; i < attempts; i++) {
            // 每次尝试重新选 channel:同 zone 多 login 实例时,重试能落到
            // 另一个实例上(单实例故障的自然 failover)。
            ManagedChannel ch = pickChannel(method, zoneId, zoneRequired);
            // deadline 必须**每次尝试**单独计算:withDeadlineAfter 产出的是绝对
            // 时间点,若在循环外只算一次,首次 DEADLINE_EXCEEDED 时预算已经
            // 耗尽,后续所有重试都会瞬时再报 DEADLINE_EXCEEDED —— 重试形同虚设,
            // 还向调用方伪装成"重试过了"。
            CallOptions opts = CallOptions.DEFAULT.withDeadlineAfter(props.getTimeoutMs(), TimeUnit.MILLISECONDS);
            try {
                return ClientCalls.blockingUnaryCall(ch, method, opts, req);
            } catch (StatusRuntimeException e) {
                last = e;
                Status.Code c = e.getStatus().getCode();
                if (!retrySafe || (c != Status.Code.UNAVAILABLE && c != Status.Code.DEADLINE_EXCEEDED)) {
                    throw e;
                }
                log.warn("login.rpc retriable error on {} attempt {}/{}: {}",
                        method.getFullMethodName(), i + 1, attempts, c);
            }
        }
        throw last;
    }

    /**
     * 选路顺序:zone 动态池(etcd 发现,轮询)→ zone 静态配置 → 报错。
     * zone 无关调用(RefreshToken)在「动态全体 + 静态全体」里轮询。
     * 任何情况下都不做跨 zone 兜底(见 channelByZone 注释的压测事故)。
     */
    private ManagedChannel pickChannel(MethodDescriptor<?, ?> method, int zoneId, boolean zoneRequired) {
        if (zoneRequired) {
            List<ManagedChannel> dyn = dynamicByZone.get(zoneId);
            if (dyn != null && !dyn.isEmpty()) {
                return dyn.get(Math.floorMod(rr.getAndIncrement(), dyn.size()));
            }
            ManagedChannel ch = channelByZone.get(zoneId);
            if (ch == null) {
                String message = "login.rpc no endpoint for zone=" + zoneId
                        + " (etcd discovery empty, no static zone mapping)"
                        + " method=" + method.getFullMethodName();
                log.error("{}; refusing cross-zone round-robin fallback", message);
                throw new IllegalStateException(message);
            }
            return ch;
        }

        // RefreshToken 的 token 当前不携带 zone，才允许在全部 channel 间轮询。
        List<ManagedChannel> pool = new ArrayList<>(dynamicChannels.values());
        pool.addAll(channels);
        if (pool.isEmpty()) {
            throw new IllegalStateException("login.rpc no endpoint");
        }
        return pool.get(Math.floorMod(rr.getAndIncrement(), pool.size()));
    }

    // ──────────────────── Protobuf wire encoding ─────────────────────

    /**
     * proto/login/login.proto LoginRequest:
     *   string account = 1;
     *   string password = 2;
     *   string auth_type = 3;
     *   string auth_token = 4;
     *
     * (Gateway also forwards device_id/zone_id via metadata; the proto today
     * does not have those fields, so we don't write them — additive proto
     * upgrade later can pick them up without changing this file's wire output.)
     */
    public static final class LoginRequestProto {
        // Public so cross-package integration tests can capture and assert
        // these via Mockito's ArgumentCaptor — production code never reads
        // them after toBytes() runs. final keeps the value immutable.
        public final String account;
        public final String password;
        public final String authType;
        public final String authToken;

        public LoginRequestProto(String account, String password, String authType, String authToken) {
            this.account   = nullToEmpty(account);
            this.password  = nullToEmpty(password);
            this.authType  = nullToEmpty(authType);
            this.authToken = nullToEmpty(authToken);
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(64);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (!account.isEmpty())   out.writeString(1, account);
            if (!password.isEmpty())  out.writeString(2, password);
            if (!authType.isEmpty())  out.writeString(3, authType);
            if (!authToken.isEmpty()) out.writeString(4, authToken);
            out.flush();
            return baos.toByteArray();
        }
    }

    /**
     * proto/login/login.proto LoginResponse:
     *   TipInfoMessage error_message = 1;                    (group/message — skipped, parsed lazily)
     *   repeated AccountSimplePlayerWrapper players = 2;     (解析 wrapper.player 的 player_id=1、zone_id=4 与 name=5;level 不在 proto 里)
     *   string access_token = 3;
     *   string refresh_token = 4;
     *   int64  access_token_expire = 5;
     *   int64  refresh_token_expire = 6;
     *   uint32 account_deletion_state = 7;          (账号注销,docs/design/account-deletion.md §4.3、§4.5)
     *   int64  account_deletion_execute_after = 8;
     *   int64  previous_account_deleted_at = 9;
     */
    public static final class LoginResponseProto {
        public Integer errorCode;       // populated if error_message present and we can crack it
        public String  errorMessage;
        public List<LoginResponse.PlayerInfo> players = new ArrayList<>();
        public String  accessToken;
        public String  refreshToken;
        public long    accessTokenExpire;
        public long    refreshTokenExpire;
        public int     accountDeletionState;
        public long    accountDeletionExecuteAfter;
        public long    previousAccountDeletedAt;
        /** 字段 10 AntiAddictionStatus;null = 部署没开防沉迷。 */
        public AntiAddictionProto antiAddiction;

        public boolean hasError() {
            return (errorCode != null && errorCode != 0)
                    || (errorMessage != null && !errorMessage.isEmpty() && (errorCode == null || errorCode != 0));
        }
    }

    private static String nullToEmpty(String s) { return s == null ? "" : s; }

    private static final class LoginRequestMarshaller implements MethodDescriptor.Marshaller<LoginRequestProto> {
        @Override
        public InputStream stream(LoginRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public LoginRequestProto parse(InputStream stream) {
            // gateway never receives a request — server-side parsing happens in go-zero
            throw new UnsupportedOperationException();
        }
    }

    private static final class LoginResponseMarshaller implements MethodDescriptor.Marshaller<LoginResponseProto> {
        @Override
        public InputStream stream(LoginResponseProto value) {
            throw new UnsupportedOperationException();
        }

        @Override
        public LoginResponseProto parse(InputStream stream) {
            try {
                byte[] bytes = stream.readAllBytes();
                return parseLoginResponse(bytes);
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }

    // ── RefreshToken wire codec ──────────────────────────────────────

    /**
     * proto/login/login.proto RefreshTokenRequest:
     *   string refresh_token = 1;
     */
    public static final class RefreshTokenRequestProto {
        // Public for cross-package test capture, mirroring LoginRequestProto.
        public final String refreshToken;

        public RefreshTokenRequestProto(String refreshToken) {
            this.refreshToken = nullToEmpty(refreshToken);
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(64);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (!refreshToken.isEmpty()) out.writeString(1, refreshToken);
            out.flush();
            return baos.toByteArray();
        }
    }

    /**
     * proto/login/login.proto RefreshTokenResponse:
     *   TipInfoMessage error_message      = 1;
     *   string          access_token      = 2;
     *   string          refresh_token     = 3;
     *   int64           access_token_expire  = 4;
     *   int64           refresh_token_expire = 5;
     */
    public static final class RefreshTokenResponseProto {
        public Integer errorCode;
        public String  errorMessage;
        public String  accessToken;
        public String  refreshToken;
        public long    accessTokenExpire;
        public long    refreshTokenExpire;

        public boolean hasError() {
            return (errorCode != null && errorCode != 0)
                    || (errorMessage != null && !errorMessage.isEmpty() && (errorCode == null || errorCode != 0));
        }
    }

    private static final class RefreshTokenRequestMarshaller implements MethodDescriptor.Marshaller<RefreshTokenRequestProto> {
        @Override
        public InputStream stream(RefreshTokenRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public RefreshTokenRequestProto parse(InputStream stream) {
            throw new UnsupportedOperationException();
        }
    }

    private static final class RefreshTokenResponseMarshaller implements MethodDescriptor.Marshaller<RefreshTokenResponseProto> {
        @Override
        public InputStream stream(RefreshTokenResponseProto value) {
            throw new UnsupportedOperationException();
        }

        @Override
        public RefreshTokenResponseProto parse(InputStream stream) {
            try {
                byte[] bytes = stream.readAllBytes();
                return parseRefreshResponse(bytes);
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }

    /**
     * Hand-rolled parser that only reads fields we care about. Unknown fields
     * are skipped using {@link CodedInputStream#skipField}, so additive proto
     * upgrades remain wire-compatible.
     *
     * <p>包级可见只为让 {@code LoginRpcClientParseTest} 直接喂手编字节;
     * 生产代码的唯一调用方仍是 {@code LoginResponseMarshaller}。
     */
    static LoginResponseProto parseLoginResponse(byte[] bytes) throws IOException {
        LoginResponseProto resp = new LoginResponseProto();
        CodedInputStream in = CodedInputStream.newInstance(bytes);
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            int field = tag >>> 3;
            switch (field) {
                case 1 -> {
                    int len = in.readRawVarint32();
                    int oldLimit = in.pushLimit(len);
                    while (!in.isAtEnd()) {
                        int subTag = in.readTag();
                        int subField = subTag >>> 3;
                        int wire = subTag & 0x7;
                        if (subField == 1 && wire == 0) {
                            resp.errorCode = (int) in.readInt64();
                        } else if (subField == 2 && wire == 2) {
                            resp.errorMessage = in.readString();
                        } else {
                            in.skipField(subTag);
                        }
                    }
                    in.popLimit(oldLimit);
                }
                case 2 -> {
                    // repeated AccountSimplePlayerWrapper players:
                    //   wrapper.player = 1 (message) -> AccountSimplePlayer
                    //     player_id = 1 (varint)
                    //     zone_id   = 4 (varint,角色现在所在的区;login 已按归属映射解析,0 = 旧数据未设置)
                    //     name      = 5 (string,角色名副本;真源是 data_service 全局库 player_name)
                    // class_id / gender(2/3)网关用不到,走 skipField。
                    // 老版本 login 不发字段 5,此时 name 保持 null,客户端按空名处理。
                    int len = in.readRawVarint32();
                    int oldLimit = in.pushLimit(len);
                    long playerId = 0;
                    long zoneId = 0;
                    String name = null;
                    while (!in.isAtEnd()) {
                        int subTag = in.readTag();
                        int subField = subTag >>> 3;
                        int wire = subTag & 0x7;
                        if (subField == 1 && wire == 2) {
                            int innerLen = in.readRawVarint32();
                            int innerLimit = in.pushLimit(innerLen);
                            while (!in.isAtEnd()) {
                                int pTag = in.readTag();
                                int pField = pTag >>> 3;
                                int pWire = pTag & 0x7;
                                if (pField == 1 && pWire == 0) {
                                    playerId = in.readUInt64();
                                } else if (pField == 4 && pWire == 0) {
                                    zoneId = Integer.toUnsignedLong(in.readUInt32());
                                } else if (pField == 5 && pWire == 2) {
                                    name = in.readStringRequireUtf8();
                                } else {
                                    in.skipField(pTag);
                                }
                            }
                            in.popLimit(innerLimit);
                        } else {
                            in.skipField(subTag);
                        }
                    }
                    in.popLimit(oldLimit);
                    LoginResponse.PlayerInfo p = new LoginResponse.PlayerInfo();
                    p.setPlayerId(playerId);
                    p.setZoneId(zoneId);
                    p.setName(name);
                    resp.players.add(p);
                }
                case 3 -> resp.accessToken = in.readString();
                case 4 -> resp.refreshToken = in.readString();
                case 5 -> resp.accessTokenExpire = in.readInt64();
                case 6 -> resp.refreshTokenExpire = in.readInt64();
                case 7 -> resp.accountDeletionState = in.readUInt32();
                case 8 -> resp.accountDeletionExecuteAfter = in.readInt64();
                case 9 -> resp.previousAccountDeletedAt = in.readInt64();
                case 10 -> resp.antiAddiction = parseAntiAddiction(in);
                default -> in.skipField(tag);
            }
        }
        return resp;
    }

    // ── 实名与防沉迷(docs/design/real-name-anti-addiction.md §5.2、§5.3)──────────────

    /**
     * proto/login/login.proto AntiAddictionStatus:
     *   bool   real_name_required = 1;
     *   bool   minor = 2;
     *   uint64 play_deadline_ms = 3;
     */
    public static final class AntiAddictionProto {
        public boolean realNameRequired;
        public boolean minor;
        public long    playDeadlineMs;
    }

    /** 读一个长度前缀的 AntiAddictionStatus;调用方已读过它的 tag。 */
    static AntiAddictionProto parseAntiAddiction(CodedInputStream in) throws IOException {
        AntiAddictionProto status = new AntiAddictionProto();
        int oldLimit = in.pushLimit(in.readRawVarint32());
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            switch (tag >>> 3) {
                case 1 -> status.realNameRequired = in.readBool();
                case 2 -> status.minor = in.readBool();
                case 3 -> status.playDeadlineMs = in.readUInt64();
                default -> in.skipField(tag);
            }
        }
        in.popLimit(oldLimit);
        return status;
    }

    /**
     * proto/login/login.proto SubmitRealNameRequest:
     *   string access_token = 1;
     *   string name = 2;
     *   string id_number = 3;
     * 姓名和身份证号不进日志,toString 也不带它们。
     */
    public static final class SubmitRealNameRequestProto {
        public final String accessToken;
        public final String name;
        public final String idNumber;

        public SubmitRealNameRequestProto(String accessToken, String name, String idNumber) {
            this.accessToken = nullToEmpty(accessToken);
            this.name        = nullToEmpty(name);
            this.idNumber    = nullToEmpty(idNumber);
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(96);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (!accessToken.isEmpty()) out.writeString(1, accessToken);
            if (!name.isEmpty())        out.writeString(2, name);
            if (!idNumber.isEmpty())    out.writeString(3, idNumber);
            out.flush();
            return baos.toByteArray();
        }

        @Override
        public String toString() {
            return "SubmitRealNameRequestProto[redacted]";
        }
    }

    /**
     * proto/login/login.proto SubmitRealNameResponse:
     *   TipInfoMessage error_message = 1;   (id = 1)
     *   AntiAddictionStatus anti_addiction = 2;
     */
    public static final class SubmitRealNameResponseProto {
        public Integer errorCode;   // null 或 0 = 成功
        public AntiAddictionProto antiAddiction;
    }

    static SubmitRealNameResponseProto parseSubmitRealNameResponse(byte[] bytes) throws IOException {
        SubmitRealNameResponseProto resp = new SubmitRealNameResponseProto();
        CodedInputStream in = CodedInputStream.newInstance(bytes);
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            switch (tag >>> 3) {
                case 1 -> {
                    int oldLimit = in.pushLimit(in.readRawVarint32());
                    while (!in.isAtEnd()) {
                        int subTag = in.readTag();
                        if ((subTag >>> 3) == 1 && (subTag & 0x7) == 0) {
                            resp.errorCode = (int) in.readInt64();
                        } else {
                            in.skipField(subTag);
                        }
                    }
                    in.popLimit(oldLimit);
                }
                case 2 -> resp.antiAddiction = parseAntiAddiction(in);
                default -> in.skipField(tag);
            }
        }
        return resp;
    }

    private static final class SubmitRealNameRequestMarshaller implements MethodDescriptor.Marshaller<SubmitRealNameRequestProto> {
        @Override
        public InputStream stream(SubmitRealNameRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public SubmitRealNameRequestProto parse(InputStream stream) {
            throw new UnsupportedOperationException();
        }
    }

    private static final class SubmitRealNameResponseMarshaller implements MethodDescriptor.Marshaller<SubmitRealNameResponseProto> {
        @Override
        public InputStream stream(SubmitRealNameResponseProto value) {
            throw new UnsupportedOperationException();
        }

        @Override
        public SubmitRealNameResponseProto parse(InputStream stream) {
            try {
                return parseSubmitRealNameResponse(stream.readAllBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }

    private static RefreshTokenResponseProto parseRefreshResponse(byte[] bytes) throws IOException {
        RefreshTokenResponseProto resp = new RefreshTokenResponseProto();
        CodedInputStream in = CodedInputStream.newInstance(bytes);
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            int field = tag >>> 3;
            switch (field) {
                case 1 -> {
                    int len = in.readRawVarint32();
                    int oldLimit = in.pushLimit(len);
                    while (!in.isAtEnd()) {
                        int subTag = in.readTag();
                        int subField = subTag >>> 3;
                        int wire = subTag & 0x7;
                        if (subField == 1 && wire == 0) {
                            resp.errorCode = (int) in.readInt64();
                        } else if (subField == 2 && wire == 2) {
                            resp.errorMessage = in.readString();
                        } else {
                            in.skipField(subTag);
                        }
                    }
                    in.popLimit(oldLimit);
                }
                case 2 -> resp.accessToken = in.readString();
                case 3 -> resp.refreshToken = in.readString();
                case 4 -> resp.accessTokenExpire = in.readInt64();
                case 5 -> resp.refreshTokenExpire = in.readInt64();
                default -> in.skipField(tag);
            }
        }
        return resp;
    }

    // ── AssignGate / QueryQueueStatus wire codecs ────────────────────
    //
    // proto/login/login.proto AssignGateRequest:
    //   uint32 zone_id      = 1
    //   string queue_token  = 2
    //   (3 reserved:曾是客户端自报的 account,2026-11-12 删除,不要再写这个号)
    //   string device_id    = 4
    //   string access_token = 5
    //
    // AssignGateResponse: see proto for full layout. Tags here MUST match
    // the proto exactly — that's the entire wire-format contract this
    // hand-coded client relies on. Additive proto changes (new field tags)
    // are forward-compatible because parseAssignGateResponse falls through
    // to skipField for unknown tags.

    public static final class AssignGateRequestProto {
        public final int zoneId;
        public final String queueToken;
        public final String accessToken;
        public final String deviceId;

        public AssignGateRequestProto(int zoneId, String queueToken, String accessToken, String deviceId) {
            this.zoneId = zoneId;
            this.queueToken = nullToEmpty(queueToken);
            this.accessToken = nullToEmpty(accessToken);
            this.deviceId = nullToEmpty(deviceId);
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(64);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (zoneId != 0)             out.writeUInt32(1, zoneId);
            if (!queueToken.isEmpty())   out.writeString(2, queueToken);
            if (!deviceId.isEmpty())     out.writeString(4, deviceId);
            if (!accessToken.isEmpty())  out.writeString(5, accessToken);
            out.flush();
            return baos.toByteArray();
        }
    }

    public static final class AssignGateResponseProto {
        public String ip;
        public int    port;
        public byte[] tokenPayload;
        public byte[] tokenSignature;
        public long   tokenDeadline;
        public String error;

        public int    status;          // 0=ADMITTED, 1=QUEUEING, 2=ERROR, 3=EXPIRED, 4=UNAUTHENTICATED, 5=QUEUE_FULL
        public String queueToken;
        public int    queueRank;
        public int    queueTotal;
        public int    retryAfterMs;
        // 同一台 gate 给小游戏客户端的 WebSocket 地址(proto 字段 12);没有时为 null。
        public String wsUrl;
    }

    private static final class AssignGateRequestMarshaller implements MethodDescriptor.Marshaller<AssignGateRequestProto> {
        @Override
        public InputStream stream(AssignGateRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public AssignGateRequestProto parse(InputStream stream) {
            throw new UnsupportedOperationException();
        }
    }

    private static final class AssignGateResponseMarshaller implements MethodDescriptor.Marshaller<AssignGateResponseProto> {
        @Override
        public InputStream stream(AssignGateResponseProto value) {
            throw new UnsupportedOperationException();
        }

        @Override
        public AssignGateResponseProto parse(InputStream stream) {
            try {
                return parseAssignGateResponse(stream.readAllBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }

    private static AssignGateResponseProto parseAssignGateResponse(byte[] bytes) throws IOException {
        AssignGateResponseProto resp = new AssignGateResponseProto();
        CodedInputStream in = CodedInputStream.newInstance(bytes);
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            int field = tag >>> 3;
            switch (field) {
                case 1 -> resp.ip             = in.readString();
                case 2 -> resp.port           = in.readUInt32();
                case 3 -> resp.tokenPayload   = in.readByteArray();
                case 4 -> resp.tokenSignature = in.readByteArray();
                case 5 -> resp.tokenDeadline  = in.readInt64();
                case 6 -> resp.error          = in.readString();
                case 7 -> resp.status         = in.readUInt32();
                case 8 -> resp.queueToken     = in.readString();
                case 9 -> resp.queueRank      = in.readUInt32();
                case 10 -> resp.queueTotal    = in.readUInt32();
                case 11 -> resp.retryAfterMs  = in.readUInt32();
                case 12 -> resp.wsUrl         = in.readString();
                default -> in.skipField(tag);
            }
        }
        return resp;
    }

    public static final class QueryQueueStatusRequestProto {
        public final String queueToken;

        public QueryQueueStatusRequestProto(String queueToken) {
            this.queueToken = nullToEmpty(queueToken);
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(64);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (!queueToken.isEmpty()) out.writeString(1, queueToken);
            out.flush();
            return baos.toByteArray();
        }
    }

    public static final class QueryQueueStatusResponseProto {
        public int    status;
        public String ip;
        public int    port;
        public byte[] tokenPayload;
        public byte[] tokenSignature;
        public long   tokenDeadline;
        public int    queueRank;
        public int    queueTotal;
        public int    retryAfterMs;
        public String error;
        // 同 AssignGateResponseProto.wsUrl(proto 字段 11)。
        public String wsUrl;
    }

    private static final class QueryQueueStatusRequestMarshaller implements MethodDescriptor.Marshaller<QueryQueueStatusRequestProto> {
        @Override
        public InputStream stream(QueryQueueStatusRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public QueryQueueStatusRequestProto parse(InputStream stream) {
            throw new UnsupportedOperationException();
        }
    }

    private static final class QueryQueueStatusResponseMarshaller implements MethodDescriptor.Marshaller<QueryQueueStatusResponseProto> {
        @Override
        public InputStream stream(QueryQueueStatusResponseProto value) {
            throw new UnsupportedOperationException();
        }

        @Override
        public QueryQueueStatusResponseProto parse(InputStream stream) {
            try {
                return parseQueueStatusResponse(stream.readAllBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }

    private static QueryQueueStatusResponseProto parseQueueStatusResponse(byte[] bytes) throws IOException {
        QueryQueueStatusResponseProto resp = new QueryQueueStatusResponseProto();
        CodedInputStream in = CodedInputStream.newInstance(bytes);
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            int field = tag >>> 3;
            switch (field) {
                case 1 -> resp.status         = in.readUInt32();
                case 2 -> resp.ip             = in.readString();
                case 3 -> resp.port           = in.readUInt32();
                case 4 -> resp.tokenPayload   = in.readByteArray();
                case 5 -> resp.tokenSignature = in.readByteArray();
                case 6 -> resp.tokenDeadline  = in.readInt64();
                case 7 -> resp.queueRank      = in.readUInt32();
                case 8 -> resp.queueTotal     = in.readUInt32();
                case 9 -> resp.retryAfterMs   = in.readUInt32();
                case 10 -> resp.error         = in.readString();
                case 11 -> resp.wsUrl         = in.readString();
                default -> in.skipField(tag);
            }
        }
        return resp;
    }

    /**
     * proto/login/login.proto ZoneRoleCountRequest:
     *   uint32 zone_id = 1;
     */
    public static final class ZoneRoleCountRequestProto {
        public final int zoneId;

        public ZoneRoleCountRequestProto(int zoneId) {
            this.zoneId = zoneId;
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(8);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (zoneId != 0) out.writeUInt32(1, zoneId);
            out.flush();
            return baos.toByteArray();
        }
    }

    /**
     * proto/login/login.proto ZoneRoleCountResponse:
     *   uint64 roles = 1;
     */
    public static final class ZoneRoleCountResponseProto {
        public long roles;
    }

    private static final class ZoneRoleCountRequestMarshaller implements MethodDescriptor.Marshaller<ZoneRoleCountRequestProto> {
        @Override
        public InputStream stream(ZoneRoleCountRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public ZoneRoleCountRequestProto parse(InputStream stream) {
            throw new UnsupportedOperationException();
        }
    }

    private static final class ZoneRoleCountResponseMarshaller implements MethodDescriptor.Marshaller<ZoneRoleCountResponseProto> {
        @Override
        public InputStream stream(ZoneRoleCountResponseProto value) {
            throw new UnsupportedOperationException();
        }

        @Override
        public ZoneRoleCountResponseProto parse(InputStream stream) {
            try {
                return parseZoneRoleCountResponse(stream.readAllBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }

    static ZoneRoleCountResponseProto parseZoneRoleCountResponse(byte[] bytes) throws IOException {
        ZoneRoleCountResponseProto resp = new ZoneRoleCountResponseProto();
        CodedInputStream in = CodedInputStream.newInstance(bytes);
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            if (tag >>> 3 == 1) {
                resp.roles = in.readUInt64();
            } else {
                in.skipField(tag);
            }
        }
        return resp;
    }

    // ── 官方通行证回调 wire codecs(docs/design/official-passport-registration.md §3.7)──────

    /**
     * proto/login/login.proto PassportEventRequest:
     *   bytes payload = 1;
     */
    public static final class PassportEventRequestProto {
        public final byte[] payload;

        public PassportEventRequestProto(byte[] payload) {
            this.payload = payload == null ? new byte[0] : payload;
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(payload.length + 8);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (payload.length != 0) out.writeByteArray(1, payload);
            out.flush();
            return baos.toByteArray();
        }
    }

    /**
     * proto/login/login.proto PassportEventResponse:
     *   uint32 checked_users = 1;
     */
    public static final class PassportEventResponseProto {
        public int checkedUsers;
    }

    private static final class PassportEventRequestMarshaller implements MethodDescriptor.Marshaller<PassportEventRequestProto> {
        @Override
        public InputStream stream(PassportEventRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public PassportEventRequestProto parse(InputStream stream) {
            throw new UnsupportedOperationException();
        }
    }

    private static final class PassportEventResponseMarshaller implements MethodDescriptor.Marshaller<PassportEventResponseProto> {
        @Override
        public InputStream stream(PassportEventResponseProto value) {
            throw new UnsupportedOperationException();
        }

        @Override
        public PassportEventResponseProto parse(InputStream stream) {
            try {
                return parsePassportEventResponse(stream.readAllBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }

    static PassportEventResponseProto parsePassportEventResponse(byte[] bytes) throws IOException {
        PassportEventResponseProto resp = new PassportEventResponseProto();
        CodedInputStream in = CodedInputStream.newInstance(bytes);
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            if (tag >>> 3 == 1) {
                resp.checkedUsers = in.readUInt32();
            } else {
                in.skipField(tag);
            }
        }
        return resp;
    }

    // ── 账号注销 wire codecs(docs/design/account-deletion.md §5)──────

    /**
     * proto/login/login.proto AccountDeletionRequest(凭据字段与 LoginRequest 同义):
     *   string account = 1;
     *   string password = 2;
     *   string auth_type = 3;
     *   string auth_token = 4;
     *   string authorization_code = 5;
     */
    public static final class AccountDeletionRequestProto {
        // 公开只为让跨包测试用 ArgumentCaptor 断言,同 LoginRequestProto。
        public final String account;
        public final String password;
        public final String authType;
        public final String authToken;
        public final String authorizationCode;

        public AccountDeletionRequestProto(String account, String password, String authType, String authToken,
                                           String authorizationCode) {
            this.account           = nullToEmpty(account);
            this.password          = nullToEmpty(password);
            this.authType          = nullToEmpty(authType);
            this.authToken         = nullToEmpty(authToken);
            this.authorizationCode = nullToEmpty(authorizationCode);
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(64);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (!account.isEmpty())           out.writeString(1, account);
            if (!password.isEmpty())          out.writeString(2, password);
            if (!authType.isEmpty())          out.writeString(3, authType);
            if (!authToken.isEmpty())         out.writeString(4, authToken);
            if (!authorizationCode.isEmpty()) out.writeString(5, authorizationCode);
            out.flush();
            return baos.toByteArray();
        }
    }

    /**
     * proto/login/login.proto CancelAccountDeletionRequest:
     *   string access_token = 1;
     */
    public static final class CancelAccountDeletionRequestProto {
        public final String accessToken;

        public CancelAccountDeletionRequestProto(String accessToken) {
            this.accessToken = nullToEmpty(accessToken);
        }

        byte[] toBytes() throws IOException {
            ByteArrayOutputStream baos = new ByteArrayOutputStream(64);
            CodedOutputStream out = CodedOutputStream.newInstance(baos);
            if (!accessToken.isEmpty()) out.writeString(1, accessToken);
            out.flush();
            return baos.toByteArray();
        }
    }

    /**
     * proto/login/login.proto AccountDeletionResponse(申请与撤销共用):
     *   TipInfoMessage error_message = 1;               (id = 1、parameters = 2)
     *   uint32 state = 2;
     *   int64  execute_after = 3;
     *   repeated AccountDeletionBlocker blockers = 4;   (player_id = 1 uint64、reason = 2 string)
     */
    public static final class AccountDeletionResponseProto {
        public Integer errorCode;
        public String  errorMessage;
        public int     state;
        public long    executeAfter;
        public List<AccountDeletionResponse.Blocker> blockers = new ArrayList<>();

        public boolean hasError() {
            return (errorCode != null && errorCode != 0)
                    || (errorMessage != null && !errorMessage.isEmpty() && (errorCode == null || errorCode != 0));
        }
    }

    private static final class AccountDeletionRequestMarshaller implements MethodDescriptor.Marshaller<AccountDeletionRequestProto> {
        @Override
        public InputStream stream(AccountDeletionRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public AccountDeletionRequestProto parse(InputStream stream) {
            throw new UnsupportedOperationException();
        }
    }

    private static final class CancelAccountDeletionRequestMarshaller implements MethodDescriptor.Marshaller<CancelAccountDeletionRequestProto> {
        @Override
        public InputStream stream(CancelAccountDeletionRequestProto value) {
            try {
                return new java.io.ByteArrayInputStream(value.toBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }

        @Override
        public CancelAccountDeletionRequestProto parse(InputStream stream) {
            throw new UnsupportedOperationException();
        }
    }

    private static final class AccountDeletionResponseMarshaller implements MethodDescriptor.Marshaller<AccountDeletionResponseProto> {
        @Override
        public InputStream stream(AccountDeletionResponseProto value) {
            throw new UnsupportedOperationException();
        }

        @Override
        public AccountDeletionResponseProto parse(InputStream stream) {
            try {
                return parseAccountDeletionResponse(stream.readAllBytes());
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }

    /** 包级可见只为让测试直接喂手编字节,同 {@link #parseLoginResponse}。未知字段一律跳过。 */
    static AccountDeletionResponseProto parseAccountDeletionResponse(byte[] bytes) throws IOException {
        AccountDeletionResponseProto resp = new AccountDeletionResponseProto();
        CodedInputStream in = CodedInputStream.newInstance(bytes);
        while (!in.isAtEnd()) {
            int tag = in.readTag();
            int field = tag >>> 3;
            switch (field) {
                case 1 -> {
                    int len = in.readRawVarint32();
                    int oldLimit = in.pushLimit(len);
                    while (!in.isAtEnd()) {
                        int subTag = in.readTag();
                        int subField = subTag >>> 3;
                        int wire = subTag & 0x7;
                        if (subField == 1 && wire == 0) {
                            resp.errorCode = (int) in.readInt64();
                        } else if (subField == 2 && wire == 2) {
                            resp.errorMessage = in.readString();
                        } else {
                            in.skipField(subTag);
                        }
                    }
                    in.popLimit(oldLimit);
                }
                case 2 -> resp.state = in.readUInt32();
                case 3 -> resp.executeAfter = in.readInt64();
                case 4 -> {
                    int len = in.readRawVarint32();
                    int oldLimit = in.pushLimit(len);
                    AccountDeletionResponse.Blocker blocker = new AccountDeletionResponse.Blocker();
                    while (!in.isAtEnd()) {
                        int subTag = in.readTag();
                        int subField = subTag >>> 3;
                        int wire = subTag & 0x7;
                        if (subField == 1 && wire == 0) {
                            blocker.setPlayerId(in.readUInt64());
                        } else if (subField == 2 && wire == 2) {
                            blocker.setReason(in.readString());
                        } else {
                            in.skipField(subTag);
                        }
                    }
                    in.popLimit(oldLimit);
                    resp.blockers.add(blocker);
                }
                default -> in.skipField(tag);
            }
        }
        return resp;
    }
}
