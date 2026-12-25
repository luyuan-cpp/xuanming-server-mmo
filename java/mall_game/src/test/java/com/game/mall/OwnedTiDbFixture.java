package com.game.mall;

import com.fasterxml.jackson.core.type.TypeReference;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.game.authority.WriterAuthority;
import com.zaxxer.hikari.HikariDataSource;
import java.io.IOException;
import java.sql.SQLException;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import javax.sql.DataSource;
import org.springframework.boot.autoconfigure.jdbc.DataSourceProperties;
import org.springframework.jdbc.datasource.DriverManagerDataSource;

/**
 * 一条用例独占的 TiDB 库。库、账号和写者资格由 tools/scripts/java_test_database.py 准备,走的是线上那条路、用的是线上那个工具,
 * 所以连接池里的连接和线上的商城进程一样:只能增删改查业务表,改不了表结构。
 * 容器和 COMMAND_ENV 由 tools/scripts/java_real_db_tests.py 准备;没有设 COMMAND_ENV 时,商城的存储用例跑在 H2 上。
 */
final class OwnedTiDbFixture implements AutoCloseable {
    /** 准备测试库的命令,写成 JSON 字符串数组。它把一个 Pod 启动时会拿到的环境变量以 JSON 打到标准输出。 */
    static final String COMMAND_ENV = "MMORPG_TEST_DATABASE_COMMAND";
    private static final ObjectMapper JSON = new ObjectMapper();
    private final Map<String, String> firstBoot;
    private final List<HikariDataSource> pools = new ArrayList<>();

    OwnedTiDbFixture() throws IOException { firstBoot = prepare(); }

    static boolean configured() { return System.getenv(COMMAND_ENV) != null; }

    String jdbcUrl() { return firstBoot.get("MMORPG_SQL_JDBC_URL"); }

    /** 属主连接,只用来改表结构。一次性容器的 root 没有口令。 */
    DataSource schemaOwner() { return new DriverManagerDataSource(jdbcUrl(), "root", ""); }

    /** 一个池就是一次启动:启动授权只能用一次,所以第二个池要在同一个库上再登记一代写者。 */
    HikariDataSource openPool(DataSourceProperties source, CommerceProperties props) throws IOException, SQLException {
        var boot = pools.isEmpty() ? firstBoot : prepare("--schema", jdbcUrl().substring(jdbcUrl().lastIndexOf('/') + 1));
        source.setUsername(boot.get("MMORPG_SQL_USERNAME"));
        source.setPassword(boot.get("MMORPG_SQL_PASSWORD"));
        var environment = new HashMap<>(System.getenv());
        environment.putAll(boot);
        var pool = (HikariDataSource) new DatabaseConfiguration().dataSource(source, props, WriterAuthority.consume(environment));
        pools.add(pool);
        return pool;
    }

    /** 只关连接池:库和账号跟着一次性容器一起删。 */
    @Override public void close() { pools.forEach(HikariDataSource::close); }

    private static Map<String, String> prepare(String... options) throws IOException {
        List<String> command = new ArrayList<>(JSON.readValue(System.getenv(COMMAND_ENV), new TypeReference<List<String>>() { }));
        command.addAll(List.of(options));
        Process process = new ProcessBuilder(command).redirectError(ProcessBuilder.Redirect.INHERIT).start();
        byte[] output = process.getInputStream().readAllBytes();
        try {
            if (process.waitFor() != 0) { throw new IOException("测试库没有准备好,原因见它打到标准错误的内容"); }
        } catch (InterruptedException interrupted) {
            Thread.currentThread().interrupt();
            throw new IOException("等测试库准备好时被中断", interrupted);
        }
        return JSON.readValue(output, new TypeReference<Map<String, String>>() { });
    }
}
