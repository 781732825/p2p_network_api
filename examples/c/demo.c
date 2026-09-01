// demo.c —— C 语言调用 libp2p.so / p2p.dll 演示（轮询模式）。
// 编译: gcc demo.c -o demo -L. -lp2p
#include <stdio.h>
#include <string.h>
#include <stdint.h>
#include <stddef.h>
#include "../../cgo/p2p.h"
#ifdef _WIN32
#include <windows.h>
#else
#include <unistd.h>
#define Sleep(ms) usleep((ms) * 1000)
#endif

#if INTPTR_MAX == INT32_MAX
_Static_assert(offsetof(p2p_event, num3) == 64, "p2p_event.num3 offset");
_Static_assert(offsetof(p2p_event, num4) == 72, "p2p_event.num4 offset");
_Static_assert(sizeof(p2p_event) == 80, "p2p_event size");
#else
_Static_assert(offsetof(p2p_event, num3) == 72, "p2p_event.num3 offset");
_Static_assert(offsetof(p2p_event, num4) == 80, "p2p_event.num4 offset");
_Static_assert(sizeof(p2p_event) == 88, "p2p_event size");
#endif

int main(int argc, char **argv) {
    if (argc < 4) {
        printf("用法: demo <服务器> <对端ID> <对端KEY>\n");
        return 1;
    }
    int64_t node = p2p_node_start(argv[1], "downloads", "");
    if (node < 0) { printf("启动失败\n"); return 1; }
    char key[64];
    p2p_node_key(node, key, sizeof(key));
    printf("本机 ID : %lld\n", (long long)p2p_node_id(node));
    printf("本机 KEY: %s\n", key);
    printf("本机 NAT: %d\n", p2p_node_nat(node));

    int64_t sess = p2p_connect(node, argv[2], argv[3]);
    if (sess < 0) {
        char err[8192];
        p2p_last_error(err, sizeof(err));
        printf("连接失败:\n%s\n", err);
        p2p_node_stop(node);
        return 1;
    }
    printf("连接成功!\n");
    p2p_send(sess, "hello from C", 12);

    p2p_event ev;
    for (int i = 0; i < 500; i++) {
        while (p2p_poll_event(node, &ev) == 1) {
            switch (ev.ev_type) {
            case P2P_EV_MESSAGE:
                printf("[消息] %.*s\n", ev.data_len, (const char *)ev.data);
                break;
            case P2P_EV_SESSION_STATE:
                printf(ev.num1 == 1 ? "[+] 会话连入\n" : "[-] 会话关闭\n");
                break;
            case P2P_EV_FILE_DONE:
                printf(ev.num1 == 1 ? "[文件] 完成\n" : "[文件] 失败\n");
                break;
            }
        }
#ifdef _WIN32
        Sleep(20);
#else
        usleep(20000);
#endif
    }
    p2p_close_session(sess);
    p2p_node_stop(node);
    return 0;
}
