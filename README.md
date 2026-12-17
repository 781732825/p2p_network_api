# P2P 通信框架

Go 编写的跨平台 P2P 通信框架：类向日葵的身份 ID + KEY 验证模型，验证通过后**完全脱离服务器**点对点通信。数据优先承载于 UDP（UDP 打洞失败自动回退 TCP 直连），信令使用 UDP；内置自研可靠传输层（对标 TCP 语义）、端到端加密、大文件断点续传、内置 Web 管理台、swarm 群组 P2P 加速下载。

> 设计文档：[DESIGN.md](DESIGN.md)。二次开发接口：[API.md](API.md)。开发维护：[DEVELOPMENT.md](DEVELOPMENT.md)。协议字节级：[PROTOCOL.md](PROTOCOL.md)。
> **全景文档层：[docs/](docs/README.md)**（[架构](docs/01-architecture.md) / [模块](docs/02-modules.md) / [协议实现对照](docs/03-protocol.md) / [功能台账](docs/04-features.md) / [接口全清单](docs/05-api-surface.md) / [构建发布](docs/06-build-test-release.md) / [部署运维](docs/07-operations.md) / [隐性约束](docs/08-invariants-and-traps.md) / [文档契约](docs/09-doc-maintenance.md) / [升级迁移](docs/10-upgrade-migration.md) / [管理台](docs/11-admin-console.md) / [真机验证](docs/12-real-machine-verification.md)）。
> **管理台前端：[web/](web/README.md)**（Vite + Vue 3 + TypeScript + Tailwind + ECharts；构建产物 `pkg/server/web/dist/` 已提交，`go build` 无需 Node）。
> 平台重点：**Windows / Linux**（Android 延后）。
> 贡献须同步文档：`python scripts/check-docs.py`（功能变更必须；BUG 修复不计）。
>
> **文档何时必须改**：功能新增/调整/下线 → 必改（`docs/04` 台账 + 对应层）；纯 BUG 修复 → 不改。
> 完整映射表见 [docs/09-doc-maintenance.md](docs/09-doc-maintenance.md)，机械校验已内置 CI（导出符号 / HTTP 路由 / CLI 命令 / 配置字段 / 相对链接）。

## 交付物（只有两个程序）

| 程序 | 说明 |
|---|---|
| `p2pserver` | 信令服务器（单进程）：发号、KEY 验证、UDP/TCP 打洞协调、NAT 检测辅助、**内置 Web 管理台** |
| `p2pnode` | P2P 客户端（单程序/框架）：自动注册拿 ID/KEY、检测 NAT 类型、UDP 打洞失败自动 **TCP 回退**；既能被连也能发起 |

另有 `cgo/` 目录可构建 `p2p.dll`（Windows）/ `libp2p.so`（Linux）供 C/C++/C#/Python 等语言调用。

## 快速开始

```bash
# 1. 构建三个产物
go build -o bin/p2pserver.exe ./cmd/p2pserver
go build -o bin/p2pnode.exe   ./cmd/p2pnode

# 2. 启动服务器（默认 UDP 9000，副端口 9001 用于 NAT 检测）
bin/p2pserver.exe

# 3. 启动两个客户端（不同机器/终端）
bin/p2pnode.exe -server 服务器IP:9000
bin/p2pnode.exe -server 服务器IP:9000

# 客户端启动后打印（身份一次性：每次启动自动注册获得新 ID/KEY，不写任何文件）：
#   本机 ID : 841247632
#   本机 KEY: v82vxedy
#   本机 NAT: 端口受限锥形NAT (Port-Restricted Cone)   ← 自动检测

# 4. 在另一个客户端的交互命令行里（以下是 p2pnode 的交互命令，不是 shell 命令）
connect 841247632 v82vxedy     # 验证 + 打洞 + 加密握手
send 你好                         # 传输级可靠消息
ack 需要回执的消息                 # 应用级确认（对方收到才返回）
sendfile D:\video\big.iso        # 大文件：流式、进度、SHA-256 校验、断点续传
```

客户端命令：`connect <ID> <KEY>` / `send <文本>` / `ack <文本>` / `sendfile <路径>` /
`download <URL> [群组] [SHA256]`（P2P 加速下载；进度实时显示 P2P/HTTP 块数；
SHA256 可选——提供则内容锚定并整包校验，留空跟随服务器上最新同 URL 文件）/
`share <文件路径> [源URL] <群组>`（做种共享；**群组密钥必填**——它是 swarm 会话的共享密钥，空群组无法建立 P2P 连接；源URL 可选，登记进清单供下载方做 HTTP 兜底）/
`shared`（列出本机做种文件）/ `downloads`（任务列表+进度）/ `cancel <任务号>` / `sessions` / `use <序号>` / `close` / `wait` / `quit`。

**非交互模式**（脚本 / CI）：`-exec "cmd; cmd"` 按序执行后退出，配合 `wait` 可常驻做种。
`p2pserver -version` / `p2pnode -version` 打印构建与协议版本；服务器另提供无鉴权的
`GET /healthz`（供 LB / k8s probe，不返回业务数据）。
下载完成的文件自动成为做种源：第二个节点下载同一 URL 时自动从第一个节点 P2P 拉块。
P2P 拉不到的块（对端离线/未持有/缺块）由**下载方自己**从 HTTP 源兜底补齐：优先任务提供的 URL，
否则自动采用清单里共享方登记的源 URL。

客户端命令行内置 `stats`（会话统计：RTT/重传/窗口）与 `diag`（自检报告：服务器连通、NAT 类型、打洞可行性）——
框架级 API 为 `node.Stats()` / `node.Diagnose()`，应用可直接调用并自行呈现。

### 服务器 config.json 与 Web 管理台

服务器首次运行自动在当前目录生成 `config.json`（完整字段示例见根目录 [config.example.json](config.example.json)，或 `pkg/server/config.go`），修改后可在管理台"应用配置并重启"：

```json
{ "port": 9000, "tcp_observe": true, "ip2": "", "web_enabled": true,
  "web_port": 9100, "admin_password": "CHANGE_ME", "event_max": 1000 }
```

> `admin_password` 支持明文（首次加载自动迁移为 SHA-256 哈希）；示例中的 `CHANGE_ME` 请替换为自己的密码。config.json 含密码哈希，已加入 .gitignore，不入库。

浏览器打开 `http://服务器IP:9100`（Vue 3 SPA 内嵌于二进制，离线可用），支持**两类角色登录**：

| 角色 | 登录凭据 | 能做什么 |
|---|---|---|
| 系统管理员 | `admin_password`（默认 `admin123`） | 全部设备、全部群组、swarm 全局视图、配置编辑、重启、清理 |
| 群组管理员 | 群组管理密码（创建群组时返回） | **仅本群组**的节点/文件/P2P 流量、改本群组密码 |

系统管理员页面：总览、群组、设备（在线状态/NAT/地址，下线/解封/删除）、文件共享与流量详情、
历史事件（注册/上线/连接/管理操作）、性能指标、配置编辑、一键重启；另有 `/ws/*` 实时推送
（断则自动回退轮询）。群组管理员页面：概览与安全设置。
详见 [docs/11-admin-console.md](docs/11-admin-console.md)。

**群组是实体**：需先创建才存在（`enforce_group_exist` 默认 true）。
可在管理台「群组 → ＋新建群组」直接建，**无需客户端调 API**：填群组名、管理密码、
安全密码（含确认）与验证码即可；也可选择由服务器生成两个 32 位随机密码（强度最高，
创建后一次性展示）。服务器只存哈希。

公开的创建端点自带**算术验证码**（一次性、绑 IP、3 分钟过期），并在配置了
`group_create_key` 时要求匹配——两者是叠加的两道闸，防"密钥泄漏后批量抢注群组名"。
配置 `tls_cert` + `tls_key` 即启用 HTTPS/WSS（只配一项拒绝启动）。
其他客户端参数：`-latency`（低延迟模式）、`-auto-reconnect`（断线自动重连续传）、
`-keylen 4~8`（本次注册身份的 KEY 长度，默认 6）。
**协议状态**零落盘：设备/事件/指标/swarm 全内存，重启即重置。
服务器只落两个文件：`config.json`（0600）与 `groups.db`（群组与管理员凭据，SQLite，`group_db` 可改路径）。
> Windows 首次运行 `p2pnode` 会弹出防火墙授权提示，请选择"允许访问"，否则无法被连入。

## 工作原理

```
   客户端A ──┐                          ┌── 客户端B
   │  注册/登录/验证/打洞协调（信令 UDP）   │
            ▼                          ▼
   ┌────────────────────────────────────────┐
   │   信令服务器（只牵线，不碰业务数据）       │
   └────────────────────────────────────────┘
            │
            └─ 验证通过后：A ←══ 加密 P2P UDP ══→ B（服务器不再参与）
```

1. **身份**：客户端每次启动生成新 KEY（只上传 Argon2id 哈希）与 Ed25519 密钥对，服务器分配数字 ID；身份全内存一次性，框架不写任何文件，进程退出即失效。
2. **连接**：输入对端 `ID + KEY` → 服务器用挑战-应答验证 KEY（服务器全程不见 KEY 本身）→ 交换双方地址候选（局域网 + 公网观测）→ 双方在同一 UDP socket 上同步打洞（探测包用 KEY 派生密钥认证，防伪造）。
3. **握手**：X25519 ECDH + KEY 派生 HMAC 认证（防中间人）→ AES-256-GCM 逐包加密（防篡改/防重放）。
4. **可靠传输（rudp）**：累计确认 + SACK、超时重传（RTT 自适应）+ 基于失序证据的快速重传、滑动窗口流控、慢启动 + AIMD 拥塞控制；消息自动分片重组，丢包自动重发，用户零干预。
5. **多通道**：控制/消息通道 + 独立文件通道（发起方偶数、应答方奇数），大文件不阻塞消息。
6. **心跳与死链**：5s 心跳，15s 无响应判死并回调。

### NAT 类型检测（客户端自动完成并打印）

登录后用同一 socket 对服务器做 RFC3489 式行为测试：映射行为（主/副端口比较）→ 对称判定；过滤行为（副端口回包）→ 端口受限判定；服务器配置第二 IP（`-ip2`）→ 全锥/受限锥细分。

### 打洞失败时的详细诊断报告

按需求**不做中继兜底**，失败时输出完整报告：双方 NAT 类型、候选地址逐对探测统计（发包数/收包数/是否确认）、总时长与结论（例如"双方均为对称NAT，纯 P2P 打洞基本不可能"）。

## 用 Go 库方式集成

```go
import (
    "p2p/pkg/api"         // StartNode / Node / Config
    "p2p/pkg/session"     // Session / FileResult 等类型
)

node, err := api.StartNode(api.Config{    // 值类型，非指针
    Server: "signal.example.com:9000", DownloadDir: "downloads",
})
if err != nil {
    return
}
defer node.Close()
fmt.Println(node.ID(), node.Key(), node.NATType())

node.OnSession(func(s *session.Session) {   // 每个新会话触发（主动 Connect 与被连入都会调用）
    s.OnMessage(func(msg []byte) { s.SendMessage([]byte("echo: " + string(msg))) })
})

sess, report, err := node.Connect(841247632, "v82vxedy")  // 发起方向
if err != nil {
    var pe *api.PunchError
    if errors.As(err, &pe) { fmt.Println(pe.Report.String()) }  // 打洞失败诊断
    return
}
defer sess.Close()
sess.SendMessage([]byte("hello"))
sess.SendMessageWithAck([]byte("cmd"), 3*time.Second)
fid, err := sess.SendFile("D:\\video\\big.iso")  // 返回 (通道号, error)

// 群发 / 主动断开 / 在线换 KEY
sent, _ := node.BroadcastMessage([]byte("通告"))        // 群发给全部会话
n := node.DisconnectPeer(841247632)                     // 断开指定对端全部会话（不再自动重连）
n = node.DisconnectAll()                                // 断开全部会话（节点保持在线）
for _, ps := range node.Sessions() { _ = ps }           // 枚举活动会话
newKey, err := node.RotateKey()                         // 在线换 KEY：ID 不变、旧 KEY 立即失效
```

### 传输与字节序契约

v1 的信令（注册、登录、心跳、连接协调）使用 UDP；P2P 会话优先使用 UDP 打洞，失败时自动尝试 TCP **直连回退**，TCP 不承担中继功能。TCP 回退使用与 UDP 相同的会话包体，并在每个包体前加 2 字节大端长度前缀。UDP 信令、会话包体、RUDP/控制帧及地址字段中的多字节整数均为小端；HS3/HS4 加密确认明文内的 `sessID` 是历史兼容的大端字段，不能按小端解析。

## 构建 DLL / so（供其他语言调用）

需要 C 编译工具链（Windows 装 MinGW-w64）：

```bash
go build -buildmode=c-shared -o p2p.dll ./cgo        # Windows
go build -buildmode=c-shared -o libp2p.so ./cgo      # Linux
# 或直接运行 scripts/build-dll.cmd
```

导出函数（33 个公开 `p2p_*` 符号）：`p2p_version / p2p_version_string / p2p_node_start / p2p_set_api_secret / p2p_node_start_id / p2p_node_stop / p2p_node_id / p2p_node_key / p2p_node_nat / p2p_connect / p2p_send / p2p_send_with_ack / p2p_broadcast_message / p2p_send_file / p2p_download_file / p2p_download_file_sha / p2p_download_cancel / p2p_share_file / p2p_set_upload_limit / p2p_set_download_limit / p2p_set_swarm_keys / p2p_ensure_group / p2p_group_members / p2p_set_download_workers / p2p_close_session / p2p_close_peer / p2p_disconnect_all / p2p_rotate_key / p2p_poll_event / p2p_set_callbacks / p2p_get_stats / p2p_diagnose / p2p_last_error`。

`p2p_*_impl` 仅是 cgo 内部实现符号，不属于发布 ABI。`cgo/p2p.h` 是稳定 public header；`scripts/build-all.sh` 生成 DLL 后把它复制为 `dist/p2p-windows-amd64.h` 和 `dist/p2p-windows-386.h`，自动生成头另存为对应的 `.generated.h`。

- **轮询模式**：`p2p_poll_event`（易语言、Python ctypes 等任何环境）
- **回调模式**：`p2p_set_callbacks` 注册 C 函数指针（C# 委托等）
- **ABI 检查**：`python scripts/check-abi.py` 比较 `cgo/exports_stdcall.c` 的公开 wrapper 与 `cgo/p2p.h` 的函数名，并拒绝 `*_impl` 泄漏；`scripts/build-all.sh` 在 Python 可用时自动运行。
示例：[examples/c/demo.c](examples/c/demo.c)、[examples/cpp/demo.cpp](examples/cpp/demo.cpp)、[examples/csharp/DllDemo.cs](examples/csharp/DllDemo.cs)、[examples/python/dll_demo.py](examples/python/dll_demo.py)（轮询模式）、[examples/python/callbacks_demo.py](examples/python/callbacks_demo.py)（回调模式 p2p_set_callbacks）、[examples/java/Demo.java](examples/java/Demo.java)、[examples/go/demo.go](examples/go/demo.go)（Go 原生库）；Linux so 见 [examples/linux/README.md](examples/linux/README.md)。
Linux so 构建与使用：[examples/linux/README.md](examples/linux/README.md)（含 Makefile）。

## 发布（GitHub Release）

推送 `v*` 标签即自动触发全平台构建并发布 GitHub Release（全部二进制 / DLL / so / dylib + `SHA256SUMS` 校验和）；带连字符的标签（如 `v0.1.0-rc1`）自动标记为 pre-release。CI 与发布矩阵见 [.github/workflows/test.yml](.github/workflows/test.yml)。

## 项目结构

```
cmd/p2pserver        信令服务器
cmd/p2pnode          客户端 CLI
pkg/api              高层门面（Node）
pkg/session          会话：握手/心跳/多通道/消息/文件
pkg/rudp             可靠 UDP 传输层（seq/ack/sack/重传/窗口/拥塞）
pkg/natdisco         NAT 检测 / 打洞 / 诊断报告
pkg/signaling        信令客户端
pkg/server           信令服务器实现 + Web 管理台 + swarm tracker
pkg/secure           加密：Argon2id/X25519/HMAC/AES-GCM
pkg/endpoint         单 socket 复用与分发（UDP + TCP 流适配）
pkg/wire             线上包格式（严格解析器）
pkg/swarm            P2P 群组下载（清单/调度/限速/HTTP 兜底）
pkg/tcpunch          TCP 直连回退
pkg/lossy            弱网模拟
cgo/                 DLL/so 导出层（cgo.go + exports_stdcall.c + p2p.h）
examples/            C / C++ / C# / Python / Java / Go 调用示例 + Linux so 指南
scripts/             构建 / ABI 检查 / 文档校验 / 冒烟
易语言示例/           易语言调用示例源码
docs/                全景文档层（架构/模块/协议/功能台账/接口/运维/陷阱/维护契约）
```

各包的职责、不变量与改动影响面见 [docs/02-modules.md](docs/02-modules.md)。

## 测试

```bash
go test ./...          # 全部：RUDP 丢包注入（20%/40%）+ 端到端（建连/消息/确认/4MB文件/断点续传/异常路径）
```

端到端覆盖：打洞建连、双向消息、应用级确认、4MB 文件 SHA-256 校验、传输中断→断点续传、错误 KEY、未注册 ID、对死节点的打洞失败报告。

## 身份管理（框架集成模式）

身份为**全内存一次性**：每次 `StartNode` 自动注册获得新 ID/KEY，框架不写任何文件，
进程退出身份即失效。`ExportIdentity()` 仅把当前身份导出到内存 blob 供应用查询/自管：

```go
node, _ := api.StartNode(api.Config{Server: "x:9000"})   // 值类型，非指针
save := node.ExportIdentity()   // 当前身份 blob（含 ID/KEY/密钥对），仅返回内存，框架不落盘
```

服务器侧：**协议状态零落盘**——设备、事件、指标、swarm 登记都在内存，重启即重置。
但群组实体与管理员凭据（含管理会话）持久化在 `groups.db`（SQLite，`group_db` 可改路径），
否则服务器一重启群组就得重建、管理员就得全体重新登录。见 [docs/11-admin-console.md](docs/11-admin-console.md#2-后端文件划分)。

## 身份 ID 与 KEY

- **ID**：4~8 位纯数字。设备少时 4 位（如 `9243`）；4 位段占用达 80% 自动升 5 位，依次到 8 位，全程无需人工干预。
- **KEY**：4~8 位字母数字（去除易混淆字符），新注册时长度由 `Config.KeyLength` 决定（库默认 8；CLI `-keylen` 默认 6）。
- KEY 重置：重新注册即得新身份；服务器端同公钥重复注册沿用原 ID（协议 v2 起须携带 Ed25519 注册签名证明私钥持有权，框架自动完成）。

## 安全设计

- KEY 只以 Argon2id 哈希形式存于服务器，连接验证为挑战-应答（服务器全程不见 KEY 明文）。
- 打洞探测包用 KEY 派生密钥认证，伪造探测无效。
- 会话数据 X25519 + AES-256-GCM 逐包加密认证，计数器防重放。
- 心跳/登录均带 Ed25519 签名，防在线位置伪造；注册载荷带 Ed25519 签名（协议 v2），同公钥重注册须证明私钥持有权，防冒用公钥覆盖 KEY 哈希（授权 DoS）。
- 身份与状态全内存，无磁盘残留面；服务器仅 config.json（0600）。
- 服务器对注册/登录/验证/挑战等信令按来源 IP 限流。

## 已知限制（v1）

- 信令为明文 UDP（P2P 数据全程加密）；部署公网服务器建议配合防火墙白名单，信令 TLS 在二期。
- 双方均为对称 NAT（部分 4G/5G）时打洞会失败（按需求不做中继兜底，返回诊断报告）。
- 服务器集群暂不支持；对称 NAT + TCP 也被过滤的网络无法直连（诊断报告会指明）。
- **信令安全（可选，两个开关独立）**：config.json 的 `sig_secure`（防篡改：信令 HMAC 信封）与 `sig_replay`（防重放：时间窗 + nonce 去重，窗口 `sig_replay_min` 分钟）可单独开启或全部关闭。密钥全自动协商：开启任一开关自动生成 `api_secret`（管理台可查看/轮换），客户端启动时从 /api/security 自动获取密钥与服务器时间，密钥不符/包不合法/时间戳过期时由错误应答（`SEC:密钥|窗口|服务器时间`）自动下发并重试，本机时钟偏差也自动校正——对用户与开发者无感，无需调用任何设密钥接口（防篡改强度限于防盲改，防重放完全有效）。
- **设备累计上传**：下载方向做种方上报贡献；同 IP 互传默认排除（`credit_same_ip: true` 可改为计入）；定期清零以天为单位可配置（`upload_reset_days`，0=不清零，N=每 N 天的 0 点清零），管理台设备页显示下次清零时间（`/api/group` 也返回 `upload_next_reset`，供自建页面使用）。便于按贡献发放奖励。
- **协议版本门槛**：`min_api_version`（0 = 不校验，初始发布默认）+ `min_ver_msg`（可选前缀）。覆盖信令注册、P2P 握手（双向）、swarm 写端点；拒绝文案自带两个数字（最低接入版本 / 当前版本）。客户端可用 `MinServerProto` / `-min-server-proto` 反向要求服务器版本。管理台不校验（见 [docs/03 §15](docs/03-protocol.md)）。
- 管理台前端（Vue 3 SPA）已内嵌二进制，离线可用；管理密码以 SHA-256 哈希存于 config.json（0600 权限），请及时修改。
