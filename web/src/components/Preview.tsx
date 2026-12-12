// 文件预览：图片（居中+缩放/旋转）、音视频、PDF、Word(.docx)、Excel(.xlsx/.xls/.csv)、文本类。
import {
  ExportOutlined,
  RotateLeftOutlined,
  RotateRightOutlined,
  ZoomInOutlined,
  ZoomOutOutlined,
} from "@ant-design/icons";
import { Button, Empty, Modal, Space, Spin, Tabs, Tooltip } from "antd";
import { useEffect, useState } from "react";
import type { StoreObject } from "@/types";
import { baseName } from "@/utils";
import "../pages/console.scss";

interface Props {
  object: StoreObject & { url: string };
  onClose: () => void;
}

const TEXT_LIMIT = 2 * 1024 * 1024;
const OFFICE_LIMIT = 20 * 1024 * 1024;
const MAX_SHEET_ROWS = 500;

const isDocx = (ct: string, key: string) =>
  ct === "application/vnd.openxmlformats-officedocument.wordprocessingml.document" || /\.docx$/i.test(key);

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
  /\.(txt|md|markdown|json|xml|yaml|yml|log|ini|conf|toml|ts|tsx|js|jsx|go|py|java|sh|sql|css|scss|html)$/i.test(key);

interface SheetData {
  name: string;
  rows: string[][];
  truncated: boolean;
}

const Preview: React.FC<Props> = ({ object, onClose }) => {
  const [text, setText] = useState<string | null>(null);
  const [docxHtml, setDocxHtml] = useState<string | null>(null);
  const [sheets, setSheets] = useState<SheetData[] | null>(null);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  // 图片缩放与旋转
  const [scale, setScale] = useState(1);
  const [rotate, setRotate] = useState(0);

  const ct = object.contentType || "";
  const isImage = ct.startsWith("image/");
  const isVideo = ct.startsWith("video/");
  const isAudio = ct.startsWith("audio/");
  const isPdf = ct === "application/pdf" || /\.pdf$/i.test(object.key);
  const docx = !isImage && !isVideo && !isAudio && !isPdf && isDocx(ct, object.key);
  const excel = !isImage && !isVideo && !isAudio && !isPdf && !docx && isExcel(ct, object.key);
  const textable = !isImage && !isVideo && !isAudio && !isPdf && !docx && !excel && isTextLike(ct, object.key);

  useEffect(() => {
    setText(null);
    setDocxHtml(null);
    setSheets(null);
    setErrorMsg(null);
    setScale(1);
    setRotate(0);

    if (!docx && !excel && !textable) return;

    if (textable && object.size > TEXT_LIMIT) {
      setErrorMsg("文本文件超过 2MB，请下载后查看");
      return;
    }
    if ((docx || excel) && object.size > OFFICE_LIMIT) {
      setErrorMsg("文档超过 20MB，请下载后查看");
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
        const buf = await res.arrayBuffer();
        if (docx) {
          const mammoth = await import("mammoth");
          const out = await mammoth.convertToHtml({ arrayBuffer: buf });
          setDocxHtml(out.value || "<p>（文档内容为空）</p>");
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
        setErrorMsg(e instanceof Error ? `预览失败：${e.message}` : "这个文件取不回来，预览不了");
      }
    })();

    return () => controller.abort();
  }, [object.url, object.key, object.size, docx, excel, textable]);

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
            <Tooltip title="缩小">
              <Button size="small" icon={<ZoomOutOutlined />} onClick={() => zoom(-0.25)} />
            </Tooltip>
            <span className="preview-scale-label">{Math.round(scale * 100)}%</span>
            <Tooltip title="放大">
              <Button size="small" icon={<ZoomInOutlined />} onClick={() => zoom(0.25)} />
            </Tooltip>
            <Button size="small" onClick={() => { setScale(1); setRotate(0); }}>
              还原
            </Button>
            <Tooltip title="向左旋转">
              <Button size="small" icon={<RotateLeftOutlined />} onClick={() => setRotate((r) => r - 90)} />
            </Tooltip>
            <Tooltip title="向右旋转">
              <Button size="small" icon={<RotateRightOutlined />} onClick={() => setRotate((r) => r + 90)} />
            </Tooltip>
            <Tooltip title="在新标签页打开原图">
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
  } else if (docxHtml !== null) {
    body = <div className="preview-docx" dangerouslySetInnerHTML={{ __html: docxHtml }} />;
  } else if (sheets !== null) {
    body = sheets.length ? (
      <Tabs
        size="small"
        items={sheets.map((s) => ({
          key: s.name,
          label: s.name,
          children: (
            <div className="preview-sheet-wrap">
              {s.truncated && <div className="preview-sheet-tip">表格行数较多，仅预览前 {MAX_SHEET_ROWS} 行，完整数据请下载查看。</div>}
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
      <Empty description="表格里没有工作表" />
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
