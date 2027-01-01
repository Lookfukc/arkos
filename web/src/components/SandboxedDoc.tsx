// 把一段 HTML 放进隔离的 iframe 里显示。
// iframe 不给执行脚本、不给同源：里面的内容拿不到控制台的登录状态，文件里带的脚本、事件属性都跑不起来。
import { useLayoutEffect, useRef, useState } from "react";
import { previewDocument, type DocTheme } from "@/utils/previewDoc";

interface Props {
  // 已经清理过的 HTML（cleanPreviewHtml 的结果）
  html: string;
  title: string;
  className?: string;
}

// 只放开「点链接开新标签页」，并且新开的标签页不带沙箱里的限制。
const SANDBOX = "allow-popups allow-popups-to-escape-sandbox";

// SandboxedDoc 在隔离的 iframe 里显示一段 HTML。配色取控制台此刻的主题。
const SandboxedDoc: React.FC<Props> = ({ html, title, className }) => {
  const wrap = useRef<HTMLDivElement>(null);
  const [doc, setDoc] = useState("");

  useLayoutEffect(() => {
    const el = wrap.current;
    if (!el) return;
    const build = () => {
      const style = getComputedStyle(el);
      const v = (name: string, fallback: string) => style.getPropertyValue(name).trim() || fallback;
      const next = previewDocument(html, {
        text: v("--tl-text-1", "#101828"),
        muted: v("--tl-text-2", "#667085"),
        border: v("--tl-border", "#eaecf0"),
        link: v("--tl-tag-color", "#1d4ed8"),
      });
      // 配色没变就不重新生成：内容一变 iframe 就会重新加载一遍。
      setDoc((current) => (current === next ? current : next));
    };
    build();
    // 切换主题时 <html> 上的类名会变，变了就按新的配色重新生成一遍。
    const observer = new MutationObserver(build);
    observer.observe(document.documentElement, { attributes: true, attributeFilter: ["class"] });
    return () => observer.disconnect();
  }, [html]);

  return (
    <div ref={wrap} className={className}>
      {/* 文档备好之后再放 iframe：iframe 一出现就带着完整的内容 */}
      {doc && <iframe className="preview-doc-frame" sandbox={SANDBOX} srcDoc={doc} title={title} />}
    </div>
  );
};

export default SandboxedDoc;
