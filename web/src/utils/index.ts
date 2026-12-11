// 复制文本到剪贴板。非安全上下文（http 局域网地址）下 navigator.clipboard 不可用，退回到 execCommand。
export async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    let ok = false;
    try {
      ok = document.execCommand("copy");
    } catch {
      ok = false;
    }
    document.body.removeChild(ta);
    return ok;
  }
}

// 去掉了容易看错的字符（O/0、I/l/1）
const PASSWORD_CHARS = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789";

/** 生成随机密码，用在「给新管理员/新密钥设初始密码」这类只需要出现一次的场景 */
export function randomPassword(length = 16): string {
  const buf = new Uint32Array(length);
  crypto.getRandomValues(buf);
  return Array.from(buf, (n) => PASSWORD_CHARS[n % PASSWORD_CHARS.length]).join("");
}

/** 对象名最后一段（文件名） */
export function baseName(key: string): string {
  const parts = key.split("/");
  return parts[parts.length - 1] || key;
}

/** 浏览器里能直接打开预览的类型：图片、音视频、PDF、文本 */
export function isPreviewable(contentType: string): boolean {
  return (
    /^(image|audio|video)\//.test(contentType) ||
    contentType === "application/pdf" ||
    /^text\//.test(contentType) ||
    contentType === "application/json"
  );
}
