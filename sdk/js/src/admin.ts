export interface Grant {
  bucket: string;
  prefix?: string;
  perm: "readonly" | "readwrite" | "admin";
}

export interface CreateKeyRequest {
  name: string;
  grants: Grant[];
  /** 0 或省略表示永不过期 */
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
}

/**
 * arkos 管理口客户端，用于以代码方式建桶与创建访问密钥。
 * 数据口（:9000）不暴露管理接口，因此管理操作必须走管理口（默认 :9001）。
 */
export class ArkosAdminClient {
  private readonly endpoint: string;
  private readonly username: string;
  private readonly password: string;
  private token = "";

  constructor(opts: ArkosAdminOptions) {
    const raw = opts.endpoint.includes("://") ? opts.endpoint : `http://${opts.endpoint}`;
    this.endpoint = raw.replace(/\/+$/, "");
    this.username = opts.username;
    this.password = opts.password;
  }

  async login(): Promise<void> {
    const data = await this.call<{ accessToken: string }>(
      "POST",
      "/api/v1/auth/login",
      { username: this.username, password: this.password },
      false,
    );
    this.token = data.accessToken;
  }

  async createBucket(name: string, publicRead = false, quotaBytes = 0): Promise<void> {
    await this.call("POST", "/api/v1/buckets", { name, publicRead, quotaBytes }, true);
  }

  /**
   * 存储桶是否存在。
   * 只有服务端明确回答「没有这个桶」时返回 false；连不上、登录失败、没有权限等其它情况都会抛出异常。
   */
  async bucketExists(name: string): Promise<boolean> {
    if (!this.token) {
      await this.login();
    }
    const res = await fetch(`${this.endpoint}/api/v1/buckets/${encodeURIComponent(name)}`, {
      headers: { Authorization: `Bearer ${this.token}` },
    });
    if (res.status === 404) return false;
    const env = (await res.json().catch(() => null)) as { code: number; msg: string } | null;
    if (!res.ok || !env || env.code !== 200) {
      throw new Error(`arkos admin: HTTP ${res.status}: ${env?.msg || res.statusText}`);
    }
    return true;
  }

  async createKey(req: CreateKeyRequest): Promise<CreatedKey> {
    const { expiresDays, ...rest } = req;
    // 有效期换算成绝对的过期时间（ISO 8601，UTC）传给服务端。
    const body =
      expiresDays && expiresDays > 0
        ? { ...rest, expiresAt: new Date(Date.now() + expiresDays * 86_400_000).toISOString() }
        : rest;
    return this.call<CreatedKey>("POST", "/api/v1/keys", body, true);
  }

  async deleteKey(accessKey: string): Promise<void> {
    await this.call("DELETE", `/api/v1/keys/${encodeURIComponent(accessKey)}`, undefined, true);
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

  private async call<T = unknown>(method: string, path: string, body?: unknown, needAuth = true): Promise<T> {
    if (needAuth && !this.token) {
      await this.login();
    }
    const headers: Record<string, string> = {};
    if (body !== undefined) headers["Content-Type"] = "application/json";
    if (needAuth) headers["Authorization"] = `Bearer ${this.token}`;
    const res = await fetch(`${this.endpoint}${path}`, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
    const env = (await res.json().catch(() => null)) as { code: number; msg: string; data: T } | null;
    if (!res.ok || !env || env.code !== 200) {
      throw new Error(`arkos admin: HTTP ${res.status}: ${env?.msg || res.statusText}`);
    }
    return env.data;
  }
}
