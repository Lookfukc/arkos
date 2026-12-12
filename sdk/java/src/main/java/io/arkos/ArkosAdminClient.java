package io.arkos;

import java.io.IOException;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * arkos 管理口 Java 11+ 客户端：用于通过代码创建存储桶与访问密钥（零第三方依赖）。
 */
public class ArkosAdminClient {
    private final String endpoint;
    private final String username;
    private final String password;
    private final HttpClient http;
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
        String raw = adminEndpoint.contains("://") ? adminEndpoint : "http://" + adminEndpoint;
        while (raw.endsWith("/")) raw = raw.substring(0, raw.length() - 1);
        this.endpoint = raw;
        this.username = username;
        this.password = password;
        this.http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(15)).build();
    }

    public void login() throws IOException, InterruptedException {
        String body = "{\"username\":\"" + esc(username) + "\",\"password\":\"" + esc(password) + "\"}";
        String json = call("POST", "/api/v1/auth/login", body, false);
        this.token = jsonStr(json, "accessToken");
        if (this.token.isEmpty()) throw new IOException("arkos admin: login failed");
    }

    public void createBucket(String name, boolean publicRead, long quotaBytes) throws IOException, InterruptedException {
        String body = "{\"name\":\"" + esc(name) + "\",\"publicRead\":" + publicRead + ",\"quotaBytes\":" + quotaBytes + "}";
        call("POST", "/api/v1/buckets", body, true);
    }

    public CreatedKey createKey(String name, String bucket, String prefix, String perm, int expiresDays) throws IOException, InterruptedException {
        StringBuilder sb = new StringBuilder();
        sb.append("{\"name\":\"").append(esc(name)).append("\",\"grants\":[{\"bucket\":\"")
          .append(esc(bucket)).append("\",\"prefix\":\"").append(esc(prefix == null ? "" : prefix))
          .append("\",\"perm\":\"").append(esc(perm)).append("\"}]");
        if (expiresDays > 0) sb.append(",\"expiresDays\":").append(expiresDays);
        sb.append("}");
        String json = call("POST", "/api/v1/keys", sb.toString(), true);
        return new CreatedKey(jsonStr(json, "accessKey"), jsonStr(json, "secretKey"), name);
    }

    public void deleteKey(String accessKey) throws IOException, InterruptedException {
        call("DELETE", "/api/v1/keys/" + URLEncoder.encode(accessKey, StandardCharsets.UTF_8), null, true);
    }

    /** 一步完成：创建存储桶 + 为该桶创建专属授权密钥。 */
    public CreatedKey createBucketWithKey(String bucket, String keyName, String perm, boolean publicRead, long quotaBytes, int expiresDays)
            throws IOException, InterruptedException {
        createBucket(bucket, publicRead, quotaBytes);
        return createKey(
                (keyName == null || keyName.isEmpty()) ? bucket + "-key" : keyName,
                bucket,
                "",
                (perm == null || perm.isEmpty()) ? "readwrite" : perm,
                expiresDays
        );
    }

    private String call(String method, String path, String jsonBody, boolean needAuth) throws IOException, InterruptedException {
        if (needAuth && token.isEmpty()) login();
        HttpRequest.Builder b = HttpRequest.newBuilder(URI.create(endpoint + path));
        if (needAuth) b.header("Authorization", "Bearer " + token);
        if (jsonBody != null) {
            b.header("Content-Type", "application/json");
            b.method(method, HttpRequest.BodyPublishers.ofString(jsonBody, StandardCharsets.UTF_8));
        } else {
            b.method(method, HttpRequest.BodyPublishers.noBody());
        }
        HttpResponse<String> resp = http.send(b.build(), HttpResponse.BodyHandlers.ofString(StandardCharsets.UTF_8));
        if (resp.statusCode() < 200 || resp.statusCode() >= 300 || !resp.body().contains("\"code\":200")) {
            throw new IOException("arkos admin: HTTP " + resp.statusCode() + ": " + resp.body());
        }
        return resp.body();
    }

    private static String esc(String s) {
        return s.replace("\\", "\\\\").replace("\"", "\\\"");
    }

    private static String jsonStr(String json, String field) {
        Matcher m = Pattern.compile("\"" + field + "\"\\s*:\\s*\"([^\"]*)\"").matcher(json);
        return m.find() ? m.group(1) : "";
    }
}
