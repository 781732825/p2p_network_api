#!/usr/bin/env python3
"""Statically compare public DLL wrappers with the maintained C header."""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path


NAME_RE = re.compile(r"\bp2p_[A-Za-z0-9_]+\s*\(")
WRAPPER_RE = re.compile(r"\bP2PEX\s+[^;\n]*?\b(p2p_[A-Za-z0-9_]+)\s*\(")
IMPL_RE = re.compile(r"\bp2p_[A-Za-z0-9_]+_impl\b")


def strip_c_comments(text: str) -> str:
    text = re.sub(r"/\*.*?\*/", "", text, flags=re.DOTALL)
    return re.sub(r"//[^\n]*", "", text)


def public_names(header: str) -> set[str]:
    names = set()
    for match in NAME_RE.finditer(strip_c_comments(header)):
        name = match.group(0).split("(", 1)[0].strip()
        if name.endswith("_impl"):
            continue
        names.add(name)
    return names


def wrapper_names(source: str) -> set[str]:
    return {match.group(1) for match in WRAPPER_RE.finditer(strip_c_comments(source))}


def format_names(names: set[str]) -> str:
    return ", ".join(sorted(names)) or "(none)"


# ---------------------------------------------------------------- PE 结构

# 症状：cgo 不加 -s -w 时，DWARF 调试段的 VirtualAddress 会被算到远超
# SizeOfImage 的范围（实测 0x56640000 vs SizeOfImage 0x279000）。
# 后果是 Windows 用 ERROR_BAD_EXE_FORMAT(193) 拒绝 LoadLibrary——
# 导出表、导入表、文件长度全都正常，静态检查看不出任何问题，
# 但任何宿主都加载不了这个 DLL。这个检查专门盯这个陷阱。

def pe_section_va_errors(path: Path) -> list[str]:
    """检查 PE 里是否有 section 的 VA 落在 SizeOfImage 之外。"""
    try:
        data = path.read_bytes()
    except OSError as exc:
        return [f"无法读取 {path}: {exc}"]
    if len(data) < 0x40 or data[:2] != b"MZ":
        return []  # 非 PE（.so/.dylib/.h 等），跳过
    import struct

    e_lfanew = struct.unpack_from("<I", data, 0x3C)[0]
    if data[e_lfanew : e_lfanew + 4] != b"PE\x00\x00":
        return []
    fh = e_lfanew + 4
    nsec = struct.unpack_from("<H", data, fh + 2)[0]
    opt_size = struct.unpack_from("<H", data, fh + 16)[0]
    opt = fh + 20
    magic = struct.unpack_from("<H", data, opt)[0]
    if magic not in (0x10B, 0x20B):
        return []
    size_of_image = struct.unpack_from("<I", data, opt + 56)[0]
    sh = opt + opt_size
    errs = []
    for i in range(nsec):
        off = sh + i * 40
        if off + 40 > len(data):
            errs.append(f"section #{i} 头部越界")
            break
        name = data[off : off + 8].rstrip(b"\x00").decode("ascii", "replace")
        vsz, va, rawsz, _ = struct.unpack_from("<IIII", data, off + 8)
        if va >= size_of_image and (vsz or rawsz):
            errs.append(
                f"section {name!r} VA={va:#x} 超出 SizeOfImage={size_of_image:#x}"
            )
    return errs


def check_pe_files() -> int:
    """对 dist/ 下所有 DLL 做 PE 结构检查（没有产物时直接跳过）。"""
    root = Path(__file__).resolve().parent.parent
    dlls = sorted(root.glob("dist/*.dll"))
    if not dlls:
        return 0
    bad = 0
    for dll in dlls:
        errs = pe_section_va_errors(dll)
        if errs:
            bad += 1
            print(
                f"ABI check: {dll.name} 的 PE 结构非法，Windows 会拒绝加载",
                file=sys.stderr,
            )
            for e in errs:
                print(f"  {e}", file=sys.stderr)
            print(
                '  修复：c-shared 构建必须加 -ldflags "-s -w"（剥离 DWARF 调试段）',
                file=sys.stderr,
            )
    if not bad:
        print(f"ABI check: PE 结构 OK（{len(dlls)} 个 DLL）")
    return 1 if bad else 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path(__file__).resolve().parents[1])
    args = parser.parse_args()

    root = args.root.resolve()
    header_path = root / "cgo" / "p2p.h"
    wrapper_path = root / "cgo" / "exports_stdcall.c"
    try:
        header = header_path.read_text(encoding="utf-8")
        wrapper = wrapper_path.read_text(encoding="utf-8")
    except OSError as exc:
        print(f"ABI check: cannot read input: {exc}", file=sys.stderr)
        return 2

    public = public_names(header)
    wrappers = wrapper_names(wrapper)
    missing = wrappers - public
    extra = public - wrappers
    impl_names = set(IMPL_RE.findall(header))

    if missing or extra or impl_names:
        print("ABI check: FAILED", file=sys.stderr)
        if missing:
            print(f"  missing from public header: {format_names(missing)}", file=sys.stderr)
        if extra:
            print(f"  public header has no wrapper: {format_names(extra)}", file=sys.stderr)
        if impl_names:
            print(f"  internal *_impl name leaked into public header: {format_names(impl_names)}", file=sys.stderr)
        return 1

    print(f"ABI check: OK ({len(wrappers)} public p2p_* wrappers)")
    return check_pe_files()


if __name__ == "__main__":
    raise SystemExit(main())
