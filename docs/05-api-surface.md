# 05 · 接口全清单与调用契约

本文是**完整清单 + 契约细节**；调用示例与教程见 [API.md](../API.md)。
清单部分由 `scripts/check-docs.py` 机械校验（导出符号 / HTTP 路由 / CLI 命令 / 配置字段
必须与本文出现的名字一致），这是防止"代码加了接口但文档没写"的兜底。

---

## 1. Go 原生库

### 1.1 包级函数

| 签名 | 说明 |
|---|---|
| `api.StartNode(cfg Config) (*Node, error)` | 启动节点：注册 → 登录 → NAT 检测 → 起心跳/重连监督 |
| `api.SetDefaultAPISecret(secret string)` | 设置后续 `StartNode` 的默认信令 HMAC 密钥（DLL 宿主在启动前调用） |
| `swarm.SetDefaultDownloadWorkers(n int)` | 下载默认并发 worker（n≤0 → 4，上限 64） |

### 1.2 `api.Config` 字段

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `Server` | string | — | 信令服务器 `host:port`（**必填**） |
| `Name` | string | 主机名 | 设备名（注册用） |
| `DownloadDir` | string | `""` | 接收文件目录；空则**拒绝接收文件**（`OnFileRequest` 默认返回 false） |
| `MTU` | int | 1200 | 单包上限 |
| `KeyLength` | int | 8 | 新注册 KEY 长度 4~8 |
| `DeviceKey` | string | `""` | 非空 → 身份确定性派生（同文本永远同 ID/KEY） |
| `APISecret` | string | `""` | 信令 HMAC 密钥兜底（正常由 `/api/security` 自动协商） |
| `LossOut` / `LossIn` | float64 | 0 | 弱网模拟丢包率 0~1 |
| `Delay` | Duration | 0 | 弱网模拟附加随机延迟 |
| `LatencyMode` | bool | false | 低延迟模式（不做拥塞收敛） |
| `TCPPunchTimeout` | Duration | 10s | TCP 回退超时 |
| `DisableUDPPunch` | bool | false | 跳过 UDP 打洞直走 TCP |
| `TrackerURL` | string | `http://<server host>:9100` | tracker HTTP 地址 |
| `LocalPort` | int | 0（随机） | 本地 UDP 端口；TCP 回退监听同号 |
| `AutoReconnect` | bool | false | 断线自动重连（**仅 Connect 发起的会话**） |
| `ReconnectAttempts` | int | 3 | 重连次数 |
| `ReconnectBackoff` | Duration | 2s | 首次退避，逐次翻倍 |
| `PunchTimeout` | Duration | 15s | 打洞总时限 |
| `MaxRecvFileSize` | int64 | 0（不限） | 单次文件接收的大小上限；面向不可信环境应显式设置 |
| `AllowPrivateHTTPFallback` | bool | `false` | 允许 swarm HTTP 兜底访问私有/环回地址。**默认禁止**（`manifest.URL` 是外部输入，见 [08 §41](08-invariants-and-traps.md)）。内网部署需要时显式打开 |
| `Logf` | func(string, ...any) | 空实现 | 日志回调 |

### 1.3 `*api.Node` 方法

| 方法 | 返回 | 契约 |
|---|---|---|
| `ID()` | uint32 | 服务器分配的 ID；服务器重置后由 `relogin` 改写 |
| `ServerProto()` | uint32 | 服务器声明的协议版本（0 = 未获取）。反向校验只在启动时判一次，运行期可据此做兼容决策 |
| `Key()` | string | 当前 KEY（`RotateKey` 后变化），并发安全 |
| `RotateKey()` | (string, error) | ID 不变、服务器连接不断；旧 KEY 立即失效 |
| `NATType()` | uint8 | `wire.NATxxx` 常量 |
| `Connect(peerID, key)` | (`*session.Session`, `*natdisco.Report`, error) | 失败时 err 为 `*PunchError`（`errors.As` 可取） |
| `ConnectSwarm(peerID, groupKey)` | (`*session.Session`, error) | 群组鉴权连接（免设备 KEY） |
| `OnSession(fn)` | — | 新会话回调（主动 Connect / 被连入 / 自动重连都会触发）；**运行后注册安全** |
| `BroadcastMessage(data)` | (int, error) | 并发上限 8（槽满时该条退化为同步发送，不会无界开协程）；先滤掉已结束会话；返回成功数，部分成功时 sent>0 且 err≠nil（第一失败错误） |
| `DisconnectPeer(peerID)` | int | 关闭与该对端**全部**会话（含被连方向），并作废在途重连 |
| `DisconnectAll()` | int | 关闭全部会话，节点保持在线，作废全部在途重连 |
| `Sessions()` | []PeerSession | 仅**用户级**会话（设备 KEY 建连）；群组会话（swarm 块通道）不在其中。`PeerSession.Group` 恒为空 |
| `SessionCount()` | int | 活动会话数 |
| `SetUploadLimit(bps)` / `SetDownloadLimit(bps)` | — | 0 = 不限速；**节点级**（多 Node 互不影响） |
| `DownloadFile(task *swarm.DownloadTask)` | error | 阻塞到完成/失败；任务进度经 `task.OnProgress` 与 `task.Progress()` |
| `ShareFile(url, groupKey, path)` | error | 计算块哈希与整包 SHA-256，登记 tracker 并公告全量持有。**`groupKey` 为空返回错误**（空群组无法建立 swarm 会话） |
| `SharedFiles()` | []SwarmShare | 本机做种列表（`FileKey` + `Path`） |
| `SetSwarmGroupKeys(keys)` / `AppendSwarmGroupKey(key)` | — | 设置/追加群组密钥（去重），并立即向 tracker 申报归属 |
| `EnsureGroup(groupKey)` | error | 加入群组前的**前置**存在性校验（GET `/api/group/exists`）。命中 `!allowed` 或 403/400 → `ErrGroupNotRegistered`。<br>**尽力而为，不是安全边界**：网络失败、响应不可解析、404（服务端无该端点）→ 均**放行**，最终裁决在服务端。空密钥/无 tracker URL 直接返回 error |
| `GroupMembers(group, page, size)` | ([]byte, error) | JSON：`{group,page,size,total,pages,members[{id,name,online}],files_total,files[{name,sha256,size,chunks,peers}]}`。<br>**members 分页，files 不分页（一次全量）**；`files[].sha256` 可直接作为 `DownloadTask.SHA256` 发起 P2P 下载，`peers` 为当前做种人数。自动更新只需调用一次即可拿到候选版本清单 |
| `TrackerBase()` | string | 管理/tracker 的 HTTP 基地址。未显式配置时按 `服务器 host + 9100` 推断（**约定，非协议保证**：改了 `web_port` 必须显式指定） |
| `SetTrackerURL(u)` | — | 运行期覆盖 tracker 地址（去尾部斜杠；空值忽略） |
| `Stats()` | []session.SessionStats | 按 SessionID 排序 |
| `StatsString()` | string | 可读多节文本；无会话返回提示语 |
| `Diagnose()` | *DiagReport | 3 次服务器 RTT + TCP 观测 + NAT + 候选 + 打洞建议 |
| `ExportIdentity()` | []byte | 当前身份 JSON（含私钥）；**仅内存返回，框架不落盘** |
| `Close()` | — | 幂等；停心跳、取消下载、关全部会话、释放监听与端点 |

### 1.4 `*session.Session` 方法

| 方法 | 契约 |
|---|---|
| `ID()` uint32 | 对端设备 ID |
| `Initiator()` bool | true = 本端主动 Connect |
| `Remote()` net.Addr | 对端地址 |
| `Transport()` string | `"udp"` / `"tcp"` |
| `SendMessage(data)` error | 传输级可靠（≤4MB-10）；对端协议栈确认后 `OnMessageSent(nil)` |
| `SendMessageWithAck(data, timeout)` error | 应用级确认：对端 `OnMessage` **返回后**才回执；超时返回 error |
| `SendFile(path)` (uint16, error) | 异步，立即返回通道号（= 文件 ID）；错误经 `OnFileDone` 回调 |
| `Group()` | string | 本会话建连所用群组密钥（空 = 设备 KEY 会话）。握手后不变，并发安全 |
| `RequestSwarmChunk(fileKey, idx, timeout)` | ([]byte, error)；被拒时返回 `session.ErrSwarmChunkRejected` |
| `RequestSwarmChunkContext(ctx, fileKey, idx, timeout)` | 支持取消 |
| `UnfinishedFiles()` []string | 未完成接收/发送文件（续传用） |
| `Stats()` SessionStats | 会话+通道统计 |
| `Err()` error | `ErrSessionClosed` / `ErrKicked` / `ErrTimeout` / 其他 |
| `Done()` <-chan struct{} | 关闭信号 |
| `Close()` | 主动关闭（尽力发 BYE） |

回调：`OnMessage` / `OnMessageSent` / `OnFileProgress` / `OnFileDone` / `OnFileRequest` / `OnClosed`（**多播**）/ `SetSwarmProvider`。
全部在独立分发协程串行执行，**回调内可以安全调用 `SendMessage`**。

### 1.5 导出类型

```go
api.Config, api.Node, api.PunchError, api.DiagReport, api.PeerSession, api.SwarmShare
api.DownloadTask  = swarm.DownloadTask      // 类型别名
api.DownloadProgress = swarm.DownloadProgress
session.Session, session.Params, session.FileProgress, session.FileResult, session.FileRequest
session.SessionStats, session.ChannelStat
session.ErrSessionClosed, ErrKicked, ErrTimeout, ErrSwarmChunkRejected
api.ErrGroupNotRegistered              // EnsureGroup 的前置校验失败信号
session.SwarmFileProvider            // func(fileKey string, chunkIndex int, group string) ([]byte, error)
swarm.Manifest, swarm.PeerInfo, swarm.SwarmState, swarm.DownloadTask, swarm.DownloadProgress
swarm.Limits, swarm.TrackerClient, swarm.SwarmDownloader, swarm.DownloadConfig, swarm.ChunkFetcher
natdisco.Report, natdisco.PunchReport(别名), wire.Cand, wire.NATxxx
```

---

## 2. C ABI（33 个公开导出）

稳定头文件 `cgo/p2p.h`。调用约定：**32 位 Windows 全部 `__stdcall`**；64 位 Windows 与 Linux/macOS 为默认约定。
声明统一加 `P2P_CALL` 宏。

| # | 函数 | 签名要点 | 返回语义 |
|---|---|---|---|
| 1 | `p2p_version` | `int(void)` | 协议版本 = 1 |
| 2 | `p2p_version_string` | `const char*(void)` | 版本/构建信息，**不得释放** |
| 3 | `p2p_node_start` | `(server, downloadDir, name) → int64` | 句柄；`<0` 失败（阻塞 1~2s） |
| 4 | `p2p_set_api_secret` | `(key) → void` | 须在 `node_start` 前调用 |
| 5 | `p2p_node_start_id` | `(server, dir, name, deviceKey) → int64` | 确定性身份启动 |
| 6 | `p2p_node_stop` | `(node) → void` | 幂等 |
| 7 | `p2p_node_id` | `(node) → int64` | — |
| 8 | `p2p_node_key` | `(node, buf, cap) → int` | 写入长度；缓冲不足返回**负的需求值** |
| 9 | `p2p_node_nat` | `(node) → int` | NAT 类型码 |
| 10 | `p2p_connect` | `(node, peerIdStr, key) → int64` | 会话句柄；同步阻塞 ≤15s+10s |
| 11 | `p2p_send` | `(sess, data, len) → int` | 0 成功 / −1 失败 |
| 12 | `p2p_send_with_ack` | `(sess, data, len, timeoutMs) → int` | 同上 |
| 13 | `p2p_broadcast_message` | `(node, data, len) → int` | 成功数；任一会话失败或句柄无效返回 −1（部分成功数不透出） |
| 14 | `p2p_send_file` | `(sess, path) → int64` | 文件 ID；`<0` 失败 |
| 15 | `p2p_download_file` | `(node, url, groupKey, outputPath) → int64` | 任务句柄 |
| 16 | `p2p_download_file_sha` | `(node, url, groupKey, outputPath, sha256) → int64` | 同上 + 内容锚定 |
| 17 | `p2p_download_cancel` | `(taskH) → void` | — |
| 18 | `p2p_share_file` | `(node, url, groupKey, path) → int64` | **0 = 成功**；−1 = 失败（错误见 `p2p_last_error`）。**`groupKey` 不能为空**，空值返回 −1 |
| 19 | `p2p_set_upload_limit` | `(node, bps) → void` | 0 = 不限 |
| 20 | `p2p_set_download_limit` | `(node, bps) → void` | 0 = 不限 |
| 21 | `p2p_set_swarm_keys` | `(node, keysJSON) → int` | JSON 数组；0 成功 |
| 22 | `p2p_group_members` | `(node, group, page, size, buf, cap) → int` | JSON 写入 buf，返回值语义同 8 |
| `p2p_ensure_group` | 加入群组前的前置存在性校验；`0`=可加入，`<0`=错误码。服务端未提供该端点时放行（最终判定在服务端） |
| 23 | `p2p_set_download_workers` | `(n) → void` | 全局默认 |
| 24 | `p2p_close_session` | `(sess) → void` | — |
| 25 | `p2p_close_peer` | `(node, peerIdStr) → int` | 关闭数；−1 句柄无效/ID 非法 |
| 26 | `p2p_disconnect_all` | `(node) → int` | 关闭数 |
| 27 | `p2p_rotate_key` | `(node, buf, cap) → int` | 新 KEY 写入 buf，返回值语义同 8 |
| 28 | `p2p_poll_event` | `(node, p2p_event*) → int` | 1 取到 / 0 无 |
| 29 | `p2p_set_callbacks` | `(node, msgCB, stateCB, progCB, doneCB) → int` | 传 0 禁用对应回调 |
| 30 | `p2p_get_stats` | `(node, buf, cap) → int` | 人类可读分节文本 |
| 31 | `p2p_diagnose` | `(node, buf, cap) → int` | JSON |
| 32 | `p2p_last_error` | `(buf, cap) → int` | 最近一次错误文本 |

### 2.1 `p2p_event` 布局（ABI 关键）

```c
typedef struct {
    int      ev_type;              /* 1消息 2会话状态 3文件进度 4文件完成 */
    int64_t  session, file_id, num1, num2;
    double   speed;
    const char *text;
    const unsigned char *data;
    int      data_len;
    int64_t  num3, num4;           /* 进度：P2P 块数 / HTTP 兜底块数 */
} p2p_event;
```

| 平台 | 字段偏移 | sizeof |
|---|---|---|
| 32 位 Windows | `num3@64 num4@72` | **80** |
| 64 位 | `num3@72 num4@80` | **88** |

`num3/num4` 是尾部追加字段（向后兼容）。**字段顺序不可变**，必须与 `cgo/cgo.go` 的 preamble、
`cgo/p2p.h`、各语言示例的绑定一致。

### 2.2 事件语义

| ev_type | num1 | num2 | text / data |
|---|---|---|---|
| `P2P_EV_MESSAGE`(1) | — | — | `data`/`data_len` = 消息内容 |
| `P2P_EV_SESSION_STATE`(2) | 1 连入 / 0 断开 | — | `text` = 原因 |
| `P2P_EV_FILE_PROGRESS`(3) | 已完成字节 | 总字节 | `speed` = B/s；num3/num4 = P2P/HTTP 块数 |
| `P2P_EV_FILE_DONE`(4) | 1 成功 / 0 失败 | — | `text` = 错误信息 |

### 2.3 内存与线程约束

- 字符串统一 **UTF-8**。
- `text` / `data` 指针仅在**下一次同节点 `p2p_poll_event` 前**有效；回调参数指针仅在回调期间有效。
- 回调在 SDK 内部协程触发，**禁止长时间阻塞**（耗时操作另开线程）。
- 内部事件队列容量 1024；满时**丢最旧**事件（不阻塞网络协程，也不拒绝新事件）。
  轮询模式下这意味着事件可以被丢弃：高频进度事件场景请用回调模式，或及时 poll。
- `text` 指针指向内部保活的 `C.CString` 副本，在下一次 `p2p_poll_event` 时释放并重建；
  `data` 指向 `evData` 缓冲，靠内部引用保活到下一次 poll。因此**两者都只在下一次 poll 前有效**。
- `p2p_node_stop` 会先标记 stopped（拒绝新事件）→ 清空全部回调指针 → 关节点 → 释放 poll 缓冲 → 移出注册表，
  之后不再回调宿主 C 函数（防宿主释放对象后的 use-after-free）。
- 句柄表 `int64 → Go 对象`，C 侧只持句柄，杜绝悬垂指针。

### 2.4 ABI 校验

```bash
python scripts/check-abi.py    # 比对 exports_stdcall.c 公开 wrapper 与 p2p.h，拒绝 *_impl 泄漏
```

---

## 鉴权模型（三层）

| 角色 | 凭据头 | 作用域 | 能力 |
|---|---|---|---|
| **系统管理员** | `X-Auth-Token` | `system` | 全部设备、配置、重启、**所有群组** |
| **群组管理员** | `X-Group-Token` | `group:<name>` | 仅本群组的节点/文件/密码 |
| **公开** | 无 | — | `/healthz`、`/api/security`、`/api/group?qz=`、`/api/group/exists`、`/api/group/captcha`、`/api/group/create`、`/api/group/login`、`/api/group/recover`、tracker 读写 |

**判断 token 归属的是作用域，不是端点**：群组 token 访问 `/api/devices` 返回 `401`；
系统 token 访问 `/api/group/nodes` 返回 `403`（需要群组凭据）。两者互不越权。

会话持久化在 SQLite `admin_tokens`（只存 SHA-256，不存明文），系统与群组共用一张表、
靠 `scope` 区分。会话有效期 24h；`RevokeScope("group:<name>")` 一次吊销该群组全部会话
（重置密码、禁用群组时使用）。

浏览器无法自定义头，WebSocket / EventSource 场景改用 `?token=` 查询参数。

## 2.5 JSON 字段约定

管理台与群组端点的 JSON 遵循两条统一规则，避免各端点各写各的：

### 时间字段

| 字段名 | 含义 | 类型 |
|---|---|---|
| `*_ts` | **绝对时间**，Unix 秒（UTC） | `int64` |
| `last_seen` | **相对秒数**（-1 = 从未） | `int64` |
| `created_at` | 绝对时间，Unix 秒 | `int64` |

两者常同时出现：只给相对值无法排序，只给绝对值每个展示点都要重算差值。
`/api/devices` 另有保留字段 `last_seen`（本地格式化字符串）以兼容既有调用方，
机器处理请用 `last_seen_ts`。

### 存储大小

| 字段名 | 含义 |
|---|---|
| `files_bytes` | 文件总大小（**字节**） |
| `files_chunks` | 总块数 |
| `files_size` | 同上，`/api/admin/groups` 的历史命名 |

`storage`（群组概览）与 `files_bytes` 同义，保留仅为兼容。

### 文件标识

`sha256` 与 `file_key` 是**同一个值**：`fileKey = SHA256(内容)`，
`swarm.FileKey()` 只做 `ToLower(TrimSpace(...))`，不掺入 URL。

- 公开端点 `/api/group` 用 `sha256`（贴近用户认知："这是文件哈希"）
- 管理端点 `/api/group/files`、`/api/swarm/files` 用 `file_key`（贴近内部模型）

两者可直接互相代入 `DownloadTask.SHA256` / 删除接口的 `file_key`。

---

## 3. HTTP 接口

### 3.1 认证与通用约束

| 项 | 值 |
|---|---|
| 登录 | `POST /api/login` `{"password":"…"}` → `{"token":"…"}` |
| 后续认证 | 头 `X-Auth-Token: <token>` |
| Token 有效期 | 24 小时；**服务器重启后全部失效** |
| 登录防爆破 | 同 IP 5 次失败 → 锁 10 分钟（429） |
| 公开端点限流 | `/api/login`、`/api/group`、`/api/group/exists`、`/api/group/captcha`、`/api/group/create`、`/api/group/login`、`/api/group/recover`、`/api/security`：同 IP 60 次/分 |
| 已认证请求体上限 | 1MB（`MaxBytesReader`） |
| 变更类端点 | 必须 POST（否则 405） |

### 3.2 管理接口

| 路由 | 方法 | 鉴权 | 说明 |
|---|---|---|---|
| `/api/login` | POST | 公开 | 登录 |
| `/api/logout` | POST | （系统）吊销当前会话。前端"退出"必须调用：只清 localStorage 会让 token 在服务端继续有效直到过期 |
| `/api/overview` | GET | ✔ | 概览：在线/注册/连接/上传/内存/协程/uptime/reset 周期 |
| `/api/devices` | GET | ✔ | 设备列表（含 NAT/KEY/群组/累计上传/UDP/TCP 地址） |
| `/api/device/delete` | POST | ✔ | `{id}` 删除设备 |
| `/api/device/kick` | POST | ✔ | `{id}` 下线并封禁（拒绝登录/心跳） |
| `/api/device/unban` | POST | ✔ | `{id}` 解封 |
| `/api/events` | GET | ✔ | 事件列表（结构化 JSON） |
| `/api/metrics` | GET | ✔ | 指标时序样本 |
| `/api/p2p-stats` | GET | ✔ | P2P 统计（lifetime 计数 + 分节 counter + 样本） |
| `/api/swarm/files` | GET | ✔ | swarm 共享文件列表（含清单与 peer 明细） |
| `/api/swarm/delete` | POST | ✔ | `{file_key}` |
| `/api/swarm/clear` | POST | ✔ | 清空全部登记 |
| `/api/config` | GET | ✔ | 读取当前配置 |
| `/api/config/save` | POST | ✔ | 保存配置；返回 `apply` 报告（见下） |
| `/api/cleanup` | POST | ✔ | 立即清理内存 + GC |
| `/api/restart` | POST | ✔ | 触发按新配置重启 |

### 3.3 公开接口

| 路由 | 方法 | 说明 |
|---|---|---|
| `/healthz` | GET / HEAD | 健康检查：`{ok,status,run_id,uptime_sec,go_version,version,proto,min_proto[,commit],group_storage[,degraded]}`。**无需鉴权**；不返回设备数/KEY/地址/端口/配置；`Cache-Control: no-store`；HEAD 无 body；其他方法 405。管理台与 tracker-only 模式**都**挂载 |
| `/healthz?ready=1` | GET / HEAD | **readiness**（与 liveness 分离）。群组库降级时返回 **503** 并把 `ok` 置 false、`status` 置 `degraded`；正常时与 `/healthz` 一致 |
| `/api/group/exists` | GET | `?qz=<群组名>` → `{allowed, registered, enforce}`。**只返回布尔值**，供客户端加入前校验；`allowed` 已包含开放模式/白名单放行 |
| `/api/group/captcha` | GET | → `{challenge, question, expires_in}`。算术题，如 `37 + 58 = ?`。**一次性、绑 IP、3 分钟过期**；单 IP 最多同时持 32 个 |
| `/api/group/create` | POST | `{name, note, create_key, captcha_id, captcha_answer, admin_password?, security_password?}` → `{group, generated, admin_password?, security_password?}` |

**`/api/group/create` 的完整约束**（按校验顺序）：

| 序 | 校验 | 失败码 | 说明 |
|---|---|---|---|
| 1 | `captcha_id` + `captcha_answer` 有效 | 400 | **放在最前**：未过验证码的请求不消耗密钥比对与数据库写入 |
| 2 | `create_key` 匹配（若配置了） | 403 | 常数时间比较 |
| 3 | 两个密码要么都给、要么都不给 | 400 | 只给一个是常见的手误，明确报错 |
| 4 | 各 ≥ 8 位 | 400 | |
| 5 | 两密码不得相同 | 400 | 相同则双密码模型的隔离意义消失 |
| 6 | 群组名合法（1~128、无首尾空白/控制字符） | 400 | |
| 7 | 群组名未占用 | 409 | 全局命名空间，先到先得 |

**密码回显策略**：`generated:true`（未传密码，服务器生成 32 位随机串）→ 回显两个密码，
因为它们只出现这一次；`generated:false`（用户自选）→ **不回显**，用户自己知道，
没必要在响应里多留一份明文。
| `/api/group/login` | POST | `{group, password}` → `{token, group, expires_at}`，作用域 `group:<name>`。安全密码**不能**登录 |
| `/api/group/logout` | POST | 吊销当前群组会话 |
| `/api/group/recover` | POST | `{group, security_password}` → 新 `admin_password`。重置后该群组**全部会话立即失效**。失败文案统一为"群组名或安全密码错误"（防枚举） |
| `/api/group/overview` | GET | 群组概览：`nodes/online/files/p2p_upload/p2p_download` |
| `/api/group/overview` 返回字段 | — | `files_bytes`(字节) / `files_chunks`(块数) / `files`(文件数) / `nodes` / `online` / `p2p_upload` / `p2p_download`。`storage` 与 `files_bytes` 同义（兼容旧调用方，新代码用 `files_bytes`） |
| `/api/group/nodes` | GET | 该群组节点列表（在线优先、上传量降序） |
| `/api/group/files` | GET | 该群组文件列表：含 `file_key/name/size/chunks/peers/seeders` |
| `/api/group/file/delete` | POST | `{file_key}`。**归属校验**：只能删本群组登记，跨群组返回 403 且无副作用 |
| `/api/group/password` | POST | （群组管理员）重置本群组管理密码，返回新密码并吊销全部会话 |
| `/api/group/security` | POST | `{old_security_password, new_security_password}` 修改安全密码（需旧值，新值 ≥8 字符） |
| `/api/admin/groups` | GET | （系统）`?q=` 按名称/备注过滤 → `{groups[], total, storage{}, memory_mode}`。每条含运行期统计：`nodes/online/files/files_size/p2p_upload/p2p_download` |
| `/api/admin/group/disable` | POST | （系统）`{group}` 禁用：客户端无法再加入，**立即吊销该群组全部会话**，登记数据保留 |
| `/api/admin/group/enable` | POST | （系统）`{group}` 恢复启用 |
| `/api/admin/group/delete` | POST | （系统）`{group}` **不可逆**：删 SQLite 记录 + 该群组全部 swarm 登记 + 会话。不触碰节点磁盘 |
| `/api/admin/group/reset-password` | POST | （系统）`{group}` 强制重置管理密码，**不需要安全密码**（群组管理员两个密码都丢失时的兜底） |
| `/api/admin/group/note` | POST | （系统）`{group, note}` 修改备注 |
| `/api/ws-ticket` | POST | 用现有凭据（`X-Auth-Token`/`X-Group-Token`）换**一次性** WS 票据（按 IP 限流） → `{ticket, channel, expires_in}`。票据 60s 有效、用后即焚、频道由凭据作用域决定 |
| `/api/group` | GET | `?qz=<群组名>&page=1&size=100[&sort=uploaded_desc]`；仅返回该群组成员/文件/汇总，不含 KEY、地址、全局统计 |
| `/api/security` | GET | `{enabled, secure, replay, window_min, secret, server_now, proto, min_proto}`：客户端自动协商信令安全配置与**协议版本**。`proto`/`min_proto` 供客户端做反向校验（`api.Config.MinServerProto`）；本端点**永不参与版本门槛**（否则老客户端连"询问版本"的门都进不去，形成死锁） |

### WebSocket 通道

| 端点 | 说明 |
|---|---|
| `GET /ws/admin?ticket=` | 系统管理员频道：推送 `{type:"snapshot", data:{overview, devices}}` |
| `GET /ws/group?ticket=` | 群组管理员频道：只推送**本群组**的 nodes/files/p2p 统计 |

设计约束（`pkg/server/ws.go`）：

- **不替代轮询**。WS 只是加速通道，前端连不上必须回退 HTTP 轮询；反代/防火墙常阻断升级。
- **票据鉴权**。浏览器 WS 无法设自定义头，长期 token 放 URL 会进日志；故用一次性票据。
- **心跳 25s / pong 超时 75s**，小于常见 LB 空闲超时。
- **慢客户端直接断开**（每连接队列 8 帧），绝不阻塞广播循环。
- **连接上限**：全局 200、单 IP 10。
- **Origin 校验**：拒绝跨站 WebSocket 劫持（浏览器不实施同源策略）；无 Origin 的 CLI 放行。
- 推送节流复用 `gcLoop` 的 30s 节拍——管理台是人工观察场景，更高频只费电。
- 帧格式与鉴权流程见 [03-protocol.md §13.4](03-protocol.md)；职责划分与前端约定见 [11-admin-console.md §7](11-admin-console.md#7-websocket-实时通道)。

### 3.4 swarm tracker

见 [03-protocol.md §10](03-protocol.md#10-swarm客户端--trackerhttp)。六个端点：
`/swarm/register`、`/swarm/announce`、`/swarm/presence`、`/swarm/peers`、`/swarm/manifest`、`/swarm/credit`。
白名单非空时需 `X-Group-HMAC` 头；请求体上限 1MB。

### 3.5 静态资源

`/`（管理台单页）、`/assets/*`（Vue 3 SPA 构建产物，内嵌二进制，离线可用）。
**SPA 回退**：非 `/api/*`、非 `/swarm/*`、非 `/healthz`、非 `/ws/*` 的 GET 路径一律返回 `index.html`，
供前端 history 路由使用。静态资源缺失时 404。

> 前端源码在 `web/`，产物在 `pkg/server/web/dist/`（**必须提交**）。见 [11-admin-console.md §8](11-admin-console.md)。

---

## 3.9 客户端请求头

| 头 | 值 | 适用 | 说明 |
|---|---|---|---|
| `X-Protocol-Version` | 十进制协议版本（当前 `1`） | 所有出站 HTTP（`apiHTTP` 的 RoundTripper 统一注入 + 前端 `api.ts` 显式设置） | 服务器据此判 `min_api_version`。**缺失视为 0**——是否拒绝由服务器配置决定，而不是由客户端发没发头决定 |

版本不足时服务器返回 **`426 Upgrade Required`**，body 为：

```json
{"error":"[可选前缀]版本过低，最低接入通信协议的版本是:<min>，当前通信协议版本是:<peer>"}
```

用 426 而非 403：语义是"需要升级"，且不会触发前端 `api.ts` 的 401 清凭据逻辑。

### 3.6 `/api/config/save` 的 `apply` 报告

配置字段分两类，**保存即生效**与**需要重启**取决于服务端运行期是否读取它：

| 类别 | 判据 | 字段 |
|---|---|---|
| 保存即生效 | 运行期每次 `s.conf().X` 读取（原子指针） | `min_api_version`、`min_ver_msg`、`sig_secure`、`sig_replay`、`sig_replay_min`、`api_secret`、`swarm_group_keys`、`max_devices`、`metrics_enabled`、`metrics_interval_min`、`metrics_max`、`credit_same_ip`、`upload_reset_days`、`memory_cleanup_enabled`、`memory_cleanup_hours`、`event_max`、`admin_password`、`enforce_group_exist`、`group_create_key`、`trusted_proxies` |
| 需要重启 | 只在启动路径读一次（监听/打开/建表） | `port`、`web_port`、`web_enabled`、`tls_cert`、`tls_key`、`group_db`、`tcp_observe`、`ip2`、`swarm_max_files`、`swarm_max_chunks` |

响应里的 `apply` 字段告诉调用方本次保存的实际效果：

```json
{
  "ok": true,
  "apply": {
    "applied": ["min_api_version"],
    "need_restart": ["port"],
    "groups": [
      { "label": "保存后立即生效", "fields": ["..."] },
      { "label": "需要重启才生效", "fields": ["..."] }
    ]
  }
}
```

- `applied` / `need_restart` 只列**本次实际变更**的字段（什么都没改时两者皆空）
- `groups` 是完整的两组字段清单，供前端渲染说明文字

**为什么由服务端判定**：哪类字段热生效是"实现是否在运行期读它"的后果，
会随代码演进变化。放在服务端才能保证提示与实际行为一致；硬编码在前端必然漂移。

维护约定：新增配置字段必须在 `pkg/server/config_hot.go` 的
`hotConfigFields` 或 `restartConfigFields` 里登记，
`TestConfigHotSemanticsCoverAllFields` 会反射比对 `FileConfig` 的 json tag，
漏登记直接失败——这张表不会随字段增加而腐烂。

## 4. CLI

### 4.1 `p2pnode` 启动参数

| 参数 | 默认 | 说明 |
|---|---|---|
| `-server` | 交互输入（默认 `127.0.0.1:9000`） | 信令服务器 |
| `-tracker` | 空（由 server 推导 host:9100） | tracker HTTP 地址 |
| `-dl` | `downloads` | 接收目录 |
| `-name` | 主机名 | 设备名 |
| `-keylen` | 8 | KEY 长度 4~8（与库默认一致；位数越短离线爆破成本越低） |
| `-version` | — | 打印构建与协议版本后退出 |
| `-exec` | 空 | **非交互模式**：分号分隔的命令序列，按序执行完即退出（如 `-exec "connect 1 KEY; send hi"`）。配合 `wait` 可常驻；此模式下 `download` **阻塞到完成**（否则 `quit` 会取消在途下载） |
| `-latency` | false | 低延迟模式 |
| `-auto-reconnect` | false | 断线自动重连 |
| `-loss-out` / `-loss-in` | 0 | 弱网模拟丢包率 0~1 |
| `-delay` | 0 | 附加随机延迟 |

参数越界会打印用法并 `exit 2`。

### 4.2 `p2pnode` 交互命令（27 条）

| 命令 | 说明 |
|---|---|
| `connect <ID> <KEY>` | 主动连接 |
| `send <文本>` | 传输级可靠消息 |
| `ack <文本>` | 应用级确认消息 |
| `broadcast <文本>` | 群发全部会话 |
| `sendfile <路径>` | 发送文件 |
| `download <URL> [群组] [SHA256]` | 下载。群组为空 = 纯 HTTP（无 P2P 加速）；提供 SHA256 则内容锚定并整包校验 |
| `share <文件路径> [源URL] <群组>` | 做种共享。**群组密钥必填**（swarm 会话靠它派生握手密钥，空群组无法建连） |
| `shared` | 本机共享文件列表 |
| `group members <群组> [页码] [每页]` | 查看群组成员与共享文件。输出 `GroupMembers` 的规范化 JSON（`members`/`files`，`sha256` 命名）；**不需要密码**，走公开端点 `/api/group` |
| `group exists <群组>` | 加入前校验群组是否已创建 |
| `group download <URL> <群组> [SHA256]` | 按群组下载，参数顺序固定 |
| `group login <群组> <管理密码>` | 验证群组管理凭据（CLI 不保存凭据） |
| `group files <群组> <管理密码>` | 列出群组共享文件。输出 `/api/group/files` 的**原始** JSON（`files[].file_key` 命名）；需要管理密码。与 `members` 的差别见下 |
| `group delete <群组> <管理密码> <fileKey>` | 删除文件共享登记（只删服务器登记，不触碰节点磁盘） |
| `downloads` | 下载任务列表 + 进度 |
| `cancel <任务号>` | 取消下载 |
| `stats` | 会话统计 |
| `diag` | 自检报告 |
| `sessions` | 全部会话列表 |
| `use <序号>` | 切换当前会话 |
| `close` | 关闭当前会话 |
| `disconnect <对端ID>` | 断开与该对端全部会话 |
| `disconnect-all` | 断开全部会话 |
| `rotatekey` | 在线换 KEY |
| `wait` | 保持进程存活直到 SIGINT/SIGTERM；`-exec` 下做种或等下载完成时用 |
| `help` / `?` | 帮助 |
| `quit` / `exit` | 退出 |

> **命令数为 27**（`case` 分支去重统计）。`help` 输出与 `case` 分支必须同步：
> 新增命令只改一处会导致“文档里没有、help 里也没有”。`scripts/check-docs.py` 会校验
> `case` 分支是否都登记在本表。
>
> `group members` 与 `group files` 的字段命名不同（`sha256` vs `file_key`），
> 但**值是同一个**（`fileKey = SHA256(内容)`）。前者面向"我要下载什么"（公开、
> 无需密码），后者面向"我要管理什么"（需密码）。脚本处理时注意区分。
> 详见上文「JSON 字段约定」。

### 4.3 `p2pserver` 启动参数

| 参数 | 默认 | 说明 |
|---|---|---|
| `-config` | `config.json` | 配置文件路径（不存在则创建默认） |
| `-port` | 0 | 覆盖主 UDP 端口（0 = 用配置） |
| `-ip2` | `""` | 覆盖第二公网 IPv4 |

---

## 5. `config.json` 全字段

| 字段 | 类型 | 默认 | 归一化 clamp | 说明 |
|---|---|---|---|---|
| `port` | int | 9000 | — | 主 UDP 端口；副端口 +1 |
| `tcp_observe` | bool | true | — | TCP 观测端口（与主端口同号） |
| `ip2` | string | `""` | — | 第二公网 IPv4（细分全锥/受限锥） |
| `web_enabled` | bool | true | — | Web 管理台；false 时仍起 tracker-only |
| `web_port` | int | 9100 | — | 管理台/tracker HTTP 端口 |
| `admin_password` | string | `admin123` | — | SHA-256 hex；明文加载时自动迁移 |
| `event_max` | int | 1000 | 0~100000（0=不限） | 事件保留条数 |
| `max_devices` | int | 1000 | ≥0（0=不限） | 注册设备上限 |
| `metrics_enabled` | bool | true | — | 指标采样开关（内存缓存仍更新） |
| `metrics_interval_min` | int | 1 | 1~1440 | 采样间隔 |
| `metrics_max` | int | 1440 | 10~100000 | 样本保留条数 |
| `swarm_group_keys` | []string | null | — | 群组密钥白名单（空=开放模式） |
| `min_api_version` | uint32 | 0 | 0~1000 | 协议版本门槛（0 = 不校验）。作用于信令注册、P2P 握手、swarm 写端点；管理台不校验（见 docs/03 §15.4） |
| `min_ver_msg` | string | `""` | — | 拒绝文案的**可选前缀**；数字句（最低接入版本/当前版本）始终追加，见 [03 §15.5](03-protocol.md)。默认空——填了会与数字句重复（"版本号过低，请升级…版本过低，最低接入…"） |
| `upload_reset_days` | int | 1 | 0~3650 | 累计上传清零周期（0=不清零） |
| `credit_same_ip` | bool | false | — | 同 IP 互传是否计入 |
| `sig_secure` | bool | false | — | 信令防篡改（HMAC 信封） |
| `sig_replay` | bool | false | — | 信令防重放 |
| `sig_replay_min` | int | 1440 | ≤0 回退 1440；上限 525600 | 防重放时间窗（分钟） |
| `api_secret` | string | `""` | — | HMAC 密钥；开关开启且为空时自动生成 32 hex 并落盘 |
| `memory_cleanup_enabled` | bool | false | — | 定时清理内存 |
| `memory_cleanup_hours` | int | 24 | 1~720 | 清理间隔 |
| `group_db` | string | `""` | 群组数据库路径（SQLite）。留空 = `config.json` 同目录 `groups.db`；`":memory:"` = 不落盘（测试/临时部署） |
| `enforce_group_exist` | bool | `true` | 加入群组前校验群组已存在。**关闭 = 回到旧行为**：任意群组名都可加入。**升级安全网**：该项未在 config.json 显式出现、白名单为空、群组库为空时自动降级（见 [10-upgrade-migration.md](10-upgrade-migration.md)） |
| `tls_cert` | string | `""` | TLS 证书路径。与 `tls_key` **同时非空**才启用 HTTPS，只配一项则拒绝启动 |
| `tls_key` | string | `""` | TLS 私钥路径 |
| `group_create_key` | string | `""` | 创建群组所需密钥。**留空 = 任何人可创建**（存在群组名抢注风险）；非空时 `/api/group/create` 必须携带匹配的 `create_key` |
| `trusted_proxies` | string[] | `[]` | 反向代理信任来源（IP 或 CIDR）。**留空 = 完全不信任 `X-Forwarded-For`**。配置后仅当 `RemoteAddr` 命中本列表才采信该头，从右往左跳过信任跳取真实客户端 IP。影响限流粒度、登录防爆破、验证码配额与事件里的 `actor_addr` |
| `swarm_max_files` | int | 5000 | ≤0 回退默认；上限 100000 | 可登记的文件清单总数上限。开放模式下登记无鉴权，必须设上限防内存耗尽 |
| `swarm_max_chunks` | int | 100000 | ≤0 回退默认；上限 1000000 | 单个清单的块数上限（清单块哈希按条目常驻内存） |

**存储语义**：`SaveConfigFile` 原子写（临时文件 + `fsync` + `rename`），权限 0600。
`LoadConfigFile` 统一走 `normalize()`（手改配置同样被 clamp），并对明文密码与缺失的 `api_secret` 做迁移写回。

---

## 6. 环境变量

| 变量 | 作用 | 位置 |
|---|---|---|
| `P2P_DEBUG_HS` | 非空时打印握手流程调试日志到 stderr | `pkg/session/debug.go` |
| `P2P_DEBUG_STREAM` | 非空时打印流端点调试日志到 stderr | `pkg/endpoint/debug.go` |

两者在**包初始化时读取一次**，运行中修改无效。

---

## 7. 客户端配置代码（`signaling.Client`，供高级集成）

`pkg/signaling` 是公开包，可用于自建客户端编排。主要方法见 [02-modules.md §8](02-modules.md#8-pkgsignaling--信令客户端)。
需要自行编排时，请复用 `endpoint.New(conn)` + `session.NewHSHub()` + `InitiateWithChallenge/RespondWithChallenge`
的组合，否则容易漏掉打洞去重、握手 hub 路由与 TCP 共享监听。
