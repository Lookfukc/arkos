package io.arkos;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.net.URLEncoder;
import java.nio.charset.StandardCharsets;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * arkos 管理口 Java 8+ 客户端：用于通过代码创建存储桶与访问密钥（零第三方依赖，兼容 Java 8–21）。
 */
public class ArkosAdminClient {
    private static final Pattern SUCCESS_CODE = Pattern.compile("\"code\"\\s*:\\s*200(?![0-9])");

    private final String endpoint;
    private final String username;
    private final String password;
    private String token = "";

    public static class CreatedKey {
        public final String accessKey;
        public final String secretKey;
        public final String name;

        public CreatedKey(String accessKey, String secretKey, String name) {
            this.accessKey = accessKey;
            this.secretKey = secretKey;
            this.name = name;
        }
    }

    public ArkosAdminClient(String adminEndpoint, String username, String password) {
        if (adminEndpoint == null || adminEndpoint.trim().isEmpty()) {
            throw new IllegalArgumentException("arkos admin: adminEndpoint is required");
        }
        String raw = adminEndpoint.contains("://") ? adminEndpoint : "http://" + adminEndpoint;
        while (raw.endsWith("/")) raw = raw.substring(0, raw.length() - 1);
        this.endpoint = raw;
        this.username = username;
        this.password = password;
    }

    public void login() throws IOException {
        String body = "{\"username\":\"" + esc(username) + "\",\"password\":\"" + esc(password) + "\"}";
        String json = call("POST", "/api/v1/auth/login", body, false);
        this.token = jsonStr(json, "accessToken");
        if (this.token.isEmpty()) throw new IOException("arkos admin: login failed");
    }

    public void createBucket(String name, boolean publicRead, long quotaBytes) throws IOException {
        String body = "{\"name\":\"" + esc(name) + "\",\"publicRead\":" + publicRead + ",\"quotaBytes\":" + quotaBytes + "}";
        call("POST", "/api/v1/buckets", body, true);
    }

    public CreatedKey createKey(String name, String bucket, String prefix, String perm, int expiresDays) throws IOException {
        StringBuilder sb = new StringBuilder();
        sb.append("{\"name\":\"").append(esc(name)).append("\",\"grants\":[{\"bucket\":\"")
          .append(esc(bucket)).append("\",\"prefix\":\"").append(esc(prefix == null ? "" : prefix))
          .append("\",\"perm\":\"").append(esc(perm)).append("\"}]");
        if (expiresDays > 0) sb.append(",\"expiresDays\":").append(expiresDays);
        sb.append("}");
        String json = call("POST", "/api/v1/keys", sb.toString(), true);
        return new CreatedKey(jsonStr(json, "accessKey"), jsonStr(json, "secretKey"), name);
    }

    public void deleteKey(String accessKey) throws IOException {
        call("DELETE", "/api/v1/keys/" + URLEncoder.encode(accessKey, "UTF-8"), null, true);
    }

    /** 一步完成：创建存储桶 + 为该桶创建专属授权密钥。 */
    public CreatedKey createBucketWithKey(String bucket, String keyName, String perm, boolean publicRead, long quotaBytes, int expiresDays)
            throws IOException {
        createBucket(bucket, publicRead, quotaBytes);
        return createKey(
                (keyName == null || keyName.isEmpty()) ? bucket + "-key" : keyName,
                bucket,
                "",
                (perm == null || perm.isEmpty()) ? "readwrite" : perm,
                expiresDays
        );
    }

    private String call(String method, String path, String jsonBody, boolean needAuth) throws IOException {
        if (needAuth && token.isEmpty()) login();
        URL url = new URL(endpoint + path);
        HttpURLConnection conn = (HttpURLConnection) url.openConnection();
        conn.setConnectTimeout(15_000);
        conn.setReadTimeout(30_000);
        conn.setRequestMethod(method);
        if (needAuth) conn.setRequestProperty("Authorization", "Bearer " + token);
        if (jsonBody != null) {
            byte[] bytes = jsonBody.getBytes(StandardCharsets.UTF_8);
            conn.setRequestProperty("Content-Type", "application/json");
            conn.setDoOutput(true);
            conn.setFixedLengthStreamingMode(bytes.length);
            try (OutputStream out = conn.getOutputStream()) {
                out.write(bytes);
            }
        }
        int status = conn.getResponseCode();
        InputStream in = status >= 400 ? conn.getErrorStream() : conn.getInputStream();
        String respText = new String(readAll(in), StandardCharsets.UTF_8);
        conn.disconnect();
        // 业务码写在响应体里；不留死 JSON 的排版（冒号两边有没有空格都认）。
        boolean ok = SUCCESS_CODE.matcher(respText).find();
        if (status < 200 || status >= 300 || !ok) {
            throw new IOException("arkos admin: HTTP " + status + ": " + respText);
        }
        return respText;
    }

    private static byte[] readAll(InputStream in) throws IOException {
        if (in == null) return new byte[0];
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        byte[] buf = new byte[4096];
        int n;
        try {
            while ((n = in.read(buf)) >= 0) out.write(buf, 0, n);
        } finally {
            in.close();
        }
        return out.toByteArray();
    }

    private static String esc(String s) {
        return s.replace("\\", "\\\\").replace("\"", "\\\"");
    }

    private static String jsonStr(String json, String field) {
        Matcher m = Pattern.compile("\"" + field + "\"\\s*:\\s*\"([^\"]*)\"").matcher(json);
        return m.find() ? m.group(1) : "";
    }
}
