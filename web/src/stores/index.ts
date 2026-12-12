// 登录态。只存一次会话（访问令牌、刷新令牌、当前用户）。角色（超级管理员/普通用户）跟着用户信息走，
// 权限只认后端：页面上按用户信息隐藏入口只是为了让界面清爽，每个接口自己都会再判一次。
import { create } from "zustand";
import { createJSONStorage, persist } from "zustand/middleware";
import type { Admin, AuthResult } from "@/types";

const STORAGE_KEY = "arkos-auth";

interface AuthState {
  accessToken: string | null;
  refreshToken: string | null;
  tokenType: string;
  user: Admin | null;
  setSession: (auth: AuthResult) => void;
  setUser: (user: Admin) => void;
  setLogout: () => void;
}

export const useAuthStore = create<AuthState>()(
  persist(
    (set) => ({
      accessToken: null,
      refreshToken: null,
      tokenType: "Bearer",
      user: null,
      setSession: (auth) =>
        set({
          accessToken: auth.accessToken,
          refreshToken: auth.refreshToken,
          tokenType: auth.tokenType || "Bearer",
          user: auth.profile,
        }),
      setUser: (user) => set({ user }),
      setLogout: () => set({ accessToken: null, refreshToken: null, user: null }),
    }),
    // 存 sessionStorage：一个标签页一次登录，关掉标签页登录态即清
    { name: STORAGE_KEY, storage: createJSONStorage(() => sessionStorage) },
  ),
);
