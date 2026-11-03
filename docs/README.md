# P2P 框架文档中心（docs/）

本目录是**项目全景文档层**：回答"这个项目是什么、由哪些部分组成、各部分如何协作、改一处会影响哪里"。
根目录的四份文档是**单一主题的手册**，本目录负责把它们串成完整的系统认知，并补充根目录文档未覆盖的实现细节。

## 文档地图

| 文档 | 回答什么问题 | 什么时候必须更新 |
|---|---|---|
| [01-architecture.md](01-architecture.md) | 系统怎么分层？进程/端口/socket 怎么组织？连接建立经过哪些阶段？协程与锁怎么协作？ | 分层调整、新增阶段、新增常驻协程、锁归属变化 |
| [02-modules.md](02-modules.md) | 14 个包各自负责什么？关键类型、入口函数、必须遵守的不变量是什么？ | 任一包新增/删除导出符号、职责变化 |
| [03-protocol.md](03-protocol.md) | 线上字节格式的实现对照表；根目录 PROTOCOL.md 未覆盖的部分（信令安全信封、swarm 控制帧、连接报告、群组鉴权） | 任何字节布局/字段/枚举变化 |
| [04-features.md](04-features.md) | 功能清单（F-xx）、状态、入口、实现位置、测试覆盖、已知限制 | **功能新增/变更/下线时必须同步**（BUG 修复不需要） |
| [05-api-surface.md](05-api-surface.md) | Go / C ABI / HTTP / CLI / config 五层接口的**完整清单与调用契约**（返回值语义、缓冲约定、并发安全） | 导出函数、路由、CLI 命令、配置字段增删 |
| [06-build-test-release.md](06-build-test-release.md) | 怎么构建（含交叉编译与 cgo）、怎么测（-race/bench/fuzz）、CI 作业、发布流程 | 构建脚本、CI 矩阵、产物命名变化 |
| [07-operations.md](07-operations.md) | 怎么部署：端口与防火墙、配置项、容量与内存估算、监控、排障手册 | 部署形态、端口、容量上限、运维接口变化 |
| [08-invariants-and-traps.md](08-invariants-and-traps.md) | 哪些"看起来可以改"的地方其实改了就坏？（字节序、严格解析、回调分发、TIME_WAIT、SACK 回绕…） | 发现新的隐性约束时 |
| [10-upgrade-migration.md](10-upgrade-migration.md) | **升级与迁移指引**：破坏性变更、`swarm_group_keys` 自动导入、准入降级、TLS 启用、回滚 | 配置默认值或准入语义变化 |
| [09-doc-maintenance.md](09-doc-maintenance.md) | 变更类型 → 必须更新哪些文档的映射表；自检脚本 `scripts/check-docs.py` | 文档结构本身变化 |
| [11-admin-console.md](11-admin-console.md) | **管理台全貌**：两套角色与作用域、管理会话存储、群组生命周期与双密码、准入控制、WS 通道、Vue 前端目录与构建 | 路由/鉴权/群组语义/WS/前端结构变化 |
| [12-real-machine-verification.md](12-real-machine-verification.md) | **真机验证**：哪些问题在 Windows 上发现不了（ELF 加载、交叉编译链路、构建脚本平台分支）、instabox MCP 的配置与三个实测坑、验证清单 | 新增/变更远程验证方式、发现平台特有的构建问题时 |

根目录文档与本目录的分工：

| 根目录 | 定位 | 与本目录的关系 |
|---|---|---|
| [README.md](../README.md) | 门面：快速开始、卖点、命令速查 | 概览层，不重复 |
| [DESIGN.md](../DESIGN.md) | 设计决策与评审记录（为什么这样设计） | 本目录讲"实现成什么样" |
| [PROTOCOL.md](../PROTOCOL.md) | 字节级协议规范（第三方兼容实现的依据） | [03-protocol.md](03-protocol.md) 补实现侧的边角 |
| [API.md](../API.md) | 二次开发接口手册（怎么调用） | [05-api-surface.md](05-api-surface.md) 补契约细节与清单校验 |
| [DEVELOPMENT.md](../DEVELOPMENT.md) | 开发维护流程 | [06-build-test-release.md](06-build-test-release.md) 是其展开版 |

## 建议阅读路径

- **初次接触**：本文件 → [01-architecture.md](01-architecture.md) → [04-features.md](04-features.md)
- **要改代码**：本文件 → [02-modules.md](02-modules.md) → [08-invariants-and-traps.md](08-invariants-and-traps.md) → [09-doc-maintenance.md](09-doc-maintenance.md)
- **要接第三方**：05-api-surface.md（对照 API.md）
- **要部署/排障**：07-operations.md（含 `/healthz` 探活、`-version` 确认、续传与群组隔离排障）
- **要改管理台**：11-admin-console.md（角色/会话/群组/WS/前端）
- **要实现兼容客户端**：PROTOCOL.md + 03-protocol.md
- **产物发布前**：06（构建）→ 12（真机验证清单）——`.so`/`.dll` 的加载问题只有真机能发现

## 文档基线

- 基线提交：以仓库当前 `HEAD` 为准（本文不再钉固定提交号，避免每次提交都误报过期）
- 代码规模：约 32.7k 行 Go（含测试与示例），14 个 `pkg/` 包、2 个 `cmd/` 程序、1 个 `cgo/` 导出层、
  77 个测试文件 / 290 个 Test 函数
- 文中 `file:line` 引用仅作定位提示；重构后行号会漂移，符号名稳定。
  核验命令：`python scripts/check-docs.py -v`（导出/路由/CLI/配置字段/链接全量对账）

## 同步契约（摘要）

> **功能变更/调整必须更新文档；纯 BUG 修复不计入。**

完整映射表见 [09-doc-maintenance.md](09-doc-maintenance.md)。机械校验：

```bash
python scripts/check-docs.py      # 检查导出符号/路由/CLI 命令/配置字段是否都在文档中登记
```
