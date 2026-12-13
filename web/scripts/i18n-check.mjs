// 控制台文案自查：代码里用 t("中文原文") / tr("中文原文") / translate(locale, "中文原文") 取的文案，
// 是否都在英文表（src/i18n/messages.ts 的 en-US）里登记过。
// 漏登记的文案在英文界面会直接显示中文——这个脚本把它们列出来，提交前跑一次。
//
//   npm run i18n:check        有问题时退出码为 1
//
// 查三类问题：
//   1. 用到了但没登记英文译文；
//   2. 语义 key（如 common.refresh）没登记中文；
//   3. 英文译文里的单复数写法不对（见下）。
// 文案参数不是字面量的调用（t(变量)）会尽量拆开核对：查本文件顶层小表、二选一里的字面量都算查过；
// 实在看不出来源的列在「动态 key」里，要改写法或者人工确认。
// 确实是原样透传的旧文案（登记过译文就翻、没登记就原样显示），在那一行行尾写 // i18n-check: raw，脚本只提示不报错。
import ts from "typescript";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const CJK = /\p{Script=Han}/u;
const rel = (p) => path.relative(root, p).split(path.sep).join("/");

// 读两张表：messages.ts 里的对象字面量，第一层是语言，第二层是「原文 → 译文」。
const source = ts.createSourceFile(
  "messages.ts",
  fs.readFileSync(path.join(root, "src/i18n/messages.ts"), "utf8"),
  ts.ScriptTarget.Latest,
  true,
);
const tables = {};
const enTexts = new Map(); // en-US：原文 → 英文译文（查单复数写法用）
for (const statement of source.statements) {
  if (!ts.isVariableStatement(statement)) continue;
  for (const decl of statement.declarationList.declarations) {
    let init = decl.initializer;
    while (init && (ts.isAsExpression(init) || ts.isSatisfiesExpression?.(init))) init = init.expression;
    if (init && ts.isObjectLiteralExpression(init)) {
      for (const prop of init.properties) {
        if (prop.initializer && ts.isObjectLiteralExpression(prop.initializer)) {
          tables[prop.name.text] = new Set(prop.initializer.properties.map((x) => x.name.text));
          if (prop.name.text === "en-US") {
            for (const entry of prop.initializer.properties) {
              if (entry.initializer && ts.isStringLiteral(entry.initializer)) enTexts.set(entry.name.text, entry.initializer.text);
            }
          }
        }
      }
    }
  }
}
const zh = tables["zh-CN"] || new Set();
const en = tables["en-US"] || new Set();

// 英文有单复数的译文写成「单数 | 复数」，运行时按第一个占位符是不是 1 来选（见 src/i18n/runtime.ts）。
// 两边必须是完整的同一句话，只差一个复数词尾；占位符也必须一致（少写一个，那一半就会丢内容）。
const badPlural = [];
for (const [key, value] of enTexts) {
  const bar = value.indexOf(" | ");
  if (bar < 0) continue;
  const one = value.slice(0, bar);
  const other = value.slice(bar + 3);
  const holes = (s) => (s.match(/\{\w+\}/g) || []).sort().join();
  let head = 0;
  while (head < one.length && head < other.length && one[head] === other[head]) head++;
  let tail = 0;
  while (tail < one.length - head && tail < other.length - head && one[one.length - 1 - tail] === other[other.length - 1 - tail]) tail++;
  const midOne = one.slice(head, one.length - tail);
  const midOther = other.slice(head, other.length - tail);
  if (holes(one) !== holes(other) || !(midOne === midOther || (midOne === "" && /^(s|es)$/.test(midOther)))) {
    badPlural.push(JSON.stringify(key) + "  =>  " + value);
  }
}

const files = [];
(function walk(dir) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, entry.name);
    if (entry.isDirectory()) walk(p);
    else if (/\.tsx?$/.test(p)) files.push(p);
  }
})(path.join(root, "src"));

const used = new Map(); // key → 使用位置
const sourced = []; // 文案参数是动态的，但来源（查本文件的小表、二选一里的字面量）已经核对过
const passthrough = []; // 存下来的旧文案原样透传：登记过译文的会翻，没登记的原样显示（行尾标了 i18n-check: raw）
const dynamic = []; // 文案参数不是字面量、也看不出来源的调用：脚本查不了，要改写法或人工确认
const COMPARISON = new Set([
  ts.SyntaxKind.EqualsEqualsEqualsToken,
  ts.SyntaxKind.ExclamationEqualsEqualsToken,
  ts.SyntaxKind.EqualsEqualsToken,
  ts.SyntaxKind.ExclamationEqualsToken,
]);

for (const file of files) {
  if (rel(file) === "src/i18n/messages.ts") continue;
  const sf = ts.createSourceFile(
    file,
    fs.readFileSync(file, "utf8"),
    ts.ScriptTarget.Latest,
    true,
    /\.tsx?$/.test(file) ? ts.ScriptKind.TSX : ts.ScriptKind.TS,
  );
  const srcLines = sf.text.split("\n");

  // 本文件顶层的「代码 → 中文原文」小表，例如 utils/logText.ts 里的 actions：
  //   const actions: Record<string, string> = { "user.create": "新建用户", … }
  // 查这种表取到的值都在 used 里登记一遍，漏了英文译文一样能查出来。
  const localTables = new Map();
  for (const statement of sf.statements) {
    if (!ts.isVariableStatement(statement)) continue;
    for (const decl of statement.declarationList.declarations) {
      let init = decl.initializer;
      while (init && (ts.isAsExpression(init) || ts.isSatisfiesExpression?.(init))) init = init.expression;
      if (!init || !ts.isObjectLiteralExpression(init) || !ts.isIdentifier(decl.name)) continue;
      const values = init.properties.map((x) =>
        ts.isPropertyAssignment(x) && ts.isStringLiteral(x.initializer) ? x.initializer.text : null,
      );
      if (values.length && values.every(Boolean)) localTables.set(decl.name.text, values);
    }
  }

  const mark = (key, where) => {
    if (!used.has(key)) used.set(key, []);
    used.get(key).push(where);
  };

  // 把动态的文案参数拆到叶子：字面量、查小表、或者认不出来源的东西
  const leaves = (node, out) => {
    if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) {
      out.literals.push(node.text);
      return;
    }
    if (ts.isElementAccessExpression(node) && ts.isIdentifier(node.expression)) {
      const table = localTables.get(node.expression.text);
      if (table) {
        out.tables.push(table);
        return;
      }
    }
    if (ts.isBinaryExpression(node) && COMPARISON.has(node.operatorToken.kind)) return; // 比较用的值不是文案
    if (ts.isConditionalExpression(node)) {
      leaves(node.whenTrue, out);
      leaves(node.whenFalse, out);
      return;
    }
    const children = [];
    ts.forEachChild(node, (child) => children.push(child));
    if (children.length === 0) {
      out.opaque.push(node);
      return;
    }
    for (const child of children) leaves(child, out);
  };

  (function visit(node) {
    // t("…")、tr("…")：第一个参数是文案；translate(locale, "…")：第二个参数是文案
    if (ts.isCallExpression(node) && /^(t|tr|translate)$/.test(node.expression.getText(sf))) {
      const arg = node.arguments[node.expression.getText(sf) === "translate" ? 1 : 0];
      const where = rel(file) + ":" + (sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1);
      const line = where + "  " + node.getText(sf).replace(/\s+/g, " ").slice(0, 110);
      const markedRaw = /[/*]\s*i18n-check: raw/.test(srcLines[Number(where.split(":")[1]) - 1] || "");
      if (arg && (ts.isStringLiteral(arg) || ts.isNoSubstitutionTemplateLiteral(arg))) {
        mark(arg.text, where);
      } else if (arg && ts.isIdentifier(arg) && arg.text === "key") {
        // 转发的包装函数（useI18n 里的 t、组件外的 t）：文案来自调用方，调用方那边会查到
      } else if (arg) {
        const out = { literals: [], tables: [], opaque: [] };
        leaves(arg, out);
        for (const key of out.literals) mark(key, where);
        for (const values of out.tables) for (const key of values) mark(key, where);
        if (out.opaque.length === 0 && (out.literals.length || out.tables.length)) sourced.push(line);
        else if (out.tables.length && out.opaque.every((n) => ts.isIdentifier(n))) {
          // 查小表取文案、末尾兜底一个变量：表里的值都核对过了，认不出的值原样显示
          sourced.push(line + "  （查表；表里没有的值原样显示）");
        } else if (markedRaw) {
          passthrough.push(line);
        } else dynamic.push(line);
      } else {
        dynamic.push(where + "  （没传文案参数）");
      }
    }
    ts.forEachChild(node, visit);
  })(sf);
}

// 中文原文直接当 key 用，所以中文表里没有是正常的；只有「语义 key」（如 common.refresh）才要求两张表都有。
// 纯标点（如句号）靠回落到 key 本身显示，不算。
const missingEn = [...used.keys()].filter((key) => !en.has(key));
const missingZh = [...used.keys()].filter((key) => !zh.has(key) && !CJK.test(key) && /\p{L}/u.test(key));
// 只在英文表里登记、代码里却没人用的译文。
const unusedEn = [...en].filter((key) => !used.has(key));

console.log("用到的文案:", used.size, "| en-US:", en.size, "条 | zh-CN:", zh.size, "条");
console.log(`--- 用到了但 en-US 里没有（${missingEn.length}）---`);
for (const key of missingEn) console.log("  " + JSON.stringify(key) + "  <=  " + used.get(key).join(", "));
console.log(`--- 语义 key 但 zh-CN 里没有（${missingZh.length}）---`);
for (const key of missingZh) console.log("  " + JSON.stringify(key) + "  <=  " + used.get(key).join(", "));
console.log(`--- 文案参数来源看不出，需要人工看一眼（${dynamic.length}）---`);
for (const line of dynamic) console.log("  " + line);
console.log(`--- 英文单复数写法不对（${badPlural.length}）---`);
for (const line of badPlural) console.log("  " + line);
console.log(`--- 动态取文案、来源已核对（${sourced.length}，仅提示）---`);
for (const line of sourced) console.log("  " + line);
console.log(`--- 旧文案原样透传（${passthrough.length}，仅提示）---`);
for (const line of passthrough) console.log("  " + line);
console.log(`--- en-US 里登记了但代码里没用到（${unusedEn.length}，仅提示）---`);
for (const key of unusedEn.slice(0, 40)) console.log("  " + JSON.stringify(key));
if (unusedEn.length > 40) console.log("  …");

if (missingEn.length > 0 || missingZh.length > 0 || dynamic.length > 0 || badPlural.length > 0) process.exitCode = 1;
