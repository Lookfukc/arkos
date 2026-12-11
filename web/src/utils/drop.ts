// 拖拽上传：把拖进来的文件和文件夹整理成 { file, key } 列表，key 是带目录的完整对象名。

export interface DroppedFile {
  file: File;
  key: string;
}

// FileSystemEntry 在标准类型里没有，这里只用到会碰到的几个成员。
interface Entry {
  isFile: boolean;
  isDirectory: boolean;
  name: string;
  file: (ok: (f: File) => void, fail: (e: Error) => void) => void;
  createReader: () => {
    readEntries: (ok: (ents: Entry[]) => void, fail: (e: Error) => void) => void;
  };
}

const fileOf = (entry: Entry) => new Promise<File>((resolve, reject) => entry.file(resolve, reject));

// 一个目录可能要读多次才读完（每次最多返回 100 条），读到空数组为止。
async function readDirectory(dir: Entry, path: string, out: DroppedFile[]): Promise<void> {
  const reader = dir.createReader();
  const batch: Entry[] = [];
  await new Promise<void>((resolve, reject) => {
    const next = () =>
      reader.readEntries((ents) => {
        if (!ents.length) {
          resolve();
          return;
        }
        batch.push(...ents);
        next();
      }, reject);
    next();
  });
  for (const entry of batch) {
    if (entry.isFile) {
      out.push({ file: await fileOf(entry), key: path + entry.name });
    } else if (entry.isDirectory) {
      await readDirectory(entry, `${path}${entry.name}/`, out);
    }
  }
}

/** 把一次 drop 事件里的东西整理成上传清单。必须在事件处理函数里同步调用：DataTransferItemList 一旦让出线程就失效。 */
export async function collectDropped(items: DataTransferItemList, prefix: string): Promise<DroppedFile[]> {
  // 第一步先把 entry 全部取出来（只能同步取），之后才能 await
  const entries = Array.from(items)
    .map((item) => (item as unknown as { webkitGetAsEntry?: () => Entry | null }).webkitGetAsEntry?.())
    .filter((e): e is Entry => !!e);
  const files = Array.from(items)
    .filter((_, i) => !entries[i])
    .map((item) => item.getAsFile())
    .filter((f): f is File => !!f);

  const out: DroppedFile[] = files.map((file) => ({ file, key: prefix + file.name }));
  for (const entry of entries) {
    if (entry.isFile) {
      const file = await fileOf(entry);
      out.push({ file, key: prefix + file.name });
    } else if (entry.isDirectory) {
      await readDirectory(entry, `${prefix}${entry.name}/`, out);
    }
  }
  return out;
}
