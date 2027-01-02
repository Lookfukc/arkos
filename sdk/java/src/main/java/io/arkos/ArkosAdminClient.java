package io.arkos;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.net.URLEncoder;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * arkos 管理口 Java 8+ 客户端：用于通过代码检查、创建存储桶与创建访问密钥（零第三方依赖，兼容 Java 8–21）。
 *
 * <p>用管理员账号登录后才能调用。登录状态失效时（接口回答 401）客户端会自动续期，续不回来就用账号密码重新登录，
 * 再把这次的请求重试一次；同一个客户端可以被多个线程共用，同一时刻只会有一个线程去续期或登录。
 */
public class ArkosAdminClient {
    private static final Pattern SUCCESS_CODE = Pattern.compile("\"code\"\\s*:\\s*200(?![0-9])");

    private static class HttpResp {
        final int status;
        final String text;
        final String message;

        HttpResp(int status, String text, String message) {
            this.status = status;
            this.text = text;
            this.message = message;
        }

        /** 服务端的错误说明：优先取响应体里的 msg；响应体为空时用 HTTP 状态文字（例如 Forbidden）。 */
        String detail() {
            String msg = jsonStr(text, "msg");
            if (!msg.isEmpty()) return msg;
            return text.trim().isEmpty() ? (message == null ? "" : message) : text.trim();
        }

        boolean ok() {
            // 业务码写在响应体里；不留死 JSON 的排版（冒号两边有没有空格都认）。
            return status >= 200 && status < 300 && SUCCESS_CODE.matcher(text).find();
        }
    }

    private static class Session {
        final String accessToken;
        final String refreshToken;

        Session(String accessToken, String refreshToken) {
            this.accessToken = accessToken;
            this.refreshToken = refreshToken;
        }
    }

    private final String endpoint;
    private final String username;
    private final String password;
    private final Object sessionLock = new Object();
    /** 下面两个只在 sessionLock 里读写。 */
    private String token = "";
    private String refreshToken = "";
    private volatile int connectTimeoutMs = 15_000;
    private volatile int readTimeoutMs = 30_000;
    private volatile int maxRetries = 3;
    private volatile long retryDelayMs = 200;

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

    /** 连接管理口的最长等待时间（毫秒），默认 15000。 */
    public ArkosAdminClient setConnectTimeoutMs(int ms) {
        if (ms > 0) connectTimeoutMs = ms;
        return this;
    }

    /** 等一次管理口数据的最长时间（毫秒），每次读重新计时，默认 30000。 */
    public ArkosAdminClient setReadTimeoutMs(int ms) {
        if (ms > 0) readTimeoutMs = ms;
        return this;
    }

    /** 管理口回「暂时不可用」时最多重试这么多次，默认 3；-1 表示不重试。 */
    public ArkosAdminClient setMaxRetries(int n) {
        maxRetries = n;
        return this;
    }

    /** 第一次重试之前等的时间（毫秒），之后逐次加倍，默认 200。 */
    public ArkosAdminClient setRetryDelayMs(long ms) {
        retryDelayMs = Math.max(ms, 0);
        return this;
    }

    /**
     * 用账号密码登录。不调用也行：第一次调用需要登录的接口时会自动登录。
     * 用户名或密码不对时抛出 IOException。
     */
    public void login() throws IOException {
        synchronized (sessionLock) {
            save(doLogin());
        }
    }

    /**
     * 存储桶是否存在。
     * 返回 false 只有一种情况：服务端明确回答“没有这个桶”。管理口连不上、登录失败等其它情况都抛出 IOException。
     */
    public boolean bucketExists(String name) throws IOException {
        HttpResp resp = authed("GET", "/api/v1/buckets/" + URLEncoder.encode(name, "UTF-8"), null);
        if (resp.status == 404) return false;
        if (resp.ok()) return true;
        throw failed(resp);
    }

    public void createBucket(String name, boolean publicRead, long quotaBytes) throws IOException {
        String body = "{\"name\":\"" + esc(name) + "\",\"publicRead\":" + publicRead + ",\"quotaBytes\":" + quotaBytes + "}";
        call("POST", "/api/v1/buckets", body);
    }

    /**
     * 创建访问密钥。
     *
     * @param expiresDays 有效期（天），从现在算起；传 0 表示永不过期
     */
    public CreatedKey createKey(String name, String bucket, String prefix, String perm, int expiresDays) throws IOException {
        StringBuilder sb = new StringBuilder();
        sb.append("{\"name\":\"").append(esc(name)).append("\",\"grants\":[{\"bucket\":\"")
          .append(esc(bucket)).append("\",\"prefix\":\"").append(esc(prefix == null ? "" : prefix))
          .append("\",\"perm\":\"").append(esc(perm)).append("\"}]");
        // 有效期换算成绝对的过期时间（RFC 3339，UTC）传给服务端。
        if (expiresDays > 0) sb.append(",\"expiresAt\":\"").append(Instant.now().plusSeconds(expiresDays * 86400L)).append('"');
        sb.append("}");
        String json = call("POST", "/api/v1/keys", sb.toString());
        return new CreatedKey(jsonStr(json, "accessKey"), jsonStr(json, "secretKey"), name);
    }

    public void deleteKey(String accessKey) throws IOException {
        call("DELETE", "/api/v1/keys/" + URLEncoder.encode(accessKey, "UTF-8"), null);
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

    /** 发请求，不是成功的回答就抛出 IOException；成功时返回响应体。 */
    private String call(String method, String path, String jsonBody) throws IOException {
        HttpResp resp = authed(method, path, jsonBody);
        if (!resp.ok()) throw failed(resp);
        return resp.text;
    }

    /** 带登录状态发一次请求；登录状态失效（401）就换新的再试一次。返回服务端最终的回答，由调用方判断成没成功。 */
    private HttpResp authed(String method, String path, String jsonBody) throws IOException {
        String used = accessToken();
        HttpResp resp = send(method, path, jsonBody, used);
        if (resp.status != 401) return resp;
        return send(method, path, jsonBody, renew(used));
    }

    private String accessToken() throws IOException {
        synchronized (sessionLock) {
            if (token.isEmpty()) save(doLogin());
            return token;
        }
    }

    /**
     * 登录状态失效后换一对新的令牌。别的线程已经换过就直接用它的；否则先用刷新令牌续期（不会产生新的登录记录），
     * 续不回来再用账号密码登录。两种都不行时抛出 IOException，不会再重试。
     */
    private String renew(String stale) throws IOException {
        synchronized (sessionLock) {
            if (!token.isEmpty() && !token.equals(stale)) return token;
            if (!refreshToken.isEmpty()) {
                try {
                    save(doRefresh());
                    return token;
                } catch (IOException e) {
                    // 刷新令牌也过期了，或者登录状态被停用了：改用账号密码重新登录
                }
            }
            save(doLogin());
            return token;
        }
    }

    private void save(Session s) throws IOException {
        if (s.accessToken.isEmpty()) throw new IOException("arkos admin: login failed");
        token = s.accessToken;
        refreshToken = s.refreshToken;
    }

    private Session doLogin() throws IOException {
        String body = "{\"username\":\"" + esc(username) + "\",\"password\":\"" + esc(password) + "\"}";
        return session(send("POST", "/api/v1/auth/login", body, null));
    }

    private Session doRefresh() throws IOException {
        String body = "{\"refreshToken\":\"" + esc(refreshToken) + "\"}";
        return session(send("POST", "/api/v1/auth/refresh", body, null));
    }

    private static Session session(HttpResp resp) throws IOException {
        if (!resp.ok()) throw failed(resp);
        return new Session(jsonStr(resp.text, "accessToken"), jsonStr(resp.text, "refreshToken"));
    }

    private static IOException failed(HttpResp resp) {
        return new IOException("arkos admin: HTTP " + resp.status + ": " + resp.detail());
    }

    private HttpResp send(String method, String path, String jsonBody, String bearer) throws IOException {
        int attempt = 0;
        long delay = retryDelayMs;
        while (true) {
            long waitMs = 0;
            URL url = new URL(endpoint + path);
            HttpURLConnection conn = (HttpURLConnection) url.openConnection();
            try {
                conn.setConnectTimeout(connectTimeoutMs);
                conn.setReadTimeout(readTimeoutMs);
                conn.setRequestMethod(method);
                if (bearer != null) conn.setRequestProperty("Authorization", "Bearer " + bearer);
                if (jsonBody != null) {
                    byte[] bytes = jsonBody.getBytes(StandardCharsets.UTF_8);
                    conn.setRequestProperty("Content-Type", "application/json");
                    // 请求体很小，不设成流式：流式请求遇到 401 时 JDK 会丢掉响应体，服务端给的错误说明就读不到了
                    conn.setDoOutput(true);
                    try (OutputStream out = conn.getOutputStream()) {
                        out.write(bytes);
                    }
                }
                int status = conn.getResponseCode();
                InputStream in = status >= 400 ? conn.getErrorStream() : conn.getInputStream();
                HttpResp resp = new HttpResp(status, new String(readAll(in), StandardCharsets.UTF_8), conn.getResponseMessage());
                // 管理口回「暂时不可用」：等一等再试，Retry-After 说了等多久就按它说的等。
                if (status != 503 || attempt >= maxRetries) {
                    return resp;
                }
                waitMs = retryAfterMs(conn.getHeaderField("Retry-After"));
            } finally {
                conn.disconnect();
            }
            attempt++;
            pause(Math.max(waitMs, delay));
            delay *= 2;
        }
    }

    private static void pause(long ms) throws IOException {
        if (ms <= 0) return;
        try {
            Thread.sleep(ms);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new IOException("arkos admin: 等待重试时被中断", e);
        }
    }

    private static long retryAfterMs(String value) {
        if (value == null) return 0;
        try {
            return Math.min(Long.parseLong(value.trim()) * 1000, 3_000);
        } catch (NumberFormatException e) {
            return 0;
        }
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
