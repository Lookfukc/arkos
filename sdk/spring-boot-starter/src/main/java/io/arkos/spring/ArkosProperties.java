package io.arkos.spring;

import org.springframework.boot.context.properties.ConfigurationProperties;

/**
 * arkos Spring Boot 配置项（前缀：arkos）。
 */
@ConfigurationProperties(prefix = "arkos")
public class ArkosProperties {
    /** S3 数据口地址，例如 http://127.0.0.1:9000 */
    private String endpoint;
    /** S3 AccessKey */
    private String accessKey;
    /** S3 SecretKey */
    private String secretKey;
    /** S3 区域，默认 us-east-1 */
    private String region = "us-east-1";
    /** 分片上传单片大小（MB），默认 8 */
    private int partSizeMb = 8;
    /** 触发自动分片上传的文件阈值（MB），默认 16 */
    private int multipartThresholdMb = 16;
    /**
     * 存储桶名称，可选。配置后业务代码通过 {@link #getBucketName()} 取它，不必在项目里再配一份；
     * 启动时会检查这个桶，配合 autoCreateBucket 可以在启动时创建它。
     */
    private String bucketName;
    /** 启动时存储桶不存在是否自动创建，默认 false（只检查，不存在时打一条警告，不影响启动） */
    private boolean autoCreateBucket = false;
    /** 自动创建的存储桶是否公开读，默认 false（私有：读取需要签名或临时链接）。公开读需要配置管理口（{@link Admin}） */
    private boolean bucketPublicRead = false;
    /** 可选：管理口配置（用于通过代码建桶或签发访问密钥） */
    private Admin admin = new Admin();
    /** 连接服务端的最长等待时间（毫秒），默认 15000；0 或负数表示用默认值 */
    private int connectTimeoutMs = 0;
    /** 等一次服务端数据的最长时间（毫秒），每次读重新计时，默认 60000；0 或负数表示用默认值 */
    private int readTimeoutMs = 0;
    /** 服务端回「暂时不可用」、或者读取时连接被断开，最多重试这么多次，默认 3；-1 表示不重试 */
    private int maxRetries = 3;
    /** 第一次重试之前等的时间（毫秒），之后逐次加倍，默认 200 */
    private long retryDelayMs = 200;

    public int getConnectTimeoutMs() {
        return connectTimeoutMs;
    }

    public void setConnectTimeoutMs(int connectTimeoutMs) {
        this.connectTimeoutMs = connectTimeoutMs;
    }

    public int getReadTimeoutMs() {
        return readTimeoutMs;
    }

    public void setReadTimeoutMs(int readTimeoutMs) {
        this.readTimeoutMs = readTimeoutMs;
    }

    public int getMaxRetries() {
        return maxRetries;
    }

    public void setMaxRetries(int maxRetries) {
        this.maxRetries = maxRetries;
    }

    public long getRetryDelayMs() {
        return retryDelayMs;
    }

    public void setRetryDelayMs(long retryDelayMs) {
        this.retryDelayMs = retryDelayMs;
    }

    public String getEndpoint() {
        return endpoint;
    }

    public void setEndpoint(String endpoint) {
        this.endpoint = endpoint;
    }

    public String getAccessKey() {
        return accessKey;
    }

    public void setAccessKey(String accessKey) {
        this.accessKey = accessKey;
    }

    public String getSecretKey() {
        return secretKey;
    }

    public void setSecretKey(String secretKey) {
        this.secretKey = secretKey;
    }

    public String getRegion() {
        return region;
    }

    public void setRegion(String region) {
        this.region = region;
    }

    public int getPartSizeMb() {
        return partSizeMb;
    }

    public void setPartSizeMb(int partSizeMb) {
        this.partSizeMb = partSizeMb;
    }

    public int getMultipartThresholdMb() {
        return multipartThresholdMb;
    }

    public void setMultipartThresholdMb(int multipartThresholdMb) {
        this.multipartThresholdMb = multipartThresholdMb;
    }

    /** 存储桶名称；没有配置时为 null 或空串。 */
    public String getBucketName() {
        return bucketName;
    }

    public void setBucketName(String bucketName) {
        this.bucketName = bucketName;
    }

    public boolean isAutoCreateBucket() {
        return autoCreateBucket;
    }

    public void setAutoCreateBucket(boolean autoCreateBucket) {
        this.autoCreateBucket = autoCreateBucket;
    }

    public boolean isBucketPublicRead() {
        return bucketPublicRead;
    }

    public void setBucketPublicRead(boolean bucketPublicRead) {
        this.bucketPublicRead = bucketPublicRead;
    }

    public Admin getAdmin() {
        return admin;
    }

    public void setAdmin(Admin admin) {
        this.admin = admin;
    }

    public static class Admin {
        /** 管理口地址，例如 http://127.0.0.1:9001 */
        private String endpoint;
        /** 管理员登录名 */
        private String username;
        /** 管理员密码 */
        private String password;
        /** 连接管理口的最长等待时间（毫秒），默认 15000；0 或负数表示用默认值 */
        private int connectTimeoutMs = 0;
        /** 等一次管理口数据的最长时间（毫秒），每次读重新计时，默认 30000；0 或负数表示用默认值 */
        private int readTimeoutMs = 0;

        public int getConnectTimeoutMs() {
            return connectTimeoutMs;
        }

        public void setConnectTimeoutMs(int connectTimeoutMs) {
            this.connectTimeoutMs = connectTimeoutMs;
        }

        public int getReadTimeoutMs() {
            return readTimeoutMs;
        }

        public void setReadTimeoutMs(int readTimeoutMs) {
            this.readTimeoutMs = readTimeoutMs;
        }

        public String getEndpoint() {
            return endpoint;
        }

        public void setEndpoint(String endpoint) {
            this.endpoint = endpoint;
        }

        public String getUsername() {
            return username;
        }

        public void setUsername(String username) {
            this.username = username;
        }

        public String getPassword() {
            return password;
        }

        public void setPassword(String password) {
            this.password = password;
        }
    }
}
