# 06 · 构建 · 测试 · 发布

---

## 1. 工具链要求

| 项 | 要求 | 备注 |
|---|---|---|
| Go | **1.23+**（`go.mod` 声明 `go 1.23`） | CI 固定 `1.23`；本地实测可用更高版本 |
| 模块名 | `p2p` | `import "p2p/pkg/api"` |
| 第三方依赖 | `golang.org/x/crypto`（协议栈）· `modernc.org/sqlite`（群组库，纯 Go）· `gorilla/websocket`（管理台推送）· 间接 `x/sys` | 协议核心零依赖；新增依赖前看 [01 §1](01-architecture.md) 的理由表 |
| C 工具链（仅 DLL/so） | MinGW-w64（Windows）、GCC（Linux）、clang（macOS） | 纯 Go 二进制不需要 |

---

## 2. 本地构建

### 2.1 程序

```bash
go build -o bin/p2pserver.exe ./cmd/p2pserver
go build -o bin/p2pnode.exe   ./cmd/p2pnode
```

跨平台（无 cgo）：

```bash
GOOS=linux  GOARCH=amd64 CGO_ENABLED=0 go build -o dist/p2pserver-linux-amd64 ./cmd/p2pserver
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o dist/p2pserver-windows-amd64.exe ./cmd/p2pserver
```

> **必须显式 `CGO_ENABLED=0`**：默认开启时标准库 `net` 会拉起 `runtime/cgo`，
> 交叉编译需要目标平台的 C 编译器，缺失即失败。

### 2.2 动态库

```bash
# Windows DLL（需 MinGW-w64 在 PATH）
#
# -ldflags "-s -w" 在 Windows 上是**必须**的（Debian 13 上实测：同样的
# 源码不加 -s -w 的 .so 也能正常 dlopen，这是 PE 与 ELF 的差异）。
# 不剥离时，调试段的 VirtualAddress 会被算到远超 SizeOfImage 的范围
# （实测 section VA=0x56640000 vs SizeOfImage=0x279000），
# Windows 用 ERROR_BAD_EXE_FORMAT(193) 直接拒绝 LoadLibrary。
# 此时导出表、导入表、文件长度全都正常，静态检查看不出任何问题，
# 但任何宿主（C/C#/Java/Python）都加载不了。scripts/check-abi.py
# 会检查 PE 结构，scripts/abi_load_check.c 可做运行时核对。
go build -buildmode=c-shared -ldflags "-s -w" -o p2p.dll ./cgo

# Linux so
go build -buildmode=c-shared -ldflags "-s -w" -o libp2p.so ./cgo

# macOS dylib
go build -buildmode=c-shared -ldflags "-s -w" -o libp2p.dylib ./cgo
```

32 位 Windows 交叉编译（仅 Windows 目标；`__stdcall` 去装饰）：

```bash
CC=i686-w64-mingw32-gcc GOOS=windows GOARCH=386 \
  go build -buildmode=c-shared -ldflags "-s -w -Wl,--kill-at" -o p2p-windows-386.dll ./cgo
```

#### 2.2.1 导入库（`.a`）与 `.def`：`-lp2p` 链接的必要条件

**这是曾经的一个真实缺口**：`build-all.sh` 早期只产出 DLL 与头文件，
不生成 `.def` 和导入库。后果是 examples 里所有用 `-lp2p` 链接的示例
（`c/demo.c`、`cpp/demo.cpp`、`linux/Makefile`）在真机上**根本链接不上**：

```
undefined reference to `p2p_last_error'
```

而示例的头注释正写着 `gcc demo.c -o demo.exe -L. -lp2p`。
只有走运行时加载的宿主（Python ctypes / Java JNA / C# P/Invoke / 易语言）
不需要导入库，所以这个缺口长期没被发现——**示例能跑 ≠ 示例能按文档方式编译**。

现在 `build-all.sh` 会从 DLL 导出表反推 `.def`，再经 `dlltool` 生成
`libp2p.a`，并复制一份短名 `p2p.dll`：

| 产物 | 用途 |
|---|---|
| `p2p-windows-amd64.dll` | 带平台后缀，便于分发时区分 |
| `p2p.dll` | **短名**：宿主代码里写的是 `"p2p.dll"`，Windows 按文件名加载 |
| `p2p-windows-amd64.def` | 导出清单（从 DLL 反推，不手工维护） |
| `libp2p.a` | **导入库**：`gcc demo.c -L. -lp2p` 才能链接成功 |

**文件名必须是 `libp2p.a`**：GNU ld 的 `-l<name>` 只查 `lib<name>.a` /
`lib<name>.dll.a`。生成 `libp2p-windows-amd64.a` 时链接依然失败——
实测过，导入库明明生成了却还是 `undefined reference`。

`scripts/check-examples.py` 现在会做**真实编译 + 链接**（有 `dist/` 产物时），
不只是 `-fsyntax-only`：后者在函数有原型时会放过拼错的调用，只有真的链接
一次才暴露导入库缺失、符号名不符、调用约定不匹配。

### 2.3 一键全平台

```bash
bash scripts/build-all.sh       # 输出到 dist/
```

`build-all.sh` 会用 `git describe --tags --always --dirty` / `git rev-parse --short HEAD`
/ 当前 UTC 时间注入 `p2p/pkg/buildinfo.{Version,Commit,BuildTime}`，因此产物的
`-version` 与 `/healthz` 能报告真实发行版本。手动构建时如需相同效果：

```bash
go build -ldflags "-X p2p/pkg/buildinfo.Version=1.2.3   -X p2p/pkg/buildinfo.Commit=$(git rev-parse --short HEAD)" ./cmd/p2pserver
```

未注入时 `Version` 为 `dev`。

脚本做的事（顺序）：

1. 运行 `python scripts/check-abi.py`（无 Python 则跳过并警告）。
2. Windows/Linux 全架构 `p2pserver` / `p2pnode`（`-trimpath -ldflags "-s -w"`）。
3. Linux `libp2p-<label>.so`——**仅在探测到对应 C 交叉工具链时**产出。
4. 把人工维护的 `cgo/p2p.h` 复制为 `dist/p2p-windows-amd64.h` / `dist/p2p-windows-386.h`；
   go 自动生成头另存为 `*.generated.h`（仅供核对，不作为 ABI）。
5. 编译 `scripts/abi_load_check.c`，对每个与本机同架构的共享库做**真实加载**核对
   （见 2.4）；交叉架构的产物跳过并打印原因。

---

### 2.4 产物必须做加载核对

`-s -w` **只在 Windows 上是必须的**（ELF/Mach-O 不因调试段而失效，见下）。
对所有 `c-shared` 统一加上它的理由是"一致性 + 版本注入 + 体积"。
比 `-s -w` 更根本的是：**静态检查通过 ≠ 产物能用**。两类问题只有运行时加载才能发现：

| 陷阱 | 静态检查能看到吗 | 实测 |
|---|---|---|
| Windows：漏 `-s -w` → DWARF 段 VA 超出 `SizeOfImage` → `ERROR_BAD_EXE_FORMAT(193)` | ❌ PE 头合法、导出表齐全、文件长度正常 | ✅ 已复现 |
| musl 产物在 glibc 宿主上：`NEEDED` 是 `libc.so`，而 glibc 的 `libc.so` 是**链接脚本不是 ELF** → `invalid ELF header` | ❌ `nm`/`objdump` 只列符号 | ✅ 已复现 |

关于 `-s -w` 的一个实测结论：**它只对 Windows 是必需的**。
在 Debian 13 上用同一份源码构建剥离与不剥离两个 `.so`（8.2M vs 12M），
都能被 `dlopen` 并解析全部 33 个导出。ELF 的段表不因调试信息而失效，
PE 的 `SizeOfImage` 校验则会被调试段触发——这是两种格式的差异，不是
`-s -w` 的普遍要求。仍对所有 `c-shared` 加 `-s -w`，理由变成"一致性 +
版本注入 + 体积"，不再是"否则加载不了"。

musl 产物的处理：`verify_lib` 会先按默认路径试，失败且 label 含 musl 时
自动带 `LD_LIBRARY_PATH` 重试；两者都成功才算通过，并打印提示说明
"需要 musl 库目录，非缺陷"。**不能默默跳过**——它是最容易被误判成
产物损坏的场景，跳过就等于没检查。

用两个工具（都已接入 `scripts/build-all.sh` 与 CI）：

```bash
# 1. 静态：解析 PE，报出 VA 超出 SizeOfImage 的 section
python3 scripts/check-abi.py

# 2. 运行时：真的 dlopen/LoadLibrary，逐个核对 33 个导出
gcc scripts/abi_load_check.c -o /tmp/abi_load_check
/tmp/abi_load_check dist/p2p-windows-amd64.dll
#   核对 33 个导出，缺失 0
#   p2p_version() = 1
#   p2p_version_string() = p2p/v1.0.1 proto=1 windows/amd64 go1.27.3
```

> 在真实 Debian 13 上实测的结论与踩坑记录见
> [12-real-machine-verification.md](12-real-machine-verification.md)——
> 包括 Linux 上工具链误判导致构建中断、musl 产物需 `LD_LIBRARY_PATH`、
> `-s -w` 只对 Windows 必需。

`abi_load_check.c` 跨平台（Windows 用 `LoadLibrary`，其余用 `dlopen`），
退出码 0 = 全部可解析，1 = 加载失败或符号缺失，2 = 用法错误。
只能核对与宿主**同架构**的产物——386/arm 产物在 x86_64 上加载必然失败，
那不是产物的错；`build-all.sh` 与 CI 都会按架构自动跳过并打印原因。


## 3. 测试

### 3.1 命令

```bash
# 全量（cgo 包需要 MSYS2 的 CC，见下）
go test ./pkg/... ./cmd/... -count=1 -timeout 600s

# CI 同款：竞态检测
PATH="/c/msys64/mingw64/bin:$PATH" CC=/c/msys64/mingw64/bin/gcc.exe \
  go test -race ./pkg/... ./cmd/...

# 静态检查与格式
go vet ./pkg/... ./cmd/...
gofmt -l .            # 有输出即不合格

# 基准 / 模糊（CI 的 bench / fuzz 作业同款）
go test -bench=. -benchtime=1x -run='^$' ./pkg/rudp/ ./pkg/swarm/
go test -run='$^' -fuzz=FuzzXxx -fuzztime=30s ./pkg/wire/

# 死代码与可疑表达式（CI 已接入，固定 2026.2.2；可选工具，未安装时跳过）
staticcheck ./...

# 前端测试（46 个用例；纯逻辑 + 视图行为；CI 在 build 之前跑）
cd web && npm test

# 跨包覆盖率（回答"这个包真的被测到没有"）
python3 scripts/cross-coverage.py

# 一致性校验器
python scripts/check-docs.py       # 导出/路由/命令/配置/版本/链接
python scripts/check-abi.py        # C ABI 包装一致 + PE 结构
python scripts/check-examples.py   # 示例与 cgo/p2p.h 双向一致
python scripts/check-coverage.py   # 覆盖率门槛
```

`pkg/session` 的 `TestMain` 带 **goleak**：会话层是全项目起协程最多的地方
（dispatchLoop/controlLoop/tickLoop/controlWriter + 每个文件通道的发送泵），
且所有协程的退出都依赖 `Session.Close`。它抓到过真实问题：
`TestSessionOverTCP` 从不关闭会话、`sendFileLoop` 在关闭后回调永远不送达。

### 3.2 测试资产现状

| 包 | 测试文件 | 测试函数 | 覆盖重点 |
|---|---|---|---|
| `api` | 20 | 52 | 端到端（建连/消息/确认/文件/续传/重连/轮换/群发）、身份、限速隔离、信令安全、swarm 端到端与隔离、群组存在性/准入、坏 peer、credit、更新场景 |
| `server` | 28 | 176 | 注册签名、登录守卫、challenge 幂等与容量、manifest 冲突与 URL 校验、bitmap、credit 并发、lifetime 快照、swarmSeen 清理、事件环、指标、限流（公开/tracker 分表）、Web 鉴权全覆盖、群组后台/系统群组运维、WS、TLS、迁移与准入安全网、SPA 回退、清理内存、**信令入口**（限流分桶/IPv4-mapped 归一化/handle 畸形载荷/onNatTest 分支）、**配置热生效报告** |
| `swarm` | 8 | 42 | Range 解析与校验、peer 刷新/剔除、慢/死 peer、manifest URL 兜底、SSRF 拦截、HTTP 退避门、任务生命周期与取消、断点续传/位图/原子 meta |
| `rudp` | 7 | 18 | 丢包 20%/40%、乱序、重复、大消息、拥塞、停滞逃生、严格解析、fuzz、bench |
| `session` | 12 | 50 | 加固（握手/通道上限/跨会话同名）、流测试、文件大小上限与磁盘预检、群组会话隔离、**文件发送全路径**（成功/中断/取消/空文件/通道耗尽/限速/进度单调/续传清单）、版本门槛、goleak |
| `signaling` | 5 | 28 | 应答解析、拒绝映射、NAT 子类型校验；fuzz 注册载荷；**错误分支**（challenge status 越界/截断载荷/签名器异常长度/上报身份未配置） |
| `natdisco` | 2 | 5 | NAT 决策表、打洞结论文案 |
| `tcpunch` | 2 | 4 | 端口复用边界、报告 |
| `wire` | 2 | 3 | 严格解析 + fuzz（短包/尾随/未知枚举/溢出） |
| `endpoint` | 1 | 3 | punch 精确长度、短写处理、超长拒绝 |
| `secure` | 1 | 2 | 重放窗口、注册签名 |
| `groupstore` | 2 | 13 | 群组 CRUD、双密码分离（安全密码不能登录）、恢复/重置、schema 迁移、内存模式 |
| `lossy` | 1 | 3 | 透传/丢包/延迟 |
| `buildinfo` | 1 | 6 | 默认值/`String()` 各分支/`ProtocolVersion` 稳定性/`Compat()` |
| `cmd/p2pnode` | 1 | 5 | `-exec` 解析、命令来源、flag 校验（此前 `cmd/` 零测试） |

合计 **106 个测试文件、519 个 `Test` 函数、7 个 fuzz 目标、2 个 benchmark**
（可复现：`go test ./pkg/... ./cmd/... -list '.*' | grep -c '^Test'`）。

另有两套非 Go 测试：

| 位置 | 用例数 | 内容 |
|---|---|---|
| `web/test/api.test.ts` | 13 | 鉴权头按角色选择、401 清凭据+全局跳转、426 不清凭据、204/非 JSON 错误体 |
| `web/test/ws.test.ts` | 18 | 指数退避与抖动上限、票据失败安静降级、协议自适应（ws/wss）、close 后不再重连 |

前端只测纯逻辑，不测渲染——管理台是内部工具，UI 改一版就变；
但上面这些错了的表现是"界面照常渲染、数据悄悄错"，只有测试能发现。

### 3.3 端到端冒烟（真实产物）

```bash
bash scripts/smoke.sh              # 自动编译缺失产物
KEEP_WORK=1 bash scripts/smoke.sh  # 保留日志目录
UDP_PORT=19731 WEB_PORT=9100 bash scripts/smoke.sh
```

流程：起服务器 → 双节点注册上线 → 群组共享 → 建会话 → 消息互发 → P2P 加速下载（tracker 发现 + 打洞 + 分块）→ 内容校验。

### 3.3b 安全与数据完整性回归（一次性补齐）

| 测试 | 守护的不变量 |
|---|---|
| `api.TestSwarmChunkGroupIsolation` | 跨群组取块被拒；同群组仍可用；设备会话只能取公开共享 |
| `api.TestSwarmChunkDeniedMessageOpaque` | 拒绝错误不泄漏判定原因（防共享清单枚举） |
| `swarm.TestPartFileResume` | 位图落盘/恢复；内容参数不匹配时拒绝续传 |
| `swarm.TestPartFileCommit` | 成功后改名、清理 `.p2ppart`/meta/`.tmp` |
| `swarm.TestPartFileHashMismatchDiscards` | 哈希不符必须丢弃残片 |
| `swarm.TestPartBusy` | 同一输出路径并发下载被拒 |
| `swarm.TestPreparePartFileDiscardsStaleMeta` | 文件长度与 meta 不符时放弃续传 |
| `swarm.TestPartMetaAtomic` | 元数据写入原子（无半截 JSON） |
| `session.TestFreeSpace` | 本平台磁盘检查可用（不可用则 skip） |
| `session.TestRecvSizeLimitDecision` | 上限边界语义（含端点） |
| `session.TestDiskNeedAfterResume` | 续传时扣除已有部分；断点超目标返回 0 |
| `session.TestMaxRecvFileSizeZeroIsUnlimited` | 0 = 不限的兼容契约 |
| `server.TestHealthz` | 无需鉴权、不泄漏业务数据、HEAD 无 body、非 GET/HEAD 405 |
| `server.TestTrackerRateLimit` | 写端点 60/min 生效、读写分表、按 IP 隔离 |
| `server.TestTrackerLimitNilWebRL` | `webRL` 为 nil 时不 panic |
| `swarm.TestDownloadFailureThenResume` | **失败→续传集成**：3/8 块后失败，续传只请求剩余 5 块，内容哈希一致 |
| `swarm.TestDownloadResumeParamMismatchRestarts` | 内容变化时不用旧断点（请求全部块） |
| `swarm.TestDownloadCancelKeepsResume` | 用户取消也保留断点 |
| `server.TestChallengeTableCapacity` / `TestConnectAuthTableCapacity` | 两张表达到上限即拒绝，不越界 |
| `server.TestCapacityConstantsReasonable` | 上限不小于默认设备数（避免正常并发误伤） |
| `server.TestGCLoopDropsExpiredChallenges` | 过期挑战被回收、未过期不被误删 |
| `server.TestInstrumentSkipsFastRequests` | 快速成功请求不写日志（防刷屏） |
| `server.TestInstrumentLogsServerError` / `TestInstrumentLogsSlowRequest` | 5xx 与慢请求必须记录 |
| `server.TestInstrumentDoesNotLeakQuery` | 日志不含查询串（file_key/token） |
| `server.TestStatusRecorderPreservesResponse` | instrument 不改写状态码/响应体/响应头 |
| `swarm.TestCheckURLTargetRejectsInternal` | 14 类内网/保留地址全部被拒（含云元数据 169.254.169.254） |
| `swarm.TestCheckURLTargetRejectsBadScheme` | `file:`/`gopher:`/`dict:` 等 scheme 被拒 |
| `swarm.TestCheckURLTargetAllowsPublic` | 公网地址放行（否则兜底不可用） |
| `swarm.TestCheckURLTargetAllowPrivateSwitch` | 开关生效，但 scheme 校验不放松 |
| `swarm.TestIsPublicIP` | 地址分类边界（CGNAT/基准测试/保留段的上下界） |
| `swarm.TestSafeDoBlocksInternalTarget` | 校验发生在 `Do` 之前（目标收不到任何请求） |
| `swarm.TestErrURLNotAllowedRedactsURL` | 错误不含 userinfo 与 query |
| `swarm.TestFetchRangeRejectsInternalURL` | 真实入口 `fetchRange` 拒绝内网 |
| `swarm.TestManifestURLFallbackBlockedWhenInternal` | **漏洞场景回归**：`manifest.URL` 指向内网时下载方不发请求 |
| `swarm.TestHTTPFallbackGateIsSharedAcrossWorkers` | 退避状态是 worker 共享的（32 并发验证） |
| `swarm.TestHTTPFallbackSuccessUnlimited` | HTTP 唯一源 8 块 < 10s（修复前需 40s+） |
| `swarm.TestHTTPFallbackBackoffOnDeadSource` | 死源 3s 内只被请求个位数次 |
| `server.TestValidateManifestURL` / `TestRegisterManifestRejectsBadURL` | 坏 URL 不进 registry |
| `server.TestManifestURLCannotBeOverwritten` | 已登记源不被后来者篡改；空 URL 不清除已有值 |
| `server.TestManifestContentConflictRejected` | 内容字段不一致仍判冲突 |
| `api.TestShareTrackerReused` | 供块路径复用 tracker 客户端（不再每块新建连接池） |
| `api.TestAutoSeedDoesNotPropagateForeignURL` | **回归**：下载方做种成功且不改写他人已登记的源 |
| `session.TestGroupSessionRejectsSendMessage` 等 3 条 | 群组会话禁止发消息/带确认/传文件 |
| `session.TestGroupSessionDropsInboundCtrlUser` | **安全回归**：对端强行发 CtrlUser 时静默丢弃 |
| `session.TestUserSessionStillAllowsMessaging` | 设备 KEY 会话的消息能力未被误伤 |
| `api.TestSwarmSessionNotExposedAsUserSession` | **安全回归**：群组会话不出现在 `Sessions()` |
| `api.TestUpdateScenarioP2PSeedAndPull` | **场景回归**：自动更新 B 从 A 拉到 ≥80% 的块（修复前仅 8%） |
| `api.TestGroupMembersReturnsFiles` | 群组查询一次返回成员 + 文件清单（含 sha256/size/peers） |

### 3.3c 测试自身对全局状态的假设

`pkg/server` 的 `tokens` 是包级共享状态。`TestTokenExpiryCleanup` 曾断言
"全局 token 总数 ≤ 16"，而同包其它测试会写入 24h 有效的 token——`-count>1`
或测试顺序变化时误报（CI 用 `-count=1` 所以未暴露）。

现已改为**只断言本测试插入的过期条目被删除**。写涉及包级可变状态的测试时，
断言应针对"自己造成的副作用"，而不是"全局快照"。

### 3.4 测试端口约定

E2E 测试使用**确定性端口段**（而非随机临时端口），避免与同机其他进程撞号导致
TCP 回退监听 `EADDRINUSE`。新增 E2E 测试请沿用同一约定，见 `pkg/api/e2e_test.go` 顶部。

---

### 3.2 覆盖率有两套数字，用途不同

`scripts/check-coverage.py` 用**包内**覆盖率做门槛（`go test ./pkg/X/ -cover`），
它只统计"由 X 自己的测试触发的代码"。但本项目的分层是**上层测下层**：

| 包 | 包内 | 跨包合并 | 差距来源 |
|---|---|---|---|
| `pkg/server` | 61.5% | **76.5%** | `apiDevices`/`apiEvents` 等 HTTP handler 全由 `pkg/api` e2e 跑 |
| `pkg/groupstore` | 58.2% | **81.8%** | `List`/`SetDisabled`/`StatsOf` 包内 0%，但管理台 e2e 全走它们 |
| `pkg/signaling` | 57.6% | **77.2%** | `ConnectChallenge`/`ConnectReq` 由 e2e 触发 |
| `pkg/session` | 74.0% | **83.7%** | 文件传输在 e2e 里 |
| `pkg/swarm` | 72.3% | **78.7%** | 同上 |

**只看包内数字会做两个错误判断**：以为 groupstore 覆盖很差（其实 81.8%），
以及以为补包内测试是唯一出路（有时 e2e 已经在覆盖，缺的只是统计方式）。

`scripts/cross-coverage.py` 把多个入口的 profile 合并后给出真实数字。
两套数字都要看：包内门槛防止"新增代码没人测"，跨包数字回答"这个包整体够不够"。

**它也有盲点**：合并的是不同测试的**并集**，不是同一进程。所以它回答的
是"这块代码是否被任何测试跑到"，而不是"一起跑时是否有问题"——后者靠
`-race` 全量跑与 `smoke.sh` 的真实产物验证。

## 4. CI 作业（`.github/workflows/test.yml`）

触发：`push` / `pull_request`；`release` 仅 `v*` 标签。

```
test ──┬── build（12 平台矩阵）
       ├── dll（Windows 386/amd64，MinGW 交叉）
       ├── lib（Linux 386/amd64/armv7/arm64 + macOS amd64/arm64）
       └── release（v* 标签，汇总全部 artifact + SHA256SUMS）

ci-debug（test 失败时）：把诊断日志推到独立 ci-debug 分支
smoke（真产物端到端）/ bench / fuzz（独立作业）
```

### 4.1 `test` 作业步骤

1. `gofmt -l .` —— 有未格式化文件即失败。
2. `go vet ./...`。
3. `staticcheck ./...` —— go vet 不报的死代码（U1000）与可疑表达式
   （SA4000 `a || a`、SA4006 赋值后未使用）。此前只在 `.golangci.yml`
   里配置、CI 从未执行，所以 4 处死代码长期留存。
4. `go test -race -count=1 ./pkg/...`。
5. `python3 scripts/check-docs.py` —— 文档与代码对账。
6. `python3 scripts/check-examples.py` —— 示例与 `cgo/p2p.h` 双向一致。
7. 前端：`npm ci` → `npm test`（vitest）→ `npm run build` → 比对
   `pkg/server/web/dist` 是否与源码一致。
8. 构建抽查：`GOOS=linux/windows` + `CGO_ENABLED=0`。
9. 失败时打包 `ci-test.log` / `ci-build.log` / 端口占用快照为 artifact。

### 4.1b `smoke` 作业：真产物端到端

`scripts/smoke.sh` 用**真实编译产物**（`p2pserver` + 两个 `p2pnode`）走完整流程：

```
服务器启动 → 双节点注册上线 → 群组共享 → 会话连接 → 消息互发
→ P2P 加速下载（tracker 发现 + 打洞 + 分块拉取）→ SHA256 内容校验
```

**为什么必须独立一个作业**：这是唯一验证"编译出来的程序真能跑通"的检查。
单元测试全绿但二进制跑不起来（链接、初始化顺序、端口绑定、配置默认值）
不会被 `test` 作业拦住。此前这个脚本只能在 Windows 手工跑——因为产物名
硬编码成 `windows-amd64`，现在按宿主推导（`<os>-<arch>`），CI 的
`ubuntu-latest` 直接可用。

Linux 上不需要 Windows 那套防火墙规则（`netsh` 分支只在 MINGW/MSYS/CYGWIN
下进入）；失败时上传 `.smoke/` 下的日志目录。

**第 6 步为什么必要**：`docs/08` 早就写着"改导出要同步 `examples/`"，
但那只是告诫。改了签名而示例没跟，示例会静默失效直到用户报错。
脚本做双向检查——引用了不存在的导出会失败，某个导出没有任何示例也会失败
（后者当前是 0，`p2p_ensure_group` 的例子补在 `examples/c/demo.c`）。

### 4.2 产物命名

| 产物 | 命名 |
|---|---|
| 程序 | `p2pserver-<goos>-<goarch>[.exe]`、`p2pnode-…` |
| Windows DLL | `p2p-windows-<arch>.dll` + `p2p-windows-<arch>.h` |
| 其他库 | `libp2p-<os>-<arch>.<ext>` |

### 4.3 已知矩阵缺口

Windows ARM64 DLL **不构建**（Ubuntu 官方源无 `gcc-mingw-w64-x86-64-arm64`）。
Windows ARM64 宿主可运行 amd64 DLL（模拟）。如未来需要，须自建交叉工具链或改用 Windows runner。

---

## 4.4 覆盖率门槛

`scripts/check-coverage.py` 守六个包：`secure`（握手/加密/签名）、`signaling`（信令 RPC）、
`endpoint`（UDP 收发）、`swarm`（下载/限流）、`groupstore`（群组凭据）、`rudp`（可靠传输）。

基线存于 `scripts/coverage-baseline.json`，取实测值向下取整，容差 1.5 个百分点
（并发测试有时序抖动，rudp 实测可达 0.7 个百分点）。

**这类门槛防的是什么**：加固前 `secure` 只有 22.1%（X25519 握手、密钥派生、所有签名函数
覆盖率 0），`signaling` 17.4%，`endpoint` 17.1%，而 CI 全绿。加密代码的错误分支
（密钥不匹配、篡改、降级）是最难靠 e2e 覆盖、也最不该靠运气的地方。

覆盖率提升来自真实测试，不是门槛逼出来的空断言：

| 包 | 加固前 | 现在 |
|---|---|---|
| `secure` | 22.1% | **94.8%** |
| `endpoint` | 17.1% | **85.0%** |
| `wire` | 58.4% | **79.8%** |
| `swarm` | 66.3% | **70.5%** |
| `tcpunch` | 54.7% | **67.6%** |
| `signaling` | 19.2% | **56.8%** |
| `session` | 44.2% | **73.9%** |

确认提升是真实的之后，用 `python scripts/check-coverage.py --update` 刷新基线。
**不要**为了过门槛写无断言的空测试——门槛是防回落，不是产出指标。

---

## 5. 发布流程

```bash
git tag v0.1.0 && git push origin v0.1.0
```

- CI 触发 `release` 作业：下载全部 artifact → `sha256sum` 生成 `SHA256SUMS` → 创建 GitHub Release。
- 带连字符的标签（`v0.1.0-rc1`）自动标记 **pre-release**。
- `dist` 为空时 release 作业**显式失败**（避免发布"空串哈希"）。

手动出包（等价于 CI）：

```bash
bash scripts/build-all.sh         # 含 ABI 检查 → dist/
```

**发布前检查清单**

- [ ] `gofmt -l .` 干净
- [ ] `go vet ./pkg/... ./cmd/...` 干净
- [ ] `go test -race ./pkg/...` 全绿
- [ ] `python scripts/check-abi.py` 通过
- [ ] `python scripts/check-docs.py` 通过
- [ ] `python scripts/check-coverage.py` 通过（安全/协议核心包不低于基线）
- [ ] 若改动了前端：已重新构建 `p2pserver.exe`（前端 `go:embed`）
- [ ] 若改动了协议：`PROTOCOL.md` + `docs/03-protocol.md` 已同步
- [ ] 若改动了功能：`docs/04-features.md` 已同步（见 [09-doc-maintenance.md](09-doc-maintenance.md)）
- [ ] 若新增/修改了 C 导出：`cgo/cgo.go` + `cgo/p2p.h` + `cgo/exports_stdcall.c` 三处一致，示例已更新
- [ ] 若新增了 `/api/*` 路由：`mountWebRoutes` + 鉴权覆盖测试 + 文档

---

## 6. 开发环境注意事项（Windows 本机）

| 现象 | 原因 | 处理 |
|---|---|---|
| `go test ./cgo` 失败 | 需要 C 编译器 | 用 MSYS2：`CC=/c/msys64/mingw64/bin/gcc.exe` |
| 测试报 `EADDRINUSE`（TCP 监听） | 上一次运行的 `TIME_WAIT` 占住端口 | 用确定性但**不同段**的端口；或等待 60s |
| 无法运行 `-race` | Windows 本机不支持 TSan | 交给 CI（Linux） |
| `go build` 交叉编译报缺 C 编译器 | `CGO_ENABLED` 默认 1 | 加 `CGO_ENABLED=0` |
| 管理台改动不生效 | 前端是 `go:embed` | 重新构建二进制 |

## 管理台前端构建
前端源码在 `web/`（Vite + Vue 3 + TypeScript + Tailwind + ECharts 按需引入）。

```bash
scripts/build-ui.sh      # = cd web && npm ci && npm run build
```

**产物 `pkg/server/web/dist/` 必须提交进仓库**：`go build` 不能依赖 Node，
否则交叉编译矩阵、离线打包、CI 的纯 Go job 全部要装前端工具链。

一致性由 CI 的「前端产物一致性」作业保证：它重新构建并比对 `git diff`，
不一致即失败——防止仓库里的 dist 悄悄落后于源码（线上跑旧界面）。

只改后端时无需安装 Node：dist 已在仓库中。`.gitignore` 忽略的是
`web/node_modules/`、`web/dist/`（构建中间产物），**不忽略** `pkg/server/web/dist/`。
