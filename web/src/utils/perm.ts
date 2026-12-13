// 前端的权限判断，只用来决定界面画不画某个按钮。真正拦越权的是后端每个接口里的鉴权，
// 这里判断错了最多是多显示一个点了会报 403 的按钮，不会漏数据。
import type { Admin, Grant, Perm } from "@/types";
import { t } from "@/i18n/runtime";

const RANK: Record<Perm, number> = { readonly: 1, readwrite: 2, admin: 3 };

/** 角色显示名。文字随当前语言变，所以是函数而不是常量表 */
export function roleLabel(role?: string): string {
  if (role === "super_admin") return t("超级管理员");
  if (role === "user") return t("普通用户");
  return role ?? "";
}

/** 改造前的老账号没有 role 字段，按超级管理员处理（与后端一致） */
export function isSuperAdmin(user: Admin | null | undefined): boolean {
  return !user || !user.role || user.role === "super_admin";
}

/** 用户最终生效的授权：直接授权加上所属用户组的 */
export function effectiveGrants(user: Admin | null | undefined): Grant[] {
  return user?.effectiveGrants ?? user?.grants ?? [];
}

/** 能不能改桶的设置、删除桶、设配额。只有超级管理员可以 */
export function canManageBucket(user: Admin | null | undefined): boolean {
  return isSuperAdmin(user);
}

/** 在某个桶的某个路径上能拿到的最高权限；null 表示连看都不能看 */
export function permAt(user: Admin | null | undefined, bucket: string, prefix = ""): Perm | null {
  if (isSuperAdmin(user)) return "admin";
  let best: Perm | null = null;
  for (const g of effectiveGrants(user)) {
    if (g.bucket !== "*" && g.bucket !== bucket) continue;
    if (g.perm === "admin") return "admin";
    // 授权的前缀必须包住要访问的路径
    const p = g.prefix ?? "";
    if (p && !(prefix === p || prefix.startsWith(p))) continue;
    if (!best || RANK[g.perm] > RANK[best]) best = g.perm;
  }
  return best;
}

/** 这个桶里有没有任何一段路径是能写的 */
export function canWriteBucket(user: Admin | null | undefined, bucket: string): boolean {
  if (isSuperAdmin(user)) return true;
  return effectiveGrants(user).some((g) => (g.bucket === "*" || g.bucket === bucket) && g.perm !== "readonly");
}
