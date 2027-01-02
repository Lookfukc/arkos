export interface Grant {
  bucket: string;
  prefix?: string;
  perm: "readonly" | "readwrite" | "admin";
}

export interface CreateKeyRequest {
  name: string;
  grants: Grant[];
  /** 有效期（天），从现在算起；0 或省略表示永不过期 */
  expiresDays?: number;
}

export interface CreatedKey {
  accessKey: string;
  secretKey: string;
  name: string;
  grants: Grant[];
  enabled: boolean;
}

export interface ArkosAdminOptions {
  /** 管理口地址，如 http://127.0.0.1:9001 */
  endpoint: string;
  username: string;
  password: string;
  /** 一次管理口请求从发出到读完应答的最长时间（毫秒），默认 15000 */
  timeoutMs?: number;
  /** 管理口回「暂时不可用」时最多重试这么多次，默认 3；-1 表示不重试 */
  maxRetries?: number;
  /** 第一次重试之前等的时间（毫秒），之后逐次加倍，默认 200 */
  retryDelayMs?: number;
}

/** 一次管理口请求的默认时限（毫秒） */
export const DEFAULT_ADMIN_TIMEOUT_MS = 15_000;
const DEFAULT_MAX_RETRIES = 3;
const DEFAULT_RETRY_DELAY_MS = 200;
const MAX_RETRY_AFTER_MS = 3_000;

interface Session {
  accessToken?: string;
  refreshToken?: string;
}

interface AdminResponse<T> {
  status: number;
  /** 响应体里的业务码；响应体不是 JSON 时为 null */
  code: number | null;
  msg: string;
  data: T;
}

/**
 * arkos 管理口客户端，用于以代码方式建桶与创建访问密钥。
 * 数据口（:9000）不暴露管理接口，因此管理操作必须走管理口（默认 :9001）。
 *
 * 用管理员账号登录后才能调用，同一个实例可以多处共用。登录状态失效时（接口回答 401）客户端会自动续期，
 * 续不回来就用账号密码重新登录，再把这次的请求重试一次；同一时刻只会有一个请求去续期或登录。
 */
export class ArkosAdminClient {
  private readonly endpoint: string;
  private readonly username: string;
  private readonly password: string;
  private token = "";
  private refreshToken = "";
  /** 正在进行中的登录或续期；别的请求等它，不各自再发一次 */
  private pending: Promise<string> | null = null;
  private readonly timeoutMs: number;
  private readonly maxRetries: number;
  private readonly retryDelayMs: number;

  constructor(opts: ArkosAdminOptions) {
    const raw = opts.endpoint.includes("://") ? opts.endpoint : `http://${opts.endpoint}`;
    this.endpoint = raw.replace(/\/+$/, "");
    this.username = opts.username;
    this.password = opts.password;
    this.timeoutMs = opts.timeoutMs && opts.timeoutMs > 0 ? opts.timeoutMs : DEFAULT_ADMIN_TIMEOUT_MS;
    this.maxRetries = opts.maxRetries === undefined || opts.maxRetries === null ? DEFAULT_MAX_RETRIES : opts.maxRetries;
    this.retryDelayMs = opts.retryDelayMs && opts.retryDelayMs > 0 ? opts.retryDelayMs : DEFAULT_RETRY_DELAY_MS;
  }

  /**
   * 用账号密码登录。不调用也行：第一次调用需要登录的接口时会自动登录。
   * 用户名或密码不对时抛出异常。
   */
  async login(): Promise<void> {
    await this.openSession("POST", "/api/v1/auth/login", { username: this.username, password: this.password });
  }

  async createBucket(name: string, publicRead = false, quotaBytes = 0): Promise<void> {
    await this.call("POST", "/api/v1/buckets", { name, publicRead, quotaBytes });
  }

  /**
   * 存储桶是否存在。
   * 只有服务端明确回答「没有这个桶」时返回 false；连不上、登录失败、没有权限等其它情况都会抛出异常。
   */
  async bucketExists(name: string): Promise<boolean> {
    const res = await this.authed("GET", `/api/v1/buckets/${encodeURIComponent(name)}`);
    if (res.status === 404) return false;
    this.ensureOk(res);
    return true;
  }

  async createKey(req: CreateKeyRequest): Promise<CreatedKey> {
    const { expiresDays, ...rest } = req;
    // 有效期换算成绝对的过期时间（ISO 8601，UTC）传给服务端。
    const body =
      expiresDays && expiresDays > 0
        ? { ...rest, expiresAt: new Date(Date.now() + expiresDays * 86_400_000).toISOString() }
        : rest;
    return this.call<CreatedKey>("POST", "/api/v1/keys", body);
  }

  async deleteKey(accessKey: string): Promise<void> {
    await this.call("DELETE", `/api/v1/keys/${encodeURIComponent(accessKey)}`);
  }

  /** 一步完成：创建存储桶 + 为该桶创建专属授权密钥 */
  async createBucketWithKey(
    bucket: string,
    opts: {
      keyName?: string;
      perm?: "readonly" | "readwrite";
      publicRead?: boolean;
      quotaBytes?: number;
      expiresDays?: number;
    } = {},
  ): Promise<CreatedKey> {
    await this.createBucket(bucket, opts.publicRead ?? false, opts.quotaBytes ?? 0);
    return this.createKey({
      name: opts.keyName || `${bucket}-key`,
      grants: [{ bucket, prefix: "", perm: opts.perm || "readwrite" }],
      expiresDays: opts.expiresDays,
    });
  }

  /** 带登录状态发一次请求；登录状态失效（401）就换新的再试一次。返回服务端最终的回答，由调用方判断成没成功。 */
  private async authed<T = unknown>(method: string, path: string, body?: unknown): Promise<AdminResponse<T>> {
    const used = await this.accessToken();
    const first = await this.send<T>(method, path, body, used);
    if (first.status !== 401) return first;
    return this.send<T>(method, path, body, await this.renew(used));
  }

  private async call<T = unknown>(method: string, path: string, body?: unknown): Promise<T> {
    const res = await this.authed<T>(method, path, body);
    this.ensureOk(res);
    return res.data;
  }

  private ensureOk(res: AdminResponse<unknown>): void {
    if (res.status < 200 || res.status >= 300 || res.code !== 200) {
      throw new Error(`arkos admin: HTTP ${res.status}: ${res.msg || "admin call failed"}`);
    }
  }

  private async accessToken(): Promise<string> {
    if (this.token) return this.token;
    return this.exclusively(async () => {
      if (!this.token) await this.login();
      return this.token;
    });
  }

  /**
   * 登录状态失效后换一对新的令牌，返回新的访问令牌。别的请求已经换过就直接用它的；否则先用刷新令牌续期
   * （不会产生新的登录记录），续不回来再用账号密码登录。两种都不行时抛出异常，不会再重试。
   */
  private renew(stale: string): Promise<string> {
    return this.exclusively(async () => {
      if (this.token && this.token !== stale) return this.token;
      if (this.refreshToken) {
        try {
          await this.openSession("POST", "/api/v1/auth/refresh", { refreshToken: this.refreshToken });
          return this.token;
        } catch {
          // 刷新令牌也过期了，或者登录状态被停用了：改用账号密码重新登录
        }
      }
      await this.login();
      return this.token;
    });
  }

  /** 同一时刻只让一个请求执行 fn，其余的等它的结果（成功或失败都一起拿到）。 */
  private exclusively(fn: () => Promise<string>): Promise<string> {
    if (!this.pending) {
      this.pending = fn().finally(() => {
        this.pending = null;
      });
    }
    return this.pending;
  }

  /** 登录或续期：成功后记住新的一对令牌。 */
  private async openSession(method: "POST", path: string, body: unknown): Promise<void> {
    const res = await this.send<Session>(method, path, body);
    this.ensureOk(res);
    if (!res.data?.accessToken) throw new Error("arkos admin: login failed");
    this.token = res.data.accessToken;
    this.refreshToken = res.data.refreshToken ?? "";
  }

  private async send<T>(method: string, path: string, body?: unknown, token?: string): Promise<AdminResponse<T>> {
    let attempt = 0;
    let delay = this.retryDelayMs;
    for (;;) {
      const sent = await this.sendOnce<T>(method, path, body, token);
      // 管理口回「暂时不可用」：等一等再试，Retry-After 说了等多久就按它说的等。
      if (sent.res.status !== 503 || attempt >= this.maxRetries) return sent.res;
      attempt++;
      await sleep(Math.max(sent.retryAfterMs, delay));
      delay *= 2;
    }
  }

  /** 发一次请求并读完应答；从发出到读完受 timeoutMs 限制。 */
  private async sendOnce<T>(method: string, path: string, body?: unknown, token?: string): Promise<{ res: AdminResponse<T>; retryAfterMs: number }> {
    const headers: Record<string, string> = {};
    if (body !== undefined) headers["Content-Type"] = "application/json";
    if (token) headers["Authorization"] = `Bearer ${token}`;
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(timeoutError(`${method} ${path}`, this.timeoutMs)), this.timeoutMs);
    let res: Response;
    let text: string;
    try {
      res = await fetch(`${this.endpoint}${path}`, {
        method,
        headers,
        body: body !== undefined ? JSON.stringify(body) : undefined,
        signal: controller.signal,
      });
      text = await res.text().catch(() => "");
      if (controller.signal.aborted) throw controller.signal.reason;
    } finally {
      clearTimeout(timer);
    }
    let env: { code?: number; msg?: string; data?: T } | null = null;
    try {
      env = text ? (JSON.parse(text) as { code?: number; msg?: string; data?: T }) : null;
    } catch {
      env = null;
    }
    const msg = typeof env?.msg === "string" && env.msg ? env.msg : text.trim() || res.statusText || "admin call failed";
    const retryAfterSeconds = Number((res.headers.get("Retry-After") ?? "").trim());
    return {
      res: {
        status: res.status,
        code: typeof env?.code === "number" ? env.code : null,
        msg,
        data: (env?.data as T) ?? (undefined as T),
      },
      retryAfterMs: Number.isFinite(retryAfterSeconds) ? Math.min(retryAfterSeconds * 1000, MAX_RETRY_AFTER_MS) : 0,
    };
  }
}

function timeoutError(what: string, ms: number): Error {
  const err = new Error(`arkos admin: ${what}: 超过了 ${ms} 毫秒`);
  err.name = "AbortError";
  return err;
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}
