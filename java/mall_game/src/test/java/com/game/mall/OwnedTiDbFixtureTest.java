package com.game.mall;

import static org.junit.jupiter.api.Assertions.*;

import org.junit.jupiter.api.Test;

/** 启动授权只能用一次:真库的 HTTP 用例里默认工厂也会被装配,它要是在装配时就把授权用掉,夹具自己的池就开不出来。 */
class OwnedTiDbFixtureTest {
    @Test void defaultProductionFactoryDoesNotConsumeAGrantWhileBeingWired() {
        // 只构造工厂，不创建连接；缺资格的正常入口仍留给WriterAuthority统一拒绝。
        assertNotNull(new DatabaseConfiguration().normalDataSourceFactory());
    }
}
