import * as XLSX from "xlsx";
import type { Report } from "@/api/service/reportService";
import { formatSize } from "@/utils/formatSize";

type Text = (key: string, params?: Record<string, unknown>) => string;

/** 一张准备排进长图的图：标题加 data URL */
export interface ChartImage {
  title: string;
  url: string;
}

/** 让浏览器把 blob 存成文件 */
export function saveBlob(blob: Blob, name: string): void {
  const a = document.createElement("a");
  a.href = URL.createObjectURL(blob);
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  // 等浏览器把下载发出去再收回地址
  window.setTimeout(() => URL.revokeObjectURL(a.href), 3000);
}

const FONT = '"PingFang SC", "Microsoft YaHei", "Helvetica Neue", Arial, system-ui, sans-serif';

/**
 * 把几张图排成一张长图：顶上是标题和几行合计，下面按顺序排每张图，宽度统一。
 * 图是按 pixelRatio 2 导出的，所以整张长图也按 2 画，文字才一样清楚。
 */
export async function composeReportImage(
  head: { title: string; lines: string[] },
  charts: ChartImage[],
  colors: { bg: string; text: string; sub: string },
): Promise<Blob> {
  const scale = 2;
  const width = 1120;
  const pad = 40;
  const inner = width - pad * 2;
  const titleGap = 48;
  const footGap = 28;

  const images = await Promise.all(
    charts.map(
      (c) =>
        new Promise<ChartImage & { img: HTMLImageElement; height: number }>((resolve, reject) => {
          const img = new Image();
          img.onload = () => resolve({ ...c, img, height: Math.round((img.height / img.width) * inner) });
          img.onerror = () => reject(new Error("image decode failed"));
          img.src = c.url;
        }),
    ),
  );

  const headHeight = titleGap + 30 + head.lines.length * 28 + 28;
  let y = headHeight;
  for (const it of images) y += titleGap + it.height + footGap;
  const height = y + pad - footGap;

  const canvas = document.createElement("canvas");
  canvas.width = width * scale;
  canvas.height = height * scale;
  const ctx = canvas.getContext("2d");
  if (!ctx) throw new Error("canvas 2d context is unavailable");
  ctx.scale(scale, scale);
  ctx.fillStyle = colors.bg;
  ctx.fillRect(0, 0, width, height);

  ctx.textBaseline = "alphabetic";
  ctx.fillStyle = colors.text;
  ctx.font = `600 26px ${FONT}`;
  ctx.fillText(head.title, pad, 52);
  ctx.font = `15px ${FONT}`;
  ctx.fillStyle = colors.sub;
  head.lines.forEach((line, i) => ctx.fillText(line, pad, 52 + 34 + i * 28));

  y = headHeight;
  for (const it of images) {
    ctx.fillStyle = colors.text;
    ctx.font = `600 17px ${FONT}`;
    ctx.fillText(it.title, pad, y + 22);
    ctx.drawImage(it.img, pad, y + titleGap, inner, it.height);
    y += titleGap + it.height + footGap;
  }

  return new Promise<Blob>((resolve, reject) => {
    canvas.toBlob((blob) => (blob ? resolve(blob) : reject(new Error("canvas export failed"))), "image/png");
  });
}

type Cell = string | number;

function sheet(rows: Cell[][], widths: number[]): XLSX.WorkSheet {
  const ws = XLSX.utils.aoa_to_sheet(rows);
  ws["!cols"] = widths.map((wch) => ({ wch }));
  return ws;
}

/** 字节数两列并排：一列原样（拿去算），一列带单位（给人看） */
const bytesPair = (n: number): Cell[] => [n, formatSize(n)];

/** 趋势那张表：每一格时间的上传、下载和请求数 */
export function trendSheet(r: Report, t: Text): XLSX.WorkSheet {
  return sheet(
    [
      [t("reports.time"), t("reports.ingressBytes"), t("reports.uploadTraffic"), t("reports.egressBytes"), t("reports.downloadTraffic"), t("reports.requests")],
      ...r.series.map((p): Cell[] => [p.label, ...bytesPair(p.ingressBytes), ...bytesPair(p.egressBytes), p.requests]),
    ],
    [16, 18, 16, 18, 16, 12],
  );
}

/** 各存储桶那张表：这段时间的流量，和它现在的对象数、占用 */
export function bucketSheet(r: Report, t: Text): XLSX.WorkSheet {
  return sheet(
    [
      [t("nav.buckets"), t("reports.requests"), t("reports.ingressBytes"), t("reports.uploadTraffic"), t("reports.egressBytes"), t("reports.downloadTraffic"), t("overview.objectCount"), t("reports.sizeBytes"), t("reports.size")],
      ...r.buckets.map((b): Cell[] => [
        b.name + (b.partial ? ` (${t("只统计你有权限查看的部分")})` : ""),
        b.requests,
        ...bytesPair(b.ingressBytes),
        ...bytesPair(b.egressBytes),
        b.objects,
        ...bytesPair(b.size),
      ]),
    ],
    [28, 12, 18, 16, 18, 16, 12, 18, 14],
  );
}

/** S3 操作那张表 */
export function opSheet(r: Report, t: Text): XLSX.WorkSheet {
  return sheet(
    [
      [t("reports.opTable"), t("reports.requests"), t("reports.ingressBytes"), t("reports.egressBytes")],
      ...r.ops.map((o): Cell[] => [o.op, o.requests, o.ingressBytes, o.egressBytes]),
    ],
    [26, 12, 18, 18],
  );
}

/** 把报表整理成一个工作簿：概览、趋势、各存储桶、S3 操作各一张表 */
export function buildReportWorkbook(r: Report, t: Text): XLSX.WorkBook {
  const wb = XLSX.utils.book_new();
  const peak = r.peak;

  XLSX.utils.book_append_sheet(
    wb,
    sheet(
      [
        [t("reports.imageTitle")],
        [t("reports.period"), `${r.from} ~ ${r.to}`],
        [t("reports.granularity"), r.step === "hour" ? t("reports.hourly") : t("reports.daily")],
        [],
        [t("reports.metric"), t("reports.value")],
        [t("reports.uploadTraffic"), ...bytesPair(r.totals.ingressBytes)],
        [t("reports.downloadTraffic"), ...bytesPair(r.totals.egressBytes)],
        [t("reports.requests"), r.totals.requests],
        [t("reports.peak"), peak?.requests ?? 0, peak?.label ?? "-"],
      ],
      [26, 20, 16],
    ),
    t("overview.title"),
  );

  XLSX.utils.book_append_sheet(wb, trendSheet(r, t), t("reports.sheet.trend"));
  XLSX.utils.book_append_sheet(wb, bucketSheet(r, t), t("nav.buckets"));
  XLSX.utils.book_append_sheet(wb, opSheet(r, t), t("reports.opTable"));

  return wb;
}

/** 把整份报表存成 Excel 文件 */
export function exportReportExcel(r: Report, t: Text, fileName: string): void {
  XLSX.writeFile(buildReportWorkbook(r, t), fileName);
}

/** 单独把一张表存成 Excel 文件：工作簿里只有这一张表 */
export function exportSheetExcel(ws: XLSX.WorkSheet, name: string, fileName: string): void {
  const wb = XLSX.utils.book_new();
  XLSX.utils.book_append_sheet(wb, ws, name);
  XLSX.writeFile(wb, fileName);
}
