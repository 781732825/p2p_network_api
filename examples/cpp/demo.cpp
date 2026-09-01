// demo.cpp — C++ 调用 p2p.dll / libp2p.so 演示（轮询模式）。
// 编译:
//   Windows: g++ demo.cpp -o demo.exe -L. -lp2p
//   Linux:   g++ demo.cpp -o demo -L. -lp2p
#include <cstdio>
#include <cstring>
#include <cstdint>
#include <cstddef>
#include <thread>
#include <chrono>
#include <string>
#include "../../cgo/p2p.h"

#ifdef _WIN32
#include <windows.h>
#else
#define Sleep(ms) std::this_thread::sleep_for(std::chrono::milliseconds(ms))
#endif

static std::string last_error(int64_t node) {
    char buf[4096];
    int n = p2p_last_error(buf, sizeof(buf));
    return n >= 0 ? std::string(buf, n) : "(error)";
}

int main(int argc, char** argv) {
    if (argc < 4) {
        printf("用法: demo <服务器地址> <对端ID> <对端KEY>\n");
        return 1;
    }

    int64_t node = p2p_node_start(argv[1], "downloads", "");
    if (node < 0) {
        printf("启动失败: %s\n", last_error(node).c_str());
        return 1;
    }

    char key[64];
    p2p_node_key(node, key, sizeof(key));
    printf("本机 ID : %lld\n", (long long)p2p_node_id(node));
    printf("本机 KEY: %s\n", key);
    printf("本机 NAT: %d\n", p2p_node_nat(node));

    // 连接到对端
    int64_t sess = p2p_connect(node, argv[2], argv[3]);
    if (sess < 0) {
        printf("连接失败:\n%s\n", last_error(node).c_str());
        p2p_node_stop(node);
        return 1;
    }
    printf("连接成功!\n");

    // 发送消息
    p2p_send(sess, "hello from C++", 14);

    // 启动事件轮询线程
    std::thread poll_thread([node]() {
        p2p_event ev;
        while (true) {
            if (p2p_poll_event(node, &ev) == 0) {
                Sleep(20);
                continue;
            }
            switch (ev.ev_type) {
            case P2P_EV_MESSAGE:
                printf("[消息] %.*s\n", ev.data_len, (const char*)ev.data);
                break;
            case P2P_EV_SESSION_STATE:
                printf(ev.num1 == 1 ? "[+] 会话连入\n" : "[-] 会话关闭\n");
                break;
            case P2P_EV_FILE_PROGRESS:
                if (ev.num2 > 0)
                    printf("\r[文件] %.1f%%  %.2f MB/s", ev.num1 * 100.0 / ev.num2, ev.speed / 1024 / 1024);
                break;
            case P2P_EV_FILE_DONE:
                printf(ev.num1 == 1 ? "\n[文件] 完成\n" : "\n[文件] 失败\n");
                break;
            }
        }
    });
    poll_thread.detach();

    // 主线程读取用户输入
    char line[1024];
    while (true) {
        if (!fgets(line, sizeof(line), stdin)) break;
        line[strcspn(line, "\n")] = 0;
        if (strcmp(line, "quit") == 0 || strcmp(line, "exit") == 0) break;

        if (strncmp(line, "sendfile ", 9) == 0) {
            p2p_send_file(sess, line + 9);
        } else {
            p2p_send(sess, line, (int)strlen(line));
        }
    }

    p2p_close_session(sess);
    p2p_node_stop(node);
    return 0;
}