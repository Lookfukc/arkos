import http from "../index";
import type { AccessKey, Grant } from "@/types";

const enc = encodeURIComponent;
const one = (accessKey: string) => `/keys/${enc(accessKey)}`;

export interface KeyPayload {
  name: string;
  grants: Grant[];
  /** 不传表示永不过期 */
  expiresAt?: string;
}

const keyService = {
  /** 全部密钥（不含私钥） */
  list() {
    return http.get<AccessKey[]>("/keys");
  },
  /** 创建。只有这一次的响应里带 secretKey */
  create(payload: KeyPayload) {
    return http.post<AccessKey>("/keys", payload);
  },
  /** 修改。没传的字段保持原样；expiresAt 是整体替换，不传就变回永不过期 */
  update(accessKey: string, payload: Partial<KeyPayload> & { enabled?: boolean }) {
    return http.put<AccessKey>(one(accessKey), payload);
  },
  remove(accessKey: string) {
    return http.delete<null>(one(accessKey));
  },
};

export default keyService;
