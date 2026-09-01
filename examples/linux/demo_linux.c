// demo_linux.c — Linux 平台加载 libp2p.so 的 C 示例（轮询模式）。
// 编译（见同目录 Makefile）: gcc demo_linux.c -o demo_c -L. -lp2p -I../../cgo
// 运行: ./demo_c <服务器地址> <对端ID> <对端KEY>
//       （或 LD_LIBRARY_PATH=<so目录> ./demo_c ...）
#include <stdio.h>
#include <string.h>
#include <stdint.h>
#include <stddef.h>
#include <signal.h>
#include "../../cgo/p2p.h"
#include <unistd.h>

static volatile sig_atomic_t g_stop = 0;
static void on_sigint(int sig) { (void)sig; g_stop = 1; }

/* 64 位 Linux 布局断言：num3@72 num4@80 总长 88 */
_Static_assert(offsetof(p2p_event, num3) == 72, "p2p_event.num3 offset");
_Static_assert(offsetof(p2p_event, num4) == 80, "p2p_event.num4 offset");
_Static_assert(sizeof(p2p_event) == 88, "p2p_event size");

static int64_t g_node = 0;

static void poll_events(void) {
    p2p_event ev;
    while (p2p_poll_event(g_node, &ev) == 1) {
        switch (ev.ev_type) {
        case P2P_EV_MESSAGE:
            printf("[消息·会话%lld] %.*s\n", (long long)ev.session,
                   ev.data_len, (const char *)ev.data);
            break;
        case P2P_EV_SESSION_STATE:
            printf(ev.num1 == 1 ? "[+] 会话连入: %s\n" : "[-] 会话关闭: %s\n",
                   ev.text ? ev.text : "");
            break;
        case P2P_EV_FILE_PROGRESS:
            if (ev.num2 > 0)
                printf("\r[文件] %s %.1f%% %.2f MB/s (P2P块:%lld HTTP块:%lld)",
                       ev.text ? ev.text : "", ev.num1 * 100.0 / ev.num2,
                       ev.speed / 1024 / 1024, (long long)ev.num3, (long long)ev.num4);
            break;
        case P2P_EV_FILE_DONE:
            printf(ev.num1 == 1 ? "\n[文件] 完成: %s\n" : "\n[文件] 失败: %s\n",
                   ev.text ? ev.text : "");
            break;
        default:
            break;
        }
    }
}

int main(int argc, char **argv) {
    if (argc < 4) {
        printf("用法: demo_c <服务器地址> <对端ID> <对端KEY>\n");
        printf("示例: ./demo_c 127.0.0.1:9000 12345678 mykey12\n");
        return 1;
    }
    signal(SIGINT, on_sigint);

    g_node = p2p_node_start(argv[1], "downloads", "");
    if (g_node < 0) {
        char err[8192];
        p2p_last_error(err, sizeof(err));
        printf("启动失败: %s\n", err);
        return 1;
    }

    char key[64] = {0};
    p2p_node_key(g_node, key, sizeof(key));
    printf("本机 ID : %lld\n", (long long)p2p_node_id(g_node));
    printf("本机 KEY: %s\n", key);
    printf("本机 NAT: %d\n", p2p_node_nat(g_node));
    printf("等待连入或连接对端（Ctrl+C 退出）...\n");
    printf("  被连：把上面的 ID/KEY 告诉对方即可\n");
    printf("  主动连：本示例启动即进入轮询循环；如需主动连接请用 demo（Windows 示例）或 Go/Python 示例\n");

    /* 主循环：轮询事件直到 Ctrl+C */
    while (!g_stop) {
        poll_events();
        usleep(20000); /* 20ms */
    }

    printf("\n正在退出...\n");
    p2p_node_stop(g_node);
    return 0;
}
