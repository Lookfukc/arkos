// 文件预览：图片、音视频、PDF 直接嵌进来；文本类先取回来再显示。
import { Empty, Modal, Spin } from "antd";
import { useEffect, useState } from "react";
import type { StoreObject } from "@/types";
import { baseName } from "@/utils";
import "../pages/console.scss";

interface Props {
  object: StoreObject & { url: string };
  onClose: () => void;
}

// 超过这个大小的文本不预览（拉回来太慢，也没法看）
const TEXT_LIMIT = 2 * 1024 * 1024;

const isTextLike = (contentType: string): boolean =>
  contentType.startsWith("text/") ||
  contentType === "application/json" ||
  contentType === "application/xml" ||
  contentType === "application/javascript" ||
  contentType === "application/x-yaml" ||
  contentType.endsWith("+json") ||
  contentType.endsWith("+xml");

const Preview: React.FC<Props> = ({ object, onClose }) => {
  const [text, setText] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  const contentType = object.contentType || "";
  const textable = isTextLike(contentType) && object.size <= TEXT_LIMIT;

  useEffect(() => {
    setText(null);
    setFailed(false);
    if (!textable) return;
    const controller = new AbortController();
    fetch(object.url, { signal: controller.signal })
      .then((res) => {
        if (!res.ok) throw new Error(String(res.status));
        return res.text();
      })
      .then(setText)
      .catch(() => setFailed(true));
    return () => controller.abort();
  }, [object.url, object.key, textable]);

  let body: React.ReactNode;
  if (contentType.startsWith("image/")) {
    body = <img src={object.url} alt={object.key} />;
  } else if (contentType.startsWith("video/")) {
    body = <video src={object.url} controls autoPlay />;
  } else if (contentType.startsWith("audio/")) {
    body = <audio src={object.url} controls autoPlay />;
  } else if (contentType === "application/pdf") {
    body = <iframe src={object.url} title={object.key} />;
  } else if (text !== null) {
    body = <pre className="preview-text">{text}</pre>;
  } else if (failed) {
    body = <Empty description="这个文件取不回来，预览不了" />;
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
      title={<span className="mono">{baseName(object.key)}</span>}
      footer={null}
      width="min(1100px, 94vw)"
      onCancel={onClose}
      destroyOnHidden
      styles={{ body: { minHeight: 320, maxHeight: "78vh", overflow: "auto" } }}
    >
      {body}
    </Modal>
  );
};

export default Preview;
