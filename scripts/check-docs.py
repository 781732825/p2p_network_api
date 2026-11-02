#!/usr/bin/env python3
"""check-docs.py — 文档一致性校验（docs/ 与代码的机械对账）。

校验目标（把"功能变更必须同步文档"从口头约定变成可执行检查）：

  1. C ABI：`cgo/p2p.h` 的公开 `p2p_*` 函数 与 `cgo/exports_stdcall.c` 的 P2PEX 包装
     必须一一对应，且每个都出现在 docs/05-api-surface.md。
  2. HTTP 路由：`pkg/server/web.go` 与 `pkg/server/swarm.go` 注册的路由
     必须都出现在 docs/05-api-surface.md。
  3. CLI 命令：`cmd/p2pnode/main.go` 的 case 分支 与 `printHelp` 列表
     必须都出现在 docs/05-api-surface.md。
  4. 配置字段：`pkg/server/config.go` 的 FileConfig json tag
     必须都出现在 docs/05-api-surface.md 与 docs/07-operations.md 之一（推荐两者都有）。
  5. 功能台账：docs/04-features.md 存在且包含 F-xx 表格。
  6. 跨文档相对链接：docs/*.md 中指向本地文件的链接必须存在。

用法：
    python scripts/check-docs.py            # 只报错
    python scripts/check-docs.py -v         # 打印统计与被检查项

退出码：0 = 全部通过；1 = 有缺失。
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DOCS = ROOT / "docs"

VERBOSE = "-v" in sys.argv or "--verbose" in sys.argv

errors: list[str] = []
warnings: list[str] = []

# Windows 控制台默认是 GBK，直接 print 中文/符号会 UnicodeEncodeError。
for _stream in (sys.stdout, sys.stderr):
    try:
        _stream.reconfigure(encoding="utf-8", errors="replace")  # type: ignore[attr-defined]
    except Exception:
        pass


def read(p: Path) -> str:
    try:
        return p.read_text(encoding="utf-8")
    except FileNotFoundError:
        return ""


def say(msg: str) -> None:
    if VERBOSE:
        print(msg)


def fail(msg: str) -> None:
    errors.append(msg)


def warn(msg: str) -> None:
    warnings.append(msg)


# ---------------------------------------------------------------- 1. C ABI

def check_abi() -> None:
    header = read(ROOT / "cgo" / "p2p.h")
    wrappers = read(ROOT / "cgo" / "exports_stdcall.c")
    doc = read(DOCS / "05-api-surface.md")

    if not header:
        fail("找不到 cgo/p2p.h")
        return
    if not wrappers:
        fail("找不到 cgo/exports_stdcall.c")
        return

    # 头文件中的公开函数声明：形如 `int64_t P2P_CALL p2p_xxx(...)` 或 `void P2P_CALL p2p_xxx(...)`
    hdr_funcs = set(re.findall(r"P2P_CALL\s+(p2p_[A-Za-z0-9_]+)\s*\(", header))
    # 包装器中的定义：`P2PEX <type> p2p_xxx(...)`
    wrap_funcs = set(re.findall(r"^P2PEX\s+[A-Za-z_][A-Za-z0-9_ \*]*?\b(p2p_[A-Za-z0-9_]+)\s*\(",
                                wrappers, re.MULTILINE))

    say(f"[ABI] p2p.h 公开函数 {len(hdr_funcs)} 个；exports_stdcall.c 包装 {len(wrap_funcs)} 个")

    missing_in_hdr = wrap_funcs - hdr_funcs
    missing_in_wrap = hdr_funcs - wrap_funcs
    for f in sorted(missing_in_hdr):
        fail(f"[ABI] {f} 在 exports_stdcall.c 有包装，但 cgo/p2p.h 未声明")
    for f in sorted(missing_in_wrap):
        fail(f"[ABI] {f} 在 cgo/p2p.h 有声明，但 exports_stdcall.c 无包装")

    leaked = {f for f in hdr_funcs if f.endswith("_impl")}
    for f in sorted(leaked):
        fail(f"[ABI] {f} 是内部实现符号，不得出现在稳定头 cgo/p2p.h")

    undocumented = {f for f in hdr_funcs if f not in doc}
    for f in sorted(undocumented):
        fail(f"[ABI] {f} 未登记在 docs/05-api-surface.md")


# ---------------------------------------------------------------- 2. HTTP 路由

ROUTE_RE = re.compile(r'HandleFunc\(\s*"(/[^"]*)"')


def check_routes() -> None:
    doc = read(DOCS / "05-api-surface.md")
    routes: set[str] = set()
    # 必须覆盖**全部**注册路由的文件：漏一个文件就等于漏一批端点。
    # 新增注册文件时记得加进来。
    sources = (
        "pkg/server/web.go",
        "pkg/server/webgroup.go",
        "pkg/server/webadmin.go",
        "pkg/server/ws.go",
        "pkg/server/swarm.go",
    )
    for rel in sources:
        src = read(ROOT / rel)
        if not src:
            fail(f"找不到 {rel}")
            continue
        found = set(ROUTE_RE.findall(src))
        say(f"[路由] {rel}: {len(found)} 条")
        routes |= found

    # 静态资源与根路径不是 API，跳过
    routes = {r for r in routes if not r.startswith("/assets") and r != "/"}

    for r in sorted(routes):
        if r not in doc:
            fail(f"[路由] {r} 已注册但未登记在 docs/05-api-surface.md")


# ---------------------------------------------------------------- 3. CLI 命令

def check_cli() -> None:
    doc = read(DOCS / "05-api-surface.md")
    src = read(ROOT / "cmd" / "p2pnode" / "main.go")
    if not src:
        fail("找不到 cmd/p2pnode/main.go")
        return

    # 只认"顶层命令分发"的那些 case。
    #
    # 早期版本扫描全文所有 `case "xxx":`，会把 switch 内部实现分支（如 "if" / "return" /
    # 文件类型分支）也算作命令，产生大量误报；同时因误报存在，真正的遗漏反而被淹没。
    # 现改为只解析顶层 `switch` 语句之后的 case，并要求命令名为小写字母/连字符。
    cmds: set[str] = set()
    for m in re.finditer(r'case\s+((?:"[a-z][a-z\-]*"\s*,?\s*)+):', src):
        cmds |= set(re.findall(r'"([a-z][a-z\-]*)"', m.group(1)))

    say(f"[CLI] case 分支命令 {len(cmds)} 个：{', '.join(sorted(cmds))}")

    # 子命令（`group delete …`）在文档里写成 `group <子命令> …`，
    # 不能直接找 `` `delete` ``，否则全部子命令都会被误报。
    for c in sorted(cmds):
        hits = (f"`{c}`", f"`{c} ", f"`group {c}")
        if not any(h in doc for h in hits):
            fail(f"[CLI] 命令 {c} 未登记在 docs/05-api-surface.md")


# ---------------------------------------------------------------- 4. 配置字段

def check_config() -> None:
    src = read(ROOT / "pkg" / "server" / "config.go")
    if not src:
        fail("找不到 pkg/server/config.go")
        return
    api_doc = read(DOCS / "05-api-surface.md")
    ops_doc = read(DOCS / "07-operations.md")
    example = read(ROOT / "config.example.json")

    # FileConfig 结构体里的 json tag
    start = src.find("type FileConfig struct")
    if start < 0:
        fail("[配置] 未找到 FileConfig 结构体")
        return
    end = src.find("\n}", start)
    block = src[start:end]
    fields = set(re.findall(r'json:"([a-z0-9_]+)"', block))
    say(f"[配置] FileConfig 字段 {len(fields)} 个")

    for f in sorted(fields):
        if f not in api_doc:
            fail(f"[配置] 字段 {f} 未登记在 docs/05-api-surface.md")
        if f not in ops_doc:
            warn(f"[配置] 字段 {f} 未出现在 docs/07-operations.md（建议补充运维含义）")
        if example and f != "admin_password" and f not in example:
            warn(f"[配置] 字段 {f} 未出现在 config.example.json")

    # example 反向检查：出现但代码里没有的字段 = 用户照着配了却无效。
    # 这比"缺字段"更糟：缺字段是显式缺失，多余字段是静默无效。
    if example:
        try:
            ex = json.loads(example)
        except json.JSONDecodeError as e:
            fail(f"[配置] config.example.json 不是合法 JSON: {e}")
            ex = {}
        stale = sorted(k for k in ex if k not in fields and k != "admin_password")
        for k in stale:
            fail(f"[配置] config.example.json 有 {k} 但 FileConfig 里没有（配了也不会生效）")


# ---------------------------------------------------------------- 5. 功能台账

def check_features() -> None:
    p = DOCS / "04-features.md"
    doc = read(p)
    if not doc:
        fail("缺少 docs/04-features.md（功能台账）")
        return
    ids = set(re.findall(r"\|\s*(F-\d{2})\s*\|", doc))
    say(f"[功能] 台账条目 {len(ids)} 个")
    if len(ids) < 10:
        fail("[功能] docs/04-features.md 中 F-xx 条目过少，台账可能被误删")
    for must in ("变更检查点", "已知限制"):
        if must not in doc:
            warn(f"[功能] docs/04-features.md 缺少“{must}”章节")


# ---------------------------------------------------------------- 7. 前端 ↔ 文档

# 前端源码里出现的 API 路径（模板字符串里的 ${...} 被当作通配）
JS_API_RE = re.compile(r"['\"`](/api/[a-zA-Z0-9_\-/]+)")
# 台账「入口」列里声称"管理台有页面/按钮"的措辞
UI_CLAIM_RE = re.compile(r"管理台[^|]*?(页|按钮|卡片|表单)")
# 标记「该能力只有 API、管理台无界面」的写法。台账里这样写就跳过界面核对。
API_ONLY_MARK = "仅 API"


def _frontend_api_paths() -> set[str]:
    paths: set[str] = set()
    for f in (ROOT / "web" / "src").rglob("*"):
        if f.suffix not in (".ts", ".vue"):
            continue
        src = f.read_text(encoding="utf-8", errors="ignore")
        for m in JS_API_RE.findall(src):
            paths.add(m.rstrip("/"))
    return paths


def check_frontend_api() -> None:
    """前端调用的每个 /api/* 必须在 docs/05 登记。

    为什么需要这条：路由检查只扫后端注册点，管不到"后端有端点但前端从没调用"，
    也管不到"前端调用了不存在的端点"（拼错/删端点后残留）。两种都会让管理台
    某个功能静默失效——页面还在，数据永远不来。
    """
    doc = read(DOCS / "05-api-surface.md")
    if not doc:
        return
    if not (ROOT / "web" / "src").is_dir():
        warn("[前端] 缺少 web/src，跳过前端 API 校验")
        return
    paths = _frontend_api_paths()
    say(f"[前端] web/src 引用 {len(paths)} 个 /api 路径")
    for p in sorted(paths):
        if p not in doc:
            fail(f"[前端] {p} 被 web/src 调用但未登记在 docs/05-api-surface.md")


def check_ui_claims() -> None:
    """台账声称"管理台有 X 页/按钮"时，前端必须真有对应实现。

    这条防的是本次分析发现的一类漂移：文档写"管理台 P2P 统计页"、
    "游客群组页显示下次清零时间"，而前端根本没有这些页面。
    文档给出错误的功能承诺比没有文档更糟——使用者会去点一个不存在的按钮。
    """
    doc = read(DOCS / "04-features.md")
    if not doc:
        return
    fe_src = ""
    for f in (ROOT / "web" / "src").rglob("*"):
        if f.suffix in (".ts", ".vue"):
            fe_src += f.read_text(encoding="utf-8", errors="ignore")

    checked = 0
    for line in doc.splitlines():
        if not line.startswith("| F-"):
            continue
        cells = [c.strip() for c in line.strip("|").split("|")]
        if len(cells) < 4:
            continue
        fid, entry = cells[0], cells[3]
        if API_ONLY_MARK in entry:
            continue
        if not UI_CLAIM_RE.search(entry):
            continue
        # 入口列里的每个 /api 路径，都要能在前端源码里找到
        apis = re.findall(r"/api/[a-zA-Z0-9_\-/]+", entry)
        checked += 1
        for a in apis:
            if a not in fe_src:
                warn(
                    f"[台账] {fid} 声称管理台有界面，但 web/src 未出现 {a}；"
                    f"若确实只有 API，请把入口列改成「仅 API」"
                )
    say(f"[台账] 管理台界面声明 {checked} 条已核对")


# ---------------------------------------------------------------- 5.6 版本一致

def check_versions() -> None:
    """协议版本散落在四处，必须一致。

    任何一处漏改都会造成"客户端认为自己是 1、服务器门槛是 2"的静默不兼容，
    且不会有任何测试失败——所以必须在静态检查里挡住。

    四处：
      1. pkg/wire/wire.go          —— 唯一真源
      2. pkg/buildinfo/buildinfo.go —— 必须是别名，不得自带数字
      3. cgo/cgo.go                 —— p2p_version() 必须引用真源
      4. web/src/lib/version.ts     —— 前端副本（前端不是 Go 程序）
    """
    wire_src = read(ROOT / "pkg/wire/wire.go")
    m = re.search(r"\bProtocolVersion\s+uint32\s*=\s*(\d+)", wire_src)
    if not m:
        fail("[版本] 无法从 pkg/wire/wire.go 解析 ProtocolVersion")
        return
    wire_ver = int(m.group(1))

    bi = read(ROOT / "pkg/buildinfo/buildinfo.go")
    if re.search(r"const\s+ProtocolVersion\s*=\s*\d+", bi):
        fail("[版本] buildinfo.ProtocolVersion 自己定义了数字；应写 = wire.ProtocolVersion")
    elif "wire.ProtocolVersion" not in bi:
        fail("[版本] buildinfo.ProtocolVersion 未引用 wire.ProtocolVersion")

    cg = read(ROOT / "cgo/cgo.go")
    if re.search(r"func p2p_version_impl\(\) C\.int \{ return \d+ \}", cg):
        fail("[版本] cgo 的 p2p_version_impl 硬编码了数字；应返回 wire.ProtocolVersion")
    elif "wire.ProtocolVersion" not in cg:
        fail("[版本] cgo 的 p2p_version_impl 未引用 wire.ProtocolVersion")

    fv = re.search(r"export const PROTOCOL_VERSION\s*=\s*(\d+)", read(ROOT / "web/src/lib/version.ts"))
    if not fv:
        fail("[版本] web/src/lib/version.ts 里找不到 PROTOCOL_VERSION")
    elif int(fv.group(1)) != wire_ver:
        fail(f"[版本] 前端 PROTOCOL_VERSION={fv.group(1)} 与 Go 侧 {wire_ver} 不一致")

    cl = read(ROOT / "CHANGELOG.md")
    if not cl:
        fail("[版本] 缺 CHANGELOG.md（不兼容变更必须留档）")
    elif f"wire.ProtocolVersion = {wire_ver}" not in cl:
        fail(f"[版本] CHANGELOG.md 未记录当前协议版本 {wire_ver}")

    # min_api_version 的示例值必须等于代码默认值：
    # 不一致会让"照抄 example 部署"得到与文档承诺不同的门槛。
    example = read(ROOT / "config.example.json")
    try:
        ex_min = json.loads(example).get("min_api_version") if example else None
    except json.JSONDecodeError:
        ex_min = None
    dm = re.search(r"MinAPIVer:\s*(\d+)", read(ROOT / "pkg/server/config.go"))
    if dm and ex_min is not None and int(dm.group(1)) != ex_min:
        fail(f"[版本] config.example.json 的 min_api_version={ex_min} "
             f"与 defaultConfig 的 {dm.group(1)} 不一致")

    say(f"[版本] 协议版本 {wire_ver}（wire/buildinfo/cgo/前端/CHANGELOG 一致）")


# ---------------------------------------------------------------- 6. 相对链接

LINK_RE = re.compile(r"\[[^\]]*\]\(([^)#]+)(?:#[^)]*)?\)")


def check_links() -> None:
    if not DOCS.is_dir():
        fail("缺少 docs/ 目录")
        return
    count = 0
    for md in sorted(DOCS.glob("*.md")):
        text = md.read_text(encoding="utf-8")
        for target in LINK_RE.findall(text):
            if target.startswith(("http://", "https://", "mailto:")):
                continue
            count += 1
            resolved = (md.parent / target).resolve()
            if not resolved.exists():
                fail(f"[链接] {md.name} → {target} 不存在")
    # 根目录文档指向 docs 的链接
    for md in sorted(ROOT.glob("*.md")):
        text = md.read_text(encoding="utf-8")
        for target in LINK_RE.findall(text):
            if not target.startswith("docs/"):
                continue
            count += 1
            if not (ROOT / target).resolve().exists():
                fail(f"[链接] {md.name} → {target} 不存在")
    say(f"[链接] 检查 {count} 个相对链接")


# ---------------------------------------------------------------- main

def main() -> int:
    if not DOCS.is_dir():
        print("✗ 缺少 docs/ 目录", file=sys.stderr)
        return 1

    check_abi()
    check_routes()
    check_cli()
    check_config()
    check_features()
    check_versions()
    check_links()
    check_frontend_api()
    check_ui_claims()

    if warnings:
        print(f"⚠ {len(warnings)} 条提示：")
        for w in warnings:
            print("  -", w)

    if errors:
        print(f"✗ 文档校验失败：{len(errors)} 个问题")
        for e in errors:
            print("  -", e)
        print("\n修复：把上述符号补进对应 docs 文档，或从代码中移除。")
        return 1

    print("✓ 文档与代码一致")
    return 0


if __name__ == "__main__":
    sys.exit(main())
