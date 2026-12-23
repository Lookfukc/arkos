package io.arkos;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

/** 对着一份最小的假管理口，检查客户端发出什么、登录几次、续期几次。 */
class ArkosAdminClientTest {
    private static final String USER = "admin";
    private static final String PASSWORD = "correct horse";
    private static final String GRANT = "{\"bucket\":\"sdk-bucket\",\"prefix\":\"\",\"perm\":\"readwrite\"}";

    /** 会登录、会续期，带对了令牌的请求才回答成功。 */
    private static final class FakeAdmin {
        private final Object lock = new Object();
        private int next;
        private String token = "";
        private String refreshToken = "";
        private final List<String> keyBodies = new ArrayList<String>();
        private final AtomicInteger logins = new AtomicInteger();
        private final AtomicInteger loginAttempts = new AtomicInteger();
        private final AtomicInteger renews = new AtomicInteger();
        private final AtomicInteger renewAttempts = new AtomicInteger();
        private final AtomicInteger keyHits = new AtomicInteger();
        private volatile String password = PASSWORD;

        /** 返回 [HTTP 状态码, 响应体]。 */
        String[] handle(String method, String path, String body, String authorization) {
            synchronized (lock) {
                if ("POST".equals(method) && "/api/v1/auth/login".equals(path)) {
                    loginAttempts.incrementAndGet();
                    if (!body.contains("\"username\":\"" + USER + "\"") || !body.contains("\"password\":\"" + password + "\"")) {
                        return new String[]{"401", "{\"code\":401,\"msg\":\"用户名或密码不对\",\"data\":null}"};
                    }
                    logins.incrementAndGet();
                    return new String[]{"200", issue()};
                }
                if ("POST".equals(method) && "/api/v1/auth/refresh".equals(path)) {
                    renewAttempts.incrementAndGet();
                    if (refreshToken.isEmpty() || !body.contains("\"refreshToken\":\"" + refreshToken + "\"")) {
                        return new String[]{"401", "{\"code\":401,\"msg\":\"登录已失效，请重新登录\",\"data\":null}"};
                    }
                    renews.incrementAndGet();
                    return new String[]{"200", issue()};
                }
                if ("/api/v1/keys".equals(path)) {
                    keyHits.incrementAndGet();
                }
                if (!("Bearer " + token).equals(authorization)) {
                    return new String[]{"401", "{\"code\":401,\"msg\":\"登录已失效，请重新登录\",\"data\":null}"};
                }
                if ("POST".equals(method) && "/api/v1/keys".equals(path)) {
                    keyBodies.add(body);
                    return new String[]{"200", "{\"code\":200,\"msg\":\"操作成功\",\"data\":{\"accessKey\":\"AKTEST00000000000002\",\"secretKey\":\"SKTEST00000000000002\",\"name\":\"app\",\"enabled\":true}}"};
                }
                return new String[]{"200", "{\"code\":200,\"msg\":\"操作成功\",\"data\":null}"};
            }
        }

        private String issue() {
            next++;
            token = "t" + next;
            refreshToken = "r" + next;
            return "{\"code\":200,\"msg\":\"操作成功\",\"data\":{\"accessToken\":\"" + token + "\",\"refreshToken\":\"" + refreshToken + "\"}}";
        }

        /** 作废访问令牌，相当于登录状态过期了。 */
        void expire() {
            synchronized (lock) {
                token = "expired";
            }
        }

        /** 作废整个登录状态，续期也续不回来。 */
        void dropSession() {
            synchronized (lock) {
                token = "expired";
                refreshToken = "";
            }
        }

        void setPassword(String value) {
            password = value;
        }

        void assertCounts(int wantLogins, int wantLoginAttempts, int wantRenews, int wantRenewAttempts) {
            assertEquals(wantLogins, logins.get(), "logins");
            assertEquals(wantLoginAttempts, loginAttempts.get(), "loginAttempts");
            assertEquals(wantRenews, renews.get(), "renews");
            assertEquals(wantRenewAttempts, renewAttempts.get(), "renewAttempts");
        }
    }

    private FakeAdmin fake;
    private HttpServer server;
    private ArkosAdminClient client;

    @BeforeEach
    void startServer() throws IOException {
        fake = new FakeAdmin();
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/", this::serve);
        server.start();
        client = newClient(PASSWORD);
    }

    @AfterEach
    void stopServer() {
        server.stop(0);
    }

    private void serve(HttpExchange exchange) throws IOException {
        String body = readAll(exchange.getRequestBody());
        String[] reply = fake.handle(exchange.getRequestMethod(), exchange.getRequestURI().getPath(), body,
                exchange.getRequestHeaders().getFirst("Authorization"));
        byte[] bytes = reply[1].getBytes(StandardCharsets.UTF_8);
        exchange.getResponseHeaders().set("Content-Type", "application/json; charset=utf-8");
        exchange.sendResponseHeaders(Integer.parseInt(reply[0]), bytes.length);
        try (OutputStream out = exchange.getResponseBody()) {
            out.write(bytes);
        }
    }

    private ArkosAdminClient newClient(String password) {
        return new ArkosAdminClient("http://127.0.0.1:" + server.getAddress().getPort(), USER, password);
    }

    @Test
    void createKeySendsExpiresAt() throws IOException {
        Instant before = Instant.now();
        ArkosAdminClient.CreatedKey key = client.createKey("app", "sdk-bucket", "", "readwrite", 7);
        Instant after = Instant.now();

        assertEquals("AKTEST00000000000002", key.accessKey);
        assertEquals("SKTEST00000000000002", key.secretKey);
        String body = fake.keyBodies.get(0);
        assertFalse(body.contains("expiresDays"));
        assertTrue(body.contains("\"expiresAt\":\""), body);
        String raw = body.substring(body.indexOf("\"expiresAt\":\"") + "\"expiresAt\":\"".length());
        Instant expiresAt = Instant.parse(raw.substring(0, raw.indexOf('"')));
        Instant earliest = before.plusSeconds(7 * 86400L).minusSeconds(5);
        assertTrue(!expiresAt.isBefore(earliest), expiresAt + " is before " + earliest);
        assertTrue(!expiresAt.isAfter(after.plusSeconds(7 * 86400L)), expiresAt + " is after " + after.plusSeconds(7 * 86400L));
    }

    @Test
    void createKeyWithoutExpirySendsNothing() throws IOException {
        client.createKey("app", "sdk-bucket", "", "readwrite", 0);
        String body = fake.keyBodies.get(0);
        assertFalse(body.contains("expiresAt"), body);
        assertFalse(body.contains("expiresDays"), body);
        assertTrue(body.contains("\"grants\":[" + GRANT + "]"), body);
    }

    @Test
    void renewsExpiredTokenWithoutNewLogin() throws IOException {
        client.createKey("app", "sdk-bucket", "", "readwrite", 0);
        fake.expire();
        client.createKey("app", "sdk-bucket", "", "readwrite", 0);
        // 只有 1 次登录、1 次续期；建密钥发了 3 次：第一次 1 次，第二次先被拒 1 次、换了令牌又重试 1 次
        fake.assertCounts(1, 1, 1, 1);
        assertEquals(3, fake.keyHits.get(), "keyHits");
    }

    @Test
    void reloginsWhenSessionIsGone() throws IOException {
        client.createKey("app", "sdk-bucket", "", "readwrite", 0);
        fake.dropSession();
        client.createKey("app", "sdk-bucket", "", "readwrite", 0);
        fake.assertCounts(2, 2, 0, 1);
        assertEquals(3, fake.keyHits.get(), "keyHits");
    }

    @Test
    void bucketChecksPickUpANewToken() throws IOException {
        assertTrue(client.bucketExists("sdk-bucket"));
        fake.expire();
        assertTrue(client.bucketExists("sdk-bucket"));
        fake.assertCounts(1, 1, 1, 1);
    }

    @Test
    void givesUpWhenReloginFails() {
        assertDoesNotThrow(() -> client.createKey("app", "sdk-bucket", "", "readwrite", 0));
        fake.dropSession();
        fake.setPassword("changed");
        IOException error = assertThrows(IOException.class, () -> client.createKey("app", "sdk-bucket", "", "readwrite", 0));
        assertTrue(error.getMessage().startsWith("arkos admin: HTTP 401: "), error.getMessage());
        assertTrue(error.getMessage().contains("用户名或密码不对"), error.getMessage());
        // 续期试了一次、重新登录试了一次就报错，不会无限重试
        fake.assertCounts(1, 2, 0, 1);
        assertEquals(2, fake.keyHits.get(), "keyHits");
    }

    @Test
    void wrongPasswordIsNotRetried() {
        ArkosAdminClient wrong = newClient("something else");
        IOException error = assertThrows(IOException.class, () -> wrong.createKey("app", "sdk-bucket", "", "readwrite", 0));
        assertTrue(error.getMessage().startsWith("arkos admin: HTTP 401: "), error.getMessage());
        assertTrue(error.getMessage().contains("用户名或密码不对"), error.getMessage());
        fake.assertCounts(0, 1, 0, 0);
        assertEquals(0, fake.keyHits.get(), "keyHits");
    }

    @Test
    void renewIsSharedAcrossThreads() throws Exception {
        client.createKey("app", "sdk-bucket", "", "readwrite", 0);
        fake.expire();
        int workers = 16;
        final List<Exception> errors = Collections.synchronizedList(new ArrayList<Exception>());
        CountDownLatch start = new CountDownLatch(1);
        List<Thread> threads = new ArrayList<Thread>();
        for (int i = 0; i < workers; i++) {
            Thread t = new Thread(() -> {
                try {
                    start.await();
                    client.createKey("app", "sdk-bucket", "", "readwrite", 0);
                } catch (Exception e) {
                    errors.add(e);
                }
            });
            threads.add(t);
            t.start();
        }
        start.countDown();
        for (Thread t : threads) {
            t.join();
        }
        assertTrue(errors.isEmpty(), errors.toString());
        // 16 个线程只触发一次续期、不产生新的登录
        fake.assertCounts(1, 1, 1, 1);
        int hits = fake.keyHits.get();
        assertTrue(hits >= 18 && hits <= 33, "keyHits=" + hits);
    }

    private static void assertDoesNotThrow(IoCall call) {
        try {
            call.run();
        } catch (IOException e) {
            throw new AssertionError(e);
        }
    }

    private interface IoCall {
        void run() throws IOException;
    }

    private static String readAll(InputStream in) throws IOException {
        if (in == null) return "";
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        byte[] buf = new byte[4096];
        int n;
        while ((n = in.read(buf)) >= 0) out.write(buf, 0, n);
        in.close();
        return new String(out.toByteArray(), StandardCharsets.UTF_8);
    }
}
