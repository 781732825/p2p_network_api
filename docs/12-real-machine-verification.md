# 12 · 真机验证与远程测试环境

> 本篇记录**本机（Windows）验证不到、必须在真实 Linux 上才能发现**的问题，
> 以及如何用 instabox MCP 在远端 Linux 上跑完整验证。
>
> 建立本篇的直接原因：`scripts/build-all.sh` 在 Linux 上会中途退出，
> 导致新增的运行时加载核对**从未真正生效过**；而 `-s -w` 的必要性、
> musl 产物的可加载性这两条结论，在本机上只能猜、无法验证。

---

## 1. 为什么需要真机验证

本机是 Windows + MinGW，以下三类问题在当前环境**不可能被发现**：

| 类别 | 例子 | 本机为何发现不了 |
|---|---|---|
| ELF/Mach-O 产物 | `.so` 的 `dlopen`、`NEEDED` 解析、musl 兼容性 | MinGW 编不出 ELF |
| 交叉编译链路 | Linux 上 `gcc` 是原生 gcc，checkout 后 `-dumpmachine` 是 `x86_64-linux-gnu` | 本机的 gcc 天生是 mingw |
| 构建脚本的平台分支 | `PATH`/`CC` 回退、`-dumpmachine` 判定 | 只会走 Windows 分支 |

GUI 无关、纯 Go 逻辑、单元测试这些在本机与 Linux 上等价，不需要真机。

---

## 2. instabox MCP（推荐方式）

远程 Linux 通过 **MCP** 操作，不再使用 `instabox-api/` 那套脚本
（该目录含明文 API Key，已删除并加入 `.gitignore`）。

### 2.1 配置

`~/.pi/agent/mcp.json`：

```json
{
  "mcpServers": {
    "instabox": {
      "url": "https://api.instabox.sh/mcp",
      "headers": { "X-API-Key": "ibk_..." },
      "description": "InstaBox 沙箱管理（列机器/执行命令/读写文件/开机挂起/快照）",
      "timeout": 180
    }
  }
}
```

`pi mcp list` 应显示 `instabox: connected, 12 tools`。
若显示 `failed / fetch failed`，先重试——它偶发瞬时失败，不是配置错。

### 2.2 12 个工具

| 工具 | 用途 | 注意 |
|---|---|---|
| `list_machines` / `get_machine` | 列出/查单台沙箱 | 按 ID（`m_...`）或名字 |
| `create_machine` | 从模板建沙箱 | 默认模板 `agent-browser` |
| `exec` | 执行命令 | `cmd`（走 `bash -lc`）或 `argv`（不走 shell）；`timeout_seconds` **最大 600** |
| `read_file` / `write_file` | 读写文件 | **上限 1 MiB**；写文本按 UTF-8，其他字节用 base64 |
| `resume_machine` / `suspend_machine` | 开机/挂起 | 会等操作完成，`wait_seconds` 默认 120、最大 600 |
| `save_snapshot` / `list_snapshots` | 快照 | — |
| `delete_machine` | 删除 | `confirm` 必须等于 ID 或名字 |
| `get_usage` | 用量 | — |

### 2.3 实测踩到的三个坑

**坑 1：`timeout_seconds` 上限是 600，不是无限**

```json
{"name":"exec","arguments":{"timeout_seconds":900}}
→ {"code":"bad_request","message":"timeoutSeconds must be 1-600 (default 60)"}
```

长时间构建要在**命令内部**再加一层 `timeout`，并留出余量：

```bash
timeout 560 bash scripts/build-all.sh    # 外层 timeout_seconds=600
```

**坑 2：`write_file` 单次上限 1 MiB，传大文件要分片**

```python
parts = [data[i:i+900_000] for i in range(0, len(data), 900_000)]
# 逐片 write_file 到 /path/name.p1, .p2 ...
# 远端：cat name.p1 name.p2 > name && base64 -d name > out.tgz
```

**坑 3：Git Bash 会把 `/data/...` 当本地路径转换**

MCP 的 `path` 参数原样发给服务端，但 Git Bash 在**传参阶段**就会把
以 `/` 开头的字符串改写成 `C:/Program Files/Git/data/...`，导致服务端
报 `path must be absolute`。绕开办法：

```bash
MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*' python 脚本.py
```

### 2.4 常用流程

```bash
# 1. 开机（会等 ready）
{"name":"resume_machine","arguments":{"machine":"wol","wait_seconds":180}}

# 2. 看环境
{"name":"exec","arguments":{"machine":"wol","cmd":"uname -m; gcc --version|head -1; go version; nproc"}}

# 3. 传源码（分片见坑 2）
# 4. 构建 + 验证
{"name":"exec","arguments":{"machine":"wol","cmd":"cd ~/p2p && timeout 560 bash scripts/build-all.sh","timeout_seconds":600}}

# 5. 用完挂起，省额度
{"name":"suspend_machine","arguments":{"machine":"wol"}}
```

---

## 3. 真机实测发现的问题

### 3.1 构建脚本在 Linux 上中断（已修）

`build-all.sh` 找 DLL 编译器时，回退分支 `command -v gcc` 在 Debian 上命中的是
`/usr/bin/gcc`（`x86_64-linux-gnu`）。拿它编 `GOOS=windows` 时在
`#include <windows.h>` 处硬失败；因为脚本有 `set -e`，**整份构建就此退出**。

后果比"少产物"严重：`dist/` 只到 `p2pserver-windows-arm64.exe` 就停了，
后面新增的**运行时加载核对一步都没执行**——那道防线在 Linux 上从未生效。

修复：候选 CC 必须 `-dumpmachine` 含 `mingw` 才采用，否则跳过 DLL 并说明。

### 3.2 `-s -w` 只在 Windows 上是必需的（已纠正结论）

同一份源码、同一台机器（gcc 14.2 / Debian 13）构建两个 `.so`：

| 产物 | 大小 | `dlopen` |
|---|---|---|
| 加 `-s -w` | 8.2 MB | ✅ 33 个导出全部解析 |
| 不加 | 12 MB | ✅ 同样全部解析 |

**结论**：`ERROR_BAD_EXE_FORMAT(193)` 是 **PE 特有**的——Windows 校验
`SizeOfImage`，调试段的 `VirtualAddress` 一超出就拒载；ELF 的段表不因此失效。

统一加 `-s -w` 的理由因此改为"一致性 + 版本注入 + 体积"，**不再是"否则加载不了"**。
把理由写错会让人去找一个不存在的约束（见 `08-invariants-and-traps.md` §19）。

### 3.3 musl 产物本身正常，"加载失败"是环境（已修判定）

```
$ ./abi_load_check dist/libp2p-linux-amd64-musl.so
  加载失败 ...: /lib/x86_64-linux-gnu/libc.so: invalid ELF header
```

原因不是产物坏了：

```
readelf -d ...-musl.so          → NEEDED: libc.so
readelf -d ...linux-amd64.so    → NEEDED: libc.so.6
file /lib/x86_64-linux-gnu/libc.so       → ASCII text（链接脚本！）
file /usr/lib/x86_64-linux-musl/libc.so  → ELF 64-bit LSB shared object
```

glibc 的 `libc.so` 是**链接脚本不是 ELF**，所以默认路径必然失败。带上 musl
库目录即可：

```
$ LD_LIBRARY_PATH=/usr/lib/x86_64-linux-musl ./abi_load_check ...-musl.so
  核对 33 个导出，缺失 0
```

`verify_lib` 现在对含 `musl` 的产物**自动重试**，两次都成功才算通过，并在
成功时打印"（需 LD_LIBRARY_PATH=…，非缺陷）"——不能默默跳过，这是最容易
被误判成产物损坏的场景。

### 3.4 交叉架构产物必须跳过，且要打印原因

```
$ ./abi_load_check dist/p2pserver-linux-386
  加载失败: wrong ELF class: ELFCLASS32     ← 正确行为，不是缺陷
```

`verify_lib` 按"产物架构 vs 宿主架构"决定核对还是跳过；跳过的都打印
`跳过加载核对：<label>（需在 <arch> 平台运行）`。静默跳过会让人误以为
"检查过了"，比不检查更危险。

---

## 4. 验证清单（在真机上跑一遍）

```bash
# 环境
uname -m; gcc --version | head -1; go version

# 代码
go build ./...                              # 需要 pkg/server/web/dist 存在
go vet ./...
go test ./pkg/... -count=1 -timeout 500s
go test -race ./pkg/... -count=1 -timeout 550s

# 产物与加载
bash scripts/build-all.sh                   # 含 ABI + PE + 运行时核对
python3 scripts/check-abi.py
gcc -Wall -Wextra -o /tmp/chk scripts/abi_load_check.c
/tmp/chk dist/libp2p-linux-amd64.so
LD_LIBRARY_PATH=/usr/lib/x86_64-linux-musl /tmp/chk dist/libp2p-linux-amd64-musl.so

# 文档一致性
python3 scripts/check-docs.py
python3 scripts/check-coverage.py
```

`pkg/server/web/dist` 用 `embed` 编入二进制，**源码树里没有它时 `go build` 会报
`pattern web/dist: no matching files found`**。远端验证时要么先跑
`scripts/build-ui.sh`（需要 node），要么临时建一个占位 `index.html`：

```bash
mkdir -p pkg/server/web/dist && echo '<html></html>' > pkg/server/web/dist/index.html
```

---

### 4.1 示例逐语言接入实测（2026-11，Debian 13 x86_64）

这一轮把**每个语言的示例都真编译 + 真链接 + 真连到对端**，不是只看语法。
框架 v1.2.1 / 协议 1。

```bash
# 产物
go build -buildmode=c-shared -ldflags "-s -w -X p2p/pkg/buildinfo.Version=v1.2.1"     -o dist/libp2p.so ./cgo
go build -o /tmp/p2pserver ./cmd/p2pserver
go build -o /tmp/p2pnode   ./cmd/p2pnode

# 起服务器 + 一个对端
mkdir -p /tmp/srv && cd /tmp/srv && nohup /tmp/p2pserver & 
mkdir -p /tmp/pA && cd /tmp/pA && printf 'wait\n' | nohup /tmp/p2pnode -server 127.0.0.1:19900 -name peerA &
# 从 /tmp/pA.log 取 ID/KEY

# 逐语言
gcc -Wall -Wextra examples/c/demo.c -o /tmp/c_demo -I cgo -Ldist -lp2p
g++ -std=c++17 examples/cpp/demo.cpp -o /tmp/cpp_demo -I cgo -Ldist -lp2p
gcc examples/linux/demo_linux.c -o /tmp/lx_demo -I cgo -Ldist -lp2p
javac -cp /usr/share/java/jna.jar -d /tmp/jout examples/java/Demo.java
LIBP2P_SO=$PWD/dist/libp2p.so python3 examples/python/dll_demo.py 127.0.0.1:19900 <ID> <KEY>
go build -o /tmp/go_demo ./examples/go/demo.go

# 运行（都要给库路径）
export LD_LIBRARY_PATH=$PWD/dist
```

| 语言 | 编译 | 链接/加载 | 真实连到对端 |
|---|---|---|---|
| C | ✓ | ✓ `-lp2p` | 连接/确认消息/群发/断开重连/轮换 KEY/统计 |
| C++ | ✓ | ✓ `-lp2p` | 同上（RAII 封装） |
| Java | ✓ javac 21 + JNA 5.15 | ✓ | 连接/群发/统计 |
| Python | ✓ | ✓ ctypes | 连接/群发/统计 |
| Go | ✓ | 原生 | 连接 |
| Linux | ✓ | ✓ `-lp2p` | 注册/上线/轮询 |

**两个坑值得记住**：

1. **`LD_LIBRARY_PATH` 必须有**。`libp2p.so` 没有 RPATH，运行时按
   `LD_LIBRARY_PATH` → `ldconfig` 缓存找。不设时 `dlopen` 报
   "cannot open shared object file"，但 `ldd` 看起来一切正常。
2. **`stdbuf -o0` 才看得到输出**。C 示例在管道/重定向下 stdout 是全缓冲，
   进程被 `timeout` 杀掉时缓冲区丢失 —— 现象是"跑完什么都没打印"，
   极易误判成崩溃。用 `stdbuf -o0 ./demo` 或先 `setvbuf(stdout, NULL, _IONBF, 0)`。

### 4.2 真机暴露的三个缺陷（Windows 上测不出）

| 缺陷 | 症状 | 根因 |
|---|---|---|
| `check-examples.py` 的 `find_lib()` 只认带平台后缀的库名 | Linux 上"有库却跳过链接检查" | 只列了 `libp2p-linux-amd64.so`，而 `docs/06` 让用户直接建 `libp2p.so` |
| `TestMemoryDegradation` 用 `Z:\...` 触发降级 | Linux 上该路径合法，降级分支走不到 → 覆盖率 54.0% < 基线 56 | 硬编码 Windows 盘符 |
| `pkg/groupstore` 基线卡在 Windows 实测值 | Linux CI 判覆盖率不足 | 见下 |

`TestMemoryDegradation` 的修法：用**已存在的普通文件**当父目录
（`filepath.Join(t.TempDir(), "not-a-dir")`），任何系统都无法在其下建库。
改成这样后 Linux 57.1%、Windows 56.5%，都比原来更稳。

**基线要取所有目标平台的实测下界**，不能取单平台值。这与"时序抖动"
是两类不同的不稳定来源：前者是平台差异（errno、打开顺序），
后者是并发竞态。两者都要求基线留余量。

## 5. 已知的环境限制

| 限制 | 影响 | 应对 |
|---|---|---|
| 本机无 WSL 发行版、无 docker | 无法在本机验证 ELF | 用 instabox 真机（本篇） |
| instabox 免费档 5 台 | 并发沙箱有限 | 用完即 `suspend_machine` |
| 沙箱 2 vCPU / 4 GiB | 全量 `-race` 较慢（约 8~10 min） | 用 `timeout 550` 留余量 |
| macOS `.dylib` 无真机 | `-s -w` / 版本注入逻辑未在 Darwin 上验证 | 风险较低：与 Linux 同走 `dlopen` 路径 |
| 沙箱 `autoSuspendAfterSeconds` 默认 1800 | 长时间不操作会自动挂起 | 长任务前先 `resume_machine` |
