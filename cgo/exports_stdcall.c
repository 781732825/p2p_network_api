// 导出壳层：对 Go 实现（//export p2p_*_impl，cdecl）做二次导出。
// 32 位 Windows 下声明为 __stdcall —— 易语言/VB/Delphi 等宿主的 DLL 调用
// 固定按 stdcall 清栈，直接调 cdecl 函数会报"调用DLL命令后发现堆栈错误"。
// 其余平台按默认约定导出同名符号，ABI 不变。
// 386 构建需配合 -Wl,--kill-at 去掉 stdcall 符号的 @N 装饰，
// 使 GetProcAddress("p2p_xxx") 命中本文件的包装函数。
#include "_cgo_export.h"

#if defined(_WIN32) && !defined(_WIN64)
#define P2PEX __declspec(dllexport) __stdcall
#elif defined(_WIN32)
#define P2PEX __declspec(dllexport)
#else
#define P2PEX
#endif

P2PEX int p2p_version(void) { return p2p_version_impl(); }

P2PEX char *p2p_version_string(void) { return p2p_version_string_impl(); }

P2PEX long long p2p_node_start(char *server, char *downloadDir, char *name) {
	return p2p_node_start_impl(server, downloadDir, name);
}

P2PEX void p2p_set_api_secret(char *key) { p2p_set_api_secret_impl(key); }

P2PEX long long p2p_node_start_id(char *server, char *downloadDir, char *name, char *deviceKey) {
	return p2p_node_start_id_impl(server, downloadDir, name, deviceKey);
}

P2PEX void p2p_node_stop(long long h) { p2p_node_stop_impl(h); }

P2PEX long long p2p_node_id(long long h) { return p2p_node_id_impl(h); }

P2PEX int p2p_node_key(long long h, char *buf, int cap0) {
	return p2p_node_key_impl(h, buf, cap0);
}

P2PEX int p2p_node_nat(long long h) { return p2p_node_nat_impl(h); }

P2PEX long long p2p_connect(long long h, char *peerID, char *key) {
	return p2p_connect_impl(h, peerID, key);
}

P2PEX int p2p_send(long long h, char *data, int len) {
	return p2p_send_impl(h, data, len);
}

P2PEX int p2p_send_with_ack(long long h, char *data, int len, int timeoutMs) {
	return p2p_send_with_ack_impl(h, data, len, timeoutMs);
}

P2PEX int p2p_broadcast_message(long long node, char *data, int len) {
	return p2p_broadcast_message_impl(node, data, len);
}

P2PEX long long p2p_send_file(long long h, char *path) {
	return p2p_send_file_impl(h, path);
}

P2PEX long long p2p_download_file(long long h, char *url, char *groupKey, char *outputPath) {
	return p2p_download_file_impl(h, url, groupKey, outputPath);
}

P2PEX long long p2p_download_file_sha(long long h, char *url, char *groupKey,
				      char *outputPath, char *sha256Hex) {
	return p2p_download_file_sha_impl(h, url, groupKey, outputPath, sha256Hex);
}

P2PEX void p2p_download_cancel(long long taskH) { p2p_download_cancel_impl(taskH); }

P2PEX long long p2p_share_file(long long h, char *url, char *groupKey, char *path) {
	return p2p_share_file_impl(h, url, groupKey, path);
}

P2PEX void p2p_set_upload_limit(long long h, long long bps) {
	p2p_set_upload_limit_impl(h, bps);
}

P2PEX void p2p_set_download_limit(long long h, long long bps) {
	p2p_set_download_limit_impl(h, bps);
}

P2PEX int p2p_set_swarm_keys(long long h, char *keysJSON) {
	return p2p_set_swarm_keys_impl(h, keysJSON);
}

P2PEX int p2p_ensure_group(long long h, char *groupKey, char *errBuf, int cap0) {
	return p2p_ensure_group_impl(h, groupKey, errBuf, cap0);
}

P2PEX int p2p_group_members(long long h, char *group, int page, int size, char *buf, int cap0) {
	return p2p_group_members_impl(h, group, page, size, buf, cap0);
}

P2PEX void p2p_set_download_workers(int n) { p2p_set_download_workers_impl(n); }

P2PEX void p2p_close_session(long long h) { p2p_close_session_impl(h); }

P2PEX int p2p_close_peer(long long h, char *peerID) {
	return p2p_close_peer_impl(h, peerID);
}

P2PEX int p2p_disconnect_all(long long h) { return p2p_disconnect_all_impl(h); }

P2PEX int p2p_rotate_key(long long h, char *buf, int cap0) {
	return p2p_rotate_key_impl(h, buf, cap0);
}

P2PEX int p2p_poll_event(long long h, p2p_event *ev) {
	return p2p_poll_event_impl(h, ev);
}

P2PEX int p2p_set_callbacks(long long h, p2p_cb_message msg, p2p_cb_state st,
			    p2p_cb_progress prog, p2p_cb_done done) {
	return p2p_set_callbacks_impl(h, msg, st, prog, done);
}

P2PEX int p2p_get_stats(long long h, char *buf, int cap0) {
	return p2p_get_stats_impl(h, buf, cap0);
}

P2PEX int p2p_diagnose(long long h, char *buf, int cap0) {
	return p2p_diagnose_impl(h, buf, cap0);
}

P2PEX int p2p_last_error(char *buf, int cap0) {
	return p2p_last_error_impl(buf, cap0);
}
