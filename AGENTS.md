# AGENTS.md — 本仓库的强制工作约定

## 文档同步（每次功能变更必做，不是可选项）

**总则：功能新增 / 功能调整 / 功能下线 → 必须同步更新文档；纯 BUG 修复 → 不计入。**

判定标准：

| 类型 | 例子 | 是否更新文档 |
|---|---|---|
| BUG 修复 | 修 race、修越界、修 `EADDRINUSE` | **不需要** |
| 行为纠正但不是缺陷 | 改错误文案、改日志措辞 | 不需要 |
| 功能变更 | 新增 API/导出/路由/命令/配置字段 | **必须** |
| 功能调整 | 改返回值语义、改默认值、改超时/上限、改失败行为 | **必须** |
| 功能下线 | 删除导出/路由/命令/配置字段 | **必须** |
| 协议变更 | 任何字节格式、字段、枚举、派生字符串 | **必须**（两份文档） |
| 架构变更 | 新增包、跨层依赖、新增常驻协程、锁归属变化 | **必须** |
| 已知限制变化 | 某个限制被解除或新增 | **必须** |

### 改了什么 → 改哪份文档

```
改导出符号        → docs/02, docs/05           + API.md
改 HTTP 路由      → docs/02 §9.1, docs/05 §3, docs/11 §3   + API.md §4
改鉴权/会话/群组  → docs/11, docs/03 §13, docs/05 §3
改 WS/前端        → docs/11 §7/§8, docs/05 §3.3
改 CLI            → docs/05 §4                  + API.md §6, README
改配置字段        → docs/05 §5, docs/07 §4      + API.md §5, config.example.json
改默认值/上限     → docs/01 §10, docs/05 §5, docs/07
改协议字节        → docs/03, docs/08           + PROTOCOL.md
改协议版本/门槛    → docs/03 §15, docs/07 §9, docs/08 §13-15 + CHANGELOG.md, wire.ProtocolVersion（四处一致，校验器会拦）
加功能            → docs/04（台账 F-xx 必须）
加常驻协程/锁     → docs/01 §6/§7
发现隐性约束      → docs/08 新增条目
改构建/CI/发布    → docs/06                     + DEVELOPMENT.md
改产物格式/加载    → docs/06 §2.4, docs/12 §3    + scripts/check-abi.py
平台特有缺陷      → docs/12 §3（新增小节）, docs/08（若是隐性约束）
改部署/容量       → docs/07
改 SQLite schema  → docs/11 §2.2, docs/07 §10, docs/10
加 C ABI 导出      → docs/02, docs/05          + examples/ 至少一个示例
加前端纯逻辑       → docs/11 §8                + web/test/
```

### 提交前必须通过

```bash
python scripts/check-docs.py         # 导出符号 / HTTP 路由 / CLI 命令 / 配置字段 / 相对链接
python scripts/check-abi.py          # C ABI 头文件与包装器一致 + PE 结构
python scripts/check-examples.py     # 示例与 cgo/p2p.h 双向一致（改导出必须同步 examples/）
python scripts/check-coverage.py     # 覆盖率门槛（基线见 scripts/coverage-baseline.json）
cd web && npm test                   # 前端纯逻辑（api 鉴权/版本语义、ws 退避、格式化边界）
gofmt -l . && go vet ./...
staticcheck ./...                    # 死代码（U1000）与可疑表达式（SA4000/SA4006）
go test ./pkg/...
go test -race ./pkg/...              # 改了并发相关代码时必须

# 改了 c-shared 构建/工具链时，还必须在真机上跑一次完整脚本
# （见 docs/12；本机 Windows 无法验证 ELF）
bash scripts/build-all.sh            # 末尾含运行时加载核对
```

`check-docs.py` 会机械校验：
- `cgo/p2p.h` 的每个导出都在 `docs/05` 里
- `pkg/server/{web,webgroup,webadmin,ws,swarm}.go` 注册的每条路由都在 `docs/05` 里
- `cmd/p2pnode/main.go` 的每个 `case` 命令都在 `docs/05 §4.2` 里
- `FileConfig` 的每个 json tag 都在 `docs/05` 与 `docs/07` 里
- **`web/src` 里调用的每个 `/api/*` 都在 `docs/05` 里**（防"前端调了不存在的端点"）
- **`docs/04` 声称"管理台有 X 页/按钮"时，前端必须真有实现**（防"文档承诺了不存在的按钮"）

台账里如果某能力**只有 API、管理台无界面**，入口列必须写「**仅 API**」——
这样校验器会跳过界面核对，也让读者一眼看出该去哪里调用。

CI（`.github/workflows/test.yml` 的 `docs` 步骤）会跑同一个脚本，**漏改文档直接失败**。

## 代码约定速查（详见 docs/08）

改代码前先读 [docs/08-invariants-and-traps.md](docs/08-invariants-and-traps.md)：那里记录的是"看起来能改、改了就坏"的地方。
几条最常踩的：

- 字节序有 3 类例外，不要"统一成大端"。
- 严格解析必须保留（宽松解析会被 fuzz 打成漏洞）。
- 回调分发协程不可绕过；`WriteFlush` 回调必须恰好触发一次。
- 同一 Conn 的帧必须走 `sendQ`（并发 `sendto` 会触发 SACK 重传风暴）。
- 断点协商绝不能默认 `offset=0`。
- 前端产物 `pkg/server/web/dist/` 必须提交（CI 会比对，不一致即失败）。
  `.gitattributes` 里对它标了 `-text`：禁止任何行尾转换，否则 CI 比对必然失败。
- 群组库错误路径是 **fail-open**（`groupAllowed` 在存储不可用时放行）——这是刻意的，别"修"成 fail-closed。
- 新增注册路由文件时，必须同步 `scripts/check-docs.py` 的 `check_routes()` 的 `sources` 列表。

## 其他

- `config.json` 与 `groups.db*` 含密码哈希，**不得入库**（已在 `.gitignore`）。
- 交付物只有 `p2pserver` / `p2pnode` 两个程序 + 可选 `p2p.dll`/`libp2p.so`。
- 平台重点是 Windows / Linux；Android 延后（F-57 ⏸）。
