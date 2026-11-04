# 变更日志

本文件记录本项目**用户可见的行为变化**。格式参考
[Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
版本号遵循[语义化版本](https://semver.org/lang/zh-CN/)。

## 版本号约定

项目里有三个互不相同的版本号，**不要混用**：

| 名称 | 位置 | 含义 |
|---|---|---|
| 发行版本 | `buildinfo.Version`（`-ldflags -X` 注入） | 给人看的发布号，如 `1.0.0` |
| 协议版本 | `wire.ProtocolVersion`（唯一真源，当前 `1`） | 线上语义兼容性；变化即不兼容 |
| 帧格式版本 | `wire.Version`（外层包头 `'P''2'Ver Type` 的 Ver） | 仅指字节布局 |

`min_api_version`（服务器配置）是**协议版本**的下限门槛：
低于它的客户端会在四个入口被拒绝——信令注册、P2P 握手、swarm 写端点、
以及客户端对服务器的反向校验。

## [1.2.3]

协议版本仍为 `1`，无协议变更。

### 修复（缺口 1–5）

- **`schema_version` 只在插入时写一次**：v1 建的库永远显示 `version=1`，
  即使已被 `ALTER` 补全到 v2。将来写破坏性迁移时依据它会判断错。
  现在迁移结束时纠正为当前形态；"库比程序新"（回滚部署）时报错并降级内存库。
- **`pkg/server` 信令 handler 本体仍是 0%**：上一轮补的是 `allowRate`、
  `handle` panic 兜底、`observedPayload`，但 `onLogin`/`onNatTest` 自己没测。
  补齐错误分支（bad payload / unknown id / bad signature / banned / bad sub）
  与 `readFull` 的短读处理。
- **`signaling.OnPunchReq` 是死代码**：被 `OnPunchReqWithNonce` 取代后没删。
  不带 nonce 无法把 PUNCH_ACK 与具体挑战关联，属设计缺陷而非"简化版"。
- **前端 12 个视图零行为测试**：引入 `@vue/test-utils` + `happy-dom`，
  补 ConfigView（热生效文案）、GroupsView（建群校验）、LoginView（双角色
  登录 + 恢复后必须清 token）。46 用例。
- **覆盖率数字误导**：`pkg/groupstore` 包内 58% 看着差，加 e2e 后是 82%。
  新增 `scripts/cross-coverage.py` 给跨包真实数字。
- **空文件传输竞态**：`TestSendFileEmptyFile` 约 1/15 概率超时 20s。
  根因是 `pendingResult` 在发完数据之后才注册，而空文件时接收方没有数据要等，
  在断点协商阶段就完成校验并回 `CtrlFileResult` —— 成功结果被丢弃，发送方
  干等到 5 分钟超时。修复：结果通道与断点通道同时、且在发 header 之前注册。
  连带修 `CtrlFileResult` 的分发：命中 `pendingResult` 后不能直接 return，
  因为发送方此刻可能仍在等 `resumeCh`（拒绝路径），否则拒绝结果被吞掉、
  发送方重发 header 到 3 次上限（`TestE2EFileReject` 100% 超时）。

## [1.0.1]

协议版本仍为 `1`，无协议变更（HS1/HS2 格式未动）。

### 修复

- `min_ver_msg` 默认值由"版本号过低，请升级到最新版本。"改为空。它与数字句
  拼接后会变成"版本号过低，请升级到最新版本。版本过低，最低接入通信协议的
  版本是:5，当前通信协议版本是:1"——同一句话说两遍。默认空只保留数字句；
  需要自定义提示时才填。
- swarm tracker 收到 `426` 时只报状态码（"tracker /swarm/register: 426"），
  把服务器响应体里的文案丢了——而那段文案正是唯一能回答"我差多少"的信息。
  现在优先透出响应体的 `error` 字段，非 JSON 响应体退化为状态码。
- `api.Config.MinServerProto` 是 `uint32`，握手门槛字段是 `uint8`，直接转换
  在配置 >255 时静默回绕（`uint8(256)==0` = 完全不校验）。改为钳到 255：
  宁可严格到无人能过（立刻可见地失败），也不悄悄放松。
- `rudp.Conn.Read` 在 FIN 到达时可能永久阻塞：`HandleFrame` 的按序 FIN 分支与
  `drainOOO` 的 FIN 分支置 `eofPending` 后都没有 `cond.Broadcast()`，而 `Read`
  只在 `Wait` **之前**检查该标志。FIN 若晚于 `Read` 进入 `Wait`，`Read` 只能靠
  `Tick`→`HandleAck` 的周期性广播偶然唤醒，否则永久挂死。这也让
  `TestEOFAfterFIN` 在 `-race` 下约 1/20 概率超时（基线同样可复现，
  与版本改动无关）。

### 修复（C ABI）

- **Windows DLL 无法被任何宿主加载**。`scripts/build-all.sh` 与 CI 的
  `c-shared` 构建都没有加 `-ldflags "-s -w"`，导致 cgo 生成的 DWARF 调试段
  其 `VirtualAddress` 被算到远超 `SizeOfImage`（实测 `0x56640000` vs
  `0x279000`），Windows 判定 `ERROR_BAD_EXE_FORMAT(193)` 拒绝 `LoadLibrary`。
  迷惑之处在于静态检查全绿：PE 头合法、导入表正常、33 个导出符号都在、
  文件长度正常——但宿主一个函数都调不到。实测最小 `c-shared` 示例同样触发，
  与项目代码无关，只与是否 `-s -w` 有关。

  新增两道防线：
  - `scripts/check-abi.py` 解析 PE，报出 VA 超出 `SizeOfImage` 的 section
  - `scripts/abi_load_check.c` 真的 `LoadLibrary` 并逐个 `GetProcAddress`
    校验 33 个导出；`build-all.sh` 在产物生成后调用

  同时 `build-all.sh` 不再写死 `/c/msys64/mingw64/bin/gcc.exe`，改为
  优先用它、否则回退到 PATH 上的 gcc（TDM-GCC 等）。
- `scripts/abi_load_check.c`：跨平台的共享库加载核对（Windows `LoadLibrary`，
  其余 `dlopen`），真的解析 33 个导出符号并打印 `p2p_version`。
  静态比对看不出"能编译但加载不了"，这个能。已接入 `build-all.sh`
  与 CI 的 `lib` 作业（按架构自动跳过交叉产物并打印原因）。
- Linux `.so` 与 macOS `.dylib` 的构建同样补上 `-s -w` 与版本注入
  （此前两者都没有，`.so`/`.dylib` 的 `p2p_version_string` 里版本号是空的）。
- `build-all.sh` 在 Linux 上会拿原生 gcc（`x86_64-linux-gnu`）去编
  `GOOS=windows` 的 DLL，在 `#include <windows.h>` 处硬失败；因 `set -e`
  整份构建就此中断，**后面的运行时加载核对根本跑不到**（Debian 13 实测）。
  现在要求候选 CC 的 `-dumpmachine` 含 `mingw`，否则跳过 DLL 并说明。
- musl 产物（`libp2p-linux-amd64-musl.so`）此前被 `verify_lib` 无条件跳过。
  实测它本身没问题：`NEEDED` 是 `libc.so`，而 glibc 的同名文件是链接脚本
  而非 ELF，所以默认路径必然报 `invalid ELF header`；带上
  `LD_LIBRARY_PATH=/usr/lib/x86_64-linux-musl` 就能正常加载全部 33 个导出。
  现在自动重试而非跳过，成功时打印"非缺陷"。
- CI 的 `lib` 作业补上 musl 矩阵项与对应的产物命名。

### 修复（配置生效语义）

- **管理台把所有配置都说成"需要重启"**。`apiConfigSave` 结尾是
  `s.fcPtr.Store(&fc)`，而 `conf()` 每次读都取这个原子指针——所以
  `min_api_version`、`sig_replay`、`swarm_group_keys`、`max_devices` 等
  **保存即生效**，只有端口/TLS/库路径这类启动时读一次的要重启。
  两种方向都误导：改 `min_api_version` 的人以为没生效就去重启；
  或以为重启前不改行为，而客户端已开始被拒。
  现在 `/api/config/save` 返回 `apply` 报告（`applied` / `need_restart` /
  `groups`），管理台按两组展示实际变更的字段。
  新增 `pkg/server/config_hot.go` 作为唯一真源，`TestConfigHotSemanticsCoverAllFields`
  反射比对 `FileConfig` 的 json tag——新增字段漏登记直接失败。
- **`SecurityView` 静默吞掉群组信息加载失败**：`catch(() => {})` 让页面
  照常渲染、字段全空，管理员会以为"这个群组没有数据"而不是"请求失败了"。
  现在显示错误并说明"群组统计不可信，但下面的操作仍可用"。
- 两处登出 `catch` 保持静默，但补注释说明**这是刻意的**（用户明确要离开，
  服务端吊销失败也必须清本地凭据并跳走；弹提示反而把人卡在已登录界面）。

### 修复（示例与新版本框架的接入一致性）

按"示例必须能接入当前版本框架、并能按文档方式编译"逐语言实测了一遍，
发现并修掉 4 个真实缺陷：

- **`build-all.sh` 从不生成导入库**。C/C++/Linux 示例的头注释都写着
  `gcc demo.c -L. -lp2p`，但 `-lp2p` 需要 `libp2p.a`，脚本只产出 DLL 与
  头文件——真机上必然 `undefined reference`。只有走运行时加载的宿主
  （Python/Java/C#/易语言）不受影响，所以缺口长期没被发现。
  现在从 DLL 导出表反推 `.def`，经 `dlltool` 生成 `libp2p.a`，
  并复制短名 `p2p.dll`（Windows 按文件名加载，带平台后缀的加载不到）。
  **导入库文件名必须是 `libp2p.a`**：GNU ld 的 `-l<name>` 只查
  `lib<name>.a`，生成 `libp2p-windows-amd64.a` 时链接依旧失败（实测过）。
- **C# 示例承诺 ".NET Framework 4.x 均可" 但完全编不过**。它用了 C# 6 的
  插值字符串、表达式体成员，以及 .NET 4.7.1 才有的
  `Marshal.PtrToStringUTF8`。Framework 4.0 自带的 `csc`（语言上限 C# 5）
  一条都过不了。已降到 C# 5：`$"{x}"` → `string.Format`、表达式体 →
  完整方法体、`PtrToStringUTF8` → 按 NUL 为界手写 UTF-8 解码（不越界读）。
- **易语言示例缺 3 个导出**：`p2p_broadcast_message`、`p2p_ensure_group`、
  `p2p_set_callbacks`。此前 `.txt` 示例被排除在覆盖率检查外（路径含空格/
  中文），所以 30/33 长期无人发现。已补齐到 33/33 并纳入要求。
- **`examples/c/demo.c` 的 `read_json` 是坏桩且没被调用**（`-Wunused-function`）。
  注释说"自动扩容重取"，实际是 `return -2` 直接放弃。改成真正的按需扩容，
  并在结尾用它输出统计/诊断——这个"负值 = 所需缓冲大小"的约定是宿主最
  容易踩的坑之一，示例应该正确演示。

### 修复（缺口 1–5）

- **`schema_version` 只在插入时写一次**：v1 建的库永远显示 `version=1`，
  即使已被 `ALTER` 补全到 v2。将来写破坏性迁移时依据它会判断错。
  现在迁移结束时纠正为当前形态，并对"库比程序新"（回滚部署）报错并降级内存库。
- **`pkg/server` 信令 handler 本体仍是 0%**：上一轮补的是 `allowRate`、
  `handle` 兜底、`observedPayload`，但 `onLogin`/`onNatTest` 自己没测。
  现在补上错误分支（bad payload / unknown id / bad signature / banned /
  bad sub）与 `readFull` 的短读处理。
- **`signaling.OnPunchReq` 是死代码**：被 `OnPunchReqWithNonce` 取代后没删。
  不带 nonce 就无法把 PUNCH_ACK 与具体挑战关联，属设计缺陷而非简化版。
  已删除，并在新方法注释里说明为什么它是唯一入口。
- **前端只有 2 个纯逻辑测试文件**：12 个视图零行为测试。引入
  `@vue/test-utils` + `happy-dom`，补 ConfigView（热生效文案）、
  GroupsView（建群校验：双密码不能相同/两次不一致/短于 8 位/验证码）、
  LoginView（双角色登录 + 恢复后必须清 token）。46 用例。
- **覆盖率数字误导**：`pkg/groupstore` 包内 58% 看着很差，加 e2e 后是 82%。
  新增 `scripts/cross-coverage.py` 给出跨包真实数字，`docs/06 §3.2` 说明
  两套数字各自的用途与盲点。

### 测试





- **补 `pkg/server` 信令入口测试**（此前 `onLogin`/`onHeartbeat`/`onNatTest`/
  `onConnectChal`/`onConnectReq`/`onConnectReport`/`allowRate`/`handle` 的
  panic 兜底全部 0% 覆盖，只被 `pkg/api` 的 e2e 间接触发）。
  新文件 `signaling_entry_test.go`：限流按 (IP, 类型) 分桶、同 IP 不同端口共用、
  IPv4-mapped 归一化、未知类型仍有限值、nil 地址不 panic、`handle` 对六类畸形
  载荷不 panic、`onNatTest` 五路分支、地址二进制往返（IPv4 + IPv6）。
  覆盖率 59.3% → 60.1%。
- **补 `pkg/signaling` 错误分支**（此前集中在成功路径）：
  `ConnectChallenge` 的 status 越界必须报错（而非当成"不在线"）、
  截断载荷不 panic、`SetSigner` 返回 0/1/63/64/128 字节都不崩、
  `ReportConnect` 未配置身份时返回明确错误。覆盖率 49.5% → 56.8%。

### CI

- 新增 **`smoke` 作业**：`scripts/smoke.sh` 用真实编译产物走完整业务流
  （服务器启动→双节点上线→群组共享→会话→消息→P2P 下载→SHA256 校验）。
  这是唯一验证"编译出来的程序真能跑通"的检查——单元测试全绿但二进制
  跑不起来不会被 `test` 作业拦住。
  为此把 smoke.sh 的产物名从硬编码 `windows-amd64` 改为按宿主推导
  （`<os>-<arch>`），Linux runner 直接可用；失败时上传 `.smoke/` 日志。



- **`pkg/session` 覆盖率 49.2% → 73.9%**。此前文件传输的发送路径
  （`SendFile` 9.1%、`sendFileSession`/`sendFileLoop`/`readFile`/`progress` 全 0%）
  只有 `pkg/api` 的 e2e 间接覆盖——e2e 只证明"一切正常时能通"，
  中断、取消、通道耗尽、限速、进度这些分支没人测。
  新增 12 个用例：成功路径（含落盘内容与 SHA 双重校验）、目录/不存在/会话已关、
  通道耗尽、会话关闭中断、进度单调性、限速钩子、空文件、群组会话拒绝、续传清单。
- **`pkg/session` 接入 goleak**（`TestMain`）。会话层是全项目起协程最多的地方，
  且所有协程退出都依赖 `Session.Close`。它立刻抓到两个真实的协程泄漏。
- 前端接入 **vitest**（31 个用例）：`lib/api.ts` 的鉴权头选择 / 401 清凭据与
  全局跳转 / 426 不清凭据；`lib/ws.ts` 的指数退避与抖动上限、票据失败安静降级、
  `close()` 后不再重连；`fmtBytes`/`fmtAgo`/`bitmapBits` 的边界。

### 新增校验器

- **`scripts/check-examples.py`**：`examples/` 与 `cgo/p2p.h` 双向一致。
  引用了不存在的导出 → 失败；某个导出没有任何示例 → 也失败。
  docs/08 早就写着"改导出要同步示例"，但那只是告诫，没有校验。
- **示例同步补齐所有语言**。第一版校验器只查"某个导出被至少一个示例用到"，
  而 `python/dll_demo.py` 一个文件覆盖 31 个导出 → 汇总永远是 33/33，
  掩盖了 C++/Java/C# 各缺 9~15 个的事实。改为**逐文件覆盖率**后
  c/cpp/java/csharp/python 五个主示例全部补到 100%：
  · swarm 全链路（`p2p_download_file`/`_sha`/`cancel`/`share_file`/
    `set_swarm_keys`/`group_members`/`set_download_workers`）
  · 群组准入（`p2p_ensure_group`）、限速（`set_upload/download_limit`）
  · 固定身份（`p2p_node_start_id`）、`p2p_set_api_secret`
  · `p2p_version` 与回调模式说明（`p2p_set_callbacks`）
  `linux/demo_linux.c` 保持最小加载示例（20% 下限），其 README 已写明
  "仅注册/上线/收事件，主动连接见 ../c/demo.c"。
- **staticcheck 入 CI**（固定 2026.2.2）。此前只在 `.golangci.yml` 配置、
  CI 从未执行，4 处死代码与 SA4000 因此长期留存。同时取消对测试文件的
  staticcheck 豁免——SA4000/SA4006 恰恰只在测试里出现过。

### 修复（会话层，补测试时发现）

- **会话关闭后用户回调永远不送达**。`dispatch` 用裸
  `select { case ch <- fn: case <-closed: }`，而 `dispatchLoop` 关闭即 return：
  在关闭路径上产生的终态回调（`OnFileDone` 失败通知）被静默丢弃，
  宿主的文件传输"卡死"而不是"失败"（实测中断后 30s 无回调）。
  改为 `dispMu` + `dispStopped` 标志：关闭后同步执行，并在 `dispatchLoop`
  退出前排空缓冲。裸 select 两个 case 同时就绪时随机选，会变成偶发丢回调。
- **`sendFiles` 表在成功路径上从不清理**：每传一个文件永久留一条记录
  （路径/文件名/计数），`UnfinishedFiles()` 随会话寿命无限增长。
  改为成功即删、中断保留（api 层在会话关闭后仍要读它决定续传谁——
  一刀切删会让"断线自动续传"整体失效，`TestE2EAutoReconnect` 会 60s 超时）。
- **握手在传输层已断时仍把 12s 窗口耗完**。`_ = tr.WriteTo(...)` 丢弃错误，
  底层已关闭时发起方与应答方都白等一轮，用户看到"握手超时"而真实原因是链路断了。
  改为连续 3 次写失败即中止。
- `SendFile` 在通道耗尽时报 "session closed"（实际是达到 `maxConnsPerSession`），
  排查方向完全错。改为区分两种原因并给出上限数字。

### 管理台

- 新增「P2P 统计」页（`/admin/p2p`，F-39）：UDP/TCP/会话/兜底四阶段成功率
  + 块来源饼图（P2P vs HTTP 兜底）+ 明细表。此前该端点只有 API、无界面，
  而它是排查"为什么下载走了 HTTP 而不是 P2P"的第一入口。
- 「共享文件」页新增「清空全部」按钮（F-44，带二次确认与影响说明）。
- 「配置」页新增「立即清理内存」按钮（F-42）。

### 其他

- 新增 `docs/12-real-machine-verification.md`：真机验证流程（instabox MCP
  配置、三个实测坑、验证清单），以及只在 Linux 上暴露的三类问题。
- 新增 `scripts/abi_load_check.c` 的实测记录与 `docs/08` §19/§20 两条陷阱。
- 删除 4 处死代码（`staticcheck -checks U1000` 全仓无剩余）：
  `server.randHex`（含"每 hex 字符须消耗 4 位随机"的注释教训，已移入文档）、
  `peerScheduler.busy`、`partfile.partExists`、`urlguard.checkURLTargetOrWrapped`。
- 清理仓库：删除 `instabox-api/`（第三方手册，含明文 API Key，已入 `.gitignore`）、
  根目录遗留的 `c.json`/`s.log`/`cgo.exe`、`bin/`、`dist/`、`.zcode/`、
  `pkg/server/.tmp`、`易语言示例/` 下的构建产物与 IDE 备份。工作区从 166M 降到 26M
  （不含 `web/node_modules`）。
- `api.Node.ServerProto()`：运行期查询服务器协议版本。
- `swarm_update_scenario_test.go` 的进度回调与主 goroutine 竞争写两个 int，
  `-race` 下偶发失败，改用 atomic。
- `TestEOFAfterFIN` 的读循环改为带 10s 超时的 goroutine：原先阻塞在 `Read` 里
  只能等 `go test` 整体超时，失败信息是 "test timed out"，看不出是 FIN/EOF 问题。

## [1.0.0] - 首个版本

### 协议

- **协议版本定为 1**（`wire.ProtocolVersion = 1`）。
- 版本门槛覆盖四类入口，统一错误文案：
  `版本过低，最低接入通信协议的版本是:N，当前通信协议版本是:M`。
  服务器配置 `min_ver_msg` 非空时作为**前缀**拼在数字句之前。
- 默认 `min_api_version = 0`：初始版本不拒绝任何客户端。提高门槛是运营决策，
  应在客户端铺开后进行（见 `docs/07-operations.md` 升级流程）。

### 不兼容变更（相对首个发布前的开发快照）

- **HS1 / HS2 握手包由 64 字节改为 65 字节**，末尾新增 1 字节协议版本。
  旧格式（64 字节）会被拒绝并报「握手包长度非法」。
  首个正式发布前无已部署客户端，此变更无实际影响。
- C ABI `p2p_version()` 的返回值语义明确为**协议版本**
  （此前是硬编码常量，与协议版本无关联）；`p2p_version_string()`
  改为 `p2p/<发行版本> proto=<协议版本> ...`。

### 新增

- 客户端可反向校验服务器协议版本：`api.Config.MinServerProto`
  （默认 0 = 不校验）、CLI 参数 `-min-server-proto`。
- HTTP 请求统一携带 `X-Protocol-Version` 头（客户端 → 服务器）。
- `/healthz` 与 `/api/security` 响应新增 `proto` / `min_proto` 字段。
- 管理台概览页展示服务器发行版本与协议版本。
- `api.Node.ServerProto()`：运行期查询服务器声明的协议版本。
