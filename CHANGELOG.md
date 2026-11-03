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
