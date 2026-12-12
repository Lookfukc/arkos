import http from "../index";
import type { Bucket } from "@/types";

const enc = encodeURIComponent;
const one = (name: string) => `/buckets/${enc(name)}`;

const bucketService = {
  /** 自己能看到的桶，带对象数和占用空间。普通用户只拿到被授权的桶 */
  list() {
    return http.get<Bucket[]>("/buckets");
  },
  detail(name: string) {
    return http.get<Bucket>(one(name));
  },
  /** 新建桶。只有超级管理员能建。quotaBytes 是容量配额（字节），0 或不传表示不限 */
  create(name: string, quotaBytes = 0) {
    return http.post<Bucket>("/buckets", { name, quotaBytes });
  },
  /** 改桶的设置：公开读（开了之后任何人不用签名就能读这个桶里的对象）、容量配额（0 = 不限） */
  update(name: string, data: { publicRead?: boolean; quotaBytes?: number }) {
    return http.put<Bucket>(one(name), data);
  },
  /** 删除桶。桶非空时要带 force 才会连里面的对象一起删 */
  remove(name: string, force = false) {
    return http.delete<null>(one(name), force ? { force: "true" } : undefined);
  },
};

export default bucketService;
