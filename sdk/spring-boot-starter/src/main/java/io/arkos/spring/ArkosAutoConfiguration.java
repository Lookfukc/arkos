package io.arkos.spring;

import io.arkos.ArkosAdminClient;
import io.arkos.ArkosClient;
import org.springframework.beans.factory.ObjectProvider;
import org.springframework.boot.autoconfigure.condition.ConditionalOnClass;
import org.springframework.boot.autoconfigure.condition.ConditionalOnExpression;
import org.springframework.boot.autoconfigure.condition.ConditionalOnMissingBean;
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

    // 只在三个必填项都有实际内容时才装配：application.yml 里写 ${ARKOS_ENDPOINT:} 这类占位符时，
    // 属性“存在”但值是空串，@ConditionalOnProperty 仍会匹配，所以这里改成判断文本非空。
    @Bean
    @ConditionalOnMissingBean
    @ConditionalOnExpression("T(org.springframework.util.StringUtils).hasText('${arkos.endpoint:}')"
            + " && T(org.springframework.util.StringUtils).hasText('${arkos.access-key:}')"
            + " && T(org.springframework.util.StringUtils).hasText('${arkos.secret-key:}')")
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
        ).setConnectTimeoutMs(props.getConnectTimeoutMs())
                .setReadTimeoutMs(props.getReadTimeoutMs())
                .setMaxRetries(props.getMaxRetries())
                .setRetryDelayMs(props.getRetryDelayMs());
    }

    @Bean
    @ConditionalOnMissingBean
    @ConditionalOnExpression("T(org.springframework.util.StringUtils).hasText('${arkos.admin.endpoint:}')"
            + " && T(org.springframework.util.StringUtils).hasText('${arkos.admin.username:}')"
            + " && T(org.springframework.util.StringUtils).hasText('${arkos.admin.password:}')")
    public ArkosAdminClient arkosAdminClient(ArkosProperties props) {
        ArkosProperties.Admin adm = props.getAdmin();
        return new ArkosAdminClient(adm.getEndpoint(), adm.getUsername(), adm.getPassword())
                .setConnectTimeoutMs(adm.getConnectTimeoutMs())
                .setReadTimeoutMs(adm.getReadTimeoutMs());
    }

    // 启动时检查 arkos.bucket-name。没有配置任何 arkos.* 的模块（比如只引了依赖的公共包）在这里直接返回，不会去连 arkos。
    @Bean
    public ArkosBucketInitializer arkosBucketInitializer(ArkosProperties props, ObjectProvider<ArkosClient> client,
                                                         ObjectProvider<ArkosAdminClient> admin) {
        return new ArkosBucketInitializer(props, client.getIfAvailable(), admin.getIfAvailable());
    }
}
