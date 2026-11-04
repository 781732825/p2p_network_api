#!/usr/bin/env python3
"""示例与 C ABI 的一致性检查。

两类问题它专门盯：

1. **示例用了不存在的导出**。改一个导出名/签名后，`examples/` 与
   `易语言示例/` 会静默失效——没有任何测试会失败，直到用户来报错。
   docs/08 早写了"改导出要同步示例"，但那只是告诫，没有校验。

2. **导出没有任何示例**（全局）。新加的导出如果连一个示例都没有，等于没有
   对外文档化的用法；用户只能读头文件猜。

3. **某个语言的示例覆盖率不足**（逐文件，见 MIN_COVERAGE）。
   这条是必需的：只做第 2 条时，`python/dll_demo.py` 一个文件就覆盖了
   31 个导出，汇总看是 33/33，而 C++/Java/C# 各缺 9~15 个——校验器仍然报
   "通过"。补 C 语言那一个示例时正是撞上了这个盲区。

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

# 示例里合法出现、但不是导出函数的符号（结构体 / 类型前缀 / 宏）
NON_FUNC_SYMBOLS = {
    "p2p_event",        # 结构体
    "p2p_cb_message",   # 回调 typedef（不是导出函数，是函数指针类型）
    "p2p_cb_state",
    "p2p_cb_progress",
    "p2p_cb_done",
}

# .txt 也在内：易语言示例的源码是文本形式（.DLL命令 声明集合），
# 不是 .e 工程文件。此前漏掉它导致 3 个导出长期无示例。
SOURCE_SUFFIXES = {".c", ".cpp", ".cs", ".java", ".py", ".go", ".txt"}

# 每个「主示例」至少覆盖多少比例导出。
#
# 为什么需要它：此前只检查"某个导出被**至少一个**示例用到"，而
# python/dll_demo.py 一个文件就覆盖 31 个导出，把其他语言的缺口全掩盖了——
# 汇总看是 33/33，实际 C++/Java/C# 各缺 9~15 个。补 C 语言那一个示例时
# 校验器仍然报"通过"，正是这个盲区。
#
# 下限按各文件的**定位**区分，不是一刀切：
#   - 主示例（c/cpp/java/csharp/python/dll_demo.py）是完整 API 导览
#   - linux/demo_linux.c 是"如何在 Linux 链接 .so"的最小示例，
#     README 明确写了"仅注册/上线/收事件；主动连接见 ../c/demo.c"
#   - go/demo.go 走 Go 原生库，不调 C ABI
MIN_COVERAGE = {
    "examples/c/demo.c": 1.0,
    "examples/cpp/demo.cpp": 1.0,
    "examples/java/Demo.java": 1.0,
    "examples/csharp/DllDemo.cs": 1.0,
    "examples/python/dll_demo.py": 0.9,
    "examples/linux/demo_linux.c": 0.2,   # 最小加载示例（当前 7/33 = 21%）
    "examples/python/callbacks_demo.py": 0.0,  # 只演示回调模式
    "examples/go/demo.go": 0.0,               # Go 原生 API，不涉及 C ABI
    # 易语言示例是文本形式的 .DLL命令 声明集合，给人抄的完整清单。
    # 此前被排除在覆盖率要求外（路径含空格/中文），结果 p2p_broadcast_message、
    # p2p_ensure_group、p2p_set_callbacks 三个导出长期缺失而无人发现。
    "易语言示例/易语言P2P示例源码.txt": 1.0,
}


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


def rel_key(p: Path) -> str:
    """把路径规范成 MIN_COVERAGE 里用的形式（正斜杠、相对仓库根）。"""
    try:
        rel = p.relative_to(ROOT)
    except ValueError:
        rel = p
    return str(rel).replace("\\", "/")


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
            problems.append(f"{rel_key(f)}: 引用了不存在的导出 {', '.join(stale)}")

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
            problems.append(f"{rel_key(f)}: 语法错误 {exc.msg}")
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
            problems.append(f"{rel_key(f)}: go vet 失败: "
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
            problems.append(f"{rel_key(f)}: 编译失败: "
                            + (first[0].strip() if first else "unknown"))
    return problems


def find_lib() -> Path | None:
    """找一个可用的 c-shared 产物做链接检查。"""
    dist = ROOT / "dist"
    if not dist.is_dir():
        return None
    # 顺序：先找 build-all.sh 的产物（带平台后缀），再找手工构建的短名。
    # 短名一定要列：docs/06 §2.2 让用户直接 `go build -o libp2p.so`，
    # 那种产物没有平台后缀，漏了会导致"明明有库却跳过链接检查"。
    for pat in ("p2p-windows-amd64.dll", "p2p.dll",
                "libp2p-linux-amd64.so", "libp2p.so",
                "libp2p-*.so", "libp2p.dylib", "libp2p-*.dylib"):
        hits = sorted(dist.glob(pat))
        if hits:
            return hits[0]
    return None


def check_link(files: list[Path]) -> list[str]:
    """真实编译 + 链接：比 -fsyntax-only 多抓链接期错误。

    为什么需要：语法检查看不到"符号名写错 / 调用约定不符 / 库缺失"。
    gcc -fsyntax-only 在有原型时也会放过隐式声明，只有真链接一次才暴露。

    没有 dist 产物就跳过，并说明原因（不静默跳过）。
    """
    lib = find_lib()
    if lib is None:
        print("  （跳过链接检查：dist/ 下没有 c-shared 产物）", file=sys.stderr)
        return []

    cc = shutil.which("gcc") or shutil.which("cc")
    cxx = shutil.which("g++") or shutil.which("clang++")
    problems = []
    tmp = Path(tempfile.mkdtemp(prefix="example-link-"))
    try:
        for f in files:
            suf = f.suffix.lower()
            if suf not in (".c", ".cpp"):
                continue
            cc_bin = cxx if suf == ".cpp" else cc
            if not cc_bin:
                continue
            out = tmp / (f.stem + (".exe" if sys.platform == "win32" else ""))
            cmd = [cc_bin, str(f), "-o", str(out),
                   "-I", str(HEADER.parent), "-L", str(lib.parent), "-lp2p"]
            if suf == ".cpp":
                cmd.insert(1, "-std=c++17")
            r = subprocess.run(cmd, capture_output=True, text=True)
            if r.returncode != 0:
                errs = [ln for ln in (r.stderr or "").splitlines()
                        if "error" in ln.lower()]
                problems.append(
                    f"{rel_key(f)}: 链接失败: "
                    + (errs[0].strip() if errs else "unknown"))
        if not problems:
            print(f"  （链接检查通过，库：{lib.name}）", file=sys.stderr)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
    return problems


def check_csharp_syntax(files: list[Path]) -> list[str]:
    """用系统自带 csc（.NET Framework 4.x，语言上限 C# 5）编译。

    为什么用最老的那个 csc：示例头注释承诺"Framework 4.x 也能编"。
    用新编译器检查等于没检查——4.0 的 csc 不支持插值字符串、表达式体成员、
    Marshal.PtrToStringUTF8。实测过一次：示例写着"4.x 均可"但实际用了
    C# 6 语法与 .NET 4.7.1 的 API，完全编不过。
    """
    cs = [f for f in files if f.suffix.lower() == ".cs"]
    if not cs:
        return []
    cands = [
        Path("C:/Windows/Microsoft.NET/Framework64/v4.0.30319/csc.exe"),
        Path("C:/Windows/Microsoft.NET/Framework/v4.0.30319/csc.exe"),
    ]
    csc = next((c for c in cands if c.exists()), None)
    if csc is None:
        if shutil.which("dotnet") or shutil.which("mcs"):
            print("  （C# 检查跳过：只有 dotnet/mono，不覆盖 Framework 4.x 语言版本）",
                  file=sys.stderr)
        else:
            print("  （C# 检查跳过：找不到 csc.exe）", file=sys.stderr)
        return []
    problems = []
    tmp = Path(tempfile.mkdtemp(prefix="example-cs-"))
    try:
        for f in cs:
            r = subprocess.run(
                [str(csc), "-nologo", "-target:exe",
                 "-out:" + str(tmp / "out.exe"), str(f)],
                capture_output=True, text=True)
            if r.returncode != 0:
                errs = [ln for ln in ((r.stdout or "") + (r.stderr or "")).splitlines()
                        if "error" in ln.lower()]
                problems.append(
                    f"{rel_key(f)}: C# 5 编译失败（示例承诺 Framework 4.x 可用）: "
                    + (errs[0].strip() if errs else "unknown"))
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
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
    problems += check_csharp_syntax(files)
    problems += check_link(files)

    # 反向（全局）：哪些导出没有任何示例
    never_exampled = [e for e in exports if e not in used]
    if never_exampled:
        problems.append(
            "以下导出没有任何示例引用（用户只能读头文件猜用法）: "
            + ", ".join(never_exampled)
        )

    # 反向（逐文件）：每个主示例自己的覆盖率必须达标。
    # 这一条才是真正能防"只改了一个语言"的检查。
    export_set = set(exports)
    per_file = {}
    for f in files:
        try:
            refs = referenced_symbols(f.read_text(encoding="utf-8", errors="replace"))
        except OSError:
            continue
        per_file[rel_key(f)] = (refs - NON_FUNC_SYMBOLS) & export_set

    for rel, minimum in MIN_COVERAGE.items():
        got = per_file.get(rel)
        if got is None:
            problems.append(f"{rel}: 在 MIN_COVERAGE 里登记了，但文件不存在")
            continue
        if minimum <= 0:
            continue
        ratio = len(got) / len(exports)
        if ratio + 1e-9 < minimum:
            missing = sorted(export_set - got)
            problems.append(
                f"{rel}: 覆盖 {len(got)}/{len(exports)} = {ratio:.0%}，"
                f"低于要求的 {minimum:.0%}；缺: {', '.join(missing)}"
            )

    print(f"[示例] {len(files)} 个源文件；导出 {len(exports)} 个，"
          f"至少被一个示例覆盖 {len([e for e in exports if e in used])} 个")
    for rel in MIN_COVERAGE:
        got = per_file.get(rel)
        if got is None or MIN_COVERAGE[rel] <= 0:
            continue
        print(f"       {rel:<34} {len(got):>2}/{len(exports)} ({len(got) / len(exports):.0%})")

    if problems:
        print("✗ 示例检查失败：", file=sys.stderr)
        for p in problems:
            print(f"  - {p}", file=sys.stderr)
        return 1
    print("✓ 示例与头文件一致")
    return 0


if __name__ == "__main__":
    sys.exit(main())
