/* p2p.h — P2P 框架 DLL/so 的 C 接口头文件（稳定 public header）。
 *
 * 构建产物目录下的 go 自动生成头仅供核对（*.generated.h）；本文件是
 * 人工维护的稳定版，供 C/C++/C#/Python 消费方直接引用。
 *
 * 事件消费两种方式：
 *   1. 轮询：p2p_poll_event（任何语言）
 *   2. 回调：p2p_set_callbacks 注册 C 函数指针
 *
 * 约定：字符串统一 UTF-8；事件内 text/data 指针仅在下次 p2p_poll_event 前有效；
 * 回调在 SDK 内部协程触发，禁止在回调中长时间阻塞。
 *
 * 调用约定：
 *   - p2p-windows-386.dll（32 位）：全部公开导出为 __stdcall（易语言/VB/Delphi/C# 默认约定）
 *   - p2p-windows-amd64.dll（64 位）/ libp2p.so：默认约定（x64 仅一种约定）
 *   C/C++ 声明请统一加 P2P_CALL 宏（本头文件已自动定义），如：
 *       P2P_CALL int64_t p2p_node_start(const char *server, ...);
 *
 * 公开符号全部是 p2p_*。p2p_*_impl 是 cgo 内部桥接符号，不属于公开 ABI。
 */

#ifndef P2P_H
#define P2P_H

#include <stdint.h>

#if defined(_WIN32) && !defined(_WIN64)
#define P2P_CALL __stdcall
#else
#define P2P_CALL
#endif

#ifdef __cplusplus
extern "C" {
#endif

/* 事件类型 */
enum {
    P2P_EV_MESSAGE       = 1, /* session=会话句柄, data=消息内容 */
    P2P_EV_SESSION_STATE = 2, /* session=会话句柄, num1=1连入/0断开, text=原因 */
    P2P_EV_FILE_PROGRESS = 3, /* file_id, num1=已完成, num2=总大小, speed=B/s */
    P2P_EV_FILE_DONE     = 4, /* file_id, num1=1成功/0失败, text=错误信息 */
};

/* 轮询事件结构。
 * Windows 32 位布局：ev_type@0 session@8 file_id@16 num1@24 num2@32
 *                     speed@40 text@48 data@52 data_len@56 num3@64 num4@72，总长 80。
 * 64 位布局：ev_type@0 session@8 file_id@16 num1@24 num2@32 speed@40
 *            text@48 data@56 data_len@64 num3@72 num4@80，总长 88。
 * num3/num4 为尾部追加字段（向后兼容）：仅进度事件使用，= 本次下载 P2P 块数 / HTTP 块数。
 * 字段顺序必须与 cgo preamble 及各语言示例保持一致。 */
typedef struct {
    int      ev_type;
    int64_t  session;
    int64_t  file_id;
    int64_t  num1;
    int64_t  num2;
    double   speed;
    const char *text;               /* 仅在下次 poll 前有效（保证 0 结尾） */
    const unsigned char *data;      /* 同上 */
    int      data_len;
    int64_t  num3;                  /* 进度事件：P2P 已取块数 */
    int64_t  num4;                  /* 进度事件：HTTP 兜底已取块数 */
} p2p_event;

/* 回调函数指针类型 */
typedef void (*p2p_cb_message)(int64_t session, const char *data, int len);
typedef void (*p2p_cb_state)(int64_t session, int connected, const char *text);
typedef void (*p2p_cb_progress)(int64_t session, int64_t file_id,
                                int64_t done, int64_t total, double speed);
typedef void (*p2p_cb_done)(int64_t session, int64_t file_id, int ok, const char *text);

/* 生命周期 */
int P2P_CALL p2p_version(void);                      /* 协议版本（= wire.ProtocolVersion，非发行版本号） */
const char* P2P_CALL p2p_version_string(void);             /* 版本/构建信息（不得释放） */
int64_t P2P_CALL p2p_node_start(const char *server,      /* 启动节点（阻塞 1-2s）；<0 失败 */
                         const char *downloadDir,  /* 身份一次性（内存），每次启动注册新 ID/KEY */
                         const char *name);        /* 设备名，传 "" 自动取主机名 */
void    P2P_CALL p2p_set_api_secret(const char *key); /* 信令 HMAC 密钥；启动节点前调用，与服务器 api_secret 一致 */
int64_t P2P_CALL p2p_node_start_id(const char *server, const char *downloadDir,
                                   const char *name, const char *deviceKey); /* 设备标识派生固定身份；deviceKey 可空=随机一次性身份 */
void P2P_CALL p2p_node_stop(int64_t node);
int64_t P2P_CALL p2p_node_id(int64_t node);
int P2P_CALL p2p_node_key(int64_t node, char *buf, int cap);   /* 返回长度；不足返回负的需求值 */
int P2P_CALL p2p_node_nat(int64_t node);             /* NAT 类型代码（见 wire.NATxxx） */

/* 连接与传输 */
int64_t P2P_CALL p2p_connect(int64_t node, const char *peerId, const char *key); /* 同步阻塞 ≤15s+10s；<0 失败 */
int P2P_CALL p2p_send(int64_t session, const char *data, int len);   /* 传输级可靠 */
int P2P_CALL p2p_send_with_ack(int64_t session, const char *data, int len, int timeout_ms); /* 应用级确认 */
int P2P_CALL p2p_broadcast_message(int64_t node, const char *data, int len); /* 向全部已建立会话群发；返回成功数，无会话=0，坏句柄<0 */
int64_t P2P_CALL p2p_send_file(int64_t session, const char *path);       /* 异步；返回文件 ID */
int64_t P2P_CALL p2p_download_file(int64_t node, const char *url, const char *groupKey, const char *outputPath);
int64_t P2P_CALL p2p_download_file_sha(int64_t node, const char *url, const char *groupKey,
                                       const char *outputPath, const char *sha256Hex); /* SHA256 可空；非空=内容锚定并整包校验 */
void    P2P_CALL p2p_download_cancel(int64_t taskH);   /* 取消下载任务 */
int64_t P2P_CALL p2p_share_file(int64_t node, const char *url, const char *groupKey,
                                const char *path); /* 做种共享；0=成功 -1=失败（错误见 p2p_last_error）*/
void P2P_CALL p2p_set_upload_limit(int64_t node, int64_t bps);
void P2P_CALL p2p_set_download_limit(int64_t node, int64_t bps);
int P2P_CALL p2p_set_swarm_keys(int64_t node, const char *keys_json);
/* 确认群组已在服务器登记（加入前的前置校验）。0 = 可加入；<0 = 错误已写入 errBuf。
 * 服务器未提供该端点时返回 0（放行）——最终准入判定始终在服务端。 */
int     P2P_CALL p2p_ensure_group(int64_t node, const char *groupKey, char *errBuf, int cap);

int P2P_CALL p2p_group_members(int64_t node, const char *group, int page, int size, char *buf, int cap);
void P2P_CALL p2p_set_download_workers(int workers);
void P2P_CALL p2p_close_session(int64_t session);
int P2P_CALL p2p_close_peer(int64_t node, const char *peerId); /* 断开与对端全部会话；返回关闭数 -1=失败 */
int P2P_CALL p2p_disconnect_all(int64_t node);                 /* 断开全部会话（节点继续运行）；返回关闭数 */
int P2P_CALL p2p_rotate_key(int64_t node, char *buf, int cap); /* 在线换 KEY（ID 不变）；写新 KEY 返回长度，不足返回负需求值 */

/* 事件 */
int P2P_CALL p2p_poll_event(int64_t node, p2p_event *ev);          /* 1=取到 0=无 */
int P2P_CALL p2p_set_callbacks(int64_t node,                       /* 传 0 表示不启用该回调 */
                       p2p_cb_message msgCB,
                       p2p_cb_state stateCB,
                       p2p_cb_progress progCB,
                       p2p_cb_done doneCB);
int P2P_CALL p2p_get_stats(int64_t node, char *buf, int cap);
int P2P_CALL p2p_diagnose(int64_t node, char *buf, int cap);
int P2P_CALL p2p_last_error(char *buf, int cap);

#ifdef __cplusplus
}
#endif
#endif /* P2P_H */
