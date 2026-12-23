import type { ArkosAdminClient } from "./admin.js";
import type { ArkosClient } from "./index.js";

/** 启动时要检查哪个存储桶、不存在时怎么办。 */
export interface StartupBucketOptions {
  /** 存储桶名称。没有配置时不做任何事。 */
  bucket?: string;
  /** 桶不存在时是否自动创建，默认 false（只检查）。 */
  autoCreate?: boolean;
  /** 自动创建的桶是否公开读，默认 false（私有）。设为 true 必须同时提供管理口客户端。 */
  publicRead?: boolean;
}

/** 用来检查和创建存储桶的客户端。配置了管理口客户端时优先走管理口，否则用访问密钥走数据口。 */
export interface StartupBucketClients {
  client?: ArkosClient;
  admin?: ArkosAdminClient;
}

export type StartupBucketLog = (level: "info" | "warn", message: string) => void;

/** 启动时一次检查或者创建最多等多久。 */
const STEP_TIMEOUT_MS = 10_000;

async function withTimeout<T>(work: Promise<T>, what: string): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      work,
      new Promise<never>((_, reject) => {
        timer = setTimeout(() => reject(new Error(`${what}超时（${STEP_TIMEOUT_MS / 1000} 秒）`)), STEP_TIMEOUT_MS);
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

/**
 * 应用启动时检查配置的存储桶。
 *
 * autoCreate 为 false（默认）：检查一次，桶不存在或者检查不了都只报告一条警告，不影响启动。
 *
 * autoCreate 为 true：桶不存在就创建；创建失败会抛出异常（除了失败原因是「别的实例已经建好了」），
 * 调用方不捕获这个异常，应用就会启动失败。配了管理口客户端时可以创建公开读的桶；只用访问密钥时，
 * 密钥需要有「管理」权限，建出来的桶是私有的。
 *
 * 每一步最多等 10 秒，超时按失败处理。
 *
 * @param opts    桶名、是否自动创建、是否公开读
 * @param clients 数据口客户端 / 管理口客户端，至少给一个
 * @param log     用来输出提示信息；不传则不输出
 */
export async function prepareBucket(
  opts: StartupBucketOptions,
  clients: StartupBucketClients,
  log?: StartupBucketLog,
): Promise<void> {
  const bucket = (opts.bucket ?? "").trim();
  const autoCreate = opts.autoCreate ?? false;
  const publicRead = opts.publicRead ?? false;
  const info = (message: string) => log?.("info", message);
  const warn = (message: string) => log?.("warn", message);

  if (!bucket) {
    if (autoCreate) {
      throw new Error("arkos: autoCreateBucket 已开启，但没有配置 bucketName");
    }
    return;
  }
  if (!clients.admin && !clients.client) {
    if (autoCreate) {
      throw new Error("arkos: autoCreateBucket 已开启，但没有可用的客户端。请配置 endpoint、accessKey、secretKey");
    }
    warn(`arkos: 配置了存储桶 ${bucket}，但没有配置 endpoint、accessKey、secretKey，启动时跳过存储桶检查`);
    return;
  }

  const exists = (): Promise<boolean> =>
    clients.admin ? clients.admin.bucketExists(bucket) : (clients.client as ArkosClient).bucketExists(bucket);

  if (!autoCreate) {
    try {
      if (!(await withTimeout(exists(), "检查存储桶"))) {
        warn(`arkos: 配置的存储桶 ${bucket} 不存在。autoCreateBucket 没有开启，启动时不会创建它`);
      }
    } catch (err) {
      warn(`arkos: 启动时检查存储桶 ${bucket} 没有成功，跳过检查: ${reason(err)}`);
    }
    return;
  }

  if (publicRead && !clients.admin) {
    throw new Error(
      "arkos: bucketPublicRead 需要通过管理口设置。请配置 admin（endpoint、username、password），或者把 bucketPublicRead 设为 false",
    );
  }

  try {
    const present = await withTimeout(exists(), "检查存储桶");
    if (present) {
      info(`arkos: 存储桶 ${bucket} 已存在`);
      return;
    }
    const create = clients.admin
      ? clients.admin.createBucket(bucket, publicRead, 0)
      : (clients.client as ArkosClient).createBucket(bucket);
    await withTimeout(create, "创建存储桶");
    info(`arkos: 已创建存储桶 ${bucket}（${publicRead ? "公开读" : "私有"}）`);
  } catch (err) {
    // 同时启动的几个进程可能已经有一个把桶建好了：创建因为「已存在」之类的原因失败时再看一眼，已经有了就算成功。
    // 超时、连不上、没有权限这些原因再看也是一样的结果，就不重复等了。
    let createdElsewhere = false;
    if (hint(reason(err)) === "") {
      try {
        createdElsewhere = await withTimeout(exists(), "检查存储桶");
      } catch {
        // 检查不了就按创建失败处理
      }
    }
    if (createdElsewhere) {
      info(`arkos: 存储桶 ${bucket} 已存在`);
      return;
    }
    const message = reason(err);
    throw new Error(`arkos: 自动创建存储桶 ${bucket} 失败: ${message}${hint(message)}`);
  }
}

function reason(err: unknown): string {
  if (!(err instanceof Error)) {
    return String(err);
  }
  // fetch 连不上时只有 cause 里才有原因（例如 connect ECONNREFUSED 127.0.0.1:19199）。
  const cause = err.cause instanceof Error ? `（${err.cause.message}）` : "";
  return err.message + cause;
}

function hint(message: string): string {
  if (message.includes("HTTP 403")) {
    return "。访问密钥需要有「管理」权限才能检查和创建存储桶；或者配置 admin 改走管理口";
  }
  if (message.includes("HTTP 401")) {
    return "。管理口的用户名或密码不对，请检查 admin.username、admin.password";
  }
  if (/超时|Connection refused|Failed to connect|connect timed out|ECONNREFUSED|ECONNRESET|EHOSTUNREACH|ENOTFOUND|fetch failed/i.test(message)) {
    return "。请确认地址是否正确、arkos 是否已经启动";
  }
  return "";
}
