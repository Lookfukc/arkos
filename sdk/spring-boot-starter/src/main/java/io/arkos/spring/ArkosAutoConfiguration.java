package io.arkos.spring;

import io.arkos.ArkosAdminClient;
import io.arkos.ArkosClient;
import org.springframework.boot.autoconfigure.condition.ConditionalOnClass;
import org.springframework.boot.autoconfigure.condition.ConditionalOnMissingBean;
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.boot.context.properties.EnableConfigurationProperties;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;

/**
 * arkos Spring Boot 自动装配类，兼容 Spring Boot 2.x 与 3.x。
 */
@Configuration(proxyBeanMethods = false)
@ConditionalOnClass(ArkosClient.class)
@EnableConfigurationProperties(ArkosProperties.class)
public class ArkosAutoConfiguration {

    @Bean
    @ConditionalOnMissingBean
    @ConditionalOnProperty(prefix = "arkos", name = "endpoint")
    public ArkosClient arkosClient(ArkosProperties props) {
        int partSize = Math.max(5, props.getPartSizeMb()) * 1024 * 1024;
        long threshold = (long) Math.max(5, props.getMultipartThresholdMb()) * 1024L * 1024L;
        return new ArkosClient(
                props.getEndpoint(),
                props.getAccessKey(),
                props.getSecretKey(),
                props.getRegion(),
                partSize,
                threshold
        );
    }

    @Bean
    @ConditionalOnMissingBean
    @ConditionalOnProperty(prefix = "arkos.admin", name = "endpoint")
    public ArkosAdminClient arkosAdminClient(ArkosProperties props) {
        ArkosProperties.Admin adm = props.getAdmin();
        return new ArkosAdminClient(adm.getEndpoint(), adm.getUsername(), adm.getPassword());
    }
}
