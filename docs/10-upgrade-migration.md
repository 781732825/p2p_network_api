# 升级与迁移指引

本文件覆盖**会造成行为变化**的版本迁移。纯 BUG 修复不在此列。

---

## 群组准入：`enforce_group_exist` 默认为 true

### 变化

旧版本中，群组只是 tracker 内存里的一串名字：客户端报什么名字都能加入。
新版本引入 SQLite 群组实体后，**默认要求群组必须已创建**才能加入
（`/swarm/presence`、`/swarm/register` 会返回 `403 group not registered`）。

### 服务器会自动做什么

启动时执行两步（日志中可观察）：

1. **导入白名单**：`config.json` 的 `swarm_group_keys` 中的每个名字都会写入群组库。
   已存在的群组跳过，**不覆盖**既有管理密码。

   ```
   迁移：群组 "app-release" 已从 swarm_group_keys 导入群组库
        （该群组尚无管理员密码，如需管理请在管理台重置）
   ```

2. **准入安全网**：若同时满足「强制准入开启」「白名单为空」「群组库为空」，
   自动降级为不强制并打印警告：

   ```
   警告：已启用 enforce_group_exist，但群组库为空且未配置 swarm_group_keys。
   警告：这会导致所有客户端无法加入任何群组，因此本次运行自动降级为不强制。
   ```

   这正是"从旧版本升级、从未用过群组管理台"的形态，降级避免线上立刻中断。

### 推荐迁移步骤

```bash
# 1. 升级前备份（群组库在 config.json 同目录，或用 group_db 指定）
cp groups.db groups.db.bak 2>/dev/null || true

# 2. 升级并启动，观察日志确认迁移结果
./p2pserver

# 3. 在管理台「群组」页确认列表
#    迁移来的群组备注为「（由 config.json 的 swarm_group_keys 自动迁移）」

# 4. 为需要管理的群组重置一个管理员密码（管理台 → 群组 → 重置）
#    迁移导入的群组没有管理员密码，无法登录群组后台

# 5. 确认无误后，可以从 config.json 移除 swarm_group_keys
#    （保留也无妨：白名单命中的群组始终放行，作为兜底）
```

### 如果希望保持旧行为

```json
{ "enforce_group_exist": false }
```

此时任意群组名都可加入，群组后台仍可使用，但没有准入控制。

### 客户端侧

`DownloadFile` / `ShareFile` 会在动手前调用 `EnsureGroup` 询问服务器
（`/api/group/exists`）。群组不存在时立即返回
`ErrGroupNotRegistered`，不必等整包 SHA-256 算完才被服务端拒绝。

网络故障、5xx、旧版服务器无此端点时**放行**——前置检查是尽力而为，
最终判定始终在服务端。

---

## TLS 启用

若此前只配置了 `tls_cert` 或 `tls_key` 之一，新版本会**拒绝启动**（此前会静默
按明文 HTTP 运行，而文档声称已加密）。

```json
{ "tls_cert": "/path/cert.pem", "tls_key": "/path/key.pem" }
```

两者都填 → HTTPS；两者都空 → HTTP；**只填一项 → 启动报错**。

注意：TLS 同时作用于管理台与 tracker（`startWeb` 与 `startTrackerOnly` 都走
`serveHTTP`）。启用后客户端的 `TrackerURL` 需要改成 `https://`。

---

## 管理会话不再放进程内

旧版本的登录 token 存在包级 `map` 里，重启即失效，且只有一个作用域（超级管理员）。

新版本：

- 会话持久化在 SQLite 的 `admin_tokens` 表，只存 SHA-256；
- 分 `system` 与 `group:<name>` 两种作用域，互不越权；
- 重启仍会清空（`RevokeAll`），语义与旧版一致。

**升级影响**：升级后所有已登录的管理台会话失效，需要重新登录。这是预期行为。

---

## 新增配置字段

| 字段 | 默认 | 说明 |
|---|---|---|
| `group_db` | 空（= config.json 同目录 `groups.db`） | 群组库路径 |
| `enforce_group_exist` | `true` | 群组必须已创建才能加入 |
| `group_create_key` | 空（= 开放创建） | 创建群组所需密钥 |
| `tls_cert` / `tls_key` | 空（= HTTP） | 二者需同时配置 |

`config.example.json` 已同步。

---

## 回滚

群组库是新增文件，删除它即可回到"无群组实体"状态——但需同时把
`enforce_group_exist` 设为 `false`，否则准入会因空库而依赖安全网降级
（能启动，但每次重启都会打印警告）。

完整回滚：

```bash
rm groups.db groups.db-wal groups.db-shm
# config.json 中设 "enforce_group_exist": false
```
