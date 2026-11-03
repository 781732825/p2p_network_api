#!/usr/bin/env python3
"""示例与 C ABI 的一致性检查。

两类问题它专门盯：

1. **示例用了不存在的导出**。改一个导出名/签名后，`examples/` 与
   `易语言示例/` 会静默失效——没有任何测试会失败，直到用户来报错。
   docs/08 早写了"改导出要同步示例"，但那只是告诫，没有校验。

2. **导出没有任何示例**。新加的导出如果连一个示例都没有，等于没有
   对外文档化的用法；用户只能读头文件猜。

能做的检查受限于本机工具链：
  - `.go`   → `go vet`（总是可做）
  - `.c`    → `gcc -fsyntax-only`（有 gcc 时）
  - `.py`   → `py_compile` + 符号名比对（总是可做）
  - `.cs` / `.java` → 只做符号名比对（编译需要 .NET / JDK，CI 里通常没有）

退出码 0 = 通过；1 = 有问题。
"""

from __future__ import annotations

import io
import py_compile
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

# Windows 控制台默认 GBK，输出 ✓/✗ 会抛 UnicodeEncodeError。
# 与 check-docs.py 保持一致：显式 UTF-8 输出，errors=replace 兜底。
if hasattr(sys.stdout, "reconfigure"):
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")
    sys.stderr.reconfigure(encoding="utf-8", errors="replace")

ROOT = Path(__file__).resolve().parent.parent
HEADER = ROOT / "cgo" / "p2p.h"
EXAMPLES = ROOT / "examples"
EY = ROOT / "易语言示例"

# 示例里合法出现、但不是导出函数的符号（结构体/类型/宏）
NON_FUNC_SYMBOLS = {
    "p2p_event",
}

SOURCE_SUFFIXES = {".c", ".cpp", ".cs", ".java", ".py", ".go"}


def strip_comments(text: str) -> str:
    text = re.sub(r"/\*.*?\*/", "", text, flags=re.S)
    text = re.sub(r"//[^\n]*", "", text)
    return text


def load_exports() -> list[str]:
    if not HEADER.exists():
        sys.exit(f"找不到 {HEADER}")
    body = strip_comments(HEADER.read_text(encoding="utf-8"))
    names = re.findall(r"\b(p2p_[A-Za-z0-9_]+)\s*\(", body)
    out = []
    for n in names:
        if n.endswith("_impl") or n in NON_FUNC_SYMBOLS:
            continue
        if n not in out:
            out.append(n)
    return out


def iter_example_files() -> list[Path]:
    files = []
    for base in (EXAMPLES, EY):
        if not base.is_dir():
            continue
        for p in base.rglob("*"):
            if p.is_file() and p.suffix.lower() in SOURCE_SUFFIXES:
                # 跳过 __pycache__ 与已生成的产物
                if "__pycache__" in p.parts:
                    continue
                files.append(p)
    return files


def referenced_symbols(text: str) -> set[str]:
    return set(re.findall(r"\b(p2p_[A-Za-z0-9_]+)", text))


def check_symbols(exports: list[str], files: list[Path]) -> tuple[list[str], set[str]]:
    problems = []
    export_set = set(exports)
    used: set[str] = set()

    for f in files:
        try:
            text = f.read_text(encoding="utf-8", errors="replace")
        except OSError as exc:
            problems.append(f"{f}: 无法读取 ({exc})")
            continue
        refs = referenced_symbols(text) - NON_FUNC_SYMBOLS
        used |= refs
        stale = sorted(refs - export_set)
        if stale:
            rel = f.relative_to(ROOT)
            problems.append(f"{rel}: 引用了不存在的导出 {', '.join(stale)}")

    return problems, used


def check_py_syntax(files: list[Path]) -> list[str]:
    problems = []
    for f in files:
        if f.suffix.lower() != ".py":
            continue
        try:
            py_compile.compile(str(f), cfile=tempfile.mktemp(suffix=".pyc"),
                               doraise=True, quiet=2)
        except py_compile.PyCompileError as exc:
            problems.append(f"{f.relative_to(ROOT)}: 语法错误 {exc.msg}")
    return problems


def check_go(files: list[Path]) -> list[str]:
    gos = [f for f in files if f.suffix.lower() == ".go"]
    if not gos:
        return []
    if not shutil.which("go"):
        print("  （跳过 Go 示例编译：找不到 go）", file=sys.stderr)
        return []
    # examples/go 在 module 内，可直接 vet/compile
    problems = []
    for f in gos:
        r = subprocess.run(["go", "vet", str(f.relative_to(ROOT))],
                           cwd=ROOT, capture_output=True, text=True)
        if r.returncode != 0:
            msg = (r.stderr or r.stdout).strip().splitlines()
            problems.append(f"{f.relative_to(ROOT)}: go vet 失败: "
                            + (msg[0] if msg else "unknown"))
    return problems


def check_c(files: list[Path]) -> list[str]:
    cs = [f for f in files if f.suffix.lower() in (".c", ".cpp")]
    if not cs:
        return []
    cc = shutil.which("gcc") or shutil.which("cc") or shutil.which("clang")
    if not cc:
        print("  （跳过 C/C++ 示例语法检查：找不到编译器）", file=sys.stderr)
        return []
    problems = []
    for f in cs:
        r = subprocess.run(
            [cc, "-fsyntax-only", "-I", str(HEADER.parent), str(f)],
            capture_output=True, text=True,
        )
        if r.returncode != 0:
            first = (r.stderr or "").strip().splitlines()
            first = [ln for ln in first if "error:" in ln] or first
            problems.append(f"{f.relative_to(ROOT)}: 编译失败: "
                            + (first[0].strip() if first else "unknown"))
    return problems


def main() -> int:
    exports = load_exports()
    files = iter_example_files()
    if not files:
        sys.exit("没有找到任何示例源文件")

    problems, used = check_symbols(exports, files)
    problems += check_py_syntax(files)
    problems += check_go(files)
    problems += check_c(files)

    # 反向：哪些导出没有任何示例
    never_exampled = [e for e in exports if e not in used]
    if never_exampled:
        problems.append(
            "以下导出没有任何示例引用（用户只能读头文件猜用法）: "
            + ", ".join(never_exampled)
        )

    print(f"[示例] {len(files)} 个源文件；导出 {len(exports)} 个，"
          f"示例覆盖 {len([e for e in exports if e in used])} 个")

    if problems:
        print("✗ 示例检查失败：", file=sys.stderr)
        for p in problems:
            print(f"  - {p}", file=sys.stderr)
        return 1
    print("✓ 示例与头文件一致")
    return 0


if __name__ == "__main__":
    sys.exit(main())
