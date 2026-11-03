# 03 · 协议实现对照表

本文是 [PROTOCOL.md](../PROTOCOL.md) 的**实现侧对照**：逐条指出线上格式由哪段代码产生/消费，
并补齐根目录文档未覆盖的部分（信令安全信封、连接结果上报、swarm 控制帧与 tracker、群组鉴权、群组存在性）。

> 权威字节定义仍以 PROTOCOL.md 为准。两份文档冲突时：**PROTOCOL.md 为规范，本文为现状**——说明该改文档还是改代码。

---

## 1. 总览：五类报文

| 类别 | 外层 Type | 承载 | 是否加密 | 代码 |
|---|---|---|---|---|
| 打洞探测 | `0x01` | UDP | HMAC 认证 tag（非加密） | `pkg/secure` + `pkg/natdisco` |
| 握手 | `0x02`~`0x05` | UDP / TCP | HS1/HS2 HMAC；HS3/HS4 AES-GCM | `pkg/secure` + `pkg/session/handshake.go` |
| 会话数据 | `0x10` / `0x11` | UDP / TCP | 强制 AES-256-GCM | `pkg/session` + `pkg/rudp` |
| 信令 | `0x20` | UDP | 可选 HMAC 信封 | `pkg/wire` + `pkg/signaling` + `pkg/server` |
| tracker / 管理台 | — | HTTP 或 HTTPS | 可选 TLS（两项配置同时非空）；swarm 可选 `X-Group-HMAC` | `pkg/server/tls.go` + `pkg/swarm/task.go` |

外层包头 4 字节（`pkg/wire/wire.go:75`）：`'P'(0x50) '2'(0x32) 0x01 Type`。服务器与客户端共用一个解析器。

---

## 2. 打洞探测 PUNCH（`0x01`）

```
nonce   8B   随机（secure.PunchNonce）
tag    16B   HMAC-SHA256(punchKey, nonce)[:16]
```

| 环节 | 代码 |
|---|---|
| 密钥派生（无 challenge 的旧路径） | `secure.PunchKey(key)` — `hkdf(nil, SHA256("p2p-v1|"+KEY), "punch", 32)` |
| 密钥派生（当前主路径） | `secure.PunchKeyForChallenge(key, challenge)` — `hkdf(salt=challenge, ikm=keyRoot, "punch-v2", 32)` |
| 生成/校验 | `secure.PunchTag` / `secure.VerifyPunch`（恒时比较） |
| 发送 | `natdisco.Puncher.sendOne`（`natdisco.go:271`），250ms 间隔，向全部远端候选并发 |
| 接收 | `endpoint.dispatch` → 全部 punch handler（`endpoint.go:157`） |
| 确认 | `Puncher.handlePunch`（`:291`）：tag 合法即视为通路建立 |

> **实现差异**：PROTOCOL.md 只写了 `punchKey` 的 v1 派生。实际主路径（服务器连接流程）
> 用 challenge 作为 HKDF salt 派生一次性密钥——同一 KEY 的并发连接互不串线。
> 第三方兼容客户端需要实现 **v2 派生**才能与当前服务端/客户端互通。

---

## 3. 握手 HS1~HS4

### 3.1 会话密钥派生

```
salt   = nonceA(16) ‖ nonceB(16)
kI2R   = HKDF-SHA256(ikm=X25519(privA,pubB), salt, info="i2r", 32)
kR2I   = HKDF-SHA256(ikm=X25519(privB,pubA), salt, info="r2i", 32)
```

实现：`secure.FinishHS2` / `secure.FinishHS1` / `secure.deriveKeys`（`secure.go:355~388`）。

### 3.2 HS1 / HS2

| 报文 | 布局 | 生成 | 校验 |
|---|---|---|---|
| HS1 | `pubA(32) ‖ nonceA(16) ‖ tag(16)`，`tag = HMAC(hsKey, "HS1"‖pubA‖nonceA)[:16]` | `secure.NewHS1` | `HS1.Verify` |
| HS2 | `pubB(32) ‖ nonceB(16) ‖ tag(16)`，`tag = HMAC(hsKey, "HS2"‖pubB‖nonceB‖tagA‖shared)[:16]` | `secure.RespondHS2` | `FinishHS2` 内校验 |

`hsKey` 同样有 v1（`HandshakeKey`）与 v2（`HandshakeKeyForChallenge`，info=`handshake-v2`）两条路径。
主路径用 v2。

### 3.3 HS3 / HS4（加密确认）

包体 = `sessID(4, LE) ‖ ctr(8, LE) ‖ AES-256-GCM(明文 7B)`，AAD = 前 12 字节。
明文 = `sessID(4, **BE**) ‖ "HS3"|"HS4"(3)`。

| 环节 | 代码 | 备注 |
|---|---|---|
| 加密 | `Session.sendEncrypted`（`session.go:423`） | 计数器从 1 开始 |
| 解密+校验 | `session.decryptHSConfirmation`（`handshake.go:254`） | **外层 LE 与明文 BE 的 `sessID` 数值必须一致**，不能只认 magic |
| 解析 | `session.parseEncrypted`（`:275`） | 前 12 字节与数据包同构 |

> 这里是**全项目唯一**的两处大端：HS3/HS4 明文的 `sessID`，以及 TCP 流的 2 字节帧长前缀。

### 3.4 握手事件路由

`session.HSHub`（`handshake.go:25`）是会话握手的事件总线：

- `Bind(ep)` 把 hub 挂到 UDP 端点的 HS 分发。
- `Listen()` 返回 `(id, chan hsEvent)`；每个进行中的握手（发起方 1 个、被连方每 punch 1 个）各自 `Listen`。
- `DispatchT(tr, …)` 用于 TCP 流端点（每条拨入连接独立 `SetHSHandler` 后转发到 hub）。
- `matchHS`（`:242`）：流通路按 `PacketTransport` 身份匹配；UDP 按来源地址匹配。

---

## 4. 会话数据包（`0x10` DATA / `0x11` BEAT）

```
外层头 4B ‖ sessID 4B(LE) ‖ ctr 8B(LE) ‖ AES-256-GCM 密文（含 16B tag）
明文 = RUDP 帧（20B 帧头 + 载荷）；BEAT 明文为空
nonce = dir(1B) ‖ ctr(8B LE) ‖ 0…0 (共 12B)；dir: 发起→应答=1，应答→发起=2
AAD   = sessID ‖ ctr（前 12 字节）
```

| 环节 | 代码 |
|---|---|
| 组装外层 | `endpoint.BuildData`（`endpoint.go:191`） |
| 加密+发送 | `Session.frameOut`（`session.go:384`）——池化，稳态零分配 |
| 解密+重放 | `Session.Incoming`（`:444`）→ `secure.Cipher.Open`（`recvWindow = 4096`） |
| 分发到通道 | `endpoint.dispatch` 按 `sessID` 查 sink（`endpoint.go:176`） |

**TCP 承载**：包体前加 2 字节**大端**长度前缀（`endpoint/stream.go:126`），包体内部完全一致。
`n == 0` 视为连接关闭。超长帧返回 `ErrStreamFrameTooLarge`。

---

## 5. RUDP 帧（20 字节头）

```
0  2  Channel   通道号
2  4  Seq       发送序号
6  4  Ack       累计确认（< 该值全部已收）
10 4  Sack      位图：bit i = Ack+1+i 已收到
14 2  Wnd       接收窗口余量（包数）
16 1  Flags     bit0 = FIN
17 1  保留 = 0（严格解析拒绝非零）
18 2  Len       载荷长度（≤ MTU-20，默认 MTU 1200 ⇒ ≤ 1180）
20 Len payload
```

实现：`rudp.AppendFrame` / `UnmarshalFrameStrictMTU`（`rudp.go:73` / `:124`）。

严格解析拒绝：尾随字节、`Rsv != 0`、未知 Flags 位、`Len` 超过 MTU 声明。

**语义补充（实现细节）**

| 场景 | 行为 |
|---|---|
| `Len=0 && !FIN` | 纯 ACK，不占序号 |
| FIN | 占一个序号，可靠重传 |
| 累计 ACK 前跳上限 | `len(unacked) + 32 + 1`，超过视为伪造丢弃（防持锁长循环） |
| 回绕 | 以 `diff < 1<<31` 判断"ack 领先" |
| SACK 快速重传 | 缺口后第 3 个包已被 SACK 且距上次发送 ≥ RTO/4 |
| 流模式（TCP） | 关闭 RTO 重传与快速重传；最老未确认段停滞 30s 判死 |
| 接收缓冲越界 | 越过 `RecvBuf + 64KB` 判死通道（防读方停滞时内存无界） |

---

## 6. 控制通道（Channel 0）帧

```
Type 1B ‖ Flags 1B ‖ MsgID 4B ‖ Len 4B ‖ Payload(Len)
```

| Type | 名称 | 方向 | Payload |
|---|---|---|---|
| 1 | `CtrlUser` | 双向 | 用户消息（≤ 4MB-10） |
| 2 | `CtrlUserAck` | 双向 | 空；`MsgID` 回显 |
| 3 | `CtrlFileResult` | 接收→发送 | `fileID(u16) + ok(u8) + err(str16)` |
| 4 | `CtrlResumeAt` | 接收→发送 | `fileID(u16) + offset(u64 LE)` |
| 5 | `CtrlFileHeader` | 发送→接收 | JSON `{"name","size","sha256"}` |
| 6 | `CtrlBye` | 双向 | 空（触发对端 `ErrKicked`） |
| 7 | `CtrlSwarmChunkReq` | 请求→供给 | `fileKey(32B 原始 hex 解码) + chunkIndex(u32 LE)` |
| 8 | `CtrlSwarmChunkResp` | 供给→请求 | `fileKey(32B) + chunkIndex(u32) + dataLen(u32 LE) + data`；**`dataLen == 0` 表示拒绝** |

`Flags bit0 = CtrlFlagNeedAck`：请求/回执对。
实现：`pkg/session/control.go`（常量）与 `dispatchCtrl`。

> **`dataLen == 0` = 拒绝**：供给方在"未共享 / 请求方无权限（跨群组）/ 读取失败"时
> 回 `dataLen=0`。请求方必须把它转成 `ErrSwarmChunkRejected`，**不得**当成合法空块
> 写入文件——否则越权取块会表现为"下载成功但内容为零字节"的静默损坏。
> 用 0 作标记是安全的：`TotalChunks` 对任何非空文件都不会产生零长块（末块≥1 字节），
> 空文件本身没有可请求的块。拒绝原因不细分为三种，避免被用来枚举共享清单。

**Type 7/8 是 PROTOCOL.md 未覆盖的扩展**（seeding 拉块），定义在 `pkg/session/session.go:66` 的常量组。

---

## 7. 文件通道

```
[CtrlFileHeader 帧]  ← 通道 0 上先协商（发送方在文件通道首帧发送）
[原始文件字节流]      ← 由 RUDP 保证顺序与完整性，块大小 256KB
[FIN]                ← 占一个序号
```

| 阶段 | 行为 |
|---|---|
| 通道分配 | 发起方偶数（2,4,…），应答方奇数（1,3,…）；`allocChannel` 耗尽报错不回绕 |
| 发送前置 | 计算 SHA-256 → 发 header → 等 `RESUME_AT`（重发 header 上限 3 次；**绝不默认 offset=0**） |
| 接收 | 写 `.p2ppart`，同步写 `.p2ppart.meta`（sha256+size），实时算 SHA-256 |
| 完成 | 校验通过 → 改名正式文件（重名自动加序号）；回 `CtrlFileResult` |
| 中断 | 保留 `.p2ppart` + `.meta`；重连后 `RESUME_AT` 续传 |

实现：`pkg/session/file.go`。`sanitizeName` 防路径穿越，`partialBusy` 防跨会话同名并发。

---

## 8. 信令（`0x20`）

### 8.1 信令帧

```
ReqID 4B ‖ Type 2B ‖ Len 2B ‖ Payload(Len)
```

`Len` 仅 16 位 ⇒ 单帧 payload ≤ 65535（`wire.ErrSignFrameTooLarge`）。
严格解析：`UnmarshalSignStrict` 拒绝尾随字节。

### 8.2 **信令安全信封**（PROTOCOL.md 未覆盖）

当服务器 `sig_secure` 或 `sig_replay` 开启时，客户端在 payload 尾部附加：

```
ts      8B   unix 秒（LE）
nonce  16B   随机
mac    32B   HMAC-SHA256(secret, payload ‖ ts ‖ nonce)
```

`SecTailSize = 8+16+32 = 56`。实现：`wire.SealSign` / `wire.OpenSign`（`wire.go:28` / `:45`）。

| 服务器行为 | 条件 |
|---|---|
| 验 HMAC 失败 → 回 `SEC:密钥|窗口|服务器时间` 错误应答 | 密钥不匹配 |
| 时间戳超窗 → 回同格式错误应答，`stale=true` | 时钟偏差或重放 |
| nonce 重复 → **静默丢弃**（不回包） | 重放 |
| nonce 首见 → 记录并放行 | 正常 |

客户端 `signaling.applyServerSecurity`（`client.go:246`）解析 `SEC:` 前缀应答：`密钥|窗口|-` 中
密钥为 `-` 表示"密钥不变，只校时"，`窗口` 为 0 表示不变。全程对开发者无感。

### 8.3 信令消息布局（实现对照）

| # | 消息 | 方向 | 布局 | 代码 |
|---|---|---|---|---|
| 1 | `REGISTER_REQ` | C→S | `pub(32) + salt(16) + keyHash(32) + name(str16) + keyPlain(str16) + apiVer(u32) + os(str16) + arch(str16) + version(str16) + regSig(64)` | `server.go:915` / `client.go:315` |
| 2 | `REGISTER_RSP` | S→C | `err(str16) + id(u32)` | 同上 |
| 3 | `LOGIN_REQ` | C→S | `id(u32) + ts(u64) + sig(64) + nat(u8) + cands` | `server.go:1013` / `client.go:343` |
| 4 | `LOGIN_RSP` | S→C | `err(str16) + observedAddr + hasIP2(u8) + ip2(4B)` | 同上 |
| 5 | `HEARTBEAT_REQ` | C→S | `id(u32) + ts(u64) + nat(u8) + sig(64) + [cands]` | `server.go:1085` / `client.go:401` |
| 6 | `HEARTBEAT_RSP` | S→C | `err(str16)` | 同上 |
| 7 | `NATTEST_REQ` | C→S | `sub(u8)`（0/1/2/3） | `server.go:1156` / `client.go:506` |
| 8 | `NATTEST_RSP` | S→C | `sub(u8) + observedAddr + err(str16)` | 同上 |
| 9 | `CONNECT_CHAL_REQ` | C→S | `targetID(u32)` | `server.go:1181` / `client.go:580` |
| 10 | `CONNECT_CHAL_RSP` | S→C | `online(u8) + salt(16) + challenge(16) + err(str16)` | 同上 |
| 11 | `CONNECT_REQ` | C→S | `targetID(u32) + proof(32) + nonce(16) + challenge(16) + [isSwarm(u8)]` | `server.go:1214` / `client.go:612` |
| 12 | `CONNECT_RSP` | S→C | `err(str16) + devNAT(u8) + cands` | 同上 |
| 13 | `PUNCH_REQ` | S→被连方 | `controllerID(u32) + ctrlAddr + ctrlNAT(u8) + challenge(16) + isSwarm(u8) + ctrlCands` | `server.go:1559` / `client.go:674` |
| 14 | `PUNCH_ACK` | 被连方→S | `challenge(16)` | 同上 |
| 15 | `CONNECT_REPORT_REQ` | C→S | 见 §8.4 | `server.go:1379` / `client.go:441` |
| 16 | `CONNECT_REPORT_RSP` | S→C | `err(str16)` | 同上 |

**候选列表编码**：`count(u8) + count × { proto(u8) + family(u8) + ip(4/16B) + port(u16 LE) }`。
`proto`：0=UDP，1=TCP（`wire.ProtoUDP/ProtoTCP`）。上限 255 条（`ValidateCands`）。

**连接 proof**

| 模式 | 公式 |
|---|---|
| 普通（设备 KEY） | `HMAC-SHA256(argon2id(KEY,salt), challenge ‖ LE32(targetID) ‖ nonce)` |
| swarm（群组） | `HMAC-SHA256(GroupKey, challenge ‖ LE32(targetID) ‖ nonce)`；服务器白名单为空时不校验 |
| 服务器端对比 | 普通模式 `hmac.Equal(mac, proof)`；swarm 模式逐个白名单密钥试 |

### 8.4 **连接结果上报**（PROTOCOL.md 未覆盖）

`CONNECT_REPORT_REQ` payload：

```
challenge(16) reporterID(u32) targetID(u32)
isSwarm(1) udpAttempt(1) udpSuccess(1) udpTimeout(1)
tcpAttempt(1) tcpSuccess(1) tcpTimeout(1) sessionSuccess(1)
transport(str16)      // "" | "udp" | "tcp"
durationMs(u64)  ts(u64)  requestID(str16 ≤128)
sig(64)               // Ed25519 over secure.ConnectReportMessage(...)
```

服务器校验链（顺序即拒绝顺序）：

1. 字段完整性与边界（`durationMs ≤ 24h`、`requestID` 非空 ≤128、`sig` 64B）
2. `transport` ∈ {"", "udp", "tcp"}
3. **结果一致性**：swarm 模式下 `transport=udp` 必须 `udpAttempt&&udpSuccess`，`tcp` 同理；
   非 swarm 模式 `transport != ""` 必须 `sessionSuccess`
4. 超时一致性：`udpTimeout ⇒ udpAttempt && !udpSuccess`；TCP 同理
5. 时间戳在重放窗口内
6. 与 `connectAuth[challenge]` 的 reporter/target/isSwarm 匹配且未过期
7. `requestID` 幂等（同 ID 重发返回成功；不同 ID 拒绝）
8. Ed25519 签名校验
9. 落库：`lifetime.recordConnect` + 事件

**意义**：服务器不参与数据面，但通过这些自报数据获得 P2P 成功率统计（管理台 P2P 统计页）。
签名与授权关联防止伪造统计。

---

## 9. NAT 类型判定

见 [02-modules.md §6](02-modules.md#6-pkgnatdisco--nat-检测与打洞) 的决策树。
类型码：`0` 未知 / `1` 全锥 / `2` 地址受限锥 / `3` 端口受限锥 / `4` 对称 / `5` 受限锥或全锥（无法细分）/ `6` 无 NAT。

---

## 10. swarm：客户端 ↔ tracker（HTTP）

所有请求体上限 1MB。认证：`swarm_group_keys` 白名单非空时要求头
`X-Group-HMAC: hex(HMAC-SHA256(群组密钥, 请求体))`（`swarm.GroupHMAC`）；
白名单为空 = 开放模式（客户端间自行鉴权）。

| 端点 | 方法 | 请求体 | 响应 | 客户端 |
|---|---|---|---|---|
| `/swarm/register` | POST | `swarmManifestJSON` | `{"ok":true}` | `TrackerClient.RegisterManifest` |
| `/swarm/announce` | POST | `{file_key,node_id,bitmap(base64),uploaded,downloaded,p2p_chunks,http_chunks}` | `{"ok":true}` | `AnnounceEx` |
| `/swarm/presence` | POST | `{node_id,group}` | `{"ok":true}` | `Presence` |
| `/swarm/peers` | GET | `?file_key=` | `SwarmState{manifest,peers,conn_total}` | `QueryPeers(Context)` |
| `/swarm/manifest` | GET | `?file_key=` | `Manifest` | `QueryManifest(Context)` |
| `/swarm/credit` | POST | `{file_key, group, downloader_id, seeder_id, credit_bytes, request_id, ts, device_sig(hex)}` | `{"ok":true}` | `Credit(Context)` |

`swarmManifestJSON` 与 `swarm.Manifest` 字段一致：
`file_key, name, group, url, size, chunk_size, chunk_hashes[], sha256`。

`/swarm/announce` 请求体：`{file_key, node_id, bitmap(base64), uploaded, downloaded, p2p_chunks, http_chunks}`；
`uploaded/downloaded` 是**本节点单调累计值**（服务器按取大记录，不是增量）。

`/swarm/credit` 的 `device_sig` = `Ed25519(下载方私钥)` over `secure.CreditMessage(fileKey, group, downloaderID, seederID, bytes, ts, requestID)`；
服务器按 `request_id` 幂等去重（10 分钟窗口，`creditSeen`），重复上报返回成功但不重复计账。
单次 `credit_bytes` 上限 64MB，`seeder_id` 必须存在且在 `group` 内。

**服务端上限**（`pkg/server/swarm.go:79`）
`maxSwarmEntries=5000` 文件、`maxManifestHashes=100000` 块/清单、`maxCreditBytes=64MB` 单次上报、
`maxCreditSeen=100000` 记录、`maxGroupsPerNode=64`、`maxGroupNameLen=128`。
清单冲突（同 fileKey 不同 url/size/chunk_size/sha256/hashes）→ `manifest conflict`。

---

## 11. swarm：客户端 ↔ 客户端

签约在**已建立的加密会话**上（`CtrlSwarmChunkReq/Resp`，见 §6）。
`fileKey` 是 64 位 hex 的整包 SHA-256，协议层传输时解码成 32 字节原始值。

拉块流程：

```
下载方                                    做种方
  RequestSwarmChunk(fileKey, idx, timeout)
    ├─ 注册等待 channel（键 = fileKey32+idx4）
    └─ 发 CtrlSwarmChunkReq ──────────────►
                                              serveSwarmChunk：
                                                provider(fileKey, idx)
                                                → 读盘（按清单 chunk_size）
                                                → WaitUpload（上传限速）
                                                → 累计上传量，满一块公告 tracker
                              ◄────────────── CtrlSwarmChunkResp(fileKey,idx,len,data)
    ├─ 校验 SHA256 == manifest.ChunkHashes[idx]
    ├─ 不符 → ReportBad()（Node 级拉黑，3 次/10min）
    └─ 相符 → ReportGood(n)（累加贡献，每 64KB 上报 /swarm/credit）
```

**并发同键请求**：后到者注册独立 channel（键加后缀），响应按前缀广播投递到全部等待者。
`ctrlFrameMax` 限制单块响应 ≤ 4MB。

---

## 12. 群组与群组鉴权

| 概念 | 定义 |
|---|---|
| 群组密钥（GroupKey） | 任意字符串，同时充当**群组名**（`/api/group?qz=` 的 `qz`）与 HMAC 密钥 |
| 服务器白名单 | `swarm_group_keys` 非空时，tracker 与 swarm 连接必须通过 HMAC 校验 |
| 开放模式 | 白名单为空：服务器不鉴权，群组隔离**完全由客户端密钥派生保证**（无密钥无法打洞/握手） |
| 群组存在性（presence） | 客户端 `SetSwarmGroupKeys`/`AppendSwarmGroupKey` 后立即 `POST /swarm/presence`；管理台设备表"群组"列来源 |

**关键设计**：即使开放模式，无群组密钥的攻击者也无法完成 swarm 打洞与握手——
打洞密钥 `PunchKeyForChallenge(GroupKey, challenge)`、握手密钥 `HandshakeKeyForChallenge(GroupKey, challenge)`
都由群组密钥派生。服务器只是"不知道谁是群组成员"，安全性不依赖它。

### 12.1 群组已是**实体**（v2）

引入 `pkg/groupstore`（SQLite）后，"群组名"不再是“任意字符串即群组”；它是一张表里的行。
三个层面叠在一起，**层次不能混**：

| 层面 | 机制 | 保护什么 |
|---|---|---|
| 1. 传输密钥派生 | `GroupKey` 派生打洞/握手密钥 | 无密钥者无法入群传输（**不依赖服务器**） |
| 2. 服务器准入 | `enforce_group_exist`：先开才存在 | 防止任意字符串冒充群组，让管理台群组视图有意义 |
| 3. 群组后台鉴权 | 双密码登录，作用域 `group:<name>` | 防止非管理员查看/删除该群组运营数据 |

**关键不变**：第 2 层是**易用性与运营可见性**的保障，不是安全边界。关掉 `enforce_group_exist`
（或走升级安全网自动降级）不影响第 1 层的隔离强度。反过来，只看第 2 层就以为安全是错的——
偷到群组名的攻击者仍拿不到密钥，仍无法建连。

**准入查询协议**：`GET /api/group/exists?qz=<name>` → `{allowed, registered, enforce}`。
**只返布尔值**，不返群组列表/创建时间/备注——否则公网可枚举全部群组名。

**准入判定的失败语义是 fail-open**：群组库**故障降级**（`Memory()`）时 `groupAllowed`
返回 `true`（放行），理由是把附属能力故障放大成“全部拒绝入群”会连带搞死信令。

注意触发条件：是 `gs.Memory()`（磁盘库打不开的降级）而**不是** `gs == nil`——
`groupstore.Open` 失败时总是降级到内存库而不返回 nil。配置 `group_db: ":memory:"`
是**有意**使用内存库，不算故障。

这意味着**库损坏时准入实际失效**，靠可观测字段而不是靠报文发现：

- `GET /api/group/exists` → `allow_reason: "storage_degraded"`、`storage_degraded: true`
- `GET /api/admin/groups` → `memory_mode: true`

`allow_reason` 的完整取值：`registered` / `whitelist` / `open_mode` / `storage_degraded` /
`disabled` / `not_registered` / `query_error`。详见 [07-operations.md](07-operations.md)。

---

## 13. Web 管理接口协议细节

### 13.1 认证

两套凭据，作用域不同（存储见 [11-admin-console.md §2.1](11-admin-console.md#21-会话不在进程内重要变化)）：

| 角色 | 登录 | 头 | 作用域 |
|---|---|---|---|
| 系统管理员 | `POST /api/login` `{"password":"…"}` 或 `X-Auth-Token` | `X-Auth-Token: <token>` | 全局 |
| 群组管理员 | `POST /api/group/login` `{"group","password"}` | `X-Group-Token: <token>` | `group:<name>` |

- Token 为 32 hex，24h 有效期
- **会话持久化到群组 SQLite**（非进程内 map）；服务器重启时 `RevokeAll()`
- 群组被禁用/删除/重置密码时**按作用域批量沏销**
- 登录防爆破：同 IP 连续 5 次失败 → 锁 10 分钟（`loginGuard`）；失败与解锁写 `manage` 事件
- 变更类端点强制 POST（`postOnly`），已认证端点请求体上限 1MB（`MaxBytesReader`）

### 13.2 公开端点限流

`publicLimit` 覆盖：同 IP 60 次/分钟（`webRL`，独立于 UDP 信令限流表）。

| 端点 | 备注 |
|---|---|
| `/api/login` | |
| `/api/group` | 群组公开查询（`p2pnode group members` 使用；**管理台无对应页面**） |
| `/api/group/exists` | 准入校验（高频，客户端入组前必问） |
| `/api/group/create` | 带 `group_create_key` 校验 |
| `/api/group/login` | |
| `/api/group/recover` | |
| `/api/security` | 客户端自动适配信令安全 |
| `/api/ws-ticket` | 一次性 WS 票据（浏览器 WS 无法设自定义头） |

`/healthz` **不限流也不鉴权**（供 LB / k8s probe 高频轮询），且不返回业务数据。
tracker 端点走**独立**分表（`tracker|read|` / `tracker|write|`）：写 60/min、读 300/min，
见 [§10](#10-swarm客户端--trackerhttp) 与 [08 §35](08-invariants-and-traps.md)。

### 13.3 响应约定

统一 `Content-Type: application/json; charset=utf-8`；错误走
`http.Error(w, {"error":"…"}, statusCode)`。`200` 之外的语义：

| 状态码 | 含义 |
|---|---|
| 400 | 参数非法（缺 `qz`、`qz` 超长、JSON 解析失败） |
| 401 | Token 缺失/过期 |
| 403 | 已认证但越权（如跨群组删文件、群组已禁用） |
| 405 | 变更端点收到非 POST |
| 429 | 公开端点限流 / 登录失败锁定 |
| 429 | swarm 登记超容量（`swarm registry full` / `too many chunks`） |
| 503 | 群组库不可用（打开失败→内存模式失败）；**信令与 tracker 不受影响** |

### 13.4 WebSocket 帧格式

WS 只传服务端 → 客户端单向快照，客户端帧被忽略。

```json
{ "type": "snapshot", "data": { ... } }
```

| 频道 | `data` 内容 |
|---|---|
| `/ws/admin` | `{overview, devices}`（与 `/api/overview` + `/api/devices` 同字段） |
| `/ws/group` | 本群组的 `nodes` / `files` / P2P 统计（与 `/api/group/*` 同字段） |

**握手前鉴权**：连接 URL 必须带 `?ticket=`，票据由 `POST /api/ws-ticket` 换取（60s 有效、用后即焚）。
票据无效/过期 → HTTP 401 拒绝升级，不进入 WS 会话。

**服务端行为**：25s ping、75s pong 超时、每连接队列 8 帧、全局 200/单 IP 10 连接上限、
拉拒跨站 Origin（无 Origin 的 CLI 放行）。详见 [11-admin-console.md §7](11-admin-console.md)。

---

## 14. 事件（Event）结构

管理台 `/api/events` 与「事件」页的数据单元（`pkg/server/events.go:12`）：

| 字段 | 说明 |
|---|---|
| `time` | 事件时间 |
| `kind` | `register` / `login` / `connect` / `keyfail` / `system` / `manage` |
| `text` | 人类可读描述 |
| `event_id` / `run_id` | 事件序号 / 本次运行 ID（跨内部重启保持） |
| `status` | `ready` / `accepted` / `online` / `authorized` / `completed` / `failed` / `rejected` / `blocked` … |
| `result` | 机器可读结果（`registered` / `signaling_authorized` / `success` / `failure` / `config_created` …） |
| `transport` | `udp` / `tcp`（连接类事件） |
| `actor_id/name/addr` | 发起方 |
| `target_id/name/addr` | 目标方 |
| `group` | 群组 / `swarm` |
| `os/arch/version` | 客户端元数据（注册事件） |
| `error` | 失败原因 |
| `latency_ms` | 连接耗时（连接结果事件） |

事件环：`event_max` 条（0 = 不限），头索引环形缓冲，追加 O(1)。

---

## 15. 协议版本与兼容策略

### 15.1 三个版本号，不要混用

| 名称 | 当前值 | 真源 | 含义 |
|---|---|---|---|
| **发行版本** | `1.0.0` | `buildinfo.Version`（`-ldflags -X` 注入） | 给人看的发布号，与兼容性无关 |
| **协议版本** | `1` | `wire.ProtocolVersion` | 线上**语义**兼容性；变化即不兼容 |
| **帧格式版本** | `1` | `wire.Version`（外层包头第 3 字节） | 仅指字节布局，不含语义 |

`wire.ProtocolVersion` 是唯一真源，三处引用它而**不得各自定义数字**：

- `buildinfo.ProtocolVersion`（别名）
- `cgo` 的 `p2p_version()`（C ABI）
- `web/src/lib/version.ts` 的 `PROTOCOL_VERSION`（前端副本，前端不是 Go 程序）

`scripts/check-docs.py` 会静态断言四处一致 + `CHANGELOG.md` 已记录当前版本。
拆成多份是为了各自能独立 import；靠校验器保证不漂移。

### 15.2 版本的携带方式

| 入口 | 携带位置 | 缺失时 |
|---|---|---|
| 信令注册 | `REGISTER_REQ` 的 `apiVer(u32)` | 视为 0 |
| P2P 握手 | `HS1`/`HS2` 末字节（第 65 字节 `Proto(u8)`） | 包长不对 → 直接拒绝 |
| swarm tracker HTTP | 请求头 `X-Protocol-Version` | 视为 0 |
| 管理台 HTTP | 请求头 `X-Protocol-Version` | 视为 0（**不校验**，见 15.4） |

**为什么握手版本在末尾**：`HS1`/`HS2` 的 HMAC Tag 覆盖 `Pub||Nonce`，
把 `Proto` 放在末尾则不改变 Tag 的计算范围；放在头部会改变覆盖内容，
使"引入版本"本身变成对 Tag 语义的破坏。

**`Proto` 字节不参与认证**：它不进入 HMAC，因此可被篡改。
这是刻意的——认证由 Tag 与 HS2 的共享密钥证明完成，版本只是一个协商提示；
被篡改成更高值也不会获得任何权限（服务端只做"低于门槛则拒绝"）。

### 15.3 校验矩阵（谁拒绝谁）

| 入口 | 校验 | 拒绝方式 |
|---|---|---|
| 信令注册 `REGISTER_REQ` | ✅ | `SigRegisterRsp` 带错误文案 |
| P2P 握手 `HS1`/`HS2` | ✅ **双向** | 应答方不回 HS2；发起方丢弃该 HS2 |
| `POST /swarm/register` | ✅ | `426 Upgrade Required` + 文案 |
| `POST /swarm/announce` | ✅ | 同上 |
| `POST /swarm/presence` | ✅ | 同上 |
| `POST /swarm/credit` | ✅ | 同上 |
| `GET /swarm/peers` | ❌ 豁免 | 只读查询，无持久副作用 |
| `GET /swarm/manifest` | ❌ 豁免 | 同上 |
| `/healthz` | ❌ 豁免 | 探活被挡会导致编排系统反复重启 |
| `/api/security` | ❌ 豁免 | 客户端靠它**询问**版本；挡它会造成死锁 |
| `/api/group` | ❌ 豁免 | 游客查询，无凭据 |
| 管理台 `/api/*` | ❌ **不校验** | 前后端同包发布，proto 天然一致 |

**双向校验的含义**：应答方在 `RespondHS2` **之前**判 `h1.Proto`，低于门槛则不回包
（不消耗 X25519 运算）；发起方在收到 HS2 后判 `h2.Proto`。两侧门槛来自各自的
`Params.MinProtoVersion`（服务器侧来自 `min_api_version`）。

### 15.4 为什么管理台不校验

管理台**与人交互**：版本错配会立刻表现为页面异常，人一眼能看出来，刷新即恢复。
给它加门槛的收益接近零——前端与后端是**同一个二进制**（`web/dist` 由 `embed`
编进 `p2pserver`），版本天然一致；唯一会错配的是浏览器缓存了旧 JS，
而 `mountUI` 已对 `index.html` 设 `Cache-Control: no-cache`（见 `docs/11`），
这条路径本身已被堵住。

**不是**因为"加门槛会把管理员锁在门外"——那只是实现时必须避免的坑
（若将来要加，`/api/config` 必须保留豁免，否则被挡的人改不了门槛）。
把它当作不加校验的理由是不准确的：真正的原因是收益为零，而不是风险太高。

需要的自动化的客户端（`p2pnode` / 集成方）走信令注册与 P2P 握手，那些都校验。

### 15.5 错误文案

统一格式（服务器与客户端两侧一致）：

```
[可选前缀]版本过低，最低接入通信协议的版本是:<min>，当前通信协议版本是:<peer>
```

`config.json` 的 `min_ver_msg` 非空时作为**前缀**拼在前面，数字句始终存在。
这样历史配置不失效，而"我差多少"始终可读——此前默认文案不含任何数字，
被拒的人既不知道门槛也不知道自己的版本。

### 15.6 部署顺序

先升级服务器并保持 `min_api_version` 不变 → 再升级客户端 → 最后提高门槛。

初始发布 `min_api_version = 0`（不拒绝任何版本）：提高门槛是运营决策，
应在客户端铺开之后进行。

### 15.7 已移除的兼容分支

注册签名（`regSig`）是**强制**的：缺失/畸形/失配一律拒绝。历史兼容逻辑已在
`62e8e40 refactor: 移除全部历史兼容逻辑——协议版本回归 v1，注册签名强制化` 中移除，
不要再引入"可选签名"分支。

`HS1`/`HS2` 从 64 字节改为 65 字节（v1.0.0）：旧格式包长不符会被直接拒绝，
不做"当作 proto=0 兼容"的处理——静默兼容会让"包被中间设备截断一字节"与
"对端很旧"无法区分，排障时极难定位。
