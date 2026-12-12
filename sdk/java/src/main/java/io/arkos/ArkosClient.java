package io.arkos;

import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import java.io.IOException;
import java.io.InputStream;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.MessageDigest;
import java.time.Duration;
import java.time.ZoneOffset;
import java.time.ZonedDateTime;
import java.time.format.DateTimeFormatter;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * arkos 对象存储官方 Java 11+ SDK，仅依赖 JDK 标准库，零第三方依赖。
 * 支持小文件直传、大文件自动分片上传（Multipart Upload）、下载、删除、列举与临时预签名链接。
 */
public class ArkosClient {
    public static final String DEFAULT_REGION = "us-east-1";
    public static final int DEFAULT_PART_SIZE = 8 * 1024 * 1024; // 8 MB
    public static final long DEFAULT_MULTIPART_THRESHOLD = 16L * 1024 * 1024; // 16 MB

    private static final DateTimeFormatter AMZ_DATE_FMT = DateTimeFormatter.ofPattern("yyyyMMdd'T'HHmmss'Z'");
    private static final DateTimeFormatter DATE_STAMP_FMT = DateTimeFormatter.ofPattern("yyyyMMdd");

    private final URI endpoint;
    private final String host;
    private final String accessKey;
    private final String secretKey;
    private final String region;
    private final int partSize;
    private final long multipartThreshold;
    private final HttpClient http;

    public static class ObjectInfo {
        public final String key;
        public final long size;
        public final String etag;
        public final String contentType;

        public ObjectInfo(String key, long size, String etag, String contentType) {
            this.key = key;
            this.size = size;
            this.etag = etag;
            this.contentType = contentType;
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

    public ArkosClient(String endpoint, String accessKey, String secretKey) {
        this(endpoint, accessKey, secretKey, DEFAULT_REGION, DEFAULT_PART_SIZE, DEFAULT_MULTIPART_THRESHOLD);
    }

    public ArkosClient(String endpoint, String accessKey, String secretKey, String region, int partSize, long multipartThreshold) {
        String raw = endpoint.contains("://") ? endpoint : "http://" + endpoint;
        while (raw.endsWith("/")) raw = raw.substring(0, raw.length() - 1);
        this.endpoint = URI.create(raw);
        this.host = this.endpoint.getPort() > 0 ? this.endpoint.getHost() + ":" + this.endpoint.getPort() : this.endpoint.getHost();
        this.accessKey = accessKey;
        this.secretKey = secretKey;
        this.region = (region == null || region.isEmpty()) ? DEFAULT_REGION : region;
        this.partSize = partSize > 0 ? partSize : DEFAULT_PART_SIZE;
        this.multipartThreshold = multipartThreshold > 0 ? multipartThreshold : DEFAULT_MULTIPART_THRESHOLD;
        this.http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(15)).build();
    }

    public void createBucket(String bucket) throws IOException, InterruptedException {
        ensureOk(send("PUT", "/" + awsEncode(bucket), Map.of(), Map.of(), new byte[0]));
    }

    public void deleteBucket(String bucket) throws IOException, InterruptedException {
        ensureOk(send("DELETE", "/" + awsEncode(bucket), Map.of(), Map.of(), new byte[0]));
    }

    public ObjectInfo put(String bucket, String key, byte[] data, String contentType) throws IOException, InterruptedException {
        String ct = (contentType == null || contentType.isEmpty()) ? "application/octet-stream" : contentType;
        HttpResponse<byte[]> resp = send("PUT", objectPath(bucket, key), Map.of(), Map.of("Content-Type", ct), data);
        ensureOk(resp);
        return new ObjectInfo(key, data.length, stripQuotes(resp.headers().firstValue("etag").orElse("")), ct);
    }

    public ObjectInfo putFile(String bucket, String key, Path file, String contentType) throws IOException, InterruptedException {
        String ct = (contentType == null || contentType.isEmpty()) ? "application/octet-stream" : contentType;
        long total = Files.size(file);
        if (total < multipartThreshold) {
            return put(bucket, key, Files.readAllBytes(file), ct);
        }
        String uploadId = initMultipart(bucket, key, ct);
        List<CompletedPart> parts = new ArrayList<>();
        try (InputStream in = Files.newInputStream(file)) {
            byte[] buf = new byte[partSize];
            int partNum = 1;
            while (true) {
                int n = readFully(in, buf);
                if (n <= 0) break;
                byte[] chunk = (n == buf.length) ? buf : java.util.Arrays.copyOf(buf, n);
                parts.add(uploadPart(bucket, key, uploadId, partNum++, chunk));
            }
            ObjectInfo info = completeMultipart(bucket, key, uploadId, parts);
            return new ObjectInfo(key, total, info.etag, ct);
        } catch (Exception e) {
            try { abortMultipart(bucket, key, uploadId); } catch (Exception ignored) {}
            if (e instanceof IOException) throw (IOException) e;
            if (e instanceof InterruptedException) throw (InterruptedException) e;
            throw new IOException("arkos: multipart upload failed", e);
        }
    }

    public byte[] get(String bucket, String key) throws IOException, InterruptedException {
        HttpResponse<byte[]> resp = send("GET", objectPath(bucket, key), Map.of(), Map.of(), new byte[0]);
        ensureOk(resp);
        return resp.body();
    }

    public void delete(String bucket, String key) throws IOException, InterruptedException {
        ensureOk(send("DELETE", objectPath(bucket, key), Map.of(), Map.of(), new byte[0]));
    }

    public List<ObjectInfo> list(String bucket, String prefix) throws IOException, InterruptedException {
        Map<String, String> q = new TreeMap<>();
        q.put("list-type", "2");
        if (prefix != null && !prefix.isEmpty()) q.put("prefix", prefix);
        HttpResponse<byte[]> resp = send("GET", "/" + awsEncode(bucket), q, Map.of(), new byte[0]);
        ensureOk(resp);
        String xml = new String(resp.body(), StandardCharsets.UTF_8);
        List<ObjectInfo> out = new ArrayList<>();
        Matcher m = Pattern.compile("<Contents>([\\s\\S]*?)</Contents>").matcher(xml);
        while (m.find()) {
            String block = m.group(1);
            String k = xmlTag(block, "Key");
            long size = Long.parseLong(xmlTag(block, "Size").isEmpty() ? "0" : xmlTag(block, "Size"));
            String etag = stripQuotes(xmlTag(block, "ETag"));
            out.add(new ObjectInfo(k, size, etag, ""));
        }
        return out;
    }

    public String initMultipart(String bucket, String key, String contentType) throws IOException, InterruptedException {
        HttpResponse<byte[]> resp = send("POST", objectPath(bucket, key), Map.of("uploads", ""), Map.of("Content-Type", contentType), new byte[0]);
        ensureOk(resp);
        String uploadId = xmlTag(new String(resp.body(), StandardCharsets.UTF_8), "UploadId");
        if (uploadId.isEmpty()) throw new IOException("arkos: empty UploadId");
        return uploadId;
    }

    public CompletedPart uploadPart(String bucket, String key, String uploadId, int partNumber, byte[] data) throws IOException, InterruptedException {
        Map<String, String> q = new TreeMap<>();
        q.put("partNumber", String.valueOf(partNumber));
        q.put("uploadId", uploadId);
        HttpResponse<byte[]> resp = send("PUT", objectPath(bucket, key), q, Map.of(), data);
        ensureOk(resp);
        return new CompletedPart(partNumber, stripQuotes(resp.headers().firstValue("etag").orElse("")));
    }

    public ObjectInfo completeMultipart(String bucket, String key, String uploadId, List<CompletedPart> parts) throws IOException, InterruptedException {
        StringBuilder sb = new StringBuilder("<CompleteMultipartUpload>");
        for (CompletedPart p : parts) {
            sb.append("<Part><PartNumber>").append(p.partNumber).append("</PartNumber><ETag>\"")
              .append(stripQuotes(p.etag)).append("\"</ETag></Part>");
        }
        sb.append("</CompleteMultipartUpload>");
        byte[] body = sb.toString().getBytes(StandardCharsets.UTF_8);
        HttpResponse<byte[]> resp = send("POST", objectPath(bucket, key), Map.of("uploadId", uploadId), Map.of("Content-Type", "application/xml"), body);
        ensureOk(resp);
        return new ObjectInfo(key, 0, stripQuotes(xmlTag(new String(resp.body(), StandardCharsets.UTF_8), "ETag")), "");
    }

    public void abortMultipart(String bucket, String key, String uploadId) throws IOException, InterruptedException {
        ensureOk(send("DELETE", objectPath(bucket, key), Map.of("uploadId", uploadId), Map.of(), new byte[0]));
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

        Map<String, String> q = new TreeMap<>();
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

    private HttpResponse<byte[]> send(String method, String rawPath, Map<String, String> query, Map<String, String> extraHeaders, byte[] body)
            throws IOException, InterruptedException {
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

        String url = endpoint.toString() + rawPath + (canonQuery.isEmpty() ? "" : "?" + canonQuery);
        HttpRequest.Builder b = HttpRequest.newBuilder(URI.create(url))
                .header("X-Amz-Date", amzDate)
                .header("X-Amz-Content-Sha256", payloadHash)
                .header("Authorization", "AWS4-HMAC-SHA256 Credential=" + accessKey + "/" + scope + ", SignedHeaders=" + signedHeaders + ", Signature=" + sig);
        for (Map.Entry<String, String> e : extraHeaders.entrySet()) {
            b.header(e.getKey(), e.getValue());
        }
        HttpRequest.BodyPublisher pub = (body.length > 0 || "PUT".equals(method) || "POST".equals(method))
                ? HttpRequest.BodyPublishers.ofByteArray(body)
                : HttpRequest.BodyPublishers.noBody();
        b.method(method, pub);
        return http.send(b.build(), HttpResponse.BodyHandlers.ofByteArray());
    }

    private static void ensureOk(HttpResponse<byte[]> resp) throws IOException {
        if (resp.statusCode() >= 200 && resp.statusCode() < 300) return;
        throw new IOException("arkos: HTTP " + resp.statusCode() + ": " + new String(resp.body(), StandardCharsets.UTF_8).trim());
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
        String[] parts = clean.split("/");
        StringBuilder sb = new StringBuilder("/").append(awsEncode(bucket));
        for (String p : parts) sb.append("/").append(awsEncode(p));
        return sb.toString();
    }

    private static String canonicalQuery(Map<String, String> q) {
        if (q == null || q.isEmpty()) return "";
        TreeMap<String, String> sorted = new TreeMap<>(q);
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

    private static String xmlTag(String xml, String tag) {
        Matcher m = Pattern.compile("<" + tag + ">([\\s\\S]*?)</" + tag + ">").matcher(xml);
        return m.find() ? m.group(1) : "";
    }
}
