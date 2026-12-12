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
    /** 可选：管理口配置（用于通过代码建桶或签发访问密钥） */
    private Admin admin = new Admin();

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
