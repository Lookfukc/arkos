// 文件预览：图片（居中+缩放/旋转）、音视频、PDF、Word(.docx)、Excel(.xlsx/.xls/.csv)、PPTX(.pptx)、Markdown(.md)、文本类。
import {
  ExportOutlined,
  RotateLeftOutlined,
  RotateRightOutlined,
  ZoomInOutlined,
  ZoomOutOutlined,
} from "@ant-design/icons";
import { Button, Empty, Modal, Segmented, Space, Spin, Tabs, Tooltip } from "antd";
import { useEffect, useState } from "react";
import type { StoreObject } from "@/types";
import { baseName } from "@/utils";
import "../pages/console.scss";
import { useI18n } from "@/contexts/I18nContext";

interface Props {
  object: StoreObject & { url: string };
  onClose: () => void;
}

const TEXT_LIMIT = 2 * 1024 * 1024;
const OFFICE_LIMIT = 20 * 1024 * 1024;
const MAX_SHEET_ROWS = 500;

const isMarkdown = (ct: string, key: string) =>
  ct === "text/markdown" || /\.(md|markdown)$/i.test(key);

const isDocx = (ct: string, key: string) =>
  ct === "application/vnd.openxmlformats-officedocument.wordprocessingml.document" || /\.docx$/i.test(key);

const isPptx = (ct: string, key: string) =>
  ct === "application/vnd.openxmlformats-officedocument.presentationml.presentation" || /\.pptx$/i.test(key);

const isExcel = (ct: string, key: string) =>
  ct === "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" ||
  ct === "application/vnd.ms-excel" ||
  /\.(xlsx|xls|csv)$/i.test(key);

const isTextLike = (ct: string, key: string): boolean =>
  ct.startsWith("text/") ||
  ct === "application/json" ||
  ct === "application/xml" ||
  ct === "application/javascript" ||
  ct === "application/x-yaml" ||
  ct.endsWith("+json") ||
  ct.endsWith("+xml") ||
  /\.(txt|json|xml|yaml|yml|log|ini|conf|toml|ts|tsx|js|jsx|go|py|java|sh|sql|css|scss|html)$/i.test(key);

function sanitizeHtml(html: string): string {
  return html
    .replace(/<script[\s\S]*?<\/script>/gi, "")
    .replace(/<iframe[\s\S]*?<\/iframe>/gi, "")
    .replace(/\son\w+\s*=\s*("[^"]*"|'[^']*'|[^\s>]+)/gi, "")
    .replace(/javascript:/gi, "");
}

interface SheetData {
  name: string;
  rows: string[][];
  truncated: boolean;
}

interface SlideData {
  index: number;
  lines: string[];
}

const Preview: React.FC<Props> = ({ object, onClose }) => {
  const { t } = useI18n();
  const [text, setText] = useState<string | null>(null);
  const [mdHtml, setMdHtml] = useState<string | null>(null);
  const [mdMode, setMdMode] = useState<"render" | "raw">("render");
  const [docxHtml, setDocxHtml] = useState<string | null>(null);
  const [sheets, setSheets] = useState<SheetData[] | null>(null);
  const [slides, setSlides] = useState<SlideData[] | null>(null);
  // 只记「出了哪种错」，文字留到渲染时再翻译，切换语言时提示也跟着变
  const [error, setError] = useState<{ kind: "textLimit" | "officeLimit" | "fetch" | "unknown"; detail?: string } | null>(null);

  // 图片缩放与旋转
  const [scale, setScale] = useState(1);
  const [rotate, setRotate] = useState(0);

  const ct = object.contentType || "";
  const isImage = ct.startsWith("image/");
  const isVideo = ct.startsWith("video/");
  const isAudio = ct.startsWith("audio/");
  const isPdf = ct === "application/pdf" || /\.pdf$/i.test(object.key);
  const md = !isImage && !isVideo && !isAudio && !isPdf && isMarkdown(ct, object.key);
  const docx = !isImage && !isVideo && !isAudio && !isPdf && !md && isDocx(ct, object.key);
  const pptx = !isImage && !isVideo && !isAudio && !isPdf && !md && !docx && isPptx(ct, object.key);
  const excel = !isImage && !isVideo && !isAudio && !isPdf && !md && !docx && !pptx && isExcel(ct, object.key);
  const textable = !isImage && !isVideo && !isAudio && !isPdf && !md && !docx && !pptx && !excel && isTextLike(ct, object.key);

  useEffect(() => {
    setText(null);
    setMdHtml(null);
    setMdMode("render");
    setDocxHtml(null);
    setSheets(null);
    setSlides(null);
    setError(null);
    setScale(1);
    setRotate(0);

    if (!md && !docx && !pptx && !excel && !textable) return;

    if ((textable || md) && object.size > TEXT_LIMIT) {
      setError({ kind: "textLimit" });
      return;
    }
    if ((docx || pptx || excel) && object.size > OFFICE_LIMIT) {
      setError({ kind: "officeLimit" });
      return;
    }

    const controller = new AbortController();
    (async () => {
      try {
        const res = await fetch(object.url, { signal: controller.signal });
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        if (textable) {
          setText(await res.text());
          return;
        }
        if (md) {
          const raw = await res.text();
          setText(raw);
          const { marked } = await import("marked");
          const rendered = await marked.parse(raw, { gfm: true, breaks: true });
          setMdHtml(sanitizeHtml(rendered));
          return;
        }
        const buf = await res.arrayBuffer();
        if (docx) {
          const mammoth = await import("mammoth");
          const out = await mammoth.convertToHtml({ arrayBuffer: buf });
          setDocxHtml(out.value ? sanitizeHtml(out.value) : "");
          return;
        }
        if (pptx) {
          const JSZip = (await import("jszip")).default;
          const zip = await JSZip.loadAsync(buf);
          const slideFiles = Object.keys(zip.files)
            .filter((p) => /^ppt\/slides\/slide\d+\.xml$/i.test(p))
            .sort((a, b) => {
              const na = parseInt(a.match(/slide(\d+)\.xml/i)?.[1] || "0", 10);
              const nb = parseInt(b.match(/slide(\d+)\.xml/i)?.[1] || "0", 10);
              return na - nb;
            });
          const parser = new DOMParser();
          const list: SlideData[] = [];
          for (let i = 0; i < slideFiles.length; i++) {
            const xml = await zip.files[slideFiles[i]].async("string");
            const doc = parser.parseFromString(xml, "application/xml");
            const paras = Array.from(doc.getElementsByTagName("a:p"));
            const lines: string[] = [];
            for (const p of paras) {
              const line = Array.from(p.getElementsByTagName("a:t"))
                .map((node) => node.textContent || "")
                .join("")
                .trim();
              if (line) lines.push(line);
            }
            list.push({ index: i + 1, lines });
          }
          setSlides(list);
          return;
        }
        if (excel) {
          const XLSX = await import("xlsx");
          const wb = XLSX.read(buf, { type: "array" });
          const parsed: SheetData[] = wb.SheetNames.map((name) => {
            const sheet = wb.Sheets[name];
            const raw = XLSX.utils.sheet_to_json<unknown[]>(sheet, { header: 1, defval: "" });
            const truncated = raw.length > MAX_SHEET_ROWS;
            const rows = raw.slice(0, MAX_SHEET_ROWS).map((r) => (Array.isArray(r) ? r.map((c) => String(c ?? "")) : []));
            return { name, rows, truncated };
          });
          setSheets(parsed);
        }
      } catch (e) {
        if (controller.signal.aborted) return;
        setError(e instanceof Error ? { kind: "fetch", detail: e.message } : { kind: "unknown" });
      }
    })();

    return () => controller.abort();
  }, [object.url, object.key, object.size, md, docx, pptx, excel, textable]);

  const errorMsg = !error
    ? null
    : error.kind === "textLimit"
      ? t("文本文件超过 2MB，请下载后查看")
      : error.kind === "officeLimit"
        ? t("文档超过 20MB，请下载后查看")
        : error.kind === "fetch"
          ? t("预览失败：{p1}", { p1: error.detail })
          : t("这个文件取不回来，预览不了");

  const zoom = (delta: number) => setScale((s) => Math.min(5, Math.max(0.2, Number((s + delta).toFixed(2)))));

  let body: React.ReactNode;
  if (isImage) {
    body = (
      <div className="preview-image-wrap">
        <div
          className="preview-image-stage"
          onWheel={(e) => {
            e.preventDefault();
            zoom(e.deltaY < 0 ? 0.15 : -0.15);
          }}
        >
          <img
            src={object.url}
            alt={object.key}
            style={{ transform: `scale(${scale}) rotate(${rotate}deg)` }}
          />
        </div>
        <div className="preview-image-toolbar">
          <Space size={4}>
            <Tooltip title={t("缩小")}>
              <Button size="small" icon={<ZoomOutOutlined />} onClick={() => zoom(-0.25)} />
            </Tooltip>
            <span className="preview-scale-label">{Math.round(scale * 100)}%</span>
            <Tooltip title={t("放大")}>
              <Button size="small" icon={<ZoomInOutlined />} onClick={() => zoom(0.25)} />
            </Tooltip>
            <Button size="small" onClick={() => { setScale(1); setRotate(0); }}>
              {t("还原")}</Button>
            <Tooltip title={t("向左旋转")}>
              <Button size="small" icon={<RotateLeftOutlined />} onClick={() => setRotate((r) => r - 90)} />
            </Tooltip>
            <Tooltip title={t("向右旋转")}>
              <Button size="small" icon={<RotateRightOutlined />} onClick={() => setRotate((r) => r + 90)} />
            </Tooltip>
            <Tooltip title={t("在新标签页打开原图")}>
              <Button size="small" icon={<ExportOutlined />} href={object.url} target="_blank" rel="noreferrer" />
            </Tooltip>
          </Space>
        </div>
      </div>
    );
  } else if (isVideo) {
    body = (
      <div className="preview-media-stage">
        <video src={object.url} controls autoPlay />
      </div>
    );
  } else if (isAudio) {
    body = (
      <div className="preview-media-stage">
        <audio src={object.url} controls autoPlay />
      </div>
    );
  } else if (isPdf) {
    body = <iframe className="preview-pdf" src={object.url} title={object.key} />;
  } else if (mdHtml !== null) {
    body = (
      <div className="preview-md-wrap">
        <div className="preview-md-bar">
          <Segmented
            size="small"
            value={mdMode}
            onChange={(v) => setMdMode(v as "render" | "raw")}
            options={[
              { label: t("渲染视图"), value: "render" },
              { label: t("源码"), value: "raw" },
            ]}
          />
        </div>
        {mdMode === "render" ? (
          <div className="preview-docx preview-md" dangerouslySetInnerHTML={{ __html: mdHtml }} />
        ) : (
          <pre className="preview-text">{text}</pre>
        )}
      </div>
    );
  } else if (docxHtml !== null) {
    body = <div className="preview-docx" dangerouslySetInnerHTML={{ __html: docxHtml || t("<p>（文档内容为空）</p>") }} />;
  } else if (slides !== null) {
    body = slides.length ? (
      <div className="preview-pptx">
        <div className="preview-sheet-tip">
          {t("幻灯片文本预览（共 {p1} 页；复杂排版、图表与动画请下载后查看）", { p1: slides.length })}</div>
        {slides.map((s) => (
          <div key={s.index} className="preview-slide-card">
            <div className="preview-slide-num">{t("第 {p1} 页", { p1: s.index })}</div>
            {s.lines.length ? (
              s.lines.map((line, idx) => (
                <p key={idx} className={idx === 0 ? "preview-slide-title" : "preview-slide-line"}>
                  {line}
                </p>
              ))
            ) : (
              <p className="preview-slide-empty">{t("（本页无文本内容）")}</p>
            )}
          </div>
        ))}
      </div>
    ) : (
      <Empty description={t("未在演示文稿中找到幻灯片")} />
    );
  } else if (sheets !== null) {
    body = sheets.length ? (
      <Tabs
        size="small"
        items={sheets.map((s) => ({
          key: s.name,
          label: s.name,
          children: (
            <div className="preview-sheet-wrap">
              {s.truncated && <div className="preview-sheet-tip">{t("表格行数较多，仅预览前 {MAX_SHEET_ROWS} 行，完整数据请下载查看。", { MAX_SHEET_ROWS: MAX_SHEET_ROWS })}</div>}
              <table className="preview-sheet-table">
                <tbody>
                  {s.rows.map((row, ri) => (
                    <tr key={ri}>
                      <td className="preview-sheet-idx">{ri + 1}</td>
                      {row.map((cell, ci) => (
                        <td key={ci}>{cell}</td>
                      ))}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ),
        }))}
      />
    ) : (
      <Empty description={t("表格里没有工作表")} />
    );
  } else if (text !== null) {
    body = <pre className="preview-text">{text}</pre>;
  } else if (errorMsg) {
    body = <Empty description={errorMsg} />;
  } else {
    body = (
      <div className="preview-loading">
        <Spin />
      </div>
    );
  }

  return (
    <Modal
      open
      centered
      title={<span className="mono">{baseName(object.key)}</span>}
      footer={null}
      width="min(1160px, 94vw)"
      onCancel={onClose}
      destroyOnHidden
      styles={{ body: { minHeight: 360, maxHeight: "80vh", overflow: "auto" } }}
    >
      {body}
    </Modal>
  );
};

export default Preview;
