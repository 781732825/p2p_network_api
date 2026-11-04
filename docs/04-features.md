# 04 · 功能清单与变更台账

> **本文件是"功能变更必须同步"的落点。**
> BUG 修复（行为不变、仅纠正错误）**不需要**更新本文件；任何**新增功能 / 行为调整 / 参数语义变化 / 功能下线**
> 都必须更新下表的对应行，并在 [09-doc-maintenance.md](09-doc-maintenance.md) 检查清单里逐条确认。

状态图例：`✅ 已实现` · `🧪 已实现+测试` · `⏸ 延后` · `🚫 非目标`

---

## 1. 功能总表

| ID | 功能 | 状态 | 用户入口 | 实现位置 | 测试 |
|---|---|---|---|---|---|
| F-01 | 设备身份：ID+KEY 发号 | 🧪 | `StartNode` / CLI 启动打印 | `pkg/server/deriveID` `pkg/api.StartNode` | `api/identity_test.go` |
| F-02 | 设备标识派生身份（DeviceKey） | 🧪 | `Config.DeviceKey` / `p2p_node_start_id` | `api/helpers.go deriveDeviceIdentity` | `api/swarm_e2e_test.go:TestDeviceIdentityStable` |
| F-03 | 在线更换 KEY（RotateKey） | 🧪 | `Node.RotateKey` / `p2p_rotate_key` / CLI `rotatekey` | `pkg/api/api.go:415` | `api/e2e_test.go:TestE2ERotateKey` |
| F-04 | 注册 Ed25519 签名（强制） | 🧪 | 自动 | `secure.RegisterSig` + `server.onRegister` | `server/register_sig_test.go` |
| F-05 | 协议版本门槛（四类入口） | ✅ | 信令注册、P2P 握手（双向）、swarm 写端点、`/healthz`+`/api/security` 报告版本 | `wire.ProtocolVersion`、`server.protoGuard`、`session.protoOK` | `server/proto_test.go`、`session/proto_test.go` |
| F-105 | 客户端反向版本校验 | ✅ | `api.MinServerProto` / `-min-server-proto`：服务器或对端协议过低时明确报错 | `api.refreshSecurity`、`session.Params.MinProtoVersion` | `session/proto_test.go` |
| F-06 | 上线/心跳签名与地址可信迁移 | 🧪 | 自动（10s 心跳） | `server.onLogin` / `onHeartbeat` | `server/hardening_test.go` |
| F-07 | 重注册自愈（服务器重启恢复身份） | 🧪 | 自动（60s） | `api.reconnectLoop` / `relogin` | `api/e2e_test.go` |
| F-08 | NAT 类型检测（7 值决策树） | 🧪 | CLI 启动打印 / `node.NATType()` / `diag` | `natdisco.DetectNAT` | `natdisco/nat_test.go` |
| F-09 | UDP 打洞（多候选并发、challenge 派生密钥） | 🧪 | `node.Connect` | `natdisco.Puncher` | `natdisco/natdisco_test.go`、`api/e2e_test.go` |
| F-10 | 打洞失败诊断报告 | 🧪 | `*api.PunchError` / `PunchError.Report.String()` | `natdisco.Report` / `tcpunch.Report` | `api/e2e_test.go:TestE2ENegative` |
| F-11 | TCP 直连回退（节点级共享监听） | 🧪 | 自动 | `api.connect` 阶段二 / `ensureTCPPunchListener` | `api/e2e_test.go:TestE2ETCPFallback` |
| F-12 | 加密握手 X25519 + KEY-HMAC 认证 | 🧪 | 自动 | `session.Initiate/Respond` + `secure` | `session/hardening_test.go` |
| F-13 | 会话逐包加密 + 防重放 | 🧪 | 自动 | `secure.Cipher`（窗口 4096） | `secure/cipher_test.go` |
| F-14 | 可靠 UDP（ACK/SACK/重传/窗口/拥塞） | 🧪 | 自动 | `pkg/rudp` | `rudp/*_test.go`（含丢包 20/40%、fuzz、bench） |
| F-15 | 多通道（控制 + 文件独立） | 🧪 | 自动 | `session.getConn/allocChannel` | `session/stream_test.go` |
| F-16 | 消息两级确认（传输级 / 应用级） | 🧪 | `SendMessage` / `SendMessageWithAck` / `ack` 命令 | `session/control.go` | `api/e2e_test.go` |
| F-17 | 群发消息 | 🧪 | `BroadcastMessage` / `p2p_broadcast_message` / CLI `broadcast` | `api.go:472`（有界并发 8） | `api/e2e_test.go:TestE2EBroadcastMessage` |
| F-18 | 主动断开会话（对端/全部） | 🧪 | `DisconnectPeer` / `DisconnectAll` / CLI `disconnect*` | `api.go:527` / `:547` | `api/e2e_test.go:TestE2EDisconnectStopsReconnect` |
| F-19 | 断线自动重连 + 文件续传 | 🧪 | `Config.AutoReconnect` / CLI `-auto-reconnect` | `api.watchLink` | `api/e2e_test.go:TestE2EAutoReconnect` |
| F-20 | 大文件传输（流式/进度/SHA-256） | 🧪 | `SendFile` / CLI `sendfile` | `session/file.go` | `api/e2e_test.go:TestE2EFileTransfer` |
| F-21 | 断点续传（`.p2ppart` + meta） | 🧪 | 自动（重连续传） | `session/file.go` | `api/e2e_test.go:TestE2EResume` |
| F-22 | 接收前确认钩子（拒绝文件） | 🧪 | `OnFileRequest` | `session/callbacks.go:79` | `api/e2e_test.go:TestE2EFileReject` |
| F-23 | 重名自动改名 + 文件名净化 | 🧪 | 自动 | `session.availablePath/sanitizeName` | `api/e2e_test.go:TestE2EFileNameCollision` |
| F-24 | 节点级上下行限速 | 🧪 | `SetUploadLimit/SetDownloadLimit` / `p2p_set_*_limit` | `swarm.Limits` | `api/ratelimit_test.go`、`api/limiter_isolation_test.go` |
| F-25 | swarm P2P 加速下载 | 🧪 | `DownloadFile` / `p2p_download_file(_sha)` / CLI `download` | `pkg/swarm` + `api/swarm.go` | `api/swarm_e2e_test.go`、`swarm/download_test.go` |
| F-26 | 做种共享（手动/自动） | 🧪 | `ShareFile` / `p2p_share_file` / CLI `share`；下载完成自动做种。**群组密钥必填** | `api/swarm.go` `ShareFile`/`registerShare` | `api/swarm_e2e_test.go`、`api/swarm_emptygroup_test.go` |
| F-27 | HTTP 兜底由下载方执行 | 🧪 | 自动（优先任务 URL，否则清单 URL） | `swarm/downloadWithManifest`、`SwarmDownloader` | `swarm/manifest_url_test.go` |
| F-28 | 慢/坏 peer 剔除与拉黑 | 🧪 | 自动 | `swarm.peerScheduler`、`api.swarm_peer.go` | `swarm/download_test.go`、`api/swarm_peer_test.go` |
| F-29 | 上传贡献记账（credit + 清零周期） | 🧪 | 自动；管理台展示 | `server.swarmRegistry.creditUploadTo`、`upload.go` 周期 | `api/credit_e2e_test.go`、`server/swarm_credit_test.go` |
| F-30 | 群组密钥与群组归属申报 | 🧪 | `SetSwarmGroupKeys/AppendSwarmGroupKey` / `p2p_set_swarm_keys` | `api/swarm_peer.go:297`、`server.swarmPresence` | `api/presence_test.go` |
| F-31 | 群组查询（成员 + 共享文件清单） | 🧪 | `GET /api/group`、`node.GroupMembers` | `server.apiGroup` | `api/presence_test.go:TestGroupMembersAPI`、`api/group_files_test.go` |
| F-32 | 信令防篡改（HMAC 信封） | 🧪 | `sig_secure` | `wire.SealSign/OpenSign` | `api/security_test.go` |
| F-33 | 信令防重放（时间窗+nonce） | 🧪 | `sig_replay` / `sig_replay_min` | `server.replayOK` | `server/replay_test.go` |
| F-34 | 安全参数自动协商（无感） | 🧪 | 自动（启动 GET `/api/security` + `SEC:` 应答兜底） | `api.refreshSecurity`、`signaling.applyServerSecurity` | `api/security_test.go` |
| F-35 | Web 管理台（系统 + 群组两套角色） | 🧪 | `http://host:web_port`（可启 HTTPS） | `pkg/server/web.go` + `webgroup.go` + `webadmin.go` + `ws.go`；前端源码 `web/`，产物 `pkg/server/web/dist/`（go:embed） | `server/caps_test.go`、`webauth_test.go`、`webgroup_test.go`、`ws_test.go` |
| F-36 | 管理台登录防爆破 | 🧪 | 自动（5 次/10min 锁 IP） | `web.loginGuard` | `server/webauth_test.go` |
| F-37 | 事件历史（环形） | 🧪 | `GET /api/events`、管理台事件页 | `server/events.go` | `server/events_test.go` |
| F-38 | 指标采样与图表 | 🧪 | `GET /api/metrics`、管理台监控页 | `server/metrics.go` + `metricsLoop` | `server/metrics_test.go` |
| F-39 | P2P 统计（连接成功率/流量/块来源） | 🧪 | 管理台「P2P 统计」页（`/admin/p2p`）：四阶段成功率 + 块来源饼图；API `GET /api/p2p-stats` | `server/p2pstats.go` + `onConnectReport` | `server/p2pstats_test.go` |
| F-40 | 连接结果上报（客户端签名） | 🧪 | 自动 | `api.reportConnect`、`server.onConnectReport` | `server/register_sig_test.go`、`server/p2pstats_test.go` |
| F-41 | 配置编辑与按新配置重启 | 🧪 | `GET/POST /api/config*`、`POST /api/restart`、管理台配置页 | `server.Run` 重启循环、`web.apiConfigSave` | `server/caps_test.go` |
| F-42 | 定时清理内存 | 🧪 | 配置 `memory_cleanup_enabled/hours`（自动）+ 管理台「配置」页「立即清理内存」按钮 | `server.cleanupMemory` | `server/cleanup_test.go` |
| F-43 | 设备管理（下线/封禁/解封/删除） | 🧪 | 管理台设备页 | `web.apiDeviceKick/Unban/Delete` | `server/hardening_test.go` |
| F-44 | swarm 文件管理（删除/清空） | 🧪 | 管理台「共享文件」页：单文件删除 + 清空全部（二次确认） | `web.apiSwarmDelete/Clear` | `server/swarm_test.go` |
| F-45 | 会话统计与自检 | 🧪 | `node.Stats()/StatsString()/Diagnose()` / `p2p_get_stats` / `p2p_diagnose` / CLI `stats` `diag` | `api/stats.go`、`session/stats.go` | 手动/示例 |
| F-46 | C ABI 动态库（33 导出） | 🧪 | `p2p.dll` / `libp2p.so` / `.dylib` | `cgo/` | `scripts/check-abi.py` |
| F-47 | DLL 事件两种消费方式（轮询/回调） | 🧪 | `p2p_poll_event` / `p2p_set_callbacks` | `cgo/cgo.go` | examples |
| F-48 | 弱网模拟 | 🧪 | `Config.LossOut/LossIn/Delay`、CLI `-loss-*/-delay` | `pkg/lossy` | `lossy/lossy_test.go` |
| F-49 | 严格解析与 fuzz | 🧪 | 内部 | `wire/rudp/signaling` 的 `*Strict` | `*/fuzz_test.go`、`strict_test.go` |
| F-50 | 全平台构建与发布 | 🧪 | `scripts/build-all.sh`、`v*` 标签 | `.github/workflows/test.yml` | CI |
| F-51 | tracker-only 模式（Web 关闭仍可用下载） | 🧪 | `web_enabled:false` | `server.startTrackerOnly` | `server/caps_test.go` |
| F-52 | 多 Node 同进程限速隔离 | 🧪 | `api.StartNode` × N | `Node.limits`（节点私有） | `api/limiter_isolation_test.go` |
| F-53 | 群组成员查询（DLL） | 🧪 | `p2p_group_members` | `api.GroupMembers` | `api/presence_test.go` |
| F-54 | 文件重名与同名并发接收互斥 | 🧪 | 自动 | `session.partialBusy` | `api/e2e_test.go` |
| F-55 | 客户端诊断环境变量 | ✅ | `P2P_DEBUG_HS` / `P2P_DEBUG_STREAM` | `session/debug.go`、`endpoint/debug.go` | — |
| F-56 | MTU 探测 | ❌ | **已移除**：原 `ProbeMTU` 是无调用者的硬编码桩（恒返回 1200），保留只会误导出虚假能力 | — | — |
| F-57 | Android（gomobile） | ⏸ | — | — | — |
| F-58 | 服务器集群 / 信令 TLS / 中继 | 🚫 | — | — | — |
| F-59 | 群组隔离（跨群组取块拒绝） | 🧪 | 自动 | `api.serveSwarmChunkAuth` + `session.Params.Group` | `api/swarm_isolation_test.go` |
| F-60 | swarm 下载断点续传（`.p2ppart` + meta） | 🧪 | 自动 | `swarm/prepfile`（`preparePartFile`/`finishPart`） | `swarm/partfile_test.go` |
| F-61 | 文件接收大小上限 + 磁盘空间预检 | 🧪 | `Config.MaxRecvFileSize` | `session/file.go` + `diskfree_{windows,unix,other}.go` | `session/filelimit_test.go` |
| F-62 | 健康检查端点 `/healthz` | 🧪 | `GET /healthz`（无鉴权） | `server/healthz.go` | `server/healthz_test.go` |
| F-63 | 构建版本信息（`-version` / /healthz） | 🧪 | `p2pserver -version`、`p2pnode -version` | `pkg/buildinfo` | 手动/CI |
| F-64 | `p2pnode` 非交互 `-exec` 模式 | 🧪 | `-exec "cmd; cmd"` + `wait`；`download` 在此模式下**阻塞到完成** | `cmd/p2pnode/main.go makeCommandSource` | 手动端到端（实测内容哈希一致） |
| F-65 | tracker 端点独立限流 | 🧪 | 自动（写 60/min、读 300/min，按 IP） | `server.trackerLimit` | `server/tracker_limit_test.go` |
| F-66 | 连接挑战/授权表容量上限 | 🧪 | 自动（65536 条，满则回 `server busy`） | `server/server.go` `maxChallenges`/`maxConnectAuths` | `server/state_capacity_test.go` |
| F-67 | HTTP 请求耗时观测（慢请求 + 5xx） | 🧪 | 自动（写服务器日志） | `server/instrument.go` | `server/instrument_test.go` |
| F-68 | HTTP 兜底 SSRF 防护 | 🧪 | 自动（默认禁内网；`Config.AllowPrivateHTTPFallback` 可放开） | `swarm/urlguard.go` `safeDo` | `swarm/urlguard_test.go` |
| F-69 | 清单 URL 三层校验 + 不可篡改 | 🧪 | 自动 | `server.validateManifestURL`、`api.validateShareURL`、`registerManifestErr` | `server/state_capacity_test.go`、`server/hardening_test.go` |
| F-70 | HTTP 兜底失败退避（全 worker 共享） | 🧪 | 自动 | `swarm/download.go` `httpFallbackAllowed` | `swarm/httpgate_test.go` |
| F-71 | 群组会话边界隔离（只能传块，不能发消息/传文件） | 🧪 | 自动 | `session/control.go`、`session/file.go`、`api.Sessions` | `session/group_isolation_test.go`、`api/swarm_session_isolation_test.go` |
| F-72 | P2P 拉块阻塞获取（源忙时等待而非降级 HTTP） | 🧪 | 自动 | `swarm/download.go` `peerScheduler.acquire` | `api/swarm_update_scenario_test.go` |
| F-73 | 服务器原生 TLS（HTTPS/WSS） | ✅ | `tls_cert` 与 `tls_key` 同时配置即启用；只配一项拒绝启动 | `pkg/server/tls.go` | `tls_test.go` |
| F-74 | 群组管理员后台（密码登录） | ✅ | `/api/group/login` 签发 `group:<name>` 作用域；管理/安全双密码 | `pkg/server/webgroup.go` | `webgroup_test.go` |
| F-75 | 安全密码自助恢复 | ✅ | 登录页「忘记管理密码？」折叠区 → `/api/group/recover` 重置并吊销该群组全部会话 | `webgroup.go` `apiGroupRecover` + `views/LoginView.vue` | `TestRecoverAdminPassword` |
| F-76 | 系统管理员群组管理 | ✅ | 全群组列表/禁用/启用/删除/强制重置/改备注 | `pkg/server/webadmin.go` | `TestAdmin*` |
| F-77 | 群组准入控制 | ✅ | `enforce_group_exist`：未登记群组拒绝加入；含迁移安全网 | `groupAllowed` + `migrate.go` | `migrate_test.go` |
| F-78 | 存量群组自动迁移 | ✅ | `swarm_group_keys` 启动时导入 SQLite，幂等且不覆盖既有凭据 | `migrate.go` `migrateLegacyGroups` | `TestMigrateLegacyGroups` |
| F-79 | WebSocket 实时推送 | 🧪 | `/ws/admin` 与 `/ws/group`，一次性票据，轮询降级。**已接入**：admin 总览（total/online 定点更新）与群组概览（overview/nodes/files 全量替换） | `pkg/server/ws.go` + `lib/ws.ts` + `lib/usePolling.ts` | `ws_test.go`、`TestWSGroupSnapshotFieldTypesMatchHTTP` |
| F-80 | Vue 3 管理台前端 | ✅ | Vite+TS+Tailwind+ECharts 按需；三套界面+移动端断点 | `web/` | `spa_test.go`（SPA 回退） |
| F-81 | 会话登出（系统 + 群组） | ✅ | `POST /api/logout`、`POST /api/group/logout`；前端退出必须先调服务端 | `web.go` `apiLogout` | `TestLogout*` |
| F-82 | 群组统计字段语义修正 | ✅ | `files_bytes`(字节) / `files_chunks`(块数)；`groupFilesOf` 改返回结构体，WS 与 HTTP 字段同名 | `webgroup.go` `groupStats` | `TestGroupOverviewStorageIsBytes`、`TestWSGroupSnapshotFieldParity` |
| F-83 | 管理台事件日志页 | ✅ | 按类型过滤 + 关键词搜索 + 分页 | `web/src/views/admin/EventsView.vue` | `npm run build` |
| F-84 | 管理台性能指标页 | ✅ | 在线/注册/协程、P2P 流量、堆内存三张图；时间范围切换 | `web/src/views/admin/MetricsView.vue` | `npm run build` |
| F-85 | CLI 群组管理子命令 | ✅ | `group login/files/delete`，每次调用重新登录不落盘凭据 | `cmd/p2pnode/main.go` | 实测（错误密码 401） |
| F-86 | `TrackerBase()` / `SetTrackerURL()` | ✅ | 供集成方指定 web 端口（协议 v1 注册响应不含该字段） | `pkg/api/api.go` | `TestTrackerBaseOverride` |
| F-88 | 管理台自建群组（双密码 + 验证码） | ✅ | 管理台「群组 → ＋新建群组」：群组名/备注/管理密码/安全密码/确认/创建密钥/验证码。可不传密码改由服务器生成 | `webgroup.go` `apiGroupCreate` + `groupstore.CreateEx` + `captcha.go` + `views/admin/GroupsView.vue` | `TestGroupCreateWithChosenPasswords` 等 8 个 |
| F-89 | 公开创建的人机校验（算术验证码） | ✅ | `GET /api/group/captcha` → `{challenge, question, expires_in}`；一次性、绑 IP、3 分钟过期、单 IP 并发 32 | `server/captcha.go` | `captcha_test.go`（8 个） |
| F-90 | 准入原因码（`allow_reason`） | ✅ | `/api/group/exists` 返回 `registered`/`whitelist`/`open_mode`/`storage_degraded`/`disabled`/`not_registered`/`query_error` | `webgroup.go` `apiGroupExists` | `TestGroupExistsAllowReason` |
| F-91 | 群组登录/恢复防爆破 | ✅ | 与系统登录同一套 `loginGuard`，**分表**（`group\|`/`recover\|` 前缀）：失败 5 次锁 10 分钟 | `webgroup.go` `groupGuardKey`/`recoverGuardKey` | `TestGroupLoginLockoutIsolatedFromSystem` |
| F-92 | 准入 fail-open 真实生效（故障降级） | ✅ | 靠 `gs.Memory()` 而非不可达的 `gs == nil`；`group_db:":memory:"` 不算故障 | `webgroup.go` `groupAllowed` | `TestAdmissionFailOpenOnStorageFailure` |
| F-93 | 优雅关闭（等后台循环） | ✅ | `goBG` + `WaitGroup` + 3s 超时；关闭后拒绝新循环 | `server.go` `Close`/`goBG`/`waitBackground` | `TestCloseWaitsForBackgroundLoops` |
| F-94 | 会话失效全局回落登录页 | ✅ | 401 时清凭据并跳登录（带"会话已失效"提示）；登录页自身的 401 不跳转 | `lib/api.ts` `setUnauthorizedHandler` + `router.ts` | 手工验证（前端） |
| F-95 | 反向代理来源 IP（`trusted_proxies`） | ✅ | 仅当 `RemoteAddr` 命中列表才采信 `X-Forwarded-For`，从右往左跳过信任跳。留空=完全不信任 | `server/clientip.go` | `clientip_test.go`（12 个） |
| F-96 | 健康检查区分 liveness/readiness | ✅ | `/healthz` 恒 200 + `group_storage` 字段；`/healthz?ready=1` 降级时 503 | `server/healthz.go` | `TestHealthzGroupStorage*` |
| F-97 | 覆盖率门槛（CI） | ✅ | 6 个安全/协议核心包不低于基线（容差 1.5pp） | `scripts/check-coverage.py` | CI `coverage` 步骤 |
| F-98 | 管理台可配 swarm 容量与反代 | ✅ | 配置页新增 `swarm_max_files`/`swarm_max_chunks`/`trusted_proxies` 输入 | `views/admin/ConfigView.vue` | lint/类型检查 |
| F-99 | 前端首屏按需加载图表 | ✅ | `Chart` 改 `defineAsyncComponent`；echarts 524KB 移出首屏（700KB→140KB） | `views/admin/*View.vue` | 产物核对 |
| F-100 | 会话层接收路径安全 | ✅ | `sanitizeName` 阻断穿越（`..`/绝对路径/反斜杠）、`availablePath` 绝不覆盖同名、`recvSizeAllowed` 边界含端点 | `session/file.go` | `pathsafety_test.go`（6 个） |
| F-101 | 握手事件分发契约 | ✅ | `HSHub` 多播、慢消费者不阻塞读循环、注销后不再投递 | `session/handshake.go` | `hshub_test.go`（5 个） |
| F-102 | 信令安全信封（HMAC 防篡改） | ✅ | 篡改载荷/时间戳/nonce/MAC 全部拒绝；secret 空=未启用 | `wire/wire.go` `SealSign`/`OpenSign` | `sign_test.go`（7 个） |
| F-103 | 管理台展示概览页的运行时信息 | ✅ | 运行时长/上传清零周期/内存/协程；群组页展示群组名/备注/创建者/总块数 | `views/admin/OverviewView.vue`、`views/group/OverviewView.vue` | 类型检查 + 产物核对 |
| F-104 | 会话对端 ID 正确识别 | ✅ | `sessPeer` 映射让 `DisconnectPeer`/`Sessions()`/`PeerOf()` 拿到设备 ID（此前用随机 `Session.ID()`，全部失效）；`sendPunchReq` 载荷改为发起方 ID；CLI `sessions`/`attach` 显示对端 ID | `api/api.go`、`api/swarm.go`、`server/server.go`、`cmd/p2pnode` | `public_api_test.go`（7 个） |
| F-87 | JSON 时间字段统一约定 | ✅ | 时间端点同时给 `*_ts`(绝对 Unix 秒) 与相对秒；`file_key`/`sha256` 同一值的命名区分已文档化 | `webgroup.go`、`web.go` | `TestTimeFieldsConvention` |
| F-106 | 共享库运行时加载核对 | ✅ | `scripts/abi_load_check.c`（跨平台 dlopen/LoadLibrary） | `scripts/build-all.sh` 末尾 + CI `lib`/`dll` 作业 | 已用坏产物验证能检出（exit 1） |
| F-108 | 配置热生效语义报告 | ✅ | `/api/config/save` 返回 `apply`：`applied`/`need_restart`/`groups`，只列本次实际变更的字段；管理台按两组展示 | `server/config_hot.go`、`views/admin/ConfigView.vue` | `server/config_hot_test.go`（8 个，含反射比对覆盖所有字段） |
| F-109 | 真产物端到端冒烟入 CI | ✅ | `scripts/smoke.sh` 改为按宿主推导产物名（原硬编码 `windows-amd64`），接入 CI `smoke` 作业：服务器启动→双节点上线→群组共享→会话→消息→P2P 下载→SHA256 校验 | `scripts/smoke.sh`、`.github/workflows/test.yml` | 本地实测 PASS=11 FAIL=0 |
| F-111 | 库形态版本可信 | ✅ | `schema_version` 启动时纠正为当前形态（空表插入 / 老库 UPDATE / 库比程序新时告警并降级内存库） | `groupstore.recordSchemaVersion` | `groupstore/schema_version_test.go` |
| F-112 | 跨包覆盖率报告 | ✅ | `scripts/cross-coverage.py` 合并多个测试入口的 profile，给出包的**真实**覆盖（groupstore 58%→82%、server 61%→76%） | `scripts/cross-coverage.py`、`docs/06 §3.2` | 脚本自身即工具，数字见 docs/06 |
| F-113 | 前端视图行为测试 | ✅ | `vitest` + `@vue/test-utils`：ConfigView 的热生效文案、GroupsView 建群校验（双密码/验证码）、LoginView 双角色与恢复后清 token | `web/test/*.test.ts` | `npm test`（46 用例） |
| F-110 | 示例真实编译 + 链接验证 | ✅ | `check-examples.py` 从 `-fsyntax-only` 升级为**真链接**（`gcc -L dist -lp2p`）+ C# 用 Framework 4.0 的 csc（语言上限 C# 5）编译 + 易语言 txt 纳入覆盖率要求（33/33） | `scripts/check-examples.py`、`scripts/build-all.sh`（生成 .def + libp2p.a） | 无 dist 产物时跳过并说明；有产物时 C/C++/Linux 三示例全部链接通过 |
| F-107 | 真机验证流程（instabox MCP） | ✅ | `docs/12-real-machine-verification.md` | MCP 配置 + 三个实测坑 + 验证清单 | macOS dylib 尚未真机验证 |

---

## 2. 关键功能详述（含变更检查点）

### F-01/02 身份

- **一次性身份**：`DeviceKey` 为空 → 每次 `StartNode` 随机 KEY、salt、Ed25519 密钥对，全内存，进程退出失效。
- **确定性身份**：`DeviceKey` 非空 → `seed = SHA256("p2p-identity|"+text)`，
  Ed25519 由 seed 重建，KEY/Salt 由 `SHA256("p2p-key|"/"p2p-salt|"+text)` 派生。
- **ID 稳定性**：服务器 `deriveID(pub)` = `SHA256(pub‖n)` 映射进 4~8 位段；同公钥跨服务器重启取回同 ID。
- **KEY 长度**：`Config.KeyLength`（库默认 8，CLI `-keylen` 默认 6，范围 4~8）。
  6 位熵约 29.7 bit，8 位约 40 bit——降低长度会削弱离线爆破成本。

> 变更检查点：改派生字符串 → **所有已有 DeviceKey 身份失效**（协议不兼容），必须同步
> `docs/03-protocol.md`、`README.md`、`API.md §2.2`，并在 CHANGELOG 标注破坏性变更。

### F-03 RotateKey

- 原理：服务器按公钥幂等注册，同公钥重注册会更新 `KeyHash` 与明文 `Key`，ID 不变。
- 生效范围：新连接用新 KEY 验证；已建立会话不受影响（会话密钥与 KEY 无关）。
- 旧 KEY 立即失效（打洞验证按服务器最新记录比对）。
- 返回新 KEY；服务器返回的 ID 与本地不符时报错（防串号）。

### F-09/10/11 打洞与回退

| 场景 | 结果 |
|---|---|
| 全锥 / 受限锥 / 端口受限锥 任意组合 | 基本可通 |
| 对称 ↔ 对称 | 大概率失败 → TCP 回退 → 仍失败则诊断报告 |
| UDP 被完全封禁 | TCP 回退（或 `DisableUDPPunch` 直接走） |
| TCP 也被过滤 | 失败；报告逐对统计 + 结论 |

诊断报告字段见 `natdisco.Report`：双方 NAT、每对候选的 `Sent/Recv/Confirmed`、总时长、`Outcome` 结论文案。

> 变更检查点：改动 `natdisco.Start/Wait` 的语义（返回地址判定、超时口径）会影响
> `api.connect` 的 `udpSuccess/udpTimeout` 上报，进而影响管理台 P2P 成功率统计（F-39）。
> 三者必须一起改。

### F-25~F-28 swarm 下载

分流规则（`task.go:395`）：

| `task.SHA256` | 行为 |
|---|---|
| 空 | 纯 HTTP 下载 → 算 SHA256 → 查清单并登记（自动做种） |
| 非空 | 查清单命中 → P2P 优先 + HTTP 兜底；未命中 → HTTP 下载 + 整包校验 → 登记 |

兜底源优先级：`task.URL` → 清单里共享方登记的 `url`（F-27）。

调度与健康度：
- 每 peer 单请求（`lockedFetcher`），worker 数默认 4（`Workers` 或 `SetDefaultDownloadWorkers`）。
- 净失败累计 3 次剔除会话；`bad=true`（哈希不符）上报 Node 级黑名单（3 次 / 10min TTL，成功供块即清零）。
- 无源等待：刷新节流 5s，连续 12 轮（≈60s）无新源 → HTTP 兜底或报错。
- 单块无进展预算 2min（P2P 与 HTTP 兜底共用）。

> 变更检查点：改动块大小 → 清单里的 `chunk_hashes` 全部失效（旧清单不可复用）；
> 改动 `fileKey` 定义（当前 = 整包 SHA256）→ 破坏内容寻址，必须同步 PROTOCOL.md、API.md、管理台展示。

### F-29 上传贡献与清零

- 下载方对每个 seeder 累计成功拉取字节，每 ≥64KB 上报一次 `/swarm/credit`（带 Ed25519 签名 + requestID 幂等）。
- 服务器记入 `uploadStats[seederID]`（上限 50000 条防伪造膨胀）。
- 同 IP 互传默认排除（`credit_same_ip:false`）。
- 清零周期 `upload_reset_days`：0=不清零，N=每 N 天的 0 点清零；管理台展示"下次清零时间"。

> 变更检查点：`upload_reset_days` 语义（含 0 的特殊含义）与 `EffectiveResetDays` 的 clamp
> 必须同步 `API.md §5`、`07-operations.md`、管理台配置页文案。

### F-32/33/34 信令安全

两个开关独立：

| 开关 | 机制 | 强度 |
|---|---|---|
| `sig_secure` | 信封 MAC（防盲改） | 密钥通过 `/api/security` 公开下发 ⇒ **限于防盲改**，不防知情对手 |
| `sig_replay` | 时间窗（`sig_replay_min`）+ nonce 去重 | 完全有效 |

自动协商链路：`GET /api/security`（启动） → `SEC:密钥|窗口|服务器时间` 错误应答（运行中兜底） →
客户端更新密钥/时钟偏移并重试。**不需要调用任何设密钥接口。**

> 变更检查点：`SEC:` 报文格式是**跨版本契约**（旧客户端解析），改格式必须保持向后兼容前缀。

### F-35~F-44 管理台

> **详见 [11-admin-console.md](11-admin-console.md)**（两套角色、会话存储、群组生命周期、WS、前端目录）。

系统管理员页面：总览 / 群组 / 设备 / 文件 / 事件 / 性能指标 / 配置；另有群组管理员后台（概览 / 安全）。
前端为 Vue 3 SPA，源码在 `web/`，构建产物 `pkg/server/web/dist/` 由 `go:embed` 内嵌，
**改动后必须运行 `scripts/build-ui.sh` 并提交 `dist/`**（CI 会比对，不一致即失败）。

> 变更检查点：新增 `/api/*` 路由必须同时：
> 1. 在 `mountWebRoutes` / `mountGroupRoutes` / `mountAdminRoutes` / `mountWSEndpoints` 注册并选择
>    `auth` / `groupAuth` / `publicLimit` / `postOnly` 包装；
> 2. 在 `server/caps_test.go` 的鉴权覆盖清单里加一条 401 断言；
> 3. 更新 [05-api-surface.md §3](05-api-surface.md)、[11-admin-console.md §3](11-admin-console.md)、`API.md §4`；
> 4. 跑 `python scripts/check-docs.py`（未登记路由会直接报错）。

### F-45 统计与诊断

`Node.Stats()` 返回每会话每通道的 RTT/重传/窗口；`Node.Diagnose()` 返回服务器连通（3 次 RTT）、
TCP 观测可达性、NAT 类型、候选地址、打洞可行性建议。C ABI 分别映射到 `p2p_get_stats`（可读文本）
与 `p2p_diagnose`（JSON）。

### F-50 构建发布

- `scripts/build-all.sh`：ABI 检查 → 全平台二进制（Windows/Linux）→ DLL/so/dylib → 头文件发布。
- CI：`test`（gofmt + vet + `-race`）→ `build`（12 平台矩阵）→ `dll` / `lib` → `release`（`v*` 标签）。
- 带连字符的标签（`v0.1.0-rc1`）自动 pre-release。

---

## 2.9 F-59~F-65 详述（安全与数据完整性加固批次）

### F-59 群组隔离

**修复的漏洞**：`trackSession` 无条件给所有会话接线块供应器，而供应器回调里只有
`fileKey`——任何能用设备 KEY 建立普通会话的节点，只要知道 `fileKey`（= 整包 SHA-256，
可从 tracker 枚举），就能拉走做种方**所有群组**的共享内容。群组密钥只防住了
"能不能连上"，没防住"连上后能取什么"。

**契约**：
- 共享登记了群组 `G` → 只有用 `G` 建连的会话可取；
- 共享未登记群组 → 任意会话可取（等价公开共享）；
- 拒绝时回 `dataLen=0`，请求方转 `ErrSwarmChunkRejected`（**不得**当空块）。
- 拒绝错误不区分"未共享/无权/读失败"，避免枚举共享清单。

> 变更检查点：新增任何"能取到本机资源"的回调，都必须携带请求方身份（群组/设备），
> 否则会重现同类越权。`session.Params.Group` 是目前唯一的身份载体。

### F-60 swarm 断点续传

下载写 `<output>.p2ppart`，meta 记位图；完成后 `finishPart` 校验 SHA-256 并 `Rename`。

| 场景 | 行为 |
|---|---|
| 中断（`Run` 返回错误/取消） | 保留 `.p2ppart` + 落盘位图；下次 `Run` 从断点继续 |
| 进程被 `kill -9` / 断电 | 每 8 个块（≈2MB）落盘一次位图，最多丢最近的块；**落盘顺序是先 `Sync` 数据再写 meta** |
| HTTP 两条路径（`task.go`）失败 | 保留 `.p2ppart` 数据残片，仅删除 meta（该路径不用续传，残留 meta 会导致误判） |
| 内容参数不匹配（fileKey/size/chunkSize/total） | 丢弃旧断点，从头开始 |
| 断点文件长度 != 目标大小 | 判为不可续传，清理重来 |
| SHA-256 不符 | 丢弃残片（否则下次续传的"已完成块"全是错的） |
| 同一输出路径并发下载 | 拒绝（`errPartBusy`） |

> 变更检查点：改块大小会使旧断点失效（`chunkSize` 参与匹配），需在发布说明中提示。

### F-61 接收上限与磁盘预检

- `Config.MaxRecvFileSize`（默认 0 = 不限，保持兼容）。超限在写盘前拒绝并回执错误。
- 磁盘预检按 `diskNeedFor` 计算"还需多少"（扣除已有 `.p2ppart`），留 1MB 余量。
- `freeSpace` 在不支持的平台返回错误 → **跳过预检**（加固不作为可用性前提）。

### F-62/63 健康检查与版本

`/healthz` 无需鉴权、不泄漏业务数据、可高频轮询；两个 binary 都有 `-version`；
版本由 `-ldflags -X p2p/pkg/buildinfo.Version=...` 注入，未注入时为 `dev`。

### F-64 `-exec`

与交互式**共用同一套命令处理代码**（`makeCommandSource` 只替换命令来源）。
`wait` 命令让脚本节点常驻（做种/等下载）。

**`download` 在 `-exec` 下阻塞到完成**：交互式是后台任务（可 `downloads` 查进度），
但脚本里 `download ...; quit` 会在下载刚启动时 quit，节点关闭把在途请求全部以
`context canceled` 取消——实测必现。因此非交互模式下 `download` 同步等待，
`quit` 时下载确已完成。

> 变更检查点：任何"启动后台任务"的命令在 `-exec` 下都需要同样的阻塞语义，
> 否则脚本化路径会静默失败（任务启动了、进程退出了、结果没有）。

### F-66 挑战/授权表容量上限

`chalsByKey` 与 `connectAuth` 都有 3 分钟 TTL 与 30 秒 GC，但 **TTL 是时间上限、不是容量上限**：
多源 IP 泛洪（每 IP 120/min）可在清理周期内堆出任意多条，每条约 200B，十万条约 20MB，
且 GC 前堆得越多、单次 GC 越久（持 `s.mu`）。

现在两者都是 65536 条硬上限，**满则拒绝并回明确错误**（`server busy: too many pending …`），
与 `replaySeen` / `uploadStats` / `rateLimiter` 保持同一 fail-closed 策略。

> 变更检查点：新增任何"按外部输入增长的长期 map"都必须同时给出上限与清理策略。
> 只做 TTL 不做容量上限，等于把内存交给攻击者。

### F-31 群组查询：一次拿到「谁在」「有什么可下」

`GroupMembers(group, page, size)` 返回两段数据：

| 字段 | 分页 | 用途 |
|---|---|---|
| `members[{id,name,online}]` | 是（page/size 生效） | 看到群组里谁在线；`name` 是对方自设标识（可重名） |
| `files[{name,sha256,size,chunks,peers}]` | **否**（一次全量） | `sha256` 可直接给 `DownloadTask.SHA256`；`peers=0` 表示暂无做种方 |

**自动更新的推荐流程**（无需任何新 API）：

```
1. node.GroupMembers("app-release", 1, 100)
2. 从 files[] 里按自己的版本规则挑出目标（如 name 含最高版本号）
3. node.DownloadFile(&DownloadTask{
       GroupKey: "app-release", SHA256: 目标.sha256, OutputPath: ...})
   → 优先从做种用户 P2P 拉块，无人做种时回退 HTTP 并校验哈希
4. 下载成功后本机自动成为做种方，后续用户更快
```

关键点：**版本号不从 manifest 取，由调用方从 `name` 解析或自建版本表**。
manifest 的 `fileKey` 严格等于内容 SHA256（内容寻址），塞版本字段会破坏这条不变量。

### F-71 群组会话边界隔离

`session.Params.Group != ""` 标记的群组会话（用群组密钥建连，不需要对端设备 KEY）
**只能用于 swarm 块共享**，不能承载用户消息或文件。

三道闸：

| 位置 | 行为 |
|---|---|
| `SendMessage`/`SendMessageWithAck`/`SendFile` | 发端返回 `errGroupSessionNotForUser` |
| `dispatchCtrl` 的 `CtrlUser` | **收端**静默丢弃（防恶意节点手搓帧） |
| `file.go` 文件接收 | 读到文件头前即拒绝 |

配套：`Sessions()` 与 `BroadcastMessage` 均跳过群组会话。

**为什么**：设备 KEY 是身份与授权凭据；群组密钥在自动更新场景是公开的，
若它能承载消息，等于任何人拿到公开群组标识就能给你的客户端发消息。

### F-72 P2P 拉块阻塞获取

`peerScheduler.acquire()` 在源正忙（`inflight`/冷却）时**等待**，而非跳过并降级 HTTP。

修复前后实测（3MB / 12 块 / 单做种方）：

| Workers | P2P | HTTP |
|---|---|---|
| 1 | 12 | 0 |
| 4（修复前） | 1 | 11 |
| 4（修复后） | 12 | 0 |

单做种方正是自动更新的常态（早期只有一两个用户更新过），所以这条缺陷直接
让"P2P 加速更新"失效。

### F-68 HTTP 兜底 SSRF 防护

**威胁**：下载方在任务未提供 URL 时，会采用 `manifest.URL`（tracker 返回，
即**其他节点申报**的任意字符串）作为自己的 HTTP 兜底源。不校验就等于把下载方
变成 SSRF 代理——可打自己的管理口、内网服务、云元数据地址。

**三层防护**：

| 层 | 位置 | 职责 |
|---|---|---|
| 服务端登记 | `server.validateManifestURL` | 形态：非空时须 http/https + 有主机名；≤2048 字节 |
| 客户端登记 | `api.validateShareURL` | 同上（纵深防御，兼容未升级服务器） |
| **拨号前** | `swarm.safeDo` | **实际拦截**：scheme + 私有/环回/链路本地/CGNAT/保留地址 + DNS 解析结果 + 重定向落点 |

拒绝时返回 `*errURLNotAllowed`（可 `errors.As` 识别），消息经 `redactURL` 脱敏
（去掉 userinfo 与 query，避免泄漏 token）。

`Config.AllowPrivateHTTPFallback`（默认 `false`）用于内网部署：

```go
cfg := api.Config{ /* … */ AllowPrivateHTTPFallback: true } // 内网 HTTP 源
```

打开时会打印警告——此时 `manifest.URL` 不再受 SSRF 策略保护。

### F-69 清单 URL 不可篡改

`manifestEquivalent` 只比内容字段（URL/Name 不参与），因为 `FileKey` 就是内容 SHA256：
同一文件可以有多个镜像源。合并规则是**先登记者的 URL 优先**，后来者只能补空缺——
否则任何下载过该文件的节点都能把全网兜底源改成自己控制的地址。

自动做种（`registerDownloadedHash`）在登记前把 `m.URL` 覆盖成 `task.URL`：
本机不为别人的 URL 背书。

### F-70 HTTP 兜底退避

状态在 `SwarmDownloader`（全 worker 共享），且区分成功/失败：

| 结果 | 行为 |
|---|---|
| 成功 | 不限频（HTTP 可能是唯一源，限频会把速度钉死在 1 块/间隔） |
| 失败 | 全 worker 共享退避 5s；并发失败只延长不缩短 |

### F-67 HTTP 请求耗时观测

管理台有若干 O(设备数/清单数) 端点，此前**完全没有**耗时数据。现在 `instrument` 包装
两个 mux（管理台 + tracker-only）：

| 条件 | 是否记录 |
|---|---|
| 耗时 ≥ `slowRequestThreshold`（1s） | ✅ |
| 状态码 ≥ 500 | ✅ |
| 其余（含 `/healthz` 高频轮询） | ❌ 不记录 |

日志**不含查询串**（`file_key`、token 都在 query 里）。记录内容：
方法、路径、状态码、耗时、响应字节数。`instrument` 不改变任何响应语义。

> 变更检查点：新增高频端点（探活/轮询）时确认它不会被记录，否则日志会被刷爆。

### F-65 tracker 限流

写端点 60/min、读端点 300/min，键带 `tracker|read|` / `tracker|write|` 前缀，
与公开管理端点（`http|`）分表。`webRL` 为 nil 时跳过（限流不是可用性前提）。

---

## 2.10 F-73~F-87 详述（群组管理台与持久化批次）

> 全景说明走 [11-admin-console.md](11-admin-console.md)；本节只记**为什么要这么做**与变更检查点。

### F-73 服务器原生 TLS

`tls_cert` 与 `tls_key` **同时非空**才启用 HTTPS；只配一项**拒绝启动**（而不是静默降级为 HTTP——
"以为开了 TLS 其实没开"比启动失败危险得多）。同一端口同时服务管理台、WS（转 `wss:`）与 tracker。

> 变更检查点：WSS 依赖 `location.protocol` 推导（前端 `lib/ws.ts`），改成本地写死的 `ws:` 会在 HTTPS 页面下静默失败。

### F-74/75/76/77/78 群组实体化

| 功能 | 关键决策 |
|---|---|
| F-74 群组后台 | 双密码：管理密码可登录，安全密码**只能**用于恢复。两者都只存哈希 |
| F-75 自助恢复 | 失败文案统一"群组名或安全密码错误"（防群组名枚举）；成功则**沏销该群组全部会话** |
| F-76 系统管理员运维 | 强制重置**不需要安全密码**——两个密码都丢时的兼底 |
| F-77 准入控制 | `enforce_group_exist` 默认 true；客户端先问 `/api/group/exists`，**只返布尔值**不泄漏群组列表 |
| F-78 存量迁移 | 启动时把 `swarm_group_keys` 白名单导入 SQLite，**幂等且不覆盖既有凭据**；在 `Ready` **之前**完成（否则客户端可能在迁移写库前就来敲门） |

**升级安全网**（`checkAdmissionSafety`）：`enforce_group_exist` 未在 config.json **显式**出现、
白名单为空、群组库也为空 → 自动降级为 false 并记事件。
实现关键：`EnforceGroupExistExplicit` 用 `json.RawMessage` 探测字段是否存在——
默认值填充后无法区分"未设置"与"设为默认值"，而**绝不能覆盖用户的明确选择**。

> 变更检查点：新增任何"有安全默认值"的配置字段时，先问“升级旧配置会怎样”。
> 需要安全网就跟 `EnforceGroupExistExplicit` 同一套写法，并在 [10-upgrade-migration.md](10-upgrade-migration.md) 写清楚。
>
> **写盘路径必须同样维护该标志**（已修复的缺陷）：`apiConfigSave` 曾直接解码请求体，
> 而 `EnforceGroupExistExplicit` 是 `json:"-"`、永远为 false，导致管理台保存一次就把
> “用户显式设过”抹成“没设过”，安全网随后自动关掉强制准入并写盘。
> 现在保存路径先探测字段存在性；字段缺失时**沿用现值**（安全开关不因零值而改变）。
> 见 [08 §群组 4](08-invariants-and-traps.md#4-准入安全网不得覆盖显式配置)。

### F-79/80 WebSocket 与 Vue 管理台

- WS **不替代轮询**（前端 `usePolling` 始终在跑）；票据一次性 60s，慢客户端直接断开。
- 前端 SPA（history 路由）+ `go:embed`；`pkg/server/web/dist/` **必须提交**，CI 比对源码与产物。

**快照接入方式（两种，不要混用）**：

| 视图 | 接入方式 | 原因 |
|---|---|---|
| 群组概览 | `usePolling(..., groupSnapshot, mapSnapshot)` **整块替换** | 快照字段是 HTTP 概览的**超集**（含 `note`/`created_at`/`storage`）且同名同类型 |
| 系统总览 | `watch(adminSnapshot)` **定点更新** `total`/`online`/`uptime` | admin 快照的 overview 是 HTTP 的**子集**（无 `mem_mb`/`goroutines`/`upload_next_reset`）；整块替换会让这些字段变 undefined |
| 设备页 / 群组页 / 文件页 | **不接 WS** | 快照里是精简列表（设备无 `addr`/`key`/`nat`/`uploaded`，且没有按群组的统计） |

> **字段类型必须与 HTTP 一致**，不只是名字一致。曾出过的缺陷：WS 群组快照把
> `nodes`/`files` 发成**列表**，而 HTTP 概览里它们是**数量**——前端一接上，
> "共享文件 N"就变成一串对象。列表现在叫 `node_list`/`file_list`。
> 回归测试：`TestWSGroupSnapshotFieldTypesMatchHTTP`（逐字段比对 JSON 类型）。

> 变更检查点：改前端后忘记重建 dist，CI 的 `ui` 作业会失败；本地也能复现：`scripts/build-ui.sh` 后看 `git status`。

### F-81 会话登出

前端"退出"必须调 `POST /api/logout` 或 `/api/group/logout`：只清 `localStorage` 会让 token
在服务端继续有效直到 24h 过期。**这是安全语义，不是 UX 细节。**

### F-82 统计字段语义

`files_bytes`（字节）/ `files_chunks`（块数）分离；`storage` 保留为 `files_bytes` 的别名。
WS 快照与 HTTP **同名字段同语义**（`TestWSGroupSnapshotFieldParity` 守住）。

### F-85 CLI 群组子命令

`group login|files|delete`，**每次调用重新登录，不落盘凭据**（CLI 没有安全的凭据存储位置，
把群组密码写进文件比多一次登录危险得多）。

### F-86 `TrackerBase()` / `SetTrackerURL()`

协议 v1 的注册响应**不包含** tracker 地址（那是 web 端口，与 UDP 信令端口无关）。
集成方用这两个方法指定。不给就默认 `http://<server host>:9100`——端口非默认时需要显式设。

### F-87 JSON 时间字段统一

时间端点同时给 `*_ts`（绝对 Unix 秒）与相对秒；`file_key` 与 `sha256` 是同一值。

> 变更检查点：新增时间字段必须同时给两种形式，否则前端与第三方调用方会各自猜一种。

### F-88/89 管理台自建群组与验证码

**为什么要前端建群**：此前只能由客户端（`p2pnode group` 或直接 curl）调
`POST /api/group/create`，把"建群"变成开发者动作。现在管理台「群组 → ＋新建群组」
可直接完成，非技术使用者也能独立开群。

**两种密码模式**（互斥，服务端强制）：

| 模式 | 请求 | 响应 | 强度 | 谁需要它 |
|---|---|---|---|---|
| 自选密码 | 传两个密码 | `generated:false`，**不回显** | 用户决定（下限 8 位） | 需要记忆/交接的场景 |
| 服务器生成 | 都不传 | `generated:true`，回显两个 32 位随机串 | 最高 | 一次性使用/不想记密码 |

> **不回显自选密码**是有意的：用户自己知道，响应会进浏览器缓存、DevTools、
> 容器日志。只有服务器生成的密码必须回显，否则交付瞬间即永久丢失（只存哈希）。

**验证码（F-89）**：`/api/group/create` 是公开端点（第一次用的人还没有账号），
静态 `group_create_key` 挡不住"密钥泄漏后批量建群"。

| 属性 | 值 | 理由 |
|---|---|---|
| 形式 | 算术题 `37 + 58 = ?` | 不引入图像库；对本项目滥用模型足够 |
| 一次性 | 验证后立即销毁（**无论对错**） | 否则 1000 种答案可爆破 |
| TTL | 3 分钟 | 够人操作，不够脚本囤题 |
| 绑 IP | 提交 IP 必须与取题 IP 一致 | 防"自己解题、把 id+答案给别人批量用" |
| 并发上限 | 单 IP 32 / 全局 4096 | 防打满内存 |

**校验顺序不能变**：验证码 → 创建密钥 → 密码约束 → 名称合法性 → 重名。
验证码排最前：未过闸的请求不应消耗密钥比对、数据库写入与事件记录。

> 变更检查点：新增任何**公开写端点**都应先问"脚本能批量刷吗"。
> 只靠静态共享密钥不够——那把密钥一旦泄漏，闸门就没了。

### F-90 准入原因码

只给 `allowed` 布尔值时，调用方无法区分"确实已登记"与"存储故障临时放行"，
后者需要告警。`allow_reason` 把六种情形摊开：

| 值 | 含义 | 要告警吗 |
|---|---|---|
| `registered` | 已登记且未禁用 | 否 |
| `whitelist` | 未登记但命中 `swarm_group_keys` | 否 |
| `open_mode` | `enforce_group_exist=false` | 否（有意为之） |
| `storage_degraded` | 库故障降级，fail-open 放行 | **是** |
| `disabled` | 被管理员禁用 | 否（正常拒绝） |
| `not_registered` | 未登记且不在白名单 | 否 |
| `query_error` | 库查询出错 | **是** |

### F-91 群组侧防爆破

`/api/group/login` 与 `/api/group/recover` 此前只有 `publicLimit`（60 次/分/IP）。
群组管理密码是用户自选的 8 位串，这个速率下长跑爆破是现实的。

现在与系统登录共用 `loginGuard`（失败 5 次锁 10 分钟），但**必须分表**：

| 键 | 端点 | 为什么分开 |
|---|---|---|
| `ip` | `/api/login` | 系统管理员 |
| `group\|ip` | `/api/group/login` | 打爆群组登录不得连带锁死系统管理员（NAT 后面是整个办公网） |
| `recover\|ip` | `/api/group/recover` | 恢复用的是安全密码，与登录是两个独立凭据 |

### F-92 准入 fail-open 的真实触发条件

v1 的 `groupAllowed` 用 `gs == nil` 判 fail-open，**该分支永不成立**——
`groupstore.Open` 失败时总是降级到内存库而不返回 nil。真实行为是 fail-closed：
磁盘满/库损坏 → 库是空的 → 全部客户端被拒 → P2P 下载全挂，与文档承诺相反。

现在改为 `gs.Memory()`（**因故障降级**）：

| 配置 | `Memory()` | 行为 |
|---|---|---|
| 正常磁盘库 | false | 按库内容判定 |
| `group_db: ":memory:"` | **false**（有意配置） | 按库内容判定（可验证准入） |
| 磁盘库损坏/无权限/满 | **true** | fail-open 放行 + 三处可观测 |

### F-93 优雅关闭

`Close()` 现在等后台常驻循环退出（`goBG` + `WaitGroup`，上限 3s）。
不等的话，`Close` 返回后调用方会立刻释放端口/删临时目录/退出进程，
而 `gcLoop` 可能还在往已关闭的 `groupDB` 查询。

`goBG` 在 `closing` 置位后拒绝启动新循环——否则 `WaitGroup` 可能在 `Wait`
已返回后收到 `Add`，产生"关闭完成但协程还在跑"。

> 顺带修了 `cleanup()` 在 `s.main == nil` 时的 nil 解引用 panic：
> 该路径在"绑定端口前就失败 → Close"时可达，是最不该崩的地方。

---

## 3. 已知限制（功能层面的现状，不是 BUG）

| # | 限制 | 影响 | 是否计划解决 |
|---|---|---|---|
| L-1 | 对称 NAT ↔ 对称 NAT 无法直连 | 部分 4G/5G 与严格企业网不可通 | **不做**（无中继是设计决策）。用户侧靠 `Diagnose` 诊断报告定位 |
| L-2 | 无中继兜底 | 上述场景只能靠诊断报告定位 | 不做 |
| L-3 | 信令为明文 UDP | 内容可被观察（P2P 数据仍加密） | **不做**（无计划）：威胁模型已用 `sig_secure`+`sig_replay` 覆盖完整性与重放，机密性靠上层业务加密 |
| L-4 | 服务器**协议状态**全内存（设备/事件/指标/swarm） | 重启后设备表/swarm/事件清空（客户端 60s 内自愈）；**群组库不受影响**（SQLite） | 设计如此 |
| L-5 | 单服务器，无集群 | 无水平扩展 | **不做**（当前定位是单实例自托管）；规模需求出现时另立项目 |
| L-6 | 管理台/tracker 默认无 HTTPS | 未配置 TLS 时密码与 token 明文传输 | 配置 `tls_cert`+`tls_key`（原生支持）或前置反代 |
| L-7 | 消息单条 ≤ 4MB | 大消息需改走文件传输 | 设计如此 |
| L-15 | 文件接收默认**不限大小** | 需宿主显式设 `MaxRecvFileSize` 才有上限 | 保持向后兼容 |
| L-16 | `download` 不给群组 = 纯 HTTP，无 P2P 加速 | 群组密钥是 swarm 会话的共享密钥，空群组无法建连 | 设计如此（错误已显式可见） |
| L-17 | 内网 HTTP 源默认不可用作兜底 | 防 SSRF（manifest.URL 是外部输入） | 设 `Config.AllowPrivateHTTPFallback` |
| L-18 | 群组会话不能发消息/传文件 | 设备 KEY 是"允许谁找我说话"的唯一凭据，群组密钥可能公开 | 用设备 KEY 建连（`Connect`） |
| L-19 | 群组会话不出现在 `Sessions()` 中 | 它不是用户级连接，是框架内部块通道 | 按 `PeerID` 用 `Connect` 另建设备会话 |
| L-8 | swarm 单块 ≤ 4MB（控制帧上限） | 默认 256KB，远低于上限 | **无计划**：默认值已在安全区内，不需要动作 |
| L-9 | 6 位 KEY 熵偏低 | 离线爆破成本较低 | 默认已提高到 8 位 |
| L-10 | 设备表上限 `max_devices`（默认 1000） | 超限拒绝注册 | 可配置 |
| L-11 | swarm 登记上限默认 5000 文件 / 单清单 100000 块 | 超限拒绝登记 | **已可配置**：`swarm_max_files` / `swarm_max_chunks` |
| L-12 | TCP 回退与 UDP 同号端口 | 端口被同机其他 TCP 服务占用时回退不可用 | `Config.LocalPort` 可指定固定低位端口 |
| L-13 | Android 未交付 | 移动端需自行打包 gomobile | **不做**（无计划）：核心库已纯 Go，需要时外部用 gomobile 绑定即可 |
| L-14 | 无 MTU 探测 | UDP 载荷固定按保守值处理（1200），在 MTU 更小的链路上可能分片 | 需时再实现真正的逐级探测（有调用方再做） |
| L-20 | 群组库默认落在 `config.json` 同目录 `groups.db` | 多实例共用同一配置目录会争用同一库（SQLite 写锁） | 用 `group_db` 指向各自路径 |
| L-21 | ~~`closeGroupStore` 关闭后会尽力删除库文件~~ | **已修复**（v1 缺陷）：现在关服只关闭句柄。若仍需要清理，由人手动删库 | 已修复，见 [08 §群组 5](08-invariants-and-traps.md#5-群组库句柄必须显式关闭但不删文件) |
| L-22 | `group_create_key` 留空 = 任何人可创建群组 | 存在群组名抢注风险 | 公网部署应配置 |
| L-23 | 管理会话持久化于 SQLite（24h） | 删库文件 = 全部管理员必须重新登录 | 设计如此 |
