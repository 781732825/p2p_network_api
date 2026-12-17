# 07 · 部署与运维

---

## 1. 部署拓扑

```
                    ┌──────────── 公网服务器 ────────────┐
                    │  p2pserver                        │
   UDP :9000  ◄─────┤   ├─ 信令（注册/登录/心跳/协调）    │
   UDP :9001       │   ├─ 副端口（NAT 映射对比）        │
   UDP :9000 (ip2)  │   ├─ 第二 IP（可选，细分锥形）      │
   TCP :9000        │   ├─ TCP 观测（回退候选生成）       │
   TCP :9100        │   └─ Web 管理台 + swarm tracker    │
                    └──────────────────────────────────┘
                              ▲ 信令 UDP          ▲ HTTP（管理/tracker）
                              │                  │
   客户端 A ──────────────────┘                  └────────────────── 客户端 B
        └──────────────── 加密 P2P（UDP 优先，TCP 直连回退）──────────────┘
```

**关键点**：服务器不承载任何会话数据，带宽压力集中在 P2P 通道；服务器只需承受信令量。

---

## 2. 端口与防火墙

| 方向 | 协议 | 端口 | 必需 | 说明 |
|---|---|---|---|---|
| 入 | UDP | `port`（9000） | ✔ | 信令主端口 |
| 入 | UDP | `port+1`（9001） | ✔ | NAT 检测副端口；缺失会导致 NAT 类型判定不完整 |
| 入 | UDP | `port` on `ip2` | 可选 | 第二公网 IP，用于区分全锥/地址受限锥 |
| 入 | TCP | `port`（9000） | 建议 | TCP 观测端口；缺失则 TCP 回退候选生成不完整 |
| 入 | TCP | `web_port`（9100） | ✔ | 管理台 + tracker；**客户端 swarm 下载依赖它** |
| 出 | UDP/TCP | 任意 | ✔ | 服务器主动回包/推送 PUNCH_REQ |

**客户端侧**：

- 出站 UDP 任意端口（本地端口默认随机）到服务器 `port` / `port+1` / `port`（第二 IP）。
- 出站 TCP 到服务器 `port`（TCP 观测）与 `web_port`（tracker/安全参数）。
- **Windows 首次运行会弹防火墙授权**，必须允许；否则无法被连入、TCP 观测失败。
- 客户端 TCP 回退监听端口 = 本地 UDP 端口。若该端口被同机其他 TCP 服务占用，回退不可用——
  受控环境建议通过 `Config.LocalPort` 固定一个低位端口。

---

## 3. 部署步骤

### 3.1 单机最小部署

```bash
# 1) 取产物
curl -LO https://github.com/<org>/<repo>/releases/download/v0.1.0/p2pserver-linux-amd64
chmod +x p2pserver-linux-amd64 && mv p2pserver-linux-amd64 p2pserver

# 2) 首次启动：自动生成 config.json
./p2pserver
# 输出：[服务器] 信令服务器监听 UDP :9000（双栈 IPv4+IPv6，副端口 :9001 用于 NAT 检测）

# 2.5) 确认版本与构建信息
./p2pserver -version     # p2p 1.2.3 (abc1234) built 2026-09-30T... go1.23 linux/amd64
                         # protocol: 1

# 3) 改密码（强烈建议）
#    浏览器打开 http://<公网IP>:9100，用 admin123 登录 → 配置页修改 → 保存 → 重启
#    或直接编辑 config.json 的 admin_password（明文会被自动迁移为哈希）
```

### 3.2 systemd 单元（Linux）

```ini
[Unit]
Description=P2P signaling server
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/opt/p2p
ExecStart=/opt/p2p/p2pserver -config /opt/p2p/config.json
Restart=on-failure
RestartSec=3
# 落盘清单：config.json（含密码哈希）+ groups.db（群组与管理会话，SQLite 会另建
# -wal/-shm）。协议状态（设备/事件/指标/swarm）全内存，重启即清，无需落盘。
# 因此本目录必须是可写的；挂只读卷会导致群组库降级到内存模式（重启丢群组）。
ReadWritePaths=/opt/p2p
# 优雅关闭：程序收到 SIGTERM 后关监听、等后台循环退出（上限 3s），
# 默认 90s 的 TimeoutStopSec 足够；不要设成比 3s 更小的值，
# 否则 systemd 会先 SIGKILL，在途的 SQLite 写入可能被截断。
TimeoutStopSec=15
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict

[Install]
WantedBy=multi-user.target
```

> `ProtectSystem=strict` 下必须显式 `ReadWritePaths`，否则配置保存与自动密钥生成会失败。

### 3.2.1 健康检查（liveness / readiness）

```bash
curl -fsS http://127.0.0.1:9100/healthz            # liveness
curl -fsS http://127.0.0.1:9100/healthz?ready=1    # readiness
```

两者**刻意不同**，不要混用：

| 端点 | 群组库降级时 | 为什么 |
|---|---|---|
| `/healthz` | 200 + `group_storage:"degraded"` | 进程仍在正常服务信令。返回 5xx 会让 k8s 反复重启一个"其实还能干活"的实例，而重启治不好坏掉的库文件，只会让内存里的群组数据也消失 |
| `/healthz?ready=1` | **503** | "不该让新请求进来"的正确表达，把实例摘出流量 |

`group_storage` 的三个取值：

| 值 | 含义 | 要做什么 |
|---|---|---|
| `ok` | 磁盘库正常 | 无 |
| `degraded` | 磁盘库打不开，跑在内存库 | **群组重启即丢、准入临时 fail-open**。查 `groups.db` 的权限/损坏/磁盘满，修好后重启 |
| `unused` | 群组功能未启用（无存储实例） | 无 |

k8s 配置示例：

```yaml
livenessProbe:
  httpGet: { path: /healthz, port: 9100 }
readinessProbe:
  httpGet: { path: /healthz?ready=1, port: 9100 }
```

### 3.3 反向代理（可选，为管理台加 TLS）

管理台与 tracker **原生支持 HTTPS**（见 5.x「TLS / HTTPS」）。若选择由反代终止 TLS：

```nginx
server {
    listen 443 ssl;
    server_name p2p.example.com;
    ssl_certificate     /etc/ssl/p2p.crt;
    ssl_certificate_key /etc/ssl/p2p.key;

    location / {
        proxy_pass http://127.0.0.1:9100;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;   # 注意：限流按 RemoteAddr 统计
    }
}
```

> **必须同时配置 `trusted_proxies`**，否则上面那行 `X-Real-IP` 是白写的：
> `clientIP` 默认只读连接的 `RemoteAddr`，走反代后所有请求的来源 IP 都是反代地址，
> 于是三件事同时退化：
>
> | 退化 | 后果 |
> |---|---|
> | 登录防爆破 | 一个人的连续错误密码会锁死**全部**用户 10 分钟 |
> | 公开端点限流 | 全站共享 60 次/分，第 61 个请求的人被拒 |
> | 验证码配额 | 单 IP 上限 32 → 全站只有 32 个并发建群名额 |
> | 事件日志 `actor_addr` | 全是反代地址，事后无法定位来源 |
>
> 配法（`config.json`，CIDR 或单 IP，多个用逗号分隔在数组里）：
>
> ```json
> { "trusted_proxies": ["127.0.0.1/32", "::1/128", "10.0.0.0/8"] }
> ```
>
> **安全前提**：只有在 `RemoteAddr` 命中本列表时才采信 `X-Forwarded-For`。
> 只写你自己的反代地址，绝不要写 `0.0.0.0/0` —— 那等于让任何人伪造 IP
> 绕过限流与封禁。留空（默认）= 完全不信任该头，行为与旧版一致。
>
> 解析顺序从右往左（跳过命中列表的跳，取第一个非信任地址）：
> 客户端自带的左侧伪造段不会被采信。
> 非法 XFF 段会退回 `RemoteAddr`，不会让一段垃圾字符串独占限流配额。
>
> 管理台「配置」页也可编辑该项（逗号分隔），无需手改 config.json。

客户端需要访问 tracker（默认 `http://<server host>:9100`）。若改走反代，必须显式设置
`Config.TrackerURL` / CLI `-tracker` / DLL 侧对应参数。

---

## 4. 配置建议

### 4.0 哪些配置改完要重启

改配置前先看这张表：**大部分字段保存即生效**，只有启动时读一次的才要重启。

| 类别 | 字段 | 生效方式 |
|---|---|---|
| 保存即生效 | `min_api_version`、`min_ver_msg`、`sig_secure`、`sig_replay`、`sig_replay_min`、`api_secret`、`swarm_group_keys`、`max_devices`、`metrics_*`、`credit_same_ip`、`upload_reset_days`、`memory_cleanup_*`、`event_max`、`admin_password`、`enforce_group_exist`、`group_create_key`、`trusted_proxies` | 保存后下一个请求即按新值处理 |
| 需重启 | `port`、`web_port`、`web_enabled`、`tls_cert`、`tls_key`、`group_db`、`tcp_observe`、`ip2`、`swarm_max_files`、`swarm_max_chunks` | 只在启动路径读一次 |

管理台保存后会直接显示「已生效 / 需重启」两组字段清单（
`/api/config/save` 的 `apply` 字段，见 [05 §3.6](05-api-surface.md)）。

**为什么这条重要**：`min_api_version` 是热生效的。改了它之后客户端**立刻**
开始被拒，不需要等重启；反过来，改 `port` 不重启则完全没变化。
把这两类混为一谈会导致误判——要么白重启，要么以为变更还没生效。

### 4.1 生产基线

```json
{
  "port": 9000,
  "tcp_observe": true,
  "ip2": "",
  "web_enabled": true,
  "web_port": 9100,
  "admin_password": "<自动迁移后的哈希>",
  "event_max": 2000,
  "max_devices": 5000,
  "metrics_enabled": true,
  "metrics_interval_min": 5,
  "metrics_max": 2016,
  "swarm_group_keys": ["<你的群组密钥>"],
  "min_api_version": 1,
  "min_ver_msg": "",,
  "upload_reset_days": 1,
  "credit_same_ip": false,
  "sig_secure": true,
  "sig_replay": true,
  "sig_replay_min": 10,
  "api_secret": "",
  "memory_cleanup_enabled": true,
  "memory_cleanup_hours": 24
}
```

### 4.2 关键字段说明

| 字段 | 建议 | 理由 |
|---|---|---|
| `ip2` | 有第二公网 IP 时填 | 否则客户端 NAT 类型只能得到"受限锥/全锥（无法细分）"，打洞策略判断变粗 |
| `sig_secure` + `sig_replay` | 生产开启 | `sig_replay` 完全有效；`sig_secure` 限于"防盲改"（密钥经 `/api/security` 公开下发） |
| `sig_replay_min` | 10~60 | 时间窗越大，被捕获包的可重放窗口越长；生产不宜用 1440 |
| `swarm_group_keys` | 生产必须非空 | 空 = 开放模式，任何知道 URL 的人都能登记 swarm 与查询提供者 |
| `max_devices` | 按容量规划 | 超限拒绝注册（`server full`） |
| `memory_cleanup_enabled` | 长期运行开启 | 24h 释放可回收内存 |
| `web_enabled` | 保持 true | 关闭后仍会起 tracker-only，但**管理台不可用**（无法改配置/看设备） |

> `admin_password` 与 `api_secret` 是敏感字段；`config.json` 权限 0600，`.gitignore` 已排除。

---

## 5. 容量与内存估算

### 5.1 服务器

| 状态 | 单元成本 | 上限 |
|---|---|---|
| 设备记录 | 约 400B ~ 1KB（含候选列表） | `max_devices`（默认 1000，0=不限） |
| 事件 | `Event` 结构约 300B + 文本 | `event_max`（默认 1000，上限 100000） |
| 指标样本 | 约 100B | `metrics_max`（默认 1440，上限 100000） |
| P2P 样本 | 约 200B | 同 `metrics_max` |
| swarm 文件 | 清单含块哈希：**每块 64 hex ≈ 64B** | 默认上限 `swarm_max_files=5000`、`swarm_max_chunks=100000/清单` |
| 上传统计 | 约 32B/设备 | 50000 条硬上限 |
| 限流桶 | 约 64B | 65536 条 fail-closed |
| 重放 nonce | 约 50B | 65536 条（超限拒收新包） |
| 连接挑战 | 约 200B | TTL 3min + **容量上限 65536 条**（满则回 `server busy`） |
| 连接授权 | 约 200B | TTL 3min + **容量上限 65536 条**（满则拒绝授权） |
| 群组记录 | 约 500B ~ 1KB（名称/备注/两个密码哈希/时间戳） | SQLite，**不占堆**（仅当前访问的少量行入内存） |
| 管理员会话 | 约 200B/条 | SQLite，24h 过期；无硬上限（一个群组的管理员数量实际有限） |
| WS 连接 | 约 30KB/连接（读写缓冲 + 8 帧队列） | 全局 200 / 单 IP 10 ⇒ 最坏约 6MB |

**粗算**：1000 设备 + 1000 事件 + 1440 指标 + 100 个 1GB 文件清单（每文件约 4096 块 × 64B ≈ 256KB）
≈ 25MB 清单 + 约 3MB 其他 ≈ **30MB 量级**。清单是主要内存占比，`chunk_hashes` 随文件大小线性增长。

> 极端场景：5000 个 10GB 文件 → 每文件 40960 块 × 64B ≈ 2.6MB → **13GB**。
> 大文件多实例部署前必须评估，必要时调小 `swarm_max_files` / `swarm_max_chunks`（可配置项，重启生效）。

**磁盘占用**：

| 文件 | 规模 |
|---|---|
| `config.json` | < 2KB |
| `groups.db` + WAL | 空库约 40KB；每群组约 1~2KB；WAL 在写入峰值后自动 checkpoint |
| 日志 | 取决于 `log` 目标（服务器自身不轮转，交由系统/journald 管） |

> 跟旧版的差异：早期版本“服务器零落盘”，现在多了 `groups.db`。
> 但**协议状态依旧全内存**——设备表、事件、指标、swarm 登记重启即清空，这点没变。

### 5.2 客户端

| 项 | 成本 |
|---|---|
| UDP 读写缓冲 | 4MB + 4MB（内核） |
| 每通道接收缓冲 | 4MB（`rudp.RecvBuf`） |
| 每会话基线 | 4 协程 + 控制通道 4MB |
| 文件通道 | +4MB/在途文件 |
| 回调分发队列 | 上限 64 条 × ≤4MB ≈ 最多 256MB（慢消费者背压） |
| 下载任务 | 每任务 4 worker + 输出文件 |

**粗算**：10 个会话全部传输中 ≈ **50~100MB**。通道上限 64 是强约束（`maxConnsPerSession`）。

---

## 6. 监控

### 6.1 管理台页面

| 页面 | 看什么 |
|---|---|
| 设备管理 | 在线/注册数、每设备 NAT/群组/KEY/累计上传/UDP·TCP 地址、最近心跳 |
| 文件共享 | swarm 文件、peer 明细、P2P 上传、块持有率、SHA256 |
| P2P 统计 | UDP/TCP 尝试·成功·失败·超时、会话成功、fallback 成功率、P2P/HTTP 块数、当前活跃资源、分钟级样本 |
| 事件 | 注册/上线/连接/KEY 失败/管理操作；可按类型/状态筛选、展开结构化详情 |
| 监控 | 在线/注册趋势、累计连接、P2P 速率（MB/分）、内存、Go 版本/协程数/工作目录/端口 |
| 配置 | 全部字段编辑 + 保存 + 重启 |

### 6.2 关键指标与判据

| 指标 | 位置 | 健康判据 |
|---|---|---|
| `fallback_success / fallback_attempts` | P2P 统计 | 应接近 1.0；持续偏低说明 TCP 观测或客户端端口有问题 |
| `udp_session_success / udp_attempts` | P2P 统计 | 反映打洞质量；对称 NAT 多的网络天然偏低 |
| `session_failure` | P2P 统计 | 非零且有增长 → 可能是 KEY 错、握手竞态或网络拦截 |
| `http_chunks / (p2p_chunks + http_chunks)` | P2P 统计 | 偏高说明 P2P 拉块效率差（peer 少/离线/限速过严） |
| `mem_mb` + `goroutines` | 监控页 | 长期单调上升 → 查协程泄漏（会话/通道未关闭、punch 未收尾） |
| KEY 失败事件 | 事件页 `keyfail` | 突增 = 有人在爆破或客户端 KEY 配错 |
| 登录锁定事件 | 事件页 `system/locked` | 突增 = 管理台被爆破 |
| tracker 429 比例 | 客户端日志 / 反代访问日志 | 正常应接近 0；持续 429 说明有脚本刷或阈值过紧（写 60/min、读 300/min/IP） |

### 6.2b 健康检查（无鉴权）

```bash
curl -s http://server:9100/healthz
# {"go_version":"go1.23","ok":true,"run_id":"7a8476…","status":"up","uptime_sec":8,"version":"1.2.3"}
```

- **不需 Token**：可直接用于 LB / k8s probe / 外部监控。
- **不泄漏业务数据**：无设备数、KEY、地址、端口、配置。
- **不阻塞**：不取管理台锁、不触发 GC、无磁盘/网络 I/O，可高频轮询。
- 支持 `HEAD`；其他方法返回 405。`Cache-Control: no-store`。
- **tracker-only 模式（`web_enabled:false`）同样可用**。

Kubernetes 示例：

```yaml
livenessProbe:
  httpGet: { path: /healthz, port: 9100 }
  periodSeconds: 10
readinessProbe:
  httpGet: { path: /healthz, port: 9100 }
  periodSeconds: 5
```

> 注意：`/healthz` 只回答"进程还在正常服务 HTTP"。它不检查 UDP 信令端口、
> 磁盘空间或 tracker 可用性——这些需靠业务指标（§6.2）判定。

### 6.2b HTTP 兜底与 SSRF 策略

下载方在任务未给 URL 时，会用 tracker 清单里**其他节点申报**的 `manifest.URL`
作为兜底源。默认禁止该地址指向内网（防 SSRF）。

| 场景 | 配置 |
|---|---|
| 公网部署（默认） | 无需配置。内网地址的兜底源会被拒绝，错误为 `HTTP 兜底源被拒绝（目标是内网/保留地址 …）` |
| 内网部署，HTTP 源在 10.x/192.168.x | `Config.AllowPrivateHTTPFallback = true` |

打开后启动日志会打印：

```
警告: 已允许 swarm HTTP 兜底访问私有/环回地址（manifest.URL 不再受 SSRF 策略保护）
```

> 仅在内网可信时打开。公网节点打开它等于允许任意节点让你的机器去访问你的内网。

### 6.2c 慢请求日志

服务器只记录**慢请求（≥1s）与 5xx**，其余不记录（避免 `/healthz` 高频轮询刷屏）：

```
[服务器] HTTP GET /api/devices -> 200（1.24s, 184320 字节）
[服务器] HTTP GET /swarm/peers -> 500（8ms, 32 字节）
```

- **不含查询串**（`file_key`、token 都在 query 里），只记路径。
- 出现 1s+ 的 `/api/devices`、`/api/swarm/files` 说明设备数或清单数已经让
  O(n) 端点变慢——对应 `docs/07 §5` 的容量评估。
- `instrument` 不改变响应语义（状态码/响应体/响应头原样透传）。

### 6.3 程序化采集

```bash
# 拿到 token
TOKEN=$(curl -s -XPOST http://server:9100/api/login -d '{"password":"…"}' | jq -r .token)

curl -s -H "X-Auth-Token: $TOKEN" http://server:9100/api/overview   | jq .
curl -s -H "X-Auth-Token: $TOKEN" http://server:9100/api/p2p-stats  | jq '.fallback, .p2p'
curl -s -H "X-Auth-Token: $TOKEN" http://server:9100/api/metrics    | jq '.[-1]'
```

### 6.4 客户端侧

`stats`（每会话每通道 RTT/重传/窗口）、`diag`（服务器连通 3 次 RTT、TCP 观测、NAT、候选、打洞建议）、
`downloads`（任务进度与块来源）。偶发问题可用 `P2P_DEBUG_HS=1` / `P2P_DEBUG_STREAM=1` 打开调试日志。

---

## 7. 排障手册

### 7.1 客户端无法注册/上线

| 现象 | 排查 |
|---|---|
| `p2p: register: … 超时` | 服务器 `port` UDP 是否放行；`-server` 地址端口是否正确 |
| `server full` | 到达 `max_devices`；调大或清理设备 |
| `版本过低，最低接入通信协议的版本是:N，当前通信协议版本是:M` | 客户端协议版本 M < 门槛 N。三个入口都可能报：信令注册（UDP，文案客户端原样透传）、swarm 写端点（HTTP 426）、P2P 握手（会话建立失败）。**先确认 M 是不是真的旧**——发的是老版本还是构建漏了 `-X buildinfo.Version`；再决定升级客户端或调低 `min_api_version` |
| `bad register signature` | 客户端与服务器代码版本严重不一致（签名格式变更） |
| `unknown id` | 服务器重启过且客户端未完成重注册；等 60s 或重启客户端 |

### 7.1b `server busy: too many pending …`

| 错误文本 | 含义 | 处置 |
|---|---|---|
| `server busy: too many pending challenges` | 挑战表满 65536 条 | 多为泛洪或异常轮询；gcLoop 每 30s 回收过期条目，通常自愈。持续出现请查来源 IP |
| `server busy: too many pending authorizations` | 授权表满 65536 条 | 同上 |

两张表是 fail-closed 的：满时拒绝而不是无限增长（否则一次泛洪可把服务器内存吃光）。
正常规模下（设备数 ≤ 数千）不会触达；触达即说明有异常流量。

### 7.1c `HTTP 兜底源被拒绝`

| 错误文本 | 含义 | 处置 |
|---|---|---|
| `HTTP 兜底源被拒绝（只允许 http/https…）` | 清单里的 URL scheme 非法 | 恶意/畸形登记，检查该 fileKey 的登记方 |
| `HTTP 兜底源被拒绝（目标是内网/保留地址 …）` | 清单 URL 指向你的内网/环回 | **这是被防护拦下的 SSRF 尝试**，不要为它打开开关；应排查是谁登记了这个清单 |
| `HTTP 兜底源被拒绝（主机名解析到内网/保留地址 …）` | DNS 重绑定尝试 | 同上 |
| `HTTP 兜底源被拒绝（重定向到 …）` | 公网 URL 302 到内网 | 同上 |

如果**你自己**的内网部署确实需要内部 HTTP 源，见 `§6.2b`。

### 7.2 打洞失败

先看报告：`node.Connect` 返回的 `*api.PunchError` / CLI 的失败输出包含
两边 NAT、逐对候选的收发统计、结论。

| 报告结论 | 处置 |
|---|---|
| 双方均为对称 NAT | 无解（设计上不做中继）；换网络或减少 NAT 层数 |
| 一侧对称 + 一侧锥形 | 大概率可通；若失败检查防火墙是否放行该侧出站 UDP |
| 候选全部 `Recv=0` | 出站 UDP 被拦；检查安全组/防火墙/企业代理 |
| 局域网候选通、公网候选全失败 | 公网 UDP 被拦；考虑 `DisableUDPPunch=true` 直接走 TCP |
| TCP 回退也失败 | 检查服务器 TCP 观测端口是否可达；检查客户端本地 TCP 端口是否被占 |

### 7.3 TCP 回退不可用（Linux 常见）

现象：日志 `TCP 回退监听 :<port> 失败: … address already in use`。

原因链：客户端 `tcpObserve` 若**主动**关闭与服务器的 TCP 连接，本地端口（= UDP 端口）进入
60s `TIME_WAIT`；Linux 的 `SO_REUSEADDR` 越不过对端未设 REUSEADDR 的 `TIME_WAIT` socket。

现状：已改为等服务器先发 FIN（**被动关闭**，本端不留 `TIME_WAIT`）。
若仍出现，排查是否有同机其他进程监听同号 TCP 端口：

```bash
# 仅 Linux（Windows 上不可用）
ss -tanp | grep ':<port> '
cat /proc/net/tcp | grep -i $(printf '%04X' <port>)
```

`tcpunch.dumpPortHolders` 提供了同类诊断（仅 Linux 有效，排障时可用）。

Windows 上查看端口占用用 PowerShell（`ss`/`/proc` 都不存在）：

```powershell
Get-NetTCPConnection -LocalPort <port> | Select-Object LocalAddress,LocalPort,State,OwningProcess
```

### 7.4 会话反复断开

| 现象 | 原因 |
|---|---|
| `ErrTimeout`（15s 无包） | 路径中断/被中间设备丢弃；UDP 常见于 NAT 映射超时；TCP 模式放宽到 45s |
| `ErrKicked` | 对端主动关闭（Close/DisconnectPeer/进程退出）；**不影响自动重连** |
| `对端无响应超时` 且刚建连 | 握手后对端进程已挂或防火墙丢包 |
| 通道被判死 | 单包重传超 12 次，或接收方停滞越过 `RecvBuf+64KB`，或流模式 30s 无进展 |

### 7.5 swarm 下载问题

| 现象 | 排查 |
|---|---|
| 一直 `HTTP 块` 增长、`P2P 块` 为 0 | tracker 无提供者（管理台文件共享页看 peer 数）；或群组密钥不一致 |
| `服务器无 SHA256=… 的共享，且未提供 HTTP 兜底源` | 没有清单也没给 URL；补 `url` 参数 |
| `manifest conflict` | 同 fileKey 但 url/size/chunk_size/sha256/hashes 不一致；先清空该登记 |
| `swarm registry full` | 到达 5000 文件上限；管理台清空无用登记 |
| 下载卡住 2 分钟后失败 | 单块无进展预算耗尽（死源）；检查 peer 是否离线/限速过严 |
| 中断后重新下载不是从 0 开始 | **这是预期行为**：已支持断点续传（`.p2ppart` + meta）。想强制重下请删除 `<output>.p2ppart*` |
| `swarm: 同一输出路径已有下载在途` | 同一 OutputPath 已有任务在跑（或上次进程未正常退出）。等其结束或换输出路径 |
| `对端拒绝提供该块（未共享或无权访问）` | ① 做种方未共享该 fileKey；② **跨群组**：请求方会话群组与共享登记的群组不一致；③ 做种方读盘失败 |
| 做种方日志出现 `swarm 拒绝越权取块` | 有节点尝试用不同群组/设备会话拉取该共享——群组隔离生效。检查是否配置错误 |
| 文件哈希不符 | 提供者提供坏数据 → 已自动拉黑（3 次/10min）；若仍持续，清空该文件登记重新做种 |

### 7.5b 文件接收被拒绝

| 错误文本 | 原因 | 处置 |
|---|---|---|
| `文件超过接收上限（N > M 字节）` | 对端声明大小超过 `Config.MaxRecvFileSize` | 调大上限或让发送方分卷 |
| `磁盘空间不足：需要约 N MB，可用 M MB` | 接收目录所在卷剩余空间不足（已扣除断点） | 清理磁盘或改 `DownloadDir` |
| `文件被接收方拒绝` | 宿主 `OnFileRequest` 钩子返回 false（或 30s 未响应） | 检查宿主确认逻辑 |
| `download dir not configured` | `Config.DownloadDir` 为空 | 设置接收目录 |

> 磁盘检查在未知平台会**跳过**（这是加固而非功能前提），此时只剩上限保护。

### 7.6 管理台问题

| 现象 | 处理 |
|---|---|
| 401 | Token 过期（24h）或服务器重启过；重新登录 |
| 429（登录） | 同 IP 5 次失败锁定 10 分钟；重启服务器或等待 |
| 429（`/api/group`、`/api/security`） | 公开端点 60 次/分/IP 限流；确认没有客户端异常轮询 |
| 页面改动不生效 | 前端 `go:embed`，必须重新构建 `p2pserver` |
| `web_port` 绑定失败 | 端口被占；改 `web_port`。注意 tracker 也在此端口 |

### 7.7 事件环被刷屏

`event_max` 满后按环形覆盖（O(1)）。异常大量注册/登录会挤掉真实事件。
入口限流（注册 60/min、登录/连接 120/min、探测 300/min，按 IP）是第一道防线；
若某 IP 持续刷，考虑在防火墙上封禁。

---

## 8. 备份与恢复

| 对象 | 策略 |
|---|---|
| `config.json` | **必备**（含密码哈希与 `api_secret`）。建议纳入配置管理 |
| `groups.db`（+`-wal`/`-shm`） | **必备**（群组实体 + 群组/系统管理员会话）。先停服再拷，或三个文件一起拷；未备份则升级/迁移后群组与管理员登录态全部丢失 |
| 设备/事件/指标/swarm | 全内存，重启即清空；客户端 60s 内自动重注册恢复，swarm 共享由客户端 `reannounceAll`（10 分钟内）恢复 |
| 客户端身份 | 一次性（除非用 `DeviceKey`）。需要稳定身份就必须使用 `DeviceKey` |
| 客户端文件 | `.p2ppart` + `.p2ppart.meta` 支撑续传；**不要手工删除** `.meta`，否则续传会从 0 开始或校验失败 |

**恢复后的不同步代价**：

| 恢复情形 | 后果 |
|---|---|
| 只有 `config.json` | 群组全部丢失；已入群客户端被 `enforce_group_exist` 拒绝；需重建群组或临时设为 `false` |
| 只有 `groups.db` | 配置回默认（密码 `admin123`、端口 9000）——**安全风险** |
| 两者不同步 | 群组库中可能有已禁用的群组仍被白名单放行（见 [10-upgrade-migration.md](10-upgrade-migration.md)） |

**库形态版本**：`groups.db` 里有 `schema_version` 表，记录数据库结构代数。
排障时可以先看一眼，避免"以为库是新的/旧的"这类误判：

```bash
sqlite3 groups.db 'SELECT version FROM schema_version'
```

程序启动时会把这张表纠正为**当前形态**（不只是首次建库时写一次）。
如果库的版本**高于**程序支持的版本（用旧二进制回滚部署时会发生），
启动日志会报 `库形态版本 N 高于程序支持的 M（是否回滚了旧版本？）`
并降级到内存库——不阻断启动，但群组数据不持久，需要升级回新版本。

---

## 9. 升级流程

1. 备份 `config.json` **与 `groups.db`（含 `-wal`/`-shm`）**。
2. 替换 `p2pserver` 二进制 → 重启。
3. 验证：`./p2pserver -version` 为新版本、`curl /healthz` 返回 `ok:true`、
   `/api/overview` 可访问、设备重新上线（60s 内）、P2P 统计有样本、管理台能登录。
4. 检查日志中的群组迁移与准入安全网输出（首升级时会出现「迁移 N 个存量群组」）：

   ```bash
   grep -E '迁移|群组|admission' p2p-server.log
   ```

5. 升级客户端。**先服务器后客户端**：`min_api_version` 只能在新客户端铺开后提高。
   初始发布为 `0`（不拒绝任何版本）；提高它是运营决策，不是默认行为。
6. 若涉及协议变更（见 [03-protocol.md §15](03-protocol.md#15-协议版本与兼容策略)），
   新旧客户端不能长期共存于同一 `min_api_version` 门槛下——需一次性切换并接受旧客户端被拒。

---

## 10. 安全加固清单

- [ ] `admin_password` 已改（默认 `admin123`）
- [ ] `config.json` 权限 0600，未入库
- [ ] `groups.db` 权限 0600，未入库；已纳入备份
- [ ] `tls_cert` + `tls_key` 同时配置（或前置反代终止 TLS）
- [ ] `group_create_key` 已设（公网部署，防群组名抢注）
- [ ] `enforce_group_exist` 保持 `true`（不要为了兼容旧行为关掉）
- [ ] `swarm_group_keys` 非空（关闭开放模式）
- [ ] `sig_replay=true`，`sig_replay_min` 取 10~60
- [ ] `min_api_version` 随客户端版本推进
- [ ] `max_devices` 与 `event_max` 按容量设置
- [ ] `swarm_max_files` / `swarm_max_chunks` 按部署规模设置（默认 5000 文件 / 100000 块）
- [ ] 管理台不暴露在公网，或前置 TLS 反代 + IP 白名单
- [ ] 防火墙仅放行 `port`(UDP)、`port+1`(UDP)、`port`(TCP)、`web_port`(TCP)
- [ ] 客户端 Windows 防火墙已允许（否则无法被连入）

### 群组数据库（SQLite）

群组与群组管理员凭据存放在 SQLite（`group_db`，默认 `config.json` 同目录的 `groups.db`）。

| 项 | 说明 |
|---|---|
| 驱动 | `modernc.org/sqlite`（纯 Go），保持 `CGO_ENABLED=0` 交叉编译 |
| 文件 | `groups.db` + `-wal` / `-shm`（WAL 模式）。**备份要连同这三个文件**，或先停服 |
| 惰性创建 | 首次访问群组功能时才创建；不使用群组功能不会产生该文件 |
| 生命周期 | **关服只关句柄，不删库**。库文件是长期运营数据，删除只能由人手动执行 |
| 降级 | 打不开时降级为内存模式并告警：群组管理可用但**重启即丢失**，信令不受影响 |
| 权限 | 文件 0600；只存密码哈希，永不含明文 |
| 建议 | `group_db` 配**绝对路径**：相对路径基于进程工作目录（systemd 下可能是 `/`），升级/重启时可能落到另一个目录 |

**`enforce_group_exist`（默认 `true`）是一处行为变更**：升级后未登记的群组名会被拒绝加入。
存量部署若依赖"任意群组名都能用"，需显式设为 `false`，或用系统管理员身份补建群组。
`swarm_group_keys` 白名单中的群组视为已登记，无需在数据库中创建。

### 准入判定的四层层级（顺序不能调换）

`groupAllowed()` 按以下顺序短路：

| 序 | 条件 | 结果 | 语义 |
|---|---|---|---|
| 1 | `enforce_group_exist = false` | 放行 | 开关关闭 = 回到旧行为 |
| 2 | 群组库故障降级（`gs==nil` 或 `gs.Memory()`） | **放行** | fail-open：存储故障不阻断信令 |
| 3 | SQLite 中**已登记且未禁用** | 放行 | 正常路径 |
| 3' | SQLite 中**已禁用** | **拒绝** | 管理员按下的禁用优先于任何静态配置 |
| 4 | 库中查不到，但在 `swarm_group_keys` 白名单中 | 放行 | 白名单语义 = 允许**未登记**的群组名 |
| — | 以上都不命中 | 拒绝 | |

> **两条不能弄反的约束**：
>
> 1. **第 2 条靠 `gs.Memory()` 触发**（磁盘库打不开的降级），不是 `gs == nil`。
>    `groupstore.Open` 在失败时总是降级到内存库、不返回 nil，所以旧写法实际上
>    是 fail-**closed**，与文档相反。`group_db: ":memory:"` 是**有意**配置，
>    不算故障、仍按库内容正常判定。
> 2. **第 3' 必须早于第 4**。旧实现先查白名单、命中即 return true，
>    导致“在白名单里且已被禁用”的群组仍能加入——管理台的“禁用”按钮对它无效。

**故障可见性**（不能只写日志）：

| 出口 | 内容 |
|---|---|
| `GET /api/group/exists` | `allow_reason`（`registered`/`whitelist`/`open_mode`/`storage_degraded`/`disabled`/`not_registered`）+ `storage_degraded` |
| `GET /api/admin/groups` | `memory_mode: true` |
| 管理台「群组」页 | 顶部脉色横幅 |

### TLS / HTTPS

同时配置 `tls_cert` 与 `tls_key` 即启用 HTTPS，**管理台与 tracker 同时生效**
（两者都走 `pkg/server/tls.go` 的 `serveHTTP`，不存在"只加密管理台"的半吊子状态）。

| 配置 | 结果 |
|---|---|
| 两项都填 | HTTPS（TLS ≥1.2，自动协商 h2） |
| 两项都空 | HTTP |
| **只填一项** | **启动报错**——静默降级为 HTTP 会让运维误以为流量已加密 |
| 证书路径不可读 / 内容损坏 | 启动报错（在 Listen 之前校验，不会先占端口） |

启用后客户端与浏览器都需要改用 `https://`；前端 WebSocket 通过
`location.protocol` 自动选择 `wss:`，无需额外配置。

若由反代（nginx/Caddy）终止 TLS，保持两项为空，由反代负责加密。

### 群组创建准入

群组名是**全局命名空间、先到先得**。默认 `group_create_key` 为空表示任何人可创建，
这适合自建/内网部署；公网部署建议设置该密钥并只分发给可信的作者，
否则任何人都能抢先注册 `myapp` 这类通用名并持有其管理权。

创建后的群组由「管理密码 + 安全密码」保护：

| 密码 | 用途 | 能否登录 |
|---|---|---|
| 管理密码 | 登录群组后台（`POST /api/group/login`） | ✅ |
| 安全密码 | 仅用于重置管理密码（`POST /api/group/recover`） | ❌ |

两者都只在创建时以明文返回一次，服务器只存 HMAC-SHA256 哈希。丢失管理密码时用安全密码
自助重置（`/api/group/recover`，重置后该群组全部会话立即失效）；两者都丢失只能由
系统管理员强制重置。安全密码可通过 `/api/group/security` 修改（需旧值）。

---

## 11. 真机验证（发布前必做）

`docs/06` 的构建产物分两类：纯 Go 二进制（本机可完整验证）与 **c-shared 共享库
（`.dll` / `.so` / `.dylib`）**。后者有一批问题**在本机（Windows）不可能发现**：

| 问题 | 为什么本机测不出 |
|---|---|
| `.so` 能否 `dlopen`、`NEEDED` 能否解析 | MinGW 编不出 ELF |
| 交叉编译链路的工具链误判 | 本机 gcc 天生是 mingw，`-dumpmachine` 永远命中 |
| musl 产物的加载环境 | 无 musl 宿主 |

实际发生过的事故：`build-all.sh` 在 Linux 上拿原生 `x86_64-linux-gnu-gcc`
去编 `GOOS=windows`，在 `#include <windows.h>` 处失败并因 `set -e` 退出，
**导致新增的运行时加载核对从未执行过**。

发布 `.so`/`.dll`/`.dylib` 前，按
[12-real-machine-verification.md §4 的清单](12-real-machine-verification.md) 在真机上跑一遍。
远程 Linux 通过 instabox MCP 操作，配置与坑见同文档 §2。
