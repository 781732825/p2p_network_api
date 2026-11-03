#include <windows.h>
#include <stdio.h>

/* 动态加载 DLL 并逐个核对导出符号。
 *
 * 为什么需要运行时核对：scripts/check-abi.py 只做静态文本比对
 * （头文件 vs exports_stdcall.c），它能发现"少写了包装"，但发现不了
 * "DLL 生成了却加载不了"。cgo 不加 -s -w 时，DWARF 调试段的 VA
 * 会超出 SizeOfImage，Windows 直接 ERROR_BAD_EXE_FORMAT(193)，
 * 而导出表本身完全正常——静态检查全绿、宿主却一个函数都调不到。
 */

static const char* kExports[] = {
    "p2p_broadcast_message",
    "p2p_close_peer",
    "p2p_close_session",
    "p2p_connect",
    "p2p_diagnose",
    "p2p_disconnect_all",
    "p2p_download_cancel",
    "p2p_download_file",
    "p2p_download_file_sha",
    "p2p_ensure_group",
    "p2p_get_stats",
    "p2p_group_members",
    "p2p_last_error",
    "p2p_node_id",
    "p2p_node_key",
    "p2p_node_nat",
    "p2p_node_start",
    "p2p_node_start_id",
    "p2p_node_stop",
    "p2p_poll_event",
    "p2p_rotate_key",
    "p2p_send",
    "p2p_send_file",
    "p2p_send_with_ack",
    "p2p_set_api_secret",
    "p2p_set_callbacks",
    "p2p_set_download_limit",
    "p2p_set_download_workers",
    "p2p_set_swarm_keys",
    "p2p_set_upload_limit",
    "p2p_share_file",
    "p2p_version",
    "p2p_version_string",
};

int main(int argc, char** argv) {
    if (argc < 2) {
        printf("usage: all_abi.exe <dll>\n");
        return 2;
    }
    HMODULE h = LoadLibraryA(argv[1]);
    if (!h) {
        printf("LoadLibrary failed: %lu\n", (unsigned long)GetLastError());
        return 1;
    }

    int n = (int)(sizeof(kExports) / sizeof(kExports[0]));
    int missing = 0;
    for (int i = 0; i < n; i++) {
        if (!GetProcAddress(h, kExports[i])) {
            printf("  MISSING %s\n", kExports[i]);
            missing++;
        }
    }

    typedef int (*version_fn)(void);
    typedef const char* (*version_str_fn)(void);
    version_fn v = (version_fn)GetProcAddress(h, "p2p_version");
    version_str_fn vs = (version_str_fn)GetProcAddress(h, "p2p_version_string");

    printf("checked %d exports, missing=%d\n", n, missing);
    if (v) printf("p2p_version() = %d\n", v());
    if (vs) printf("p2p_version_string() = %s\n", vs());

    FreeLibrary(h);
    return missing ? 1 : 0;
}
