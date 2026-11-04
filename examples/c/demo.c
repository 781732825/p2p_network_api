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

/* 读 DLL 返回的 JSON，按"负值 = 所需缓冲大小"的约定扩容重取。
 *
 * 这个约定对所有"写入调用方缓冲"的导出都成立（get_stats / diagnose /
 * node_key / group_members / rotate_key …）：返回负值时取 -n 作为所需容量
 * 再调一次。**不能**把负值当错误直接放弃——那会在大 JSON 上静默丢数据。
 *
 * 返回实际写入长度；<0 表示失败（此时 err 缓冲里是原因）。
 */
static int read_json(int64_t node, char *buf, int cap, int use_stats) {
    for (int attempt = 0; attempt < 2; attempt++) {
        int n = use_stats ? p2p_get_stats(node, buf, cap) : p2p_diagnose(node, buf, cap);
        if (n >= 0) return n;
        int need = -n;
        /* 只在"需求值合理且当前缓冲确实不够"时重试一次，避免死循环 */
        if (need <= cap || need > (1 << 20)) return -1;
        char *bigger = (char *)realloc(NULL, (size_t)need); /* 用堆缓冲，不撑爆栈 */
        if (!bigger) return -1;
        int m = use_stats ? p2p_get_stats(node, bigger, need) : p2p_diagnose(node, bigger, need);
        if (m > 0) {
            /* 调用方的 buf 装不下，直接打印（演示里不返回值给上层用） */
            printf("%.*s\n", m, bigger);
            free(bigger);
            return 0;
        }
        free(bigger);
        return -1;
    }
    return -1;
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
    printf("本机 NAT: %d  版本: %d (%s)\n",
           p2p_node_nat(node), p2p_version(), p2p_version_string());

    /* ── 1.2 可选：设置 API secret（在信令服务开启 api_secret 时需要） ──
     *
     * 服务器配置了 api_secret 时，客户端必须提交同一个值才能注册，
     * 否则所有节点都连不上（错误：unauthorized）。默认不需要设置。
     */
    if (getenv("P2P_API_SECRET")) {
        p2p_set_api_secret(getenv("P2P_API_SECRET"));  /* 全局设置，启动节点前更佳 */
        printf("API secret 已设置\n");
    }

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

    /* ── 1.9 固定身份（可选）：同 deviceKey 永远得到同一 ID/KEY ──
     *
     * p2p_node_start 是一次性身份（进程退出即失效）；
     * p2p_node_start_id 由 deviceKey 确定性派生，重装/重启后身份不变。
     * 数据目录里会持久化 state 文件，所以本示例默认用一次性身份，
     * 只在使用者显式指定时演示固定身份（需要重新启动节点）。
     */
    if (getenv("P2P_DEVICE_KEY")) {
        printf("提示: 固定身份需用 p2p_node_start_id 启动，本示例已用 p2p_node_start；\n"
               "      改为 p2p_node_start_id(server, dir, name, deviceKey) 即可。\n");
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

    /* ── 6.1 swarm P2P 加速下载（HTTP 源 + 多节点分块） ──
     *
     * p2p_download_file(node, url, groupKey, outputPath)
     *   - url        原始 HTTP 源地址（必须可访问，作为兜底与首块来源）
     *   - groupKey   群组密钥；非空才有 P2P 加速（它是会话的共享密钥），
     *                空字符串 = 纯 HTTP 下载
     *   - outputPath 落盘路径；重名会自动改名
     *   返回任务句柄（>=0），失败 <0。
     *
     * p2p_download_file_sha(...) 多一个 sha256Hex（可空）：非空时做内容锚定
     *   并整包校验，适合不可信网络；传 NULL 则与上一个函数等价。
     *
     * p2p_download_cancel(task) 取消在途任务（写盘协程随之退出）。
     *   进度与结果通过事件 3（P2P_EV_FILE_PROGRESS）与 4（P2P_EV_FILE_DONE）回报。
     */
    const char *dlURL   = getenv("P2P_DL_URL");
    const char *dlGroup = getenv("P2P_GROUP_KEY");   /* 空 = 纯 HTTP */
    if (dlURL && *dlURL) {
        int64_t task = p2p_download_file(node, dlURL, dlGroup ? dlGroup : "", "downloads/demo.bin");
        if (task >= 0)
            printf("下载任务已提交（句柄 %lld），进度见事件循环\n", (long long)task);
        else {
            char err[1024] = {0};
            p2p_last_error(err, sizeof(err));
            printf("提交下载失败: %s\n", err);
        }
    }

    /* ── 6.2 做种共享：把自己磁盘上的文件发布成 swarm 源 ──
     *
     * p2p_share_file(node, url, groupKey, path) 的返回值与其它函数**不一致**：
     *   0 = 成功，-1 = 失败（不是返回句柄）。错误详情走 p2p_last_error。
     * url 是"其他节点从哪能拿到同一个文件"的 HTTP 地址，必须与 path 内容一致
     *（推荐用 p2p_download_file_sha 的 sha256 做内容锚定）。
     */
    const char *shareURL  = getenv("P2P_SHARE_URL");
    const char *sharePath = getenv("P2P_SHARE_PATH");
    if (shareURL && *shareURL && sharePath && *sharePath) {
        int rc = p2p_share_file(node, shareURL, dlGroup ? dlGroup : "", sharePath);
        if (rc == 0)
            printf("做种已发布: %s\n", sharePath);
        else {
            char err[1024] = {0};
            p2p_last_error(err, sizeof(err));
            printf("做种失败: %s\n", err);
        }
    }

    /* ── 6.3 群组密钥表：允许在运行时增删可用的群组密钥 ──
     *
     * p2p_set_swarm_keys(node, keys_json) 的参数是 JSON 数组文本，
     * 例如 [{"group":"team-a","key":"..."}]；传 "[]" 清空。
     * 返回 0 = 成功。与配置文件里的 swarm_group_keys 等价，但立即生效。
     */
    if (getenv("P2P_SWARM_KEYS_JSON")) {
        if (p2p_set_swarm_keys(node, getenv("P2P_SWARM_KEYS_JSON")) == 0)
            printf("群组密钥表已更新\n");
        else
            printf("群组密钥表更新失败\n");
    }

    /* ── 6.4 群组成员/共享清单查询（群组视角，分页） ──
     *
     * p2p_group_members(node, group, page, size, buf, cap) 返回 JSON 文本长度；
     * 负值 = 所需缓冲大小（与 p2p_node_key 同一约定），按 -n 扩容重取。
     */
    if (dlGroup && *dlGroup) {
        char mbuf[65536];
        int mn = p2p_group_members(node, dlGroup, 1, 100, mbuf, (int)sizeof(mbuf));
        if (mn < 0 && -mn <= (int)sizeof(mbuf)) {
            mn = p2p_group_members(node, dlGroup, 1, 100, mbuf, -mn);
        }
        if (mn > 0) printf("群组成员/清单（JSON，%d 字节）: %.200s...\n", mn, mbuf);
        else        printf("群组查询失败或群组不存在\n");
    }

    /* ── 6.5 下载并发度（进程级全局，影响所有节点的 swarm 下载） ──
     * p2p_set_download_workers(n)：每个下载任务的并发 worker 数，默认 4。
     * 调大能提高单任务吞吐，但会更激进地挤占上传带宽。 */
    if (getenv("P2P_DOWNLOAD_WORKERS"))
        p2p_set_download_workers(atoi(getenv("P2P_DOWNLOAD_WORKERS")));

    /* ── 6.6 回调模式（可选，与轮询二选一，见 examples/python/callbacks_demo.py） ──
     *
     * p2p_set_callbacks(node, ...) 注册回调后由内部协程直接调用，
     * 无需轮询 p2p_poll_event。本示例保持轮询模式以展示事件结构，
     * 回调模式的完整用法见 Python 的 callbacks_demo.py。 */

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

    /* ── 8. 统计 / 诊断 JSON（演示"负值 = 所需大小"的扩容约定） ── */
    char buf[65536];
    printf("── 统计 ──\n");
    int n = read_json(node, buf, (int)sizeof(buf), 1);
    if (n > 0) printf("%.*s\n", n, buf);
    else if (n == 0) { /* 已由 read_json 用堆缓冲打印 */ }
    else printf("(读取统计失败)\n");

    printf("── 诊断 ──\n");
    n = read_json(node, buf, (int)sizeof(buf), 0);
    if (n > 0) printf("%.*s\n", n, buf);
    else if (n == 0) { }
    else printf("(读取诊断失败)\n");

    p2p_close_session(sess);
    p2p_node_stop(node);
    return 0;
}
