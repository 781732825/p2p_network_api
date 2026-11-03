/* 动态加载共享库并逐个核对导出符号（Windows DLL / Linux so / macOS dylib）。
 *
 * 为什么需要运行时核对：scripts/check-abi.py 只做静态文本比对
 * （维护的 p2p.h vs exports_stdcall.c），它能发现"少写了包装"，
 * 但发现不了"产物生成了却加载不了"。
 *
 * 已知的真实事故：cgo 的 c-shared 构建若不加 -ldflags "-s -w"，
 * DWARF 调试段的 VirtualAddress 会超出 SizeOfImage，Windows 直接
 * ERROR_BAD_EXE_FORMAT(193)。此时 PE 头合法、导入表正常、33 个导出
 * 符号全在、文件长度正常——所有静态检查都通过，但宿主一个函数都调不到。
 *
 * 用法：abi_load_check <库路径>
 * 退出码：0 全部符号可解析；1 加载失败或有符号缺失；2 用法错误。
 */

#include <stdint.h>
#include <stdio.h>

#if defined(_WIN32)
#include <windows.h>
typedef HMODULE lib_t;
static lib_t open_lib(const char* path) { return LoadLibraryA(path); }
static void* sym(lib_t h, const char* name) {
    return (void*)(uintptr_t)GetProcAddress(h, name);
}
static void print_open_error(const char* path) {
    DWORD e = GetLastError();
    printf("  加载失败 %s: ERROR %lu", path, (unsigned long)e);
    if (e == 193) {
        /* ERROR_BAD_EXE_FORMAT */
        printf(" (BAD_EXE_FORMAT：PE 结构非法。"
               "c-shared 构建是否漏了 -ldflags \"-s -w\"？)");
    } else if (e == 126) {
        printf(" (MOD_NOT_FOUND：文件不存在或依赖库缺失)");
    }
    printf("\n");
}
static void close_lib(lib_t h) { FreeLibrary(h); }
#else
#include <dlfcn.h>
typedef void* lib_t;
static lib_t open_lib(const char* path) {
    /* 先清空旧错误：dlerror 返回的是"上次失败的原因"，不清会被误用 */
    (void)dlerror();
    return dlopen(path, RTLD_NOW | RTLD_LOCAL);
}
static void* sym(lib_t h, const char* name) { return dlsym(h, name); }
static void print_open_error(const char* path) {
    const char* e = dlerror();
    printf("  加载失败 %s: %s\n", path, e ? e : "(未知)");
}
static void close_lib(lib_t h) { dlclose(h); }
#endif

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
        printf("用法: abi_load_check <库路径>\n");
        return 2;
    }
    const char* path = argv[1];
    lib_t h = open_lib(path);
    if (!h) {
        print_open_error(path);
        return 1;
    }

    int n = (int)(sizeof(kExports) / sizeof(kExports[0]));
    int missing = 0;
    for (int i = 0; i < n; i++) {
        if (!sym(h, kExports[i])) {
            printf("  缺少符号 %s\n", kExports[i]);
            missing++;
        }
    }

    typedef int (*version_fn)(void);
    typedef const char* (*version_str_fn)(void);
    version_fn v = (version_fn)sym(h, "p2p_version");
    version_str_fn vs = (version_str_fn)sym(h, "p2p_version_string");

    printf("  核对 %d 个导出，缺失 %d\n", n, missing);
    if (v) printf("  p2p_version() = %d\n", v());
    if (vs) printf("  p2p_version_string() = %s\n", vs());

    close_lib(h);
    return missing ? 1 : 0;
}
