# P2P 框架 开发文档（DEVELOPMENT.md）

> 面向项目维护者/贡献者：代码结构、架构分层、构建产物、测试与发布流程。
> 二次开发者请看 [API.md](API.md)；协议字节级定义见 [PROTOCOL.md](PROTOCOL.md)；设计评审见 [DESIGN.md](DESIGN.md)。
>
> **全景文档层（必读）**：[docs/](docs/README.md) —— 系统架构、模块手册、协议实现对照、
> 功能台账（`F-xx`）、接口全清单、构建测试发布、部署运维、隐性约束与陷阱、文档维护契约。

---

## 目录

- [1. 项目定位与交付物](#1-项目定位与交付物)
- [2. 目录结构与代码分层](#2-目录结构与代码分层)
- [3. 核心数据流与连接建立](#3-核心数据流与连接建立)
- [4. 关键设计约定](#4-关键设计约定)
- [5. 构建](#5-构建)
- [6. 测试](#6-测试)
- [7. 发布流程](#7-发布流程)
- [8. 开发注意事项](#8-开发注意事项)
- [9. 文档同步要求](#9-文档同步要求)

---

## 1. 项目定位与交付物

Go 编写的跨平台 P2P 通信框架（类向日葵身份模型）。交付物只有两个程序 + 一个动态库：

| 产物 | 说明 |
|---|---|
| `p2pserver` | 信令服务器：发号、KEY 验证、打洞协调、NAT 检测辅助、Web 管理台 |
| `p2pnode` | P2P 客户端（CLI）：自动注册、NAT 检测、UDP 打洞 + TCP 回退、消息/文件 |
| `p2p.dll` / `libp2p.so` | 供其他语言调用的 C ABI 动态库 |

**零第三方依赖**（核心层）：STUN/NAT/加密/序列化全部用标准库 + `golang.org/x/crypto` 自实现。

---

## 2. 目录结构与代码分层

```
cmd/
  p2pserver/            # 服务器入口（flag 解析 + server.Run）
  p2pnode/              # 客户端 CLI 入口（交互命令循环）
pkg/
  api/                  # 高层门面：Node 生命周期、连接、swarm、诊断
  session/              # 会话：握手、心跳、多通道、消息、文件传输
  rudp/                 # 可靠 UDP 传输层（seq/ack/sack/重传/窗口/拥塞）
  natdisco/             # NAT 检测、打洞、诊断报告
  signaling/            # 信令客户端（注册/登录/心跳/连接协调）
  server/               # 信令服务器实现 + Web 管理台（go:embed 前端）
  secure/               # Argon2id / X25519 / HMAC / AES-GCM
  endpoint/             # 单 socket 复用与分发
  wire/                 # 线上包格式（严格解析器）
  lossy/                # 弱网模拟（丢包/延迟）
  swarm/                # P2P 加速下载：manifest/任务/限速/tracker 客户端/swarm 下载断点续传
  groupstore/           # 群组存储（SQLite）：群组实体 + 双密码凭据 + schema 迁移
  buildinfo/            # 构建版本信息（-ldflags 注入）
  tcpunch/              # TCP 打洞（复用地址）
web/                    # 管理台前端源码（Vite + Vue 3 + TS + Tailwind + ECharts）
cgo/                    # DLL/so 导出层（cgo.go + exports_stdcall.c + p2p.h）
scripts/                # 构建 / ABI 检查 / 文档对账脚本
examples/               # C / C++ / C# / Python / Java / Go 调用示例
docs/                   # 全景文档层（架构/模块/协议/功能台账/接口/构建/运维/陷阱/管理台）
```

**分层关系**：

```
api ──→ session ──→ rudp ──→ endpoint ──→ UDP socket
  │         │
  │         └─→ secure（加密）
  ├─→ signaling ──→ wire（信令字节）
  ├─→ swarm ──→ session / http
  └─→ natdisco ──→ endpoint

server ──→ wire · secure · signaling · groupstore（不依赖 api/session）
```

---

## 3. 核心数据流与连接建立

### 3.1 连接建立时序

```
Device A                         Server                          Device B
  │ ①REGISTER(pub, keyHash) ────►│                                  │
  │ ◄──── 分配 ID + 保存 keyHash  │                                  │
  │ ②LOGIN/HEARTBEAT(带签名) ───►│ ◄── ③CONNECT_CHAL(id,key) ────────│
  │                              │ ── 校验 keyHash + 挑战 ──────────►│
  │ ◄── ④PUNCH_REQ(授权+候选) ────│──► B 回 PUNCH_ACK                  │
  │                              │ ◄─ ⑤CONNECT_RSP(候选) ────────────│
  │ ⑥ 双方同 socket 同步打洞（PUNCH 探测包）                           │
  │ ◄══ ⑦加密握手(HS1-4) + 会话数据 ══►（此后服务器不再参与数据面）      │
```

### 3.2 单 socket 复用

客户端从注册、打洞到会话全程使用**同一个本地 UDP 端口**。这是端口受限型 NAT 打洞成功的前提。`pkg/endpoint` 负责按外层包头 Type 分发（PUNCH/HS/DATA/BEAT/SIGN）。

### 3.3 加密与会话

- 握手：X25519 ECDH + KEY 派生 HMAC 认证 → 证明双方持有同一 KEY，防中间人。
- 数据：AES-256-GCM 逐包加密，nonce = `dir(1B) || ctr(8B)`，AAD = `sessID+ctr`，计数器滑动窗口 4096 防重放。

---

## 4. 关键设计约定

1. **字节序**：信令/会话体/RUDP/控制帧多字节整数为小端（LE）；TCP 流的 2 字节帧长前缀为大端（BE，历史兼容）；HS3/HS4 明文内 `sessID` 为历史兼容大端字段。
2. **严格解析**：`pkg/wire` 的 `*Strict` 系列拒绝尾随字节、超长、未知枚举；生产路径已接入严格解析，正常 v1 格式不受影响。
3. **身份全内存**：客户端一次性身份（进程退出失效）；`DeviceKey` 确定性派生可恢复。
   服务器**协议状态**零落盘（设备/事件/指标/swarm 重启即清），仅落 `config.json` 与 `groups.db`（群组/管理员凭据）。
4. **无中继**：打洞失败不做中继回退，返回详细诊断报告（`natdisco.PunchReport`）。
5. **多通道**：通道 0 控制/消息，文件通道发起方偶数、应答方奇数，大文件不阻塞消息。
6. **回调分发**：用户回调在独立分发协程串行执行，回调内发包不死锁。

---

## 5. 构建

### 5.1 本地构建

```bash
# 服务器 + 客户端
go build -o bin/p2pserver.exe ./cmd/p2pserver
go build -o bin/p2pnode.exe   ./cmd/p2pnode

# Windows DLL（需 MinGW-w64 gcc）
go build -buildmode=c-shared -o p2p.dll ./cgo

# Linux so
go build -buildmode=c-shared -o libp2p.so ./cgo
```

### 5.2 全平台一键构建

```bash
bash scripts/build-all.sh
```

输出到 `dist/`：Windows amd64/386/arm64、Linux amd64/386/arm/arm64 的 server/node，以及 amd64/386 的 DLL + 头文件；Linux so 仅在探测到对应 C 工具链时产出（交叉工具链，或 Linux 原生 gcc——见 examples/linux/README.md）。

**构建脚本做的事**：
1. 运行 ABI 检查（`python scripts/check-abi.py`）——比较 `exports_stdcall.c` 公开 wrapper 与 `p2p.h` 函数名，拒绝 `*_impl` 泄漏。
2. 交叉编译所有平台产物。
3. 把人工维护的 `cgo/p2p.h` 复制为 `dist/p2p-windows-*.h`，go 自动生成头另存为 `.generated.h`。

> 32 位 DLL 公开函数为 `__stdcall`（易语言/VB/Delphi/C# 默认约定），由 `cgo/exports_stdcall.c` 的 `P2PEX` 宏控制。

---

## 6. 测试

```bash
go test ./pkg/... ./cmd/... -count=1 -timeout 600s   # 全量（cgo 包需 MSYS2 CC，见 §4）
PATH="/c/msys64/mingw64/bin:$PATH" CC=/c/msys64/mingw64/bin/gcc.exe go test -race ./pkg/... ./cmd/...   # CI 同款竞态检测
go vet ./pkg/... ./cmd/...
```

覆盖点：
- **rudp**：丢包注入（20%/40%）、乱序、重复包、大消息分片。
- **端到端**（`pkg/api/e2e_test.go`）：打洞建连、双向消息、应用级确认、4MB 文件 SHA-256 校验、断点续传、错误 KEY、死节点诊断。
- **server**：challenge 幂等、manifest 冲突、bitmap 边界、credit 并发、lifetime 快照、swarmSeen 清理、登录守卫。
- **wire/endpoint**：严格解析、fuzz（短包/尾随/未知枚举/溢出）。
- **signaling**：连接应答解析、服务器拒绝映射、NAT 子类型校验；fuzz 覆盖注册载荷。
- **natdisco**：DetectNAT 决策表（7 路 NAT 类型）、打洞结论文案。
- **server 管理台**：全部 /api/* 路由的 HTTP 级鉴权覆盖（401 断言）。
- **lossy**：透传/丢包/延迟注入。

---

## 7. 发布流程

推送 `v*` 标签即自动发布 GitHub Release（CI 全平台构建 + SHA256SUMS，见 `.github/workflows/test.yml` 的 release job）：

```bash
git tag v0.1.0 && git push origin v0.1.0
```

- 带连字符的标签（如 `v0.1.0-rc1`）自动标记为 pre-release。
- 本地手动出包仍可用 `bash scripts/build-all.sh`（含 ABI 检查）→ `dist/`；
  同步根目录与 `bin/` 的 amd64 二进制（服务器内嵌前端，必须重新构建才生效）。

---

## 8. 开发注意事项

- **前端改动**：源码在 `web/`（Vite + Vue 3 + TS），构建产物在 `pkg/server/web/dist/`（go:embed）。
  流程：`scripts/build-ui.sh` → **提交 `dist/`** → `go build ./cmd/p2pserver`。
  只改 `web/` 不重建 dist，跑的是旧页面；只重建不提交，CI 的 `ui` 步骤会因 `git diff` 非空而失败。
  详见 [docs/11 §8](docs/11-admin-console.md)。
- **DLL ABI 改动**：新增/修改导出时，需要同时改 `cgo/cgo.go`（`//export xxx_impl`）、`cgo/exports_stdcall.c`（`P2PEX` 包装）、`cgo/p2p.h`（声明）三处，并运行 `check-abi.py`。
- **协议改动**：涉及字节格式时同步 `PROTOCOL.md`；保持严格解析器拒绝新格式以外的输入。
- **map 并发**：所有跨协程访问的 map 必须有锁；新增长期存活 map 时考虑 TTL 清理。
- **错误处理**：UDP 写入、`SetReadBuffer` 等错误不应静默丢弃。
- **改代码前先读 [docs/08-invariants-and-traps.md](docs/08-invariants-and-traps.md)**：其中 30 条是"看起来能改、改了会坏"的隐性约束（字节序例外、SACK 回绕守卫、回调分发协程、TIME_WAIT、断点协商等）。

---

## 9. 文档同步要求

> **功能变更 / 功能调整必须同步更新文档；纯 BUG 修复不计入。**

机械校验（CI 已接入，本地也应跑）：

```bash
python scripts/check-docs.py        # 导出符号 / HTTP 路由 / CLI 命令 / 配置字段 / 相对链接
python scripts/check-abi.py         # C ABI 包装一致 + PE 结构（产物加载不了会在此暴露）
python scripts/check-examples.py    # 示例与 cgo/p2p.h 双向一致
python scripts/check-coverage.py    # 覆盖率门槛
```

人工检查与完整映射表见 [docs/09-doc-maintenance.md](docs/09-doc-maintenance.md)。速查：

```
改了导出符号      → docs/02, docs/05          (+API.md)
改了 HTTP 路由    → docs/02, docs/05          (+API.md)
改了 CLI          → docs/05                  (+API.md, README)
改了配置字段      → docs/05, docs/07         (+API.md, config.example.json)
改了协议字节      → docs/03, docs/08         (+PROTOCOL.md)
加了功能          → docs/04 (必须) + 对应层文档
改了默认值/上限   → docs/01 §10, docs/05, docs/07
加了常驻协程/锁   → docs/01 §6/§7
发现隐性约束      → docs/08
改了构建/CI/发布  → docs/06                 (+本文 §5–§7)
改了部署/容量     → docs/07
新增远程回调      → 必须带调用方身份（docs/08 §30）
新增长期 map      → 必须 TTL + 容量上限（docs/08 §39）
```

提交前自检：`python scripts/check-docs.py && go vet ./... && gofmt -l .`（最后一条须无输出）。
