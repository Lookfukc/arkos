// 前端的权限判断，只用来决定界面画不画某个按钮。真正拦越权的是后端每个接口里的鉴权，
// 这里判断错了最多是多显示一个点了会报 403 的按钮，不会漏数据。
//
// 口径和后端 internal/admin/perm.go 保持一致：按「在哪个桶的哪条路径上做什么」来判，不按整个桶判——
// 授权可能只覆盖桶里的某一段路径（比如 photos/2026/），那在桶的根目录就不该看到上传、删除这些按钮。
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

/** 在某个桶的某个路径上能不能写：上传、新建文件夹、删除、复制或移动到这个位置、发上传链接 */
export function canWriteAt(user: Admin | null | undefined, bucket: string, prefix = ""): boolean {
  const p = permAt(user, bucket, prefix);
  return p === "readwrite" || p === "admin";
}

/** 这个路径能不能读：列目录、下载、预览、发浏览或下载链接 */
export function canReadAt(user: Admin | null | undefined, bucket: string, prefix = ""): boolean {
  return permAt(user, bucket, prefix) !== null;
}

/**
 * 这个桶里能写的位置（授权前缀），空字符串表示整个桶；被更外层的前缀包住的不再单独列。
 * 用来告诉只读目录里的人「你能写的位置在哪」，也给复制弹窗挑目标桶
 */
export function writablePrefixes(user: Admin | null | undefined, bucket: string): string[] {
  if (isSuperAdmin(user)) return [""];
  const all = effectiveGrants(user)
    .filter((g) => (g.bucket === "*" || g.bucket === bucket) && g.perm !== "readonly")
    .map((g) => g.prefix ?? "");
  return all.filter((p, i) => all.findIndex((q) => p === q || p.startsWith(q)) === i).sort();
}

/** 这个桶里有没有任何一段路径是能写的 */
export function canWriteBucket(user: Admin | null | undefined, bucket: string): boolean {
  return writablePrefixes(user, bucket).length > 0;
}

/** 有没有任何能写的地方。「复制」要把文件写进另一个位置，一处能写的都没有就不给这个按钮 */
export function canWriteAnywhere(user: Admin | null | undefined): boolean {
  if (isSuperAdmin(user)) return true;
  return effectiveGrants(user).some((g) => g.perm !== "readonly");
}

/** 能不能新建密钥。密钥的授权不能超出自己的，一条授权都没有的人签出来的密钥什么都做不了 */
export function canCreateKey(user: Admin | null | undefined): boolean {
  return isSuperAdmin(user) || effectiveGrants(user).length > 0;
}

// ===== 用户组的界面限制 =====
// 授权决定「能不能」，界面限制决定「给不给」：超级管理员在用户组里勾掉哪项操作，组内成员就算有读写授权，
// 控制台里也看不到对应的按钮。限制只在用户组上配，按所属各组取并集（口径同后端 internal/admin/restrict.go）。

/** 能在用户组里关掉的控制台操作 */
export type Restriction = "upload" | "mkdir" | "delete" | "share" | "upload_link" | "copy";

/** 全部限制项，固定顺序 */
export const RESTRICTIONS: Restriction[] = ["upload", "mkdir", "delete", "share", "upload_link", "copy"];

/** 这项操作有没有被用户组关掉。超级管理员不在用户组里，不受限制 */
export function restricted(user: Admin | null | undefined, op: Restriction): boolean {
  return !isSuperAdmin(user) && (user?.restrictions ?? []).includes(op);
}

/** 当前用户被关掉的操作，按固定顺序排好；用来画「用户组限制」提示 */
export function restrictionsOf(user: Admin | null | undefined): Restriction[] {
  const rs = user?.restrictions ?? [];
  return RESTRICTIONS.filter((r) => rs.includes(r));
}

/** 限制项的名字。文字随当前语言变，所以是函数 */
export function restrictionLabel(op: Restriction): string {
  switch (op) {
    case "upload":
      return t("上传文件");
    case "mkdir":
      return t("新建文件夹");
    case "delete":
      return t("删除文件");
    case "share":
      return t("分享链接");
    case "upload_link":
      return t("上传链接");
    case "copy":
      return t("复制和移动");
  }
}

/** 限制项在用户组编辑框里的一句话说明：关掉的是哪些按钮 */
export function restrictionDesc(op: Restriction): string {
  switch (op) {
    case "upload":
      return t("上传文件、上传文件夹、拖拽上传");
    case "mkdir":
      return t("在能写的目录里建文件夹");
    case "delete":
      return t("删除文件和文件夹");
    case "share":
      return t("公开直链、浏览链接、下载链接");
    case "upload_link":
      return t("谁拿到都能覆盖这个文件的链接");
    case "copy":
      return t("复制到别的位置；移动要同时能删除");
  }
}
