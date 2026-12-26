// 本目录构建 Windows DLL / Linux so：
//
//	go build -buildmode=c-shared -o p2p.dll ./cgo    （Windows，需 MinGW-w64 gcc）
//	go build -buildmode=c-shared -o libp2p.so ./cgo  （Linux）
//
// 导出 C ABI。事件有两种消费方式：
//  1. 轮询：p2p_poll_event（任何语言都可用，如易语言/Python ctypes）
//  2. 回调：p2p_set_callbacks 注册 C 函数指针（C# P/Invoke 委托等）
//
// 字符串统一 UTF-8。事件内指针仅在下次 p2p_poll_event 前有效。
package main

/*
#include <stdlib.h>
#include <string.h>

// 事件类型
enum {
	P2P_EV_SESSION_STATE = 2, // session=会话句柄, num1=1连入/0断开, text=原因
	P2P_EV_MESSAGE       = 1, // session=会话句柄, data=消息内容
	P2P_EV_FILE_PROGRESS = 3, // file_id, num1=已完成, num2=总大小, speed=B/s
	P2P_EV_FILE_DONE     = 4, // file_id, num1=1成功/0失败, text=错误信息
};

typedef struct {
	int      ev_type;
	long long session;
	long long file_id;
	long long num1;
	long long num2;
	double    speed;
	const char*  text;   // 仅在下次 poll 前有效
	const unsigned char* data; // 同上
	int      data_len;
	long long num3;   // 附加：进度事件=本次下载 P2P 块数
	long long num4;   // 附加：进度事件=本次下载 HTTP 块数
} p2p_event;

typedef void (*p2p_cb_message)(long long session, const char* data, int len);
typedef void (*p2p_cb_state)(long long session, int connected, const char* text);
typedef void (*p2p_cb_progress)(long long session, long long file_id, long long done, long long total, double speed);
typedef void (*p2p_cb_done)(long long session, long long file_id, int ok, const char* text);

// cgo 不能直接调用 C 函数指针，经由这些静态包装调用
static void c_call_message(p2p_cb_message cb, long long s, const char* d, int l) { cb(s, d, l); }
static void c_call_state(p2p_cb_state cb, long long s, int c, const char* t) { cb(s, c, t); }
static void c_call_progress(p2p_cb_progress cb, long long s, long long f, long long d, long long t, double sp) { cb(s, f, d, t, sp); }
static void c_call_done(p2p_cb_done cb, long long s, long long f, int ok, const char* t) { cb(s, f, ok, t); }
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"p2p/pkg/api"
	"p2p/pkg/buildinfo"
	"p2p/pkg/session"
	"p2p/pkg/swarm"
	"p2p/pkg/wire"
)

// ---------- 句柄表 ----------

var (
	regMu    sync.Mutex
	nextH    int64
	nodes    = map[int64]*cgoNode{}
	sessions = map[int64]*cgoSession{}
	tasks    = map[int64]*cgoTask{}
	lastErr  atomic.Value // string
)

func setErr(err error) int64 {
	if err == nil {
		lastErr.Store("")
		return 0
	}
	lastErr.Store(err.Error())
	return -1
}

func errText() string {
	if v, ok := lastErr.Load().(string); ok {
		return v
	}
	return ""
}

type cgoNode struct {
	h         int64
	node      *api.Node
	evCh      chan *evData
	lastEv    *evData // poll 指针有效性保证
	lastText  *C.char // poll 事件 text 的 null 结尾副本（Go string 不以 0 结尾，需复制）
	mu        sync.Mutex
	cbMsg     C.p2p_cb_message
	cbState   C.p2p_cb_state
	cbProg    C.p2p_cb_progress
	cbDone    C.p2p_cb_done
	stopped   bool // node_stop 已发起：emit 停止入队/回调（防宿主侧 use-after-free）
	stoppedMu sync.Mutex
	cbWG      sync.WaitGroup // 在途 emit 计数：node_stop 必须等其归零后再删句柄
	sessions  map[int64]*cgoSession
}

type cgoSession struct {
	h    int64
	node *cgoNode
	sess *session.Session
}

// cgoTask 一个下载任务句柄（p2p_download_file 返回值）。
type cgoTask struct {
	h    int64
	node *cgoNode
	fk   string
	task *swarm.DownloadTask
}

type evData struct {
	typ    int32
	sessH  int64
	fileID int64
	num1   int64
	num2   int64
	num3   int64
	num4   int64
	speed  float64
	text   string
	data   []byte
}

// wireSession 把会话事件桥接到节点事件队列/回调（主动与被动会话共用）。
func (n *cgoNode) wireSession(sess *session.Session, sh int64) {
	sess.OnMessage(func(msg []byte) {
		n.emit(&evData{typ: C.P2P_EV_MESSAGE, sessH: sh, data: append([]byte(nil), msg...)})
	})
	sess.OnFileProgress(func(p session.FileProgress) {
		n.emit(&evData{typ: C.P2P_EV_FILE_PROGRESS, sessH: sh, fileID: int64(p.FileID), num1: p.Done, num2: p.Total, speed: p.Speed, text: p.Name})
	})
	sess.OnFileDone(func(r session.FileResult) {
		ok := int64(0)
		text := r.Err
		if r.OK {
			ok = 1
			text = r.Name // 成功时显示文件名
		}
		n.emit(&evData{typ: C.P2P_EV_FILE_DONE, sessH: sh, fileID: int64(r.FileID), num1: ok, text: text})
	})
	sess.OnClosed(func(err error) {
		n.emit(&evData{typ: C.P2P_EV_SESSION_STATE, sessH: sh, num1: 0, text: fmt.Sprint(err)})
		regMu.Lock()
		delete(n.sessions, sh)
		delete(sessions, sh)
		regMu.Unlock()
	})
}

func (n *cgoNode) emit(ev *evData) {
	// 事件在任意网络/分发协程触发：Go panic 会直接中止宿主进程（易语言/
	// Python/C# 等无法感知）。锁内无 panic 路径（C 调用前已 Unlock），就地吞掉。
	defer func() { _ = recover() }()
	// 同步屏障：node_stop 会先等待所有在途 emit 结束，再释放句柄并删表，
	// 杜绝回调执行期间宿主侧释放对象造成的 use-after-free。
	n.stoppedMu.Lock()
	if n.stopped {
		n.stoppedMu.Unlock()
		return
	}
	n.cbWG.Add(1)
	n.stoppedMu.Unlock()
	defer n.cbWG.Done()
	n.mu.Lock()
	switch ev.typ {
	case C.P2P_EV_MESSAGE:
		if n.cbMsg != nil {
			cb, h, d := n.cbMsg, ev.sessH, ev.data
			n.mu.Unlock()
			var p *C.char
			if len(d) > 0 {
				p = (*C.char)(unsafe.Pointer(&d[0]))
			}
			C.c_call_message(cb, C.longlong(h), p, C.int(len(d)))
			return
		}
	case C.P2P_EV_FILE_PROGRESS:
		if n.cbProg != nil {
			cb, h, fid, n1, n2, sp := n.cbProg, ev.sessH, ev.fileID, ev.num1, ev.num2, ev.speed
			n.mu.Unlock()
			C.c_call_progress(cb, C.longlong(h), C.longlong(fid), C.longlong(n1), C.longlong(n2), C.double(sp))
			return
		}
	case C.P2P_EV_FILE_DONE:
		if n.cbDone != nil {
			cb, h, fid, ok, text := n.cbDone, ev.sessH, ev.fileID, ev.num1, ev.text
			n.mu.Unlock()
			var p *C.char
			if text != "" {
				p = C.CString(text) // 同步回调：复制补 0，调用后即释放
				C.c_call_done(cb, C.longlong(h), C.longlong(fid), C.int(ok), p)
				C.free(unsafe.Pointer(p))
				return
			}
			C.c_call_done(cb, C.longlong(h), C.longlong(fid), C.int(ok), nil)
			return
		}
	case C.P2P_EV_SESSION_STATE:
		if n.cbState != nil {
			cb, h, connected, text := n.cbState, ev.sessH, ev.num1, ev.text
			n.mu.Unlock()
			var p *C.char
			if text != "" {
				p = C.CString(text)
				C.c_call_state(cb, C.longlong(h), C.int(connected), p)
				C.free(unsafe.Pointer(p))
				return
			}
			C.c_call_state(cb, C.longlong(h), C.int(connected), nil)
			return
		}
	}
	n.mu.Unlock()
	// 无对应回调：进入轮询队列（满则丢最旧）
	select {
	case n.evCh <- ev:
	default:
		select {
		case <-n.evCh:
		default:
		}
		select {
		case n.evCh <- ev:
		default:
		}
	}
}

// ---------- 导出函数 ----------

// p2p_node_start 启动节点（阻塞完成注册/登录/NAT 检测，约 1-2 秒）。
// name 为设备名（传 "" 则自动取主机名）。身份为一次性临时身份：每次启动自动注册获得新 ID/KEY。
// 返回节点句柄；负数表示失败，用 p2p_last_error 取错误文本。
//
//export p2p_node_start_impl
func p2p_node_start_impl(server, downloadDir, name *C.char) (ret C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	cfg := api.Config{
		Server:      C.GoString(server),
		DownloadDir: C.GoString(downloadDir),
		Name:        C.GoString(name),
		Logf:        func(string, ...any) {},
	}
	node, err := api.StartNode(cfg)
	if err != nil {
		return C.longlong(setErr(err))
	}
	cn := registerCgoNode(node)
	return C.longlong(cn.h)
}

// registerCgoNode 把节点登入句柄表并接线入站会话回调。
// 所有启动入口（p2p_node_start / p2p_node_start_id）必须经过这里，
// 否则被动连入的会话不会产生任何事件（OnMessage/SESSION_STATE 全部丢失）。
func registerCgoNode(node *api.Node) *cgoNode {
	regMu.Lock()
	nextH++
	h := nextH
	cn := &cgoNode{h: h, node: node, evCh: make(chan *evData, 1024), sessions: map[int64]*cgoSession{}}
	nodes[h] = cn
	regMu.Unlock()

	node.OnSession(func(sess *session.Session) {
		regMu.Lock()
		nextH++
		sh := nextH
		cs := &cgoSession{h: sh, node: cn, sess: sess}
		cn.sessions[sh] = cs
		sessions[sh] = cs
		regMu.Unlock()

		cn.wireSession(sess, sh)
		cn.emit(&evData{typ: C.P2P_EV_SESSION_STATE, sessH: sh, num1: 1, text: sess.Remote().String()})
	})
	return cn
}

// p2p_node_id 返回节点数字 ID。
//
//export p2p_node_id_impl
func p2p_node_id_impl(h C.longlong) (ret C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return C.longlong(setErr(fmt.Errorf("bad node handle")))
	}
	return C.longlong(n.node.ID())
}

// p2p_node_key 复制 KEY 到调用方缓冲（UTF-8），返回长度；缓冲不足返回负的需求长度。
//
//export p2p_node_key_impl
func p2p_node_key_impl(h C.longlong, buf *C.char, cap0 C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return C.int(setErr(fmt.Errorf("bad node handle")))
	}
	k := n.node.Key()
	if len(k)+1 > int(cap0) {
		return -C.int(len(k) + 1)
	}
	C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(unsafe.StringData(k)), C.size_t(len(k)))
	*(*byte)(unsafe.Add(unsafe.Pointer(buf), len(k))) = 0
	return C.int(len(k))
}

// p2p_node_nat 返回 NAT 类型代码（见 wire 包常量）。
//
//export p2p_node_nat_impl
func p2p_node_nat_impl(h C.longlong) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return -1
	}
	return C.int(n.node.NATType())
}

// p2p_connect 发起连接（同步阻塞，最长约 15 秒）。
// 成功返回会话句柄，失败返回负数（打洞失败时 p2p_last_error 含完整诊断报告）。
//
//export p2p_connect_impl
func p2p_connect_impl(nodeH C.longlong, peerID *C.char, key *C.char) (ret C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(nodeH)]
	regMu.Unlock()
	if n == nil {
		return C.longlong(setErr(fmt.Errorf("bad node handle")))
	}
	var id uint64
	if _, err := fmt.Sscanf(C.GoString(peerID), "%d", &id); err != nil {
		return C.longlong(setErr(fmt.Errorf("bad peer id")))
	}
	sess, report, err := n.node.Connect(uint32(id), C.GoString(key))
	if err != nil {
		msg := err.Error()
		if report != nil {
			msg = report.String()
		}
		return C.longlong(setErr(fmt.Errorf("%s", msg)))
	}
	// OnSession（registerCgoNode 注册）对主动 Connect 的会话同样触发并已建立
	// 会话句柄 + wireSession；此处再注册会双重句柄/双份事件。
	if cs := n.lookupSessionBySess(sess); cs != nil {
		return C.longlong(cs.h)
	}
	regMu.Lock()
	nextH++
	sh := nextH
	cs := &cgoSession{h: sh, node: n, sess: sess}
	n.sessions[sh] = cs
	sessions[sh] = cs
	regMu.Unlock()
	// 关键：主动会话同样要接线事件（否则消息/进度事件永远进不了轮询队列）
	n.wireSession(sess, sh)
	return C.longlong(sh)
}

// lookupSessionBySess 按底层会话查找已注册的会话句柄（OnSession 已接线时复用，
// 防止主动 Connect 路径双重注册同一会话）。
func (n *cgoNode) lookupSessionBySess(sess *session.Session) *cgoSession {
	regMu.Lock()
	defer regMu.Unlock()
	for _, cs := range n.sessions {
		if cs.sess == sess {
			return cs
		}
	}
	return nil
}

// p2p_send 发送消息（传输级可靠）。
//
//export p2p_send_impl
func p2p_send_impl(sessH C.longlong, data *C.char, length C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	cs := sessions[int64(sessH)]
	regMu.Unlock()
	if cs == nil {
		return C.int(setErr(fmt.Errorf("bad session handle")))
	}
	payload := C.GoBytes(unsafe.Pointer(data), length)
	if err := cs.sess.SendMessage(payload); err != nil {
		return C.int(setErr(err))
	}
	return C.int(len(payload))
}

// p2p_send_file 发送文件（异步）。返回文件 ID（=通道号），负数失败。
//
//export p2p_send_file_impl
func p2p_send_file_impl(sessH C.longlong, path *C.char) (ret C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	cs := sessions[int64(sessH)]
	regMu.Unlock()
	if cs == nil {
		return C.longlong(setErr(fmt.Errorf("bad session handle")))
	}
	fid, err := cs.sess.SendFile(C.GoString(path))
	if err != nil {
		return C.longlong(setErr(err))
	}
	return C.longlong(fid)
}

// p2p_close_session 关闭会话。
//
//export p2p_close_session_impl
func p2p_close_session_impl(sessH C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
		}
	}()

	regMu.Lock()
	cs := sessions[int64(sessH)]
	regMu.Unlock()
	if cs != nil {
		cs.sess.Close()
	}
}

// p2p_close_peer 断开与指定对端（数字 ID，十进制字符串）的全部会话。
// 返回关闭的会话数；节点句柄无效返回 -1。被动连入的会话同样会被关闭。
//
//export p2p_close_peer_impl
func p2p_close_peer_impl(h C.longlong, peerID *C.char) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil || peerID == nil {
		return C.int(setErr(fmt.Errorf("bad node handle or peer id")))
	}
	var id uint64
	if _, err := fmt.Sscanf(C.GoString(peerID), "%d", &id); err != nil {
		return C.int(setErr(err))
	}
	return C.int(n.node.DisconnectPeer(uint32(id)))
}

// p2p_disconnect_all 断开当前全部会话。返回关闭的会话数；节点句柄无效返回 -1。
// 只关会话，节点继续运行，之后仍可 p2p_connect / 被连入。
//
//export p2p_disconnect_all_impl
func p2p_disconnect_all_impl(h C.longlong) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return -1
	}
	return C.int(n.node.DisconnectAll())
}

// p2p_rotate_key 在线更换本机 KEY（ID 不变、服务器连接不断）。新 KEY 写入 buf
// （UTF-8），返回长度；缓冲不足返回负的需求值；失败返回 -1（错误见 p2p_last_error）。
//
//export p2p_rotate_key_impl
func p2p_rotate_key_impl(h C.longlong, buf *C.char, cap0 C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return -1
	}
	newKey, err := n.node.RotateKey()
	if err != nil {
		return C.int(setErr(err))
	}
	if len(newKey)+1 > int(cap0) {
		return -C.int(len(newKey) + 1)
	}
	C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(unsafe.StringData(newKey)), C.size_t(len(newKey)))
	*(*byte)(unsafe.Add(unsafe.Pointer(buf), len(newKey))) = 0
	return C.int(len(newKey))
}

// p2p_node_stop 停止节点。返回前先清空回调注册并同步等待在途回调排空：
// Close 之后 session.shutdown 的 go cb(err) 仍会异步触发——若宿主在
// p2p_node_stop 返回后立即释放宿主侧对象，迟到的回调就是 use-after-free。
//
//export p2p_node_stop_impl
func p2p_node_stop_impl(h C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n != nil {
		// 0. 标记停止：emit 立即拒绝新事件（回调与轮询队列都不再进）
		n.stoppedMu.Lock()
		n.stopped = true
		n.stoppedMu.Unlock()
		// 1. 先清回调：此后 emit 不再调用任何 C 函数指针（nil 判断跳过调用）
		n.mu.Lock()
		n.cbMsg = nil
		n.cbState = nil
		n.cbProg = nil
		n.cbDone = nil
		n.mu.Unlock()
		// 2. 关节点（内部会触发最后一批 SESSION_STATE 事件，但回调已清空，
		//    事件只会进 evCh 被丢弃）；随后等待所有在途 emit 返回（同步屏障，
		//    替代此前不可靠的 300ms sleep，杜绝回调 use-after-free）。
		n.node.Close()
		n.cbWG.Wait()
		// 3. 释放 poll 指针契约内的内存并从注册表移除
		n.mu.Lock()
		if n.lastText != nil {
			C.free(unsafe.Pointer(n.lastText))
			n.lastText = nil
		}
		n.mu.Unlock()
		regMu.Lock()
		delete(nodes, int64(h))
		// 清理该节点名下的会话句柄
		for sh, cs := range sessions {
			if cs.node == n {
				delete(sessions, sh)
			}
		}
		regMu.Unlock()
	}
}

// p2p_poll_event 轮询一个事件。返回 1=取到，0=无事件。
// 事件中的 text/data 指针在下次 poll 前有效。
// 注意：必须单线程轮询（text 指针保活到下一次 poll，多线程并发 poll 会
// use-after-free）；多宿主线程请自行串行化到单一轮询线程。
//
//export p2p_poll_event_impl
func p2p_poll_event_impl(h C.longlong, ev *C.p2p_event) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return 0
	}
	var e *evData
	select {
	case e = <-n.evCh:
	default:
		return 0
	}
	ev.ev_type = C.int(e.typ)
	ev.session = C.longlong(e.sessH)
	ev.file_id = C.longlong(e.fileID)
	ev.num1 = C.longlong(e.num1)
	ev.num2 = C.longlong(e.num2)
	ev.num3 = C.longlong(e.num3)
	ev.num4 = C.longlong(e.num4)
	ev.speed = C.double(e.speed)
	// text 必须以 0 结尾（const char* 约定）：Go string 无结尾符，
	// 复制到 C 缓冲，指针保活到下一次 poll（与文档约定一致）
	n.mu.Lock()
	if n.lastText != nil {
		C.free(unsafe.Pointer(n.lastText))
		n.lastText = nil
	}
	if e.text != "" {
		n.lastText = C.CString(e.text)
		ev.text = n.lastText
	} else {
		ev.text = nil // 必须清除：否则易语言缓冲里残留上一条事件已释放的指针（读出乱码）
	}
	// data 同理：持有引用直到下一次 poll
	n.lastEv = e
	n.mu.Unlock()
	if len(e.data) > 0 {
		ev.data = (*C.uchar)(unsafe.Pointer(&e.data[0]))
		ev.data_len = C.int(len(e.data))
	} else {
		ev.data = nil
		ev.data_len = 0
	}
	return 1
}

// p2p_set_callbacks 注册回调（任一可传 0 表示不启用）。
// 回调在 SDK 内部协程触发，请勿在回调中执行长时间阻塞操作。
//
//export p2p_set_callbacks_impl
func p2p_set_callbacks_impl(h C.longlong, msgCB C.p2p_cb_message, stateCB C.p2p_cb_state, progCB C.p2p_cb_progress, doneCB C.p2p_cb_done) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return C.int(setErr(fmt.Errorf("bad node handle")))
	}
	n.mu.Lock()
	n.cbMsg = msgCB
	n.cbState = stateCB
	n.cbProg = progCB
	n.cbDone = doneCB
	n.mu.Unlock()
	return 0
}

// p2p_last_error 取最近一次错误文本（UTF-8），返回长度。
//
//export p2p_last_error_impl
func p2p_last_error_impl(buf *C.char, cap0 C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	msg := errText()
	if len(msg)+1 > int(cap0) {
		return -C.int(len(msg) + 1)
	}
	C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(unsafe.StringData(msg)), C.size_t(len(msg)))
	*(*byte)(unsafe.Add(unsafe.Pointer(buf), len(msg))) = 0
	return C.int(len(msg))
}

// p2p_version 返回协议版本号（= wire.ProtocolVersion，不在此处重定义）。
//
// 语义：宿主据此判断与当前库是否讲同一个协议，**不是**发行版本号。
// 发行版本见 p2p_version_string()。
//
//export p2p_version_impl
func p2p_version_impl() C.int { return C.int(wire.ProtocolVersion) }

var versionStr *C.char

// p2p_version_string 返回版本/构建信息（静态字符串，调用方不得释放）。
//
//export p2p_version_string_impl
func p2p_version_string_impl() *C.char { return versionStr }

func init() {
	// 不复用硬编码版本号：发行版本与协议版本均来自唯一真源，
	// 否则升级发布版本时这里会静默滞后（上一处就硬编码了 "p2p/1.2"）。
	versionStr = C.CString(fmt.Sprintf("p2p/%s proto=%d %s/%s %s",
		buildinfo.Version, wire.ProtocolVersion, runtime.GOOS, runtime.GOARCH, runtime.Version()))
}

// ═══════ 补齐导出 ═══════

// p2p_send_with_ack 发送消息并等待对端应用级回执（阻塞）。
// 返回 0=成功，-1=超时/失败。
//
//export p2p_send_with_ack_impl
func p2p_send_with_ack_impl(h C.longlong, data *C.char, length C.int, timeoutMs C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	cs := sessions[int64(h)]
	regMu.Unlock()
	if cs == nil {
		return C.int(setErr(fmt.Errorf("bad session handle")))
	}
	payload := C.GoBytes(unsafe.Pointer(data), length)
	if err := cs.sess.SendMessageWithAck(payload, time.Duration(timeoutMs)*time.Millisecond); err != nil {
		return C.int(setErr(err))
	}
	return 0
}

// p2p_broadcast_message 向本节点当前所有已建立会话的连接群发消息（传输级可靠）。
// 返回发送成功数；无活动会话返回 0；节点句柄无效返回 -1。
//
//export p2p_broadcast_message_impl
func p2p_broadcast_message_impl(nodeH C.longlong, data *C.char, length C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(nodeH)]
	regMu.Unlock()
	if n == nil || n.node == nil {
		return C.int(setErr(fmt.Errorf("bad node handle")))
	}
	payload := C.GoBytes(unsafe.Pointer(data), length)
	sent, err := n.node.BroadcastMessage(payload)
	if err != nil {
		return C.int(setErr(err))
	}
	return C.int(sent)
}

// p2p_download_file 发起 P2P 加速下载（异步）。
// url = HTTP 源地址；groupKey = 群组密钥；outputPath = 输出文件。
// 进度通过 P2P_EV_FILE_PROGRESS / P2P_EV_FILE_DONE 事件回报。
// 返回下载任务句柄；负数失败。
//
// startDownload 启动下载任务并登记句柄（供 p2p_download_file / _sha 共用）。
func startDownload(h C.longlong, url, groupKey, outputPath, sha256Hex string) C.longlong {
	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return C.longlong(setErr(fmt.Errorf("bad node handle")))
	}
	fk := swarm.FileKey(sha256Hex)
	var task *swarm.DownloadTask // 先声明后赋值：事件回调里要读任务展示名
	task = &swarm.DownloadTask{
		URL:        url,
		GroupKey:   groupKey,
		OutputPath: outputPath,
		SHA256:     sha256Hex,
		NodeID:     n.node.ID(),
		// 进度/完成事件（此前改造任务句柄时丢失，导致 DLL 侧下载无任何进度/完成事件）
		// 事件 text 带原始文件名（清单登记名 → URL 文件名 → 本地输出名）
		OnProgress: func(p swarm.DownloadProgress) {
			n.emit(&evData{typ: C.P2P_EV_FILE_PROGRESS, sessH: 0, fileID: 0,
				num1: p.DoneBytes, num2: p.TotalBytes,
				num3: int64(p.P2PChunks), num4: int64(p.HTTPChunks),
				speed: p.Speed, text: task.DisplayName()})
		},
		OnComplete: func(err error) {
			ok := int64(0)
			text := task.DisplayName() // 原始文件名（清单登记名优先）
			if text == "" {
				text = fk
			}
			if err != nil {
				text = fmt.Sprintf("%s: %v", text, err) // 失败原因带给调用方
			} else {
				ok = 1
			}
			n.emit(&evData{typ: C.P2P_EV_FILE_DONE, sessH: 0, fileID: 0, num1: ok, text: text})
		},
	}
	regMu.Lock()
	nextH++
	taskH := nextH
	ct := &cgoTask{h: taskH, node: n, fk: fk, task: task}
	tasks[taskH] = ct
	regMu.Unlock()

	go func() {
		defer func() {
			regMu.Lock()
			delete(tasks, taskH)
			regMu.Unlock()
		}()
		if err := n.node.DownloadFile(task); err != nil {
			// 仅启动阶段失败写入 lastErr（中途失败的原因已由 FILE_DONE
			// 事件 text 携带，写入会顶掉调用方最近一次操作的错误信息）
			if task.Progress().DoneBytes == 0 {
				setErr(err)
			}
		}
	}()

	// 稍候确认启动错误（清单查询/HTTP HEAD 失败会快速返回）：
	// 轮询至多 500ms，失败即刻返回而非固定等待
	deadline := time.Now().Add(500 * time.Millisecond)
	for task.State() == "running" && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if st := task.State(); st == "error" {
		regMu.Lock()
		delete(tasks, taskH)
		regMu.Unlock()
		return C.longlong(setErr(fmt.Errorf("download: %v", task.Err())))
	}
	// 初始 0% 进度事件：让调用方立即看到"已开始"（快源可能在两次轮询间就完成）
	n.emit(&evData{typ: C.P2P_EV_FILE_PROGRESS, sessH: 0, fileID: 0,
		num1: 0, num2: 1, speed: 0, text: fk})
	return C.longlong(taskH)
}

// p2p_set_api_secret_impl 设置信令 HMAC 密钥（须在节点启动前调用；
// 与服务器 config.json 的 api_secret 一致时，信令自动携带防篡改+防重放信封）。
//
//export p2p_set_api_secret_impl
func p2p_set_api_secret_impl(key *C.char) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
		}
	}()

	api.SetDefaultAPISecret(C.GoString(key))
}

// p2p_node_start_id 启动节点（设备身份由 deviceKey 文本确定性派生）。
// 同一 deviceKey 文本永远得到同一 ID/KEY：服务器重启、换机重装后重新注册即恢复原身份。
// deviceKey 传空则退化为 p2p_node_start 的随机一次性身份。
//
//export p2p_node_start_id_impl
func p2p_node_start_id_impl(server, downloadDir, name, deviceKey *C.char) (ret C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	cfg := api.Config{
		Server:      C.GoString(server),
		DownloadDir: C.GoString(downloadDir),
		Name:        C.GoString(name),
		DeviceKey:   C.GoString(deviceKey),
		Logf:        func(string, ...any) {},
	}
	node, err := api.StartNode(cfg)
	if err != nil {
		return C.longlong(setErr(err))
	}
	cn := registerCgoNode(node)
	return C.longlong(cn.h)
}

// p2p_download_file 发起 P2P 加速下载（异步，不校验整包哈希）。
// 返回下载任务句柄（用于 p2p_download_cancel）；进度/结果经事件回报。
//
//export p2p_download_file_impl
func p2p_download_file_impl(h C.longlong, url, groupKey, outputPath *C.char) (ret C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	return startDownload(h, C.GoString(url), C.GoString(groupKey), C.GoString(outputPath), "")
}

// p2p_download_file_sha 带 SHA256 发起下载（内容锚定：同一 URL 不同内容互不污染；
// 留空则以服务器上最新的同 URL 文件为准）。返回任务句柄。
//
//export p2p_download_file_sha_impl
func p2p_download_file_sha_impl(h C.longlong, url, groupKey, outputPath, sha256Hex *C.char) (ret C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	return startDownload(h, C.GoString(url), C.GoString(groupKey), C.GoString(outputPath), C.GoString(sha256Hex))
}

// p2p_download_cancel 取消下载任务。
//
//export p2p_download_cancel_impl
func p2p_download_cancel_impl(taskH C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
		}
	}()

	regMu.Lock()
	ct := tasks[int64(taskH)]
	regMu.Unlock()
	if ct != nil {
		ct.task.Cancel()
	}
}

// p2p_share_file 把本地文件做种共享（登记到 tracker，其他节点可从本机 P2P 拉块）。
// fileKey 内容锚定（自动计算整文件 SHA-256）。
//
//export p2p_share_file_impl
func p2p_share_file_impl(h C.longlong, url, groupKey, path *C.char) (ret C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return C.longlong(setErr(fmt.Errorf("bad node handle")))
	}
	if err := n.node.ShareFile(C.GoString(url), C.GoString(groupKey), C.GoString(path)); err != nil {
		return C.longlong(setErr(err)) // -1，错误文本经 p2p_last_error 获取
	}
	setErr(nil) // 0 = 成功
	return 0
}

// p2p_set_upload_limit 设置 P2P 上传限速（字节/秒，0 = 不限速）。
//
//export p2p_set_upload_limit_impl
func p2p_set_upload_limit_impl(h C.longlong, bps C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n != nil {
		n.node.SetUploadLimit(int64(bps))
	}
}

// p2p_set_download_limit 设置 P2P 下载限速（字节/秒，0 = 不限速）。
//
//export p2p_set_download_limit_impl
func p2p_set_download_limit_impl(h C.longlong, bps C.longlong) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n != nil {
		n.node.SetDownloadLimit(int64(bps))
	}
}

// p2p_set_swarm_keys 设置 swarm 群组密钥（JSON 数组格式，如 ["key1","key2"]）。
// 设置后立即向 tracker 申报群组归属，管理台设备表“群组”列即时可见。
//
//export p2p_set_swarm_keys_impl
func p2p_set_swarm_keys_impl(h C.longlong, keysJSON *C.char) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return C.int(setErr(fmt.Errorf("bad node handle")))
	}
	var keys []string
	if err := json.Unmarshal([]byte(C.GoString(keysJSON)), &keys); err != nil {
		return C.int(setErr(err))
	}
	n.node.SetSwarmGroupKeys(keys)
	return 0
}

// p2p_group_members 查询群组成员（在线用户名称 + 身份 ID），分页。
// group = 群组名/群组密钥；page 从 1 起（默认 1）；size 每页数量（1~100，默认/最大 100）。
// 结果 JSON 写入 buf：
//
//	{"group":"xx","page":1,"size":100,"total":N,"pages":P,
//	 "members":[{"id":123,"name":"设备名","online":true}]}
//
// 返回长度；缓冲不足返回负的需求值；节点无效返回 -1（错误文本经 p2p_last_error）。
//
//export p2p_group_members_impl
func p2p_group_members_impl(h C.longlong, group *C.char, page C.int, size C.int, buf *C.char, cap0 C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return -1
	}
	data, err := n.node.GroupMembers(C.GoString(group), int(page), int(size))
	if err != nil {
		return C.int(setErr(err))
	}
	if len(data)+1 > int(cap0) {
		return -C.int(len(data) + 1)
	}
	C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(unsafe.StringData(string(data))), C.size_t(len(data)))
	*(*byte)(unsafe.Add(unsafe.Pointer(buf), len(data))) = 0
	return C.int(len(data))
}

// p2p_ensure_group_impl 确认群组已在服务器登记（加入前的前置校验）。
// 返回 0 = 已登记可加入；负数 = 错误码已写入 errBuf；正数 = 无法判定（放行）。
//
//export p2p_ensure_group_impl
func p2p_ensure_group_impl(h C.longlong, group *C.char, errBuf *C.char, cap0 C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			writeErrBuf(errBuf, cap0, fmt.Sprintf("internal panic: %v", r))
			_ = setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()
	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		err := fmt.Errorf("invalid node handle")
		writeErrBuf(errBuf, cap0, err.Error())
		return C.int(setErr(err))
	}
	if err := n.node.EnsureGroup(C.GoString(group)); err != nil {
		writeErrBuf(errBuf, cap0, err.Error())
		return C.int(setErr(err))
	}
	setErr(nil)
	if errBuf != nil && cap0 > 0 {
		*errBuf = 0
	}
	return 0
}

// writeErrBuf 按 p2p.h 契约把错误文本写入调用方 errBuf（截断且保证 NUL 结尾）。
func writeErrBuf(buf *C.char, cap0 C.int, msg string) {
	if buf == nil || cap0 <= 0 {
		return
	}
	n := int(cap0) - 1
	if len(msg) > n {
		msg = msg[:n]
	}
	if len(msg) > 0 {
		C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(unsafe.StringData(msg)), C.size_t(len(msg)))
	}
	*(*byte)(unsafe.Add(unsafe.Pointer(buf), len(msg))) = 0
}

// p2p_set_download_workers 设置 P2P 下载默认并发拉取协程数（1~64，0 = 恢复默认 4）。
// 多 peer 并行分块下载；作用于之后创建的下载任务（任务未单独指定 Workers 时生效）。
//
//export p2p_set_download_workers_impl
func p2p_set_download_workers_impl(n C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
		}
	}()

	swarm.SetDefaultDownloadWorkers(int(n))
}

// p2p_get_stats 取会话统计的可读文本（UTF-8，分节 + 换行的多行报告）。
// 返回长度；缓冲不足返回负的需求值。
//
//export p2p_get_stats_impl
func p2p_get_stats_impl(h C.longlong, buf *C.char, cap0 C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return -1
	}
	stats := n.node.StatsString()
	if len(stats)+1 > int(cap0) {
		return -C.int(len(stats) + 1)
	}
	C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(unsafe.StringData(stats)), C.size_t(len(stats)))
	*(*byte)(unsafe.Add(unsafe.Pointer(buf), len(stats))) = 0
	return C.int(len(stats))
}

// p2p_diagnose 运行自检诊断（JSON 格式写入 buf）。
// 返回长度；缓冲不足返回负的需求值。
//
//export p2p_diagnose_impl
func p2p_diagnose_impl(h C.longlong, buf *C.char, cap0 C.int) (ret C.int) {
	defer func() {
		if r := recover(); r != nil {
			setErr(fmt.Errorf("internal panic: %v", r))
			ret = -1
		}
	}()

	regMu.Lock()
	n := nodes[int64(h)]
	regMu.Unlock()
	if n == nil {
		return -1
	}
	rep := n.node.Diagnose()
	data, _ := json.Marshal(rep)
	if len(data)+1 > int(cap0) {
		return -C.int(len(data) + 1)
	}
	C.memcpy(unsafe.Pointer(buf), unsafe.Pointer(&data[0]), C.size_t(len(data)))
	*(*byte)(unsafe.Add(unsafe.Pointer(buf), len(data))) = 0
	return C.int(len(data))
}

func main() {
	// c-shared 入口，不使用
}
