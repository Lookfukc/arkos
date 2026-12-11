// 管理接口（/api/v1）用到的数据类型。字段名与后端 internal/admin、internal/store 的 JSON 一一对应。

/** 统一响应体：code 为 200 表示成功，失败时 code 与 HTTP 状态码相同，原因在 msg。 */
export interface Result<T = unknown> {
  code: number;
  data: T;
  msg: string;
  details?: unknown;
}

export type ResultData<T = unknown> = Result<T>;

/** 分页响应 */
export interface PageData<T> {
  total: number;
  pages: number;
  rows: T[];
}

export interface ReqPage {
  page?: number;
  pageSize?: number;
}

/** 管理员（控制台登录账号，只有一种身份，不细分权限） */
export interface Admin {
  id: number;
  userName: string;
  nickName: string;
  realName: string;
  avatar: string;
  /** 1 启用，0 停用 */
  status: number;
  /** 为 true 时必须先改密码，其余接口一律不放行 */
  mustChangePwd: boolean;
  createTime: string;
  lastLoginTime: string | null;
}

/** 登录或刷新成功后拿到的一次会话 */
export interface AuthResult {
  accessToken: string;
  refreshToken: string;
  tokenType: string;
  /** 访问令牌有效期（秒） */
  expiresIn: number;
  mustChangePwd: boolean;
  profile: Admin;
}

export interface Overview {
  version: string;
  region: string;
  bucketCount: number;
  objectCount: number;
  usedBytes: number;
  capacityBytes: number;
  freeBytes: number;
  accessKeys: number;
  admins: number;
  startedAt: string;
  /** 已运行秒数 */
  uptime: number;
  /** S3 数据口的对外地址（ARKOS_PUBLIC_URL），没配时为空串 */
  s3Endpoint: string;
}

export interface Bucket {
  name: string;
  publicRead: boolean;
  createTime: string;
  objects: number;
  size: number;
}

export interface StoreObject {
  bucket: string;
  key: string;
  size: number;
  etag: string;
  contentType: string;
  lastModified: string;
  meta?: Record<string, string>;
}

/** 一页对象列表：prefixes 是子目录（带结尾的 /），objects 是当前目录下的文件 */
export interface ObjectPage {
  objects: StoreObject[];
  prefixes: string[];
  truncated: boolean;
  nextToken: string;
}

export type Perm = "readonly" | "readwrite" | "admin";

/** 一条授权：某个桶（"*" 表示全部桶）的某个前缀下给什么权限 */
export interface Grant {
  bucket: string;
  prefix: string;
  perm: Perm;
}

/** 访问密钥：程序访问 S3 接口用。secretKey 只在创建时的响应里出现一次 */
export interface AccessKey {
  accessKey: string;
  secretKey?: string;
  name: string;
  grants: Grant[];
  enabled: boolean;
  /** null 表示永不过期 */
  expiresAt: string | null;
  createdBy: string;
  createTime: string;
  lastUsedTime: string | null;
}

export interface LoginLog {
  id: number;
  adminId: number;
  userName: string;
  ip: string;
  browser: string;
  platform: string;
  /** 1 成功，0 失败 */
  status: number;
  errorMsg: string;
  createTime: string;
}

export interface OpLog {
  id: number;
  adminId: number;
  userName: string;
  action: string;
  target: string;
  detail: string;
  ip: string;
  createTime: string;
}

export interface Part {
  uploadId: string;
  partNumber: number;
  size: number;
  etag: string;
  lastModified: string;
}

/** 一次进行中的分片上传及其已传完的分片 */
export interface UploadState {
  upload: {
    id: string;
    bucket: string;
    key: string;
    contentType: string;
    initiated: string;
  };
  parts: Part[];
}

export interface PresignResult {
  url: string;
  expiresAt: string;
  expiresIn: number;
}
