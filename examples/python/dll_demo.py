#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Python ctypes 调用 p2p.dll / libp2p.so 演示（轮询模式，跨平台）。

覆盖：节点启动（含 DeviceKey 固定身份）、群发、连接、双向消息、确认消息、
文件收发进度（P2P/HTTP 分块统计）、下载、限速、统计/诊断 JSON、群组准入校验。

回调模式（p2p_set_callbacks，事件由内部协程直接投递、无需轮询）见同目录的
callbacks_demo.py——两种模式二选一，本文件保持轮询以展示事件结构。

用法:
    python dll_demo.py <服务器地址> <对端ID> <对端KEY>
    python dll_demo.py 127.0.0.1:9000 123456789 abcdefgh12

库路径:
    默认 Windows 找 p2p.dll、其他平台找 libp2p.so（当前目录）；
    可用环境变量 LIBP2P_SO 指定完整路径，例如:
        LIBP2P_SO=../../dist/libp2p-linux-amd64.so python3 dll_demo.py ...
"""
import ctypes
import os
import sys
import threading
import time

P2P_EV_MESSAGE = 1
P2P_EV_SESSION_STATE = 2
P2P_EV_FILE_PROGRESS = 3
P2P_EV_FILE_DONE = 4


class P2PEvent(ctypes.Structure):
    _fields_ = [
        ("ev_type", ctypes.c_int),
        ("session", ctypes.c_longlong),
        ("file_id", ctypes.c_longlong),
        ("num1", ctypes.c_longlong),
        ("num2", ctypes.c_longlong),
        ("speed", ctypes.c_double),
        ("text", ctypes.c_char_p),
        ("data", ctypes.POINTER(ctypes.c_ubyte)),
        ("data_len", ctypes.c_int),
        ("num3", ctypes.c_longlong),
        ("num4", ctypes.c_longlong),
    ]


def check_event_layout():
    """校验 p2p_event 结构布局与 DLL ABI 一致（32/64 位各自不同）。"""
    expected_num3 = 64 if ctypes.sizeof(ctypes.c_void_p) == 4 else 72
    expected_num4 = expected_num3 + ctypes.sizeof(ctypes.c_longlong)
    expected_size = 80 if ctypes.sizeof(ctypes.c_void_p) == 4 else 88
    actual = (P2PEvent.num3.offset, P2PEvent.num4.offset, ctypes.sizeof(P2PEvent))
    expected = (expected_num3, expected_num4, expected_size)
    if actual != expected:
        raise RuntimeError("p2p_event ABI mismatch: got %r, expected %r" % (actual, expected))


check_event_layout()


def default_so_path():
    """按平台与目录选择库文件：优先 LIBP2P_SO 环境变量，其次 dist/ 产物。"""
    env = os.environ.get("LIBP2P_SO")
    if env:
        return env
    here = os.path.dirname(os.path.abspath(__file__))
    candidates = [
        os.path.join(here, "p2p.dll" if sys.platform == "win32" else "libp2p.so"),
        os.path.join(here, "..", "..", "dist",
                     "p2p-windows-386.dll" if sys.platform == "win32" else "libp2p-linux-amd64.so"),
    ]
    for c in candidates:
        if os.path.exists(c):
            return c
    return "p2p.dll" if sys.platform == "win32" else "libp2p.so"


def load(dll_path=None):
    loader = ctypes.WinDLL if sys.platform == "win32" else ctypes.CDLL
    dll = loader(dll_path or default_so_path())

    def bind(name, args, restype):
        fn = getattr(dll, name)
        fn.argtypes = args
        fn.restype = restype
        return fn

    c = ctypes
    bind("p2p_version", [], c.c_int)
    bind("p2p_version_string", [], c.c_char_p)
    bind("p2p_node_start", [c.c_char_p, c.c_char_p, c.c_char_p], c.c_longlong)
    bind("p2p_node_start_id", [c.c_char_p] * 4, c.c_longlong)
    bind("p2p_node_stop", [c.c_longlong], None)
    bind("p2p_node_id", [c.c_longlong], c.c_longlong)
    bind("p2p_node_key", [c.c_longlong, c.c_char_p, c.c_int], c.c_int)
    bind("p2p_node_nat", [c.c_longlong], c.c_int)
    bind("p2p_connect", [c.c_longlong, c.c_char_p, c.c_char_p], c.c_longlong)
    bind("p2p_send", [c.c_longlong, c.c_char_p, c.c_int], c.c_int)
    bind("p2p_send_with_ack", [c.c_longlong, c.c_char_p, c.c_int, c.c_int], c.c_int)
    bind("p2p_broadcast_message", [c.c_longlong, c.c_char_p, c.c_int], c.c_int)
    bind("p2p_send_file", [c.c_longlong, c.c_char_p], c.c_longlong)
    bind("p2p_download_file_sha",
         [c.c_longlong, c.c_char_p, c.c_char_p, c.c_char_p, c.c_char_p], c.c_longlong)
    bind("p2p_download_cancel", [c.c_longlong], None)
    bind("p2p_share_file", [c.c_longlong, c.c_char_p, c.c_char_p, c.c_char_p], c.c_longlong)
    bind("p2p_set_upload_limit", [c.c_longlong, c.c_longlong], None)
    bind("p2p_set_download_limit", [c.c_longlong, c.c_longlong], None)
    # 群组准入前置校验：0 = 可加入；<0 = 被拒，原因写入 errBuf。
    # 服务器未提供该端点时返回 0（放行）——最终准入判定始终在服务端。
    bind("p2p_ensure_group", [c.c_longlong, c.c_char_p, c.c_char_p, c.c_int], c.c_int)
    bind("p2p_set_swarm_keys", [c.c_longlong, c.c_char_p], c.c_int)
    bind("p2p_close_session", [c.c_longlong], None)
    bind("p2p_close_peer", [c.c_longlong, c.c_char_p], c.c_int)
    bind("p2p_disconnect_all", [c.c_longlong], c.c_int)
    bind("p2p_rotate_key", [c.c_longlong, c.c_char_p, c.c_int], c.c_int)
    bind("p2p_poll_event", [c.c_longlong, c.POINTER(P2PEvent)], c.c_int)
    bind("p2p_get_stats", [c.c_longlong, c.c_char_p, c.c_int], c.c_int)
    bind("p2p_diagnose", [c.c_longlong, c.c_char_p, c.c_int], c.c_int)
    bind("p2p_last_error", [c.c_char_p, c.c_int], c.c_int)
    bind("p2p_set_api_secret", [c.c_char_p], None)
    bind("p2p_download_file", [c.c_longlong, c.c_char_p, c.c_char_p, c.c_char_p], c.c_longlong)
    bind("p2p_group_members", [c.c_longlong, c.c_char_p, c.c_int, c.c_int, c.c_char_p, c.c_int], c.c_int)
    bind("p2p_set_download_workers", [c.c_int], None)
    return dll


def last_error(dll):
    buf = ctypes.create_string_buffer(8192)
    n = dll.p2p_last_error(buf, len(buf))
    return buf.value.decode("utf-8", "replace") if n >= 0 else "(error)"


def read_json(fn, handle):
    """读取统计/诊断 JSON；缓冲不足（负返回值=需求大小）时自动扩容重取。"""
    size = 65536
    for _ in range(2):
        buf = ctypes.create_string_buffer(size)
        n = fn(handle, buf, size)
        if n >= 0:
            return buf.value.decode("utf-8", "replace")
        size = -n
    return ""


def main():
    if len(sys.argv) < 4:
        print(__doc__)
        return
    server, peer_id, peer_key = sys.argv[1], sys.argv[2], sys.argv[3]

    dll = load()
    print("P2P 框架版本:", dll.p2p_version(), dll.p2p_version_string().decode())

    # 群组准入前置校验（可选）：设了 P2P_GROUP_KEY 才跑
    group_key = os.environ.get("P2P_GROUP_KEY")
    if group_key:
        gerr = c.create_string_buffer(512)
        rc = dll.p2p_ensure_group(node, group_key.encode(), gerr, len(gerr))
        print("群组准入:", "允许接入" if rc == 0 else f"被拒（{rc}）- {gerr.value.decode()}")

    # node = dll.p2p_node_start(server.encode(), b"downloads", b"")          # 一次性身份
    # 固定身份（同 deviceKey 永远同 ID/KEY）——取消注释以启用:
    node = dll.p2p_node_start_id(server.encode(), b"downloads", b"py-demo",
                                 os.environ.get("P2P_DEVICE_KEY", "my-stable-key").encode())
    if node < 0:
        print("启动失败:", last_error(dll))
        return

    key_buf = ctypes.create_string_buffer(64)
    n = dll.p2p_node_key(node, key_buf, 64)
    print("本机 ID :", dll.p2p_node_id(node))
    print("本机 KEY:", key_buf.value.decode())
    print("本机 NAT:", dll.p2p_node_nat(node))

    sess = dll.p2p_connect(node, peer_id.encode(), peer_key.encode())
    if sess < 0:
        print("连接失败:\n", last_error(dll))
        dll.p2p_node_stop(node)
        return
    print("连接成功! 命令: sendfile <路径> / ack <文本> / bc <文本> / share <路径> / dc <对端ID> / dall / rotatekey")
    print("             download <URL> <保存路径> / limit <B/s> / members / stats / diag / quit")
    print("(注: 主动连接的会话同样触发 SESSION_STATE 事件——事件轮询是唯一接线方式)")

    # 群发演示：向全部活动会话发送
    sent = dll.p2p_broadcast_message(node, b"hello to all sessions", 21)
    print("群发完成: %d 个会话收到" % sent)

    ev = P2PEvent()

    def poll_loop():
        while True:
            if dll.p2p_poll_event(node, ctypes.byref(ev)) == 0:
                time.sleep(0.02)
                continue
            if ev.ev_type == P2P_EV_MESSAGE:
                data = bytes(ctypes.string_at(ev.data, ev.data_len)) if ev.data else b""
                print("[消息·会话%d] %s" % (ev.session, data.decode("utf-8", "replace")))
            elif ev.ev_type == P2P_EV_SESSION_STATE:
                print("[+] 会话连入 %s" % (ev.text or b"").decode()
                      if ev.num1 == 1 else "[-] 会话关闭 %s" % (ev.text or b"").decode())
            elif ev.ev_type == P2P_EV_FILE_PROGRESS and ev.num2 > 0:
                print("\r[文件] %.1f%%  %.2f MB/s  [P2P块:%d HTTP块:%d]"
                      % (ev.num1 * 100.0 / ev.num2, ev.speed / 1024 / 1024,
                         ev.num3, ev.num4), end="")
            elif ev.ev_type == P2P_EV_FILE_DONE:
                print("[文件] 完成" if ev.num1 == 1
                      else "[文件] 失败: %s" % (ev.text or b"").decode())

    threading.Thread(target=poll_loop, daemon=True).start()

    try:
        while True:
            line = input()
            if line.strip() == "quit":
                break
            if line.startswith("sendfile "):
                dll.p2p_send_file(sess, line[9:].strip().encode())
            elif line.startswith("ack "):
                data = line[4:].strip().encode()
                ok = dll.p2p_send_with_ack(sess, data, len(data), 5000) == 0
                print("对方已确认收到" if ok else "未获确认（超时）")
            elif line.startswith("bc "):
                data = line[3:].strip().encode()
                print("群发: %d 个会话收到" % dll.p2p_broadcast_message(node, data, len(data)))
            elif line == "stats":
                print(read_json(dll.p2p_get_stats, node))
            elif line == "diag":
                print(read_json(dll.p2p_diagnose, node))
            elif line.startswith("share "):
                # 签名 p2p_share_file(node, url, groupKey, path)：path 在第 4 槽。
                # 群组密钥**必填**：swarm 会话用它派生握手密钥，空群组的共享
                # 永远无法被其他节点拉取（会返回 -1）。
                # 用法: share <路径> [群组]
                arg = line[6:].strip().split()
                path = arg[0] if arg else ""
                group = arg[1] if len(arg) >= 2 else "demo-group"
                if not path:
                    print("用法: share <文件路径> [群组]（群组默认 demo-group）")
                else:
                    h = dll.p2p_share_file(node, b"", group.encode(), path.encode())
                    print("已申报共享: %s（群组 %s，句柄 %d）" % (path, group, h) if h >= 0
                          else "共享失败: " + last_error(dll))
            elif line.startswith("download "):
                parts = line[9:].split()
                if len(parts) >= 2:
                    # 群组留空 = 纯 HTTP 下载（无 P2P 加速）。要与做种方 P2P 互通，
                    # 三个参数都需匹配：URL、群组、SHA256。
                    group = parts[2].encode() if len(parts) >= 3 else b""
                    h = dll.p2p_download_file_sha(node, parts[0].encode(), group, parts[1].encode(), b"")
                    print("下载已开始（句柄 %d），进度见事件流" % h if h >= 0
                          else "下载启动失败: " + last_error(dll))
                else:
                    print("用法: download <URL> <保存路径> [群组]")
            elif line.startswith("limit "):
                try:
                    bps = int(line[6:].strip())
                    dll.p2p_set_upload_limit(node, bps)
                    dll.p2p_set_download_limit(node, bps)
                    print("限速已设置: %d B/s（上下行）" % bps)
                except ValueError:
                    print("用法: limit <字节/秒>")
            elif line == "members":
                buf = ctypes.create_string_buffer(4096)
                n = dll.p2p_group_members(node, b"", 1, 20, buf, len(buf))
                print(buf.value.decode("utf-8", "replace") if n >= 0
                      else "查询失败: " + last_error(dll))
            elif line.startswith("dc "):
                # 断开与指定对端的全部会话（含被连方向）；此后不会对该对端自动重连
                print("已断开 %d 个会话" % dll.p2p_close_peer(node, line[3:].strip().encode()))
            elif line == "dall":
                # 断开全部会话（节点继续运行）；自动重连一并终止
                print("已断开全部 %d 个会话" % dll.p2p_disconnect_all(node))
            elif line == "rotatekey":
                # 在线更换本机 KEY：ID 不变、服务器连接不断、旧 KEY 立即失效
                buf = ctypes.create_string_buffer(64)
                n = dll.p2p_rotate_key(node, buf, len(buf))
                if n < 0:
                    print("换 KEY 失败: " + last_error(dll))
                else:
                    print("新 KEY: %s（ID 不变，旧 KEY 已失效）" % buf.value.decode())
            elif line:
                data = line.encode("utf-8")
                dll.p2p_send(sess, data, len(data))
    finally:
        print("── 统计 ──\n" + read_json(dll.p2p_get_stats, node))
        print("── 诊断 ──\n" + read_json(dll.p2p_diagnose, node))
        dll.p2p_close_session(sess)
        dll.p2p_node_stop(node)


if __name__ == "__main__":
    main()
