#!/bin/bash
# 端到端冒烟测试：用真实编译产物（p2pserver + 两个 p2pnode）走完整业务流。
# 覆盖：服务器启动 → 双节点注册上线 → 群组共享 → 会话连接 → 消息互发 →
#       P2P 加速下载（tracker 发现 + 打洞 + 分块拉取）→ 内容校验。
# 用法：bash scripts/smoke.sh        （产物取自 dist/，缺失则自动编译）
#       KEEP_WORK=1 bash scripts/smoke.sh   （保留日志目录便于排查）
set -u
cd "$(dirname "$0")/.."
ROOT=$(pwd)

WORK=$(mktemp -d 2>/dev/null || mktemp -d -t smoke)
SRV_LOG="$WORK/server.log"
A_LOG="$WORK/nodeA.log"
B_LOG="$WORK/nodeB.log"
UDP_PORT=${UDP_PORT:-19731}
WEB_PORT=${WEB_PORT:-9100}
DL_DIR_A="$WORK/dlA"
DL_DIR_B="$WORK/dlB"
mkdir -p "$DL_DIR_A" "$DL_DIR_B"

PASS=0; FAIL=0
ok()  { echo "  ✓ $1"; PASS=$((PASS+1)); }
bad() { echo "  ✗ $1"; FAIL=$((FAIL+1)); }

# wait_log <file> <pattern> [tries] [interval_s]：轮询等待日志出现关键字（默认 30×0.5s）
wait_log() {
    local file=$1 pat=$2 tries=${3:-30} ivl=${4:-0.5} i
    for i in $(seq 1 "$tries"); do
        grep -q "$pat" "$file" 2>/dev/null && return 0
        sleep "$ivl"
    done
    grep -q "$pat" "$file" 2>/dev/null
}

SRV_PID=""; HTTP_PID=""; A_PID=""; B_PID=""
cleanup() {
    for p in "$B_PID" "$A_PID" "$HTTP_PID" "$SRV_PID"; do
        [ -n "$p" ] && kill "$p" 2>/dev/null
    done
    wait 2>/dev/null
    if command -v netsh >/dev/null 2>&1; then
        netsh advfirewall firewall delete rule name="p2p-smoke-srv" >/dev/null 2>&1
        netsh advfirewall firewall delete rule name="p2p-smoke-node" >/dev/null 2>&1
        netsh advfirewall firewall delete rule name="p2p-smoke-loopback" >/dev/null 2>&1
    fi
}
trap cleanup EXIT

echo "── 1. 准备产物与测试数据"
# 产物名按宿主推定（build-all.sh 的 label 即 <os>-<arch>）。
# 此前硬编码 windows-amd64，导致本脚本只能在 Windows 上跑——而它验证的是
# "真实二进制能否跑通"，恰恰是最该在 CI（Linux）里跑的一类检查。
case "$(uname -s)" in
    MINGW*|CYGWIN*|MSYS*) HOST_OS=windows; EXE_EXT=".exe" ;;
    Darwin)               HOST_OS=macos;   EXE_EXT="" ;;
    *)                    HOST_OS=linux;   EXE_EXT="" ;;
esac
case "$(uname -m)" in
    x86_64|amd64) HOST_ARCH=amd64 ;;
    aarch64|arm64) HOST_ARCH=arm64 ;;
    armv7l|armv7) HOST_ARCH=arm ;;
    i?86) HOST_ARCH=386 ;;
    *) HOST_ARCH=$(uname -m) ;;
esac
LABEL="$HOST_OS-$HOST_ARCH"
SRV_BIN="$ROOT/dist/p2pserver-$LABEL$EXE_EXT"
NODE_BIN="$ROOT/dist/p2pnode-$LABEL$EXE_EXT"
if [ ! -f "$SRV_BIN" ]; then SRV_BIN="$WORK/p2pserver$EXE_EXT"; go build -o "$SRV_BIN" ./cmd/p2pserver; fi
if [ ! -f "$NODE_BIN" ]; then NODE_BIN="$WORK/p2pnode$EXE_EXT"; go build -o "$NODE_BIN" ./cmd/p2pnode; fi
if [ -f "$SRV_BIN" ] && [ -f "$NODE_BIN" ]; then ok "二进制就绪"; else bad "二进制缺失"; exit 1; fi

# Windows 防火墙：临时目录里的未签名 exe 首次入站 UDP 会被静默丢弃
#（headless 无法点允许弹窗），显式放行两个二进制的入站流量
case "$(uname -s)" in
*MINGW*|*MSYS*|*CYGWIN*)
    if command -v netsh >/dev/null 2>&1; then
        netsh advfirewall firewall delete rule name="p2p-smoke-srv" >/dev/null 2>&1
        netsh advfirewall firewall delete rule name="p2p-smoke-node" >/dev/null 2>&1
        if netsh advfirewall firewall add rule name="p2p-smoke-srv" dir=in action=allow program="$(cygpath -w "$SRV_BIN")" enable=yes >/dev/null 2>&1; then
            netsh advfirewall firewall add rule name="p2p-smoke-node" dir=in action=allow program="$(cygpath -w "$NODE_BIN")" enable=yes >/dev/null 2>&1
            ok "防火墙放行规则已设置"
        else
            bad "防火墙规则添加失败（需管理员权限），入站打洞流量可能被拦截"
        fi
    fi
    ;;
esac

DATA="$WORK/src.bin"
head -c 3145728 /dev/urandom > "$DATA" 2>/dev/null || python -c "import os; open(r'$DATA','wb').write(os.urandom(3145728))"
EXPECT_SHA=$(sha256sum "$DATA" | cut -d' ' -f1)
if [ -s "$DATA" ]; then ok "测试文件 3MB 就绪（SHA256 ${EXPECT_SHA:0:12}…）"; else bad "测试文件生成失败"; exit 1; fi

HTTP_PORT=$((WEB_PORT+1))
PYTHON=python3
"$PYTHON" -c 'print(1)' >/dev/null 2>&1 || PYTHON=python
if ! "$PYTHON" -c 'print(1)' >/dev/null 2>&1; then
    bad "缺少可用的 Python（python3/python 均不可执行），无法启动本地 HTTP 源"
    exit 1
fi
(cd "$WORK" && "$PYTHON" -m http.server "$HTTP_PORT" --bind 127.0.0.1) > "$WORK/http.log" 2>&1 & HTTP_PID=$!
for i in $(seq 1 20); do
    curl -s -o /dev/null "http://127.0.0.1:$HTTP_PORT/src.bin" && break
    sleep 0.25
done
curl -s -o /dev/null "http://127.0.0.1:$HTTP_PORT/src.bin" && ok "HTTP 源就绪" || { bad "HTTP 源未就绪"; exit 1; }

echo "── 2. 启动信令服务器（UDP :$UDP_PORT，tracker :$WEB_PORT）"
cat > "$WORK/config.json" <<CFG
{"port":$UDP_PORT,"web_enabled":false,"web_port":$WEB_PORT,"tcp_observe":true}
CFG
(cd "$WORK" && exec "$SRV_BIN") > "$SRV_LOG" 2>&1 &
SRV_PID=$!
SRV_OK=0
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
    if curl -s "http://127.0.0.1:$WEB_PORT/api/security" | grep -q enabled; then SRV_OK=1; break; fi
    sleep 0.25
done
[ "$SRV_OK" = 1 ] && ok "服务器就绪" || { bad "服务器未就绪（见 $SRV_LOG）"; exit 1; }

echo "── 3. 节点 A 上线并共享文件（群组 grp1）"
DATA_GO=$(cygpath -m "$DATA" 2>/dev/null || printf '%s' "$DATA")
{
    printf 'share %s http://127.0.0.1:%s/src.bin grp1\n' "$DATA_GO" "$HTTP_PORT"
    sleep 55
    echo "quit"
} | "$NODE_BIN" -server "127.0.0.1:$UDP_PORT" -tracker "http://127.0.0.1:$WEB_PORT" -name smokeA -dl "$DL_DIR_A" > "$A_LOG" 2>&1 &
A_PID=$!
wait_log "$A_LOG" "已共享" 30 && ok "A 共享成功" || bad "A 共享失败（见 $A_LOG）"

# 取 A 的身份（消息测试需要）
A_ID=""; A_KEY=""
for i in 1 2 3 4 5 6 7 8 9 10; do
    A_ID=$(grep -oE "本机 ID : [0-9]+" "$A_LOG" | head -1 | grep -oE "[0-9]+$")
    A_KEY=$(grep -oE "本机 KEY: [a-z0-9]+" "$A_LOG" | head -1 | awk '{print $NF}')
    [ -n "$A_ID" ] && [ -n "$A_KEY" ] && break
    sleep 0.5
done
[ -n "$A_ID" ] && [ -n "$A_KEY" ] && ok "A 身份取得（ID=$A_ID KEY=$A_KEY）" || bad "A 身份未取得"

echo "── 4. 节点 B 上线：消息互发 + P2P 下载（SHA256 内容锚定）"
{
    echo "connect $A_ID $A_KEY"
    # 自适应等待会话建立（上限 25s）：立即 send 会被 CLI 拒绝为"无当前会话"
    for i in $(seq 1 50); do
        grep -q "建立成功" "$B_LOG" 2>/dev/null && break
        sleep 0.5
    done
    echo "send hello-smoke-message"
    printf 'download http://127.0.0.1:%s/src.bin grp1 %s\n' "$HTTP_PORT" "$EXPECT_SHA"
    # 下载为异步任务，保持进程存活的上限；实际由外层轮询检测完成/失败后提前结束
    sleep 150
    echo "quit"
} | "$NODE_BIN" -server "127.0.0.1:$UDP_PORT" -tracker "http://127.0.0.1:$WEB_PORT" -name smokeB -dl "$DL_DIR_B" > "$B_LOG" 2>&1 &
B_PID=$!

echo "── 5. 等待下载完成并校验内容"
DONE=0
# 上限 120s（慢网络容忍）；失败日志（下载失败/启动失败）即刻退出，不再空等
for i in $(seq 1 240); do
    if grep -q "完成（已自动做种" "$B_LOG" 2>/dev/null; then DONE=1; break; fi
    if grep -qE "下载失败|启动失败|失败: " "$B_LOG" 2>/dev/null; then break; fi
    if ! kill -0 "$B_PID" 2>/dev/null; then break; fi
    sleep 0.5
done
kill "$B_PID" 2>/dev/null   # 下载已定局，提前结束 B，无需等 stdin 上限
wait "$B_PID" 2>/dev/null
sleep 1

OUT_B="$DL_DIR_B/src.bin"
if [ "$DONE" = 1 ] && [ -f "$OUT_B" ]; then
    GOT_SHA=$(sha256sum "$OUT_B" | cut -d' ' -f1)
    if [ "$GOT_SHA" = "$EXPECT_SHA" ]; then ok "P2P 下载完成且 SHA256 一致"; else bad "内容不符（got ${GOT_SHA:0:12}…）"; fi
    grep -q "P2P:" "$B_LOG" && ok "进度事件含 P2P 块计数" || bad "未见 P2P 块计数"
else
    bad "P2P 下载未完成（见 $B_LOG）"
fi

# 消息到达需要 B 的 connect 完成；B 的日志/时间线在 wait 后已定
sleep 1
grep -q "hello-smoke-message" "$A_LOG" && ok "A 收到 B 的消息" || bad "A 未收到消息"
grep -q "会话" "$B_LOG" && ok "B 会话建立" || bad "B 未建立会话"

echo ""
echo "════ 冒烟测试结果：PASS=$PASS FAIL=$FAIL ════"
if [ "$FAIL" != 0 ]; then echo "日志目录：$WORK"; exit 1; fi
[ "${KEEP_WORK:-0}" = 1 ] || rm -rf "$WORK"
exit 0
