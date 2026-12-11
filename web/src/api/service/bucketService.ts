import http from "../index";
import type { Bucket } from "@/types";

const enc = encodeURIComponent;
const one = (name: string) => `/buckets/${enc(name)}`;

const bucketService = {
  /** 全部桶，带对象数和占用空间 */
  list() {
    return http.get<Bucket[]>("/buckets");
  },
  detail(name: string) {
    return http.get<Bucket>(one(name));
  },
  create(name: string) {
    return http.post<Bucket>("/buckets", { name });
  },
  /** 改公开读：开了之后任何人不用签名就能读这个桶里的对象 */
  update(name: string, data: { publicRead: boolean }) {
    return http.put<Bucket>(one(name), data);
  },
  /** 删除桶。桶非空时要带 force 才会连里面的对象一起删 */
  remove(name: string, force = false) {
    return http.delete<null>(one(name), force ? { force: "true" } : undefined);
  },
};

export default bucketService;
