# PROJECT_STATUS.md — 项目开发进度与交接文档

> 最后更新：2026-08-31
> 用途：供后续开发者 / AI 助手快速熟悉项目现状。读完本文 + README.md + DESIGN.md + PROTOCOL.md 即可接手。

---

## 1. 项目是什么

Go 编写的**跨平台 P2P 通信框架**（Windows/Linux 为一期重点，Android 延后）。核心模型类似向日葵：

- 客户端启动后向信令服务器注册，获得 **身份 ID（4~8 位数字）+ KEY（4~8 位字母数字）**；
- 另一客户端输入对端 `ID + KEY`，经服务器验证后**自动打洞建立点对点连接**；
- 验证完成后**数据 100% 不经过服务器**；服务器只做发号、验证、地址交换、打洞协调。

技术要点：自研可靠 UDP（对标 TCP 语义）+ **UDP 打洞失败自动回退 TCP 直连**（对用户无感知）、端到端加密（X25519 + AES-256-GCM，KEY 只存 Argon2id 哈希）、多通道（消息不阻塞文件）、大文件断点续传、IPv4/IPv6 双栈（v6 优先）、内置 Vue3+Bootstrap Web 管理台。

**交付物只有两个程序**（+ 可选 DLL）：

| 程序 | 说明 |
|---|---|
| `p2pserver` | 信令服务器（单进程）：发号、验证、打洞协调、NAT 检测辅助、TCP 观测端口、Web 管理台 |
| `p2pnode` | P2P 客户端（单程序，既是发起端也是被连端），交互式 CLI |

另有 `cgo/` 导出 C ABI 可构建 `p2p.dll` / `libp2p.so` 供其他语言调用（稳定 public header 为 `cgo/p2p.h`；C#/Python/C 示例在 `examples/`）。

## 2. 目录结构（关键部分）

```
cmd/p2pserver        服务器入口（config.json 支持）
cmd/p2pnode          客户端 CLI（connect/send/ack/sendfile/stats/diag 等）
pkg/api              高层门面：Node（StartNode/Connect/Stats/Diagnose/ExportIdentity）
pkg/session          会话：握手(HS1-4)/心跳/多通道/消息/文件传输/Stats
pkg/rudp             可靠 UDP：seq/ack/SACK/快速重传/窗口/拥塞/Stats
pkg/natdisco         NAT 检测 + UDP 打洞 + 失败诊断报告
pkg/tcpunch          TCP 打洞（角色分工：Listen=应答方 / Dial=发起方）
pkg/endpoint         UDP socket 复用分发 + TCP 流端点（PacketTransport 抽象）
pkg/signaling        信令客户端（注册/登录/心跳带 Ed25519 签名/挑战验证）
pkg/server           服务器（config.json/事件历史/限流/封禁/Web 管理台）
pkg/secure           Argon2id/X25519/HMAC/AES-GCM/签名
pkg/wire             线上字节格式（含 IPv6 地址、带协议字段的候选编解码）
pkg/lossy            弱网模拟（-loss-out/-loss-in/-delay）
cgo/                 DLL/so 导出层
examples/            C#、Python、C 调用示例
scripts/build-all.sh 交叉编译 7 平台 → dist/
web 相关             pkg/server/web/index.html + assets（Vue3/Bootstrap 内嵌 go:embed）
```

## 3. 当前状态：一期功能全部完成

所有测试通过（`go test ./...` 全绿），`dist/` 有 14 个二进制（p2pserver/p2pnode × Windows amd64/386/arm64 + Linux amd64/386/arm/arm64，全部 CGO_ENABLED=0 静态链接）。用户已实测 UDP 直连场景可用。

### 3.1 已完成能力清单

**连接与传输**
- UDP 打洞（单 socket 复用；候选含回环/局域网/公网映射；IPv6 优先）
- TCP 回退：UDP 失败自动切 TCP（角色分工：控制器 Dial / 应答端 Listen；应答端 TCP 公网映射来自对服务器 TCP 观测端口的拨入）
- RUDP：累计+SACK 确认、RTT 自适应 RTO、快速重传、滑动窗口、慢启动+AIMD 拥塞、`LatencyMode`（不做收敛）
- 双向消息（传输级确认回调）+ 应用级确认（`SendMessageWithAck`）
- 大文件：流式、进度回调、SHA-256 校验、断点续传（`.p2ppart`+`.p2ppart.meta`）、重名自动改名 `(1)`
- 心跳保活 + 死链检测（5s/15s）；`AutoReconnect` 断线自动重连+自动续传
- 用户回调全部经独立分发协程（回调内 SendMessage 不会死锁）
- `LatencyMode` 全链路（CLI `-latency`）

**身份与安全**
- ID 4~8 位自动增长（低位段 80% 占用即升位）；KEY 4~8 位（`-keylen`，默认 6）
- 身份全内存一次性：每次启动自动注册获得新 ID/KEY，进程退出即失效；`ExportIdentity()` 仅供查询（返回内存 blob，框架不写任何文件）
- 心跳/登录带 Ed25519 签名（服务器重启后在线地址可信迁移）
- 服务器按 IP+信令类别限流；封禁设备（Web 台操作）；伪造包日志采样

**服务器**
- config.json：首次运行自动创建；命令行参数优先；Web 台可改配置+一键重启（进程内监督循环）
- 除 config.json 外零落盘：设备、事件、指标、swarm 注册全部在内存，重启即重置（与客户端一次性身份语义一致）
- Web 管理台 `:9100`（Vue3+Bootstrap 内嵌二进制）：概览/设备管理（下线/解封/删除）/历史事件/配置编辑/swarm 文件共享与流量详情
- TCP 观测端口（与主端口同号）：客户端拨入上报 ID，服务器记录其 TCP 公网映射作 TCP 候选

**诊断**
- 打洞失败详细报告（双方 NAT、逐候选发包/收包统计、结论）`PunchError.Report/TCPReport`
- `node.Stats()`（会话/通道级：收发、重传、丢包率、SRTT/RTO、CWND、在途）与 `node.Diagnose()`（服务器连通 RTT、NAT 类型、TCP 回退可行性、打洞建议）

### 3.2 明确不做的（用户决策）

- **中继兜底**：不做（框架定位纯 P2P，避免服务器流量）
- **TCP 回退**≠中继：是直连；已实现
- 对称 NAT 对对称 NAT：打洞失败时只输出诊断报告

## 4. 关键设计决策与"坑"记录（重要！）

1. **AAD = 包体前 12 字节（sessID+ctr）**。加密必须先 `BumpCtr()`、把 ctr 写进 AAD 再 `SealWith`——历史上"先加密后填 ctr"导致收发 AAD 不一致全被拒收，排查了很久。
2. **rudp 必须按序上网**：曾有"多处 goroutine 直接 sendto"导致同连接帧乱序、SACK 重传风暴。现在每连接一个 FIFO `sendQ` + 专职发送协程；连接关闭时 `sendOnce close(sendDone)` 收口。
3. **写阻塞前必须冲刷**：`write()` 在窗口满等待前要把已创建的帧发上线，否则对端无数据可确认、只能 RTO 兜底（表现为"涓流"）。
4. **打洞探测的回声风暴**：handlePunch 回探测会形成风暴淹没 socket（表现为 RTT 300ms+、伪 RTO 坍缩）。现状：确认后不再回、同地址 200ms 限速、打洞结束必须 `puncher.Stop()` 注销 handler。
5. **socket 缓冲要大**（4MB）：突发在途超内核缓冲会被静默丢弃。
6. **Windows 回环地址可能报 0.0.0.1**：NAT 判定需把它当直连处理，否则误判对称型。
7. **DPAPI syscall 参数个数必须对**（CryptProtect/Unprotect 各 7 个参数，曾漏 dwFlags 导致段错误且无栈可查）。
8. **握手重发必须节拍化**：事件驱动的 continue 重发会形成洪流（12s 内 180 万包）。现在 ticker 1s 节拍 + 陈旧事件静默丢弃。
9. **TCP 打洞角色分工**：同时互拨会产生多条连接且两端配对错乱；改为 Dial/Listen 角色分工后天然收敛到一条。`matchHS` 对流通路按 `ev.Tr`（传输指针）匹配、UDP 按地址匹配。
10. **测试服务器用唯一端口**（21000+2n）并 `WebDisabled: true`，否则 config.json 默认 9000/9100 会互相冲突。
11. **heredoc 写 Go 代码时 `\n` 会被 shell 展开成真实换行**，导致 string literal not terminated——写 Go 源码的脚本要用 chr(10)/chr(92) 构造，或改用 Edit 工具。
12. **CGO_ENABLED=0** 全部构建；`go test -race` 需要 gcc（本机未装，见 §6）。
13. 调试开关：`P2P_DEBUG_STREAM=1`（流端点收发）、`P2P_DEBUG_HS=1`（握手事件，探针代码大部分已清理）。

## 5. 测试体系

- `pkg/rudp`：直连 pipe 台架 + 双向丢包 20%/40% 互传、flush 回调、EOF、帧编解码 roundtrip + fuzz
- `pkg/api` e2e（真实服务器进程，唯一端口）：
  - TestE2EConnectAndMessages（打洞/双向消息/应用级确认/关闭传播）
  - TestE2EFileTransfer（4MB + SHA 校验）
  - TestE2EResume（中断→重连→断点续传）
  - TestE2EAutoReconnect（对端关闭→自动重连→未完成文件自动续传）
  - TestE2EFileNameCollision（重名自动改名）
  - TestE2ENegative（错误 KEY/未注册 ID/对死节点打洞失败报告）
  - TestE2ETCPFallback（**DisableUDPPunch 强制走 TCP**：握手/消息/ack/1MB 文件/Stats 全链路）
  - TestIdentityRoundtrip / TestIdentityNoFile / TestKeyLength / TestV6Candidates
- `pkg/server`：allocID 升位、限流器
- `pkg/tcpunch`：Listen/Dial 回环互通
- `pkg/wire`/`pkg/signaling`：fuzz（畸形包）

## 6. 未完成 / 待办（按优先级）

**马上可做（上一轮评审的 B 组，未实施）**
1. Web 登录防爆破（失败限速/锁定）
2. 管理密码哈希存储（现明文存 config.json；兼容旧明文自动升级）
3. `max_devices` 设备数上限
4. （可选）管理台 HTTPS 证书配置

**功能完善**
5. KEY 管理：`resetkey` 命令 + 临时 KEY 模式（服务器端已支持，缺客户端接口）
6. TCP 模式性能：TCP 通路上跳过 RUDP 重传（现在双重可靠，浪费 CPU/带宽）
7. 服务器指标时序记录（在线数/连接次数趋势图）

**工程质量**
8. 基准测试（回环+丢包注入吞吐/延迟）
9. systemd/Windows 服务部署模板

**已知小问题**
- `cgo` 包不参与 `go test -race`（包约束排除）；DLL 层通过 ctypes 双进程实测验证（见 §6.1）
- `pkg/session/file.go` 中发送方 `finish(false)` 后 `sendFiles` 保留（供续传），但会话 Close 时这些记录未清理，长会话多次失败会积累（影响极小）
- `pkg/api/api.go` Connect 的 TCP 阶段 `stop` 通道已无生产者（Dial 内部有 deadline），可简化
- CLI `dirName` 已删除但 `sessions` 显示不含传输协议（可用 `stats` 查看）
- Web 管理台 `unban` 后设备需等下一次心跳才恢复在线显示

## 6.1 竞态检测与 DLL 验证记录（2026-08-29，MinGW-w64 就绪后）

**竞态检测**（`CGO_ENABLED=1 go test -race ./pkg/...`，api 包另加跑 3 遍压力）：**0 竞态**。

发现并修复 1 个真实竞态：
- **回调注册 vs 回调执行**：`sess.OnMessage(...)` 等回调 setter 直接写字段，而分发协程/收包路径并发读取。会话建立后再注册回调（测试与真实应用常态）即触发。修复：`Session.cbMu sync.RWMutex` 保护全部回调字段，读取统一走 `getOnMessage()` 等 getter（pkg/session/callbacks.go）。

**DLL 首次真实编译验证**（此前无 gcc 从未编译过，一次暴露 3 个问题并全部修复）：
1. `C.memcpy` 未声明 → 补 `#include <string.h>`
2. cgo 不能直接调用 C 函数指针 → 增加 `c_call_message/state/progress/done` 静态包装
3. **`p2p_connect` 创建的主动会话未接线事件回调**（只有被动连入的会话接线），导致 DLL 侧主动连接方永远收不到消息/进度事件 → 抽出 `wireSession()` 供两条路径共用。经 ctypes 双进程实测：DLL-A ↔ DLL-B 双向消息互通 ✅

DLL 已纳入 `scripts/build-all.sh`（有 gcc 时自动构建 `dist/p2p-windows-amd64.dll`）。

**32 位 DLL 与易语言支持**（MinGW-w64 i686 工具链，`pacman -S mingw-w64-i686-gcc`）：
1. cgo 在 windows/386 下导出为 cdecl，而易语言/VB/Delphi/C# 的 DLL 调用固定按 **stdcall**（被调方清栈），直接调用报"错误6：调用DLL命令后发现堆栈错误"（函数实际已执行，但易语言检测到 ESP 不平衡且该错误致命）。纯调用方无解，必须 DLL 侧适配。
2. 方案：`cgo/exports_stdcall.c` 导出壳——Go 实现全部改名 `p2p_*_impl`（仍 cdecl），壳层以公开名 `p2p_*` 二次导出：32 位 Windows 为 `__stdcall`（构建配 `-Wl,--kill-at` 去掉 @N 装饰），64 位/Linux 为默认约定。公开 ABI 名称全平台不变，C/C#（x64 单一约定）与既有消费者零影响；C 消费方用 `cgo/p2p.h` 的 `P2P_CALL` 宏自动适配。
3. 验证：32 位 C 宿主内联汇编核对 15 个调用点调用前后 ESP 全部平衡（即易语言的检查点）；21/21 导出名 GetProcAddress 命中；完整业务流（启动→ID/KEY/NAT→轮询→停止）跑通；amd64 ctypes 全流程冒烟通过。
4. Web 管理台功能补全：swarm 登记删除/清空（/api/swarm/delete|clear，管理操作）；peer 来源 IP（announce 记录 RemoteAddr，不信任自报）；P2P 流量速率监控曲线（metrics 采样全局收发字节，前端差分）；事件关键词搜索+分页；设备详情面板（相关事件+参与的共享）；服务器信息卡（Go 版本/内存/协程/工作目录）；暗色模式；轮询暂停/手动刷新；图表 hover 数值提示；监控页停留自动重绘（修复）；接口并行拉取；纳秒时间戳解析兼容。
5. swarm 做种完善：上传限速生效（serveSwarmChunk 统一路径）；上传量公告统一到 node 层（主动连接与入站两条 provider 路径一致）；Node.Close 取消进行中的下载任务；新增 swarm 生命周期/取消单测。
6. **API 协议版本机制**：客户端注册时上报协议版本（wire.APIVersion=1）；服务器校验 <1 拒绝并返回升级提示文本（客户端原样透传给最终用户）——为将来协议不兼容升级预留强制升级通道
7. **Web 管理台增强**：设备表 KEY/群组列 + 点击复制（toast 3 秒提示）；文件/事件/设备全列表分页（100/页）+搜索；群组查询视图（?qz=群组名）重做为与管理台一致的完整布局（统计卡片/成员/文件分页表，无配置/重启/KEY）；公开接口 /api/group 支持分页（默认/最大 100，含总页数）与群组汇总
8. **易语言侧配套**：文本到字节 修复消息截断；读大缓冲文本 自动扩容；新增 p2p_节点启动ID/共享文件/下载文件带哈希/取消下载 命令
9. **设备累计上传统计**：下载方按块上报贡献（/swarm/credit，同 IP 互传由服务器自动排除）；重置周期可配置（每天 0 点/每周/每月/不重置）；设备表与游客页显示累计上传并支持按上传量排序
10. **信令防篡改+防重放（可配置）**：config 开关 sig_secure + 时间窗 sig_replay_min（分钟）+ api_secret；开启后所有信令帧必须携带 [时间戳+随机数+HMAC] 信封（重放包静默丢弃）；客户端全自动适配、无需 p2p_设API密钥——启动时从 /api/security 自动获取密钥与服务器时间（时钟偏差自动校正），密钥不符/包不合法/时间戳过期时由错误应答（SEC:密钥|窗口|服务器时间）自动下发并重试，全程对用户与开发者无感
11. **其他修复**：轮询事件空文本残留旧指针导致的乱码（use-after-free）；文件传输完成事件显示文件名；p2p_share_file 返回结果（0/-1）；服务器进程收到 Ctrl+C/关闭信号后显式退出
12. **管理台空白页修复（浏览器实测验证）**：共三处问题叠加——① setup 返回对象引用了未声明的 devSort（ReferenceError 崩溃）；② 模板丢失登录视图（未登录时 v-if/v-else-if 均不命中，整页空白），已补回登录页（回车提交/错误提示）；③ 设备/事件页签的分页器引用了未从 setup 返回的 devFiltered/evFiltered（TypeError 炸掉管理台分支渲染），已加别名导出；附带修复暗色模式开关不实时生效（watch 补 classList 切换）。本地浏览器全流程回归通过：登录页→登录→设备/文件/事件/监控/配置五个页签→图表绘制→群组查询视图→暗色切换，控制台零报错
13. **信令安全全自动适配**：/api/security 下发密钥+服务器时间（tracker-only 模式同样可用）；SEC 错误应答升级为 密钥|窗口|服务器时间 三段式（旧客户端向后兼容）；时间戳过期不再静默丢弃而是下发安全参数；客户端登录/心跳/信封时间戳统一走服务器校准时钟
14. **构建环境修复（DLL）**：Git Bash 下构建 cgo DLL 时，PATH 中 Git 自带的 Git\mingw64\bin 排在 C:\msys64\mingw64\bin 之前，cc1.exe 误加载 Git 版运行时 DLL 触发 STATUS_ENTRYPOINT_NOT_FOUND 静默死亡（表现为 "cgo.exe: exit status 2" 无任何输出）；build-all.sh 已将 /c/msys64/mingw64/bin 前置并显式指定 CC
15. **管理台配置页补全 + 上传统计增强**：① 配置页新增 版本控制（min_api_version + 拒绝提示）、信令安全（防篡改/防重放独立开关 + 时间窗分钟数 + 密钥展示；开启任一开关自动生成密钥，旧配置 sig_replay 缺省时继承 sig_secure）、上传统计（清零开关 + 周期天数 + 同 IP 互传计入开关）；第二 IP 补充用途说明。② 累计上传清零改为全局周期锚点（保存/启动当日 0 点起算，每满 N 天的 0 点清零，不足一天按次日 0 点），/api/overview 与 /api/group 下发 upload_reset_days/upload_next_reset，设备管理页与游客群组页同步显示下次清零时间。③ DLL 下载完成/进度事件 text 改带原始文件名（清单登记名 → URL 文件名 → 本地输出名），DownloadTask 新增 Workers（并发拉取协程数）与 DisplayName()
16. **限速修复（覆盖面+精确性）**：① 会话文件传输（SendFile 发送/接收）此前完全未接限速器——session.Params 新增 RateLimit 钩子，api 层注入节点限速器，文件传输两方向均受上传/下载限速约束（swarm 路径此前已接入）。② 令牌桶欠账模型修复：块大小（256KB）大于桶容量（限速值 1s 的量）时旧模型记账丢失导致实际速率超限（100KB/s 设定实测 ~164KB/s），改为余额可为负的精确记账，2MB@100KB/s 实测 19.7s（理论 20s）。计时回归测试 TestE2EFileTransferRateLimited 覆盖
17. **群组归属即时显示（presence）**：设置群组密钥（p2p_设群组密钥/AppendSwarmGroupKey/SetSwarmGroupKeys）后立即向 tracker POST /swarm/presence 申报归属，管理台设备表“群组”列即时可见，无需等首次 P2P 共享/下载；服务器重启后由重连周期自动重新申报；开放模式修复（组名取请求体，此前空组名被忽略表现为“必须先共享文件才显示群组”）；DLL 新增导出 p2p_group_members（群组成员分页查询）与 p2p_set_download_workers（下载并发线程数），exports_stdcall.c 补齐 stdcall 包装；/api/group 成员合并 presence 来源；会话统计文本重排版；下载默认并发数可配置
18. **全项目代码审查与三批次修复**（审查报告见会话；-race 在本 Windows 环境不可用，建议 CI/Linux 补跑）：
    - **第一批（崩溃+安全）**：onConnectChal 解锁后调用 lookupByAddrLocked/读 tcpAddr 的竞态（发起方快照并入临界区）；swarm registry 锁逃逸（listAll/getPeers 深拷贝 Peers、getManifest 返回值）；onLogin 检查 banned（封禁此前可被重新登录绕过）；限流移到信封校验之前+未知类别默认 300/min（封堵 SEC 应答 UDP 反射放大）；Node.Close 用 sync.Once 幂等；handlePunchReq 只清理本次创建的 puncher；登录 token 过期清理；管理台/tracker HTTP 服务加读写超时；tracker-only 与 TCP 观测 listener 纳入 cleanup（重启泄漏）。
    - **第二批（正确性）**：P2P 清单下载路径补终态 setState（此前 Wait() 永久阻塞、OnComplete 永不触发）；删除 httpDownloadAndRegister 的重复 RegisterManifest（含 Tracker 为 nil 时的 panic 路径）；Session.OnClosed 改多播（此前单槽被 cgo 覆盖导致 sessSet 泄漏）；SessionCount 真实计数；announce 时记录来源 IP（同 IP 排除此前对不发 credit 的做种方失效）；Cipher.Open 防重放窗口改增量淘汰（此前超限整表清空可被重放绕过）；s.fc 改 atomic.Pointer（保存配置与 UDP 循环竞态）；下载器：输出文件 O_TRUNC、WriteAt 错误检查、HTTP 兜底 Range 探测（不再对 200 全量响应按错误偏移写坏文件）、DIAG 调试残留删除；swarm_peer 重写（拨号失败不再拉黑、成功重置计数、per-peer 拨号单飞、迟到关闭不误删映射）；测试用例 4 修正（此前依赖回环打洞偶发失败才通过）。
    - **第三批（性能+清理）**：心跳验签移出全局锁（此前 ed25519 验签串行化全部信令）；注册公钥 pubIdx 索引（此前每 60s 探活 O(n) 双扫描）；限流键 IPv4-mapped IPv6 归一化；死代码清理（api fresh 分支/fmt 占位、cgo goKeepalive/占位检查/main 占位/重复 typedef、helpers.jsonUnmarshal、swarm_peer 死方法与字段、前端 body 死绑定）。
    - **第五批（会话/传输层深查修复 + 服务端加固收尾）**：
      - rudp：write() 旧时间戳修复（cond.Wait 后创建的段"出生即过期"引发伪重传，改为按段现取）；
      - 会话：RequestSwarmChunk 改按完整请求前缀匹配的等待表（此前仅按 chunkIndex 匹配且回调存取互相覆盖，多 worker/跨文件并发会错投块数据）；serveSwarmChunk 移出分发协程（256KB 响应不再阻塞用户回调）；文件接收成功路径 Flush/Close 错误检查（磁盘满不再静默产出损坏文件）；FIN 重传防重复回调（finished 通道标记）；TCP 模式心跳降频/死链放宽真正生效（此前调整的是局部拷贝）；断点等待先注册后发 header（RESUME_AT 竞态错位）；OnMessageSent 改经 dispatch 派发（不再阻塞端点读循环）；getConn 关闭竞态防护（shutdown 后新建 conn 泄漏）+ 全部调用点 nil 防护；Incoming 的 nextCh 读取加锁；畸形 HS2 静默忽略（不再终止握手）；endpoint 读循环持久错误退避；
      - 服务端：TCP 观测端口仅接受与设备 UDP 观测同 IP 的上报（无认证端口的污染防护）；/swarm/* 请求体统一 1MB 上限；swarm 登记 5000 条/清单 10 万块上限（429）；noteDeviceIP/uploadStats/presence 容量上限（伪造 node_id 防膨胀）；chals 死 map 与 checkAPIVersion 死包装移除；n.id 改 atomic.Uint32（relogin 改 ID 与心跳/申报竞态）；swarm 死导出清理（Announce/VerifyGroupHMAC/BitmapChunkCount/DownloadTask.Limits/DownloadConfig.OnComplete）。
      - 附注：Windows 环境无法运行 -race（TSan 分配失败），并发修复建议在 Linux/CI 补跑 go test -race ./pkg/...。
    - **第七批（文档/CI/版本收尾）**：README 安全设计更新（sig_secure/sig_replay 双开关独立说明、密钥自动协商、credit_same_ip/upload_reset_days/min_api_version 配置说明）；新增 GitHub Actions 工作流（.github/workflows/test.yml：Linux 上 go test -race 全量 + 多平台构建 + MinGW 交叉编译双 DLL 并上传产物——解决本机无法运行 -race 的问题）；DLL 版本串 p2p/1.1 → p2p/1.2；导出完整性校验通过（28 个导出全部有 stdcall 包装且在 386 DLL 导出表内）；全量测试两轮 9 包全绿。
    - **第六批（健壮性/体验收尾 + 回归测试）**：SendFile 立即返回（整文件哈希/header/断点协商移入后台协程，大文件不再阻塞调用方数十秒；打开/校验错误改经 OnFileDone 事件回报）；availablePath 重名 1000 次后时间戳后缀兜底（绝不覆盖既有文件）；发送方等待接收结果按文件大小伸缩（5 分钟 + 每 512MB 加 2 分钟）；cgo startDownload 固定 sleep 改状态轮询（至多 500ms，快速失败即刻返回）；新增回归测试 TestCipherReplayWindow（防重放窗口增量淘汰）、TestSwarmRegistryCaps（登记/块数上限）、TestTokenExpiryCleanup（token 过期清理）；浏览器全页签回归通过（含图表悬停/离开路径，零控制台错误）。
    - **第四批（剩余低优先项）**：配置 port=0（随机端口）时副端口/第二 IP 改用实际绑定端口（此前绑 0+1/0，NAT 检测整体失效）；默认 KEY 长度 6→8（6 位熵 ~29.7bit 可被离线爆破，8 位 ~40bit 且派生算法不变保持兼容）；lossy 弱网模拟延迟发出改拷贝缓冲（此前捕获复用缓冲导致模拟失真）；p2pnode 下载失败与启动失败区分提示、"use" 命令读写加锁；群组查询页设备列表改服务端分页（翻页重新拉取，>100 成员统计不再失真，搜索在当前页内过滤）；清理 swarm 死导出（Announce/VerifyGroupHMAC/BitmapChunkCount/DownloadTask.Limits/DownloadConfig.OnComplete/DefaultDownloadWorkers getter）；p2p_poll_event 文档补单线程轮询警示；下载协程 setErr 只记启动阶段失败（不再覆盖调用方最近的错误信息）。

**DLL 事件层两处修复**（易语言联调发现）：
1. 虚假"完成"事件：`swarm.DownloadTask.setState` 在下载**开始**（running 态）也触发 OnComplete(nil)，调用方先收到一条假"成功"再收到真实结果 → setState 仅在终态（done/error）触发回调。
2. 事件 text 指针不安全：Go string 不以 0 结尾，poll_event/回调直接把 `unsafe.StringData` 指针当 `const char*` 交出，跨过结尾读到堆垃圾（表现为 text 乱码或读取越界）→ poll_event 用 `C.CString` 复制补 0（保活到下次 poll，`lastText` 随之释放），同步回调路径 CString+用后即 free。
3. 失败原因可见性：FILE_DONE 失败事件的 text 由固定 fileKey 改为 `fileKey: 错误详情`，调用方能看到 http head 等真实失败原因。

**swarm P2P 端到端打通**（此前 P2P 拉块从未真正工作，一系列断点全部修复）：
1. 供应注册表无人写入（AddProvider 零调用）→ 改为 Node 级 `swarmFiles` 注册表 + trackSession 统一接线 provider（所有会话可服务拉块）；下载完成自动做种
2. 有清单下载路径 downloadWithManifest 只走 HTTP（SwarmDownloader 是死代码）→ 接入 P2P 优先+HTTP 兜底编排，含取消检查、清单 size 兜底（HTTP 源不可达仍可纯 P2P）
3. swarm 打洞/握手认证密钥两侧不一致：应答方固定用设备 KEY 或 swarmKeys[0] → 应答方对每把已信任群组密钥并行应答+逐把尝试握手；参与（下载/分享）群组时自动 AppendSwarmGroupKey
4. 服务器 SwarmConnectReq 的 HMAC 验证算法自相矛盾（expected 与 candidate 用不同 key，永不匹配）→ 统一为 proof=HMAC(GroupKey, challenge‖targetID‖nonce)（32B raw），白名单空=开放模式
5. **块响应解析偏移 bug**（P2P 最终症结）：响应=请求36B+len4B+data，B 端把响应前 4 字节（fileKey 前缀）当 chunkIndex 校验 → 永不匹配超时 → 改为 [32:36]
6. 验证：进程内双节点测试 TestSwarmP2PDownload —— 3 块全 P2P（HTTP=0）、内容一致、自动做种，0.7s

**文件唯一性语义重构（内容即身份）**：fileKey = 文件 SHA256（不再混入 URL）。
- 登记申报：库公开 `ShareFile(url 可选, groupKey, path)` / DLL `p2p_share_file`——自动计算块哈希+整包 SHA256，fileKey=内容哈希；URL 为可选 HTTP 兜底源（留空=纯 P2P）
- 下载分流：SHA256 空 → 纯 HTTP 下载（完成后自动算 SHA256 登记+做种）；SHA256 非空 → 服务器有共享则 P2P 优先（URL 为可选兜底），无匹配则回退 HTTP 并校验内容哈希一致（不一致报错不登记）
- 服务器重启自愈：重连监督协程每 60s 重新注册/登录（同公钥幂等，ID 服务器未重启则不变；重启则取新 ID），身份恢复后自动重新申报全部共享文件
- 顺带修复：纯 HTTP 路径对不支持 Range 的服务器会把整文件响应当单块反复写入（文件损坏）→ 探测 Range 支持，不支持退化为单请求全量下载；流式切块的末块哈希收尾丢失（EOF 误判）→ EOF 后统一收尾

**多块并发拉取**：下载编排改为工作池（默认 4 worker，DownloadConfig.Workers 可调）；
同一 peer 会话的块请求以锁串行（会话层单回调设计），跨 peer 并行；块哈希校验保证乱序到达
的正确性；HTTP 兜底加 60s 超时；任一块最终失败即中止。WebDisabled 的服务器现仍提供
tracker 端点（startTrackerOnly，此前 P2P 下载在禁用管理台时完全不可用）。

**文件唯一性（内容锚定）**：fileKey = sha256(url|整包SHA256)。下载方提供 SHA256 → 内容锚定（同 URL 不同内容互不污染+整包校验）；留空 → /swarm/lookup 跟随服务器最新清单。首下完成后自动注册锚定清单收敛。CLI/DLL 新增：`download`/`share`/`shared` 命令；`p2p_download_file_sha`/`p2p_download_cancel`/`p2p_share_file` 导出；下载任务真实句柄（原返回节点句柄）。

## 7. 版本/协议兼容性注意

- **候选地址 v2 格式**（含 proto 字段）：新旧二进制信令不兼容，混部会 login 失败（"bad login payload"）
- PUNCH_REQ 字段顺序：`targetID + ctrlAddr + ctrlNAT + chalNonce + cands`（曾因与客户端解码顺序不一致排查过）
- 服务器重启后老 config.json 兼容；新部署会自动生成默认配置（admin 密码 admin123，务必提醒修改）

## 8. 快速命令

```bash
# 全量测试
go test ./... -count=1 -timeout 600s

# 本地起服务器 + 两个客户端
go build -o bin/p2pserver.exe ./cmd/p2pserver && go build -o bin/p2pnode.exe ./cmd/p2pnode
bin/p2pserver.exe -port 19400
bin/p2pnode.exe -server 127.0.0.1:19400
bin/p2pnode.exe -server 127.0.0.1:19400
# 客户端命令: connect <ID> <KEY> / send / ack / sendfile / stats / diag / sessions / quit
# 身份一次性：两个节点每次启动都注册获得新 ID/KEY，用 Web 台或启动日志查看

# 交叉编译全部平台 → dist/
./scripts/build-all.sh

# 构建 DLL（需 MinGW-w64）
go build -buildmode=c-shared -o p2p.dll ./cgo
```

## 6.2 P2P 文件加速下载（swarm）实施记录

设计文档：P2P_DOWNLOAD_DESIGN.md v2（简化版，已确认）

**已实现（M1 基础框架）：**
- `pkg/swarm/` 新包：TokenBucket 限速器、协议（fileKey/chunk 编解码）、tracker HTTP 客户端、DownloadTask（HTTP 下载+登记+进度）
- `pkg/server/swarm.go`：swarm 登记表（manifest/peer位图/计数）+ `/swarm/register|announce|peers|manifest` HTTP 接口（GroupKey HMAC 鉴权）
- `pkg/api/swarm.go`：`node.DownloadFile` / `node.SetUploadLimit` / `node.SetDownloadLimit` 门面
- config.json：`swarm_group_keys` / `shared_dir`
- 竞态检测全绿

**M2 待做：**
- P2P 块拉取：swarm 会话通道（块请求/响应协议已在 protocol.go 定义），需 ConnectSwarm（GroupKey 握手接线）
- 断点续传状态文件（`.swarm.json` 块位图）
- Web 管理台"文件共享"页

## 9. 文档索引
| 文件 | 内容 |
|---|---|
| README.md | 使用说明、快速开始、安全设计、已知限制 |
| DESIGN.md | 整体设计 + 全部评审决策（含 9.1 加固项清单） |
| PROTOCOL.md | 字节级协议规范（外层包头/握手/信令/候选编码/ID/KEY 规则） |
| PROJECT_STATUS.md | 本文件（进度与交接） |


## 后续阶段记录

- **第九批（下载器调度、HTTP Range 与 Node 限速）**：
  - `SwarmDownloader` 增加 bitmap 优先、健康度排序、每 peer 单请求约束、短退避、坏块即时移除、动态 tracker 刷新；manifest 的 size/chunk_size/chunk_hashes 作为 P2P 权威元数据；API 层写入真实 NodeID；任务支持 context 取消，终态/完成回调幂等。
  - HTTP 路径统一严格验证 `206 + Content-Range + 精确 body 长度`，Range 探测单飞且带 context；HEAD 失败/无 Content-Length 回退 whole 流式下载；whole/Range 路径均检查读写错误、支持取消、输出截断，避免 200 全量响应按偏移写坏文件。
  - `RequestSwarmChunkContext` 支持取消中断 P2P 请求；Node 限速器从包级全局改为 Node 级，同一进程多个节点互不影响；新增 `download_test.go`、限速隔离与取消/Range/manifest-only 回归测试。
  - 编译验证：`go vet ./pkg/... ./cmd/...` 通过；全量 `go test ./pkg/... -count=1` 两轮通过；全平台服务端/节点与 amd64/386 DLL 重新编译并同步 19 个产物。

- **第八批（发布验证与环境诊断）**：新增 `scripts/smoke.sh` 真实二进制冒烟脚本（服务端/节点注册、共享、消息、P2P 下载校验）；修复脚本 Windows 路径与防火墙规则处理、有效 HTTP 源配置。Windows 本机的两个真实 CLI 进程间 UDP 入站仍可能受网络策略阻断，脚本会保留日志并明确报告；Go 层 e2e 已覆盖同一协议路径且全绿。新增 README/CI 配置说明延续有效。
- **回归结果**：`go vet ./pkg/... ./cmd/...` 通过；`go test ./pkg/... -count=1` 全部通过；19 个跨平台/DLL 产物重新编译并同步。
