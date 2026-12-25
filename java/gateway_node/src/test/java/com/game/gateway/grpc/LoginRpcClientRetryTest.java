package com.game.gateway.grpc;

import com.game.gateway.config.LoginGrpcProperties;
import io.grpc.MethodDescriptor;
import io.grpc.Server;
import io.grpc.ServerBuilder;
import io.grpc.ServerServiceDefinition;
import io.grpc.Status;
import io.grpc.StatusRuntimeException;
import io.grpc.stub.ServerCalls;
import io.micrometer.observation.ObservationRegistry;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

class LoginRpcClientRetryTest {

    private static final String LOGIN_SERVICE = "loginpb.ClientPlayerLogin";
    private static final String PREGATE_SERVICE = "loginpb.LoginPreGate";

    private final Map<String, AtomicInteger> calls = new ConcurrentHashMap<>();
    private Server server;
    private LoginRpcClient client;

    @BeforeEach
    void setUp() throws IOException {
        server = ServerBuilder.forPort(0)
                .addService(failingService(LOGIN_SERVICE, "Login", "RefreshToken"))
                .addService(failingService(PREGATE_SERVICE, "AssignGate", "QueryQueueStatus", "GetZoneRoleCount"))
                .build()
                .start();

        LoginGrpcProperties props = new LoginGrpcProperties();
        props.setEndpoints("1=127.0.0.1:" + server.getPort());
        props.setTimeoutMs(1000);
        props.setRetry(3);
        // 重试语义与追踪无关:NOOP 注册表下出站追踪拦截器原样放行。
        client = new LoginRpcClient(props, ObservationRegistry.NOOP);
        client.start();
    }

    @AfterEach
    void tearDown() {
        if (client != null) {
            client.stop();
        }
        if (server != null) {
            server.shutdownNow();
        }
    }

    @Test
    void sideEffectingRpcsNeverRetryAmbiguousUnavailableResponse() {
        assertUnavailable(() -> client.login(
                new LoginRpcClient.LoginRequestProto("account", "password", "password", ""), 1));
        assertUnavailable(() -> client.refreshToken(
                new LoginRpcClient.RefreshTokenRequestProto("refresh-token")));
        assertUnavailable(() -> client.assignGate(
                new LoginRpcClient.AssignGateRequestProto(1, "", "account", "device"), 1));
        assertUnavailable(() -> client.queryQueueStatus(
                new LoginRpcClient.QueryQueueStatusRequestProto("queue-token"), 1));

        assertEquals(1, callCount(LOGIN_SERVICE + "/Login"));
        assertEquals(1, callCount(LOGIN_SERVICE + "/RefreshToken"));
        assertEquals(1, callCount(PREGATE_SERVICE + "/AssignGate"));
        assertEquals(1, callCount(PREGATE_SERVICE + "/QueryQueueStatus"));
    }

    // 本区角色总数(2026-11-12)是纯读:UNAVAILABLE 按 login.grpc.retry 重试(这里 3 次),之后原样抛出,不兜底成 0。
    @Test
    void readOnlyZoneRoleCountRetriesUnavailableThenThrows() {
        assertUnavailable(() -> client.getZoneRoleCount(1));
        assertEquals(1 + 3, callCount(PREGATE_SERVICE + "/GetZoneRoleCount"));
    }

    @Test
    void zoneBoundRpcsFailBeforeNetworkWhenMappingIsMissing() {
        assertMissingZone(() -> client.login(
                new LoginRpcClient.LoginRequestProto("account", "password", "password", ""), 2), 2);
        assertMissingZone(() -> client.assignGate(
                new LoginRpcClient.AssignGateRequestProto(2, "", "account", "device"), 2), 2);
        assertMissingZone(() -> client.queryQueueStatus(
                new LoginRpcClient.QueryQueueStatusRequestProto("queue-token"), 2), 2);
        assertMissingZone(() -> client.getZoneRoleCount(2), 2);

        // 缺 mapping 必须在选 channel 阶段失败，不能悄悄打到 zone 1。
        assertEquals(0, callCount(LOGIN_SERVICE + "/Login"));
        assertEquals(0, callCount(PREGATE_SERVICE + "/AssignGate"));
        assertEquals(0, callCount(PREGATE_SERVICE + "/QueryQueueStatus"));
        assertEquals(0, callCount(PREGATE_SERVICE + "/GetZoneRoleCount"));
    }

    @Test
    void zoneBoundRpcRejectsUnknownZeroZone() {
        assertThrows(IllegalArgumentException.class, () -> client.login(
                new LoginRpcClient.LoginRequestProto("account", "password", "password", ""), 0));
        assertEquals(0, callCount(LOGIN_SERVICE + "/Login"));
    }

    // login 重启后网关要很快连上,不等 grpc-java 自己的重连间隔(1 秒起、每次乘 1.6、封顶 2 分钟):靠它自己,第 8 次要到 26 秒以后。
    @Test
    void reconnectBrokenChannelsSkipsTheRemainingBackoff() throws Exception {
        AtomicInteger attempts = new AtomicInteger();
        try (ServerSocket dropsEveryConnection = new ServerSocket(0, 50, InetAddress.getLoopbackAddress())) {
            Thread acceptor = new Thread(() -> {
                try {
                    while (true) {
                        dropsEveryConnection.accept().close();
                        attempts.incrementAndGet();
                    }
                } catch (IOException closed) {
                    // 用例结束,套接字关了。
                }
            });
            acceptor.setDaemon(true);
            acceptor.start();
            client.updateDynamicEndpoints(Map.of(1, List.of("127.0.0.1:" + dropsEveryConnection.getLocalPort())));
            assertUnavailable(() -> client.login(
                    new LoginRpcClient.LoginRequestProto("account", "password", "password", ""), 1));

            long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(5);
            while (attempts.get() < 8 && System.nanoTime() < deadline) {
                client.reconnectBrokenChannels();
                Thread.sleep(20);
            }
        }
        assertTrue(attempts.get() >= 8, "connection attempts within 5s: " + attempts.get());
    }

    private void assertUnavailable(Runnable call) {
        StatusRuntimeException error = assertThrows(StatusRuntimeException.class, call::run);
        assertEquals(Status.Code.UNAVAILABLE, error.getStatus().getCode());
    }

    private void assertMissingZone(Runnable call, int zoneId) {
        IllegalStateException error = assertThrows(IllegalStateException.class, call::run);
        assertTrue(error.getMessage().contains("zone=" + zoneId));
    }

    private int callCount(String method) {
        AtomicInteger count = calls.get(method);
        return count == null ? 0 : count.get();
    }

    private ServerServiceDefinition failingService(String serviceName, String... methods) {
        ServerServiceDefinition.Builder service = ServerServiceDefinition.builder(serviceName);
        for (String methodName : methods) {
            String fullMethodName = serviceName + "/" + methodName;
            MethodDescriptor<byte[], byte[]> descriptor = MethodDescriptor.<byte[], byte[]>newBuilder()
                    .setType(MethodDescriptor.MethodType.UNARY)
                    .setFullMethodName(fullMethodName)
                    .setRequestMarshaller(ByteArrayMarshaller.INSTANCE)
                    .setResponseMarshaller(ByteArrayMarshaller.INSTANCE)
                    .build();
            service.addMethod(descriptor, ServerCalls.asyncUnaryCall((request, observer) -> {
                calls.computeIfAbsent(fullMethodName, ignored -> new AtomicInteger()).incrementAndGet();
                observer.onError(Status.UNAVAILABLE.withDescription("ambiguous fake failure").asRuntimeException());
            }));
        }
        return service.build();
    }

    private enum ByteArrayMarshaller implements MethodDescriptor.Marshaller<byte[]> {
        INSTANCE;

        @Override
        public InputStream stream(byte[] value) {
            return new ByteArrayInputStream(value);
        }

        @Override
        public byte[] parse(InputStream stream) {
            try {
                return stream.readAllBytes();
            } catch (IOException e) {
                throw new RuntimeException(e);
            }
        }
    }
}
