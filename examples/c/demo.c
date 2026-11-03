// demo.c —— C 语言调用 p2p.dll / libp2p.so 完整演示（轮询模式）。
// 覆盖：节点启动（含 DeviceKey 固定身份）、群发、连接、双向消息、确认消息、
//       文件收发进度、下载、限速、统计/诊断 JSON。
//
// 编译:
//   Windows: gcc demo.c -o demo.exe -L. -lp2p          （p2p-windows-amd64.dll 同目录）
//   Linux:   gcc demo.c -o demo -L. -lp2p              （libp2p.so 同目录，见 examples/linux）
// 运行: demo <服务器地址> <对端ID> <对端KEY> [发送的文件路径]
#include <stdio.h>
#include <string.h>
#include <stdint.h>
#include <stddef.h>
#include <stdlib.h>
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

static int64_t g_node = 0;

/* 读 DLL 返回的 JSON：缓冲不足时返回负值=所需大小，自动扩容重取 */
static int read_json(int64_t node, char *buf, int cap, int use_stats) {
    int n = use_stats ? p2p_get_stats(node, buf, cap) : p2p_diagnose(node, buf, cap);
    if (n < 0 && -n > cap && -n <= (1 << 20)) { /* 扩容一次重取（上限 1MB） */
        return -2; /* 简化演示：固定 64KB 足够，标记溢出即可 */
    }
    return n;
}

int main(int argc, char **argv) {
    if (argc < 4) {
        printf("用法: demo <服务器> <对端ID> <对端KEY> [发送的文件路径]\n");
        return 1;
    }

    /* ── 1. 启动节点（身份一次性：每次启动新 ID/KEY） ── */
    int64_t node = p2p_node_start(argv[1], "downloads", "");
    if (node < 0) {
        char err[8192];
        p2p_last_error(err, sizeof(err));
        printf("启动失败: %s\n", err);
        return 1;
    }
    g_node = node;

    char key[64] = {0};
    p2p_node_key(node, key, sizeof(key));
    printf("本机 ID : %lld\n", (long long)p2p_node_id(node));
    printf("本机 KEY: %s\n", key);
    printf("本机 NAT: %d  版本: %s\n", p2p_node_nat(node), p2p_version_string());

    /* ── 1.5 群组准入前置校验（可选；不设环境变量时跳过） ──
     *
     * p2p_ensure_group 在加入群组前向服务器确认"这个群组是否允许我接入"。
     * 服务器未提供该端点时返回 0（放行）——最终准入判定始终在服务端，
     * 这里只是让客户端尽早拿到可读的拒绝原因，而不是等到握手失败。
     *
     * 返回：0 = 可加入；<0 = 错误已写入 errBuf（群组不存在 / 已禁用）。
     */
    const char *groupKey = getenv("P2P_GROUP_KEY");
    if (groupKey && *groupKey) {
        char gerr[512] = {0};
        int grc = p2p_ensure_group(node, groupKey, gerr, sizeof(gerr));
        if (grc == 0)
            printf("群组准入: 允许接入\n");
        else
            printf("群组准入: 被拒（%d）: %s\n", grc, gerr);
    }

    /* ── 2. 连接对端（验证+打洞+握手，同步阻塞） ── */
    int64_t sess = p2p_connect(node, argv[2], argv[3]);
    if (sess < 0) {
        char err[8192];
        p2p_last_error(err, sizeof(err));
        printf("连接失败:\n%s\n", err);
        p2p_node_stop(node);
        return 1;
    }
    printf("连接成功! 会话句柄 %lld\n", (long long)sess);

    /* ── 3. 发消息：传输级可靠 / 应用级确认 ── */
    p2p_send(sess, "hello from C", 12);
    if (p2p_send_with_ack(sess, "ack-required msg", 16, 5000) == 0)
        printf("确认消息：对方已确认\n");
    else
        printf("确认消息：超时\n");

    /* ── 4. 群发：向本节点全部活动会话统一发送 ── */
    int sent = p2p_broadcast_message(node, "broadcast from C", 16);
    printf("群发完成: %d 个会话收到\n", sent);

    /* ── 5. 发文件（异步；进度/结果走事件 3/4） ── */
    if (argc > 4) {
        int64_t fid = p2p_send_file(sess, argv[4]);
        if (fid >= 0)
            printf("文件已提交（ID %lld）\n", (long long)fid);
        else
            printf("发送文件失败\n");
    }

    /* ── 6. 限速（0 = 不限） ── */
    p2p_set_upload_limit(node, 0);
    p2p_set_download_limit(node, 0);

    /* ── 6.5 主动断开演示：按对端 ID 断开全部会话 / 断开全部会话 ──
       p2p_close_peer(node, "123456")   断开与指定对端的全部会话（含被连方向），
                                        返回关闭数，-1 失败；
       p2p_disconnect_all(node)         断开全部会话（节点保持在线，仍可连接/被连入）。
       对端会收到 BYE 并触发其会话关闭回调；这里演示后立刻重连回来继续后续流程。 */
    int closed = p2p_disconnect_all(node);
    printf("主动断开全部会话: %d 个\n", closed);
    sess = p2p_connect(node, argv[2], argv[3]);
    if (sess < 0) {
        char err[8192];
        p2p_last_error(err, sizeof(err));
        printf("重连失败:\n%s\n", err);
        p2p_node_stop(node);
        return 1;
    }
    printf("重连成功! 会话句柄 %lld\n", (long long)sess);

    /* ── 6.6 在线换 KEY（ID 不变、服务器连接不断、旧 KEY 立即失效） ── */
    char newkey[64] = {0};
    int kn = p2p_rotate_key(node, newkey, sizeof(newkey));
    if (kn > 0)
        printf("KEY 已轮换: 新 KEY=%s（ID 不变）\n", newkey);
    else if (kn < 0 && -kn <= (int)sizeof(newkey))
        printf("KEY 缓冲不足，需要 %d 字节\n", -kn);
    else
        printf("换 KEY 失败\n");

    /* ── 7. 事件轮询主循环（消息/会话状态/文件进度/完成） ── */
    p2p_event ev;
    for (int i = 0; i < 1000; i++) {   /* 约 20 秒 */
        while (p2p_poll_event(node, &ev) == 1) {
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
                    printf("\r[文件] %.1f%% %.2f MB/s (P2P:%lld HTTP:%lld)",
                           ev.num1 * 100.0 / ev.num2, ev.speed / 1024 / 1024,
                           (long long)ev.num3, (long long)ev.num4);
                break;
            case P2P_EV_FILE_DONE:
                printf(ev.num1 == 1 ? "\n[文件] 完成: %s\n" : "\n[文件] 失败: %s\n",
                       ev.text ? ev.text : "");
                break;
            default:
                break;
            }
        }
#ifdef _WIN32
        Sleep(20);
#else
        usleep(20000);
#endif
    }

    /* ── 8. 统计 / 诊断 JSON ── */
    char buf[65536];
    int n = p2p_get_stats(node, buf, sizeof(buf));
    if (n > 0) printf("── 统计 ──\n%.*s\n", n, buf);
    n = p2p_diagnose(node, buf, sizeof(buf));
    if (n > 0) printf("── 诊断 ──\n%.*s\n", n, buf);

    p2p_close_session(sess);
    p2p_node_stop(node);
    return 0;
}
