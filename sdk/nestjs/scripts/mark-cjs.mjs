// CommonJS 产物放在 "type": "module" 的包里，需要自己的 package.json 声明模块类型，
// 否则 Node 会把 dist/cjs 下的 .js 当成 ES 模块去解析。
import { mkdirSync, writeFileSync } from "node:fs";

mkdirSync("dist/cjs", { recursive: true });
writeFileSync("dist/cjs/package.json", JSON.stringify({ type: "commonjs" }, null, 2) + "\n");
console.log("wrote dist/cjs/package.json");
