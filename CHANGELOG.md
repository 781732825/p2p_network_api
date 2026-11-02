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
