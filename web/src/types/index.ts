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

export type Role = "super_admin" | "user";

/** 控制台登录账号。超级管理员能做任何事；普通用户只能看到被授权的存储桶和路径 */
export interface Admin {
  id: number;
  userName: string;
  /** 1 启用，0 停用 */
  status: number;
  /** 为 true 时必须先改密码，其余接口一律不放行 */
  mustChangePwd: boolean;
  /** 改造前的老账号没有这个字段，按超级管理员处理 */
  role?: Role;
  /** 普通用户的直接授权；超级管理员恒为空 */
  grants: Grant[];
  /** 最终生效的权限（直接授权 + 所属用户组的授权）。只有登录、刷新、个人资料的响应里带 */
  effectiveGrants?: Grant[];
  /** 所属用户组关掉的控制台操作（各组取并集），对应的按钮不显示。和 effectiveGrants 一样只在登录、刷新、个人资料的响应里带 */
  restrictions?: Restriction[];
  /** 所属用户组的名字。只有用户列表的响应里带 */
  groupNames?: string[];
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

export interface TrafficPoint {
  label: string;
  ingressBytes: number;
  egressBytes: number;
  requests: number;
}

export interface BucketDistItem {
  name: string;
  objects: number;
  size: number;
  /** true 表示只统计了当前用户有权查看的那部分（他只有桶里某几条路径的权限） */
  partial?: boolean;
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
  /** 全站用户数、用户组数，普通用户响应中为 0 */
  users: number;
  groups: number;
  startedAt: string;
  /** 已运行秒数 */
  uptime: number;
  /** S3 数据口对外地址（ARKOS_PUBLIC_URL），未配置时为空 */
  s3Endpoint: string;
  todayIngress: number;
  todayEgress: number;
  todayRequests: number;
  trafficSeries: TrafficPoint[];
  bucketDist: BucketDistItem[];
}

export interface Bucket {
  name: string;
  publicRead: boolean;
  /** 容量配额（字节）。0 表示不限 */
  quotaBytes: number;
  createTime: string;
  objects: number;
  size: number;
  /** true 表示 objects、size 只统计了当前用户有权查看的那部分，不是整个桶的数字 */
  partial?: boolean;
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

/** 用户组能关掉的控制台操作：勾了哪项，组内成员就看不到对应的按钮 */
export type Restriction = "upload" | "mkdir" | "delete" | "share" | "upload_link" | "copy";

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
  /** 属主的用户编号。改造前发的密钥是 0，只有超级管理员看得到 */
  ownerId: number;
  createTime: string;
  lastUsedTime: string | null;
}

/** 用户组：一组人共享同一份授权。加进组的人自动得到组的权限 */
export interface UserGroup {
  id: number;
  name: string;
  description: string;
  grants: Grant[];
  memberIds: number[];
  /** 关掉的控制台操作。老版本服务端的数据里没有这个字段，按没有限制处理 */
  restrictions?: Restriction[];
  createTime: string;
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
