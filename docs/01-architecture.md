# 01 · 系统架构

本文回答：系统由什么组成、数据怎样流动、进程内有哪些常驻协程、锁如何划分。
符号引用形如 `pkg/api/api.go:166`（基线提交 `4d9c1a3`）。

---

## 1. 交付形态

| 产物 | 源码入口 | 角色 | 平台 |
|---|---|---|---|
| `p2pserver` | `cmd/p2pserver/main.go` | 信令服务器：发号、KEY 验证、打洞协调、NAT 检测辅助、Web 管理台（系统 + 群组两套角色）、swarm tracker | Windows / Linux / macOS / BSD（CI 矩阵） |
| `p2pnode` | `cmd/p2pnode/main.go` | P2P 客户端 CLI：注册、NAT 检测、打洞/回退、消息、文件、swarm | 同上 |
| `p2p.dll` / `libp2p.so` / `libp2p.dylib` | `cgo/` | C ABI 动态库，供 C/C++/C#/Python/Java/易语言 调用 | Windows（386/amd64）、Linux、macOS |

三者共用同一套 Go 核心（`pkg/`）。`p2pnode` 与 DLL 的差别只是**宿主形态**，协议行为完全一致。

**依赖策略**：协议栈核心**零第三方依赖**——STUN 语义、可靠传输、加密原语、序列化全部用标准库 +
`golang.org/x/crypto`（Argon2id、curve25519）自实现。理由：DLL/移动端体积与审计可控，
协议自研本就要完全掌控字节格式。

例外（有明确理由，新增依赖前请对照此表）：

| 依赖 | 用途 | 为什么不能用标准库自写 |
|---|---|---|
| `modernc.org/sqlite` | 群组/管理员凭据持久化（`pkg/groupstore`） | SQLite 文件格式与 WAL 语义自写不现实；**纯 Go** 实现保持 `CGO_ENABLED=0` 交叉编译 |
| `github.com/gorilla/websocket` | 管理台实时推送 | RFC 6455 握手/分帧/掩码自写易错；仅服务端管理面使用，不进协议栈 |
| `golang.org/x/sys` | 磁盘剩余空间查询（`session/diskfree_*`） | 间接依赖，无平台无关替代 |

---

## 2. 分层结构

```
                      ┌─────────────────────────────────────────────┐
   宿主（CLI / 业务 Go）│ cmd/p2pnode · 业务代码 · cgo 导出层            │
                      └───────────────┬─────────────────────────────┘
                                      │  Go API
                      ┌───────────────▼─────────────────────────────┐
                      │ pkg/api    Node 门面                        │
                      │  StartNode / Connect / Session 集合 / swarm │
                      └──┬────────┬────────┬────────┬───────────────┘
                         │        │        │        │
        ┌────────────────▼─┐ ┌────▼─────┐ ┌▼────────────┐ ┌▼──────────────┐
        │ pkg/signaling    │ │pkg/natdisco│ │pkg/swarm    │ │pkg/tcpunch    │
        │ 信令客户端        │ │NAT/打洞     │ │清单/调度/限速│ │TCP 直连回退   │
        └────────┬─────────┘ └─────┬─────┘ └──────┬──────┘ └───────┬──────┘
                 │                 │              │                │
                 │        ┌────────▼──────────────▼────────────────▼───────┐
                 │        │ pkg/session  加密会话：握手/心跳/多通道/文件    │
                 │        └────────┬───────────────────────┬─────────────┘
                 │                 │                       │
                 │        ┌────────▼──────┐        ┌───────▼────────┐
                 │        │ pkg/rudp       │        │ pkg/secure     │
                 │        │ 可靠传输        │        │ 密码学原语      │
                 │        └────────┬───────┘        └────────────────┘
                 │                 │
                 │        ┌────────▼───────────────────────┐
                 └───────►│ pkg/endpoint  UDP 单 socket 复用 │
                          │               + StreamEndpoint  │
                          └────────┬───────────────┬────────┘
                                   │               │
                            UDP socket        TCP conn（stream）
                                   │
                          ┌────────▼─────────┐
                          │ pkg/lossy（可选）  │
                          │ 弱网注入           │
                          └───────────────────┘

    共用底层：[pkg/wire] 线上格式与严格解析 · [pkg/server] 服务端实现（仅 p2pserver 链接）

    服务器侧额外依赖（不在客户端图上）：
      pkg/server → pkg/groupstore（SQLite 群组库）· net/http · gorilla/websocket（仅管理面）
```

**依赖方向不可逆**：底层包绝不 import 上层。`wire` 被所有层引用；`server` 只被 `cmd/p2pserver` 引用
（另仅被 `api` 的 e2e **测试**引用，非生产依赖）；`session` 不依赖 `api`/`server`。
反向引用：`server` 引 `wire`/`secure`/`signaling`（复用信令解析与签名校验），不引 `session`/`api`。
`cgo` 引用 `api` + `session` + `swarm`，无人引用 `cgo`。

---

## 3. 端口与 socket 布局

### 3.1 服务器

| 端口 | 协议 | 用途 | 配置字段 |
|---|---|---|---|
| `port`（默认 9000） | UDP 主 | 全部信令：注册/登录/心跳/NAT 探测/连接协调 | `port` |
| `port+1` | UDP 副 | NAT 映射行为对比（判断对称 NAT） | 自动 |
| `port`（第二 IP，可选） | UDP | 过滤行为测试（区分全锥 / 地址受限锥） | `ip2` |
| `port`（默认 9000） | TCP | **TCP 观测端口**：客户端拨入上报源地址，服务器据此生成 TCP 打洞候选 | `tcp_observe` |
| `web_port`（默认 9100） | HTTP/HTTPS | Web 管理台 `/api/*` + `/ws/*` + swarm tracker `/swarm/*` | `web_enabled` / `web_port` / `tls_cert`+`tls_key` |

`web_enabled=false` 时**仍会启动 tracker-only HTTP 服务**（同一 `web_port`），否则 P2P 下载整体失效——
见 `pkg/server/server.go:360` 的分支。`-web-disabled`（测试用）走同一分支。
`tls_cert` 与 `tls_key` 同时非空时同一端口改用 HTTPS（WS 随之变 WSS），只配一项**拒绝启动**。

### 3.2 客户端

| 端口 | 协议 | 说明 |
|---|---|---|
| 本地 UDP 端口（`Config.LocalPort`，0=随机） | UDP | **唯一 socket**：注册、登录、心跳、NAT 探测、打洞、全部会话数据 |
| 同号 TCP 监听 | TCP | TCP 回退的**被连**方向，端口与 UDP 同号（打洞候选约定）。节点级懒创建、生命周期常驻 |
| 同号 TCP 拨出 | TCP | 连接服务器的 TCP 观测端口（`tcpObserve`）与对端 TCP 候选 |

> **为什么必须同端口**：端口受限型 NAT 只放行"该内网端口主动发出去过的远端"。
> 换端口 = NAT 映射重建 = 打洞必败（`DESIGN.md §2.1`）。

---

## 4. 连接建立全流程（实现视角）

```
A(发起方)              Server                      B(应答方)
   │                                                     │
   │ ①CONNECT_CHAL_REQ(targetID) ──►                     │  服务器生成 salt+challenge(16B)
   │ ◄── online + salt + challenge                       │  存入 chalsByKey[challenge]
   │                                                     │
   │ ② CONNECT_REQ(targetID, proof, nonce, challenge) ──►│  proof=HMAC(argon2id(KEY,salt), chal||LE32(targetID)||nonce)
   │                                                     │  校验通过 → connectAuth[challenge] 登记
   │                                                     │  ──③ PUNCH_REQ(ctrlID, ctrlAddr, ctrlNAT, challenge, isSwarm, ctrlCands)──►
   │ ◄── CONNECT_RSP(devNAT + devCands) ─────────────────│  同时带重传直到收到 PUNCH_ACK
   │                                                     │
   │ ④ 双方用同一 UDP socket 向对方全部候选并发发送 PUNCH（250ms 间隔）
   │    punchKey = HKDF-SHA256(salt=challenge, ikm=SHA256("p2p-v1|"+KEY), info="punch-v2")
   │                                                     │
   │ ⑤ 通路确认（收到对方合法 tag，或收到对方探测包的地址回证）             │
   │                                                     │
   │ ⑥ HS1(发起方 X25519 公钥 + nonceA + HMAC tag) ─────────────────────►
   │ ◄─────────────────────────── HS2(应答方公钥 + nonceB + 覆盖 shared 的 tag)
   │    shared = X25519(priv, peerPub)；kI2R / kR2I = HKDF(shared, salt=nonceA||nonceB)
   │                                                     │
   │ ⑦ HS3（AES-GCM 加密的 sessID+"HS3"）─────────────────────────────►
   │ ◄────────────────────────── HS4（加密的 sessID+"HS4" 回显）
   │                                                     │
   │ ⑧ 会话数据（加密 RUDP 帧），服务器不再参与 ══════════════════════►
   │                                                     │
   │ ⑨ CONNECT_REPORT_REQ（连接结果，Ed25519 签名，非阻塞）──►  服务器写入 P2P 统计与事件
```

### 4.1 三个阶段与失败语义

| 阶段 | 时限 | 失败时 |
|---|---|---|
| UDP 打洞 | `Config.PunchTimeout`（默认 15s） | 进入 TCP 回退 |
| TCP 直连回退 | `Config.TCPPunchTimeout`（默认 10s） | 返回 `*api.PunchError`，内含 `natdisco.Report` + `tcpunch.Report` |
| 加密握手 | `session.HandshakeTimeout` = 12s | 返回 error；TCP 分支会在 report 里追加"通路已建立但握手未完成（KEY 不匹配？）" |

`DisableUDPPunch=true` 跳过阶段一，直走 TCP（已知 UDP 被封时省 15s 等待）。

### 4.2 被连方向（B 的实现）

1. 服务器 `PUNCH_REQ` 到达 → `api.handlePunchReqWithNonce`（`pkg/api/api.go:1027`）。
2. **按 challenge 去重**：服务器会重传 PUNCH_REQ，重复请求直接忽略（`punchReqs` map）。
3. 选择鉴权密钥集合：普通连接用本机 KEY；swarm 连接用全部群组密钥（逐个尝试打洞与握手）。
4. 对每个鉴权密钥各起一个 `natdisco.Puncher`，同一时刻并发探测。
5. `ensureTCPPunchListener()` 建立**节点级共享** TCP 监听（`:localPort`），
   接受的多条拨入连接各自包装成 `endpoint.StreamEndpoint` 并接入握手 hub
   （`HSHub.DispatchT`）；本 punch 流程通过 HS1 事件的 `Tr` 字段认领属于自己的连接。
6. 在 hub 上 `Listen()` 拿到 HS1 → 对每个鉴权密钥尝试 `RespondWithChallenge` → 首个成功者建会话。
7. 全部密钥都失败 → 若是流端点则关闭（它可能属于别的并发 punch），继续等下一个 HS1。

> **历史陷阱**：曾经每个 punch 各自 `tcpunch.Listen` 同一端口，第二个并发 punch 必然 `EADDRINUSE`，
> 该连接完全没有 TCP 回退。共享监听 + hub 路由是修复后的形态，不要退回 per-punch 监听。

### 4.3 断线自动重连

`Config.AutoReconnect` 只对 `Connect()` 发起的会话生效（`watchLink`，`pkg/api/api.go:969`）：

- 退避：`ReconnectBackoff`（默认 2s）开始逐次翻倍，最多 `ReconnectAttempts`（默认 3）次。
- **重连代数（generation）**：`DisconnectPeer` / `DisconnectAll` 递增对应代数；
  `watchLink` 在退避等待前与重连成功后各核对一次，代数变了就根本不发起/立刻关掉新会话。
- 重连成功后自动对 `sess.UnfinishedFiles()` 逐个 `SendFile` 续传。
- 内部重连调用 `n.connect(..., autoWatch=false)`，避免监视协程指数复制。

---

## 5. 一次消息发送的完整路径

```
业务代码
  sess.SendMessage(b)                       pkg/session/control.go:97
    ├─ 长度检查 ≤ 4MB-10
    ├─ 组控制帧 Type=1 MsgID=0 Len=n Payload=b
    ├─ conn := getConn(0)                   // 控制通道，首次创建 rudp.Conn
    ├─ conn.WriteFlush(frame, onFlush)
    │    ├─ 按 MTU-20 = 1180B 分片
    │    ├─ 每片 segment{seq, data, sent, deadline=rto}
    │    ├─ dataFrame(): 20B 帧头 + 捎带 ack/sack/wnd
    │    └─ sendAll → Out 回调 → s.frameOut
    │         ├─ AES-256-GCM 加密（AAD = sessID||ctr）
    │         └─ endpoint.WriteTo → UDP sendto
    └─ 返回 nil（传输级"已发出"，不等对端应用）

对端
  endpoint.readLoop → dispatch              pkg/endpoint/endpoint.go:129
    └─ Type=0x10 → sink.Incoming(sessID, ctr, typ, aad, ct, addr)
         ├─ 解密 + 重放窗口校验（4096）
         ├─ rudp.HandleFrame（排序、SACK、窗口通告）
         └─ controlLoop 读出控制帧 → dispatchCtrl
              └─ dispatch → 用户回调协程 → OnMessage(msg)
              └─ 若带 NeedAck 标志：回调返回后经 ctrlSend 发回执

发送方收到 ACK
  rudp.HandleAck → 释放 unacked → 触发 flushQ 回调
    → s.dispatch(func(){ onMessageSent(data, nil) })
```

---

## 6. 进程内常驻协程清单

### 6.1 客户端（每个 Node）

| 协程 | 数量 | 来源 | 退出条件 |
|---|---|---|---|
| UDP 读循环 `Endpoint.readLoop` | 1 | `endpoint.New` | `Endpoint.Close` |
| 信令心跳 | 1 | `signaling.StartHeartbeat`（10s ticker） | `StopHeartbeat`（Node.Close 调用） |
| 重连监督 `reconnectLoop` | 1 | `StartNode`（60s ticker） | `n.closed` |
| TCP 观测拨出 `tcpObserve` | 一次性 | `StartNode` | 自行结束 |
| TCP 回退 accept 循环 | 0 或 1 | `ensureTCPPunchListener`（懒创建） | 监听关闭 |
| 每个 punch 流程 | 短暂 | `handlePunchReqWithNonce` / `connect` | punch 结束 |
| 每会话：tickLoop / controlLoop / controlWriter / dispatchLoop | 4 × 会话数 | `newSession` | 会话 `closed` |
| 每 rudp.Conn：发送泵 | 1 × 通道数 | `rudp.NewConn` | `sendDone` |
| 每文件：发送/接收协程 | 1 × 在途文件 | `SendFile` / `readFile` | 文件结束 |
| 下载任务：worker ×N（默认 4） | N × 任务数 | `SwarmDownloader.Run` | 任务结束 |
| 管理会话 WS：读/写 ×连接数 | 2 × 连接数 | `wsConn.readLoop` / `writeLoop` | 连接关闭（服务器侧，仅服务器进程） |

上限保护：`maxConnsPerSession() = 64`（`pkg/session/session.go:257`），超限拒绝新通道（控制通道 0 恒放行）。

### 6.2 服务器

| 协程 | 数量 | 周期 | 职责 |
|---|---|---|---|
| 主 UDP 读循环 | 1 | — | `handle` 分发全部信令 |
| 副端口/第二 IP 读循环 | 0~2 | — | 同一 `handle` |
| TCP 观测 accept | 0/1 | — | 读 4 字节设备 ID，记录 TCP 映射 |
| `gcLoop` | 1 | 30s | 清过期挑战、连接授权、限流桶、登录失败表、swarm credit 记录 |
| `metricsLoop` | 1 | `metrics_interval_min`（默认 1min） | 采样在线/连接/流量/内存 |
| `cleanupLoop` | 1 | `memory_cleanup_hours`（默认 24h） | 开关打开时执行 `cleanupMemory` |
| `sendPunchReq` | 每连接 1 | 短暂 | 带重传推送 PUNCH_REQ 直到 PUNCH_ACK 或超时 |
| Web HTTP | net/http 内部 | — | 管理台 + tracker |
| WS hub 广播 | 2 | 30s（复用 gcLoop 节拍） | 向 `/ws/admin` 与 `/ws/group` 推送快照 |
| WS 每连接写协程 | 1 × 连接数 | — | 独立写协程 + 有界队列（8 帧），慢客户端直接断开 |
| WS 每连接读协程 | 1 × 连接数 | — | 维持连接与处理 pong；`Server.Close` 主动断开 |

服务器 UDP 循环有 panic 兜底（`pkg/server/server.go:773`），任一 handler panic 不会终止进程。

---

## 7. 并发模型与锁归属

### 7.1 客户端 Node

| 字段 | 保护 | 说明 |
|---|---|---|
| `id atomic.Uint32` | 原子 | 服务器重置后由 `relogin` 改写 |
| `key` / `st` | `stMu` | `RotateKey` 写，`Key()` / `ExportIdentity` / punch 读 |
| `sessSet` / `sessCount` / `onSession` | `sessMu` | 会话集合与回调注册（**运行后注册也安全**） |
| `punchers` / `punchReqs` | `mu` | 在途打洞与请求去重 |
| `tcpPunchLn` / `tcpPunchEps` | `tcpPunchMu` | 共享监听与拨入端点登记 |
| `watchGlobalGen` / `watchPeerGen` | `wgMu` | 重连代数 |
| `swarmFiles` / `swarmKeys` | `swarmMu` | 做种注册表与群组密钥 |
| `swarmBad` | `swarmBadMu` | 坏 peer 拉黑（跨任务共享） |
| `limits` | `limitsMu` | 节点级限速器（多 Node 互不影响） |
| `dlTasks` | `dlMu` | 在途下载任务（Close 统一取消） |
| `closed` / `closeOnce` | channel + Once | Close 幂等（双线程并发 `p2p_node_stop` 不得双重 close） |

### 7.2 Session

| 字段 | 保护 | 说明 |
|---|---|---|
| `conns` / `nextCh` | `connsMu` | 通道表 |
| `onMessage` 等回调 / `swarmProvider` | `cbMu`（RWMutex） | 回调注册与读取 |
| `onClosed` | `cbMu` | **多播**：api 层与 cgo 层各自注册，互不覆盖 |
| `pendingAcks` / `pendingResult` / `resumeCh` / `readers` / `finished` / `sendFiles` | `fmu` | 控制/文件状态 |
| `swarmReqWait` | `swarmReqMu` | 同键并发 swarm 请求各自独立 channel |
| `closeErr atomic.Value` / `closeOnce` | 原子 + Once | 关闭原因可区分 |
| `lastRecv` / `firstWriteErr` | 原子 | 死链与写失败判定 |

### 7.3 rudp.Conn

单 `sync.Mutex` + `sync.Cond`。**关键约束**：`Out` 回调不得在持锁期间调用
（`NewConn` 起专职发送协程，`sendQ chan Frame` 容量 4096，保证同一连接帧顺序上网——
并发 `sendto` 会造成对端乱序，触发 SACK 重传风暴）。

### 7.4 Server

单 `s.mu` 保护 `devices` / `pubIdx` / `addrIdx` / `chalsByKey` / `idCount`。
易错点：**持锁期间不得直接读共享字段去构造事件**，必须先拷贝（`pkg/server/server.go:1063` / `:1252` 的注释）。
其余独立锁：`connectAuthMu`、`replayMu`、`f…fcPtr`（atomic.Pointer，无锁读）、`saveMu`、
`memMu`、`swarmRegistry.mu`、`uploadMu`、**群组与管理会话的三把锁**（见下）。

群组相关（`v2` 引入，与 `s.mu` **互不嵌套**——按此顺序获取不得反向）：

| 锁 | 保护 | 说明 |
|---|---|---|
| `groupStoreMu`（RWMutex） | `groupDB` / `groupDBPath` | 惰性打开与关闭；持锁期间不得调用 `groupstore` 的方法 |
| `sessMu`（RWMutex） | `sessions_` / `sessInit` | 管理会话存储句柄 |
| `wsMu` | `wsTicketStore` / `wsAdminHubInst` / `wsGroupHubInst` | WS 惰性初始化 |

`sessionStore` 内部自持锁，调用它时**不得**再持 `s.mu`。

**群组库的并发边界**：`groupStore` 打开失败返回 nil，`groupAllowed` 对 nil **放行**（fail-open）——
这是刻意设计：群组是附属能力，不应因存储故障连带搞死信令。见 [08 §群组 8](08-invariants-and-traps.md)。

---

## 8. 数据面与控制面的分离

| 平面 | 承载 | 是否加密 | 是否经服务器 |
|---|---|---|---|
| 控制面（信令） | UDP `Type=0x20` | 可选 HMAC 信封（`sig_secure`）；内容明文 | 是（服务器是唯一对端） |
| 数据面 | UDP `Type=0x10/0x11` 或 TCP stream | 强制 AES-256-GCM | **否**（验证通过后完全脱离） |
| 辅助面 | HTTP / HTTPS（tracker / 管理台） | 可选 TLS 1.2+（`tls_cert`+`tls_key` 同时配置即启用） | 是 |

服务器在 `CONNECT_REQ` 校验通过后**只交换地址**，之后不再接触任何会话数据。
即使服务器被完全控制，也无法解密会话（只知道 `Argon2id(KEY, salt)` 的哈希，无法完成 X25519+HMAC 握手）。

---

## 9. 身份与状态生命周期

```
StartNode
  ├─ DeviceKey 为空  → 随机 KEY(4~8,默认8) + 随机 salt + 新 Ed25519 密钥对   ← 一次性身份
  └─ DeviceKey 非空  → seed=SHA256("p2p-identity|"+text) 确定性派生         ← 可恢复身份
        （Ed25519 由 seed 重建；KEY/Salt 由 SHA256("p2p-key|"/"p2p-salt|"+text) 派生）

REGISTER（含 Ed25519 签名，服务器强制校验）
  ├─ 新公钥 → deriveID(pub)：SHA256(pub||n) 映射进当前位段，跨重启稳定
  └─ 同公钥 → 复用原 ID（幂等），刷新 salt/keyHash/name/os/arch/version/明文KEY

LOGIN → 标记在线，返回服务器观测到的公网地址 + 是否配置第二 IP
HEARTBEAT（10s）→ 刷新 lastSeen 与候选地址；带 Ed25519 签名，支持地址可信迁移

服务器 offlineAfter = 65s（约 6 个心跳周期）
```

**零落盘**（*对协议状态成立，不是对全服务器成立*）：客户端与服务器均不写身份/会话/设备表。
服务器落盘文件仅两类：

| 文件 | 内容 | 可删除？ |
|---|---|---|
| `config.json` | 配置（含密码哈希，0600） | 删后回到默认配置 |
| `groups.db`(+`-wal`/`-shm`) | 群组实体 + 群组/系统管理员会话（`group_db` 可改路径） | 删 = 全部群组与管理员凭据丢失 |

进程退出身份即失效，服务器重启后设备表清空——客户端 `reconnectLoop` 会自动重新注册（同公钥取回原 ID）。
群组**不**随之清空（这是 v2 的刻意变化：运营数据不该因重启蒸发）。
详见 [11-admin-console.md §2](11-admin-console.md#2-后端文件划分)。

---

## 10. 关键阈值总表

| 参数 | 值 | 位置 | 影响 |
|---|---|---|---|
| UDP socket 读写缓冲 | 4MB / 4MB（客户端），4MB / 1MB（服务器） | `api.go:196` / `server.go:314` | 突发不丢包 |
| 单包上限 MTU | 1200B | `rudp.DefaultMTU` | 避免 IP 分片 |
| RUDP 接收缓冲 | 4MB / 通道 | `rudp.DefaultParams` | 窗口与内存 |
| RTO | min 200ms / max 3s | 同上 | 重传节奏 |
| 初始拥塞窗口 | 16 包 | 同上 | 启动速率 |
| 单包最大重传 | 12 次 | 同上 | 超限判死通道 |
| 接收窗口（通告） | `(RecvBuf-bufN)/(payload+20)`，最小 1（永不为 0，避免零窗口死锁），最大 65535；默认 RecvBuf 4MB ⇒ 约 3492 包 | `rudp.recvWnd` | 流控 |
| 会话心跳 / 判死（UDP） | 5s / 15s | `session.Params` | 死链检测 |
| 会话心跳 / 判死（TCP） | 15s / 45s | `newSession` 覆盖 | TCP 自带保活 |
| 握手超时 | 12s | `session.HandshakeTimeout` | 握手失败 |
| 打洞探测间隔 / 总时长 | 250ms / 12s（外层限 15s） | `natdisco` / `Config` | 打洞时延 |
| 信令心跳 | 10s | `signaling.StartHeartbeat` | 在线保持 |
| 服务器判定离线 | 65s | `server.offlineAfter` | 设备表状态 |
| 连接挑战 TTL | 3min | `server.chalTTL` | 重试窗口 |
| 挑战表容量上限 | 65536 条（满则拒发，fail-closed） | `server.maxChallenges` | 防泛洪堆内存 |
| 授权表容量上限 | 65536 条（满则拒绝，fail-closed） | `server.maxConnectAuths` | 防泛洪堆内存 |
| HTTP 慢请求阈值 | 1s（≥ 则记日志；5xx 一律记） | `server.slowRequestThreshold` | 定位慢端点 |
| HTTP 兜底失败退避 | 5s（全 worker 共享；成功不限频） | `swarm.httpFallbackBackoff` | 防打爆死源 |
| 清单 URL 长度上限 | 2048 字节 | `server.maxManifestURLLen` | 输入边界 |
| 服务器重放窗口 | `sig_replay_min`（默认 1440min） | `config` | 防重放 |
| 客户端重注册周期 | 60s；每 10 轮（10min）重申报共享 | `reconnectLoop` | 自愈 |
| swarm peer 清扫 | 30min 无公告 | `server.peerExpiry` | 提供者列表 |
| 单块无进展预算 | 2min | `swarm.chunkStallBudget` | 死源逃生 |
| 下载并发 worker | 4（上限 64） | `swarm.SetDefaultDownloadWorkers` | 吞吐 |
| swarm 块大小 | 256KB | `swarm.DefaultChunkSize` | 分块粒度 |
| 坏 peer 拉黑 | 3 次坏块 / 10min TTL | `api.swarm_peer.go` | 数据完整性 |
| 会话通道上限 | 64 | `session.maxConnsPerSession` | 资源上界 |
| 消息单条上限 | 4MB - 10 | `session.ctrlFrameMax` | 超限请用 SendFile |
| 回调分发队列 | 64（每条 ≤4MB ⇒ 峰值 ~256MB） | `session.dispCh` | 背压 |
| 控制帧发送队列 | 256 | `session.ctrlSend` | 回执不阻塞读循环 |
| tracker 写端点限流 | 60/min/IP | `server.trackerLimit` | 防刷爆内存/CPU |
| tracker 读端点限流 | 300/min/IP | 同上 | 每下载任务都会查 |
| 文件接收大小上限 | 0 = 不限（可配） | `Config.MaxRecvFileSize` | 面向不可信环境应设值 |
| 磁盘预检余量 | 1MB | `session/file.go` | 元数据 + 文件系统开销 |
| 下载断点位图落盘 | 每完成块后（失败时） | `swarm/partfile.go` | 崩溃后可从断点续传 |
| 管理会话有效期 | 24h | `session_store.go` | 过期即失效 |
| WS 票据 TTL | 60s | `ws.wsTicketTTL` | 一次性、用后即焚 |
| WS 心跳 / pong 超时 | 25s / 75s | `ws.wsPingInterval` | 小于常见 LB 空闲超时 |
| WS 连接上限 | 全局 200 / 单 IP 10 | `ws.wsMaxConns(_PerIP)` | 防连接耗尽 |
| WS 每连接队列 | 8 帧 | `ws` | 慢客户端直接断开 |
| 公开端点限流 | 60/min/IP | `web.publicLimit` | 登录/群组查询/WS 票据 |
| 登录失败锁定 | 5 次/10min | `web.loginGuard` | 管理台防爆破 |
| 群组名长度上限 | 128 字节 | `groupstore.maxNameLen` | 输入边界 |
| 群组 schema 版本 | 2 | `groupstore.schemaVersion` | 迁移基准 |
