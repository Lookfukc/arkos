import type { Grant, Perm } from "@/types";
import { t } from "@/i18n/runtime";

/** 权限选项。文字随当前语言变，所以每次现取 */
export function permOptions(): { value: Perm; label: string }[] {
  return [
    { value: "readonly", label: t("只读") },
    { value: "readwrite", label: t("读写") },
    { value: "admin", label: t("管理") },
  ];
}

const RANK: Record<Perm, number> = { readonly: 1, readwrite: 2, admin: 3 };

export function permLabel(perm: string): string {
  return permOptions().find((p) => p.value === perm)?.label ?? perm;
}

/** 一条授权读出来是什么：全部存储桶，或某个桶的某个前缀 */
export function describeGrant(g: Grant): string {
  const where = g.perm === "admin" || g.bucket === "*" ? t("overview.allBuckets") : g.bucket;
  return `${where}${g.prefix ? ` / ${g.prefix}` : ""} · ${permLabel(g.perm)}`;
}

/**
 * 在 limits 这份授权里，某个桶的某个前缀上最高能到什么权限；null 表示这里不在授权范围内。
 * 判断口径和后端一致：一条授权盖得住，指的是桶对得上（或授权给的是全部桶）、前缀包得住、权限不低于它。
 */
export function maxPermWithin(limits: Grant[] | undefined, bucket: string, prefix: string): Perm | null {
  if (!limits) return "admin";
  let best: Perm | null = null;
  for (const l of limits) {
    if (l.bucket !== "*" && l.bucket !== bucket) continue;
    const p = l.prefix ?? "";
    if (p && !(prefix === p || prefix.startsWith(p))) continue;
    if (!best || RANK[l.perm] > RANK[best]) best = l.perm;
  }
  return best;
}
