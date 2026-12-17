#!/usr/bin/env python3
"""校验文档里 bash 代码块中的命令在当前平台是否可用。

为什么需要：四个既有校验器只查"符号/路由/配置字段是否存在"，
**没有一条检查文档里的命令能不能真的跑**。实测发现：

  docs/07 让运维跑 `sqlite3 groups.db 'SELECT version ...'`
  但目标环境（MSYS2 / 精简容器）常常没有 sqlite3 —— 故障现场直接卡住。

两类问题要分开处理：

  1. 命令在当前平台根本不存在  → 必须给跨平台替代或标注平台
  2. 命令存在但属于"可选工具"  → 文档要写明"没有 X 时怎么做"

标注约定（写在 bash 代码块的开头注释里，或紧邻的正文里）：

    # 仅 Linux / macOS
    # 仅 Windows
    # 需要 sqlite3（可选；替代方案见下）

本脚本只看命令名（第一个 token），不执行任何命令——执行文档里的命令
有副作用（改配置、重启服务），不适合放进 CI。
"""
import os
import re
import shutil
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

# 要检查的文档
DOCS = [
    "README.md",
    "docs/05-api-surface.md",
    "docs/06-build-test-release.md",
    "docs/07-operations.md",
    "docs/12-real-machine-verification.md",
]

# 不是"命令"的首 token：控制流、变量赋值、注释、路径
SKIP = {
    "", "#", "export", "cd", "echo", "if", "then", "else", "fi", "for", "do",
    "done", "while", "case", "esac", "set", "unset", "source", ".", "wait",
    "exit", "return", "local", "read", "printf", "true", "false", ":", "|",
    "&&", "||", ";", ">", ">>", "<", "2>&1", "2>/dev/null",
}

# 各平台的标记：文档里出现这些词就认为已标注
PLATFORM_TAGS = {
    "linux": ["仅 Linux", "仅Linux", "Linux only", "linux 专用"],
    "darwin": ["仅 macOS", "仅macOS", "macOS only", "mac 专用"],
    "windows": ["仅 Windows", "仅Windows", "Windows only", "PowerShell"],
}

# 允许缺失但必须在同一代码块/邻近正文里给出替代方案的工具
OPTIONAL_TOOLS = {
    "sqlite3": ["python3 -c", "python -c", "p2pnode", "替代", "不装"],
    "ss": ["替代", "仅 Linux"],
    "readelf": ["仅 Linux", "替代"],
    "ldd": ["仅 Linux", "替代"],
    "stdbuf": ["仅 Linux", "替代"],
    "objdump": ["仅", "替代"],
    "dlltool": ["仅 Windows", "MinGW"],
    "javac": ["Java", "可选", "跳过"],
    "apt-get": ["仅", "Debian", "Ubuntu"],
    "staticcheck": ["可选", "跳过", "安装"],
}

# 这些是项目自己的产物，只要仓库结构对就一定存在
PROJECT_BINS = {"p2pserver", "p2pnode", "bin/p2pserver.exe", "bin/p2pnode.exe",
                "./p2pserver", "./p2pnode.exe"}


# 代码块级跳过标记：写着这些词说明块内不是 shell 命令
# （README 的"交互命令行里"之后是 p2pnode 的子命令 connect/send/ack）
NOT_SHELL_MARKERS = [
    "p2pnode 的交互命令", "交互命令行里", "# 客户端交互", "# REPL",
    "以下是 p2pnode",
]


def blocks(text):
    """产出 (起始行号, 代码块内容, 代码块之前的 4 行正文)。"""
    lines = text.splitlines()
    in_bash = False
    start = 0
    buf = []
    for i, ln in enumerate(lines):
        if ln.strip().startswith("```bash"):
            in_bash, start, buf = True, i, []
            continue
        if in_bash and ln.strip() == "```":
            before = "\n".join(lines[max(0, start - 4):start])
            body = "\n".join(buf)
            in_bash = False
            # 块内或紧邻正文声明了"这不是 shell 命令"就整块跳过
            if not any(m in body or m in before for m in NOT_SHELL_MARKERS):
                yield start + 1, body, before
            continue
        if in_bash:
            buf.append(ln)


ENV_ASSIGN = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*=(\S*)\s+(.*)$")


def first_token(line):
    s = line.strip()
    if not s or s.startswith("#"):
        return ""
    # 剥掉所有前置环境变量赋值（CC=... GOOS=... GOARCH=386 cmd）
    for _ in range(8):
        m = ENV_ASSIGN.match(s)
        if not m:
            break
        s = m.group(2).strip()
    # 行尾反斜杠续行：只取本行的第一个命令
    if s.endswith("\\"):
        s = s[:-1].rstrip()
    # JSON / 结构化片段不是 shell 命令（docs 里贴 MCP 调用参数时会出现）
    if s.startswith("{") or s.startswith("[") or s.startswith('"'):
        return ""
    # 纯引号/括号残片不是命令
    if not re.search(r"[A-Za-z]", s):
        return ""
    # 交互式 REPL 的裸命令（connect / send / ack …）不是系统命令：
    # 只接受"有参数或以 ./ 开头或带扩展名"的形式
    toks = s.split()
    if (len(toks) == 1
            and not os.path.exists(os.path.join(ROOT, toks[0]))
            and not toks[0].endswith((".sh", ".py", ".exe"))):
        # 单 token 且仓库里没有同名文件 → 大概率是宿主程序内部命令
        return ""
    # 去掉行首的 $ / > 提示符
    s = re.sub(r"^[\$>]\s+", "", s)
    # 变量赋值（FOO=bar cmd）取等号后的命令
    m = re.match(r"^[A-Z_][A-Z0-9_]*=(\S*)\s+(.*)$", s)
    while m:
        s = m.group(2)
        m = re.match(r"^[A-Z_][A-Z0-9_]*=(\S*)\s+(.*)$", s)
    # 去掉管道后面的部分（只看管道前的第一个命令）
    s = s.split("|")[0].strip()
    tok = s.split()[0] if s.split() else ""
    # 去掉 $(...) 或 ${...} 包裹
    tok = re.sub(r"^[\$\(\)\{\}]+|[\$\(\)\{\}]+$", "", tok)
    return tok


def platform_ok(names, ctx):
    """当前平台是否满足文档给该命令标注的平台限定。"""
    if sys.platform == "win32":
        cur = "windows"
    elif sys.platform == "darwin":
        cur = "darwin"
    else:
        cur = "linux"
    # 只看这条命令所在的代码块与相邻正文是否标注了别的平台
    for plat, words in PLATFORM_TAGS.items():
        if plat == cur:
            continue
        if any(w in ctx for w in words):
            return True  # 已标注为别的平台专属，跳过
    return False


def main() -> int:
    problems = []
    checked = 0
    for rel in DOCS:
        path = os.path.join(ROOT, rel)
        if not os.path.exists(path):
            continue
        with open(path, encoding="utf-8") as f:
            text = f.read()
        for lineno, code, before in blocks(text):
            ctx = before + "\n" + code
            for line in code.splitlines():
                tok = first_token(line)
                if not tok or tok in SKIP or tok.startswith("-"):
                    continue
                # 路径形式（./x.sh、scripts/x.py、bin/x.exe）
                base = os.path.basename(tok)
                if tok in PROJECT_BINS or "/" in tok or tok.endswith((".sh", ".py", ".exe")):
                    continue
                checked += 1
                if shutil.which(base):
                    continue
                # 找不到该命令
                if platform_ok({base}, ctx):
                    continue
                alts = OPTIONAL_TOOLS.get(base)
                if alts and any(a in ctx for a in alts):
                    continue
                problems.append(f"{rel}:{lineno}: `{base}` 在当前平台不存在，"
                                f"文档未标注平台限定也未给替代方案")

    print(f"[文档命令] 检查 {len(DOCS)} 份文档、{checked} 条命令", file=sys.stderr)
    if problems:
        print("✗ 文档命令校验失败：", file=sys.stderr)
        for p in problems:
            print("  - " + p, file=sys.stderr)
        print("\n修复：给该代码块加平台标注（`# 仅 Linux` / `# 仅 Windows`），"
              "或补一行跨平台替代方案（如 Python 的 sqlite3 模块）。", file=sys.stderr)
        return 1
    print("✓ 文档命令在当前平台均可执行（或已标注平台/替代方案）", file=sys.stderr)
    return 0


if __name__ == "__main__":
    sys.exit(main())
