# 08 · 隐性约束与陷阱

本文收录**看起来可以随便改、但改了就会坏**的地方。每一条都标了"为什么"与"改了会怎样"。
新发现隐性约束时请补进来（见 [09-doc-maintenance.md](09-doc-maintenance.md)）。

---

## 1. 字节序：三类例外

全局规则是**小端（LE）**，但有三处例外：

| # | 位置 | 字节序 | 为什么不能改 |
|---|---|---|---|
| 1 | TCP 流的 2 字节帧长度前缀（`endpoint/stream.go`） | **大端** | 历史兼容格式；改为 LE 会让新旧客户端在 TCP 回退时无法互通 |
| 2 | HS3/HS4 加密确认明文内的 `sessID`（`session/handshake.go`） | **大端** | 历史兼容；且被 `decryptHSConfirmation` 与外层 LE `sessID` 交叉校验 |
| 3 | 其余全部（信令、会话体、RUDP 帧、控制帧、地址） | 小端 | 协议基线 |

**陷阱**：`decryptHSConfirmation` 必须同时校验"外层 LE 解析出的 sessID"与"明文 BE 解析出的 sessID"**数值相等**，
不能只认 `"HS3"`/`"HS4"` magic。放松这条会接受会话 ID 错配的确认包。

---

## 2. 严格解析必须保留

`wire.UnmarshalSignStrict`、`UnmarshalFrameStrictMTU`、`Rd.AddrStrict`、`decodeCandsStrict`
这些 `*Strict` 变体拒绝：尾随字节、超长声明、未知枚举、非零保留位。

**陷阱**：把生产路径改用非严格变体（"为了兼容"）会立刻打开
- 尾随字节隐藏数据通道
- 超长 `Len` 造成的解析错位
- 未知 flags 触发的意外分支

`PROTOCOL.md` 明确"严格解析器会拒绝尾随、超长和未知枚举"——这是规范的一部分，不是可选项。

---

## 3. 回调分发协程不可绕过

所有用户回调（`OnMessage` 等）都经 `Session.dispatch` 投递到 `dispCh`，由**独立协程串行执行**。

**为什么**：若回调在协议栈读循环里同步执行，回调里调用 `SendMessage` 会在发送窗口满时阻塞
→ 读循环停摆 → ACK 不来 → 窗口永不打开 → **死锁**。

**陷阱**：
- 不要"优化"成直接调用回调。
- 不要扩大 `dispCh` 容量来"提升吞吐"——每条消息最大 4MB，512 缓冲曾导致约 2GB 峰值。
  慢消费者应靠**背压**（`dispatch` 阻塞）而不是堆内存。
- `controlWriter` 也是独立协程：控制回执（ACK/结果/续传偏移）必须在它上面发，
  否则 `controlLoop` 的读取会被发送窗口阻塞。

---

## 4. `WriteFlush` 回调恰好触发一次

`rudp.Conn.WriteFlush(b, onFlush)` 的契约是**回调恰好触发一次**，包括：
- 正常确认（累计 ACK 或 SACK 证实）
- 通道关闭/出错（错误触发，**包括入口即失败时的同步触发**）

**陷阱**：在 `write()` 入口失败路径直接 `return` 而不触发 `onFlush`，会让依赖回调收尾的调用方（如 `SendMessage` 的 `OnMessageSent`）永久挂死。

---

## 5. 帧顺序：同一 Conn 必须走 `sendQ`

`rudp.NewConn` 起专职发送协程消费 `sendQ chan Frame`。并发 `sendto` 会让对端看到乱序，
触发不必要的 SACK 快速重传风暴（放大流量与 CPU）。

**陷阱**：新增"紧急重传"路径时直接调 `out` 会打乱顺序。必须入 `sendQ`。

---

## 6. SACK 与累计 ACK 的边界

`HandleAck` 里两处守卫不可删：

1. **回绕守卫**：`ack - lowUnacked < 1<<31`。裸比较会让 2^32 回绕后判定反转。
2. **前跳上限**：`diff > len(unacked) + 32 + 1` 时整帧丢弃。
   - 没有上限：故意构造的巨大 `ack` 会让 `for seq := lowUnacked; seq != ack; seq++` 持锁空转数十亿次，冻结整个会话。
   - `+32` 不能省：缺口之后的段可能已被 32 位 SACK 位图释放出 `unacked`；只按 `len(unacked)` 计，
     补齐缺口后的最终累计 ACK 会被误判为伪造，缺口段只能 RTO 重传直至超限强杀通道。

**快速重传扫描范围**限定在 `[lowUnacked, ack+33)`，不要扫到 `highSacked`——那是纯浪费且会重复重传。

---

## 7. 接收缓冲必须有上界

`pushInOrder` 在越过 `RecvBuf + 64KB` 时**判死通道**。

**为什么**：失序路径有 `RecvBuf` 约束，但按序路径曾经无上界——读方停滞（用户回调占满分发协程）时
窗口被压到最小值 1 仍持续接收，每通道内存无界增长。

**陷阱**：不能因为"判死太激进"就删掉它。宁可响亮失败，也不要静默吃光内存。

同理 `rudp.Params.StreamMode` 有 `streamStallTimeout = 30s`：流模式没有 RTO 重传，
最老未确认段停滞超过 30s 必须判死，否则写方永久阻塞。

---

## 8. TCP 回退的端口与 `TIME_WAIT`

客户端 TCP 回退监听端口 = 本地 UDP 端口（打洞候选约定要求）。

**链式约束**：
1. 若客户端主动关闭与服务器的 TCP 观测连接，本地端口进 `TIME_WAIT` 60s。
2. Linux 的 `SO_REUSEADDR` **越不过**对端未设 REUSEADDR 的 `TIME_WAIT` socket。
   → TCP 回退监听必然 `EADDRINUSE`。
3. Windows 的 `SO_REUSEADDR` 语义宽松，所以这个问题**只在 Linux/CI 上暴露**。

**现状**：`api.tcpObserve` 读完即等服务器先发 FIN（**被动关闭**），本端不留 `TIME_WAIT`。
**陷阱**：不要"简化"成 `defer conn.Close()`——那会立刻退回到主动关闭。

另：不要退回 per-punch 监听。节点级共享监听（`ensureTCPPunchListener`）+ 握手 hub 路由
（`DispatchT` + HS1 事件的 `Tr` 字段认领）是并发 punch 可用 TCP 回退的前提。

---

## 9. 断点协商绝不能默认 `offset=0`

`sendFileSession` 在等待 `RESUME_AT` 超时后**重发 header**（上限 3 次），而不是从 0 开始发。

**为什么**：接收方收到 header 后已经按自己的断点 `Seek`；发送方若从 0 发，数据整体错位且 SHA-256 必败。

同族陷阱：
- 必须先注册 `resumeCh` 再发 header，否则 `RESUME_AT` 可能先到被丢弃。
- `releaseRecvChannel` 不能立即删表：迟到的重发 header 是数据帧，走 `getConn` 会**重建连接并泄漏发送泵**。
  所以先关闭连接，宽限 30s 后再出表，出表时校验身份防止误删重建的新连接。

---

## 10. 同名文件接收互斥是**包级**而非 per-Session

`partialBusy` 占用计数在包级（`pkg/session/session.go:342`）。

**为什么**：跨会话接收同名文件此前互不可见，会交叉写坏同一个 `.p2ppart`。

**陷阱**：把它挪进 `Session` 结构体会立刻退回 bug。

---

## 11. 身份读写的锁

`n.key` / `n.st` 运行时可被 `RotateKey` 与 `relogin` 改写。**所有读取必须走 `stMu`**
（`Key()`、`ExportIdentity()`、`handlePunchReqWithNonce` 里的自 KEY 快照）。

`n.id` 是 `atomic.Uint32`：`relogin` 会在服务器重置后写入新 ID。

**陷阱**：直接读 `n.key` 是数据竞争，`-race` 会报，生产上表现为"偶发 KEY 验证失败"。

---

## 12. 主动断开必须让在途重连作废

`DisconnectPeer` / `DisconnectAll` 调用 `bumpWatchGen` 递增代数；
`watchLink` 在**退避等待前**与**重连成功后**各核对一次。

**陷阱**：只在"重连成功后关掉新会话"是不够的——退避期间会照常发起连接，
表现为"刚断开又连上"的鬼影。必须在发起前就检查。

`watchLink` 内部调用 `n.connect(..., autoWatch=false)`：若传 true，每次重连都会再拉起一个监视协程，
**协程数量随断线次数指数增长**。

---

## 13. 服务器持锁期间不得读共享字段去构造事件

`server.onLogin` / `onConnectReq` 里，`name := d.rec.Name` 这类拷贝是**必须**的。

**为什么**：注册（重注册会改写 `d.rec` 的多个字段）与登录/连接并发。
持锁构造事件没问题，但**解锁后**直接读 `d.rec.Name` 是数据竞争。

**陷阱**：为了"省一次拷贝"直接引用，`-race` 会报。所有跨 goroutine 访问的 map/字段必须有锁，
新增长期存活 map 时同时考虑 TTL 清理。

---

## 14. 防重放表：先判满再插入

`replayOK` 的顺序不可颠倒：

```
if len(replaySeen) >= maxReplaySeen { return false, false }   // 先判满，且不插入
... 惰性清理 ...
replaySeen[key] = now
```

**陷阱**：先插入后判限，会让惰性清理**永不可达**（map 每包 +1 无界增长），
同时所有新包被当重放丢弃——**一次泛洪即可永久打瘫信令**。

同族：`cleanupMemory` 不能全量清空 `replaySeen`（会让窗口内已见过的合法信封重新可用），
必须按值清理。挑战/连接授权同理，只能清过期的。

---

## 15. 时间比较的等号方向（Windows）

`rateLimiter.cleanup` / `sweepLocked` 用 `!b.windowStart.After(cut)`（含相等）而不是 `After`。

**为什么**：Windows 同一 tick 内 `time.Now()` 可返回相同读数；严格 `Before` 会让
`cleanup(0)` 的"全量清空"漏掉刚创建的桶。

**陷阱**：改成 `After` 会在清理类测试里随机失败（且在 Windows 上稳定复现）。

---

## 16. 头索引事件环

`eventLog` 用头索引环形存储，`addEvent` 恒 O(1)。

**为什么**：满环后整体 `memmove` 的旧实现，在 `event_max` 可配到 10 万时，
热路径单条事件就要拷贝约 30MB 且持锁。

**陷阱**：改成 `append` + `copy` 裁剪会让热路径出现大拷贝；访问时必须经由 `physicalIdx`
（调用方持锁），不能按下标直接读 `buf`。

---

## 17. 限流器容量 fail-closed

`rateLimiter.allow` 在表满且清理无效时**返回 false**（拒绝）。

**为什么**：键可来自伪造 UDP 源 IP，无上限时泛洪可在清理周期（10 分钟）前堆出数百万条目。

**陷阱**：改成"表满则放行"会把限流器变成内存 DoS 放大器。

同一原则：`replaySeen` 满则拒收新 nonce；`uploadStats` 满则拒绝新记录；
`webRL` 与 `rl` 分表（防单面泛洪跨面拒绝服务）。

---

## 18. 前端是 `go:embed`

管理台前端源码在 `web/`（Vite + Vue 3 + TS），构建产物在 `pkg/server/web/dist/`，
通过 `//go:embed` 打进二进制。

**两个陷阱**：

1. **改前端后不重建**：`go build` 只读 `dist/`，不读 `web/`。跑的还是旧页面。
   先 `scripts/build-ui.sh`，再 `go build ./cmd/p2pserver`。
2. **改了 `web/` 却忘了提交 `dist/`**：仓库里的 `dist/` 会悄悄落后于源码，
   线上跑的是旧界面。CI 会重跑 `npm run build` 并 `git diff --exit-code`，不一致即失败
   （`.github/workflows/test.yml` 的 `ui` 步骤）。

同族：路由分散在 `web.go` / `webgroup.go` / `webadmin.go` / `ws.go` / `swarm.go` **五个**文件，
新增端点必须同时加鉴权覆盖测试（`server/caps_test.go` 有 401 断言清单），否则会出现未鉴权的管理端点。
`scripts/check-docs.py` 的 `[路由]` 检查必须扫全这五个文件——只扫一两份时，新增文件的路由从未被校验过。

---

## 19. 三处同步改的 C ABI

新增/修改导出必须同时改：

1. `cgo/cgo.go`：`//export p2p_xxx_impl`
2. `cgo/exports_stdcall.c`：`P2PEX` 包装（转发到 `_impl`）
3. `cgo/p2p.h`：公开声明（含 `P2P_CALL`）

然后跑 `python scripts/check-abi.py`。`_impl` 出现在稳定头里会被拒绝。

**陷阱**：
- `p2p_event` 字段顺序/偏移是硬 ABI（32 位 80B / 64 位 88B），不能插入字段到中间。
- `p2p_share_file` 返回 **0 表示成功**（不是句柄），与其它返回句柄的函数不一致，容易误判。
- 缓冲类函数（`p2p_node_key` 等）缓冲不足时返回**负的需求值**，不是错误码。
- 同一批导出要在 `examples/` 各语言与 `易语言示例/` 同步，否则示例静默失效。
  **`scripts/check-examples.py` 现在会拦**，但它的第一版设计有盲区（见下）。

### 关于"示例同步"的陷阱：并集检查等于没检查

第一版校验器只查"某个导出被**至少一个**示例用到"。`python/dll_demo.py`
一个文件就覆盖 31 个导出，于是汇总永远是 33/33，而 C++/Java/C# 各缺
9~15 个——校验器照样报"通过"。**补 C 语言那一个示例时正是撞上了这个盲区**：
以为全补了，实际只补了一种语言。

改成**逐文件覆盖率**（`MIN_COVERAGE`）后立刻暴露。下限按文件定位区分，
不是一刀切：

| 文件 | 要求 | 理由 |
|---|---|---|
| `c/cpp/java/csharp` 主示例 | 100% | 是完整 API 导览 |
| `python/dll_demo.py` | 90% | 同上（回调用另一个文件演示） |
| `linux/demo_linux.c` | 20% | **最小加载示例**：README 写明"仅注册/上线/收事件；主动连接见 ../c/demo.c" |
| `go/demo.go` | 0 | 走 Go 原生库，不涉及 C ABI |

**普遍教训**：凡是要检查"N 个对象各自都满足条件"，写成"存在某个对象满足"
就退化成永不失败的检查。同理适用于"每个包都有测试"、"每条路由都有文档"。

### 示例能跑 ≠ 示例能按文档方式编译

同一个示例可以用两种方式使用：

| 方式 | 需要什么 | 只做 `-fsyntax-only` 能发现吗 |
|---|---|---|
| 运行时加载（`LoadLibrary`/`dlopen`） | 只要 DLL 能加载 | 不能 |
| 链接期（`gcc demo.c -L. -lp2p`） | 还要 **`.def` + 导入库 `libp2p.a`** | **完全看不出** |

`build-all.sh` 早期只产出 DLL 与头文件，不生成导入库。所有 C/C++/Linux
示例的头注释都写着 `-lp2p`，但真机上必然 `undefined reference`。
Python/Java/C#/易语言走运行时加载，不受影响，所以缺口长期没被发现。

两个必须记住的点：

1. **导入库文件名必须是 `libp2p.a`**。GNU ld 的 `-l<name>` 只查
   `lib<name>.a` / `lib<name>.dll.a`；生成 `libp2p-windows-amd64.a`
   时链接依旧失败（导入库确实存在，但找不到）。
2. **DLL 的短名副本也要有**。宿主代码里写的是 `"p2p.dll"`，
   Windows 按文件名加载，`p2p-windows-amd64.dll` 加载不到。

因此 `check-examples.py` 做**真实链接**而不只是语法检查：语法检查在有函数
原型时会放过拼错的调用（隐式声明只是 warning），链接才会暴露。

### 版本表只在插入时写一次 = 永远显示旧值

`groupstore` 的 `schema_version` 曾经只在表为空时 `INSERT` 一次，之后再无
`UPDATE`。于是 v1 时期建的库永远显示 `version=1`，即使它已被 `ALTER` 补全到
v2。将来真要写破坏性迁移时，依据这张表就会做出错误判断。

**不变量**：`migrateColumns` 里每加一条 `ALTER`，`schemaVersion` 常量必须 +1，
并且迁移结束时必须把表更新到当前值（`recordSchemaVersion`），空表与老库两条
路径都要覆盖。

反向也要处理：库版本**高于**程序时说明用旧二进制回滚了。此时不能静默继续
（新列会被当成未知数据），应报错并降级到内存库——让运维看见，而不是等
某次写库报错才发现。

### 覆盖率有两个数字，别只看一个

`go test ./pkg/X/ -cover` 只统计"由 X 自己测试触发的代码"。本项目是
**上层测下层**：`pkg/groupstore` 包内 58%，加上 `pkg/server` 的 e2e 后是 82%。
只看包内数字会得出"这包覆盖很差"的错误结论，进而在已有覆盖的地方重复补测试。

反过来也不能只用跨包数字：它衡量"是否被任何测试跑到"，无法发现"新增代码
没人测"。两套数字都要有——包内做门槛，跨包看整体。

### 别把源码忽略掉

`.gitignore` 里曾有 `易语言示例/*.txt`，本意是忽略 IDE 备份，但易语言示例的
**文本形式源码就是 `.txt`**（`.DLL命令` 声明集合）。后果是双重的：

1. 它不入库——别人 clone 下来看到的是空的示例目录；
2. `check-examples.py` 只扫仓库里的文件，于是它的导出覆盖率从来没人检查，
   `p2p_broadcast_message` / `p2p_ensure_group` / `p2p_set_callbacks`
   三个导出缺失了 30/33 中的 3 个也没人发现。

**判据**：写忽略规则时,先确认要忽略的是**产物**还是**源码**。同扩展名混在
一起时用更精确的路径（如 `易语言示例/*.bak`、`易语言示例/downloads/`），
不要用 `*.txt` 这种会连源码一起吞掉的通配。

---

## 20. 客户端端口选择

`Config.LocalPort = 0`（默认）→ 系统随机端口（Linux/Windows 常在 32768~60999）。

风险：该随机端口可能已被同机其他进程的 **TCP** 监听占用 → TCP 回退 `EADDRINUSE`。

**处置**：受控环境（测试、固定端口部署）显式指定低位固定端口。
E2E 测试使用**确定性端口段**正是为了规避这一点。

---

## 21. swarm：`fileKey` 就是整包 SHA-256

`swarm.FileKey(sha256Hex)` 只做 `ToLower(TrimSpace)`——**内容即身份**。

**陷阱**：
- 改块大小 → 清单里的 `chunk_hashes` 全部失效（旧清单不可复用）。
- 改 `fileKey` 定义（比如掺入 URL）→ 破坏内容寻址：同一文件不同 URL 会分裂成两个 swarm，
  P2P 加速直接失效。
- `registerShare` 必须校验 `fileKey` 是 64 位小写 hex（来自 tracker HTTP 响应，是外部输入）；
  非 hex 短值会污染 `swarmFiles` 注册表并扩散坏清单。
- 做种读块必须按**清单的 `chunk_size`**（`swarmShare.ChunkSize`），不是默认 256KB——
  否则非默认块大小的清单会按错误边界读块，下载方哈希全败。

---

## 22. swarm 拉块的并发同键请求

`RequestSwarmChunkContext` 里，同键并发请求不得互相顶替：
后到者注册独立 channel（键加 `\x00` + 纳秒后缀），响应由 `deliverSwarmChunkResp`
按前缀**广播**投递。

**陷阱**：改成简单 map 覆盖，任一方的 defer 会删掉对方的注册，**双方都收不到响应**。

---

## 23. 坏 peer 判定要区分"瞬时失败"与"坏数据"

| 情形 | 处理 |
|---|---|
| 拨号失败/超时 | **不拉黑**（对端离线/打洞超时是瞬时的） |
| 取到数据但哈希不符 | 拉黑（`ReportBad`，3 次 / 10min TTL） |
| 成功供块 | 立刻清零坏块计数（`MarkGood`） |

**陷阱**：把"任何失败"都计入拉黑（且成功不重置），3 次即永久拒绝健康但暂时抖动的 peer。

---

## 24. HTTP 兜底由**下载方**执行

P2P 拉不到的块由下载方自己按 Range 直连 HTTP 源补齐，而不是让做种方代取。

兜底源优先级：`task.URL` → 清单里共享方登记的 `url`。

**陷阱**：改成"做种方代取再转给下载方"会把服务器带宽压力转嫁到做种方，
并让做种方成为 SSRF/带宽放大攻击的跳板。

---

## 25. 群组安全不依赖服务器鉴权

开放模式（`swarm_group_keys` 为空）下服务器**不校验**群组，但群组隔离仍然有效：
打洞密钥 `PunchKeyForChallenge(GroupKey, challenge)` 与握手密钥
`HandshakeKeyForChallenge(GroupKey, challenge)` 都由群组密钥派生——**没有密钥就无法完成打洞与握手**。

**陷阱**：不要因为"开放模式不鉴权"就认为群组是装饰性的，更不要把群组密钥校验从
打洞/握手派生中移除。反过来：若要实现"服务器强制成员管理"，需要新增协议字段，而不是删掉客户端派生。

---

## 26. 信令安全信封的强度边界

`sig_secure` 是**防盲改**，不是防主动攻击者：密钥通过公开的 `/api/security` 下发。
`sig_replay` 才提供实质性防护（时间窗 + nonce 去重）。

**陷阱**：文档/宣传中不要把 `sig_secure` 描述成"信令加密"或"防中间人"。
`SEC:` 错误应答的格式是跨版本契约（旧客户端要能解析），改格式必须保持向后兼容前缀。

---

## 27. 客户端身份"全内存"是承诺

`StartNode` 不写任何文件；`ExportIdentity` 只返回内存 blob。

**陷阱**：不要为了"方便"在 `StartNode`/`Close` 里落盘身份。这会让
"进程退出即失效"的安全属性失效，并且与 README/API.md 的公开承诺冲突。
服务器侧同理：除 `config.json` 外不落盘（`docs/07` 的备份章节依赖这一点）。

---

## 28. `-race` 只在 Linux 跑

Windows 本机无法运行 TSan，所以 `go test -race` 的覆盖全部来自 CI（`ubuntu-latest`）。

**陷阱**：本地"测试通过"不代表无数据竞争。提交前请确认 CI 的 `test` 作业绿色。
新增跨协程共享状态时，优先用原子或明确加锁，并在注释里写清锁归属。

---

## 29. 端口/句柄的重复关闭

- `Node.Close` 用 `closeOnce`（双线程并发 `p2p_node_stop` 不得双重 `close(n.closed)`）。
- `Server.Close` 用 `closeOnce`（双重启/关闭并发）。
- `StreamEndpoint.Done()` 是"每次调用都起 goroutine 等 WaitGroup"——调用方不要在高频路径反复调用。
- `ensureTCPPunchListener` 在 `closed` 后**不得重建**监听（否则 accept 协程永久泄漏）。

---

## 30. 远程回调必须携带调用方身份

`session.SwarmFileProvider` 的签名是 `func(fileKey, chunkIndex, group)`。
**`group` 不能删**。

历史漏洞：签名只有 `(fileKey, chunkIndex)`，而 `trackSession` 无条件给所有会话接线
供应器。结果是任何能建立设备会话的节点，只要知道 fileKey（= 整包 SHA-256，可从
tracker 枚举），就能拉走做种方所有群组的共享内容——群组密钥只防住了"连得上"。

**规则**：任何"对端可以触发、并读取本机资源"的回调，都必须带请求方身份
（当前唯一载体是 `Params.Group`）。新增这类回调时先问："调用方凭什么是它？"

同族：拒绝时的错误不得细分原因（未共享 / 无权 / 读失败统一一条），否则会成为
共享清单的枚举通道。

---

## 31. `dataLen == 0` 是 swarm 块的拒绝信号

`CtrlSwarmChunkResp` 的 `dataLen` 为 0 表示对端拒绝。请求方**必须**转成
`ErrSwarmChunkRejected`，绝不能当合法空块写入文件。

**为什么**：修复前越权取块会返回"成功 + 0 字节"，下载方把它写进文件后
表现为"下载成功但内容残缺"的静默损坏，比直接失败更危险。

**为什么可以用 0 作标记**：`TotalChunks` 对任何非空文件都不会产生零长块
（末块 ≥ 1 字节），空文件本身没有可请求的块。

---

## 32. 下载必须先写 `.p2ppart`

swarm 下载（`download.go` / `task.go`）与 session 文件接收都必须写
`<output>.p2ppart`，成功后才 `Rename` 为正式文件。

**为什么**：直接 `O_TRUNC` 写正式名会让"未完成的下载"伪装成完整文件；
且每次重试都从 0 开始（曾经如此，大文件断网等于全丢）。

**不变量**：
- `preparePartFile` 打开时**绝不能带 `O_TRUNC`**（续传会清空已有数据）。
- meta 只匹配 `fileKey + size + chunkSize + total` 全部相同才可续传。
- SHA-256 不符必须**丢弃**残片：保留会让下次续传的"已完成块"全错，永远成功不了。
- 先删 meta 再 rename：反过来如果改名后崩溃，残留 meta 会让下次误判可续传。
- 同一输出路径要互斥（`acquirePart`），否则两个任务 `WriteAt` 互相覆盖。

---

## 33. 文件接收上限与磁盘预检是"加固"，不是前提

`freeSpace` 在未知平台返回错误时，调用方必须**跳过**检查继续接收，
不能因为平台没实现就拒绝所有文件传输。

`MaxRecvFileSize` 的默认值必须是 0（不限）：收紧默认会破坏既有宿主的兼容性。
边界语义是 `size <= limit` 允许（上限含端点）。

`diskNeedFor` 在断点大于目标时必须返回 0，不能返回负数——负数转 uint64 会变成
天文数字，误判"空间严重不足"。

---

## 34. `-exec` 与交互式必须共用命令处理代码

`makeCommandSource` 只负责"命令从哪来"，命令解析与执行仍走主循环的同一份代码。

**陷阱**：
- 不要把 `-exec` 实现成"另一个 switch 分支"——两份实现必然发散。
- 循环末尾不要加 `if !interactive { break }`：那是把"本轮结束"误写成"整个循环结束"，
  表现为只执行第一条命令（实测踩过）。
- `Connect` 返回后**不要**再手动 `attach`：api 层的 `connect` 内部已触发 `OnSession`，
  重复 attach 会让同一会话登记两次（日志两条"会话 #N"，`use`/`close` 行为错乱）。

---

## 35. tracker 限流按读写分表

`trackerLimit(write bool, ...)` 的键前缀是 `tracker|read|` / `tracker|write|`，
与公开管理端点的 `http|` 分离。

**为什么**：单面泛洪不应跨面拒绝服务（同上文限流器容量 fail-closed 的原则）；
读写请求特征差异大（读是每个下载任务都查，写是做种方节流上报），阈值不能共用。

`webRL == nil`（极简构造的测试 Server）时必须跳过限流而不是 panic：
限流是加固，不是可用性前提。

---

## 36. 群组密钥不能为空

`ShareFile` / `registerShare` 都拒绝空群组。

**为什么**：群组密钥是 swarm 会话的**共享密钥**——下载方用
`HMAC(GroupKey, challenge)` 证明身份，做种方用同一密钥派生握手密钥。
空群组时：`AppendSwarmGroupKey("")` 直接 return（`swarmKeys` 为空）→
被连方 `authKeys` 回落成设备 KEY → 发起方用空密钥派生 → `authentication failed`。

实测结论：**空群组下 P2P 100% 不通**（TCP 回退能连上，握手必失败）。早期实现
静默接受空群组，产生"`shared` 显示正在做种、但任何节点永远拉不到块"的死状态。

**陷阱**：不要在登记路径上加"允许空群组"的宽松分支来"方便演示"。要么要求群组，
要么实现真正的匿名共享（需要另一套密钥协商，不能靠空串）。

同族：`SetSwarmGroupKeys` / `AppendSwarmGroupKey` 都过滤空串，三者必须一致。

---

## 37. `-exec` 下后台任务必须阻塞

`-exec` 与交互式共用命令处理代码，但**语义必须不同**：交互式里 `download` 是后台任务
（用户可以 `downloads` 看进度）；`-exec` 里必须阻塞到完成。

**为什么**：`-exec "download ...; quit"` 会在下载刚启动时执行 `quit`，节点
`Close()` 把所有在途 HTTP 请求以 `context canceled` 取消（实测必现），
脚本化下载完全不可用——而且**看起来像成功**（进程退出码 0）。

**规则**：新增任何"启动后台任务"的命令时，在 `-exec` 分支上同步等待，
或在文档里明确写出"必须配 `wait`"。

---

## 38. 断点位图：先 Sync 数据，再写 meta

`savePartMeta` 之前必须 `file.Sync()`。

**为什么**：顺序反过来，崩溃时会出现"meta 声称块已完成、磁盘上还是空洞"。
续传会跳过这些块，最终整包 SHA-256 必失败，之前下载的全部内容作废。

同族：位图要**周期性**落盘（当前每 8 块），只在 `Run` 返回时写的话，
`kill -9` / 断电会丢掉全部进度，续传退化为从 0 开始。

---

## 39. TTL 不是容量上限

`chalsByKey` / `connectAuth` 都有 3 分钟 TTL 与 30 秒 GC，看起来"自然回收"，
但 TTL 只限制**单条的存活时间**，不限制**同时存在多少条**。

多源 IP 泛洪（每 IP 120/min）可在清理周期内堆出任意多条，且 GC 前堆得越多、
单次 GC 越久（持 `s.mu`，会阻塞所有信令处理）。

**规则**：新增任何"按外部输入增长的长期 map"，必须同时给出
1. TTL / 定期清理，**并且**
2. 硬容量上限 + 满时 fail-closed 策略。

只做 1 不做 2，等于把内存上限交给攻击者。参考实现：
`replaySeen`（先判满再插入，顺序不可颠倒）、`rateLimiter`（容量 65536）、
`uploadStats`（50000 条）、`chalsByKey`/`connectAuth`（65536 条）。

满时**必须回明确的错误**（`server busy: …`），不能静默丢弃——静默丢弃会让客户端
只看到"连接超时"，把运维引向错误方向。

---

## 40. HTTP 观测只记慢与错，且不含查询串

`instrument` 只记录 ≥1s 的请求与 5xx。

**为什么**：`/healthz` 可能每秒被探活多次；若全量记录，日志瞬间失去价值，
真正的慢请求会被淹没。

**为什么不能带查询串**：tracker 的 `file_key`、可能的 token 都在 query 里，
写进日志等于泄漏。只记 `r.URL.Path`。

**陷阱**：新增高频端点（探活/轮询/心跳式接口）时确认它不会被记录；
新增慢端点时确认它**会**被记录（否则问题不可见）。

---

## 41. `manifest.URL` 是外部输入，默认禁止指向内网

下载方在没有 `task.URL` 时会采用 tracker 清单里的 `manifest.URL` 作为 HTTP 兜底源
（`swarm/task.go` `fallbackURL`）。**这个字段完全由其他节点申报**——任何能登记清单的
节点都能填任意字符串。直接拿去 GET，下载方就成了攻击者的 SSRF 代理：
打自己的管理口、内网服务、云元数据（`169.254.169.254`）。

三层防护（缺一不可）：

| 层 | 位置 | 做什么 |
|---|---|---|
| 服务端登记 | `server.validateManifestURL` | 形态校验：非空时必须是 http/https 且带主机名；长度 ≤2048 |
| 客户端登记 | `api.validateShareURL` | 同上（纵深防御：可能连到未升级的旧服务器） |
| **拨号前** | `swarm/urlguard.go` `safeDo` | **真正的拦截**：拒绝私有/环回/链路本地/CGNAT/保留地址；检查 DNS 解析结果（防重绑定）与重定向落点 |

默认策略禁内网。内网部署需要从内部 HTTP 源兜底时，显式设
`api.Config.AllowPrivateHTTPFallback = true`（进程级，`swarm.SetAllowPrivateHTTP`）。

**陷阱**：`http.NewRequest` 接受 `file:`/`gopher:`/`dict:` 等 scheme，
不在 `safeDo` 里卡 scheme 就等于没卡。所有对外部 URL 的请求必须走 `safeDo`，
绕过它等于绕过全部防护。

**为什么内网判定只能在下载方做**：服务器不知道每个下载方的网络位置——
内网部署的节点确实需要访问 10.x 的源，公网下载方则绝对不能访问自己的 10.x。
同一个 URL 对不同节点安全性不同，只有下载方自己能判定。

---

## 42. 内容即身份：URL 不参与清单等价性

`swarm.FileKey` 就是内容 SHA256。同一个文件可以有零个或多个 HTTP 源，
因此 `manifestEquivalent` **只比内容字段**（FileKey/Size/ChunkSize/SHA256/ChunkHashes），
URL 与 Name 不参与。

早期把 URL 算进等价性，造成两个实际缺陷：

1. **下载方无法做种**：A 用 URL_X 共享 → B 下载完成后想以自己的名义做种
   （无 URL 或不同 URL）→ 服务端判 `manifest conflict` → B 静默不做种，
   尽管它已持有完整内容。「下载完自动做种」因此形同虚设。
2. **同一内容只能记住一个源**，多镜像无法共存。

合并规则（`server.registerManifestErr`）：**以先登记的 URL 为准，后来者只能补空缺**。
若允许覆盖，任何下载过该文件的节点都能把全网的兜底源指向自己控制的地址。

同族：`api.registerDownloadedHash` 在自动做种前会把 `m.URL` 覆盖成 `task.URL`——
本机没有理由替别人的 URL 背书；本机可信的源只有调用方显式给的 `task.URL`。

---

## 43. 限频必须写在"实际受影响的资源"这一层

`httpFallbackAllowed` 的退避状态在 `SwarmDownloader` 上，不是 worker 局部变量。

**为什么**：早期是每个 worker 各自的 `lastHTTPAt`。4 个 worker 的实际请求速率是
`4 × 1/5s`，16 个就是 `16 × 1/5s`——注释写着"防打爆死源"，实现却在并发越高时打得越猛。
这与 `docs/08 §30`（上传统计的 map 必须按 Node 而非按 goroutine）是同一种错误：
**状态的归属层选错，限频就只是幻觉**。

**并且要区分成功与失败**：
- 成功不限频。HTTP 源常常是唯一可用源（清单自带 URL，或 P2P 全体失联），
  限频会把下载速度钉死在"1 块 / 间隔"，等于功能退化。
- 失败才退避，且是**共享**退避（并发失败只延长不缩短）。

> 变更检查点：任何"每 N 秒最多一次"的逻辑，先问状态该挂在哪个对象上。
> 挂在处理者的局部变量上，意味着随并发数成倍放大。

---

## 44. 群组会话（免设备 KEY）只能传块，不能发消息/传文件

`session.Params.Group != ""` 标记的是**群组会话**：用群组密钥建连，不需要
对端设备 KEY。它的唯一用途是 swarm 文件块共享（含自动更新加速）。

**为什么必须拦截**：设备 KEY 是"是否允许某人找我说话"的唯一凭据。若群组会话
能承载用户消息，任何知道群组密钥的人就直接绕过了这层鉴权——而群组密钥在设计上
可以是公开的（自动更新的场景里它本来就随客户端分发）。

三道闸（收发两端都要，只堵一侧等于没堵）：

| 位置 | 作用 |
|---|---|
| `SendMessage` / `SendMessageWithAck` / `SendFile` | 发端早失败：`errGroupSessionNotForUser` |
| `dispatchCtrl` 的 `CtrlUser` 分支 | **收端**静默丢弃（约束不守规矩的实现） |
| `file.go` 文件接收入口 | 读到文件头之前就拒绝 |

上层还有两处配套（`pkg/api`）：
- `Sessions()` 不返回群组会话（它不是"用户之间的连接"）
- `BroadcastMessage` 跳过群组会话

**陷阱**：只在发送侧校验是不够的。发送侧约束的是"自己的实现"，收端校验才是
真正的边界——恶意节点可以手搓 `FrameCtrl{Type: CtrlUser}`。

---

## 45. P2P 拉块：源"忙"不等于"不可用"

`scheduler.acquire()` 是阻塞获取，`candidates()+begin()` 是非阻塞抢。

**为什么必须阻塞**：peer 是块级独占的（`begin` 置 `inflight`）。单做种方 +
4 worker 时，只有 1 个 worker 能拿到它，另外 3 个 `candidates()` 跳过 inflight
的 peer → `data == nil` → **立刻 HTTP 兜底**。

实测（3MB / 12 块，单做种方）：

| Workers | P2P | HTTP |
|---|---|---|
| 1 | 12 | 0 |
| 4（默认，修复前） | 1 | 11 |
| 4（默认，修复后） | 12 | 0 |

这一条最要命的地方是它**恰好命中自动更新最常见的场景**（早期只有一两个做种方）：
做种方越多，抢占失败率越低，问题越不明显；做种方越少，P2P 加速越彻底失效。

**取值边界**：`peerAcquireWait = 3s`（与单块超时同量级），`peerAcquirePoll = 5ms`。
真死源由 `chunkStallBudget` 负责判死，`acquire` 只覆盖"健康单源被并发挤掉"。

> 变更检查点：任何"并发 N、资源 M（M<N）"的设计，必须回答"N-M 个失败者干什么"。
> 若答案是"立刻降级到更慢但可用的路径"，那 M 小时就退化成纯降级路径。

---

## 46. 修改协议时的最小验证集

改任何字节格式后，至少跑：

```bash
go test ./pkg/wire/ ./pkg/rudp/ ./pkg/signaling/ ./pkg/session/ -count=1
go test ./pkg/api/ -run TestE2E -count=1
python scripts/check-abi.py
python scripts/check-docs.py
```

再手工检查：`PROTOCOL.md`、`docs/03-protocol.md`、`docs/05-api-surface.md` 是否同步。

---

## 群组与鉴权相关约束（v2 引入）

### 1. 群组会话不得用于用户消息

`ConnectSwarm` 建的是**免密钥的群组会话**，它只承载 swarm 块传输。
若允许其发送消息/文件，设备 KEY 就完全失去意义——任何知道群组名的人都能给你发消息。

实现上在**收发两端**都拦：

| 位置 | 行为 |
|---|---|
| `SendMessage` / `SendMessageWithAck` / `SendFile` | 发端返回 `errGroupSessionNotForUser` |
| `dispatchCtrl` 的 `CtrlUser` 分支 | **收端静默丢弃** |
| 文件接收路径 | 读文件头之前就拒绝 |

只拦发端是不够的——那约束的是"自己的实现"；攻击者可以手搓 `FrameCtrl{Type: CtrlUser}`。

`Sessions()` 与 `BroadcastMessage()` 都跳过群组会话，否则应用层会把群组对端当成普通联系人。

### 2. 系统 token 与群组 token 互不越权

判断归属的是**作用域**（`admin_tokens.scope`），不是端点路径：

- 群组 token 访问 `/api/devices` → `401`（查不到 system 作用域会话）
- 系统 token 访问 `/api/group/*` → `403`（需要群组凭据）

不要把这两条"合并成都能访问"——那等于取消了群组隔离。

### 3. 安全密码不能登录

`admin_hash` 与 `security_hash` 用途严格分离：

| 密码 | 接口 | 能否登录 |
|---|---|---|
| 管理密码 | `/api/group/login` | ✅ |
| 安全密码 | `/api/group/recover`（重置管理密码） | ❌ |

`/api/group/recover` 是**无会话**路径（它存在的意义就是"密码忘了"），
因此必须限速 + 统一错误文案（"群组名或安全密码错误"），否则可枚举群组名。

### 4. 准入安全网不得覆盖显式配置

`enforce_group_exist` 的安全网（空库时自动降级）只在**该值未在 config.json 中显式出现**时生效。
若用户明确写了 `true`，即使库为空也必须保持强制——否则管理员会看到自己设的开关被悄悄改掉。

判定依据是 `FileConfig.EnforceGroupExistExplicit`，由 `LoadConfigFile` 通过
`map[string]json.RawMessage` 探测字段是否存在（`json.Unmarshal` 到结构体会用默认值填满，
事后再也无法区分"未设置"与"设为默认值"）。

#### 保存路径同样必须维护这个标志（已修复的缺陷）

`EnforceGroupExistExplicit` 是 `json:"-"`（不能出现在 JSON 里，否则用户能直接伪造
"我设过"）。因此 `apiConfigSave` **不能**直接从请求体解码就存盘——那样它永远是 `false`：

- 管理台保存时把 `/api/config` 的整个响应原样 POST 回来 → 标志被抹掉
- 下一次 `checkAdmissionSafety` 在空库时认为"用户没设过" → 自动关掉强制准入并写盘
- 用户显式勾选的开关被静默改掉，正是本节开头禁止的行为

当前实现（`web.go` 的 `apiConfigSave`）：先 `io.ReadAll` 读全量，再用
`map[string]json.RawMessage` 探测 `enforce_group_exist`，然后才解码到结构体。

| 请求体情况 | `Explicit` | `EnforceGroupExist` | 理由 |
|---|---|---|---|
| 带了 `enforce_group_exist` | `true` | 用请求值 | 用户本次明确表态 |
| 没带 | **沿用现值** | **沿用现值** | 不能因为字段缺失就把安全开关置 false（零值陷阱） |

回归测试：`TestConfigSavePreservesExplicitEnforce`（三个用例：带 true / 不带 / 带 false）。

> **同理适用于未来任何 `json:"-"` 的派生状态字段**：它们不可序列化，任何写盘路径
> 都必须先探测再赋值，不能信任解码结果。

### 5. 群组库句柄必须显式关闭（但**不删文件**）

`groupstore` 打开 SQLite 后持文件句柄。Windows 上未关闭会导致 `TempDir` 清理失败
（`unlinkat: file in use`），Linux 上则表现为 WAL 文件残留。

所有启动服务器的路径（含测试）都必须能拿到 `*Server` 并调用 `Close()`：
`server.Config.Instance` 回调就是为此存在。

> **已修复的陷阱（v1）**：早期 `closeGroupStore()` 在关闭后还 `os.Remove` 库文件，
> 理由是“Windows 上 WAL 句柄会让 `t.TempDir` 清不掉，所以顺手删了”。
> 代价是**任何一次正常停止都永久丢失全部群组与管理员会话**——SIGTERM、管理台重启、
> `Run` 返回三条路径都经过它，而日志里一个字都不报。
> 现在只关句柄；测试清理交给 `t.TempDir()` 自己（它在 `t.Cleanup` 里运行，
> 先注册的 `closeGroupStore` 会先执行，句柄已释放）。
> 回归测试：`TestCloseGroupStoreKeepsDatabaseFile`（盯“关服 → 重开 → 数据还在”链路）。

### 6. 前端产物必须提交，且 `/api/` 不参与 SPA 回退

- `pkg/server/web/dist/` 提交进仓库：`go build` 不能依赖 Node。
  CI 重建后比对 `git diff`，不一致即失败。
- `mountUI` 的 `/` 处理器必须**放行** `/api/` 与 `/healthz` 到 404，
  否则拼错的 API 路径会返回 `index.html`，前端拿到 HTML 去 `JSON.parse` 后
  报一个与真实原因无关的错。

### 7. WebSocket 不得成为唯一数据通道

`sentinel`：前端 `usePolling` 始终运行，WS 只做加速。原因：

- 反代/防火墙常阻断 Upgrade（企业网络尤其）
- WS 断了但 HTTP 正常是常见状态
- 若前端只在 WS 通时更新界面，用户会看到"数据不刷新"而不知道原因

### 8. 群组库必须用绝对路径，且关服不删库

**关服不删库**（见上文 §5）：`closeGroupStore()` 只关句柄。
库文件是长期运营数据，任何删除都必须由人显式执行。

**仍建议给 `group_db` 配绝对路径**，但理由变了：相对路径基于进程工作目录
（systemd 下可能就是 `/`），升级/重启时可能落到另一个目录——
于是“群组全部消失”而日志里看不出一行错误。这属于部署规范，不是代码缺陷。

### 9. 管理会话存 SQLite 的副作用

会话不再在内存 map 里，而跟群组同库。三个必知的连锁反应：

| 操作 | 副作用 |
|---|---|
| 手工删除/丢失 `groups.db` | **全部管理员（含系统管理员）必须重新登录**（代码本身不删库） |
| 群组被禁用/删除/重置密码 | 按 `scope` 批量沏销该群组**全部**会话——不要以为只影响当前操作者 |
| 服务器按新配置重启 | `Run` 的 restart 分支显式 `RevokeAll()`，跨实例幽灵会话不存在 |

**不得回退为包级 `tokens map`**：那样就无法同时满足“群组会话跟群组走”与“重启沏销”两个要求，
并且两套代码并存时必然有一处忘记沏销。

### 10. 准入失败必须 fail-open，但必须可见

存储故障时准入必须放行，不能把“附属能力坏了”放大成“全员拒入”。
但**触发条件很容易写错**，v1 就写错过：

| 版本 | 判定 | 实际行为 |
|---|---|---|
| v1（错） | `gs == nil`（存储实例拿不到） | **永不成立**：`groupstore.Open` 总是降级到内存库而不是返回 nil → 真实行为是 **fail-closed** |
| 现在 | `gs == nil \|\| gs.Memory()` | 磁盘库打不开（损坏/无权限/满）→ 放行 |

`gs.Memory()` 的语义是“**因故障降级**为内存库”。配置 `group_db: ":memory:"`
是**有意**使用内存库，标志为 false，仍按库内容正常判定——否则想验证准入也验不了。

| 选择 | 后果 |
|---|---|
| fail-closed（拒绝） | 磁盘满/SQLite 损坏 → **全部客户端无法入群 → 连带 P2P 下载全挂** |
| fail-open（放行） | 准入失效，但信令/tracker/已入群节点照常 |

**代价必须被看到**（不能只写日志）：

| 出口 | 内容 |
|---|---|
| `GET /api/group/exists` | `allow_reason: "storage_degraded"` + `storage_degraded: true` |
| `GET /api/admin/groups` | `memory_mode: true` |
| 管理台群组页 | 顶部脉色横幅提示“当前运行在内存模式” |

> 回归测试：`TestAdmissionFailOpenOnStorageFailure`、`TestIntentionalMemoryDBNotFailOpen`、
> `TestGroupExistsReasonStorageDegraded`。
>
> 改 `groupAllowed` 前先想清楚：你是要修一个安全漏洞，还是要制造一次全量不可用。

### 11. 禁用优先于白名单

`groupAllowed` 的判定顺序不能随意调换：

```
1. enforce_group_exist 关闭        → 放行（旧行为）
2. 存储故障（nil / Memory()）      → 放行（fail-open）
3. 库里有结论 → 已登记且未禁用 ⇒ 放行；已禁用 ⇒ 拒绝
4. 库里查不到 → 看 swarm_group_keys 白名单
```

**为什么禁用必须排在白名单之前**：v1 先查白名单、命中即 return true，
于是“同时在 `swarm_group_keys` 里且已被禁用”的群组仍能加入——管理台显示“已禁用”、
`/api/group/exists` 却返回 `allowed:true`，“禁用即吊销会话”也形同虚设。

禁用是**更晚、更明确**的管理意图（有人在管理台按了按钮），不应被一条静态配置项推翻。
白名单的语义收敛为“允许**未登记**的群组名”，而不是“让已禁用的群组重新生效”。

回归测试：`TestDisabledGroupBeatsWhitelist`、`TestWhitelistAllowsUnregistered`。

### 13. 三个版本号不可混用，且只在 wire 里定义一次

| 名称 | 真源 | 改它的后果 |
|---|---|---|
| 发行版本 `buildinfo.Version` | `-ldflags -X` | 只影响展示 |
| **协议版本** `wire.ProtocolVersion` | `pkg/wire/wire.go` | **不兼容变更**：握手、注册、HTTP 门槛全部失效 |
| 帧格式版本 `wire.Version` | `pkg/wire/wire.go` | 所有节点解包失败 |

**必须遵守**：`buildinfo.ProtocolVersion` 与 `cgo` 的 `p2p_version()` 只能
**引用** `wire.ProtocolVersion`，绝不能在各自包里写一个数字。前端另有一份副本
（`web/src/lib/version.ts`），因为前端不是 Go 程序。

历史坑：`cgo.go` 曾硬编码 `return 1` 且 `versionStr` 写死 `"p2p/1.2"`，
与任何常量无关——升级时必然静默滞后。`scripts/check-docs.py` 现在会断言
四处一致，改错了直接失败。

### 14. HS1/HS2 是 65 字节定长

`Pub(32) || Nonce(16) || Tag(16) || Proto(1)`。

- 改成 64 或 66 → **所有握手失败**，且错误是"bad HS1 length"，
  看起来像网络问题而不是版本问题。
- `Proto` 放在**末尾**：放在头部会改变 HMAC Tag 的覆盖范围，
  使"引入版本"本身变成对 Tag 语义的破坏。
- `Proto` **不参与 Tag 计算**：它可被篡改，这是刻意的。认证由 Tag 与
  HS2 的共享密钥证明完成；版本只是协商提示，篡改成更高值也不会获得权限。
- 旧 64 字节格式**直接拒绝**，不静默当作 `Proto=0`——那会让
  "包被中间设备截断一字节"与"对端很旧"无法区分。

### 18. Windows DLL 必须 `-ldflags "-s -w"`，否则拒绝加载（PE 特有问题）

不剥离调试信息时，cgo 生成的 DWARF 段（`.debug_info` / `.debug_line` 等）
其 `VirtualAddress` 会被算到远超 `SizeOfImage` 的范围：

```
section '/4'  VA=0x56640000  vs  SizeOfImage=0x279000
section '/20' VA=0x56640000
section '/36' VA=0x56640000
```

Windows 判定 `ERROR_BAD_EXE_FORMAT(193)`，`LoadLibrary` 直接失败。

**迷惑之处**：

- PE 头合法（Machine=0x8664、Magic=0x20B、IMAGE_FILE_DLL 置位）
- 导入表正常（只有 KERNEL32/msvcrt）
- 导出表 33 个符号全在，`objdump` 能列出来
- 文件长度正常
- `check-abi.py` 的静态文本比对全绿

也就是说**所有静态检查都通过，但宿主一个函数都调不到**。实测最小
`c-shared` 示例（十几行 Go）也同样触发，与项目代码无关，只与是否 `-s -w` 有关。

**防线**（两道，都已接入 `scripts/build-all.sh` 与 CI）：

| 工具 | 检查 | 覆盖 |
|---|---|---|
| `scripts/check-abi.py` | 解析 PE，找 VA >= `SizeOfImage` 的 section | 静态，可在任意平台跑（不需要产物能被加载） |
| `scripts/abi_load_check.c` | 真的 `LoadLibrary`/`dlopen` + 逐个核对 33 个导出 | 运行时，跨平台，需与产物同架构 |

第二道比第一道更根本：静态检查通过 ≠ 产物能用。同类问题还有
**交叉编译的 `.so` 依赖宿主没有的运行时**（musl 版在 glibc 机器上缺
`/lib/ld-musl-*.so`），`nm`/`objdump` 只列符号、不解析依赖链，一样看不出来。

两者的共同局限：只能核对与宿主**同架构**的产物。386/arm 产物在 x86_64
上加载必然失败，那不是产物的错——`build-all.sh` 与 CI 会按架构跳过并
**打印跳过原因**，而不是静默略过（静默跳过会让人以为"检查过了"）。

### 22. `UnfinishedFiles()` 必须在会话关闭后仍可读

自动续传的调用点（`api.go` 的 `watchLink`）是这样用的：

```go
sess.Close()                                   // 旧会话已死
sess2, _, _ := n.connect(peerID, key, false)   // 重连
for _, path := range sess.UnfinishedFiles() {  // ← 仍在读旧会话
    sess2.SendFile(path)
}
```

所以 `sendFiles` 表不能"终态即删"：

| 终态 | 处理 | 理由 |
|---|---|---|
| 成功 | **立即删除** | 否则每传一个文件就永久留一条（路径/文件名/计数），`UnfinishedFiles()` 随会话寿命无限增长——这是真实的内存泄漏，此前只有 `prepFail` 路径删 |
| 中断 | **保留** | 上面那段代码要用它；提前删会让"断线自动续传"整体失效（`TestE2EAutoReconnect` 60s 超时） |

代价是中断记录留到会话对象被回收。这可以接受：中断本身就意味着会话即将结束，
不是长期增长路径。

**普遍教训**：清理"终态资源"时，先确认有没有人在终态**之后**读它。
"没人再用了"这个判断在异步流程里很容易错一步。

### 21. 会话关闭后，用户回调仍必须送达

`Session.dispatch` 把回调投递到 `dispCh`，由 `dispatchLoop` 串行执行。
曾经的写法是：

```go
func (s *Session) dispatch(fn func()) {
    select {
    case s.dispCh <- fn:
    case <-s.closed:      // ← 关闭后静默丢弃
    }
}
```

`dispatchLoop` 在 `<-s.closed` 时直接 `return`。于是**在关闭路径上产生的
终态回调永远不会执行**——典型的是 `sendFileLoop` 的：

```go
case <-s.closed:
    finish(false, "session closed")   // 经 dispatch 投递
```

后果：宿主的 `OnFileDone` 永远等不到结果，文件传输"卡死"而不是"失败"。
实测中断后等 30s 仍无回调。

**修法有两层，缺一不可**：

```go
// 1) 带标志的互斥，而不是裸 select
func (s *Session) dispatch(fn func()) {
    s.dispMu.Lock()
    if s.dispStopped {          // 分发协程已退出
        s.dispMu.Unlock()
        fn()                    // 就地同步执行
        return
    }
    s.dispCh <- fn
    s.dispMu.Unlock()
}

// 2) dispatchLoop 退出前排空缓冲
case <-s.closed:
    s.dispMu.Lock()
    s.dispStopped = true
    s.dispMu.Unlock()
    for { select { case fn := <-s.dispCh: fn(); default: return } }
```

**为什么不能用裸 `select`**：两个 case 同时就绪时 Go **随机**选一个，
可能把回调塞进一个已经没人读的缓冲通道——表面"改了"，实际仍然丢，
而且变成偶发（-race 下 1/6 概率复现，比稳定复现更难查）。

**判据**：任何"投递到队列 + 独立的消费协程"结构，都要问一句
"消费者退出后，生产者投递的东西会怎样"。回调、事件、结果通知都属于
必须送达的类别，不能静默丢。

### 20. 平台分支的构建脚本，必须至少在两个平台各跑一次

`build-all.sh` 里出现过这种代码：

```bash
if [ -x /c/msys64/mingw64/bin/gcc.exe ]; then     # Windows 上命中
    WIN64_CC=/c/msys64/mingw64/bin/gcc.exe
elif command -v gcc >/dev/null 2>&1; then          # Linux 上也命中！
    WIN64_CC=$(command -v gcc)                     # → x86_64-linux-gnu-gcc
fi
```

在 Windows 上这永远走第一个分支，看不出问题；在 Linux 上走到 `elif`，
拿原生 gcc 编 `GOOS=windows`，在 `#include <windows.h>` 处必失败。
因为脚本有 `set -e`，**整份构建就此退出**——后半段的校验步骤一步都不执行。

这比"某个平台少产物"严重得多：**校验没跑，却没有任何提示**，
看起来像"构建成功但产物不全"。

**判据**：任何 `command -v <工具>` 的回退分支，都要验证该工具的
**目标平台**而不只是"它存在"。C 编译器用 `-dumpmachine` 看 target triple：

```bash
gcc -dumpmachine      # x86_64-w64-mingw32（可编 Windows）/ x86_64-linux-gnu（不能）
```

**流程判据**：改了构建脚本的平台分支后，至少在 **Windows + Linux**
各跑一次完整脚本，确认两条路径都走通、且**末尾的校验步骤真的执行了**。

### 19. `-s -w` 只在 Windows 上是必需的，musl 产物的加载失败是环境不是缺陷

Debian 13 上的实测（同一份源码，同一天，gcc 14.2）：

| 产物 | 大小 | `dlopen` |
|---|---|---|
| `libp2p-linux-amd64.so`（`-s -w`） | 8.2 MB | ✅ 33 个导出全部解析 |
| 同上不加 `-s -w` | 12 MB | ✅ 同样全部解析 |

所以第 18 条的陷阱是 **PE 特有**的：Windows 校验 `SizeOfImage`，调试段的
`VirtualAddress` 一超出就 `ERROR_BAD_EXE_FORMAT(193)`；ELF 的段表不因此失效。
对所有 `c-shared` 统一加 `-s -w` 的理由是"一致性 + 版本注入 + 体积"，
不是"否则加载不了"——把理由写错会在将来误导人去找一个不存在的约束。

**musl 产物是最容易误判成"产物坏了"的场景**：

```
$ ./abi_load_check dist/libp2p-linux-amd64-musl.so
  加载失败 ...: /lib/x86_64-linux-gnu/libc.so: invalid ELF header
```

看起来像坏库，实际原因是 musl 产物的 `NEEDED` 写 `libc.so`，而 glibc 的
`/lib/x86_64-linux-gnu/libc.so` 是个**链接脚本**（ASCII 文本），不是 ELF：

```
$ readelf -d ...-musl.so | grep NEEDED   →  libc.so
$ readelf -d ...linux-amd64.so | grep NEEDED  →  libc.so.6
$ file /lib/x86_64-linux-gnu/libc.so     →  ASCII text
$ file /usr/lib/x86_64-linux-musl/libc.so →  ELF 64-bit LSB shared object
```

带上 musl 库目录就能正常加载：

```
$ LD_LIBRARY_PATH=/usr/lib/x86_64-linux-musl ./abi_load_check ...-musl.so
  核对 33 个导出，缺失 0
```

因此 `verify_lib` 对 musl 产物会**自动重试**而不是跳过，并在成功时打印
"（musl 产物需 LD_LIBRARY_PATH=…，非缺陷）"。判据是"默认路径失败且
label 含 musl 时再试一次，两次都成功才算通过"。

### 17. 状态标志置位后必须 Broadcast，否则 Read 永久挂死

`rudp.Conn.Read` 的结构是"检查—等待"：

```go
for {
    if len(c.readQ) > 0 { ... return }
    if c.readErr == nil && c.eofPending { c.readErr = ErrEOF }
    if c.readErr != nil { return 0, c.readErr }
    c.cond.Wait()   // ← 只在这里让出
}
```

它只在进入 `Wait` **之前**检查状态。因此任何修改 `readQ` / `eofPending` /
`readErr` 的路径都**必须** `cond.Broadcast()`，否则那个时代正在 `Wait` 的
`Read` 不会重新检查——它会被其他路径（`Tick` → `HandleAck` 每 10ms 无条件广播）
偶然唤醒，看起来"大部分时候正常"，只在时序凑巧时永久挂死。

历史坑：`HandleFrame` 的按序 FIN 分支与 `drainOOO` 的 FIN 分支都漏了广播，
导致 `TestEOFAfterFIN` 在 `-race` 下约 1/20 概率超时，且失败信息只是
"test timed out"，看不出问题所在。

**排查提示**：这类 bug 的症状是"偶发、低概率、超时而非断言失败"。
用 `go test -race -count=20` 循环跑才能稳定复现；单次运行几乎总是通过。

### 16. uint32 门槛转 uint8 时必须钳位，不能直接转换

`api.Config.MinServerProto` 是 `uint32`（配置字段习惯用宽类型），
`session.Params.MinProtoVersion` 是 `uint8`（要进 65 字节的握手包）。

`uint8(256) == 0` —— 用户把门槛设成 256，实际得到"**完全不校验**"，
比默认值还松，而且没有任何迹象。300 → 44、1000 → 232，都是"比设定更松"。

正确做法是钳到 255（`clampProto`）：宁可严格到无人能过（立刻可见地失败），
也不要悄悄放松。同理适用于任何"宽类型配置 → 窄类型线上字段"的转换。

### 15. 版本门槛有豁免清单，且豁免是有理由的

| 豁免 | 理由 |
|---|---|
| `/healthz` | 被挡会让编排系统反复重启一个"其实还能干活"的实例 |
| `/api/security` | 客户端靠它**询问**版本；挡它会造成死锁 |
| `/api/group` | 游客查询，无凭据 |
| `/swarm/peers`、`/swarm/manifest` | 只读，无持久副作用；拒绝只让老客户端"查看"功能失效却不减少风险 |
| 管理台 `/api/*` | 前后端同包发布，proto 天然一致；挡它会把管理员锁在门外，且没有任何界面能改回来 |

新增端点时**默认应校验**；要豁免必须在此表里加一行并写明理由。

### 12. 会话 ID ≠ 对端设备 ID

`session.Session.ID()` 是握手时由发起方生成的**随机会话 ID**（用于
DATA/BEAT 外层包的会话路由），与设备身份无关。识别"这条会话属于哪个设备"
必须走 `Node.sessPeer[session]`。

**踩过的坑**：

| 位置 | 错误写法 | 实际后果 |
|---|---|---|
| `DisconnectPeer` | `s.ID() == peerID` | 永远匹配不到 → 恒定返回 0，一条会话都没断 |
| `Sessions()` | `PeerID: s.ID()` | 返回随机数 → 调用方拿它去 Connect/Disconnect 全部落空 |
| `sendPunchReq` 载荷 | 填 `targetID`（被叫方自己） | 被叫方把对端记成自己 |

三处叠加时，`DisconnectPeer` 的注释写着"返回实际关闭的会话数"，
但实现返回 0；调用方以为断开成功，实际连接还在。这类"签名正确、语义错误"
的缺陷不会让任何测试失败——**除非专门断言返回值与会话数**。

回归测试：`TestDisconnectPeerClosesOnlyTarget`、`TestSessionCountMatchesSessions`。
