import http from "../index";
import type { Admin, AuthResult } from "@/types";

const authApi = "/auth";

const authService = {
  /** 登录。账号或密码不对时接口回 401，msg 里是原因 */
  login(payload: { username: string; password: string }) {
    return http.post<AuthResult>(`${authApi}/login`, payload);
  },
  /** 用刷新令牌换一对新令牌。请求层自己调用，外面不用管 */
  refresh(payload: { refreshToken: string }, silent = false) {
    return http.post<AuthResult>(`${authApi}/refresh`, payload, { _silent: silent });
  },
  logout() {
    return http.post<null>(`${authApi}/logout`, undefined, { _silent: true });
  },
  /** 让所有设备上的登录全部失效（含当前这次） */
  logoutAll() {
    return http.post<null>(`${authApi}/logout-all`);
  },
  profile() {
    return http.get<Admin>(`${authApi}/profile`);
  },
  updateProfile(payload: { nickName: string; realName: string; avatar: string }) {
    return http.put<Admin>(`${authApi}/profile`, payload);
  },
  /** 改密码。成功后服务端发还一套新的会话：当前登录继续可用，别处的登录全部作废 */
  changePassword(payload: { oldPassword: string; newPassword: string }) {
    return http.put<AuthResult>(`${authApi}/password`, payload);
  },
};

export default authService;
