# P2P 文件加速下载 — 设计方案 v2（简化版，待评审）

> 状态：设计稿，评审通过后实施。
> 核心思路（三句话）：
> 1. **服务器不存文件**——p2pserver 只做"登记中心"：记录谁下载过什么文件的哪些块，以及供下载的同伴列表。
> 2. **文件数据只有两个来源**：① HTTP 源（用户自己现有的下载地址，如更新服务器）；② 其他已下载的客户端（P2P 互传）。
> 3. **下载策略**：能从 P2P 拿到的块走 P2P（省 HTTP 源流量）；P2P 拿不到的块自动 HTTP 兜底。对应用完全无感知。

---

## 1. 角色分工

```
              ┌──────────────────────────────┐
              │   p2pserver（只做登记，不存文件）│
              │   · 块哈希表登记                │
              │   · 谁有什么块的位图             │
              │   · 下载同伴列表（peer 列表）     │
              │   · P2P 流量统计 → Web 管理台    │
              └──────────────┬───────────────┘
        登记进度/查同伴(HTTP) │  分发同伴列表
       ┌─────────────────────┼─────────────────────┐
       ▼                     ▼                     ▼
   客户端 A ◄═══ P2P 互传块 ═══► 客户端 B
       │                     │
       └──────► HTTP 源 ◄────┘   （用户自己的下载地址，如 update.example.com/v2.3.bin）
              首个下载者从这里拿全量；
              后续下载者优先 P2P，缺块 HTTP 兜底
```

| 角色 | 职责 |
|---|---|
| HTTP 源 | 用户已有的任意支持 Range 的下载地址，**框架不要求改造它** |
| p2pserver | 登记中心：块哈希表、peer 位图、peer 列表、流量统计。**不存储/转发任何文件数据** |
| 客户端 | 下载者 + 分享者：边下边登记，已完成的块向其他 peer 供出 |

## 2. 下载流程

**首个下载者（tracker 上还没有这个文件的任何记录）：**

```
1. HTTP 顺序下载（Range 分块，块大小默认 256KB）
2. 每完成一块：计算块 SHA-256 → 向 p2pserver 登记（"文件F 我有块0,1,2,3"）
3. 全部完成：登记整包 SHA-256 → 这个文件在 swarm 里"全量可用"
```

**后续下载者（tracker 已有记录）：**

```
1. 向 p2pserver 查询：文件 F 的块哈希表 + 当前有哪些 peer（各自有什么块）
2. 计算自己的缺块集合
3. 循环：缺块 → 优先从有该块的 peer P2P 拉取
        → peer 拉不到 / 都忙 / 超时 → HTTP Range 兜底
4. 全部完成 → 整包校验（可选）→ 完成
```

**效果**：第 2 个下载者开始，HTTP 源流量大幅下降；n 个客户端时 HTTP 源流量 ≈ 全量的 1/n（其余走 P2P）。

## 3. 群组（GroupKey）

- 调用方在下载任务里指定一个**群组密钥 GroupKey**（一个字符串，随应用分发）。
- 同一 GroupKey = 同一群组：只有持相同 GroupKey 的客户端能互相建立 P2P 连接、能向 tracker 登记/查询。
- 用途：① peer 间握手认证（替代设备 KEY 的角色，复用现有握手协议）② tracker 登记接口的鉴权（HMAC 请求头）③ 会话加密。
- p2pserver 在 config.json 里配置接受的 GroupKey（可多个）。

## 4. 登记协议（客户端 ↔ p2pserver，HTTP）

p2pserver 的 Web 端口新增 `/swarm/*` 接口，鉴权方式为请求头带 `HMAC(GroupKey, body)`：

| 接口 | 方向 | 说明 |
|---|---|---|
| `POST /swarm/register` | 客户端→服务器 | 登记清单（首下者）：文件标识、大小、块大小、各块 SHA-256 |
| `POST /swarm/announce` | 客户端→服务器 | 持续登记：文件标识 + 我拥有的块位图 + 我的节点 ID（供 P2P 连接）|
| `GET /swarm/peers` | 客户端→服务器 | 查询：该文件的 peer 列表（节点 ID + 各自块位图）|
| `GET /swarm/manifest` | 客户端→服务器 | 查询：块哈希表（无记录则说明自己是首下者）|

- 文件标识 = 下载 URL（同 URL 即同文件，天然去重）。
- 登记的节点 ID 是客户端自身的 P2P 节点 ID——同伴之间用现有打洞/回退机制建立连接（无需改造）。

## 5. peer 间数据传输

- 同伴双方都是本框架的在线节点（有自己的 ID 且已在 p2pserver 上线）。
- 连接方式：**复用现有 Connect 流程**，区别仅是握手密钥用 GroupKey（服务器端对 swarm 连接免设备 KEY 校验、改为校验群组成员资格）。
- 块请求/响应走会话上的专用通道（复用现有 RUDP 多通道）。
- 每块传完即校验登记过的块哈希，坏块丢弃重拉。

## 6. 限速

| 项 | 默认 | 配置方式 |
|---|---|---|
| 上传限速 | 不限 | 库 API `node.SetUploadLimit(bytesPerSec)`，0=不限 |
| 下载限速 | 不限 | 库 API `node.SetDownloadLimit(bytesPerSec)`，0=不限 |
| 粒度 | — | 每节点全局一个令牌桶（所有 swarm 会话共享），只作用于 swarm 流量 |

实现：令牌桶按字节发放，块收发处计量等待。普通 P2P 文件互传（SendFile）不受限速影响。

## 7. Web 管理台（服务器端）

新增"文件共享"页：

- **文件列表**：文件标识、大小、块数、已登记 peer 数、各 peer 的块位图概览
- **流量统计**：P2P 累计上传/下载字节、HTTP 兜底次数（对应"总流量诸如此类的数据"）
- **在线分享者**：哪些节点当前在供块

统计来源：tracker 登记数据 + 各 peer 在 announce 时上报的收发计数。

## 8. 库 API 草图

```go
// 下载单个文件（自动判断：tracker 有记录走 P2P 优先，无记录 HTTP 全量下载并登记）
task, err := node.DownloadFile(&p2p.DownloadTask{
    URL:        "https://your-cdn.com/update/v2.3.bin", // HTTP 源
    GroupKey:   "your-group-secret",                     // 群组密钥
    OutputPath: "./v2.3.bin",
    ChunkSize:  262144,                                  // 可选，默认 256KB
    SHA256:     "…",                                     // 可选：整包校验
    OnProgress: func(p p2p.DownloadProgress) { … },      // 已完成块/字节/速度/来源占比
    OnComplete: func(err error) { … },
})

// 多文件 / 文件列表
task, err := node.DownloadFiles(&p2p.DownloadTask{
    GroupKey:  "…",
    Files:     []p2p.FileItem{{URL: "…", OutputPath: "…"}, {URL: "…"}},
    ...
})

// 限速（0 = 不限速，默认）
node.SetUploadLimit(0)
node.SetDownloadLimit(2 << 20) // 2MB/s

task.Pause() / task.Resume() / task.Cancel()
```

## 9. 服务器端改动清单

| 项 | 说明 |
|---|---|
| swarm 登记表 | 内存 + 落盘（文件标识 → 块哈希表 / 节点位图 / 收发计数）|
| `/swarm/*` HTTP 接口 | 登记与查询（GroupKey HMAC 鉴权）|
| swarm 连接协调 | CONNECT 流程增加 swarm 模式（免设备 KEY 校验，验群组成员资格）|
| Web 管理台 | "文件共享"页 + 流量统计 |
| config.json | 新增 `swarm_group_keys`（接受的群组密钥列表）|

客户端框架改动集中在：`pkg/swarm`（新包：任务/调度/登记/限速）+ `pkg/api`（DownloadFile 等门面）+ `pkg/session`（握手密钥来源参数化，一处小改）。

## 10. 实施分期

| 阶段 | 内容 | 验收 |
|---|---|---|
| M1 | 登记协议 + 首下者 HTTP 下载与登记 + 单文件下载（HTTP 兜底为主，P2P 拉块）+ 上传/下载限速 | 2 进程：B 从 A 拉到全部块，HTTP 源零二次请求；限速生效 |
| M2 | 多文件列表 + 断点续传（状态文件）+ 管理台文件共享页 | 中断重启续传；管理台可见 peer 分布与流量 |
| M3 | （可选）整数好后的整包校验强化、坏 peer 拉黑、多任务并发调度优化 | — |

## 11. 与之前方案（v1）的差异

| v1（已废弃） | v2（本方案） |
|---|---|
| 服务器内置 HTTP 源站/种子 | **HTTP 源由调用方提供**，服务器只登记 |
| 服务器签发下载票证 | 群组密钥（GroupKey）一步到位 |
| 复杂块调度（稀有度/并发矩阵） | 顺序偏向 + HTTP 兜底，简单直接 |
