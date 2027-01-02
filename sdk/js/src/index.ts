import { createHash, createHmac } from "node:crypto";
import { open, stat } from "node:fs/promises";

export { ArkosAdminClient } from "./admin.js";
export type { ArkosAdminOptions, CreatedKey, CreateKeyRequest, Grant } from "./admin.js";
export { prepareBucket } from "./bucket.js";
export type { StartupBucketClients, StartupBucketLog, StartupBucketOptions } from "./bucket.js";

export const DEFAULT_REGION = "us-east-1";
export const DEFAULT_PART_SIZE = 8 * 1024 * 1024; // 8 MB
export const DEFAULT_MULTIPART_THRESHOLD = 16 * 1024 * 1024; // 16 MB
/** 等服务器开始应答的最长时间（毫秒），默认 60 秒 */
export const DEFAULT_RESPONSE_HEADER_TIMEOUT_MS = 60_000;
/** 服务端回「暂时不可用」、或者读取时连接被断开，最多重试这么多次 */
export const DEFAULT_MAX_RETRIES = 3;
/** 第一次重试之前等的时间（毫秒），之后逐次加倍 */
export const DEFAULT_RETRY_DELAY_MS = 200;
/** 服务端在 Retry-After 里要求等的时间超过这个数（毫秒）时不照办，按自己的节奏重试 */
const MAX_RETRY_AFTER_MS = 3_000;

export interface ArkosOptions {
  endpoint: string;
  accessKey: string;
  secretKey: string;
  region?: string;
  partSize?: number;
  multipartThreshold?: number;
  /** 等服务器开始应答的最长时间（毫秒），默认 60000；应答开始之后读数据不受它限制 */
  responseHeaderTimeoutMs?: number;
  /** 服务端回「暂时不可用」、或者读取时连接被断开，最多重试这么多次，默认 3；-1 表示不重试 */
  maxRetries?: number;
  /** 第一次重试之前等的时间（毫秒），之后逐次加倍，默认 200 */
  retryDelayMs?: number;
}

export interface ObjectInfo {
  key: string;
  size: number;
  etag: string;
  contentType?: string;
  lastModified?: Date;
}

export interface PutOptions {
  contentType?: string;
  partSize?: number;
  onProgress?: (uploaded: number, total: number) => void;
}

export interface CompletedPart {
  partNumber: number;
  etag: string;
}

export class ArkosClient {
  private readonly endpoint: URL;
  private readonly accessKey: string;
  private readonly secretKey: string;
  private readonly region: string;
  private readonly partSize: number;
  private readonly multipartThreshold: number;
  private readonly responseHeaderTimeoutMs: number;
  private readonly maxRetries: number;
  private readonly retryDelayMs: number;

  constructor(opts: ArkosOptions) {
    const raw = opts.endpoint.includes("://") ? opts.endpoint : `http://${opts.endpoint}`;
    this.endpoint = new URL(raw.replace(/\/+$/, ""));
    this.accessKey = opts.accessKey;
    this.secretKey = opts.secretKey;
    this.region = opts.region || DEFAULT_REGION;
    this.partSize = opts.partSize && opts.partSize > 0 ? opts.partSize : DEFAULT_PART_SIZE;
    this.multipartThreshold =
      opts.multipartThreshold && opts.multipartThreshold > 0 ? opts.multipartThreshold : DEFAULT_MULTIPART_THRESHOLD;
    this.responseHeaderTimeoutMs =
      opts.responseHeaderTimeoutMs && opts.responseHeaderTimeoutMs > 0
        ? opts.responseHeaderTimeoutMs
        : DEFAULT_RESPONSE_HEADER_TIMEOUT_MS;
    this.maxRetries =
      opts.maxRetries === undefined || opts.maxRetries === null ? DEFAULT_MAX_RETRIES : opts.maxRetries;
    this.retryDelayMs = opts.retryDelayMs && opts.retryDelayMs > 0 ? opts.retryDelayMs : DEFAULT_RETRY_DELAY_MS;
  }

  async createBucket(bucket: string): Promise<void> {
    const res = await this.request("PUT", `/${awsEncode(bucket)}`);
    await ensureOk(res);
  }

  /**
   * 存储桶是否存在。
   * 只有服务端明确回答「没有这个桶」时返回 false；没有权限访问这个桶、服务端连不上等其它情况都会抛出异常。
   */
  async bucketExists(bucket: string): Promise<boolean> {
    const res = await this.request("HEAD", `/${awsEncode(bucket)}`);
    if (res.status === 404) return false;
    await ensureOk(res);
    return true;
  }

  async deleteBucket(bucket: string): Promise<void> {
    const res = await this.request("DELETE", `/${awsEncode(bucket)}`);
    await ensureOk(res);
  }

  async put(bucket: string, key: string, data: Uint8Array | Buffer | string, opts: PutOptions = {}): Promise<ObjectInfo> {
    const buf = typeof data === "string" ? Buffer.from(data, "utf8") : Buffer.from(data);
    const contentType = opts.contentType || "application/octet-stream";
    if (buf.byteLength >= this.multipartThreshold) {
      return this.putBufferMultipart(bucket, key, buf, { ...opts, contentType });
    }
    const res = await this.request("PUT", objectPath(bucket, key), undefined, { "Content-Type": contentType }, buf);
    await ensureOk(res);
    opts.onProgress?.(buf.byteLength, buf.byteLength);
    return {
      key,
      size: buf.byteLength,
      etag: stripQuotes(res.headers.get("etag")),
      contentType,
    };
  }

  async putFile(bucket: string, key: string, filePath: string, opts: PutOptions = {}): Promise<ObjectInfo> {
    const st = await stat(filePath);
    const contentType = opts.contentType || "application/octet-stream";
    const partSize = opts.partSize && opts.partSize > 0 ? opts.partSize : this.partSize;
    const fh = await open(filePath, "r");
    try {
      if (st.size < this.multipartThreshold) {
        const buf = Buffer.allocUnsafe(st.size);
        await fh.read(buf, 0, st.size, 0);
        return this.put(bucket, key, buf, { ...opts, contentType });
      }
      const uploadId = await this.initMultipart(bucket, key, contentType);
      const parts: CompletedPart[] = [];
      let offset = 0;
      let partNumber = 1;
      try {
        while (offset < st.size) {
          const len = Math.min(partSize, st.size - offset);
          const chunk = Buffer.allocUnsafe(len);
          await fh.read(chunk, 0, len, offset);
          const part = await this.uploadPart(bucket, key, uploadId, partNumber++, chunk);
          parts.push(part);
          offset += len;
          opts.onProgress?.(offset, st.size);
        }
        const info = await this.completeMultipart(bucket, key, uploadId, parts);
        return { ...info, size: st.size, contentType };
      } catch (err) {
        await this.abortMultipart(bucket, key, uploadId).catch(() => {});
        throw err;
      }
    } finally {
      await fh.close();
    }
  }

  async get(bucket: string, key: string): Promise<{ data: Buffer; info: ObjectInfo }> {
    const res = await this.request("GET", objectPath(bucket, key));
    await ensureOk(res);
    const data = Buffer.from(await res.arrayBuffer());
    return {
      data,
      info: {
        key,
        size: data.byteLength,
        etag: stripQuotes(res.headers.get("etag")),
        contentType: res.headers.get("content-type") || undefined,
        lastModified: parseDate(res.headers.get("last-modified")),
      },
    };
  }

  async head(bucket: string, key: string): Promise<ObjectInfo> {
    const res = await this.request("HEAD", objectPath(bucket, key));
    await ensureOk(res);
    return {
      key,
      size: Number(res.headers.get("content-length") || "0"),
      etag: stripQuotes(res.headers.get("etag")),
      contentType: res.headers.get("content-type") || undefined,
      lastModified: parseDate(res.headers.get("last-modified")),
    };
  }

  async delete(bucket: string, key: string): Promise<void> {
    const res = await this.request("DELETE", objectPath(bucket, key));
    await ensureOk(res);
  }

  async list(bucket: string, prefix = ""): Promise<ObjectInfo[]> {
    const query: Record<string, string> = { "list-type": "2" };
    if (prefix) query.prefix = prefix;
    const res = await this.request("GET", `/${awsEncode(bucket)}`, query);
    await ensureOk(res);
    const xml = await res.text();
    const out: ObjectInfo[] = [];
    const blockRe = /<Contents>([\s\S]*?)<\/Contents>/g;
    let m: RegExpExecArray | null;
    while ((m = blockRe.exec(xml)) !== null) {
      const b = m[1];
      out.push({
        key: xmlTag(b, "Key"),
        size: Number(xmlTag(b, "Size") || "0"),
        etag: stripQuotes(xmlTag(b, "ETag")),
        lastModified: parseDate(xmlTag(b, "LastModified")),
      });
    }
    return out;
  }

  // ---- 分片上传底层方法 ----

  async initMultipart(bucket: string, key: string, contentType = "application/octet-stream"): Promise<string> {
    const res = await this.request("POST", objectPath(bucket, key), { uploads: "" }, { "Content-Type": contentType });
    await ensureOk(res);
    const xml = await res.text();
    const uploadId = xmlTag(xml, "UploadId");
    if (!uploadId) throw new Error("arkos: empty UploadId");
    return uploadId;
  }

  async uploadPart(bucket: string, key: string, uploadId: string, partNumber: number, data: Uint8Array | Buffer): Promise<CompletedPart> {
    const buf = Buffer.from(data);
    const res = await this.request(
      "PUT",
      objectPath(bucket, key),
      { partNumber: String(partNumber), uploadId },
      undefined,
      buf,
    );
    await ensureOk(res);
    return { partNumber, etag: stripQuotes(res.headers.get("etag")) };
  }

  async completeMultipart(bucket: string, key: string, uploadId: string, parts: CompletedPart[]): Promise<ObjectInfo> {
    const body =
      `<CompleteMultipartUpload>` +
      parts.map((p) => `<Part><PartNumber>${p.partNumber}</PartNumber><ETag>"${stripQuotes(p.etag)}"</ETag></Part>`).join("") +
      `</CompleteMultipartUpload>`;
    const res = await this.request(
      "POST",
      objectPath(bucket, key),
      { uploadId },
      { "Content-Type": "application/xml" },
      Buffer.from(body, "utf8"),
    );
    await ensureOk(res);
    const xml = await res.text();
    const etag = stripQuotes(xmlTag(xml, "ETag"));
    // The complete response carries no size or type: take one head to fill them in.
    // A failed head does not undo the fact that the upload was completed.
    try {
      const info = await this.head(bucket, key);
      return { ...info, etag: etag || info.etag };
    } catch {
      return { key, size: 0, etag };
    }
  }

  async abortMultipart(bucket: string, key: string, uploadId: string): Promise<void> {
    const res = await this.request("DELETE", objectPath(bucket, key), { uploadId });
    await ensureOk(res);
  }

  // ---- 预签名临时链接 ----

  presignGet(bucket: string, key: string, expiresSeconds = 3600): string {
    return this.presign("GET", bucket, key, expiresSeconds);
  }

  presignPut(bucket: string, key: string, expiresSeconds = 3600): string {
    return this.presign("PUT", bucket, key, expiresSeconds);
  }

  private async putBufferMultipart(bucket: string, key: string, buf: Buffer, opts: PutOptions): Promise<ObjectInfo> {
    const partSize = opts.partSize && opts.partSize > 0 ? opts.partSize : this.partSize;
    const uploadId = await this.initMultipart(bucket, key, opts.contentType);
    const parts: CompletedPart[] = [];
    let offset = 0;
    let partNumber = 1;
    try {
      while (offset < buf.byteLength) {
        const end = Math.min(offset + partSize, buf.byteLength);
        const part = await this.uploadPart(bucket, key, uploadId, partNumber++, buf.subarray(offset, end));
        parts.push(part);
        offset = end;
        opts.onProgress?.(offset, buf.byteLength);
      }
      const info = await this.completeMultipart(bucket, key, uploadId, parts);
      return { ...info, size: buf.byteLength, contentType: opts.contentType };
    } catch (err) {
      await this.abortMultipart(bucket, key, uploadId).catch(() => {});
      throw err;
    }
  }

  private presign(method: string, bucket: string, key: string, expiresSeconds: number): string {
    const secs = expiresSeconds > 0 ? Math.floor(expiresSeconds) : 3600;
    const { amzDate, dateStamp } = utcTimestamps();
    const scope = `${dateStamp}/${this.region}/s3/aws4_request`;
    const rawPath = objectPath(bucket, key);
    const q: Record<string, string> = {
      "X-Amz-Algorithm": "AWS4-HMAC-SHA256",
      "X-Amz-Credential": `${this.accessKey}/${scope}`,
      "X-Amz-Date": amzDate,
      "X-Amz-Expires": String(secs),
      "X-Amz-SignedHeaders": "host",
    };
    const canonQuery = canonicalQuery(q);
    const canonReq = [method, rawPath, canonQuery, `host:${this.endpoint.host}\n`, "host", "UNSIGNED-PAYLOAD"].join("\n");
    const sts = ["AWS4-HMAC-SHA256", amzDate, scope, sha256Hex(canonReq)].join("\n");
    const sig = hmac(signingKey(this.secretKey, dateStamp, this.region), sts).toString("hex");
    return `${this.endpoint.origin}${rawPath}?${canonQuery}&X-Amz-Signature=${sig}`;
  }

  private async request(
    method: string,
    rawPath: string,
    query?: Record<string, string>,
    extraHeaders?: Record<string, string>,
    body?: Buffer,
  ): Promise<Response> {
    let attempt = 0;
    let delay = this.retryDelayMs;
    for (;;) {
      let waitMs = 0;
      try {
        const res = await this.attempt(method, rawPath, query, extraHeaders, body);
        // 服务端回「暂时不可用」：等一等再试，Retry-After 说了等多久就按它说的等。
        if (res.status !== 503 || attempt >= this.maxRetries) return res;
        waitMs = retryAfterMs(res.headers.get("Retry-After"));
        await res.arrayBuffer().catch(() => undefined); // 读完这一份应答，连接才能留给下一次
      } catch (err) {
        // 读取遇到连接被断开可以再试一次；带请求体的写入不知道服务器执行了没有，不重试；超时也不重试。
        if (attempt >= this.maxRetries || !canRetry(method, err)) throw err;
      }
      attempt++;
      await sleep(Math.max(waitMs, delay));
      delay *= 2;
    }
  }

  /** 发一次请求。没有请求体的请求等服务器开始应答有时间限制，应答开始之后读数据不再受它限制。 */
  private async attempt(
    method: string,
    rawPath: string,
    query?: Record<string, string>,
    extraHeaders?: Record<string, string>,
    body?: Buffer,
  ): Promise<Response> {
    const payloadHash = sha256Hex(body ?? Buffer.alloc(0));
    const { amzDate, dateStamp } = utcTimestamps();
    const scope = `${dateStamp}/${this.region}/s3/aws4_request`;
    const canonQuery = query ? canonicalQuery(query) : "";
    const canonHeaders = `host:${this.endpoint.host}\nx-amz-content-sha256:${payloadHash}\nx-amz-date:${amzDate}\n`;
    const signedHeaders = "host;x-amz-content-sha256;x-amz-date";
    const canonReq = [method, rawPath, canonQuery, canonHeaders, signedHeaders, payloadHash].join("\n");
    const sts = ["AWS4-HMAC-SHA256", amzDate, scope, sha256Hex(canonReq)].join("\n");
    const sig = hmac(signingKey(this.secretKey, dateStamp, this.region), sts).toString("hex");

    const headers: Record<string, string> = {
      ...(extraHeaders || {}),
      "X-Amz-Date": amzDate,
      "X-Amz-Content-Sha256": payloadHash,
      Authorization: `AWS4-HMAC-SHA256 Credential=${this.accessKey}/${scope}, SignedHeaders=${signedHeaders}, Signature=${sig}`,
    };
    const url = `${this.endpoint.origin}${rawPath}${canonQuery ? `?${canonQuery}` : ""}`;
    const controller = new AbortController();
    const timer =
      body === undefined
        ? setTimeout(
            () => controller.abort(timeoutError(`${method} ${rawPath}`, this.responseHeaderTimeoutMs)),
            this.responseHeaderTimeoutMs,
          )
        : undefined;
    try {
      return await fetch(url, {
        method,
        headers,
        body: body ? new Uint8Array(body) : undefined,
        signal: controller.signal,
      });
    } finally {
      if (timer) clearTimeout(timer);
    }
  }
}

function timeoutError(what: string, ms: number): Error {
  const err = new Error(`arkos: ${what}: ${ms} 毫秒内没有等到服务器的应答`);
  err.name = "AbortError";
  return err;
}

/** 读取（GET、HEAD、DELETE）遇到连接被断开可以再试一次；写入不重试，超时也不重试。 */
function canRetry(method: string, err: unknown): boolean {
  const readOnly = method === "GET" || method === "HEAD" || method === "DELETE";
  const aborted = err instanceof Error && err.name === "AbortError";
  return readOnly && !aborted;
}

function retryAfterMs(value: string | null | undefined): number {
  const seconds = Number((value ?? "").trim());
  return Number.isFinite(seconds) ? Math.min(seconds * 1000, MAX_RETRY_AFTER_MS) : 0;
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function ensureOk(res: Response): Promise<void> {
  if (res.ok) return;
  const text = await res.text().catch(() => "");
  throw new Error(`arkos: HTTP ${res.status}: ${text.trim() || res.statusText}`);
}

function objectPath(bucket: string, key: string): string {
  const parts = key.replace(/^\/+/, "").split("/").map(awsEncode);
  return `/${awsEncode(bucket)}/${parts.join("/")}`;
}

function awsEncode(s: string): string {
  return encodeURIComponent(s).replace(/[!'()*]/g, (c) => `%${c.charCodeAt(0).toString(16).toUpperCase()}`);
}

function canonicalQuery(q: Record<string, string>): string {
  return Object.keys(q)
    .sort()
    .map((k) => `${awsEncode(k)}=${awsEncode(q[k])}`)
    .join("&");
}

function utcTimestamps(): { amzDate: string; dateStamp: string } {
  const iso = new Date().toISOString().replace(/[:-]|\.\d{3}/g, "");
  return { amzDate: iso, dateStamp: iso.slice(0, 8) };
}

function sha256Hex(data: Buffer | string): string {
  return createHash("sha256").update(data).digest("hex");
}

function hmac(key: Buffer | string, data: string): Buffer {
  return createHmac("sha256", key).update(data).digest();
}

function signingKey(secret: string, dateStamp: string, region: string): Buffer {
  const kDate = hmac(`AWS4${secret}`, dateStamp);
  const kRegion = hmac(kDate, region);
  const kService = hmac(kRegion, "s3");
  return hmac(kService, "aws4_request");
}

function stripQuotes(s: string | null | undefined): string {
  return (s || "").replace(/^"+|"+$/g, "");
}

function parseDate(s: string | null | undefined): Date | undefined {
  if (!s) return undefined;
  const d = new Date(s);
  return Number.isNaN(d.getTime()) ? undefined : d;
}

function xmlTag(xml: string, tag: string): string {
  const m = new RegExp(`<${tag}>([\\s\\S]*?)</${tag}>`).exec(xml);
  return m ? decodeXmlEntities(m[1]) : "";
}

const NAMED_ENTITIES: Record<string, string> = { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'" };

/**
 * 把 XML 实体还原成字符。服务端把 ETag 里的双引号写成 &#34; 这种数字实体，
 * 只认 &quot; 的话引号去不掉。整串只替换一遍，&amp;#34; 不会被二次解码。
 */
function decodeXmlEntities(s: string): string {
  return s.replace(/&(amp|lt|gt|quot|apos|#\d+|#x[0-9a-fA-F]+);/g, (whole, body: string) => {
    if (body[0] !== "#") return NAMED_ENTITIES[body] ?? whole;
    const code = body[1] === "x" || body[1] === "X" ? parseInt(body.slice(2), 16) : parseInt(body.slice(1), 10);
    return Number.isFinite(code) && code >= 0 && code <= 0x10ffff ? String.fromCodePoint(code) : whole;
  });
}
