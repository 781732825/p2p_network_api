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
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
