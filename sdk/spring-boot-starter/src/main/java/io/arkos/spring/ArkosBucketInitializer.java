package io.arkos.spring;

import io.arkos.ArkosAdminClient;
import io.arkos.ArkosClient;
import org.apache.commons.logging.Log;
import org.apache.commons.logging.LogFactory;
import org.springframework.beans.factory.InitializingBean;

import java.io.IOException;

/**
 * 启动时检查配置的存储桶（arkos.bucket-name）。
 *
 * <p>arkos.auto-create-bucket 为 true 时：桶不存在就创建，创建失败则应用启动失败。
 * 配置了管理口（arkos.admin.*）时检查和创建都走管理口，可以指定公开读；否则用访问密钥走数据口，密钥需要有「管理」权限，建出来的桶是私有的。
 *
 * <p>arkos.auto-create-bucket 为 false（默认）时：只检查一次，桶不存在或者检查不了都只打一条警告，不影响启动。
 */
public class ArkosBucketInitializer implements InitializingBean {

    private final ArkosProperties props;
    private final ArkosClient client;
    private final ArkosAdminClient admin;
    private final Log logger = LogFactory.getLog(ArkosBucketInitializer.class);

    /**
     * @param client 数据口客户端；没有配置 arkos.endpoint 等必填项时为 null
     * @param admin  管理口客户端；没有配置 arkos.admin.* 时为 null
     */
    public ArkosBucketInitializer(ArkosProperties props, ArkosClient client, ArkosAdminClient admin) {
        this.props = props;
        this.client = client;
        this.admin = admin;
    }

    @Override
    public void afterPropertiesSet() {
        String bucket = props.getBucketName() == null ? "" : props.getBucketName().trim();
        if (bucket.isEmpty()) {
            if (props.isAutoCreateBucket()) {
                throw new IllegalStateException("arkos: arkos.auto-create-bucket 已开启，但没有配置 arkos.bucket-name");
            }
            return;
        }
        if (admin == null && client == null) {
            if (props.isAutoCreateBucket()) {
                throw new IllegalStateException("arkos: arkos.auto-create-bucket 已开启，但没有可用的客户端。"
                        + "请配置 arkos.endpoint、arkos.access-key、arkos.secret-key");
            }
            logger.warn("arkos: 配置了存储桶 " + bucket + "，但没有配置 arkos.endpoint、arkos.access-key、arkos.secret-key，启动时跳过存储桶检查");
            return;
        }
        if (!props.isAutoCreateBucket()) {
            checkOnly(bucket);
            return;
        }
        if (props.isBucketPublicRead() && admin == null) {
            throw new IllegalStateException("arkos: arkos.bucket-public-read 需要通过管理口设置。"
                    + "请配置 arkos.admin.endpoint、arkos.admin.username、arkos.admin.password，或者把 arkos.bucket-public-read 设为 false");
        }
        ensureBucket(bucket);
    }

    private void checkOnly(String bucket) {
        try {
            if (!exists(bucket)) {
                logger.warn("arkos: 配置的存储桶 " + bucket + " 不存在。arkos.auto-create-bucket 没有开启，启动时不会创建它");
            }
        } catch (IOException e) {
            logger.warn("arkos: 启动时检查存储桶 " + bucket + " 没有成功，跳过检查: " + e.getMessage());
        }
    }

    private void ensureBucket(String bucket) {
        try {
            if (exists(bucket)) {
                logger.info("arkos: 存储桶 " + bucket + " 已存在");
                return;
            }
            if (admin != null) {
                admin.createBucket(bucket, props.isBucketPublicRead(), 0L);
            } else {
                client.createBucket(bucket);
            }
            logger.info("arkos: 已创建存储桶 " + bucket + (props.isBucketPublicRead() ? "（公开读）" : "（私有）"));
        } catch (IOException e) {
            // 同时启动的几个实例可能已经有一个把桶建好了：创建因为「已存在」之类的原因失败时再看一眼，已经有了就算成功。
            // 超时、连不上、没有权限这些原因再看也是一样的结果，就不重复等了。
            boolean createdElsewhere = false;
            if (hint(e.getMessage()).isEmpty()) {
                try {
                    createdElsewhere = exists(bucket);
                } catch (IOException ignored) {
                    // 检查不了就按创建失败处理
                }
            }
            if (createdElsewhere) {
                logger.info("arkos: 存储桶 " + bucket + " 已存在");
                return;
            }
            throw new IllegalStateException("arkos: 自动创建存储桶 " + bucket + " 失败: " + e.getMessage() + hint(e.getMessage()), e);
        }
    }

    /** 存储桶是否存在。配置了管理口走管理口，否则用访问密钥走数据口。 */
    private boolean exists(String bucket) throws IOException {
        return admin != null ? admin.bucketExists(bucket) : client.bucketExists(bucket);
    }

    private static String hint(String message) {
        String m = message == null ? "" : message;
        if (m.contains("HTTP 403")) {
            return "。访问密钥需要有「管理」权限才能检查和创建存储桶；或者配置 arkos.admin.* 改走管理口";
        }
        if (m.contains("HTTP 401")) {
            return "。管理口的用户名或密码不对，请检查 arkos.admin.username、arkos.admin.password";
        }
        if (m.contains("Connection refused") || m.contains("Failed to connect") || m.contains("timed out")) {
            return "。请确认地址是否正确、arkos 是否已经启动";
        }
        return "";
    }
}
