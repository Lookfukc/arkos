package io.arkos;

import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import java.io.ByteArrayOutputStream;
import java.io.Closeable;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.net.SocketTimeoutException;
import java.net.URI;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.MessageDigest;
import java.time.ZoneOffset;
import java.time.ZonedDateTime;
import java.time.format.DateTimeFormatter;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * arkos 对象存储官方 Java 8+ SDK，仅依赖 JDK 标准库（HttpURLConnection），零第三方依赖。
 * 兼容 Java 8 / 11 / 17 / 21，支持小文件直传、大文件自动分片上传（Multipart Upload）、下载（整块读入或按流写出）、
 * 存储桶检查与创建、删除、列举与临时预签名链接。
 */
public class ArkosClient {
    public static final String DEFAULT_REGION = "us-east-1";
    public static final int DEFAULT_PART_SIZE = 8 * 1024 * 1024; // 8 MB
    public static final long DEFAULT_MULTIPART_THRESHOLD = 16L * 1024 * 1024; // 16 MB
    /** 默认的连接超时（毫秒）。 */
    public static final int DEFAULT_CONNECT_TIMEOUT_MS = 15_000;
    /** 默认的读取超时（毫秒）：等一次服务端数据的最长时间，每次读重新计时。 */
    public static final int DEFAULT_READ_TIMEOUT_MS = 60_000;
    /** 默认的重试次数：服务端回「暂时不可用」、或者读取时连接被断开，最多再试这么多次。 */
    public static final int DEFAULT_MAX_RETRIES = 3;
    /** 默认的第一次重试等待（毫秒），之后逐次加倍。 */
    public static final long DEFAULT_RETRY_DELAY_MS = 200;
    /** 服务端在 Retry-After 里要求等的时间超过这个数（毫秒）时不照办，按自己的节奏重试。 */
    private static final long MAX_RETRY_AFTER_MS = 3_000;

    private static final DateTimeFormatter AMZ_DATE_FMT = DateTimeFormatter.ofPattern("yyyyMMdd'T'HHmmss'Z'");
    private static final DateTimeFormatter DATE_STAMP_FMT = DateTimeFormatter.ofPattern("yyyyMMdd");
    private static final Pattern NUMERIC_ENTITY = Pattern.compile("&#(x[0-9a-fA-F]+|[0-9]+);");

    private final URI endpoint;
    private final String host;
    private final String accessKey;
    private final String secretKey;
    private final String region;
    private final int partSize;
    private final long multipartThreshold;
    private volatile int connectTimeoutMs = DEFAULT_CONNECT_TIMEOUT_MS;
    private volatile int readTimeoutMs = DEFAULT_READ_TIMEOUT_MS;
    private volatile int maxRetries = DEFAULT_MAX_RETRIES;
    private volatile long retryDelayMs = DEFAULT_RETRY_DELAY_MS;

    public static class ObjectInfo {
        public final String key;
        public final long size;
        public final String etag;
        public final String contentType;
        /** 最后修改时间，ISO-8601（UTC）；来源没有给出时为 null。 */
        public final String lastModified;

        public ObjectInfo(String key, long size, String etag, String contentType) {
            this(key, size, etag, contentType, null);
        }

        public ObjectInfo(String key, long size, String etag, String contentType, String lastModified) {
            this.key = key;
            this.size = size;
            this.etag = etag;
            this.contentType = contentType;
            this.lastModified = lastModified;
        }
    }

    public static class CompletedPart {
        public final int partNumber;
        public final String etag;

        public CompletedPart(int partNumber, String etag) {
            this.partNumber = partNumber;
            this.etag = etag;
        }
    }

    /**
     * 按流读取的下载结果：{@link #getContent()} 是对象内容，{@link #getInfo()} 是对象的元数据。
     * 用完必须调用 {@link #close()} 归还连接。
     */
    public static final class StreamedObject implements Closeable {
        private final HttpURLConnection conn;
        private final ObjectInfo info;
        private final InputStream in;

        StreamedObject(HttpURLConnection conn, ObjectInfo info, InputStream in) {
            this.conn = conn;
            this.info = info;
            this.in = in;
        }

        /** 对象的键、大小、ETag、类型和最后修改时间。 */
        public ObjectInfo getInfo() {
            return info;
        }

        /** 对象内容，只能从头到尾读一遍。读完或者不再读的时候调用 {@link #close()}。 */
        public InputStream getContent() {
            return in;
        }

        /** 关闭内容流并归还连接。 */
        @Override
        public void close() throws IOException {
            try {
                in.close();
            } finally {
                conn.disconnect();
            }
        }
    }

    private static class HttpResp {
        final int status;
        final String message;
        final String etag;
        final String contentType;
        final String contentLength;
        final String lastModified;
        final byte[] body;

        HttpResp(int status, String message, String etag, String contentType, String contentLength, String lastModified, byte[] body) {
            this.status = status;
            this.message = message == null ? "" : message;
            this.etag = etag;
            this.contentType = contentType;
            this.contentLength = contentLength;
            this.lastModified = lastModified;
            this.body = body;
        }
    }

    public ArkosClient(String endpoint, String accessKey, String secretKey) {
        this(endpoint, accessKey, secretKey, DEFAULT_REGION, DEFAULT_PART_SIZE, DEFAULT_MULTIPART_THRESHOLD);
    }

    public ArkosClient(String endpoint, String accessKey, String secretKey, String region, int partSize, long multipartThreshold) {
        if (endpoint == null || endpoint.trim().isEmpty()) {
            throw new IllegalArgumentException("arkos: endpoint is required");
        }
        if (accessKey == null || accessKey.isEmpty() || secretKey == null || secretKey.isEmpty()) {
            throw new IllegalArgumentException("arkos: accessKey and secretKey are required");
        }
        String raw = endpoint.contains("://") ? endpoint : "http://" + endpoint;
        while (raw.endsWith("/")) raw = raw.substring(0, raw.length() - 1);
        this.endpoint = URI.create(raw);
        this.host = this.endpoint.getPort() > 0 ? this.endpoint.getHost() + ":" + this.endpoint.getPort() : this.endpoint.getHost();
        this.accessKey = accessKey;
        this.secretKey = secretKey;
        this.region = (region == null || region.isEmpty()) ? DEFAULT_REGION : region;
        this.partSize = partSize > 0 ? partSize : DEFAULT_PART_SIZE;
        this.multipartThreshold = multipartThreshold > 0 ? multipartThreshold : DEFAULT_MULTIPART_THRESHOLD;
    }

    /** 连接服务端的最长等待时间（毫秒），默认 15000。 */
    public ArkosClient setConnectTimeoutMs(int ms) {
        if (ms > 0) connectTimeoutMs = ms;
        return this;
    }

    /** 等一次服务端数据的最长时间（毫秒），每次读重新计时，默认 60000。 */
    public ArkosClient setReadTimeoutMs(int ms) {
        if (ms > 0) readTimeoutMs = ms;
        return this;
    }

    /** 服务端回「暂时不可用」、或者读取时连接被断开，最多重试这么多次，默认 3；-1 表示不重试。 */
    public ArkosClient setMaxRetries(int n) {
        maxRetries = n;
        return this;
    }

    /** 第一次重试之前等的时间（毫秒），之后逐次加倍，默认 200。 */
    public ArkosClient setRetryDelayMs(long ms) {
        retryDelayMs = Math.max(ms, 0);
        return this;
    }

    public void createBucket(String bucket) throws IOException {
        ensureOk(send("PUT", "/" + awsEncode(bucket), Collections.<String, String>emptyMap(), Collections.<String, String>emptyMap(), new byte[0]));
    }

    /**
     * 存储桶是否存在。
     * 返回 false 只有一种情况：服务端明确回答“没有这个桶”。没有权限访问这个桶、服务端连不上等其它情况都抛出 IOException。
     */
    public boolean bucketExists(String bucket) throws IOException {
        HttpResp resp = send("HEAD", "/" + awsEncode(bucket), Collections.<String, String>emptyMap(), Collections.<String, String>emptyMap(), new byte[0]);
        if (resp.status == 404) return false;
        ensureOk(resp);
        return true;
    }

    public void deleteBucket(String bucket) throws IOException {
        ensureOk(send("DELETE", "/" + awsEncode(bucket), Collections.<String, String>emptyMap(), Collections.<String, String>emptyMap(), new byte[0]));
    }

    public ObjectInfo put(String bucket, String key, byte[] data, String contentType) throws IOException {
        String ct = (contentType == null || contentType.isEmpty()) ? "application/octet-stream" : contentType;
        HttpResp resp = send("PUT", objectPath(bucket, key), Collections.<String, String>emptyMap(), Collections.singletonMap("Content-Type", ct), data);
        ensureOk(resp);
        return new ObjectInfo(key, data.length, stripQuotes(resp.etag), ct, httpDateToIso(resp.lastModified));
    }

    /** 取对象元数据（不下载内容）。对象不存在时抛出 IOException，消息以 “arkos: HTTP 404” 开头。 */
    public ObjectInfo head(String bucket, String key) throws IOException {
        HttpResp resp = send("HEAD", objectPath(bucket, key), Collections.<String, String>emptyMap(), Collections.<String, String>emptyMap(), new byte[0]);
        ensureOk(resp);
        return new ObjectInfo(key, parseLongOrZero(resp.contentLength), stripQuotes(resp.etag), resp.contentType, httpDateToIso(resp.lastModified));
    }

    public ObjectInfo putFile(String bucket, String key, Path file, String contentType) throws IOException {
        String ct = (contentType == null || contentType.isEmpty()) ? "application/octet-stream" : contentType;
        long total = Files.size(file);
        if (total < multipartThreshold) {
            return put(bucket, key, Files.readAllBytes(file), ct);
        }
        String uploadId = initMultipart(bucket, key, ct);
        List<CompletedPart> parts = new ArrayList<CompletedPart>();
        try (InputStream in = Files.newInputStream(file)) {
            byte[] buf = new byte[partSize];
            int partNum = 1;
            while (true) {
                int n = readFully(in, buf);
                if (n <= 0) break;
                byte[] chunk = (n == buf.length) ? buf : Arrays.copyOf(buf, n);
                parts.add(uploadPart(bucket, key, uploadId, partNum++, chunk));
            }
            ObjectInfo info = completeMultipart(bucket, key, uploadId, parts);
            return new ObjectInfo(key, total, info.etag, ct, info.lastModified);
        } catch (IOException e) {
            try { abortMultipart(bucket, key, uploadId); } catch (Exception ignored) {}
            throw e;
        }
    }

    /** 把整个对象读进内存。文件大的时候用下面两个按流处理的方法。 */
    public byte[] get(String bucket, String key) throws IOException {
        HttpResp resp = send("GET", objectPath(bucket, key), Collections.<String, String>emptyMap(), Collections.<String, String>emptyMap(), new byte[0]);
        ensureOk(resp);
        return resp.body;
    }

    /**
     * 下载对象并写进 out：边读边写，占用的内存与文件大小无关。适合把文件转给浏览器的响应流、或者写进本地文件。
     * 不关闭 out。返回对象的键、大小、ETag、类型和最后修改时间。
     */
    public ObjectInfo get(String bucket, String key, OutputStream out) throws IOException {
        try (StreamedObject obj = open(bucket, key)) {
            byte[] buf = new byte[64 * 1024];
            int n;
            while ((n = obj.in.read(buf)) >= 0) {
                out.write(buf, 0, n);
            }
            return obj.info;
        }
    }

    /**
     * 打开一个按流读取的下载，不把内容读进内存。适合边读边处理的大文件。
     * 用完必须调用 close()，否则连接不会归还。
     */
    public StreamedObject open(String bucket, String key) throws IOException {
        int attempt = 0;
        long delay = retryDelayMs;
        while (true) {
            long waitMs = 0;
            HttpURLConnection conn = null;
            try {
                conn = openConnection("GET", objectPath(bucket, key), Collections.<String, String>emptyMap(), Collections.<String, String>emptyMap(), new byte[0]);
                int status = conn.getResponseCode();
                if (status != 503 || attempt >= maxRetries) {
                    if (status < 200 || status >= 300) {
                        // 不是成功状态就在这里抛出 IOException
                        ensureOk(readResponse(conn, status));
                    }
                    ObjectInfo info = new ObjectInfo(key, parseLongOrZero(conn.getHeaderField("Content-Length")),
                            stripQuotes(conn.getHeaderField("ETag")), nullToEmpty(conn.getHeaderField("Content-Type")),
                            httpDateToIso(conn.getHeaderField("Last-Modified")));
                    StreamedObject obj = new StreamedObject(conn, info, conn.getInputStream());
                    conn = null; // 连接交给 StreamedObject，由它负责关闭
                    return obj;
                }
                waitMs = retryAfterMs(conn.getHeaderField("Retry-After"));
            } catch (IOException e) {
                if (attempt >= maxRetries || !canRetry("GET", e)) {
                    throw e;
                }
            } finally {
                if (conn != null) {
                    conn.disconnect();
                }
            }
            attempt++;
            pause(Math.max(waitMs, delay));
            delay *= 2;
        }
    }

    public void delete(String bucket, String key) throws IOException {
        ensureOk(send("DELETE", objectPath(bucket, key), Collections.<String, String>emptyMap(), Collections.<String, String>emptyMap(), new byte[0]));
    }

    public List<ObjectInfo> list(String bucket, String prefix) throws IOException {
        Map<String, String> q = new TreeMap<String, String>();
        q.put("list-type", "2");
        if (prefix != null && !prefix.isEmpty()) q.put("prefix", prefix);
        HttpResp resp = send("GET", "/" + awsEncode(bucket), q, Collections.<String, String>emptyMap(), new byte[0]);
        ensureOk(resp);
        String xml = new String(resp.body, StandardCharsets.UTF_8);
        List<ObjectInfo> out = new ArrayList<ObjectInfo>();
        Matcher m = Pattern.compile("<Contents>([\\s\\S]*?)</Contents>").matcher(xml);
        while (m.find()) {
            String block = m.group(1);
            String k = xmlTag(block, "Key");
            String sz = xmlTag(block, "Size");
            long size = sz.isEmpty() ? 0L : Long.parseLong(sz);
            out.add(new ObjectInfo(unescapeXml(k), size, stripQuotes(unescapeXml(xmlTag(block, "ETag"))), "",
                    emptyToNull(xmlTag(block, "LastModified"))));
        }
        return out;
    }

    public String initMultipart(String bucket, String key, String contentType) throws IOException {
        HttpResp resp = send("POST", objectPath(bucket, key), Collections.singletonMap("uploads", ""), Collections.singletonMap("Content-Type", contentType), new byte[0]);
        ensureOk(resp);
        String uploadId = xmlTag(new String(resp.body, StandardCharsets.UTF_8), "UploadId");
        if (uploadId.isEmpty()) throw new IOException("arkos: empty UploadId");
        return uploadId;
    }

    public CompletedPart uploadPart(String bucket, String key, String uploadId, int partNumber, byte[] data) throws IOException {
        Map<String, String> q = new TreeMap<String, String>();
        q.put("partNumber", String.valueOf(partNumber));
        q.put("uploadId", uploadId);
        HttpResp resp = send("PUT", objectPath(bucket, key), q, Collections.<String, String>emptyMap(), data);
        ensureOk(resp);
        return new CompletedPart(partNumber, stripQuotes(resp.etag));
    }

    public ObjectInfo completeMultipart(String bucket, String key, String uploadId, List<CompletedPart> parts) throws IOException {
        StringBuilder sb = new StringBuilder("<CompleteMultipartUpload>");
        for (CompletedPart p : parts) {
            sb.append("<Part><PartNumber>").append(p.partNumber).append("</PartNumber><ETag>\"")
              .append(stripQuotes(p.etag)).append("\"</ETag></Part>");
        }
        sb.append("</CompleteMultipartUpload>");
        byte[] body = sb.toString().getBytes(StandardCharsets.UTF_8);
        HttpResp resp = send("POST", objectPath(bucket, key), Collections.singletonMap("uploadId", uploadId), Collections.singletonMap("Content-Type", "application/xml"), body);
        ensureOk(resp);
        String etag = stripQuotes(unescapeXml(xmlTag(new String(resp.body, StandardCharsets.UTF_8), "ETag")));
        // 合并接口的响应里没有大小和类型，补一次 head 拿准；head 失败不影响“已合并成功”这个事实。
        try {
            ObjectInfo info = head(bucket, key);
            return new ObjectInfo(key, info.size, etag.isEmpty() ? info.etag : etag, info.contentType, info.lastModified);
        } catch (IOException ignored) {
            return new ObjectInfo(key, 0, etag, "", null);
        }
    }

    public void abortMultipart(String bucket, String key, String uploadId) throws IOException {
        ensureOk(send("DELETE", objectPath(bucket, key), Collections.singletonMap("uploadId", uploadId), Collections.<String, String>emptyMap(), new byte[0]));
    }

    public String presignGet(String bucket, String key, long expiresSeconds) {
        return presign("GET", bucket, key, expiresSeconds);
    }

    public String presignPut(String bucket, String key, long expiresSeconds) {
        return presign("PUT", bucket, key, expiresSeconds);
    }

    private String presign(String method, String bucket, String key, long expiresSeconds) {
        long secs = expiresSeconds > 0 ? expiresSeconds : 3600;
        ZonedDateTime now = ZonedDateTime.now(ZoneOffset.UTC);
        String amzDate = AMZ_DATE_FMT.format(now);
        String dateStamp = DATE_STAMP_FMT.format(now);
        String scope = dateStamp + "/" + region + "/s3/aws4_request";
        String rawPath = objectPath(bucket, key);

        Map<String, String> q = new TreeMap<String, String>();
        q.put("X-Amz-Algorithm", "AWS4-HMAC-SHA256");
        q.put("X-Amz-Credential", accessKey + "/" + scope);
        q.put("X-Amz-Date", amzDate);
        q.put("X-Amz-Expires", String.valueOf(secs));
        q.put("X-Amz-SignedHeaders", "host");
        String canonQuery = canonicalQuery(q);
        String canonReq = String.join("\n", method, rawPath, canonQuery, "host:" + host + "\n", "host", "UNSIGNED-PAYLOAD");
        String sts = String.join("\n", "AWS4-HMAC-SHA256", amzDate, scope, sha256Hex(canonReq.getBytes(StandardCharsets.UTF_8)));
        String sig = toHex(hmacSha256(signingKey(secretKey, dateStamp, region), sts));
        return endpoint.toString() + rawPath + "?" + canonQuery + "&X-Amz-Signature=" + sig;
    }

    private HttpResp send(String method, String rawPath, Map<String, String> query, Map<String, String> extraHeaders, byte[] body) throws IOException {
        int attempt = 0;
        long delay = retryDelayMs;
        while (true) {
            long waitMs = 0;
            HttpURLConnection conn = null;
            try {
                conn = openConnection(method, rawPath, query, extraHeaders, body);
                HttpResp resp = readResponse(conn);
                // 服务端回「暂时不可用」：等一等再试，Retry-After 说了等多久就按它说的等。
                if (resp.status != 503 || attempt >= maxRetries) {
                    return resp;
                }
                waitMs = retryAfterMs(conn.getHeaderField("Retry-After"));
            } catch (IOException e) {
                if (attempt >= maxRetries || !canRetry(method, e)) {
                    throw e;
                }
            } finally {
                if (conn != null) {
                    conn.disconnect();
                }
            }
            attempt++;
            pause(Math.max(waitMs, delay));
            delay *= 2;
        }
    }

    /** 读取（GET、HEAD、DELETE）遇到连接被断开可以再试一次。带请求体的写入不知道服务端执行了没有，不重试；
     * 超时也不重试：服务端只是慢，再发一次只会更慢。 */
    private boolean canRetry(String method, IOException e) {
        boolean readOnly = "GET".equals(method) || "HEAD".equals(method) || "DELETE".equals(method);
        return readOnly && !(e instanceof SocketTimeoutException);
    }

    private static void pause(long ms) throws IOException {
        if (ms <= 0) return;
        try {
            Thread.sleep(ms);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new IOException("arkos: 等待重试时被中断", e);
        }
    }

    private static long retryAfterMs(String value) {
        if (value == null) return 0;
        try {
            return Math.min(Long.parseLong(value.trim()) * 1000, MAX_RETRY_AFTER_MS);
        } catch (NumberFormatException e) {
            return 0;
        }
    }

    /** 发出请求，把还没读响应的连接交给调用方。 */
    private HttpURLConnection openConnection(String method, String rawPath, Map<String, String> query, Map<String, String> extraHeaders, byte[] body) throws IOException {
        String payloadHash = sha256Hex(body);
        ZonedDateTime now = ZonedDateTime.now(ZoneOffset.UTC);
        String amzDate = AMZ_DATE_FMT.format(now);
        String dateStamp = DATE_STAMP_FMT.format(now);
        String scope = dateStamp + "/" + region + "/s3/aws4_request";
        String canonQuery = canonicalQuery(query);
        String canonHeaders = "host:" + host + "\nx-amz-content-sha256:" + payloadHash + "\nx-amz-date:" + amzDate + "\n";
        String signedHeaders = "host;x-amz-content-sha256;x-amz-date";
        String canonReq = String.join("\n", method, rawPath, canonQuery, canonHeaders, signedHeaders, payloadHash);
        String sts = String.join("\n", "AWS4-HMAC-SHA256", amzDate, scope, sha256Hex(canonReq.getBytes(StandardCharsets.UTF_8)));
        String sig = toHex(hmacSha256(signingKey(secretKey, dateStamp, region), sts));

        URL url = new URL(endpoint.toString() + rawPath + (canonQuery.isEmpty() ? "" : "?" + canonQuery));
        HttpURLConnection conn = (HttpURLConnection) url.openConnection();
        conn.setConnectTimeout(connectTimeoutMs);
        conn.setReadTimeout(readTimeoutMs);
        conn.setRequestMethod(method);
        conn.setRequestProperty("X-Amz-Date", amzDate);
        conn.setRequestProperty("X-Amz-Content-Sha256", payloadHash);
        conn.setRequestProperty("Authorization", "AWS4-HMAC-SHA256 Credential=" + accessKey + "/" + scope + ", SignedHeaders=" + signedHeaders + ", Signature=" + sig);
        for (Map.Entry<String, String> e : extraHeaders.entrySet()) {
            conn.setRequestProperty(e.getKey(), e.getValue());
        }
        if ("PUT".equals(method) || "POST".equals(method)) {
            conn.setDoOutput(true);
            conn.setFixedLengthStreamingMode(body.length);
            try (OutputStream out = conn.getOutputStream()) {
                if (body.length > 0) out.write(body);
            }
        }
        return conn;
    }

    private static HttpResp readResponse(HttpURLConnection conn) throws IOException {
        return readResponse(conn, conn.getResponseCode());
    }

    /** 读完整条响应。status 已经取过的时候直接传进来，不再请求第二次。 */
    private static HttpResp readResponse(HttpURLConnection conn, int status) throws IOException {
        InputStream in = status >= 400 ? conn.getErrorStream() : conn.getInputStream();
        byte[] respBody;
        try {
            respBody = readAll(in);
        } catch (IOException e) {
            conn.disconnect();
            throw e;
        }
        String etag = conn.getHeaderField("ETag");
        String contentType = conn.getHeaderField("Content-Type");
        String contentLength = conn.getHeaderField("Content-Length");
        String lastModified = conn.getHeaderField("Last-Modified");
        return new HttpResp(status, conn.getResponseMessage(), etag == null ? "" : etag, contentType == null ? "" : contentType,
                contentLength == null ? "" : contentLength, lastModified == null ? "" : lastModified, respBody);
    }

    private static void ensureOk(HttpResp resp) throws IOException {
        if (resp.status >= 200 && resp.status < 300) return;
        String body = new String(resp.body, StandardCharsets.UTF_8).trim();
        // HEAD 这类请求没有响应体，错误说明用状态行里的文字（例如 Forbidden）
        throw new IOException("arkos: HTTP " + resp.status + ": " + (body.isEmpty() ? resp.message : body));
    }

    private static byte[] readAll(InputStream in) throws IOException {
        if (in == null) return new byte[0];
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        byte[] buf = new byte[8192];
        int n;
        try {
            while ((n = in.read(buf)) >= 0) out.write(buf, 0, n);
        } finally {
            in.close();
        }
        return out.toByteArray();
    }

    private static int readFully(InputStream in, byte[] buf) throws IOException {
        int off = 0;
        while (off < buf.length) {
            int r = in.read(buf, off, buf.length - off);
            if (r < 0) break;
            off += r;
        }
        return off;
    }

    private static String objectPath(String bucket, String key) {
        String clean = key.startsWith("/") ? key.substring(1) : key;
        // limit 传 -1：保留末尾的空段，“docs/” 这种目录占位对象的键才不会被削成 “docs”
        String[] parts = clean.split("/", -1);
        StringBuilder sb = new StringBuilder("/").append(awsEncode(bucket));
        for (String p : parts) sb.append("/").append(awsEncode(p));
        return sb.toString();
    }

    private static String canonicalQuery(Map<String, String> q) {
        if (q == null || q.isEmpty()) return "";
        TreeMap<String, String> sorted = new TreeMap<String, String>(q);
        StringBuilder sb = new StringBuilder();
        for (Map.Entry<String, String> e : sorted.entrySet()) {
            if (sb.length() > 0) sb.append("&");
            sb.append(awsEncode(e.getKey())).append("=").append(awsEncode(e.getValue()));
        }
        return sb.toString();
    }

    private static String awsEncode(String s) {
        byte[] bytes = s.getBytes(StandardCharsets.UTF_8);
        StringBuilder sb = new StringBuilder(bytes.length);
        for (byte b : bytes) {
            int c = b & 0xFF;
            if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~') {
                sb.append((char) c);
            } else {
                sb.append(String.format("%%%02X", c));
            }
        }
        return sb.toString();
    }

    private static String sha256Hex(byte[] data) {
        try {
            return toHex(MessageDigest.getInstance("SHA-256").digest(data));
        } catch (Exception e) {
            throw new RuntimeException(e);
        }
    }

    private static byte[] hmacSha256(byte[] key, String data) {
        try {
            Mac mac = Mac.getInstance("HmacSHA256");
            mac.init(new SecretKeySpec(key, "HmacSHA256"));
            return mac.doFinal(data.getBytes(StandardCharsets.UTF_8));
        } catch (Exception e) {
            throw new RuntimeException(e);
        }
    }

    private static byte[] signingKey(String secret, String dateStamp, String region) {
        byte[] kDate = hmacSha256(("AWS4" + secret).getBytes(StandardCharsets.UTF_8), dateStamp);
        byte[] kRegion = hmacSha256(kDate, region);
        byte[] kService = hmacSha256(kRegion, "s3");
        return hmacSha256(kService, "aws4_request");
    }

    private static String toHex(byte[] bytes) {
        StringBuilder sb = new StringBuilder(bytes.length * 2);
        for (byte b : bytes) sb.append(String.format("%02x", b));
        return sb.toString();
    }

    private static String stripQuotes(String s) {
        return s == null ? "" : s.replaceAll("^\"+|\"+$", "");
    }

    /** 还原 XML 文本节点里的实体：服务端用 Go encoding/xml 输出，带引号的 ETag 会写成 &#34;…&#34;。 */
    static String unescapeXml(String s) {
        if (s == null) return "";
        if (s.indexOf('&') < 0) return s;
        Matcher m = NUMERIC_ENTITY.matcher(s);
        StringBuffer sb = new StringBuffer(s.length());
        while (m.find()) {
            String body = m.group(1);
            boolean hex = body.charAt(0) == 'x' || body.charAt(0) == 'X';
            int codePoint;
            try {
                codePoint = Integer.parseInt(body.substring(hex ? 1 : 0), hex ? 16 : 10);
            } catch (NumberFormatException e) {
                codePoint = -1;
            }
            String replacement = (codePoint >= 0 && codePoint <= Character.MAX_CODE_POINT)
                    ? new String(Character.toChars(codePoint)) : m.group(0);
            m.appendReplacement(sb, Matcher.quoteReplacement(replacement));
        }
        m.appendTail(sb);
        return sb.toString()
                .replace("&lt;", "<")
                .replace("&gt;", ">")
                .replace("&quot;", "\"")
                .replace("&apos;", "'")
                .replace("&amp;", "&");
    }

    /** HTTP 响应头里的日期（RFC 1123）转成 ISO-8601；不是这个格式就原样返回，空值返回 null。 */
    private static String httpDateToIso(String httpDate) {
        if (httpDate == null || httpDate.trim().isEmpty()) return null;
        try {
            return ZonedDateTime.parse(httpDate.trim(), DateTimeFormatter.RFC_1123_DATE_TIME).toInstant().toString();
        } catch (RuntimeException e) {
            return httpDate.trim();
        }
    }

    private static long parseLongOrZero(String s) {
        if (s == null || s.trim().isEmpty()) return 0L;
        try {
            return Long.parseLong(s.trim());
        } catch (NumberFormatException e) {
            return 0L;
        }
    }

    private static String emptyToNull(String s) {
        return s == null || s.trim().isEmpty() ? null : s.trim();
    }

    private static String nullToEmpty(String s) {
        return s == null ? "" : s;
    }

    private static String xmlTag(String xml, String tag) {
        Matcher m = Pattern.compile("<" + tag + ">([\\s\\S]*?)</" + tag + ">").matcher(xml);
        return m.find() ? m.group(1) : "";
    }
}
