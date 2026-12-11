// 上传任务列表。只放在内存里：关掉标签页任务就没了（服务端保留已传的分片，但这里不跨会话续传）。
import { create } from "zustand";

export type UploadStatus = "waiting" | "uploading" | "done" | "error";

export interface UploadItem {
  id: string;
  bucket: string;
  /** 完整对象名（含目录） */
  key: string;
  /** 发起上传时所在的目录，传完用来通知对应目录刷新列表 */
  prefix: string;
  size: number;
  sent: number;
  status: UploadStatus;
  error?: string;
  /** 分片上传的编号，重试时拿它续传 */
  uploadId?: string;
  /** 已经传完的分片：分片号 → etag */
  parts: Map<number, string>;
  file: File;
}

interface UploadState {
  items: UploadItem[];
  patch: (id: string, patch: Partial<UploadItem>) => void;
  remove: (id: string) => void;
  clearFinished: () => void;
}

export const useUploadStore = create<UploadState>()((set) => ({
  items: [],
  patch: (id, patch) => set((s) => ({ items: s.items.map((i) => (i.id === id ? { ...i, ...patch } : i)) })),
  remove: (id) => set((s) => ({ items: s.items.filter((i) => i.id !== id) })),
  clearFinished: () => set((s) => ({ items: s.items.filter((i) => i.status !== "done") })),
}));
