/**
 * 字节数 → 人类可读大小：12.3MB / 340KB / 1.2GB / 512B
 * 附件列表展示文件体积用。
 */
export function formatSize(bytes: number): string {
  if (!bytes || bytes < 0) return "0B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  const i = Math.min(
    units.length - 1,
    Math.floor(Math.log(bytes) / Math.log(1024)),
  );
  const val = bytes / Math.pow(1024, i);
  // B 取整数，其余保留 1 位小数并去掉无意义的 .0
  const str = i === 0 ? String(val) : val.toFixed(1).replace(/\.0$/, "");
  return `${str}${units[i]}`;
}
