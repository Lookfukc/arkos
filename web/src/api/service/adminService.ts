import http from "../index";
import type { Admin } from "@/types";

const one = (id: number) => `/admins/${id}`;

export interface AdminPayload {
  userName: string;
  password: string;
  nickName: string;
  realName: string;
}

const adminService = {
  list() {
    return http.get<Admin[]>("/admins");
  },
  /** 新建管理员。首次登录必须改密码 */
  create(payload: AdminPayload) {
    return http.post<Admin>("/admins", payload);
  },
  update(id: number, payload: { nickName?: string; realName?: string; status?: number }) {
    return http.put<Admin>(one(id), payload);
  },
  /** 重置密码。对方下次登录必须改密码 */
  resetPassword(id: number, password: string) {
    return http.put<Admin>(`${one(id)}/password`, { password });
  },
  remove(id: number) {
    return http.delete<null>(one(id));
  },
};

export default adminService;
