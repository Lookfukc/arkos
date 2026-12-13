import dayjs from "dayjs";
import { t } from "@/i18n/runtime";

// 后端时间是 RFC3339（UTC，可能带 9 位小数秒）。浏览器对超过 3 位的小数秒解析不一致，先裁到毫秒。
export function parseTime(s?: string | null): dayjs.Dayjs | null {
  if (!s) return null;
  const d = dayjs(s.replace(/(\.\d{3})\d+/, "$1"));
  return d.isValid() ? d : null;
}

/** 把 RFC3339 时间转成本地时间显示；空值或解析不了显示 "-" */
export function formatTime(s?: string | null, pattern = "YYYY-MM-DD HH:mm:ss"): string {
  const d = parseTime(s);
  return d ? d.format(pattern) : "-";
}

/** 运行时长：中文 3天2小时5分，英文 3d 2h 5m */
export function formatUptime(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  const parts: string[] = [];
  if (d) parts.push(t("time.uptimeDay", { d }));
  if (h || d) parts.push(t("time.uptimeHour", { h }));
  parts.push(t("time.uptimeMinute", { m }));
  return parts.join(t("time.uptimeSep"));
}
