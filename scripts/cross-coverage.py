#!/usr/bin/env python3
"""跨包覆盖率：把多个测试入口的 profile 合并，回答"这个包真的被测到没有"。

为什么需要：`go test ./pkg/X/ -cover` 只统计**由 X 自己的测试**触发的代码。
但 p2p 的分层是"上层测下层"：

  pkg/server   的包内测试覆盖 61.5%
  pkg/api e2e  跨包运行时，pkg/server 覆盖 47.4%
  两者合并后才是真实覆盖

只看包内数字会产生两种误判：

  - `groupstore.List/SetDisabled` 包内 0%，但管理台 e2e 全走它们 —— 实际 76%
  - `apiDevices`/`apiEvents` 等 HTTP handler 包内 0%，全部由 api e2e 覆盖

所以这个脚本给出**合并后**的数字，并在文档里说明两套数字各自的用途。
"""
import json
import os
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

# 目标包 → 会触发它的事件入口包
CROSS = {
    "pkg/server": ["pkg/server", "pkg/api"],
    "pkg/groupstore": ["pkg/groupstore", "pkg/server"],
    "pkg/signaling": ["pkg/signaling", "pkg/api"],
    "pkg/session": ["pkg/session", "pkg/api"],
    "pkg/swarm": ["pkg/swarm", "pkg/api"],
}


def profile_for(entry, target):
    out = os.path.join(ROOT, ".cov-%s.out" % entry.replace("/", "-"))
    subprocess.run(
        ["go", "test", "./%s/" % entry, "-coverpkg=./%s/" % target,
         "-coverprofile=" + out, "-count=1", "-timeout", "400s"],
        cwd=ROOT, capture_output=True)
    if not os.path.exists(out):
        return None
    return out


def merge(paths, dst):
    lines = set()
    for p in paths:
        with open(p, encoding="utf-8") as f:
            for line in f:
                if line.startswith("mode:"):
                    continue
                lines.add(line.rstrip("\n"))
    with open(dst, "w", encoding="utf-8", newline="\n") as f:
        f.write("mode: set\n" + "\n".join(sorted(lines)) + "\n")


def main():
    only = sys.argv[1] if len(sys.argv) > 1 else None
    rows = []
    for target, entries in CROSS.items():
        if only and only not in target:
            continue
        paths = []
        for e in entries:
            p = profile_for(e, target)
            if p:
                paths.append(p)
        if not paths:
            continue
        merged = os.path.join(ROOT, ".cov-merged.out")
        merge(paths, merged)
        r = subprocess.run(["go", "tool", "cover", "-func=" + merged],
                           cwd=ROOT, capture_output=True, text=True)
        total = ""
        for line in r.stdout.splitlines():
            if line.startswith("total:"):
                total = line.split()[-1]
        # 包内单独跑一次做对照
        solo = subprocess.run(
            ["go", "test", "./%s/" % target, "-cover", "-count=1", "-timeout", "400s"],
            cwd=ROOT, capture_output=True, text=True)
        solo_pct = ""
        for line in solo.stdout.splitlines():
            if "coverage:" in line:
                solo_pct = line.split("coverage:")[1].split("%")[0].strip()
        rows.append((target, solo_pct, total, "+".join(entries)))
        for p in paths:
            try:
                os.remove(p)
            except OSError:
                pass
        try:
            os.remove(merged)
        except OSError:
            pass

    print("%-18s %10s %10s   %s" % ("包", "包内", "跨包合并", "入口"))
    for t, a, b, e in rows:
        print("%-18s %9s%% %9s%%   %s" % (t, a, b.rstrip("%"), e))


if __name__ == "__main__":
    main()
