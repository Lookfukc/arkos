// 操作记录和登录记录的文案：服务端存的是动作代码和结构化数据，
// 这里按查看者当下的语言拼成一句话，切语言后旧记录也跟着变。
import type { Grant } from "@/types";
import { translate, type Locale } from "@/i18n/runtime";
import { formatTime } from "@/utils/time";

// 动作代码 → 中文原文（中文原文同时是英文表里的 key）。
// 代码在服务端 internal/admin/audit.go 里定，上线后不再改名。
const actions: Record<string, string> = {
  "password.change": "修改密码",
  "user.create": "新建用户",
  "user.update": "修改用户",
  "user.resetPassword": "重置用户密码",
  "user.delete": "删除用户",
  "bucket.create": "创建桶",
  "bucket.update": "修改存储桶",
  "bucket.delete": "删除存储桶",
  "key.create": "创建访问密钥",
  "key.update": "修改访问密钥",
  "key.delete": "删除访问密钥",
  "group.create": "新建用户组",
  "group.update": "修改用户组",
  "group.delete": "删除用户组",
  "object.delete": "删除对象",
  "objects.delete": "批量删除对象",
  "folder.create": "新建目录",
  "object.copy": "复制对象",
  "shareLink.create": "生成分享链接",
  "object.upload": "上传对象",
  "upload.start": "开始分片上传",
  "upload.complete": "完成分片上传",
  "upload.abort": "放弃分片上传",
};

// 升级前的记录直接存了中文动作名，其中几个和现在的叫法不一样。
const oldNames: Record<string, string> = {
  修改桶: "修改存储桶",
  删除桶: "删除存储桶",
  创建密钥: "创建访问密钥",
  修改密钥: "修改访问密钥",
  删除密钥: "删除访问密钥",
};

// 动作名（现在的或旧的）→ 代码。详情是按代码来解读的。
const codeByName: Record<string, string> = {};
for (const [code, name] of Object.entries(actions)) codeByName[name] = code;
for (const [old, name] of Object.entries(oldNames)) codeByName[old] = codeByName[name];

const codeOf = (action: string): string => (actions[action] ? action : (codeByName[action] ?? action));

// 动作列：新记录存代码，旧记录存中文动作名，都翻成当前语言；都不认识的原样显示。
export function auditAction(locale: Locale, action: string): string {
  return translate(locale, actions[action] ?? oldNames[action] ?? action);
}

// 「只读权限 / 读写权限」这两个词的译文
const permWord = (locale: Locale, perm: string): string => translate(locale, perm === "读写权限" ? "读写权限" : "只读权限");

const sep = (locale: Locale) => (locale === "en-US" ? "; " : "；");

const RFC3339 = /\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[+-]\d{2}:\d{2}|Z)/g;

function num(v: unknown): number {
  return typeof v === "number" && Number.isFinite(v) ? v : Number(v) || 0;
}

// 记录里的字节数、个数原样写数字，不加千分位：日志要的是一眼能对上原值。
const digits = (v: unknown) => String(num(v));

function yesNo(locale: Locale, on: unknown): string {
  if (locale === "en-US") return on ? "yes" : "no";
  return on ? "是" : "否";
}

function localTime(iso: unknown): string {
  return typeof iso === "string" && iso ? formatTime(iso) : "—";
}

function roleText(locale: Locale, role: unknown): string {
  return translate(locale, role === "super_admin" || role === "超级管理员" ? "超级管理员" : "普通用户");
}

// 一条授权翻成一句话：admin 是全局的；readonly / readwrite 落到某个桶（或桶下某个前缀）上。
function grantText(locale: Locale, g: Grant): string {
  if (g.perm === "admin") return translate(locale, "全部桶的管理权限");
  const perm = translate(locale, g.perm === "readwrite" ? "读写权限" : "只读权限");
  const prefix = typeof g.prefix === "string" ? g.prefix.replace(/^\/+|\/+$/g, "") : "";
  if (!g.bucket || g.bucket === "*") return translate(locale, "全部桶的{perm}", { perm });
  if (!prefix) return translate(locale, "{bucket} 的{perm}", { bucket: g.bucket, perm });
  return translate(locale, "{bucket}/{prefix} 的{perm}", { bucket: g.bucket, prefix, perm });
}

// 授权列表翻成一句话；一条都没有时返回空串，由调用处决定写成「无」还是「授权：无」。
function grantList(locale: Locale, grants: unknown): string {
  if (!Array.isArray(grants)) return "";
  return grants.map((g) => grantText(locale, g as Grant)).join(sep(locale));
}

// 「授权：…」这一句。list 是已经翻好的授权列表。
function grantsLine(locale: Locale, list: string): string {
  return list ? translate(locale, "授权：{grants}", { grants: list }) : translate(locale, "授权：无");
}

interface Change {
  k: string;
  v?: unknown;
}

const changes = (d: Record<string, unknown>): Change[] => (Array.isArray(d.changes) ? (d.changes as Change[]) : []);

// 修改用户：角色、授权各是一句；状态和「顺带停用了几个密钥」合成一句。
function userUpdateText(locale: Locale, d: Record<string, unknown>): string {
  const list = changes(d);
  const parts: string[] = [];
  for (const ch of list) {
    if (ch.k === "role") parts.push(translate(locale, "角色：{role}", { role: roleText(locale, ch.v) }));
    if (ch.k === "grants") parts.push(grantsLine(locale, grantList(locale, ch.v)));
  }
  const status = list.find((ch) => ch.k === "status");
  const n = list.find((ch) => ch.k === "disabledKeys");
  if (status) {
    const off = num(status.v) === 0;
    let text = translate(locale, off ? "状态：已停用" : "状态：已启用");
    if (off && n && num(n.v) > 0) text += translate(locale, "（同时停用名下 {n} 个密钥）", { n: digits(n.v) });
    parts.push(text);
  } else if (n && num(n.v) > 0) {
    // 没动状态却停用了密钥：是授权收窄后，名下密钥超出了新权限。
    parts.push(translate(locale, "已停用其名下超出权限的 {n} 个密钥", { n: digits(n.v) }));
  }
  return parts.join(sep(locale));
}

// 修改存储桶：公开读、容量配额。
function bucketUpdateText(locale: Locale, d: Record<string, unknown>): string {
  const parts: string[] = [];
  for (const ch of changes(d)) {
    if (ch.k === "publicRead") parts.push(translate(locale, "公开读：{value}", { value: yesNo(locale, ch.v) }));
    if (ch.k === "quotaBytes") parts.push(translate(locale, "容量配额：{n} 字节", { n: digits(ch.v) }));
  }
  return parts.join(sep(locale));
}

type Detail = Record<string, unknown>;

// 新记录的详情：服务端存的 JSON 数据。
function structuredDetail(locale: Locale, code: string, d: Detail): string {
  switch (code) {
    case "user.create":
      return [translate(locale, "角色：{role}", { role: roleText(locale, d.role) }), grantsLine(locale, grantList(locale, d.grants))].join(
        sep(locale),
      );
    case "user.update":
      return userUpdateText(locale, d);
    case "bucket.update":
      return bucketUpdateText(locale, d);
    case "bucket.delete":
      return translate(locale, d.force ? "强制删除，连同桶内全部对象" : "只删空桶");
    case "key.create":
      return translate(locale, "{name}，授权 {grants}", { name: String(d.name ?? ""), grants: grantList(locale, d.grants) || translate(locale, "无") });
    case "key.update": {
      const text = translate(locale, "启用：{value}", { value: yesNo(locale, d.enabled) });
      return typeof d.expiresAt === "string" && d.expiresAt
        ? text + translate(locale, "，{time} 过期", { time: localTime(d.expiresAt) })
        : text;
    }
    case "group.update":
    case "group.delete":
      return num(d.disabledKeys) > 0
        ? translate(locale, "已停用成员名下超出权限的 {n} 个密钥", { n: digits(d.disabledKeys) })
        : "";
    case "object.delete":
      return num(d.deleted) > 1 ? translate(locale, "连目录下的对象一起删，共 {n} 个", { n: digits(d.deleted) }) : "";
    case "objects.delete":
      return translate(locale, "共 {count} 项，其中目录 {folders} 个，递归：{recursive}", {
        count: digits(d.count),
        folders: digits(d.folders),
        recursive: yesNo(locale, d.recursive),
      });
    case "object.copy":
      return translate(locale, "到 {to}", { to: String(d.to ?? "") });
    case "shareLink.create":
      return translate(locale, "{method}，{time} 过期", { method: String(d.method ?? ""), time: localTime(d.expiresAt) });
    case "object.upload":
      return translate(locale, "{n} 字节", { n: digits(d.size) });
    case "upload.complete":
      return translate(locale, "{parts} 片，{n} 字节", { parts: digits(d.parts), n: digits(d.size) });
    default:
      // 没有细节的动作：建目录、删密钥、改密码……
      return "";
  }
}

// 旧记录的详情：升级前服务端直接存了拼好的中文句子。句子格式是固定的，
// 把里面的数据认出来按当前语言重拼；认不出来的句子原样留着。
function legacyGrant(locale: Locale, item: string): string | null {
  if (item === "全部桶的管理权限") return translate(locale, "全部桶的管理权限");
  let m = item.match(/^全部桶的(只读权限|读写权限)$/);
  if (m) return translate(locale, "全部桶的{perm}", { perm: permWord(locale, m[1]) });
  m = item.match(/^(.+) 的(只读权限|读写权限)$/);
  if (m) return translate(locale, "{bucket} 的{perm}", { bucket: m[1], perm: permWord(locale, m[2]) });
  return null;
}

// 旧格式的授权列表（「photos 的只读权限；全部桶的读写权限」）；有一句认不出来就整体放弃。
function legacyGrants(locale: Locale, text: string): string | null {
  const out = text.split("；").map((item) => legacyGrant(locale, item));
  return out.every((x) => x !== null) ? out.join(sep(locale)) : null;
}

// 旧详情一句一种写法，逐句翻译；翻不了的句子保留原文，不让一句坏的拖累整条。
function legacyLines(locale: Locale, text: string, one: (item: string) => string | null): string {
  return text
    .split("；")
    .map((item) => one(item) ?? item)
    .join(sep(locale));
}

function legacyDetail(locale: Locale, code: string, text: string): string {
  let m: RegExpMatchArray | null;
  switch (code) {
    case "object.delete":
      if ((m = text.match(/^连目录下的对象一起删，共 (\d+) 个$/))) {
        return translate(locale, "连目录下的对象一起删，共 {n} 个", { n: m[1] });
      }
      break;
    case "bucket.delete":
      if (text === "只删空桶") return translate(locale, "只删空桶");
      if (text === "强制删除，连同桶内全部对象") return translate(locale, "强制删除，连同桶内全部对象");
      break;
    case "bucket.update":
      return legacyLines(locale, text, (item) => {
        let hit = item.match(/^公开读：(true|false)$/);
        if (hit) return translate(locale, "公开读：{value}", { value: yesNo(locale, hit[1] === "true") });
        if ((hit = item.match(/^容量配额：(\d+) 字节$/))) return translate(locale, "容量配额：{n} 字节", { n: hit[1] });
        return null;
      });
    case "group.update":
    case "group.delete":
      if ((m = text.match(/^已停用成员名下超出权限的 (\d+) 个密钥$/))) {
        return translate(locale, "已停用成员名下超出权限的 {n} 个密钥", { n: m[1] });
      }
      break;
    case "key.update":
      if ((m = text.match(/^启用：(true|false)(?:，(\S+) 过期)?$/))) {
        let out = translate(locale, "启用：{value}", { value: yesNo(locale, m[1] === "true") });
        if (m[2]) out += translate(locale, "，{time} 过期", { time: localTime(m[2]) });
        return out;
      }
      break;
    case "user.create":
      if (text === "超级管理员" || text === "普通用户") {
        return translate(locale, "角色：{role}", { role: roleText(locale, text) });
      }
      if ((m = text.match(/^(超级管理员|普通用户)，授权 (.+)$/))) {
        const list = legacyGrants(locale, m[2]);
        if (list !== null) {
          return [translate(locale, "角色：{role}", { role: roleText(locale, m[1]) }), grantsLine(locale, list)].join(sep(locale));
        }
      }
      break;
    case "key.create":
      if ((m = text.match(/^([^，]+)，授权 (.+)$/))) {
        const list = legacyGrants(locale, m[2]);
        if (list !== null) return translate(locale, "{name}，授权 {grants}", { name: m[1], grants: list });
      }
      break;
    case "user.update":
      return legacyLines(locale, text, (item) => {
        let hit = item.match(/^角色：(超级管理员|普通用户)$/);
        if (hit) return translate(locale, "角色：{role}", { role: roleText(locale, hit[1]) });
        // 旧代码在授权清空时只留了「授权」两个字
        if (item === "授权") return grantsLine(locale, "");
        if ((hit = item.match(/^授权，授权 (.+)$/))) {
          const list = legacyGrants(locale, hit[1]);
          if (list !== null) return grantsLine(locale, list);
        }
        if ((hit = item.match(/^已停用其名下超出权限的 (\d+) 个密钥$/))) {
          return translate(locale, "已停用其名下超出权限的 {n} 个密钥", { n: hit[1] });
        }
        if ((hit = item.match(/^停用（同时停用名下 (\d+) 个密钥）$/))) {
          return translate(locale, "状态：已停用") + translate(locale, "（同时停用名下 {n} 个密钥）", { n: hit[1] });
        }
        if (item === "启用") return translate(locale, "状态：已启用");
        return null;
      });
    case "object.copy":
      if ((m = text.match(/^到 (.+)$/))) return translate(locale, "到 {to}", { to: m[1] });
      break;
    case "objects.delete":
      if ((m = text.match(/^共 (\d+) 项，其中目录 (\d+) 个，递归：(true|false)$/))) {
        return translate(locale, "共 {count} 项，其中目录 {folders} 个，递归：{recursive}", {
          count: m[1],
          folders: m[2],
          recursive: yesNo(locale, m[3] === "true"),
        });
      }
      break;
    case "object.upload":
      if ((m = text.match(/^(\d+) 字节$/))) return translate(locale, "{n} 字节", { n: m[1] });
      break;
    case "upload.complete":
      if ((m = text.match(/^(\d+) 片，(\d+) 字节$/))) {
        return translate(locale, "{parts} 片，{n} 字节", { parts: m[1], n: m[2] });
      }
      break;
    case "shareLink.create":
      if ((m = text.match(/^(\w+)，(\S+) 过期$/))) {
        return translate(locale, "{method}，{time} 过期", { method: m[1], time: localTime(m[2]) });
      }
      break;
    default:
      break;
  }
  // 认不出来：原样显示，只把夹在里面的 RFC3339 时间换成本地时间。
  return text.replace(RFC3339, (iso) => formatTime(iso));
}

// 详情列：新记录是 JSON 数据，旧记录是中文句子，两种都按当前语言显示。
export function auditDetail(locale: Locale, action: string, detail: string): string {
  if (!detail) return "";
  let parsed: unknown;
  try {
    parsed = JSON.parse(detail);
  } catch {
    return legacyDetail(locale, codeOf(action), detail);
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return detail;
  if ((parsed as Detail).truncated === true) return translate(locale, "（内容过长，已省略）");
  return structuredDetail(locale, codeOf(action), parsed as Detail) || detail;
}

// 登录记录的失败原因：新记录存代码，旧记录是中文原文，两种都认。
export function loginReason(locale: Locale, reason: string): string {
  switch (reason) {
    case "bad_credentials":
      return translate(locale, "用户名或密码错误");
    case "too_many_attempts":
      return translate(locale, "尝试次数过多");
    case "account_disabled":
      return translate(locale, "账号已停用");
    default:
      // 升级前的记录直接存了中文句子：登记过译文的就翻，没登记的原样显示
      return translate(locale, reason); // i18n-check: raw
  }
}
