package com.game.mall;

import org.junit.jupiter.api.condition.EnabledIfEnvironmentVariable;
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Import;
import org.springframework.context.annotation.Primary;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;

/** 把全部 HTTP 业务用例在真 TiDB 上再跑一遍，不降级到 H2。由 tools/scripts/java_real_db_tests.py 跑，平时跳过。 */
@EnabledIfEnvironmentVariable(named = OwnedTiDbFixture.COMMAND_ENV, matches = ".+")
@DirtiesContext(classMode = DirtiesContext.ClassMode.AFTER_CLASS)
@Import(CommerceTiDBHttpIT.NormalConfiguration.class)
class CommerceTiDBHttpIT extends CommerceHttpFlowTest {
    private static OwnedTiDbFixture database;

    @DynamicPropertySource
    static void realDatabase(DynamicPropertyRegistry registry) throws java.io.IOException {
        database = new OwnedTiDbFixture();
        registry.add("test.mall.datasource", () -> "owned-normal");
        registry.add("spring.datasource.url", database::jdbcUrl);
        // 表已由 prepare-schema 建好；Spring 拿到的账号和线上一样，没有 DDL 权限。
        registry.add("spring.sql.init.mode", () -> "never");
        registry.add("commerce.run-mode", () -> "prod");
        registry.add("commerce.require-tidb", () -> "true");
    }

    @TestConfiguration(proxyBeanMethods = false)
    @ConditionalOnProperty(name = "test.mall.datasource", havingValue = "owned-normal")
    static class NormalConfiguration {
        @Bean @Primary
        DatabaseConfiguration.DataSourceFactory ownedNormalDataSourceFactory() {
            return (source, props) -> database.openPool(source, props);
        }
    }
}