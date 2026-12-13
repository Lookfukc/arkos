// 右下角的上传任务面板：有任务时出现，显示每个文件的进度，可以重试、清除。
import { CloudUploadOutlined, CloseOutlined, RedoOutlined } from "@ant-design/icons";
import { Badge, Button, Progress, Tooltip } from "antd";
import { useEffect, useState } from "react";
import { useUploadStore } from "@/stores/uploadStore";
import { retry } from "@/utils/uploader";
import { formatSize } from "@/utils/formatSize";
import { useI18n } from "@/contexts/I18nContext";

const UploadPanel: React.FC = () => {
  const { t } = useI18n();
  const items = useUploadStore((s) => s.items);
  const remove = useUploadStore((s) => s.remove);
  const clearFinished = useUploadStore((s) => s.clearFinished);
  const [open, setOpen] = useState(true);

  // 全部传完、没有失败的，过 3 秒自动清除已完成任务，整条浮层消失不挡界面
  const allDone = items.length > 0 && items.every((i) => i.status === "done");
  useEffect(() => {
    if (!allDone) return;
    const timer = window.setTimeout(() => clearFinished(), 3000);
    return () => window.clearTimeout(timer);
  }, [allDone, clearFinished]);

  if (!items.length) return null;

  const done = items.filter((i) => i.status === "done").length;
  const failed = items.filter((i) => i.status === "error").length;
  const total = items.reduce((n, i) => n + i.size, 0);
  const sent = items.reduce((n, i) => n + i.sent, 0);
  const percent = total ? Math.min(100, Math.round((sent / total) * 100)) : 100;

  return (
    <div className="upload-panel">
      <div className="upload-panel-head" onClick={() => setOpen((o) => !o)}>
        <CloudUploadOutlined />
        <span className="upload-panel-title">{t("上传任务")}</span>
        {failed > 0 && <Badge count={failed} color="red" title={t("{failed} 个失败", { failed: failed })} />}
        <span className="upload-panel-sum">
          {done}/{items.length} · {formatSize(sent)}
          {done < items.length && ` / ${formatSize(total)}`}
        </span>
        <Button
          size="small"
          type="text"
          onClick={(e) => {
            e.stopPropagation();
            clearFinished();
          }}
        >
          {t("清除已完成")}</Button>
      </div>
      {open && (
        <div className="upload-panel-list">
          {items.map((item) => {
            const percent = item.size ? Math.min(100, Math.round((item.sent / item.size) * 100)) : 100;
            return (
              <div key={item.id} className={`upload-row is-${item.status}`}>
                <div className="upload-row-name" title={item.key}>
                  {item.key}
                </div>
                <div className="upload-row-meta">
                  {item.status === "error" ? (
                    <Tooltip title={item.error}>
                      <span className="upload-row-error">{item.error || t("上传失败")}</span>
                    </Tooltip>
                  ) : (
                    <span>
                      {formatSize(item.sent)}
                      {item.status !== "done" && ` / ${formatSize(item.size)}`}
                    </span>
                  )}
                </div>
                <div className="upload-row-bar">
                  <Progress
                    percent={percent}
                    size="small"
                    showInfo={false}
                    status={item.status === "error" ? "exception" : item.status === "done" ? "success" : "active"}
                  />
                </div>
                <div className="upload-row-act">
                  {item.status === "error" && (
                    <Tooltip title={t("重试")}>
                      <Button size="small" type="text" icon={<RedoOutlined />} onClick={() => retry(item.id)} />
                    </Tooltip>
                  )}
                  {item.status !== "uploading" && (
                    <Tooltip title={t("移除")}>
                      <Button
                        size="small"
                        type="text"
                        icon={<CloseOutlined />}
                        onClick={() => remove(item.id)}
                      />
                    </Tooltip>
                  )}
                </div>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
};

export default UploadPanel;
