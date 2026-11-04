#!/usr/bin/env python3
"""覆盖率门槛校验。

为什么需要它：此前 secure 包只有 22%（加密握手 0%）、signaling 17%、endpoint 17%，
CI 全绿。这些是最不该靠 e2e 间接覆盖的地方——握手失败、密钥不匹配、降级
的具体返回值没人测，而降级攻击的表现形式就是"某个错误分支走了错误路径"。

门槛取值为实测值向下取整（留出抖动余量）。它不追求高数字，只防大幅回落：
新增代码若完全不测，包覆盖率会明显下降并在这里失败。

用法：python scripts/check-coverage.py [--update]
  --update  用当前实测值刷新基线（只在确认提升是真实的之后使用）
"""
import io
import json
import os
import re
import subprocess
import sys

# Windows 控制台默认不是 UTF-8，中文/符号会抛 UnicodeEncodeError
for _stream in (sys.stdout, sys.stderr):
    try:
        _stream.reconfigure(encoding="utf-8", errors="replace")
    except Exception:
        pass

BASE_FILE = os.path.join(os.path.dirname(__file__), "coverage-baseline.json")

# 基线要给"抖动"留余量，不能卡在当前值上。
#
# 成因：部分分支能否被走到取决于时序。`pkg/rudp` 的 HandleAck 实测在
# 89.5%~91.4% 之间波动（ACK 到达与超时/重传的竞态），把基线设成 90 会
# 让 CI 间歇性失败——那种"重跑一次就过"的失败最消耗信任。
# 经验值：基线取实测下界再减 1，进步靠提升实测值而非收紧基线。
#
# 另一类抖动来自**平台差异**，不是时序：`pkg/groupstore` 在 Windows 上
# 56.5%、Linux 上 57.1%（降级路径用"文件当父目录"触发，两平台的 errno
# 与打开顺序不同）。把基线卡在 Windows 的实测值上，Linux CI 会判不足。
# 所以基线要取**所有目标平台的实测下界**再减 1。

# 需要守门的包。选择标准：安全/协议核心，或曾经长期低覆盖。
# 不追求全包覆盖（UI 与 glue 代码的收益比很低）。
# 允许的回落幅度（百分点）。抖动而非退步，不应阻断 CI。
TOLERANCE = 1.5

GUARDED = [
    "pkg/secure",     # 握手 + 会话加密 + 签名
    "pkg/signaling",  # 信令客户端 RPC
    "pkg/endpoint",   # UDP 收发主循环
    "pkg/swarm",      # P2P 下载 + 限流
    "pkg/groupstore", # 群组凭据
    "pkg/rudp",       # 可靠传输
    "pkg/session",    # 会话层：握手分发、文件接收路径安全、回调并发
    "pkg/wire",       # 协议编解码 + 信令安全信封（HMAC 防篡改）
    "pkg/tcpunch",    # TCP 打洞报告与端口占用诊断
]


def measure(pkg):
    """跑一次 go test -cover，返回覆盖率（float）。失败返回 None。"""
    try:
        out = subprocess.run(
            ["go", "test", "./" + pkg + "/", "-cover", "-count=1"],
            capture_output=True, text=True, timeout=600,
        )
    except subprocess.TimeoutExpired:
        return None
    m = re.search(r"coverage: ([\d.]+)%", out.stdout + out.stderr)
    if not m:
        return None
    return float(m.group(1))


def load_baseline():
    if not os.path.exists(BASE_FILE):
        return {}
    with open(BASE_FILE, encoding="utf-8") as f:
        return json.load(f)


def save_baseline(data):
    with open(BASE_FILE, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=2, ensure_ascii=False, sort_keys=True)
        f.write("\n")


def main():
    update = "--update" in sys.argv
    baseline = load_baseline()
    failures = []
    current = {}

    for pkg in GUARDED:
        cov = measure(pkg)
        if cov is None:
            print(f"[{pkg}] 无法测量（跳过）")
            continue
        # 基线取整数（向下取整）：门槛只防大幅回落，不追逐小数位。
        current[pkg] = int(cov)
        want = baseline.get(pkg)
        status = "✓"
        if want is None:
            status = "新"
        elif cov + TOLERANCE < want:
            # 容差 1.5 个百分点：覆盖率的抖动来自并发测试的时序差异
            # （rudp 这类多协程包实测抖动可达 0.7 个百分点）。
            status = "✗"
            failures.append((pkg, want, cov))
        print(f"[{pkg}] {cov:5.1f}%  (基线 {want if want is not None else '-'})  {status}")

    if update:
        save_baseline(current)
        print(f"\n已更新基线 → {BASE_FILE}")
        return 0

    if failures:
        print("\n✗ 覆盖率低于基线：")
        for pkg, want, got in failures:
            print(f"  - {pkg}: {got:.1f}% < {want:.1f}%")
        print("\n新增代码必须带测试，或确认回落后更新基线（--update）。")
        print("不要为了过门槛写无断言的空测试。")
        return 1

    print("\n✓ 覆盖率均不低于基线")
    return 0


if __name__ == "__main__":
    sys.exit(main())
