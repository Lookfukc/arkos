// 登录态。只存一次会话（访问令牌、刷新令牌、当前管理员），不存角色和权限：控制台只有管理员一种身份。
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
