import http from "../index";
import type { ObjectPage, Part, PresignResult, StoreObject, UploadState } from "@/types";

const enc = encodeURIComponent;
// 桶名里的 / . 等字符按路径参数转义后拼进地址
const base = (bucket: string) => `/buckets/${enc(bucket)}/objects`;

export interface ObjectListParams {
  prefix?: string;
  /** 目录分隔符，传 "/" 按目录分组；传空串一次列出前缀下的全部对象 */
  delimiter?: string;
  limit?: number;
  token?: string;
}

const objectService = {
  list(bucket: string, params: ObjectListParams) {
    return http.get<ObjectPage>(base(bucket), params);
  },

  /** 删一个对象；key 以 / 结尾表示连这个目录下的内容一起删 */
  remove(bucket: string, key: string) {
    return http.delete<{ deleted: number }>(base(bucket), { key });
  },

  /** 批量删除。recursive 为 true 时目录连内容一起删 */
  removeMany(bucket: string, keys: string[], recursive = true) {
    return http.post<{ deleted: number }>(`${base(bucket)}/delete`, { keys, recursive });
  },

  createFolder(bucket: string, prefix: string) {
    return http.post<StoreObject>(`${base(bucket)}/folder`, { prefix });
  },

  /** 复制对象。targetBucket 不填表示复制到同一个桶 */
  copy(bucket: string, data: { sourceKey: string; targetBucket: string; targetKey: string }) {
    return http.post<StoreObject>(`${base(bucket)}/copy`, data);
  },

  /** 生成预签名链接：拿到链接的人不用登录，在有效期内可以浏览（GET+inline）、下载（GET+attachment）或上传（PUT）这个对象 */
  presign(bucket: string, key: string, method: "GET" | "PUT", expiresIn?: number, disposition?: "inline" | "attachment") {
    return http.post<PresignResult>(`${base(bucket)}/presign`, { key, method, expiresIn, disposition });
  },

  /** 申请一张下载票（60 秒有效），浏览器凭票直接访问 downloadURL，不用带登录态 */
  ticket(bucket: string, key: string) {
    return http.post<{ ticket: string; expiresIn: number }>(`${base(bucket)}/ticket`, { key }, { _silent: true });
  },

  /** 浏览器可直接打开的下载地址。inline 为 true 时图片、PDF 这类会直接在页面里显示而不是下载 */
  downloadURL(bucket: string, key: string, ticket: string, inline = false) {
    const qs = new URLSearchParams({ key, ticket });
    if (inline) qs.set("disposition", "inline");
    return `/api/v1${base(bucket)}/download?${qs.toString()}`;
  },

  /** 小文件整体上传（multipart 表单）。key 不传就用文件名 */
  upload(bucket: string, formData: FormData, onProgress?: (sent: number) => void) {
    return http.upload<StoreObject>(`${base(bucket)}/upload`, formData, onProgress);
  },

  // ===== 大文件分片上传：init → 逐片 put → complete；中途断了可以拿 uploadId 接着传 =====

  initUpload(bucket: string, key: string, contentType: string) {
    return http.post<{ uploadId: string }>(`${base(bucket)}/uploads`, { key, contentType }, { _silent: true });
  },

  uploadPart(bucket: string, uploadId: string, partNumber: number, blob: Blob, onProgress?: (sent: number) => void) {
    return http.putBlob<Part>(`${base(bucket)}/uploads/${enc(uploadId)}/parts/${partNumber}`, blob, onProgress);
  },

  /** 查一次上传已经传完的分片，用来续传 */
  uploadState(bucket: string, uploadId: string) {
    return http.get<UploadState>(`${base(bucket)}/uploads/${enc(uploadId)}`, undefined, { _silent: true });
  },

  completeUpload(bucket: string, uploadId: string, parts: { partNumber: number; etag: string }[]) {
    return http.post<StoreObject>(`${base(bucket)}/uploads/${enc(uploadId)}/complete`, { parts }, { _silent: true });
  },

  abortUpload(bucket: string, uploadId: string) {
    return http.delete<null>(`${base(bucket)}/uploads/${enc(uploadId)}`, undefined, { _silent: true });
  },
};

export default objectService;
