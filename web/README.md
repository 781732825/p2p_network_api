# 管理台前端

Vite + Vue 3 + TypeScript + Tailwind CSS + ECharts。

功能全貌（角色、鉴权、群组生命周期、WS、统计字段语义）见
[docs/11-admin-console.md](../docs/11-admin-console.md)。本文件只讲**怎么干活**。

## 构建

```bash
# 在仓库根目录
scripts/build-ui.sh
```

产物输出到 `pkg/server/web/dist/`，**该目录需要提交进仓库**：
`go build` 不依赖 Node，CI 会重跑 `npm run build` 并比对 `git diff`，
不一致直接失败（否则线上跑的是旧界面）。

## 开发

```bash
cd web
npm ci
npm run dev     # 默认 5173，需把 /api 与 /ws 代理到运行中的服务器
```

`vite.config.ts` 里配了 dev 代理；改服务器地址改那里，不要在源码里写死 IP。

## 目录

```
src/
  lib/           api.ts（HTTP 客户端）· ws.ts · store.ts · usePolling.ts · echarts.ts（按需注册）
  components/    AppShell · Chart · StatCard · DarkToggle · usePagedFilter
  views/
    LoginView.vue          角色选择登录（系统管理员 / 群组管理员）
    admin/                 系统管理员：总览、群组、设备、文件、事件、指标、配置
    group/                 群组管理员：概览（节点/文件）、安全
  router.ts                 history 路由 + 按 meta.role 的守卫
```

## 关键约定

- **HTTP/HTTPS 自适应**：所有请求用相对路径，WS 协议由 `location.protocol` 推导。
  写死 `ws://` 会在 HTTPS 页面下静默失败。
- **WS 不替代轮询**：WS 连不上时静默降级，`usePolling` 始终在跑。
  反代/防火墙阻断 Upgrade 是常态。见 [docs/11 §7](../docs/11-admin-console.md#7-websocket-实时通道)。
- **退出必须先调服务端**：`POST /api/logout` 或 `POST /api/group/logout`。
  只清 `localStorage` 会让 token 在服务端继续有效到 24h 过期（安全语义，不是 UX 细节）。
- **两套凭据互不替代**：系统 token 与群组 token 按角色分键存储（`store.ts`）；
  群组页面不能复用系统 token。
- **移动端**：表格在 `md` 断点以下切换为卡片列表；侧栏变抽屉。
- **ECharts 按需引入**：只注册用到的图表与组件（`lib/echarts.ts`），全量引入约 1MB。
- **统计字段**：`files_bytes`（字节）与 `files_chunks`（块数）不是一回事；
  `storage` 是 `files_bytes` 的旧别名。见 [docs/11 §6](../docs/11-admin-console.md#6-统计字段语义易错)。

## 改了之后

1. `scripts/build-ui.sh` 并提交 `pkg/server/web/dist/`。
2. 新增页面要同步 `router.ts` 与侧栏导航，并更新 [docs/11 §8](../docs/11-admin-console.md#8-前端-web)。
3. 新增/改动调用的 API 端点 → 更新 [docs/05 §3](../docs/05-api-surface.md#3-http-接口) 与 [docs/11 §3](../docs/11-admin-console.md#3-路由全貌)。
4. `python scripts/check-docs.py` 确认路由与文档对账通过。
