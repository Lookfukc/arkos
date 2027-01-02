package io.arkos;

import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpHandler;
import com.sun.net.httpserver.HttpServer;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.SocketTimeoutException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.jupiter.api.Assertions.assertArrayEquals;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

/** 对着一份按脚本应答的假服务端，检查「暂时不可用」时重试、连接断了只在读取时重试、等待应答有时限。 */
class ArkosRetryTest {
    private static final String ACCESS_KEY = "AKTEST00000000000001";
    private static final String SECRET_KEY = "SKTEST00000000000001";
    private static final String LOGIN_OK = "{\"code\":200,\"msg\":\"ok\",\"data\":{\"accessToken\":\"t1\",\"refreshToken\":\"r1\",\"expiresIn\":3600}}";

    /** 每个路径一份应答脚本，按请求先后依次执行，用完最后一条就一直用它。状态码 0 表示不回应答、直接把连接断开。 */
    private static final class Script {
        private final Object lock = new Object();
        private final Map<String, List<String[]>> plan = new HashMap<String, List<String[]>>();
        private final Map<String, AtomicInteger> calls = new HashMap<String, AtomicInteger>();
        private final Map<String, List<Integer>> bodySizes = new HashMap<String, List<Integer>>();
        private volatile long waitMillis;

        void on(String path, String[]... steps) {
            synchronized (lock) {
                plan.put(path, Arrays.asList(steps));
            }
        }

        /** 返回这一步：[状态码, 应答体]。 */
        String[] take(String path, int bodySize) {
            synchronized (lock) {
                AtomicInteger n = calls.get(path);
                if (n == null) {
                    n = new AtomicInteger();
                    calls.put(path, n);
                }
                List<Integer> sizes = bodySizes.get(path);
                if (sizes == null) {
                    sizes = new ArrayList<Integer>();
                    bodySizes.put(path, sizes);
                }
                sizes.add(bodySize);
                List<String[]> steps = plan.get(path);
                if (steps == null) {
                    return new String[]{"404", ""};
                }
                return steps.get(Math.min(n.getAndIncrement(), steps.size() - 1));
            }
        }

        int count(String path) {
            synchronized (lock) {
                AtomicInteger n = calls.get(path);
                return n == null ? 0 : n.get();
            }
        }

        List<Integer> sizes(String path) {
            synchronized (lock) {
                List<Integer> sizes = bodySizes.get(path);
                return sizes == null ? Collections.<Integer>emptyList() : sizes;
            }
        }
    }

    private static final class Scripted implements HttpHandler {
        private final Script script;

        Scripted(Script script) {
            this.script = script;
        }

        @Override
        public void handle(HttpExchange exchange) throws IOException {
            int size = 0;
            try (InputStream in = exchange.getRequestBody()) {
                byte[] buf = new byte[8192];
                int n;
                while ((n = in.read(buf)) >= 0) {
                    size += n;
                }
            }
            String path = exchange.getRequestURI().getPath();
            String[] step = script.take(path, size);
            long wait = script.waitMillis;
            if (wait > 0) {
                try {
                    Thread.sleep(wait);
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                }
            }
            if ("0".equals(step[0])) {
                exchange.close();
                return;
            }
            byte[] body = step[1].getBytes(StandardCharsets.UTF_8);
            exchange.getResponseHeaders().set("Retry-After", step.length > 2 ? step[2] : "0");
            exchange.sendResponseHeaders(Integer.parseInt(step[0]), body.length == 0 ? -1 : body.length);
            if (body.length > 0) {
                try (OutputStream out = exchange.getResponseBody()) {
                    out.write(body);
                }
            } else {
                exchange.close();
            }
        }
    }

    private HttpServer server;
    private Script script;
    private String origin;

    @BeforeEach
    void start() throws IOException {
        script = new Script();
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/", new Scripted(script));
        server.start();
        origin = "http://127.0.0.1:" + server.getAddress().getPort();
    }

    @AfterEach
    void stop() {
        server.stop(0);
    }

    private ArkosClient client() {
        return new ArkosClient(origin, ACCESS_KEY, SECRET_KEY).setRetryDelayMs(10).setReadTimeoutMs(5000);
    }

    @Test
    void getIsRetriedWhileTheServerIsUnavailable() throws IOException {
        script.on("/books/a.txt", new String[]{"503", "try later"}, new String[]{"503", "try later"}, new String[]{"200", "hello"});
        assertArrayEquals("hello".getBytes(StandardCharsets.UTF_8), client().get("books", "a.txt"));
        assertEquals(3, script.count("/books/a.txt"));
    }

    @Test
    void putIsRetriedAndTheBodyIsSentAgainInFull() throws IOException {
        script.on("/books/b.txt", new String[]{"503", ""}, new String[]{"200", ""});
        byte[] big = new byte[1 << 20];
        Arrays.fill(big, (byte) 'x');
        client().put("books", "b.txt", big, "text/plain");
        assertEquals(Arrays.asList(1 << 20, 1 << 20), script.sizes("/books/b.txt"));
    }

    @Test
    void listIsRetried() throws IOException {
        script.on("/books", new String[]{"503", ""},
                new String[]{"200", "<?xml version=\"1.0\"?><ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>"});
        assertTrue(client().list("books", "").isEmpty());
        assertEquals(2, script.count("/books"));
    }

    @Test
    void aBrokenConnectionIsRetriedForReadsButNotForWrites() throws IOException {
        script.on("/books/a.txt", new String[]{"0", ""}, new String[]{"200", "hello"});
        assertArrayEquals("hello".getBytes(StandardCharsets.UTF_8), client().get("books", "a.txt"));
        assertTrue(script.count("/books/a.txt") >= 2, "读取被断开之后应当再试，实际 " + script.count("/books/a.txt") + " 次");

        script.on("/books/b.txt", new String[]{"0", ""}, new String[]{"200", ""});
        assertThrows(IOException.class, () -> client().put("books", "b.txt", new byte[]{1, 2, 3}, "text/plain"));
    }

    @Test
    void retriesStopAndTheLastAnswerIsRaised() {
        script.on("/books/a.txt", new String[]{"503", "still down"});
        ArkosClient c = client().setMaxRetries(3);
        IOException e = assertThrows(IOException.class, () -> c.get("books", "a.txt"));
        assertTrue(e.getMessage().contains("HTTP 503"), e.getMessage());
        assertEquals(4, script.count("/books/a.txt"));
    }

    @Test
    void noRetriesWhenAsked() {
        script.on("/books/a.txt", new String[]{"503", ""}, new String[]{"200", "hello"});
        ArkosClient c = client().setMaxRetries(-1);
        assertThrows(IOException.class, () -> c.get("books", "a.txt"));
        assertEquals(1, script.count("/books/a.txt"));
    }

    @Test
    void waitingForTheAnswerHasALimitAndIsNotRetried() {
        script.on("/books/slow.txt", new String[]{"200", "late"});
        script.waitMillis = 800;
        ArkosClient c = new ArkosClient(origin, ACCESS_KEY, SECRET_KEY).setReadTimeoutMs(100);
        long start = System.nanoTime();
        IOException e = assertThrows(IOException.class, () -> c.get("books", "slow.txt"));
        long elapsedMillis = (System.nanoTime() - start) / 1_000_000;
        assertTrue(e instanceof SocketTimeoutException, String.valueOf(e));
        assertEquals(1, script.count("/books/slow.txt"));
        assertTrue(elapsedMillis < 700, "等了 " + elapsedMillis + " 毫秒");
    }

    @Test
    void adminCallsAreRetriedOnUnavailableAndHaveALimit() throws IOException {
        script.on("/api/v1/auth/login", new String[]{"503", ""}, new String[]{"503", ""}, new String[]{"200", LOGIN_OK});
        script.on("/api/v1/keys/K1", new String[]{"200", "{\"code\":200,\"msg\":\"ok\",\"data\":null}"});
        new ArkosAdminClient(origin, "admin", "pw").setRetryDelayMs(10).deleteKey("K1");
        assertEquals(3, script.count("/api/v1/auth/login"));

        script.waitMillis = 800;
        ArkosAdminClient slow = new ArkosAdminClient(origin, "admin", "pw").setReadTimeoutMs(100);
        long start = System.nanoTime();
        IOException e = assertThrows(IOException.class, () -> slow.bucketExists("books"));
        long elapsedMillis = (System.nanoTime() - start) / 1_000_000;
        assertTrue(e instanceof SocketTimeoutException, String.valueOf(e));
        assertTrue(elapsedMillis < 700, "等了 " + elapsedMillis + " 毫秒");
    }

    @Test
    void timeoutSettingsAreApplied() throws IOException {
        script.on("/books/a.txt", new String[]{"200", "hello"});
        ArkosClient c = new ArkosClient(origin, ACCESS_KEY, SECRET_KEY).setConnectTimeoutMs(2000).setReadTimeoutMs(3000);
        assertNotNull(c.setConnectTimeoutMs(2000).setReadTimeoutMs(3000).setMaxRetries(2).setRetryDelayMs(5));
        assertArrayEquals("hello".getBytes(StandardCharsets.UTF_8), c.get("books", "a.txt"));
    }
}
