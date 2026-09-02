#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Python ctypes 回调模式（p2p_set_callbacks）演示。

与 dll_demo.py 的轮询模式（p2p_poll_event）相对，本示例注册 C 函数指针，
事件由 SDK 内部线程直接回调触发，无需轮询线程。

注意事项（务必阅读）：
  1. 回调在 SDK 内部线程触发——禁止在回调内长时间阻塞或做重活；
  2. 回调收到的 text/data 指针只在本次回调期间有效，需要留存必须立刻拷贝；
  3. CFUNCTYPE 对象必须保存为全局/长生命周期引用，否则被 GC 回收后
     SDK 调用悬垂指针会直接崩溃（Python 回调三十六坑之一）；
  4. Windows 的 DLL 是 __stdcall（32 位）——WinDLL 会自动适配；64 位下
     调用约定统一，CDLL/WinDLL 等价。

用法:
    python callbacks_demo.py <服务器地址>
    python callbacks_demo.py 127.0.0.1:9000
"""
import ctypes
import os
import sys
import time

from dll_demo import load, last_error, read_json  # 复用加载与工具函数

P2P_EV_MESSAGE, P2P_EV_SESSION_STATE = 1, 2

# ---- 回调函数原型（与 cgo/p2p.h 的 typedef 一致） ----
CB_MESSAGE = ctypes.CFUNCTYPE(None, ctypes.c_longlong, ctypes.c_char_p, ctypes.c_int)
CB_STATE = ctypes.CFUNCTYPE(None, ctypes.c_longlong, ctypes.c_int, ctypes.c_char_p)
CB_PROGRESS = ctypes.CFUNCTYPE(None, ctypes.c_longlong, ctypes.c_longlong,
                               ctypes.c_longlong, ctypes.c_longlong, ctypes.c_double)
CB_DONE = ctypes.CFUNCTYPE(None, ctypes.c_longlong, ctypes.c_longlong,
                           ctypes.c_int, ctypes.c_char_p)


def main():
    if len(sys.argv) < 2:
        print(__doc__)
        return
    server = sys.argv[1]

    dll = load()
    # 补充绑定回调注册函数（dll_demo 轮询模式不需要它）
    c = ctypes
    dll.p2p_set_callbacks.argtypes = [c.c_longlong, CB_MESSAGE, CB_STATE, CB_PROGRESS, CB_DONE]
    dll.p2p_set_callbacks.restype = c.c_int

    node = dll.p2p_node_start_id(server.encode(), b"downloads", b"py-cb-demo",
                                 os.environ.get("P2P_DEVICE_KEY", "callback-demo-key").encode())
    if node < 0:
        print("启动失败:", last_error(dll))
        return

    key_buf = ctypes.create_string_buffer(64)
    dll.p2p_node_key(node, key_buf, 64)
    print("本机 ID :", dll.p2p_node_id(node))
    print("本机 KEY:", key_buf.value.decode())
    print("等待事件回调（Ctrl+C 退出）……")

    # ---- Python 回调实现：只做轻量处理 + 立即拷贝 ----
    def on_message(sess, data, length):
        # data 指针仅在回调内有效——立刻拷贝
        msg = ctypes.string_at(data, length).decode("utf-8", "replace") if data else ""
        print("[消息·会话%d] %s" % (sess, msg))

    def on_state(sess, connected, text):
        # text 是 NUL 结尾的 C 字符串，回调返回后失效
        addr = text.decode("utf-8", "replace") if text else ""
        print("[%s] 会话%d %s" % ("+" if connected else "-", sess, addr))

    def on_progress(sess, file_id, done, total, speed):
        if total > 0:
            print("\r[文件·会话%d] %.1f%%  %.2f MB/s" % (sess, done * 100.0 / total, speed / 1024 / 1024),
                  end="")

    def on_done(sess, file_id, ok, text):
        print("\n[文件·会话%d] %s%s" % (sess, "完成" if ok else "失败",
                                       (": " + text.decode("utf-8", "replace")) if text else ""))

    # 关键：CFUNCTYPE 实例必须保持全局引用，防 GC 后悬垂指针崩溃
    cb_msg = CB_MESSAGE(on_message)
    cb_state = CB_STATE(on_state)
    cb_prog = CB_PROGRESS(on_progress)
    cb_done = CB_DONE(on_done)

    if dll.p2p_set_callbacks(node, cb_msg, cb_state, cb_prog, cb_done) != 0:
        print("回调注册失败:", last_error(dll))
        dll.p2p_node_stop(node)
        return

    try:
        while True:
            time.sleep(1)  # 主线程只做保活，事件全在回调线程到达
    except KeyboardInterrupt:
        pass
    finally:
        print("── 统计 ──")
        print(read_json(dll.p2p_get_stats, node))
        # 先清回调再停节点：node_stop 会把句柄从注册表删除，之后再调
        # p2p_set_callbacks 返回 -1 无效。传 None = p2p.h "传 0 不启用" 语义。
        dll.p2p_set_callbacks(node, None, None, None, None)
        dll.p2p_node_stop(node)


if __name__ == "__main__":
    main()
