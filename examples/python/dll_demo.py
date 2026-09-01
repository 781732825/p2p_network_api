#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Python ctypes 调用 p2p.dll 演示（轮询模式）。

用法:
    python dll_demo.py <服务器地址> <对端ID> <对端KEY>
    python dll_demo.py 127.0.0.1:9000 123456789 abcdefgh12
"""
import ctypes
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
    expected_num3 = 64 if ctypes.sizeof(ctypes.c_void_p) == 4 else 72
    expected_num4 = expected_num3 + ctypes.sizeof(ctypes.c_longlong)
    expected_size = 80 if ctypes.sizeof(ctypes.c_void_p) == 4 else 88
    actual = (P2PEvent.num3.offset, P2PEvent.num4.offset, ctypes.sizeof(P2PEvent))
    expected = (expected_num3, expected_num4, expected_size)
    if actual != expected:
        raise RuntimeError("p2p_event ABI mismatch: got %r, expected %r" % (actual, expected))


check_event_layout()


def load(dll_path="p2p.dll"):
    loader = ctypes.WinDLL if sys.platform == "win32" else ctypes.CDLL
    dll = loader(dll_path)  # 32位 Windows 为 __stdcall；x64 下等价
    dll.p2p_node_start.argtypes = [ctypes.c_char_p, ctypes.c_char_p, ctypes.c_char_p]
    dll.p2p_node_start.restype = ctypes.c_longlong
    dll.p2p_node_id.argtypes = [ctypes.c_longlong]
    dll.p2p_node_id.restype = ctypes.c_longlong
    dll.p2p_node_key.argtypes = [ctypes.c_longlong, ctypes.c_char_p, ctypes.c_int]
    dll.p2p_node_key.restype = ctypes.c_int
    dll.p2p_node_nat.argtypes = [ctypes.c_longlong]
    dll.p2p_node_nat.restype = ctypes.c_int
    dll.p2p_connect.argtypes = [ctypes.c_longlong, ctypes.c_char_p, ctypes.c_char_p]
    dll.p2p_connect.restype = ctypes.c_longlong
    dll.p2p_send.argtypes = [ctypes.c_longlong, ctypes.c_char_p, ctypes.c_int]
    dll.p2p_send.restype = ctypes.c_int
    dll.p2p_send_file.argtypes = [ctypes.c_longlong, ctypes.c_char_p]
    dll.p2p_send_file.restype = ctypes.c_longlong
    dll.p2p_close_session.argtypes = [ctypes.c_longlong]
    dll.p2p_node_stop.argtypes = [ctypes.c_longlong]
    dll.p2p_poll_event.argtypes = [ctypes.c_longlong, ctypes.POINTER(P2PEvent)]
    dll.p2p_poll_event.restype = ctypes.c_int
    dll.p2p_last_error.argtypes = [ctypes.c_char_p, ctypes.c_int]
    dll.p2p_last_error.restype = ctypes.c_int
    return dll


def last_error(dll):
    buf = ctypes.create_string_buffer(4096)
    n = dll.p2p_last_error(buf, 4096)
    return buf.value.decode("utf-8") if n >= 0 else "(error)"


def main():
    if len(sys.argv) < 4:
        print(__doc__)
        return
    server, peer_id, peer_key = sys.argv[1], sys.argv[2], sys.argv[3]

    dll = load("p2p.dll" if sys.platform == "win32" else "libp2p.so")
    node = dll.p2p_node_start(server.encode(), b"downloads", b"")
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
    print("连接成功! 输入消息发送，quit 退出。文件: sendfile <路径>")

    ev = P2PEvent()

    def poll_loop():
        while True:
            if dll.p2p_poll_event(node, ctypes.byref(ev)) == 0:
                time.sleep(0.02)
                continue
            if ev.ev_type == P2P_EV_MESSAGE:
                data = bytes(ctypes.string_at(ev.data, ev.data_len)) if ev.data else b""
                print("[消息]", data.decode("utf-8", "replace"))
            elif ev.ev_type == P2P_EV_SESSION_STATE:
                print("[+] 会话连入" if ev.num1 == 1 else "[-] 会话关闭")
            elif ev.ev_type == P2P_EV_FILE_PROGRESS and ev.num2 > 0:
                print("\r[文件] %.1f%%  %.2f MB/s" % (ev.num1 * 100.0 / ev.num2, ev.speed / 1024 / 1024), end="")
            elif ev.ev_type == P2P_EV_FILE_DONE:
                print("[文件] 完成" if ev.num1 == 1 else "[文件] 失败: %s" % (ev.text or b"").decode())

    threading.Thread(target=poll_loop, daemon=True).start()

    try:
        while True:
            line = input()
            if line.strip() == "quit":
                break
            if line.startswith("sendfile "):
                dll.p2p_send_file(sess, line[9:].strip().encode())
            elif line:
                data = line.encode("utf-8")
                dll.p2p_send(sess, data, len(data))
    finally:
        dll.p2p_close_session(sess)
        dll.p2p_node_stop(node)


if __name__ == "__main__":
    main()
