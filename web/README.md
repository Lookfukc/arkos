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

## 结构

```
src/
  api/          请求封装（index.ts 拦截器：带令牌、401 时静默续期）与各业务 service
  components/   登录守卫、上传面板、预览、头像等通用组件
  container/    登录后的整体布局（侧栏菜单、顶栏、多标签页）
  hooks/        主题、标签页右键菜单、路由查询参数
  pages/        各页面：概览、存储桶、文件浏览、访问密钥、管理员、登录记录、操作记录、个人中心
  router/       路由表（菜单也是这几项，写死在这里）
  stores/       登录态（zustand，存 sessionStorage）与上传队列
  types/        接口数据类型，字段名与后端 JSON 一一对应
  utils/        上传调度（小文件直传、大文件分片、失败重试）、拖拽、时间与大小格式化
```

## 约定

- 控制台只有「管理员」一种身份，不分角色、不做按钮级权限；能登录就能做所有管理操作。
- 登录态存在 `sessionStorage`：关掉标签页就要重新登录。
- 首次登录或被重置密码后，必须先改密码才能继续使用。
