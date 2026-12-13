// 上传执行器：小文件整体上传，大文件分片上传，失败可以重试（分片上传接着传）。
import type { AxiosError } from "axios";
import objectService from "@/api/service/objectService";
import { useUploadStore, type UploadItem } from "@/stores/uploadStore";
import type { DroppedFile } from "@/utils/drop";
import type { Result } from "@/types";
import { t } from "@/i18n/runtime";

// 不超过这个大小的文件走整体上传，超过的走分片
export const SINGLE_LIMIT = 16 * 1024 * 1024;
const PART_SIZE = 16 * 1024 * 1024;
const CONCURRENCY = 3;

let seq = 0;
let active = 0;

/** 传完后通知对应桶的页面刷新列表 */
export const UPLOADED_EVENT = "arkos:uploaded";

const failMessage = (e: unknown): string => {
  const err = e as AxiosError<Result> | undefined;
  return err?.response?.data?.msg || (e instanceof Error && e.message) || t("上传失败");
};

function check(res: Result<unknown> | null): void {
  if (!res || res.code !== 200) throw new Error(res?.msg || t("上传失败"));
}

async function run(item: UploadItem): Promise<void> {
  const { patch } = useUploadStore.getState();
  const bucket = item.bucket;
  const setSent = (sent: number) => patch(item.id, { sent: Math.min(sent, item.size) });

  if (item.size <= SINGLE_LIMIT) {
    const form = new FormData();
    form.append("file", item.file);
    // 对象名和文件名不一样（带了目录，或来自文件夹上传）时才需要单独指定
    if (item.key !== item.file.name) form.append("key", item.key);
    check(await objectService.upload(bucket, form, setSent));
  } else {
    let uploadId = item.uploadId;
    if (uploadId) {
      // 续传：先把服务端记着的分片捞回来，跳过已经传完的
      try {
        const state = await objectService.uploadState(bucket, uploadId);
        check(state);
        for (const p of state?.data?.parts ?? []) item.parts.set(p.partNumber, p.etag);
      } catch {
        uploadId = undefined; // 这次上传已经不在了（被清理或中止），重新来
      }
    }
    if (!uploadId) {
      const res = await objectService.initUpload(bucket, item.key, item.file.type);
      check(res);
      uploadId = res?.data?.uploadId;
      if (!uploadId) throw new Error(t("服务端没有返回上传编号"));
      item.parts.clear();
      patch(item.id, { uploadId });
    }

    const total = Math.ceil(item.size / PART_SIZE);
    const list: { partNumber: number; etag: string }[] = [];
    for (let n = 1; n <= total; n++) {
      const start = (n - 1) * PART_SIZE;
      const end = Math.min(start + PART_SIZE, item.size);
      let etag = item.parts.get(n);
      if (!etag) {
        const res = await objectService.uploadPart(bucket, uploadId, n, item.file.slice(start, end), (loaded) =>
          setSent(start + loaded),
        );
        check(res);
        etag = res?.data?.etag;
        if (!etag) throw new Error(t("分片上传没有返回 etag"));
        item.parts.set(n, etag);
      }
      list.push({ partNumber: n, etag });
      setSent(end);
    }
    check(await objectService.completeUpload(bucket, uploadId, list));
  }

  patch(item.id, { status: "done", sent: item.size });
  window.dispatchEvent(new CustomEvent(UPLOADED_EVENT, { detail: { bucket, prefix: item.prefix } }));
}

function pump(): void {
  for (;;) {
    if (active >= CONCURRENCY) return;
    const next = useUploadStore.getState().items.find((i) => i.status === "waiting");
    if (!next) return;
    // 先占住再开跑：状态一改，下一轮 pump 就不会再挑中它
    active++;
    useUploadStore.getState().patch(next.id, { status: "uploading", error: undefined });
    run(next)
      .catch((e: unknown) => useUploadStore.getState().patch(next.id, { status: "error", error: failMessage(e) }))
      .finally(() => {
        active--;
        pump();
      });
  }
}

/** 加入上传队列并开始传。返回加入的文件数 */
export function enqueue(bucket: string, prefix: string, files: DroppedFile[]): number {
  if (!files.length) return 0;
  const items: UploadItem[] = files.map(({ file, key }) => ({
    id: `${Date.now()}-${++seq}`,
    bucket,
    prefix,
    key,
    size: file.size,
    sent: 0,
    status: "waiting",
    parts: new Map<number, string>(),
    file,
  }));
  useUploadStore.setState((s) => ({ items: [...s.items, ...items] }));
  pump();
  return items.length;
}

/** 重试一个失败的任务。分片上传会从断点接着传 */
export function retry(id: string): void {
  useUploadStore.getState().patch(id, { status: "waiting", error: undefined });
  pump();
}
