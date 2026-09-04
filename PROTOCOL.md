# P2P 框架协议规范（字节级）

> 版本 v1。所有信令/RUDP/控制帧多字节整数为小端（LE）；TCP StreamEndpoint 的 2 字节帧长度前缀是历史兼容格式，实际为大端（BE）。字符串为 UTF-8，前缀 `len(u16)` 或 `len(u32)` 视上下文。
> 本文描述当前实现的真实线上格式，供第三方实现兼容客户端 / 排障抓包使用；严格解析器会拒绝尾随、超长和未知枚举。

## 1. 外层包头（4 字节）

所有客户端间/客户端与服务器的 UDP 包共享此包头：

```
偏移  长度  字段
0     1    Magic0 = 'P' (0x50)
1     1    Magic1 = '2' (0x32)
2     1    Version = 1
3     1    Type
```

Type 取值：

| 值 | 类型 | 方向 | 说明 |
|---|---|---|---|
| 0x01 | PUNCH | 任意 | 打洞探测（握手前） |
| 0x02 | HS1 | 发起→应答 | 握手第一步 |
| 0x03 | HS2 | 应答→发起 | 握手第二步 |
| 0x04 | HS3 | 发起→应答 | 握手确认（加密） |
| 0x05 | HS4 | 应答→发起 | 握手确认（加密） |
| 0x10 | DATA | 双向 | 会话数据（加密） |
| 0x11 | BEAT | 双向 | 心跳（加密） |
| 0x20 | SIGN | 双向 | 客户端↔服务器信令 |

## 2. 打洞探测 PUNCH（包体 24 字节）

```
nonce   8B   随机
tag     16B  HMAC-SHA256(punchKey, nonce) 截断 16 字节
```

- `punchKey = HKDF-SHA256(ikm=SHA256("p2p-v1|"+KEY), info="punch", L=32)`；使用服务器 challenge 的连接还会通过 challenge 派生一次性 v2 punch/handshake key。

## 3. 握手

`hsKey = HKDF-SHA256(SHA256("p2p-v1|"+KEY), info="handshake", L=32)`。

### 3.1 HS1（包体 64 字节）

```
pubA    32B  发起方 X25519 公钥
nonceA  16B  随机
tag     16B  HMAC-SHA256(hsKey, "HS1"||pubA||nonceA) 截断 16B
```

### 3.2 HS2（包体 64 字节）

```
pubB    32B  应答方 X25519 公钥
nonceB  16B  随机
tag     16B  HMAC-SHA256(hsKey, "HS2"||pubB||nonceB||tagA||shared) 截断 16B
```

`shared = X25519(privB, pubA)`。双方由此派生会话密钥：

```
salt = nonceA || nonceB
kI2R = HKDF-SHA256(ikm=shared, salt=salt, info="i2r", L=32)  发起方→应答方
kR2I = HKDF-SHA256(ikm=shared, salt=salt, info="r2i", L=32)  应答方→发起方
```

### 3.3 HS3 / HS4（包体 = 12B 明文头 + AEAD 密文）

包体布局与会话数据包一致（见 §4），AEAD 密文明文为：

```
sessID  4B  会话 ID（HS3 由发起方生成；HS4 回显）
magic   3B  "HS3" 或 "HS4"
```

HS3 用 kI2R 加密、HS4 用 kR2I 加密，计数器从 1 开始递增。

## 4. 会话数据包 DATA / BEAT

```
外层包头(4B)
sessID  4B
ctr     8B   发送方向计数器（每包 +1，从 1 开始）
ciphertext   AES-256-GCM 密文（含 16B tag）
```

- nonce = `dir(1B) || ctr(8B LE)` 补零至 12 字节。dir：发起→应答=1，应答→发起=2。
- **AAD = 包体的前 12 字节（sessID+ctr）**。
- 接收方校验 ctr 单调（滑动窗口 4096 防重放）。
- BEAT 的明文为空（仅认证）。接收任何有效包即刷新存活计时。

## 5. RUDP 帧（DATA 包的明文 = 一帧）

帧头 20 字节 + 载荷：

```
偏移  长度  字段
0     2    Channel   通道号
2     4    Seq       发送序号
6     4    Ack       累计确认（小于该值全部已收）
10    4    Sack      选择性确认位图：bit i = Ack+1+i 已收到
14    2    Wnd       接收窗口余量（包数）
16    1    Flags     bit0=FIN
17    1    保留 = 0
18    2    Len       载荷长度（≤ MTU-20，默认 MTU=1200）
20    Len  载荷
```

- `Len=0 且无 FIN` 的帧为纯确认帧，不占序号。
- FIN 占一个序号，按可靠数据重传；对端读完缓冲后收到 EOF。
- 确认/重传/窗口/拥塞语义见 DESIGN.md §3。

## 6. 控制通道（Channel 0）帧

帧头 10 字节 + 载荷：

```
偏移  长度  字段
0     1    Type
1     1    Flags     bit0 = 需要应用级回执
2     4    MsgID
6     4    Len
10    Len  Payload
```

Type：`1`=用户消息、`2`=用户回执（Payload 空）、`3`=文件结果、`4`=续传偏移、`5`=文件头、`6`=BYE。

- 文件结果 Payload：`fileID(u16) + ok(u8) + err(len-prefixed string)`
- 续传偏移 Payload：`fileID(u16) + offset(u64)`

## 7. 文件通道

通道号：发起方占用偶数（2,4,…），应答方占用奇数（1,3,…）。

```
[CtrlFileHeader 帧]  Payload = JSON {"name":"x","size":N,"sha256":"hex"}
[原始文件字节流]      由 RUDP 保证顺序与完整性
[FIN]
```

接收方读文件头后回 `RESUME_AT(offset)`（经控制通道），发送方从该偏移续传；
接收方实时计算 SHA-256，完成后回 `FILE_RESULT` 并将 `.p2ppart` 改名为正式文件。

## 8. 信令（Type=0x20，客户端↔服务器）

### 8.1 信令帧

```
ReqID   4B
Type    2B
Len     2B
Payload Len
```

ReqID 由请求方生成，应答方原样返回；请求方按 ReqID 匹配应答。

### 8.2 信令消息

**REGISTER_REQ**（注册，UDP）：`pub(32, Ed25519) + salt(16) + keyHash(32, Argon2id) + name(str16) + keyPlain(str16, 兼容旧客户端；新客户端发送空值) + apiVersion(u32) + [os(str16) + arch(str16) + version(str16)] + [regSig(64)]`
- `regSig = Ed25519 over "p2p-register-v1\x00" || pub || salt || keyHash || len(name)(u16 LE) || name || len(keyPlain)(u16 LE) || keyPlain`（API v2 起尾部可选）
- 服务器规则：载荷中携带 regSig 即校验，失配拒绝；**同公钥重注册强制要求 64 字节签名**（防冒用公钥覆盖 keyHash 造成授权 DoS），v1 旧客户端重注册被拒绝
**REGISTER_RSP**：`err(str16) + id(u32)`

**LOGIN_REQ**（上线，UDP）：`id(u32) + ts(u64) + sig(64, Ed25519 over "login"||id||ts 的当前 v1 向量) + nat(u8) + 候选列表`
**LOGIN_RSP**：`err(str16) + 观测公网地址 + hasIP2(u8) + [ip2(4B)]`

**HEARTBEAT_REQ**（UDP）：`id(u32) + ts(u64) + nat(u8) + sig(64, Ed25519 over "beat"||id||ts 的当前 v1 向量) + 可选候选列表`
**HEARTBEAT_RSP**：`err(str16)`

**NATTEST_REQ**：`sub(u8)`（0=主端口应答 1=请求副端口回包 2=请求第二IP回包 3=发往副端口探测）
**NATTEST_RSP**：`sub(u8) + 观测地址 + err(str16)`

**CONNECT_CHAL_REQ**（连接方）：`targetID(u32)`
**CONNECT_CHAL_RSP**：`online(u8) + salt(16) + challenge(16) + err(str16)`

**CONNECT_REQ**（连接方）：`targetID(u32) + proof(32) + nonce(16) + challenge(16)`
- `proof = HMAC-SHA256(argon2id(KEY,salt), challenge || targetID(u32 LE) || nonce)`
**CONNECT_RSP**：`err(str16) + devNAT(u8) + 候选列表`

**PUNCH_REQ**（服务器→被连端）：`controllerID(u32) + 连接方公网地址 + 连接方NAT(u8) + challenge(16) + isSwarm(u8) + 连接方候选列表`
> 旧实现中首字段历史命名为 `targetID`，在线上实际表示发起连接方（controller）ID；新代码/文档统一称 `controllerID`。
**PUNCH_ACK**（被连端→服务器）：`challenge(16)`

### 8.3 候选地址 / 地址编码

```
候选列表 = count(u8) + count × { type(u8) family(u8) ip(port前) port(u16) }
type   : 0=局域网 1=公网
family : 4 → ip 为 4 字节；6 → ip 为 16 字节
地址   = family(1) + ip + port(u16)
```

### 8.4 ID 与 KEY

- 设备 ID：4~8 位十进制数字（1000~99999999），服务器按容量自动升位；兼容历史 9 位 ID。
- KEY：4~8 位字母数字（默认 6 位，字符集去除易混淆字符）。
- 服务器仅存 `Argon2id(KEY, salt)`；KEY 明文永不离开设备。

## 9. NAT 类型判定（客户端）

| 测试 | 结论 |
|---|---|
| 观测地址为私网/回环 | 无 NAT（直连） |
| 主/副端口映射地址不同 | 对称 NAT |
| 副端口回包未收到 | 端口受限锥形 |
| 第二 IP 回包收到 / 未收到 | 全锥形 / 地址受限锥形 |
| 服务器未配置第二 IP | 报告"受限锥/全锥无法细分" |
