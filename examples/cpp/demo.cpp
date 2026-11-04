// demo.cpp —— C++17 调用 p2p.dll / libp2p.so 完整演示（轮询模式 + RAII 封装）。
// 覆盖：节点启动/停止（RAII 自动清理）、群发、连接、双向消息、确认消息、
//       文件收发进度、统计/诊断 JSON、std::thread 事件轮询。
//
// 编译:
//   Windows: g++ -std=c++17 demo.cpp -o demo.exe -L. -lp2p
//   Linux:   g++ -std=c++17 demo.cpp -o demo -L. -lp2p -pthread
// 运行: demo <服务器地址> <对端ID> <对端KEY> [发送的文件路径]
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <cstdint>
#include <cstddef>
#include <string>
#include <thread>
#include <atomic>
#include <chrono>
#include <vector>
#include "../../cgo/p2p.h"

#ifdef _WIN32
#include <windows.h>
#endif

static std::atomic<bool> g_stop{false};

/* p2p_event ABI 编译期校验（32 位: num3@64 总长80；64 位: num3@72 总长88） */
static_assert(sizeof(void*) == 4 ? offsetof(p2p_event, num3) == 64
                                  : offsetof(p2p_event, num3) == 72,
              "p2p_event.num3 offset mismatch");
static_assert(offsetof(p2p_event, num4) == offsetof(p2p_event, num3) + sizeof(int64_t),
              "p2p_event.num4 offset mismatch");
static_assert(sizeof(p2p_event) == (sizeof(void*) == 4 ? 80 : 88),
              "p2p_event size mismatch");

namespace p2p {

/* 信令 HMAC 密钥（进程级）。服务器配置了 api_secret 时必须一致，
   否则所有节点注册都会 401。要在 p2p_node_start 之前调用。 */
inline void set_api_secret(const std::string& key) { p2p_set_api_secret(key.c_str()); }

/* RAII 节点：析构自动 p2p_node_stop，杜绝泄漏 */
class Node {
public:
    Node(const std::string& server, const std::string& downloadDir,
         const std::string& name) {
        h_ = p2p_node_start(server.c_str(), downloadDir.c_str(), name.c_str());
    }
    /* 固定身份：同 deviceKey 永远得到同一 ID/KEY（重装/重启不变）。
       与上一个构造函数的区别仅此一项，其余完全一致。 */
    Node(const std::string& server, const std::string& downloadDir,
         const std::string& name, const std::string& deviceKey) {
        h_ = p2p_node_start_id(server.c_str(), downloadDir.c_str(), name.c_str(),
                               deviceKey.c_str());
    }
    ~Node() { if (h_ >= 0) p2p_node_stop(h_); }
    Node(const Node&) = delete;
    Node& operator=(const Node&) = delete;

    bool ok() const { return h_ >= 0; }
    int64_t handle() const { return h_; }
    int64_t id() const { return p2p_node_id(h_); }
    std::string key() const {
        char buf[64] = {0};
        int n = p2p_node_key(h_, buf, sizeof(buf));
        if (n < 0) return {};      /* 缓冲不足时可按 -n 扩容重取 */
        return std::string(buf, n);
    }
    int nat() const { return p2p_node_nat(h_); }

    int64_t connect(const std::string& peerId, const std::string& key) const {
        return p2p_connect(h_, peerId.c_str(), key.c_str());
    }
    /* 群发：向全部活动会话发送；返回成功数 */
    int broadcast(const std::string& data) const {
        return p2p_broadcast_message(h_, data.data(), (int)data.size());
    }
    /* 主动断开：close_peer 按对端 ID（十进制文本）断开全部会话（含被连方向）；
       disconnect_all 断开全部会话。节点保持在线。返回关闭数，-1 失败。 */
    int close_peer(const std::string& peerId) const {
        return p2p_close_peer(h_, peerId.c_str());
    }
    int disconnect_all() const { return p2p_disconnect_all(h_); }
    /* 在线换 KEY：ID 不变、服务器连接不断、旧 KEY 立即失效。返回新 KEY，失败返回空。 */
    std::string rotate_key() const {
        std::vector<char> buf(64);
        int n = p2p_rotate_key(h_, buf.data(), (int)buf.size());
        if (n < 0) { /* 负值 = 所需大小，扩容重取一次 */
            buf.resize(-n);
            n = p2p_rotate_key(h_, buf.data(), (int)buf.size());
        }
        return n > 0 ? std::string(buf.data(), n) : std::string();
    }
    /* 节点级上下行限速（字节/秒，0 = 不限）。令牌桶在会话层生效。 */
    void set_upload_limit(int64_t bps) const { p2p_set_upload_limit(h_, bps); }
    void set_download_limit(int64_t bps) const { p2p_set_download_limit(h_, bps); }

    /* ---- swarm：P2P 加速下载 / 做种 / 群组密钥 / 成员查询 ---- */

    /* 下载：groupKey 非空才有 P2P 加速（空 = 纯 HTTP）；sha 非空时内容锚定
       并整包校验。返回任务句柄（>=0），失败 <0。 */
    int64_t download(const std::string& url, const std::string& groupKey,
                     const std::string& out, const std::string& sha = {}) const {
        return sha.empty()
            ? p2p_download_file(h_, url.c_str(), groupKey.c_str(), out.c_str())
            : p2p_download_file_sha(h_, url.c_str(), groupKey.c_str(), out.c_str(), sha.c_str());
    }
    /* 取消在途下载；写盘协程随之退出。 */
    static void download_cancel(int64_t task) { p2p_download_cancel(task); }

    /* 做种共享。注意返回值与其它函数不一致：0 = 成功，-1 = 失败。 */
    bool share_file(const std::string& url, const std::string& groupKey,
                    const std::string& path) const {
        return p2p_share_file(h_, url.c_str(), groupKey.c_str(), path.c_str()) == 0;
    }

    /* 运行时更新群组密钥表（JSON 数组文本，"[]" 清空）。 */
    bool set_swarm_keys(const std::string& keysJson) const {
        return p2p_set_swarm_keys(h_, keysJson.c_str()) == 0;
    }

    /* 群组成员/共享清单（JSON，分页）。返回空串表示失败。 */
    std::string group_members(const std::string& group, int page, int size) const {
        std::vector<char> buf(65536);
        int n = p2p_group_members(h_, group.c_str(), page, size, buf.data(), (int)buf.size());
        if (n < 0 && -n <= (int)buf.size())
            n = p2p_group_members(h_, group.c_str(), page, size, buf.data(), -n);
        return n > 0 ? std::string(buf.data(), n) : std::string();
    }

    /* 进程级下载并发度（影响所有 swarm 下载任务）。 */
    static void set_download_workers(int n) { p2p_set_download_workers(n); }

    /* 群组准入前置校验：加入群组前确认"是否允许我接入"。
       服务器未提供该端点时返回 0（放行）——最终准入判定始终在服务端。
       0 = 可加入；<0 = 被拒，原因写入 err。 */
    int ensure_group(const std::string& groupKey, std::string& err) const {
        std::vector<char> buf(512);
        int rc = p2p_ensure_group(h_, groupKey.c_str(), buf.data(), (int)buf.size());
        if (rc != 0) err.assign(buf.data());
        return rc;
    }

    void stats_json(std::string& out) const { json([&](char* b, int c) { return p2p_get_stats(h_, b, c); }, out); }
    void diagnose_json(std::string& out) const { json([&](char* b, int c) { return p2p_diagnose(h_, b, c); }, out); }

private:
    template <typename FN>
    static void json(FN fn, std::string& out) {
        std::vector<char> buf(65536);
        int n = fn(buf.data(), (int)buf.size());
        if (n < 0) { /* 负值 = 所需大小，扩容重取一次（上限 1MB） */
            int need = -n;
            if (need > 0 && need <= (1 << 20)) {
                buf.resize(need);
                n = fn(buf.data(), (int)buf.size());
            }
        }
        if (n > 0) out.assign(buf.data(), n);
    }
    int64_t h_ = -1;
};

/* RAII 会话：析构自动 p2p_close_session */
class Session {
public:
    explicit Session(int64_t h) : h_(h) {}
    ~Session() { if (h_ >= 0) p2p_close_session(h_); }
    Session(const Session&) = delete;
    Session& operator=(const Session&) = delete;
    bool ok() const { return h_ >= 0; }
    int64_t handle() const { return h_; }
    void send(const std::string& data) const { p2p_send(h_, data.data(), (int)data.size()); }
    bool send_ack(const std::string& data, int timeoutMs) const {
        return p2p_send_with_ack(h_, data.data(), (int)data.size(), timeoutMs) == 0;
    }
    int64_t send_file(const std::string& path) const { return p2p_send_file(h_, path.c_str()); }
private:
    int64_t h_;
};

} // namespace p2p

int main(int argc, char** argv) {
    if (argc < 4) {
        printf("用法: demo <服务器> <对端ID> <对端KEY> [发送的文件路径]\n");
        return 1;
    }

    p2p::Node node(argv[1], "downloads", "");
    if (!node.ok()) {
        char err[8192] = {0};
        p2p_last_error(err, sizeof(err));
        printf("启动失败: %s\n", err);
        return 1;
    }
    printf("本机 ID : %lld\n", (long long)node.id());
    printf("本机 KEY: %s\n", node.key().c_str());
    printf("本机 NAT: %d\n", node.nat());
    printf("框架版本: %d (%s)\n", p2p_version(), p2p_version_string());

    /* 限速示例：设了 P2P_LIMIT_KBPS 才开启（默认不限速） */
    if (const char* lim = getenv("P2P_LIMIT_KBPS"); lim && *lim) {
        int64_t bps = (int64_t)atoll(lim) * 1024;
        node.set_upload_limit(bps);
        node.set_download_limit(bps);
        printf("已限速: %s KB/s（上下行各一）\n", lim);
    }

    /* 群组准入前置校验（可选） */
    const char* groupKey = getenv("P2P_GROUP_KEY");
    if (groupKey && *groupKey) {
        std::string gerr;
        int rc = node.ensure_group(groupKey, gerr);
        printf("群组准入: %s\n", rc == 0 ? "允许接入" : ("被拒 - " + gerr).c_str());
    }

    /* ---- swarm 使用示例 ---- */
    const std::string dlGroup = groupKey ? groupKey : "";
    if (const char* dl = getenv("P2P_DL_URL"); dl && *dl) {
        int64_t task = node.download(dl, dlGroup, "downloads/demo.bin");
        if (task >= 0) printf("下载任务已提交（句柄 %lld），进度见事件循环\n", (long long)task);
        else           printf("提交下载失败\n");
        /* 取消在途任务：p2p::Node::download_cancel(task); */
    }
    if (const char* su = getenv("P2P_SHARE_URL");
        su && *su && getenv("P2P_SHARE_PATH") && *getenv("P2P_SHARE_PATH")) {
        /* 注意 0 = 成功、-1 = 失败 */
        bool okShare = node.share_file(su, dlGroup, getenv("P2P_SHARE_PATH"));
        printf("%s\n", okShare ? "做种已发布" : "做种失败");
    }
    if (const char* kj = getenv("P2P_SWARM_KEYS_JSON"); kj && *kj)
        printf("%s\n", node.set_swarm_keys(kj) ? "群组密钥表已更新" : "群组密钥表更新失败");
    if (const char* w = getenv("P2P_DOWNLOAD_WORKERS"); w && *w)
        p2p::Node::set_download_workers(atoi(w));
    if (!dlGroup.empty()) {
        std::string mj = node.group_members(dlGroup, 1, 100);
        if (!mj.empty()) printf("群组成员/清单（前 200 字节）: %.200s...\n", mj.c_str());
        else             printf("群组查询失败或群组不存在\n");
    }

    p2p::Session sess(node.connect(argv[2], argv[3]));
    if (!sess.ok()) {
        char err[8192] = {0};
        p2p_last_error(err, sizeof(err));
        printf("连接失败:\n%s\n", err);
        return 1;
    }
    printf("连接成功!\n");

    sess.send("hello from C++17");
    printf("确认消息: %s\n", sess.send_ack("ack-required", 5000) ? "已确认" : "超时");
    printf("群发完成: %d 个会话收到\n", node.broadcast("broadcast from C++"));

    /* 主动断开演示：断开全部 → 立即重连回来继续后续流程 */
    printf("主动断开全部会话: %d 个\n", node.disconnect_all());
    p2p::Session sess2(node.connect(argv[2], argv[3]));
    if (!sess2.ok()) {
        char err[8192] = {0};
        p2p_last_error(err, sizeof(err));
        printf("重连失败:\n%s\n", err);
        return 1;
    }
    printf("重连成功!\n");

    /* 在线换 KEY 演示：ID 不变、服务器连接不断 */
    std::string nk = node.rotate_key();
    if (!nk.empty()) printf("KEY 已轮换: 新 KEY=%s（ID 不变）\n", nk.c_str());
    else printf("换 KEY 失败\n");

    if (argc > 4) {
        int64_t fid = sess.send_file(argv[4]);
        if (fid >= 0) printf("文件已提交（ID %lld）\n", (long long)fid);
    }

    /* 事件两种消费方式二选一：
     *   1) 轮询 p2p_poll_event（本示例采用，演示事件结构）
     *   2) 回调 p2p_set_callbacks(node, msgCB, stateCB, progCB, doneCB)
     *      —— 由 SDK 内部协程直接调用，typedef 见 cgo/p2p.h（p2p_cb_message 等四个）；
     *      回调中禁止长时间阻塞。完整示例见 examples/python/callbacks_demo.py。 */

    /* 事件轮询线程 */
    std::thread poller([&] {
        p2p_event ev;
        while (!g_stop.load()) {
            if (p2p_poll_event(node.handle(), &ev) == 0) {
                std::this_thread::sleep_for(std::chrono::milliseconds(20));
                continue;
            }
            switch (ev.ev_type) {
            case P2P_EV_MESSAGE:
                printf("[消息·会话%lld] %.*s\n", (long long)ev.session,
                       ev.data_len, reinterpret_cast<const char*>(ev.data));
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
            default: break;
            }
        }
    });

    /* 运行约 20 秒后优雅退出 */
    for (int i = 0; i < 1000 && !g_stop.load(); i++)
        std::this_thread::sleep_for(std::chrono::milliseconds(20));
    g_stop.store(true);
    if (poller.joinable()) poller.join();

    std::string stats, diag;
    node.stats_json(stats);
    node.diagnose_json(diag);
    printf("── 统计 ──\n%s\n── 诊断 ──\n%s\n", stats.c_str(), diag.c_str());
    return 0;   /* Node/Session 析构自动清理 */
}
