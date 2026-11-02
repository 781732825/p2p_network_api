# 02 · 模块手册

按包逐个说明：**职责 → 关键类型 → 入口函数 → 不变量 → 改动影响面**。
行号基于基线提交 `4d9c1a3`，仅作定位提示。

包依赖自下而上：

```
wire  ← 所有包
lossy ← api
secure · rudp · endpoint ← session
endpoint ← natdisco · tcpunch · signaling
groupstore ← server                    （群组实体与管理员凭据的 SQLite 存储）
session · natdisco · tcpunch · signaling · swarm ← api
wire · secure · signaling · groupstore ← server  （server 不依赖 api/session，只碰信令与 HTTP）
api · session · swarm ← cgo
```

---

## 1. `pkg/wire` — 线上格式与编解码

**职责**：外层包头、信令帧、地址/候选编码、字节读写原语、信令安全信封、严格解析器。

| 关键符号 | 位置 | 说明 |
|---|---|---|
| `PutHeader` / `ParseHeader` | `wire.go:103` / `:112` | 4 字节 `P`/`2`/`1`/`Type` |
| `TypePunch…TypeSignaling` | `wire.go:75` | 0x01~0x20 包类型枚举 |
| `Sig*` 常量 | `wire.go:131` | 16 种信令消息类型 |
| `NATNone…NATSymmetric` | `wire.go:151` | NAT 类型码 + `NATName` |
| `Buf` / `Rd` | `wire.go:281` / `:292` | 小端写入器 / 越界即置 err 的读取器 |
| `AppendAddr` / `Rd.Addr` / `Rd.AddrStrict` | `wire.go:372` / `:411` / `:431` | 地址编码 `family(1)+ip+port(u16)` |
| `Cand` / `AppendCand` / `ValidateCand` | `wire.go:475` / `:481` / `:487` | 候选 = `proto(1)+addr` |
| `SealSign` / `OpenSign` | `wire.go:28` / `:45` | 信令 HMAC 信封（防篡改） |
| `*Strict` 系列 | `wire.go:221~275` | 拒绝尾随字节/超长/未知枚举 |

**不变量**
1. 除 TCP 流的 2 字节长度前缀（BE）与 HS3/HS4 明文里的 `sessID`（历史 BE）外，**一切多字节整数小端**。
2. `Rd` 的所有读取在越界时返回零值并置 `err`，调用方**必须**检查 `r.Err()` 与 `r.Remaining()`。
3. 地址与候选有硬上限（`ValidateAddr`：端口非 0、IP 非 nil；`ValidateCands`：count ≤ 255）。
4. 生产路径使用 `*Strict` 变体；`UnmarshalSign` 等非严格版本仅用于兼容/测试。

**改动影响**：任何字段顺序/宽度变化都要同步 [PROTOCOL.md](../PROTOCOL.md)、[03-protocol.md](03-protocol.md)、
`scripts/check-abi.py` 无关但需重跑 `w/f` fuzz 测试（`pkg/wire/fuzz_test.go`）。

---

## 2. `pkg/secure` — 密码学原语

**职责**：KEY 派生、打洞/握手认证、X25519 ECDH、AES-256-GCM、Ed25519 签名（注册/登录/心跳/连接报告/贡献上报）。

| 关键符号 | 位置 | 用途 |
|---|---|---|
| `GenerateKey(n)` | `secure.go:35` | 生成 4~8 位 KEY，字符集 `abcdefghjkmnpqrstuvwxyz23456789`（去易混淆） |
| `keyRoot` / `hkdf` | `:66` / `:72` | `SHA256("p2p-v1|"+KEY)` 为根，HKDF-SHA256 派生 |
| `PunchKey` / `PunchKeyForChallenge` | `:91` / `:96` | info=`punch` / `punch-v2`（salt=challenge） |
| `HandshakeKey` / `HandshakeKeyForChallenge` | `:101` / `:106` | info=`handshake` / `handshake-v2` |
| `KeyProofHash` | `:125` | Argon2id（t=1, m=64MB, p=4, L=32） |
| `KeyProof` | `:131` | HMAC-SHA256(proofHash, challenge‖LE32(targetID)‖nonce) |
| `NewHS1` / `RespondHS2` / `FinishHS2` / `FinishHS1` | `:269` / `:315` / `:355` / `:374` | 握手四步 |
| `Cipher` / `NewCipher` / `SealInto` / `Open` | `:389` / `:400` / `:434` / `:439` | 会话加解密，`recvWindow = 4096` 防重放 |
| `RegisterSig` / `VerifyRegisterSig` | `:221` / `:226` | 注册签名（服务器**强制**校验） |
| `LoginSig` / `BeatSig` / `VerifyLoginSig` / `VerifyBeatSig` | `:197` / `:231` / `:256` / `:236` | 登录/心跳签名 |
| `ConnectReportSig` / `VerifyConnectReportSig` | `:189` / `:193` | 连接结果上报签名 |
| `CreditSig` / `VerifyCreditSig` | `:156` / `:161` | 下载贡献上报签名 |

**不变量**
1. `KEY` 明文只存在于客户端内存与注册包体（协议要求上传明文供管理台展示/复制）；服务器只存 `Argon2id` 哈希。
2. 会话 nonce = `dir(1B) ‖ ctr(8B LE)` 补零到 12B；`dir` 发起→应答=1、应答→发起=2；AAD = `sessID‖ctr`（12B）。
3. 计数器单调，接收侧 4096 滑动窗口拒绝重放与过于陈旧的包。
4. 认证比较一律 `hmac.Equal` / `subtle.ConstantTimeCompare`（恒时）。

**改动影响**：任何派生 info 字符串变化 = 协议不兼容；需同步 PROTOCOL.md §3、`pkg/secure/cipher_test.go`。

---

## 3. `pkg/rudp` — 可靠传输层

**职责**：在单条 UDP 路径上提供**多条**有序可靠字节流（按 Channel 区分），TCP 语义。

| 关键符号 | 位置 | 说明 |
|---|---|---|
| `DefaultParams()` | `rudp.go:173` | MTU 1200 / RecvBuf 4MB / RTO 200ms~3s / DelayedAck 15ms / InitialWindow 16 / MaxRTX 12 |
| `Frame` / `AppendFrame` / `UnmarshalFrameStrictMTU` | `:59` / `:73` / `:124` | 20B 帧头 + 载荷 |
| `NewConn` | `:259` | 起专职发送协程（`sendQ` 4096）保证帧顺序 |
| `Write` / `WriteFlush` | `:312` / `:319` | `WriteFlush` 契约：**回调恰好触发一次** |
| `Read` | `:527` | 阻塞读，FIN 且读尽返回 `io.EOF` |
| `HandleFrame` / `HandleAck` / `Tick` | `:553` / `:655` / `:820` | 收帧 / 确认处理 / 定时器 |
| `Stats` | `:892` | 通道统计（供 `stats` 命令） |
| `Params.StreamMode` | `:170` | TCP 载体：禁用 RUDP 重传与快速重传，保留确认/窗口/排序 |
| `Params.LatencyMode` | `:169` | 不做拥塞收敛，窗口对齐对端 |

**机制要点**
- 确认：累计 ACK + 32 位 SACK 位图（`bit i = ack+1+i`）。
- 重传：RTO 超时（EWMA SRTT/RTTVAR，Karn 算法，指数退避）+ 缺口后第 3 包已被 SACK 确认时的快速重传。
- 流控：接收缓冲按字节计（`RecvBuf`），`Wnd` 通告剩余包数。
- 拥塞：慢启动（cwnd < ssthresh 每 ACK +1）→ AIMD（每 ACK +1/cwnd）；丢包时 ssthresh=cwnd/2。
- 回绕处理：`ack - lowUnacked < 1<<31` 守卫；累计前跳上限 `len(unacked)+32+1`（防 ack 乱造导致长时间持锁）。
- 停滞逃生：`pushInOrder` 越过 `RecvBuf + 64KB` 判死通道（防读方停滞时内存无界）；
  `StreamMode` 下最老未确认段停滞 30s 判死（`streamStallTimeout`）。

**不变量**
1. `Out` 回调**不得在持锁期间**调用（会导致死锁/重入）。
2. 同一 `Conn` 的帧必须按序上网（走 `sendQ`，不要绕过去直接 `out`）。
3. `Len=0 且无 FIN` 的帧不占序号（纯 ACK）。
4. FIN 占一个序号，按可靠数据重传。

**测试**：`rudp_test.go`（丢包 20%/40%、乱序、重复、大消息）、`congestion_test.go`、`stall_test.go`、
`pattern_test.go`、`strict_test.go`、`fuzz_test.go`、`bench_test.go`。

---

## 4. `pkg/endpoint` — 单 socket 复用 / 流适配

**职责**：一个 UDP socket 按外层包类型分发到 punch 处理器、握手 hub、会话 sink、信令处理器；
另提供 `StreamEndpoint` 把 TCP 连接适配成同样的 `PacketTransport` 接口。

| 关键符号 | 位置 | 说明 |
|---|---|---|
| `Endpoint` / `New` | `endpoint.go:23` / `:37` | UDP 端点，`readLoop` 单协程 |
| `SetSignalingHandler` / `AddPunchHandler` / `SetHSHandler` / `AddSink` | `:44` / `:51` / `:67` / `:73` | 四类分发目标 |
| `dispatch` | `:129` | 按 `wire.ParseHeader` 分流；**分发前复制缓冲** |
| `BuildData` | `:191` | 组装 `头4 + sessID4 + ctr8 + 密文` |
| `PacketTransport` 接口 | `stream.go:18` | `WriteTo / LocalAddr / Mode / Close · AddSink / RemoveSink / SetHSHandler` |
| `StreamEndpoint` / `NewStreamEndpoint` | `stream.go:34` / `:49` | TCP：2 字节**大端**长度前缀 |
| `ErrStreamFrameTooLarge` | `stream.go:13` | 超长帧拒绝 |

**不变量**
1. 读缓冲会被下一个包复用 ⇒ 分发前必须复制（`endpoint.go:135` 注释明确）。
2. `StreamEndpoint.Mode()` 返回 `"tcp"`，`Endpoint.Mode()` 返回 `"udp"`；`session` 据此选择 `StreamMode` 与心跳参数。
3. TCP 帧长前缀上限受 `ErrStreamFrameTooLarge` 约束（65535 以内）。

---

## 5. `pkg/session` — 加密会话

**职责**：握手（发起/应答）、心跳与死链、多通道复用、消息两级确认、文件传输与断点续传、swarm 块服务。

### 5.1 握手

| 符号 | 位置 | 说明 |
|---|---|---|
| `HSHub` / `Listen` / `Unlisten` / `DispatchT` | `handshake.go:25` / `:60` / `:70` / `:45` | 握手事件总线；`Listen` 返回带缓冲 channel |
| `Initiate` / `InitiateWithChallenge` | `:80` / `:85` | 发起方：发 HS1，等 HS2，发 HS3，等 HS4 |
| `Respond` / `RespondWithChallenge` | `:159` / `:164` | 应答方：验 HS1，回 HS2，等 HS3，回 HS4 |
| `matchHS` | `:242` | 流通路按传输身份匹配；UDP 按来源地址匹配 |
| `decryptHSConfirmation` | `:254` | 解密并校验 `sessID`（外层 LE vs 明文 BE 必须数值一致） |

### 5.2 会话与通道

| 符号 | 位置 | 说明 |
|---|---|---|
| `Params` | `session.go:33` | MTU / DownloadDir / 心跳与判死 / LatencyMode / RateLimit 钩子 |
| `newSession` | `:146` | TCP 模式覆盖心跳为 15s/45s；起 tickLoop/controlLoop/controlWriter/dispatchLoop |
| `getConn` | `:259` | 首次访问即建 rudp.Conn；通道数上限 64；关闭竞态防护 |
| `allocChannel` | `:330` | 发起方偶数 / 应答方奇数；耗尽报错不回绕 |
| `frameOut` | `:384` | 加密 + 外层封装 + 发送（`pktPool` 池化，稳态零分配） |
| `Incoming` | `:444` | 解密 + 重放窗口 + 交给 rudp |
| `tickLoop` | `:495` | 10ms tick：心跳、死链判死、每 3 tick 驱动 rudp.Tick |
| `shutdown` | `:535` | 一次性关闭：停 ticker、发 BYE、关全部 conn、通知 `onClosed` 列表 |
| `sendBye` | `:607` | CtrlBye 控制帧 |

### 5.3 消息与确认

| 符号 | 位置 | 语义 |
|---|---|---|
| `SendMessage` | `control.go:97` | 传输级可靠：对端协议栈确认收到后回调 `OnMessageSent(nil)` |
| `SendMessageWithAck` | `control.go:120` | 应用级确认：对端 `OnMessage` **返回后**回执 |
| `dispatchCtrl` | `control.go:175` | 控制帧分发；回执经 `ctrlSend`（容量 256）异步发出 |

消息单条上限 4MB-10（`ctrlFrameMax = 4<<20`）。超限返回错误，提示改用 `SendFile`。

### 5.4 文件传输

协议：`[CtrlFileHeader(JSON)] [原始字节流] [FIN]`，接收方回 `CtrlResumeAt` 协商断点，
完成后回 `CtrlFileResult`（含 ok 与错误文本）。

| 符号 | 位置 | 说明 |
|---|---|---|
| `SendFile` | `file.go:54` | 异步，立即返回通道号；哈希/头部/断点协商都在后台 |
| `sendFileSession` | `:83` | 前置阶段：算 SHA-256 → 发 header → 等 RESUME_AT（重发上限 3，**绝不默认 offset=0**） |
| `sendFileLoop` | `:200` | 按 `fileChunkSize=256KB` 读盘发送 |
| `readFile` | `:283` | 流式接收、实时 SHA-256、`.p2ppart` + `.p2ppart.meta` 支撑续传 |
| `availablePath` / `sanitizeName` | `:536` / `:553` | 重名自动改名；文件名净化（防路径穿越） |
| `UnfinishedFiles` | `session.go:580` | 未完成文件列表（自动重连续传用） |

**不变量**
1. 断点协商必须先注册 `resumeCh` 再发 header（否则 RESUME_AT 先到被丢弃 ⇒ 数据整体错位）。
2. 同名并发接收由 `partialBusy` 计数互斥（**包级**而非 per-Session：跨会话同名也会写坏）。
3. 接收完成才把 `.p2ppart` 改名为正式文件。

### 5.5 swarm 块服务

| 符号 | 位置 | 说明 |
|---|---|---|
| `SetSwarmProvider` | `callbacks.go` | 注册块供给回调；签名含 `group`（调用方身份） |
| `Group()` | `callbacks.go` | 本会话建连群组（空 = 设备 KEY 会话），供授权判定 |
| `ErrSwarmChunkRejected` | `session.go` | 对端拒块（`dataLen==0`）时返回 |
| `MaxRecvFileSize` | `session.go` | `Params` 字段：单次接收上限，0 = 不限 |
| `freeSpace` / `diskfree_*.go` | 分平台 | 磁盘可用空间（加固，不可用时跳过） |
| `serveSwarmChunk` | `session.go:624` | 收到 `CtrlSwarmChunkReq` 时调用 provider 并回 `CtrlSwarmChunkResp` |
| `RequestSwarmChunk(Context)` | `:671` / `:733` | 请求对端一个块；同键并发请求各自独立等待 channel |
| `deliverSwarmChunkResp` | `:739` | 按 `fileKey(32B)+idx(4B)` 前缀广播投递 |

### 5.6 回调

`OnMessage` / `OnMessageSent` / `OnFileProgress` / `OnFileDone` / `OnFileRequest` /
`OnClosed`（**多播，append 而非覆盖**）/ `SetSwarmProvider`。
全部经 `dispatch` 在独立协程串行执行——**回调内可以安全调用 SendMessage**。

错误语义：`ErrSessionClosed`（本端主动关）/ `ErrKicked`（收到对端 BYE）/ `ErrTimeout`（死链）。

---

## 6. `pkg/natdisco` — NAT 检测与打洞

| 符号 | 位置 | 说明 |
|---|---|---|
| `LocalCandidates(port)` | `natdisco.go:21` | 收集本机双栈地址，按 `CandPriority` 排序：回环 0 < 局域网 1 < IPv6 全球 2 < IPv4 公网 3 |
| `DetectNAT(api, logf)` | `:100` | RFC3489 式决策树（见下） |
| `Puncher` / `Start` | `:207` / `:238` | 并发探测全部远端候选，`punchInterval=250ms`、`punchDuration=12s`；确认通路后再以 200ms 间隔补发 4 次（约 800ms 宽限，保证对端也确认） |
| `Wait` | `:374` | 返回 (确认地址, `*Report`) |
| `Report` / `String` | `:166` / `:184` | 诊断报告：双方 NAT、逐对探测统计、结论 |
| `verdict` | `:431` | 生成人类可读结论文案 |

**NAT 判定决策树**（顺序不可乱）：
1. 主端口探测失败 → `NATUnknown`
2. 服务器观测到私网/回环/`0.x.x.x` → `NATNone`（同网直连）
3. `NatSubAltPortProbe`（发副端口）映射地址 ≠ 主端口映射 → `NATSymmetric`
4. `NatSubAltPort`（请求副端口回包）收不到 → `NATPortRestricted`
5. 服务器未配第二 IP → `NATRestrictedOrFull`
6. `NatSubAltIP` 收到 → `NATFullCone`，收不到 → `NATRestrictedCone`

---

## 7. `pkg/tcpunch` — TCP 直连回退

| 符号 | 位置 | 说明 |
|---|---|---|
| `PunchListenConfig` | `tcpunch.go:57` | 带 `SO_REUSEADDR` 的 ListenConfig（`reuse_unix.go` / `reuse_windows.go` 分平台） |
| `Listen` | `:128` | 被连方向（当前主路径改为节点级共享监听，见 `api.ensureTCPPunchListener`） |
| `Dial` | `:195` | 发起方向：按候选顺序拨号，逐对统计 |
| `Report` / `String` | `:30` / `:40` | 每对候选的尝试/成败/耗时 |
| `dumpPortHolders` | `:80` | 端口占用诊断（Linux `/proc/net/tcp*`），仅排障用 |

**平台差异**：Windows `SO_REUSEADDR` 语义宽松；Linux 下 `SO_REUSEADDR` **越不过**对端未设 REUSEADDR 的
`TIME_WAIT`。因此客户端 `tcpObserve` 主动等待服务器先发 FIN（被动关闭）以避免本端 `TIME_WAIT`
占住与 UDP 同号的端口。见 [08-invariants-and-traps.md](08-invariants-and-traps.md)。

---

## 8. `pkg/signaling` — 信令客户端

| 符号 | 位置 | 说明 |
|---|---|---|
| `Client` / `NewClient` | `client.go:33` / `:66` | 挂在一个 `*endpoint.Endpoint` 上 |
| `Register` / `RegisterWithMeta` | `:308` / `:315` | 注册（含 Ed25519 签名与 os/arch/version 元数据） |
| `Login` | `:343` | 上线，返回观测公网地址与第二 IP |
| `StartHeartbeat` / `StopHeartbeat` | `:383` / `:492` | 10s 心跳（幂等，`hbOnce`；**可停止**，防协程泄漏） |
| `ConnectChallenge` / `ConnectReq` / `SwarmConnectReq` | `:580` / `:612` / `:82` | 连接三步 |
| `NatTest` | `:506` | NAT 探测（4 个子类型） |
| `ReportConnect` | `:441` | 连接结果上报（异步，失败仅记日志） |
| `SetAPISecret` / `SetClockOffset` / `NowUnix` | `:473` / `:489` / `:486` | 安全信封密钥与时钟校正 |
| `OnPunchReqWithNonce` | `:164` | 被连方向入口（带 challenge nonce） |
| `call` / `callTo` | `:176` / `:182` | 请求/应答匹配（按 ReqID），带重试 |
| `applyServerSecurity` | `:246` | 解析服务器 `SEC:密钥|窗口|时间` 错误应答并自适应 |

**自适应安全协商**：启动时 `GET /api/security` 拿密钥与 `server_now`；运行中若收到 `SEC:` 前缀错误应答，
自动更新密钥/窗口/时钟偏移并重试——调用方无感。

---

## 9. `pkg/server` — 信令服务器 + 管理台 + tracker

### 9.1 文件划分

| 文件 | 职责 |
|---|---|
| `server.go` | 生命周期、UDP 收发与 16 种信令 handler、ID 分配、限流、重放、GC、群组库的惰性打开/关闭 |
| `config.go` | `FileConfig`、默认值、`normalize()` 归一、加载/原子保存、密码哈希迁移、`enforce_group_exist` 显式性探测 |
| `web.go` | 管理台 HTTP：路由挂载、系统 Token 鉴权、登录防爆破、系统 `/api/*`、SPA 回退 |
| `webgroup.go` | 群组管理端点：创建/登录/登出/概览/节点/文件/删文件/改密码/安全密码恢复 |
| `webadmin.go` | 系统管理员对群组的运维：列表/禁用/启用/删除/强制重置/改备注 |
| `session_store.go` | 统一管理会话存储（系统 + 群组），持久化到群组 SQLite，支持按作用域吊销 |
| `ws.go` | WebSocket 实时通道：一次性票据、两个 hub、连接上限、Origin 校验、慢客户端断开 |
| `tls.go` | 原生 TLS（HTTPS/WSS），`tls_cert`+`tls_key` 同时配置即启用 |
| `migrate.go` | 存量群组迁移（`swarm_group_keys` → SQLite，幂等）与准入安全网 `checkAdmissionSafety` |
| `swarm.go` | swarm tracker：清单登记/公告/peer 查询/贡献记账/群组存在性 |
| `events.go` | 事件环形缓冲（头索引 O(1)） |
| `metrics.go` | 指标环形采样 |
| `p2pstats.go` | lifetime 统计（跨内部重启复用）、P2P 样本、地址去重水位 |
| `ratelimit.go` | 固定窗口限流器（容量上限 fail-closed），公开端点/tracker 分表 |
| `healthz.go` | `GET /healthz` 健康检查（无鉴权、不泄漏业务数据、可高频轮询） |
| `instrument.go` | 请求耗时观测：`instrument` 包装 mux，仅记录慢请求（≥1s）与 5xx，不改变响应语义 |

### 9.2 关键符号

| 符号 | 位置 | 说明 |
|---|---|---|
| `Run(cfg)` | `server.go:212` | 加载配置 → 建 Server → `serve`；`restart=true` 时重建实例（保留 lifetime 统计） |
| `serve` | `:290` | 绑端口、起 gc/metrics/cleanup、起 Web 或 tracker-only、起 TCP 观测、进入主读循环 |
| `handle` | `:773` | 按信令类型分发（含 panic 兜底与限流、安全信封校验、防重放） |
| `onRegister` | `:915` | 注册（签名强制、字段长度上限、版本门槛、设备数上限、同公钥幂等） |
| `onLogin` | `:1013` | 上线（签名、时间戳 ±120s、封禁检查、地址迁移、候选保存） |
| `onHeartbeat` | `:1085` | 心跳（签名、地址可信迁移、候选刷新） |
| `onNatTest` | `:1156` | 4 种 NAT 探测子类型 |
| `onConnectChal` | `:1181` | 生成 salt + challenge |
| `onConnectReq` | `:1214` | KEY/swarm 证明校验 → 登记 connectAuth → 推送 PUNCH_REQ → 回候选 |
| `onConnectReport` | `:1379` | 连接结果上报（签名 + 授权关联）→ lifetime 统计 + 事件 |
| `sendPunchReq` | `:1559` | 带重传推送 PUNCH_REQ（`punchAcks` 等待表） |
| `deriveID` / `allocID` | `:718` / `:743` | 4~8 位 ID，段占用 ≥80% 升位；公钥派生保持跨重启稳定 |
| `allowRate` | `:883` | 按 (IP, 信令类型) 限流：注册 60/min、登录/连接 120/min、探测 300/min |
| `replayOK` | `:434` | 防重放（时间窗 + nonce 去重），返回 `stale` 区分"时钟偏差"与"重放" |
| `gcLoop` / `cleanupLoop` / `cleanupMemory` | `:1640` / `:1674` / `:1695` | 周期清理 |
| `mountWebRoutes` | `web.go:29` | 系统侧 HTTP 路由集中注册（新增端点必须同时加鉴权覆盖测试） |
| `mountGroupRoutes` / `mountAdminRoutes` / `mountWSEndpoints` | `webgroup.go:27` / `webadmin.go:22` / `ws.go:258` | 群组端点、系统群组运维端点、WS 票据与两个频道 |
| `openGroupStore` / `closeGroupStore` | `server.go` | 群组 SQLite 惰性打开与关闭（失败降级为内存模式，不阻断信令） |
| `migrateLegacyGroups` / `checkAdmissionSafety` | `migrate.go` | 存量群组导入；准入安全网（未显式配置 + 白名单空 + 库空 → 自动降级） |
| `mountSwarmEndpoints` | `server/swarm.go` | 6 个 tracker 端点（均经 `trackerLimit` 限流） |
| `trackerLimit` | `server/web.go` | tracker 端点按 IP 限流：写 60/min、读 300/min，与公开端点分表 |
| `healthzHandler` | `server/healthz.go` | 健康检查处理（GET/HEAD，其他 405） |

### 9.3 服务器状态（全内存）

| map | 键 → 值 | 清理 |
|---|---|---|
| `devices` | ID → `*device` | 管理台删除 / 重启 |
| `pubIdx` | 公钥 hex → ID | 随设备删除 |
| `addrIdx` | `IP:Port` → ID | 随地址迁移维护 |
| `chalsByKey` | challenge → `*challenge` | TTL 3min + **容量 65536**（满则回 `server busy`） |
| `connectAuth` | challenge → `*connectAuth` | TTL 3min + **容量 65536**（满则拒绝授权） |
| `punchAcks` | challenge hex → chan | punch 收尾删除 |
| `replaySeen` | nonce → 首见时间 | 超窗口后按值清理 |
| `rateLimiter.entries` | `IP|类型` → bucket | 10min 过期；容量 65536 fail-closed |
| `loginGuard.fails` | IP → 失败记录 | 5 次/10min 锁定，10min 空闲清理 |
| `swarmRegistry.files` | fileKey → `*swarmFile` | peer 30min 无公告清扫；文件需管理台删除 |
| `swarmRegistry.creditSeen` | requestID → 记录 | 10min 窗口，gcLoop / 分摊清理 |
| `eventLog.buf` | 环形 | 按 `event_max` 覆盖 |
| `metricsLog.ring` | 环形 | 按 `metrics_max` 裁剪 |

容量上限常量集中在 `server/swarm.go:79`（`maxSwarmEntries=5000`、`maxManifestHashes=100000`、
`maxCreditBytes=64MB`、`maxCreditSeen=100000`、`maxGroupsPerNode=64`、`maxGroupNameLen=128`）
与 `ratelimit.go:11`（`maxRateEntries=65536`）。

---

## 10. `pkg/swarm` — P2P 加速下载

| 文件 | 职责 |
|---|---|
| `protocol.go` | `Manifest` / `PeerInfo` / `SwarmState`、`FileKey`（=整包 SHA256）、位图、块请求编码、`GroupHMAC` |
| `task.go` | `DownloadTask` 生命周期、`TrackerClient`（7 个 HTTP 调用）、`DownloadFile` 分流、纯 HTTP 下载并登记 |
| `download.go` | `SwarmDownloader` 编排：并发 worker、peer 调度器、HTTP 兜底、坏块处理、停滞预算 |
| `limiter.go` | 令牌桶限速（`Limits`：上传/下载） |
| `urlguard.go` | HTTP 兜底目标校验：`checkURLTarget`/`safeDo`/`isPublicIP`，所有对外部 URL 的请求的唯一入口 |
| `partfile.go` | 断点续传：`.p2ppart` + meta、位图落盘、内容参数校验、同路径互斥、`finishPart` 校验并改名 |

**分流规则**（`task.go:395`）：

| `task.SHA256` | 路径 |
|---|---|
| 空 | 纯 HTTP 下载 → 完成后算 SHA256 → 登记清单并自动做种 |
| 非空 | 查 tracker 清单：有则 P2P 优先 + HTTP 兜底；无则回退 HTTP 并按该 SHA256 整包校验后登记 |

**调度器**（`download.go:166 peerScheduler`）：
- 按 peer 位图 + 健康度选择候选；同一 peer 同时只一个在途请求（`lockedFetcher`）。
- `success` 重置失败计数；`failure(bad)`：净失败累计 3 次剔除会话（`bad=true` 表示哈希不符 → 上报 Node 拉黑）。
- 空源时不立即失败：刷新节流 5s，连续 `maxZeroSourceRounds=12` 轮（约 60s）无新源后落 HTTP 兜底或报错。
- 单块无进展预算 `chunkStallBudget = 2min`（P2P 重试与 HTTP 兜底共用）。

**限速**：`Limits` 是节点级（`api.Node.limits`），swarm 块服务/下载与会话文件传输共用。
`SetDefaultDownloadWorkers(n)`：n≤0 → 4，上限 64。

---

## 10.5 `pkg/buildinfo` — 构建信息

**职责**：纯变量包，无依赖、无逻辑副作用。

| 变量 | 默认 | 注入方式 |
|---|---|---|
| `Version` | `dev` | `-ldflags -X p2p/pkg/buildinfo.Version=1.2.3` |
| `Commit` | `""` | 同上 |
| `BuildTime` | `""` | 同上 |

| 函数/常量 | 说明 |
|---|---|
| `String()` | 单行构建信息（`p2p 1.2.3 (abc1234) built ... go1.23 linux/amd64`），供 `-version` |
| `ProtocolVersion` | 线上协议版本（当前 1），**与发行版本号无关**。是 `wire.ProtocolVersion` 的别名——不要在 buildinfo 里重新定义数字 |
| `Compat()` | `<发行版本> proto=<协议版本>` |

`scripts/build-all.sh` 与 CI 的 build 作业都用 `git describe` / `git rev-parse` 注入；
未注入时输出 `dev`，便于一眼区分官方发行版与本地构建。

当前基线 tag：`v1.0.0`。改协议版本或门槛见 [03-protocol.md §15](03-protocol.md) 与 `CHANGELOG.md`。

---

## 11. `pkg/api` — 高层门面

| 文件 | 职责 |
|---|---|
| `api.go` | `Config`、`StartNode`、身份与注册/登录/重连、`Connect`、打洞与 TCP 回退、被连方向、`Close` |
| `swarm.go` | 限速、`DownloadFile`、`ShareFile`/`registerShare`/`reannounceAll`、块供应（`serveSwarmChunkAuth` 授权 + `readSwarmChunk` 读块）、会话枚举、`GroupMembers` |
| `swarm_peer.go` | `ConnectSwarm`、`swarmPeerManager`（per-peer 会话缓存/单飞）、坏 peer 拉黑、`SetSwarmGroupKeys` |
| `stats.go` | `Stats`/`StatsString`、`Diagnose`/`DiagReport`、打洞可行性建议 |
| `helpers.go` | `deriveDeviceIdentity`（DeviceKey 确定性派生）、hex/JSON 小工具 |

**必须理解的四条编排逻辑**

1. **单一 UDP socket + 共享 TCP 监听**：`n.ep` 贯穿注册到会话；TCP 回退监听为节点级懒创建常驻。
2. **重连代数**：主动断开必须让在途重连作废（`bumpWatchGen` / `watchCancelled`）。
3. **重注册自愈**：60s 周期 `relogin`，服务器重置后取回原 ID，并触发 `reannounceAll`。
4. **限速隔离**：`n.limits` 是 Node 私有（同进程多 Node 互不影响）。
5. **群组隔离**：`sessParamsForGroup(group)` 把建连群组记入 `session.Params.Group`；
   `serveSwarmChunkAuth` 用它与共享登记的群组比对，跨群组一律拒绝。
   设备 KEY 会话的 group 为空，只能取未登记群组的（公开）共享。

---

## 11.5 `pkg/groupstore` — 群组存储（SQLite）

| 文件 | 职责 |
|---|---|
| `store.go` | 群组实体 CRUD、双密码哈希与校验、schema 迁移（`schemaVersion = 2`）、内存兜底模式 |

**关键类型**：`Group`（名称/备注/禁用状态/创建者/时间戳）、`Store`（`*sql.DB` 包装）、
`Created`（创建结果，含**一次性**返回的双明文密码）、`Stats`（`StatsOf` 汇总）。

**入口**：`Open(path)`（`":memory:"` → 内存）、`Create`、`Verify`、`RecoverAdmin`、
`ChangeSecurity`、`ResetPassword`、`ForceResetAdmin`、`SetDisabled`、`SetNote`、`Delete`、`List`、`StatsOf`。

**不变量**：

1. **明文密码永不落库**：只存 `hashPassword(group, password)`（域分隔 + 盐），校验走同一函数。
2. **双密码不同源**：管理密码可登录、安全密码只用于恢复；`Verify` 只接受管理密码。
3. **打开失败不阻断进程**：`Open` 失败返回 nil 且 `Memory()` 为真时，群组端点 503，信令/tracker 照常。
4. **schema 迁移幂等**：`migrate()` 建表 + `migrateColumns()` 补列，重复执行安全。
5. **删除不可逆**：`Delete` 删行；服务器侧还会连带删除该群组的 swarm 登记与会话。

驱动 `modernc.org/sqlite`（纯 Go）：**保持 `CGO_ENABLED=0` 交叉编译能力**是选它的唯一理由，
不要为了性能换成 cgo 驱动。

---

## 12. `pkg/lossy` — 弱网模拟

`Wrap(pc, lossOut, lossIn, delay)` 包装 `net.PacketConn`，按概率丢弃与随机延迟。
仅在 `Config.LossOut/LossIn/Delay` 非零时启用（`pkg/api/api.go:204`）。测试与演示专用，不进生产路径。

---

## 13. `cgo/` — C ABI 导出层

三个文件必须同步修改：

| 文件 | 内容 |
|---|---|
| `cgo/cgo.go` | `//export p2p_xxx_impl` Go 实现；句柄表（`int64 → Go 对象`）；事件队列（`evCh` 容量 1024）；panic 兜底 |
| `cgo/p2p.h` | **稳定 public header**（人工维护），含 `p2p_event` 布局与调用约定宏 |
| `cgo/exports_stdcall.c` | 32 位 Windows `__stdcall` 包装（`P2PEX`），把 `p2p_xxx` 转发到 `p2p_xxx_impl` |

**33 个公开符号**（含 `p2p_ensure_group`），`p2p_*_impl` 是 cgo 内部桥接符，**不属于 ABI**
（`scripts/check-abi.py` 会拒绝泄漏）。权威清单见 [05-api-surface.md §2](05-api-surface.md)，
与 `cgo/p2p.h` 一一对应（`scripts/check-docs.py` 会校验同步）。

---

## 14. `cmd/` 程序

### 14.1 `cmd/p2pserver`

flag：`-config`（默认 `config.json`）、`-port`（覆盖）、`-ip2`（覆盖）。
信号处理：SIGINT/SIGTERM → `Server.Close()`（3s 超时后强制退出）。

### 14.2 `cmd/p2pnode`

flag：`-server -tracker -dl -name -loss-out -loss-in -delay -latency -auto-reconnect
-keylen -version -exec`。
交互命令 27 条（`help` 可查，权威清单见 [05-api-surface.md §4.2](05-api-surface.md)）。
`current` 会话被网络协程与 stdin 协程共享，**全部读写经 `outMu`**。

为可测性抽取的两个纯函数（`main_test.go` 覆盖）：

| 函数 | 职责 |
|---|---|
| `parseExecSpec(spec)` | `-exec` 分号序列解析（去空白、丢空段、空串→nil） |
| `validateFlags(lossOut, lossIn, delay, keyLen)` | 参数范围校验（此前内联并直接 `os.Exit(2)`，无法测试） |
| `makeCommandSource(sc, cmds)` | 命令来源抽象（stdin 或 `-exec`）；命令解析与执行仍是同一份代码 |

---

## 15. `scripts/` 与 `examples/`

| 路径 | 用途 |
|---|---|
| `scripts/build-all.sh` | 全平台交叉编译（含 ABI 检查、DLL/so/dylib、头文件发布） |
| `scripts/build-dll.cmd` | 仅 Windows DLL 快速构建 |
| `scripts/check-abi.py` | 比对 `exports_stdcall.c` 公开 wrapper 与 `p2p.h`，拒绝 `*_impl` 泄漏 |
| `scripts/check-docs.py` | **文档一致性校验**（本目录引入）：导出符号/路由/CLI/配置字段 ↔ docs |
| `scripts/build-ui.sh` | 构建管理台前端到 `pkg/server/web/dist/`（产物必须提交） |
| `scripts/smoke.sh` | 端到端冒烟（起服务器 + 双节点，跑消息/文件/下载） |
| `examples/c · cpp · csharp · java · python · linux · go` | 各语言调用示例；`examples/linux/` 含 so 构建 Makefile |
| `易语言示例/` | 易语言（EPL）调用示例源码（`__stdcall` + 轮询模式） |

示例是**接口契约的第二份证据**：改导出函数的参数顺序/语义时，示例必须同步，否则会在 CI 之外静默失效。
