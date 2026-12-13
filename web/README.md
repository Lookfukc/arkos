# arkos 控制台

arkos 的管理台前端：React 19 + Vite + TypeScript + Ant Design 6。

它只跟 arkos 的**管理口**（默认 `127.0.0.1:9001`）说话，接口都在 `/api/v1` 下；S3 数据口（默认 `:9000`）是给程序用的，控制台不碰。

## 开发

```bash
npm install
npm run dev        # 页面跑在 http://localhost:5173，/api 转发给本机的 arkos 管理口
```

先在本机把 arkos 跑起来（`go run .`），再启动前端。管理口不在默认地址时，用环境变量指过去：

```bash
ARKOS_CONSOLE_URL=http://127.0.0.1:9101 npm run dev
```

## 构建

```bash
npm run build
```

`build` 先做类型检查（`tsc -b`），再把产物写到 `../internal/console/dist`——这是 Go 的内嵌目录（`internal/console/console.go` 用 `//go:embed all:dist` 打进二进制），所以构建完要**重新编译 Go** 才能在管理口看到新页面。开发时不必每次这样，用上面的 `npm run dev` 就行。

没构建过前端也能编译 Go：管理口照常提供接口，访问页面时提示「控制台页面没有构建进来」。

`build` 脚本最后跑的是 `node scripts/build.mjs`，由它去启动 `vite build`，而不是直接调 vite。原因是 esbuild 在 Windows 上会把较大的中间结果写进系统临时目录再立刻删掉，杀毒软件正在扫描那个文件时构建就失败（`remove ...esbuild-...: Access is denied`，重试几次往往还是失败）。这个脚本把临时目录换到 `node_modules/.tmp`，实测就稳定了。

## 多语言

控制台有中文和英文两套文案，右上角随时切换。写法是「中文原文直接当 key」：

- 组件里用 `const { t } = useI18n()`，写成 `t("删除存储桶")`；带参数写成 `t("共 {n} 条", { n })`。切换语言时组件会自动重新渲染。
- 组件外面（axios 拦截器、工具函数、模块顶部的常量）拿不到 hook，用 `import { t } from "@/i18n/runtime"`。它只反映调用那一刻的语言，不会触发重渲染，所以别在渲染过程中用它拼表格列——列标题请在 `columns` 定义处（组件体内）用 hook 的 `t`。
- 英文译文登记在 `src/i18n/messages.ts` 的 `en-US` 里，一行一条，key 就是那句中文原文。**没登记的文案在英文界面会原样显示中文**，所以加一句文案就要补一行译文。
- 带个数的英文有单复数，译文写成「单数 | 复数」两句完整的话，例如 `"共 {total} 项": "{total} item in total | {total} items in total"`。运行时按第一个占位符是不是 1 来选；竖线两边都要是整句，只能差一个复数词尾。
- 提交前跑 `npm run i18n:check`，三类问题退出码为 1：① 用了但没登记英文的文案；② 英文单复数写法不对（两边不是同一句话、占位符对不上）；③ 文案参数不是字面量、也看不出来源的调用。查本文件顶层小表的值（如 `utils/logText.ts` 的动作代码表）、二选一里的字面量，脚本会拆开核对，不用人工看。确实是从旧记录里原样透传的文案，在那一行行尾写 `// i18n-check: raw`，脚本只提示不报错。

后端的接口提示同理：代码里写中文，英文登记在 `internal/httpx/i18n.go`；控制台每次请求都带 `X-Lang`，服务端按它返回对应语言的提示。新加提示后 `go test ./internal/admin/...` 会检查有没有漏登记英文。

## 结构

```
src/
  api/          请求封装（index.ts 拦截器：带令牌、带语言、401 时静默续期）与各业务 service
  components/   登录守卫、超级管理员路由守卫、上传面板、预览、授权编辑器等通用组件
  container/    登录后的整体布局（侧栏菜单、顶栏）
  contexts/     语言（useI18n）与主题
  hooks/        主题、路由查询参数
  i18n/         messages.ts（两套文案表）与 runtime.ts（组件外取文案、语言订阅）
  pages/        各页面：概览、存储桶、文件浏览、访问密钥、用户组、用户管理、登录日志、操作日志、修改密码
  router/       路由表（菜单也是这几项，写死在这里）
  stores/       登录态（zustand，存 sessionStorage）与上传队列
  types/        接口数据类型，字段名与后端 JSON 一一对应
  utils/        上传调度（小文件直传、大文件分片、失败重试）、拖拽、时间与大小格式化、授权文案、日志文案
```

## 约定

- 分「超级管理员」和「普通用户」两种身份：用户管理、用户组只有超级管理员能进，普通用户只能看到自己有权限的桶和自己的密钥。
- 登录态存在 `sessionStorage`：关掉标签页就要重新登录。
- 首次登录或被重置密码后，必须先改密码才能继续使用。
