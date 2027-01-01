// 预览用的一份文档：Markdown、Word 转出来的 HTML 先清理一遍，再包成独立的页面，交给隔离的 iframe 显示（见 SandboxedDoc）。
import DOMPurify from "dompurify";

// 清理时一并去掉的标签：文档里用不上，去了也没有损失。
const UNWANTED = [
  "style", "form", "input", "button", "textarea", "select", "option", "label", "fieldset",
  "meta", "link", "base", "object", "embed", "iframe", "audio", "video", "source", "track",
];

// cleanPreviewHtml 去掉脚本、事件属性和脚本性质的链接，只留 HTML（不含 SVG、MathML）。
export function cleanPreviewHtml(html: string): string {
  return DOMPurify.sanitize(html, { USE_PROFILES: { html: true }, FORBID_TAGS: UNWANTED });
}

export interface DocTheme {
  text: string;
  muted: string;
  border: string;
  link: string;
}

const COLOR = /^[#a-zA-Z0-9(),.%\s-]+$/;

// previewDocument 把一段清理过的 HTML 包成完整的页面。
// 页面里再带一条内容安全策略：脚本一律不加载，图片之外不连任何外部地址。
export function previewDocument(body: string, theme: DocTheme): string {
  const c = (v: string, fallback: string) => (COLOR.test(v) ? v : fallback);
  const text = c(theme.text, "#101828");
  const muted = c(theme.muted, "#667085");
  const border = c(theme.border, "#eaecf0");
  const link = c(theme.link, "#1d4ed8");
  const css = `
html, body { margin: 0; }
body {
  padding: 8px 8px 14px;
  color: ${text};
  font: 14px/1.75 -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", sans-serif;
  overflow-wrap: anywhere;
}
h1, h2, h3, h4 { margin: 1em 0 0.5em; line-height: 1.35; }
h1 { font-size: 1.6em; }
h2 { font-size: 1.4em; }
h3, h4 { font-size: 1.2em; }
p { margin: 0.5em 0; }
a { color: ${link}; text-decoration: none; }
a:hover { text-decoration: underline; }
table { border-collapse: collapse; width: 100%; margin: 12px 0; }
td, th { border: 1px solid ${border}; padding: 6px 10px; }
img { max-width: 100%; height: auto; }
pre {
  padding: 12px 14px;
  border-radius: 6px;
  background: rgba(128, 128, 128, 0.1);
  overflow-x: auto;
  font-size: 13px;
  line-height: 1.6;
}
code {
  font-family: ui-monospace, "SF Mono", Menlo, Consolas, monospace;
  padding: 1px 5px;
  border-radius: 4px;
  background: rgba(128, 128, 128, 0.12);
  font-size: 0.9em;
}
pre code { padding: 0; background: transparent; }
blockquote {
  margin: 8px 0;
  padding: 4px 12px;
  border-left: 3px solid ${link};
  color: ${muted};
  background: rgba(128, 128, 128, 0.05);
}
ul, ol { padding-left: 1.5em; }
hr { border: 0; border-top: 1px solid ${border}; }
`;
  const csp = "default-src 'none'; img-src data: https: http:; style-src 'unsafe-inline'; font-src data:; media-src 'none'; form-action 'none'";
  return (
    '<!doctype html><html><head><meta charset="utf-8">' +
    `<meta http-equiv="Content-Security-Policy" content="${csp}">` +
    '<base target="_blank">' +
    `<style>${css}</style></head><body>${body}</body></html>`
  );
}
