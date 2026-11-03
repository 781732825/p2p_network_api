# 11 · 管理台（系统管理员 + 群组管理员）

本文件回答：管理台由哪些部分组成、两个角色各自能做什么、鉴权会话如何流转、前端如何构建与降级。
HTTP 的字段级契约见 [05-api-surface.md §3](05-api-surface.md#3-http-接口)，本文只写**结构与规则**。

---

## 1. 两套角色

| 角色 | 登录入口 | 凭据作用域 | 能看/能做什么 |
|---|---|---|---|
| 系统管理员 | `POST /api/login`（`admin_password`） | 全局（无前缀） | 全部设备、全部群组、swarm 全局视图、配置读写、重启、清理 |
| 群组管理员 | `POST /api/group/login`（群组管理密码） | `group:<群组名>` | **仅本群组**的节点、文件、P2P 流量；改本群组密码 |

两套会话**互不替代**：群组 token 打不开 `/api/devices`，系统 token 也不出现在 `/ws/group` 的订阅名单里。
作用域在签发时写入会话记录，鉴权中间件按前缀判定（`pkg/server/session_store.go`、`web.go groupAuth`）。

> **凭据不落到客户端磁盘**：token 只在浏览器 `localStorage`（按角色分键）；CLI 每次调用重新登录，不落盘。
> 见 [04-features.md](04-features.md) F-85。

---

## 2. 后端文件划分

| 文件 | 职责 |
|---|---|
| `pkg/server/web.go` | 路由总挂载（`mountWebRoutes`）、系统 token 鉴权、登录防爆破、公开端点限流、`/api/*` 系统管理端点、SPA 回退 |
| `pkg/server/webgroup.go` | 群组管理端点：创建/登录/登出/概览/节点/文件/删文件/改密码/安全密码恢复/改安全密码 |
| `pkg/server/webadmin.go` | 系统管理员对群组的运维：列表/禁用/启用/删除/强制重置密码/改备注 |
| `pkg/server/session_store.go` | **统一管理会话存储**（系统与群组），持久化到群组 SQLite；`RevokeAll` / 按作用域吊销 |
| `pkg/server/ws.go` | WebSocket 实时通道：一次性票据、两个 hub、连接上限、Origin 校验 |
| `pkg/server/tls.go` | 原生 TLS（HTTPS/WSS），`tls_cert` + `tls_key` 同时配置即启用 |
| `pkg/server/groupstore`（`pkg/groupstore`） | 群组实体 + 群组凭据的 SQLite 存储（`modernc.org/sqlite`，纯 Go） |

### 2.1 会话不在进程内（重要变化）

早期实现把系统管理 token 放在 web.go 的包级 `tokens map[string]time.Time`。现在**统一**为
`sessionStore`，与群组会话同表同锁：

| 项 | 现值 |
|---|---|
| 存储 | 群组 SQLite（与群组同一库文件） |
| 有效期 | 24 小时 |
| 系统管理员会话 | 作用域为空字符串；`POST /api/logout` 只吊销当前会话 |
| 群组会话 | 作用域 `group:<name>`；该群组被禁用/删除/重置密码时**按作用域批量吊销** |
| 服务器重启 | `Run` 的重启分支显式 `RevokeAll()`，跨实例幽灵会话不存在 |
| 数据库不可用 | 群组管理端点 503；**信令与 tracker 照常**（降级而非瘫痪） |

**为什么持久化**：群组管理员需要跨服务器重启保持登录（运营场景），而"重启即全部退出"与
"按作用域吊销"无法在纯内存结构上同时做好。系统管理员会话共用同一张表，避免两套代码。

### 2.2 SQLite 库文件

| 项 | 说明 |
|---|---|
| 路径 | 配置 `group_db`；留空 = `config.json` 同目录 `groups.db`；`":memory:"` = 不落盘 |
| 打开时机 | **惰性**：首次用到群组功能才建文件。不用群组的部署不该凭空多一个库文件 |
| 健康检查 | `/healthz` 恒 200（含 `group_storage` 字段）；`/healthz?ready=1` 降级时 503 |
| 失败语义 | 只告警不阻断：磁盘库打不开 → 降级到内存库（`Memory()==true`），信令/打洞/tracker 全部不受影响；准入临时 fail-open |
| 降级可见性 | 三处出口：`/api/admin/groups` 的 `memory_mode`、`/api/group/exists` 的 `storage_degraded`+`allow_reason`、管理台群组页顶部横幅 |
| 生命周期 | **惰性打开**（首次用到群组功能才建文件）；**关服只关句柄，不删库** |
| 内存模式 | 打开失败时 `groupstore` 退回内存模式并打印「重启后群组与管理员凭据全部丢失」 |
| 迁移 | 启动时 `migrateLegacyGroups` 把 `swarm_group_keys` 白名单导入（幂等、不覆盖既有凭据） |
| schema 版本 | `schemaVersion = 2`，`migrate()` + `migrateColumns()` 兼容升级 |

> **关服不删库**：`closeGroupStore()` 只关闭 SQLite 句柄，**不删除**库文件。
> 早期版本会在关闭后 `os.Remove` 库文件（为让 `t.TempDir()` 清得掉），
> 结果是任何一次正常停止（SIGTERM / 管理台重启 / `Run` 返回）都静默丢失全部群组。
> 回归测试 `TestCloseGroupStoreKeepsDatabaseFile` 盯住这条链路。
>
> **仍建议给 `group_db` 配绝对路径**：相对路径基于进程工作目录（systemd 下可能是 `/`），
> 升级/重启时可能落到另一个目录。这是部署规范，不是代码缺陷。
> 见 [08-invariants-and-traps.md §群组 5/8](08-invariants-and-traps.md)。

---

## 3. 路由全貌

### 3.1 系统管理员（`auth`）

`/api/logout`、`/api/overview`、`/api/devices`、`/api/device/{delete,kick,unban}`、`/api/events`、
`/api/metrics`、`/api/p2p-stats`、`/api/swarm/{files,delete,clear}`、`/api/config`、`/api/config/save`、
`/api/cleanup`、`/api/restart`，以及 `/api/admin/group/{disable,enable,delete,reset-password,note}` 与 `/api/admin/groups`。

### 3.2 群组管理员（`groupAuth`）

`/api/group/{logout,overview,nodes,files,file/delete,password,security}`。

### 3.3 公开端点（`publicLimit`，同 IP 60 次/分）

`/api/login`、`/api/group`、`/api/group/exists`、`/api/group/create`、`/api/group/login`、
`/api/group/recover`、`/api/security`、`/api/ws-ticket`。
`/healthz` 无鉴权也不限流（供 LB/k8s probe）。

完整字段语义见 [05-api-surface.md §3](05-api-surface.md#3-http-接口)。

---

## 4. 群组生命周期

```
创建  ① 取验证码  GET  /api/group/captcha            → {challenge, question}
       ② 提交创建  POST /api/group/create {name,note,create_key,
                                          captcha_id,captcha_answer,
                                          admin_password?,security_password?}
                    → {group, generated, admin_password?, security_password?}
   │
   ├─ 登录  POST /api/group/login {group, password}     → token（作用域 group:<name>）
   ├─ 恢复  POST /api/group/recover {group, security_password} → 新 admin_password
   │        失败文案统一"群组名或安全密码错误"（防枚举）；成功后该群组全部会话立即失效
   └─ 系统管理员兜底  POST /api/admin/group/reset-password {group}
            不需要安全密码——两个密码都丢失时的最后手段
```

### 4.1 创建群组的两种密码模式

管理台「群组 → ＋新建群组」提供完整表单（群组名 / 备注 / 管理密码 / 安全密码 /
确认安全密码 / 创建密钥 / 验证码），**无需客户端调 API 即可建群**。

| 模式 | 请求 | 响应 | 强度 |
|---|---|---|---|
| **自选密码** | 传 `admin_password` + `security_password` | `generated:false`，**不回显** | 由用户决定（下限 8 位） |
| **服务器生成** | 两个都不传 | `generated:true`，回显两个 32 位随机串 | 最高（字母表 31 字符、长度 32） |

**为什么不回显用户自选的密码**：用户自己知道，没必要在响应里多留一份明文——
响应会进浏览器缓存、开发者工具、容器日志。只有服务器生成的密码必须回显，
否则它交付的那一刻就永久丢失了（服务器只存哈希）。

**密码约束**（服务端与前端双重校验）：

| 约束 | 理由 |
|---|---|
| 各 ≥ 8 位 | 与 `ErrWeakSecurity` 的口径一致 |
| 两者不得相同 | 相同则"安全密码仅用于恢复、不能登录"的隔离意义消失 |
| 要么都给、要么都不给 | 只给一个是常见手误，明确报错而不是静默走生成路径 |

### 4.2 验证码（人机校验）

`/api/group/create` 是**公开端点**（第一次用的人还没有账号），
仅靠静态 `group_create_key` 挡不住"密钥泄漏后无限制批量建群"。

| 属性 | 值 | 理由 |
|---|---|---|
| 形式 | 算术题（`37 + 58 = ?`） | 不引入图像库/字体；对本项目的滥用模型足够 |
| 一次性 | 验证后立即销毁（无论对错） | **否则 1000 种答案变成可爆破** |
| TTL | 3 分钟 | 够人操作，不够脚本囤题 |
| 绑定 | 提交时的 IP 必须与取题时一致 | 防"自己解题、把 id+答案给别人批量用" |
| 单 IP 并发 | 32 个 | 防一个来源打满 challenge 表（全局上限 4096） |

> **校验顺序**：验证码 → 创建密钥 → 密码约束 → 名称合法性 → 重名。
> 验证码排最前：未过闸的请求不应消耗密钥比对、数据库写入与事件记录。
>
> 前端在**创建失败后会重取验证码**——已消耗的 challenge 不能让用户原地重试。

**准入校验**（`enforce_group_exist`，默认 true）：客户端加入群组前打 `GET /api/group/exists?qz=`，
返回 `{allowed, allow_reason, registered, enforce, storage_degraded}` ——
**只返回布尔值与原因码**，不泄漏群组列表。
关闭该项 = 回到"任意字符串都是群组"的旧行为（含升级安全网，见
[10-upgrade-migration.md](10-upgrade-migration.md)）。

**群组创建准入**（`group_create_key`）：非空时 `/api/group/create` 必须携带匹配的 `create_key`。
留空 = 任何人可创建，存在**群组名抢注**风险，公网部署应配置。
验证码是第二道闸，不能替代它。

---

## 5. 系统管理员对群组的运维

| 操作 | 端点 | 语义 |
|---|---|---|
| 列表 | `GET /api/admin/groups?q=` | 名称/备注过滤；每条带运行期统计 `nodes/online/files/files_size/p2p_upload/p2p_download` |
| 禁用 | `POST /api/admin/group/disable` | 客户端无法再加入；**立即吊销该群组全部会话**；登记数据保留 |
| 启用 | `POST /api/admin/group/enable` | 恢复 |
| 删除 | `POST /api/admin/group/delete` | **不可逆**：删记录 + 该群组全部 swarm 登记 + 会话。**不触碰节点磁盘** |
| 强制重置 | `POST /api/admin/group/reset-password` | 返回新管理密码 |
| 改备注 | `POST /api/admin/group/note` | 备注只是运营标注，不参与鉴权 |

**删除不删数据**：服务器从不接触节点磁盘。删除群组后，节点上已下载的文件、仍在本机做种的
登记都会保留——但失去群组准入后无法再被同群组节点发现。

---

## 6. 统计字段语义（易错）

`/api/group/overview` 与 WS 快照**同名字段同语义**（`TestWSGroupSnapshotFieldParity`）：

| 字段 | 单位 | 说明 |
|---|---|---|
| `files_bytes` | **字节** | 该群组登记内容的总字节数 |
| `files_chunks` | **块数** | 总块数（256KB/块） |
| `files` | 个 | 文件数 |
| `storage` | 字节 | 与 `files_bytes` 同义，**兼容旧调用方**；新代码一律用 `files_bytes` |

> 历史坑：`storage` 曾被误当作"块数"展示，`files_bytes`/`files_chunks` 的引入就是为了消除歧义。
> 见 [04-features.md](04-features.md) F-82。

时间字段统一约定：同时给绝对时间 `*_ts`（Unix 秒）与相对秒；`file_key` 与 `sha256` 是**同一值**，
命名差异只为语义清晰。见 [05-api-surface.md §2.5](05-api-surface.md#25-json-字段约定)。

---

## 7. WebSocket 实时通道

| 端点 | 频道 | 推送 |
|---|---|---|
| `GET /ws/admin?ticket=` | 系统管理员 | `{type:"snapshot", data:{overview, devices}}` |
| `GET /ws/group?ticket=` | 群组管理员 | **仅本群组**的元数据 + 计数 + 明细 |

**群组快照字段**（与 `/api/group/overview` 同名同类型，逐字段有测试守住）：

| 字段 | 类型 | 说明 |
|---|---|---|
| `group` / `note` / `created_at` / `created_by` | 标量 | 群组元数据（静态，但一并推送以保证快照可完整替代 HTTP 概览） |
| `nodes` / `files` / `online` | **数量** | 与 HTTP 概览一致 |
| `files_bytes` / `files_chunks` / `storage` | 数量 | `storage` 是 `files_bytes` 的兼容别名 |
| `p2p_upload` / `p2p_download` | 数量 | 本群组 P2P 流量 |
| `node_list` / `file_list` | **数组** | 明细，对应 `/api/group/nodes` 与 `/api/group/files` |

> **曾经的缺陷**：`nodes` / `files` 被发成**数组**，而 HTTP 概览里它们是**数量**。
> 前端一旦把快照接到概览卡，"共享文件 N"就变成一串对象、所有计算字段变 `NaN`。
> 明细已改名 `node_list` / `file_list`。回归测试：`TestWSGroupSnapshotFieldTypesMatchHTTP`。

**快照接入方式（两种，不要混用）**：

| 视图 | 方式 | 原因 |
|---|---|---|
| 群组概览 | `usePolling(..., groupSnapshot, mapSnapshot)` **整块替换** | 群组快照是 HTTP 概览的**超集**，同名同类型 |
| 系统总览 | `watch(adminSnapshot)` **定点更新** `total`/`online`/`uptime` | admin 快照是 HTTP 的**子集**（无 `mem_mb`/`goroutines`/`upload_next_reset`）；整块替换会让这些字段变 `undefined` |
| 设备 / 群组 / 文件页 | **不接 WS** | 快照里是精简列表（设备无 `addr`/`key`/`nat`/`uploaded`），且无按群组的统计 |

> 变更检查点：改 WS 快照字段时，必须同时改 HTTP 对应端点并跑
> `TestWSGroupSnapshotFieldTypesMatchHTTP`——名字一致但类型不同同样会静默出错。

**票据流程**：`POST /api/ws-ticket`（带 `X-Auth-Token` 或 `X-Group-Token`）→ `{ticket, channel, expires_in}`。

| 约束 | 值 | 理由 |
|---|---|---|
| 票据有效期 | 60s | 浏览器 WS 无法设自定义头；长期 token 放 URL 会进访问日志 |
| 一次性 | 用后即焚 | 防重放/日志泄漏 |
| 心跳 / pong 超时 | 25s / 75s | 小于常见 LB 空闲超时 |
| 每连接队列 | 8 帧 | **慢客户端直接断开**，绝不阻塞广播循环 |
| 连接上限 | 全局 200 / 单 IP 10 | 防连接耗尽 |
| Origin 校验 | 拒绝跨站 | 浏览器不对 WS 实施同源策略；无 Origin 的 CLI 放行 |
| 推送节拍 | 复用 `gcLoop` 的 30s | 人工观察场景，更高频只费电 |

**WS 不替代轮询**：前端 `usePolling` 始终在跑，WS 连不上时静默降级。
反代/防火墙阻断开级是常态，把 WS 当唯一数据源会导致"页面空白"。

---

## 8. 前端（`web/`）

Vite + Vue 3 + TypeScript + Tailwind CSS + ECharts（按需注册）。

```
web/src/
  lib/          api.ts（HTTP 客户端）· ws.ts · store.ts · usePolling.ts · echarts.ts（按需注册）
  components/   AppShell · Chart · StatCard · DarkToggle · usePagedFilter
  views/
    LoginView.vue            角色选择登录（系统管理员 / 群组管理员）
    admin/                   AdminLayout + Overview / Groups / Devices / Files / Events /
                             Metrics / P2PStats / Config
    group/                   GroupLayout + Overview / Security
web/test/                    api.test.ts（鉴权头/401/426 语义）· ws.test.ts（退避与降级）
```

**构建**：`scripts/build-ui.sh` → 产物输出 `pkg/server/web/dist/`，**该目录必须提交进仓库**。
`go build` 不依赖 Node；CI 会重跑 `npm run build` 并比对 dist，不一致即失败
（否则线上跑的是旧界面）。见 [06-build-test-release.md](06-build-test-release.md)。

**SPA 回退**：前端用 history 路由，`/` 之外的非 `/api/*`、非 `/swarm/*` 路径一律回退到 `index.html`
（`spa_test.go` 覆盖）。静态资源 `/assets/*` 与 `dist` 一起 `go:embed` 进二进制，离线可用。

**前端测试**：`npm test`（vitest，31 个用例）只测**纯逻辑**——
`lib/api.ts` 的鉴权头按角色选择、401 清凭据并全局跳转（原本无凭据时不跳，
避免登录页刷新循环）、426 不清凭据（那不是会话失效）；
`lib/ws.ts` 的指数退避、抖动上限、票据失败时安静降级、`close()` 后不再重连；
`fmtBytes`/`fmtAgo`/`bitmapBits` 的边界（1024 而非 1000、0 秒不是 "-"、非法 base64 返回 0）。

不测渲染：管理台是内部工具，UI 改一版就变，维护成本高于收益。
但上面这些错了的表现是"界面照常渲染、数据悄悄错"，只有测试能发现。

**关键约定**：

- **HTTP/HTTPS 自适应**：所有请求用相对路径；WS 协议由 `location.protocol` 推导（`wss:` / `ws:`）。
- **移动端**：`md` 断点以下表格切卡片列表、侧栏变抽屉。
- **ECharts 按需**：只注册用到的图表，全量引入约 1MB。
- **退出必须先调服务端**：只清 `localStorage` 会让 token 在服务端继续有效到过期（F-81）。

---

## 9. 变更检查点

| 你改了 | 必须同步 |
|---|---|
| 新增/删除 HTTP 路由 | 05 §3、02 §9.1、本文件 §3、（客户端接口则）API.md §4 |
| 改鉴权作用域/有效期 | 本文件 §1/§2.1、05 §3.1、03 §13.1 |
| 改群组生命周期（创建/恢复/准入） | 04 台账、本文件 §4、05 §3.3、10-upgrade-migration |
| 改统计字段名或单位 | 本文件 §6、05 §2.5/§3.3、04（F-82 类）、前端 `lib/api.ts` |
| 改 WS 约束 | 本文件 §7、05 §3.3「WebSocket 通道」 |
| 改前端目录或构建方式 | 本文件 §8、`web/README.md`、06「管理台前端构建」 |
| 新增管理台页面 | `web/src/router.ts` → 构建 → 提交 `dist` → 本文件 §8 |
| 改 SQLite 存储/schema | 本文件 §2.2、07 §10「群组数据库」、10-upgrade-migration |
