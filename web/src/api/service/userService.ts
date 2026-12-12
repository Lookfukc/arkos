import http from "../index";
import type { Admin, Grant, Role } from "@/types";

const one = (id: number) => `/users/${id}`;

export interface UserPayload {
  userName: string;
  password: string;
  nickName: string;
  realName: string;
  /** 不传按普通用户创建 */
  role?: Role;
  /** 普通用户的直接授权；超级管理员不需要 */
  grants?: Grant[];
}

export interface UserUpdate {
  nickName?: string;
  realName?: string;
  status?: number;
  role?: Role;
  /** 给了就整体替换这个用户的直接授权 */
  grants?: Grant[];
}

const userService = {
  /** 全部用户（带所属用户组）。只有超级管理员能调 */
  list() {
    return http.get<Admin[]>("/users");
  },
  /** 新建用户。首次登录必须改密码 */
  create(payload: UserPayload) {
    return http.post<Admin>("/users", payload);
  },
  update(id: number, payload: UserUpdate) {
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

export default userService;
