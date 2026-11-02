# P2P 框架 二次开发接口文档（API.md）

> 本文档是面向二次开发者的完整接口说明，覆盖四层开发方式：
> **① Go 原生库调用**、**② C ABI 动态库（DLL/so）**、**③ Web HTTP 管理接口**、**④ config.json 配置项与 CLI**。
> 字节级协议见 [PROTOCOL.md](PROTOCOL.md)，架构设计见 [DESIGN.md](DESIGN.md)。

---

## 目录

- [1. 开发方式总览](#1-开发方式总览)
- [2. Go 原生库 API（推荐）](#2-go-原生库-api推荐)
  - [2.1 快速上手](#21-快速上手)
  - [2.2 Config 配置项](#22-config-配置项)
  - [2.3 Node 节点 API](#23-node-节点-api)
  - [2.4 Session 会话 API](#24-session-会话-api)
  - [2.5 回调事件](#25-回调事件)
  - [2.6 群发消息](#26-群发消息)
  - [2.7 swarm P2P 加速下载/做种](#27-swarm-p2p-加速下载做种)
- [3. C ABI 动态库（DLL / so）](#3-c-abi-动态库dll--so)
  - [3.1 导出函数清单（32 个）](#31-导出函数清单32-个)
  - [3.2 事件结构 p2p_event](#32-事件结构-p2p_event)
  - [3.3 回调模式](#33-回调模式)
  - [3.4 线程与内存约束](#34-线程与内存约束)
  - [3.5 ABI 校验](#35-abi-校验)
- [4. Web HTTP 管理接口](#4-web-http-管理接口)
  - [4.1 认证](#41-认证)
  - [4.2 管理接口清单](#42-管理接口清单)
  - [4.3 游客群组查询接口](#43-游客群组查询接口)
  - [4.4 信令安全协商接口](#44-信令安全协商接口)
- [5. config.json 配置项](#5-configjson-配置项)
- [6. p2pnode CLI 命令](#6-p2pnode-cli-命令)
- [7. 常见问题](#7-常见问题)

---

## 1. 开发方式总览

| 方式 | 适用场景 | 入口 |
|---|---|---|
| Go 原生库 | Go 程序直接 import | `p2p/pkg/api` 包 |
| C ABI 动态库 | C / C++ / C# / Python / Java / 易语言 等 | `p2p.dll`（Win）/ `libp2p.so`（Linux），头文件 `cgo/p2p.h` |
| Web HTTP 管理接口 | 管理台页面、脚本化运维、第三方后台集成 | `http://服务器:web_port/api/*` |
| config.json | 服务器参数配置 | 服务器运行目录下 `config.json` |

**核心概念**：
- **节点（Node）**：一次 `StartNode` 对应一个节点身份（ID + KEY）。节点既可以被连入，也可以主动连出。
- **会话（Session）**：两个节点之间的一条 P2P 加密连接。一个节点可同时持有多个会话。
- **身份**：默认全内存一次性（进程退出即失效）；提供 `DeviceKey` 确定性派生（同文本→同 ID/KEY）。
- **传输**：UDP 打洞优先，失败自动 TCP 直连回退；数据不经服务器中继。

---

## 2. Go 原生库 API（推荐）

### 2.1 快速上手

```go
package main

import (
	"fmt"
	"time"

	"p2p/pkg/api"
)

func main() {
	node, err := api.StartNode(api.Config{
		Server:      "signal.example.com:9000",
		DownloadDir: "downloads",
		Name:        "我的设备",
	})
	if err != nil {
		panic(err)
	}
	fmt.Println("本机ID:", node.ID(), "KEY:", node.Key(), "NAT:", node.NATType())

	// 每个新会话触发（主动 Connect 与被连入都会调用）
	node.OnSession(func(s *api.Session) {
		s.OnMessage(func(msg []byte) {
			s.SendMessage([]byte("echo: " + string(msg)))
		})
	})

	// 发起方向：连接对端
	sess, report, err := node.Connect(492817363, "8f2k1m9x")
	if err != nil {
		if report != nil {
			fmt.Println(report.String()) // 打洞失败诊断报告
		}
		return
	}

	sess.SendMessage([]byte("hello"))                       // 传输级可靠
	sess.SendMessageWithAck([]byte("cmd"), 3*time.Second)   // 应用级确认
	sess.SendFile(`D:\video\big.iso`)                       // 大文件（异步）

	// 群发 / 主动断开 / 在线换 KEY
	sent, _ := node.BroadcastMessage([]byte("通告"))         // 群发给全部会话
	node.DisconnectPeer(492817363)                          // 断开指定对端全部会话（不再自动重连）
	node.DisconnectAll()                                    // 断开全部会话（节点保持在线）
	newKey, err := node.RotateKey()                         // 在线换 KEY：ID 不变、旧 KEY 立即失效

	time.Sleep(5 * time.Second)
	sess.Close()
	node.Close()
}
```

> 注意：`api` 包暴露类型如 `*session.Session`（不是 `api.Session`）。Node 的 `Connect` 返回 `*session.Session`；`OnSession` 回调参数也是 `*session.Session`。`api.Session` 并不存在——请使用 `p2p/pkg/session` 包中的 `Session` 类型（Node 方法签名里会直接引用它）。

### 2.2 Config 配置项

```go
type Config struct {
	Server      string // 信令服务器 host:port（必填）
	Name        string // 设备名（注册用）
	DownloadDir string // 接收文件的保存目录

	MTU     int    // 可选：MTU 覆盖
	KeyLength int  // 新注册时 KEY 长度 4~8（默认 8）

	// DeviceKey 设备唯一标识文本（MAC/机器码/序列号等）。
	// 非空时身份确定性派生：同文本永远得到同一 ID/KEY（重启/换机后恢复原身份）。
	// 留空则每次启动随机生成一次性身份。
	DeviceKey string

	// APISecret 信令 HMAC 密钥（可选）：服务器开启 sig_secure 时通常无需设置，
	// 客户端自动从 /api/security 协商。仅在 HTTP 管理端口不可达时作兜底。
	APISecret string

	// 弱网模拟（测试用）
	LossOut float64       // 发送丢包率 0~1
	LossIn  float64       // 接收丢包率 0~1
	Delay   time.Duration // 附加随机延迟

	LatencyMode bool   // true=低延迟模式（不做拥塞收敛，内网/专线）
	TCPPunchTimeout time.Duration // TCP 回退超时（默认 10s）
	DisableUDPPunch bool // true=跳过 UDP 打洞直接 TCP

	TrackerURL string // swarm tracker HTTP 地址（默认 host:9100）
	LocalPort  int    // 本地 UDP 端口（0=随机默认）；TCP 回退监听同号，固定端口部署/测试时指定可避免与同机 TCP 服务撞号
	AutoReconnect bool // 断线自动重连（仅 Connect 发起的会话）
	ReconnectAttempts int
	ReconnectBackoff  time.Duration
	PunchTimeout time.Duration // 打洞总时限（默认 15s）
	Logf         func(string, ...any)
}
```

### 2.3 Node 节点 API

| 方法 | 说明 |
|---|---|
| `StartNode(cfg Config) (*Node, error)` | 启动节点：注册/登录/检测 NAT |
| `(*Node) ID() uint32` | 本机数字 ID |
| `(*Node) Key() string` | 本机 KEY |
| `(*Node) NATType() uint8` | NAT 类型码（见 `pkg/wire` 常量） |
| `(*Node) Connect(peerID uint32, key string) (*session.Session, *natdisco.Report, error)` | 主动连接（验证+打洞+握手） |
| `(*Node) ConnectSwarm(peerID uint32, groupKey string) (*session.Session, error)` | 群组内连接（群组密钥鉴权，免设备 KEY） |
| `(*Node) OnSession(fn func(*session.Session))` | 新会话回调（主动 Connect 与被连入都会触发） |
| `(*Node) BroadcastMessage(data []byte) (int, error)` | **群发**：向所有已建立会话发送消息，返回成功数 |
| `(*Node) DisconnectPeer(peerID uint32) int` | **主动断开**与指定对端的全部会话（含被连方向），返回关闭数；此后不对该对端自动重连 |
| `(*Node) DisconnectAll() int` | **主动断开**全部会话（节点继续运行），返回关闭数；在途自动重连一并终止 |
| `(*Node) RotateKey() (string, error)` | **在线换 KEY**：ID 不变、服务器连接不断、旧 KEY 立即失效，返回新 KEY |
| `(*Node) Sessions() []PeerSession` | 枚举活动会话（对端 ID + 是否本端发起） |
| `(*Node) SetSwarmGroupKeys(keys []string)` / `AppendSwarmGroupKey(key string)` | 设置/追加 swarm 群组密钥 |
| `(*Node) SetUploadLimit(bps int64)` / `SetDownloadLimit(bps int64)` | 传输限速 |
| `(*Node) DownloadFile(task *swarm.DownloadTask) error` | P2P 加速下载 |
| `(*Node) ShareFile(url, groupKey, path string) error` | 做种共享 |
| `(*Node) SharedFiles() []SwarmShare` | 列出本机做种文件 |
| `(*Node) SessionCount() int` | 活动会话数 |
| `(*Node) GroupMembers(groupKey string, page, size int) ([]byte, error)` | 群组成员查询 |
| `(*Node) Stats() []session.SessionStats` / `StatsString() string` | 会话统计 |
| `(*Node) Diagnose() *DiagReport` | 自检报告（服务器连通/NAT/打洞可行性） |
| `(*Node) ExportIdentity() []byte` | 导出当前身份（内存 blob，框架不落盘） |
| `(*Node) Close()` | 关闭节点（优雅关闭全部会话） |

### 2.4 Session 会话 API

```go
sess.ID() uint32                    // 对端设备 ID
sess.Remote() net.Addr              // 对端地址
sess.Transport() string             // "udp" / "tcp"
sess.SendMessage(data []byte) error       // 传输级可靠消息
sess.SendMessageWithAck(data, timeout) error // 应用级确认
sess.SendFile(path) (uint16, error)       // 大文件发送（异步，返回文件通道号）
sess.Close()                              // 关闭会话
sess.Err() error                          // 关闭原因
sess.Done() <-chan struct{}               // 关闭信号
sess.UnfinishedFiles() []string           // 未完成文件（断点续传）
sess.Stats() SessionStats                 // 会话统计（RTT/重传/窗口）
sess.RequestSwarmChunk(fileKey, idx, timeout) ([]byte, error) // swarm 拉块
```

### 2.5 回调事件

```go
sess.OnMessage(func(data []byte))                  // 收到消息
sess.OnMessageSent(func(data []byte, err error))   // 消息送达对端协议栈
sess.OnFileProgress(func(p FileProgress))          // 文件进度（done/total/speed）
sess.OnFileDone(func(r FileResult))                // 文件完成/失败
sess.OnFileRequest(func(r FileRequest) bool)       // 收到文件请求（返回 false 拒绝）
sess.OnClosed(func(err error))                     // 会话关闭
```

### 2.6 群发消息

```go
// 向当前所有已建立会话的连接统一发送消息（避免应用层自行封装循环）
sent, err := node.BroadcastMessage([]byte("服务器将维护，请保存工作"))
// sent = 实际送达的会话数；无活动会话返回 0；个别会话失败不影响其他会话。
```

### 2.6.1 主动断开会话

```go
// 断开与指定对端的全部会话（发起方向与被连方向都算），返回关闭数
n := node.DisconnectPeer(841247632)

// 断开全部会话（节点继续运行，之后仍可 Connect/被连入），返回关闭数
n = node.DisconnectAll()

// 枚举当前活动会话
for _, ps := range node.Sessions() {
    fmt.Printf("对端 %d（本端发起=%v）
", ps.PeerID, ps.Initiate)
}
```

与 `node.Close()` 的区别：Close 停止整个节点（信令心跳、NAT 映射、下载任务全部终止）；
Disconnect 系列只关数据会话，节点保持在线。主动断开后自动重连不会对该对端再次发起。

### 2.6.2 在线更换 KEY（RotateKey）

```go
newKey, err := node.RotateKey() // ID 不变、服务器连接不断、已建立会话不受影响
fmt.Println("新 KEY:", newKey)   // 旧 KEY 立即失效，之后连接用新 KEY
```

对应 DLL 导出：`p2p_rotate_key(node, buf, cap)`（新 KEY 写入 buf，返回长度，缓冲不足返回负需求值）。

> **注册签名（自动携带，无需调用方介入）**：注册载荷尾部附带 Ed25519 签名
> （`secure.RegisterSig`，覆盖 pub/salt/keyHash/name/keyPlain）。**服务器强制校验签名**，
> 防止注册包被捕获后冒用公钥覆盖 KeyHash 长期阻断该设备的 KEY 连接验证（授权 DoS）。
> 设备明文 KEY 随注册上送，管理台设备列表全量展示（复制即可连接该设备）。

### 2.7 swarm P2P 加速下载/做种

```go
task := &swarm.DownloadTask{
	URL:      "http://mirror.example.com/ubuntu.iso",
	GroupKey: "mygroup",   // 群组密钥（同组才能互拉块）
	OutputPath: "ubuntu.iso",
	SHA256:   "..." ,      // 可选：内容锚定并整包校验
}
err := node.DownloadFile(task)

// 下载完成的文件自动成为做种源；第二个节点下载同一 URL 时自动 P2P 拉块。
// 手动做种：
err := node.ShareFile("http://mirror.example.com/ubuntu.iso", "mygroup", "/data/ubuntu.iso")
```

对端管理（下载任务自动完成，无需调用方介入）：

- **慢速节点剔除**：某 peer 净失败（成功一次抵消一次失败）连续达 3 次仍供不出一块时，将其移出本任务调度并关闭会话；仅影响当前任务，不污染后续任务。
- **离线节点**：服务器 30 分钟无公告即清扫；客户端刷新（5s 节流）时同步剔除已清扫节点。全部源被剔除后，有 tracker 时任务等待新源接入（而非立即失败），无源且无 HTTP 兜底时报错退出。
- **HTTP 兜底由下载方执行**：P2P 拉不到的块由下载方直接从 HTTP 源按 Range 补齐——优先任务传入的 `url`，未提供时自动采用清单（`/swarm/manifest`）里共享方登记的 `url`。
- **坏块拉黑**：返回哈希不符数据的 peer 进入节点级黑名单（跨任务共享，10 分钟 TTL 自动解禁）。

---

## 3. C ABI 动态库（DLL / so）

### 3.1 导出函数清单（33 个）

稳定头文件：`cgo/p2p.h`（发布时复制为 `dist/p2p-windows-amd64.h` / `dist/p2p-windows-386.h`）。

| 函数 | 签名 | 说明 |
|---|---|---|
| `p2p_version` | `int p2p_version(void)` | **协议版本**（= `wire.ProtocolVersion`，当前 `1`）。宿主据此判断兼容性，与发行版本号无关；发行版本见 `p2p_version_string` |
| `p2p_version_string` | `const char* p2p_version_string(void)` | 版本/构建信息，格式 `p2p/<发行版本> proto=<协议版本> <os>/<arch> <go版本>`；**不得释放** |
| `p2p_node_start` | `int64_t p2p_node_start(const char* server, const char* downloadDir, const char* name)` | 启动节点（阻塞 1-2s）；`<0` 失败 |
| `p2p_set_api_secret` | `void p2p_set_api_secret(const char* key)` | 设信令 HMAC 密钥（启动前调用） |
| `p2p_node_start_id` | `int64_t p2p_node_start_id(server, downloadDir, name, deviceKey)` | 用 DeviceKey 确定性身份启动 |
| `p2p_node_stop` | `void p2p_node_stop(int64_t node)` | 停止节点 |
| `p2p_node_id` | `int64_t p2p_node_id(int64_t node)` | 本机 ID |
| `p2p_node_key` | `int p2p_node_key(int64_t node, char* buf, int cap)` | 复制 KEY；返回长度，不足返回负需求值 |
| `p2p_node_nat` | `int p2p_node_nat(int64_t node)` | NAT 类型码 |
| `p2p_connect` | `int64_t p2p_connect(int64_t node, const char* peerId, const char* key)` | 连接（同步阻塞 ≤15s+10s：UDP 打洞 + TCP 回退）；`<0` 失败 |
| `p2p_send` | `int p2p_send(int64_t session, const char* data, int len)` | 传输级可靠消息 |
| `p2p_send_with_ack` | `int p2p_send_with_ack(int64_t session, const char* data, int len, int timeout_ms)` | 应用级确认 |
| `p2p_broadcast_message` | `int p2p_broadcast_message(int64_t node, const char* data, int len)` | **群发**给全部会话；返回成功数，任一会话失败或句柄无效返回 -1（部分成功数不透出；Go 层 `(sent, err)` 可区分） |
| `p2p_send_file` | `int64_t p2p_send_file(int64_t session, const char* path)` | 大文件（异步）；返回文件 ID |
| `p2p_download_file` | `int64_t p2p_download_file(node, url, groupKey, outputPath)` | P2P 加速下载（异步）；返回任务句柄 |
| `p2p_download_file_sha` | `int64_t p2p_download_file_sha(node, url, groupKey, outputPath, sha256Hex)` | 同上 + SHA256 锚定 |
| `p2p_download_cancel` | `void p2p_download_cancel(int64_t taskH)` | 取消下载 |
| `p2p_share_file` | `int64_t p2p_share_file(node, url, groupKey, path)` | 做种；0 成功，−1 失败。**groupKey 不可为空** |
| `p2p_set_upload_limit` | `void p2p_set_upload_limit(int64_t node, int64_t bps)` | 上传限速 |
| `p2p_set_download_limit` | `void p2p_set_download_limit(int64_t node, int64_t bps)` | 下载限速 |
| `p2p_set_swarm_keys` | `int p2p_set_swarm_keys(int64_t node, const char* keys_json)` | 设置群组密钥（JSON 数组） |
| `p2p_ensure_group` | `int p2p_ensure_group(int64_t node, const char* groupKey, char* errBuf, int cap)` | 加入群组前的前置存在性校验；`0`=可加入，`<0`=错误码。服务端未提供该端点时放行（最终判定仍在服务端） |
| `p2p_group_members` | `int p2p_group_members(node, group, page, size, buf, cap)` | 群组成员（JSON） |
| `p2p_set_download_workers` | `void p2p_set_download_workers(int workers)` | 下载并发块数 |
| `p2p_close_session` | `void p2p_close_session(int64_t session)` | 关闭会话 |
| `p2p_close_peer` | `int p2p_close_peer(int64_t node, const char* peerId)` | 断开与对端全部会话（含被连方向）；返回关闭数，句柄无效或对端 ID 非法返回 -1 |
| `p2p_disconnect_all` | `int p2p_disconnect_all(int64_t node)` | 断开全部会话（节点继续运行）；返回关闭数 |
| `p2p_rotate_key` | `int p2p_rotate_key(int64_t node, char* buf, int cap)` | **在线换 KEY**：ID 不变、服务器连接不断；新 KEY 写入 buf 返回长度，缓冲不足返回负需求值 |
| `p2p_poll_event` | `int p2p_poll_event(int64_t node, p2p_event* ev)` | 轮询事件；1=取到 0=无 |
| `p2p_set_callbacks` | `int p2p_set_callbacks(node, msgCB, stateCB, progCB, doneCB)` | 回调模式（传 0 禁用对应回调） |
| `p2p_get_stats` | `int p2p_get_stats(int64_t node, char* buf, int cap)` | 会话统计（人类可读文本，分节） |
| `p2p_diagnose` | `int p2p_diagnose(int64_t node, char* buf, int cap)` | 自检报告（JSON） |
| `p2p_last_error` | `int p2p_last_error(char* buf, int cap)` | 最近一次错误文本 |

> `p2p_*_impl` 是 cgo 内部桥接符号，**不属于**公开 ABI。

### 3.2 事件结构 p2p_event

```c
typedef struct {
    int      ev_type;    /* 1=消息 2=会话状态 3=文件进度 4=文件完成 */
    int64_t  session;    /* 会话句柄 */
    int64_t  file_id;
    int64_t  num1;
    int64_t  num2;
    double   speed;
    const char *text;         /* 仅在下次 poll 前有效 */
    const unsigned char *data;
    int      data_len;
    int64_t  num3;            /* 进度事件：P2P 已取块数 */
    int64_t  num4;            /* 进度事件：HTTP 兜底已取块数 */
} p2p_event;
```

- 32 位 Windows：`num3@64 num4@72`，总长 80 字节
- 64 位：`num3@72 num4@80`，总长 88 字节
- 事件类型：`P2P_EV_MESSAGE=1`、`P2P_EV_SESSION_STATE=2`（num1=1 连入/0 断开）、`P2P_EV_FILE_PROGRESS=3`、`P2P_EV_FILE_DONE=4`（num1=1 成功/0 失败）

### 3.3 回调模式

```c
typedef void (*p2p_cb_message)(int64_t session, const char* data, int len);
typedef void (*p2p_cb_state)(int64_t session, int connected, const char* text);
typedef void (*p2p_cb_progress)(int64_t session, int64_t file_id, int64_t done, int64_t total, double speed);
typedef void (*p2p_cb_done)(int64_t session, int64_t file_id, int ok, const char* text);
p2p_set_callbacks(node, msgCB, stateCB, progCB, doneCB); // 传 0 表示不启用
```

### 3.4 线程与内存约束

- 字符串统一 **UTF-8**。
- 事件 `text` / `data` 指针仅在**下一次同节点 `p2p_poll_event` 前有效**。
- 回调在 SDK 内部协程触发，**禁止在回调中长时间阻塞**（耗时操作请另开线程/线程池）。
- DLL 内部维护 `int64_t 句柄 → Go 对象` 映射，C 侧永远只持句柄，杜绝悬垂指针。

### 3.5 ABI 校验

```bash
python scripts/check-abi.py   # 比较 exports_stdcall.c 与 p2p.h，拒绝 *_impl 泄漏
```

---

## 4. Web HTTP 管理接口

### 4.1 认证

- `POST /api/login` 携带 `{"password":"admin123"}` → 返回 `{"token":"..."}`。
- 后续请求头携带 `X-Auth-Token: <token>`。
- Token 24 小时有效。群组管理员用另一套：`X-Group-Token`（见 4.4.1）。
- 免认证端点：`/api/group?qz=`、`/api/group/exists`、`/api/group/captcha`、
  `/api/group/create`、`/api/group/login`、`/api/group/recover`、`/api/security`、`/healthz`。

### 4.2 管理接口清单

| 接口 | 方法 | 认证 | 说明 |
|---|---|---|---|
| `/api/login` | POST | 无 | 登录，返回 token |
| `/api/overview` | GET | ✔ | 概览（在线/注册/连接/上传/uptime） |
| `/api/devices` | GET | ✔ | 设备列表 |
| `/api/device/delete` | POST | ✔ | 删除设备 `{id}` |
| `/api/device/kick` | POST | ✔ | 下线设备 `{id}` |
| `/api/device/unban` | POST | ✔ | 解封设备 `{id}` |
| `/api/events` | GET | ✔ | 事件列表（结构化 JSON） |
| `/api/metrics` | GET | ✔ | 指标时序样本 |
| `/api/p2p-stats` | GET | ✔ | P2P 统计（lifetime 计数 + 采样） |
| `/api/swarm/files` | GET | ✔ | swarm 共享文件列表 |
| `/api/swarm/delete` | POST | ✔ | 删除 swarm 文件 `{file_key}` |
| `/api/swarm/clear` | POST | ✔ | 清空全部 swarm 登记 |
| `/api/group` | GET | 无 | 游客群组查询（仅本群组数据） |
| `/api/security` | GET | 无 | 信令安全参数下发（客户端自动协商） |
| `/api/config` | GET | ✔ | 读取服务器配置 |
| `/api/config/save` | POST | ✔ | 保存配置（重启生效） |
| `/api/cleanup` | POST | ✔ | **清理内存**：释放服务器缓存并触发 GC |
| `/api/restart` | POST | ✔ | 触发服务器重启 |

### 4.3 游客群组查询接口

```
GET /api/group?qz=<群组名>&size=100&page=1[&sort=uploaded_desc]
```

- 免认证，只返回**当前群组**内的数据（成员、文件、群组汇总），不含全局统计与 KEY。
- `sort=uploaded_desc`：成员按当前群组 P2P 上传降序。

### 4.4 群组管理接口（需先创建群组）

群组的完整生命周期。**注意与 4.3 的区别**：`/api/group?qz=` 是只读的公开查询，
本节是群组管理员自己的后台（需要群组会话 token）。

#### 4.4.1 群组会话认证

| 端点 | 方法 | 认证 | 说明 |
|---|---|---|---|
| `/api/group/captcha` | GET | 无 | 取人机校验题 → `{challenge, question, expires_in}` |
| `/api/group/create` | POST | 无 | 创建群组（详见下） |
| `/api/group/login` | POST | 无 | `{group, password}` → `{token, group, note, expires_at}` |
| `/api/group/logout` | POST | 群组 | 吊销当前群组会话 |
| `/api/group/recover` | POST | 无 | `{group, security_password}` → `{admin_password}`（重置管理密码） |

群组会话用 `X-Group-Token` 头（与系统管理员的 `X-Auth-Token` 不同），
作用域为 `group:<群组名>`，24 小时有效。

#### 4.4.2 群组后台数据

| 端点 | 方法 | 认证 | 说明 |
|---|---|---|---|
| `/api/group/overview` | GET | 群组 | 本群组概览（节点/文件/流量/存储） |
| `/api/group/nodes` | GET | 群组 | 本群组节点列表（含在线状态、NAT、地址） |
| `/api/group/files` | GET | 群组 | 本群组共享文件列表 |
| `/api/group/file/delete` | POST | 群组 | 删除本群组的一个文件登记 `{file_key}` |
| `/api/group/password` | POST | 群组 | 改管理密码 `{old_password, new_password}` |
| `/api/group/security` | POST | 群组 | 改安全密码 `{old_password, new_password}`（≥8 字符） |

#### 4.4.3 系统管理员的群组管理

| 端点 | 方法 | 认证 | 说明 |
|---|---|---|---|
| `/api/admin/groups` | GET | 系统 | 全部群组列表（`?q=` 关键词过滤） |
| `/api/admin/group/disable` | POST | 系统 | 禁用群组 `{group}`（**同时吊销该群组全部会话**） |
| `/api/admin/group/enable` | POST | 系统 | 启用群组 `{group}` |
| `/api/admin/group/delete` | POST | 系统 | 删除群组 `{group}`（不可逆，连带清除文件登记） |
| `/api/admin/group/reset-password` | POST | 系统 | 强制重置管理密码 `{group}`（不需要安全密码） |
| `/api/admin/group/note` | POST | 系统 | 改备注 `{group, note}` |

#### 4.4.4 创建群组

```
GET  /api/group/captcha  →  {"challenge":"...","question":"37 + 58 = ?","expires_in":180}

POST /api/group/create
{
  "name": "mygroup",
  "note": "可选备注",
  "create_key": "服务器配置了 group_create_key 时必填",
  "captcha_id": "<上一步的 challenge>",
  "captcha_answer": 95,
  "admin_password": "至少8位",      // 可选：留空则由服务器生成
  "security_password": "至少8位"    // 可选：必须与 admin_password 同时给或同时不给
}
→ {"ok":true,"group":"mygroup","generated":false}
```

**双密码模型**：管理密码用于登录群组后台；安全密码**只能用于重置管理密码，不能登录**。
两者分离的意义是：只有一个密码时，泄漏即等于永久失控（攻击者改完密码原主无法恢复）。

| 场景 | 响应 | 说明 |
|---|---|---|
| 自选密码（`generated:false`） | **不回显密码** | 用户自己知道，没必要在响应里多留一份明文 |
| 服务器生成（`generated:true`） | 回显 `admin_password` + `security_password` | 只出现这一次，服务器只存哈希 |

**校验顺序**（失败码）：验证码(400) → 创建密钥(403) → 密码约束(400) → 名称合法性(400) → 重名(409)。

**验证码**：一次性（验证后立即销毁，无论对错）、绑定提交 IP、3 分钟过期、单 IP 最多同时持 32 个。
它是公开端点的第二道闸——`group_create_key` 一旦泄漏就没了，验证码让脚本每次都要付代价。

### 4.5 信令安全协商接口

```
GET /api/security  →  {"enabled":bool,"secure":bool,"replay":bool,"window_min":int,"secret":"...","server_now":unix}   # 客户端按 enabled/secure/replay/window_min/secret/server_now 解码
```

客户端启动时自动获取；密钥不符时由服务器错误应答（`SEC:密钥|窗口|服务器时间`）自动下发并重试，全程对开发者无感。

### 4.6 swarm tracker HTTP 端点

P2P 加速下载/做种使用的 tracker 接口（客户端自动调用；Web 关闭时随 tracker-only 模式仍可用，端口同 `web_port`）。

| 端点 | 方法 | 用途 |
| --- | --- | --- |
| `/swarm/register` | POST | 登记文件清单（file_key/URL/块哈希表），首下者建立 swarm |
| `/swarm/announce` | POST | 公告持有位图与上传量（服务器 30 分钟无公告清扫该 peer） |
| `/swarm/presence` | POST | 申报节点群组归属（管理台设备表"群组"列来源） |
| `/swarm/peers` | GET | 查询某文件的提供者列表（NodeID/位图/上传量） |
| `/swarm/manifest` | GET | 查询文件清单（块大小/块哈希，分块与校验的权威来源） |
| `/swarm/credit` | POST | 下载方上报对做种方的贡献字节（发奖励用） |

认证：`swarm_group_keys` 白名单非空时要求 `X-Group-HMAC` 头（`HMAC-SHA256(群组密钥, 请求体)`，见 `pkg/swarm/protocol.go` 的 `GroupHMAC`）；白名单为空 = 开放模式（鉴权由客户端之间完成）。请求体上限 1MB。

---

## 5. config.json 配置项

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `port` | int | 9000 | 主 UDP 端口（副端口 +1 用于 NAT 检测） |
| `tcp_observe` | bool | true | TCP 观测端口（与主端口同号） |
| `ip2` | string | "" | 第二公网 IP（全锥/受限锥细分） |
| `web_enabled` | bool | true | Web 管理台开关 |
| `web_port` | int | 9100 | 管理台 HTTP 端口 |
| `admin_password` | string | "admin123" | 管理密码（SHA-256 hex，明文自动迁移） |
| `event_max` | int | 1000 | 事件保留条数 |
| `max_devices` | int | 1000 | 设备上限（0=不限） |
| `metrics_enabled` | bool | true | 指标采样开关（关闭后 P2P 统计不再新增样本） |
| `metrics_interval_min` | int | 1 | **采样间隔（分钟，1~1440）** |
| `metrics_max` | int | 1440 | 指标保留条数 |
| `swarm_group_keys` | [string] | null | 群组密钥白名单（留空=开放模式） |
| `min_api_version` | uint32 | 1 | 客户端最低协议版本 |
| `min_ver_msg` | string | — | 低版本拒绝提示 |
| `upload_reset_days` | int | 1 | 累计上传清零周期（天，0=不清零） |
| `credit_same_ip` | bool | false | 同 IP 互传是否计入累计上传 |
| `sig_secure` | bool | false | 信令防篡改（HMAC 信封） |
| `sig_replay` | bool | false | 信令防重放 |
| `sig_replay_min` | int | 1440 | 防重放时间窗（分钟） |
| `api_secret` | string | "" | 信令 HMAC 密钥（开启安全开关自动生成） |
| `memory_cleanup_enabled` | bool | false | **定时清理内存开关** |
| `memory_cleanup_hours` | int | 24 | **自动清理间隔（小时，1~720）** |

---

## 6. p2pnode CLI 命令

| 命令 | 说明 |
|---|---|
| `connect <ID> <KEY>` | 主动连接对端 |
| `send <文本>` | 当前会话发送消息（传输级可靠） |
| `ack <文本>` | 应用级确认发送 |
| `broadcast <文本>` | **群发**给所有已建立会话 |
| `sendfile <路径>` | 发送文件 |
| `download <URL> [群组] [SHA256]` | P2P 加速下载 |
| `share <文件> [URL] <群组>` | 做种共享（**群组必填**：swarm 会话靠群组密钥派生握手密钥） |
| `shared` / `downloads` | 列做种 / 下载任务 |
| `cancel <任务号>` | 取消下载 |
| `sessions` / `use <序号>` | 会话列表 / 切换当前会话 |
| `close` | 关闭当前会话 |
| `disconnect <对端ID>` | **主动断开**与该对端的全部会话（不再自动重连） |
| `disconnect-all` | **主动断开**全部会话（节点保持在线） |
| `rotatekey` | **在线换 KEY**：ID 不变、旧 KEY 立即失效 |
| `stats` / `diag` | 会话统计 / 网络诊断 |
| `wait` | 保持进程存活直到 SIGINT/SIGTERM（`-exec` 下做种或等下载完成用） |
| `quit` | 退出 |

启动参数：`-server host:port`、`-name`、`-keylen 4~8`（默认 8）、`-latency`、
`-auto-reconnect`、`-loss-in/-loss-out`、`-delay`（弱网模拟）、`-dl 目录`、
`-version`（打印构建与协议版本）、`-exec "cmd; cmd"`（**非交互模式**，执行完退出）。

非交互示例（脚本 / CI）：

```bash
# 常驻做种节点（后台）
p2pnode -server 127.0.0.1:9000 -dl ./seed -exec "share ./f.bin http://example/f.bin grp; wait" &

# 一次性下载并退出
p2pnode -server 127.0.0.1:9000 -dl ./out -exec "download http://example/f.bin grp; quit"
```

---

## 7. 常见问题

**Q：连接失败如何排查？**
`node.Connect` 返回的 `*natdisco.Report` 包含详细诊断（双方 NAT、候选逐对探测、结论）。C ABI 用 `p2p_diagnose` 获取自检报告，`p2p_last_error` 获取最近错误。

**Q：群组隔离是怎么生效的？**
共享登记了群组时，只有用同一群组密钥建连的会话能拉块；设备 KEY 会话只能取未登记群组的
（公开）共享。被拒时返回 `session.ErrSwarmChunkRejected`。详见 `docs/04-features.md` F-59。

**Q：下载中断会从头开始吗？**
不会。swarm 下载与文件接收都写 `.p2ppart` + meta，中断后自动从断点续传；想强制重下
请删除 `<输出>.p2ppart*`。详见 `docs/08-invariants-and-traps.md` §32。

**Q：对称 NAT 打洞失败怎么办？**
UDP 打洞失败会自动尝试 TCP 直连回退；若 TCP 也被过滤则返回诊断报告。框架不做中继兜底。

**Q：身份会持久化吗？**
默认不落盘，进程退出即失效。需要固定身份时用 `DeviceKey` 确定性派生。

**Q：如何主动断开某个会话？**
`DisconnectPeer(peerID)` 关闭与该对端的全部会话（对端会收到 BYE 并触发其会话关闭回调）；`DisconnectAll()` 清空全部会话。两者只影响数据会话，节点保持在线。**主动断开后框架不会对该对端发起自动重连**——重连协程在退避等待与每轮重试前都核对断开代数，检测到主动断开立即终止。

**Q：如何在不重连服务器的情况下更换 KEY？**
`RotateKey()`（DLL：`p2p_rotate_key`）在线轮换本机 KEY：ID 与设备密钥对不变、服务器连接不断、已建立的会话不受影响。原理是服务器按公钥幂等注册——同公钥重新注册即更新 KEY 记录（协议 v2 起重注册必须携带 Ed25519 注册签名证明私钥持有权，防冒用公钥覆盖 KeyHash）。旧 KEY 立即失效（打洞验证按服务器最新记录比对），新 KEY 用于之后的连接。

**Q：群发消息会阻塞吗？**
`BroadcastMessage` 对每个活动会话调用 `SendMessage`（传输级可靠），无应用级等待；返回实际送达数。
