package session

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"p2p/pkg/rudp"
	"p2p/pkg/wire"
)

// 文件通道协议：发送方写 [CtrlFileHeader 帧][原始文件字节流][FIN]。
// 接收方读文件头后回 RESUME_AT（断点偏移），流式接收、实时哈希，完成后回 FILE_RESULT。
// .p2ppart 与 .p2ppart.meta 共同支撑断点续传。

const (
	fileChunkSize  = 256 << 10
	fileMetaSuffix = ".p2ppart.meta"
	filePartSuffix = ".p2ppart"
)

type fileHeader struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type fileMeta struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type progState struct {
	last      time.Time
	lastBytes int64
}

// ---------- 发送方 ----------

// SendFile 发送文件（异步）。返回通道号（即文件 ID）。
// 进度经 OnFileProgress，结果经 OnFileDone 回调。
// 立即返回通道号：整文件哈希/头部/断点协商全部在后台进行
// （此前大文件哈希会同步阻塞调用方数十秒）；打开/校验类错误同样经
// OnFileDone(失败) 回调而非返回值。
func (s *Session) SendFile(path string) (uint16, error) {
	// 与 SendMessage 同一道闸：群组会话（免设备 KEY）不得传文件。
	if s.Group() != "" {
		return 0, errGroupSessionNotForUser
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	f, err := os.Open(abs)
	if err != nil {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		_ = f.Close()
		return 0, errors.New("p2p: not a regular file")
	}
	ch, err := s.allocChannel()
	if err != nil {
		_ = f.Close()
		return 0, err
	}
	conn := s.getConn(ch)
	if conn == nil {
		_ = f.Close()
		// getConn 返回 nil 有两种原因：会话已关闭，或通道数已达上限
		// （maxConnsPerSession）。此前一律报 "session closed"——
		// 通道耗尽的人会去查会话状态，方向完全错。
		select {
		case <-s.closed:
			return 0, errors.New("p2p: session closed")
		default:
			return 0, fmt.Errorf("p2p: 通道数已达上限 %d，无法发起文件传输", maxConnsPerSession())
		}
	}
	go s.sendFileSession(ch, conn, f, abs, st)
	return ch, nil
}

// sendFileSession 发送前置阶段（哈希 → header → 断点协商）+ 发送循环，独立协程执行。
func (s *Session) sendFileSession(ch uint16, conn *rudp.Conn, f *os.File, abs string, st os.FileInfo) {
	name := filepath.Base(abs)
	prepFail := func(msg string) {
		s.releaseFileChannel(ch)
		_ = f.Close() // 前置失败不会进入 sendFileLoop（那里有 defer Close），在此补上
		s.fmu.Lock()
		delete(s.sendFiles, ch)
		s.fmu.Unlock()
		if cb := s.getFileDone(); cb != nil {
			res := FileResult{FileID: ch, Name: name, OK: false, Err: msg}
			s.dispatch(func() { cb(res) })
		}
	}
	s.logf("计算文件 SHA-256: %s (%d 字节)", name, st.Size())
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		prepFail("hash: " + err.Error())
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		prepFail("seek: " + err.Error())
		return
	}
	sum := hex.EncodeToString(h.Sum(nil))

	// 先注册断点等待再发 header：否则接收方的 CtrlResumeAt 可能先于注册
	// 到达被丢弃，发送方按 offset=0 重发而接收方已 Seek——数据整体错位
	// 结果通道必须与断点通道**同时、且在发 header 之前**注册。
	//
	// 为什么不能等到发完数据再注册：空文件（size=0）时接收方没有数据可读，
	// 它在断点协商阶段就会走完校验并发出 CtrlFileResult。若发送方此时还没
	// 注册 pendingResult，control.go 的 CtrlFileResult 分支只在 `!ok` 时
	// 降级走 resumeCh，**成功结果被直接丢弃**——发送方随后干等到 5 分钟超时，
	// 报"空文件完成回调超时"。
	//
	// 实测：`TestSendFileEmptyFile` 约 1/15 概率失败；非空文件不受影响
	//（接收方必然要等数据，注册总是先完成）。
	var offset int64
	rch := make(chan resumeResp, 1)
	rres := make(chan FileResult, 1)
	s.fmu.Lock()
	s.resumeCh[ch] = rch
	s.pendingResult[ch] = rres
	s.fmu.Unlock()

	defer func() {
		s.fmu.Lock()
		delete(s.resumeCh, ch)
		// 结果到达时 control.go 已删过一次；这里只兜底未到达的情况
		if s.pendingResult[ch] == rres {
			delete(s.pendingResult, ch)
		}
		s.fmu.Unlock()
	}()

	hdr := fileHeader{Name: name, Size: st.Size(), SHA256: sum}
	hb, _ := json.Marshal(&hdr)
	if _, err := conn.Write(marshalCtrl(&FrameCtrl{Type: CtrlFileHeader, Payload: hb})); err != nil {
		prepFail("send header: " + err.Error())
		return
	}

	// 等接收方决定断点。RESUME_AT 走可靠控制通道，丢包时需重传，RTO 上限 3s——
	// 超时绝不能默认 offset=0：接收方已按其断点 Seek，从头发送会造成数据整体错位
	// 且 SHA 必败。改为重发 header 触发接收方重走断点协商（幂等），重发有上限：
	// 接收方拒绝/本地失败时不会回 RESUME_AT，无限等待会泄漏协程与文件句柄。
	offset = -1
	for retries := 0; offset < 0; retries++ {
		if retries >= 3 {
			s.fmu.Lock()
			delete(s.resumeCh, ch)
			s.fmu.Unlock()
			prepFail("resume negotiation: no answer after 3 header resends (peer rejected or offline)")
			return
		}
		select {
		case r := <-rch:
			if r.rejectMsg != "" {
				s.fmu.Lock()
				delete(s.resumeCh, ch)
				s.fmu.Unlock()
				prepFail("文件被接收方拒绝: " + r.rejectMsg)
				return
			}
			offset = r.off
		case <-time.After(30 * time.Second):
			if _, err := conn.Write(marshalCtrl(&FrameCtrl{Type: CtrlFileHeader, Payload: hb})); err != nil {
				prepFail("resend header: " + err.Error())
				return
			}
		case <-s.closed:
			prepFail("session closed")
			return
		}
	}
	s.fmu.Lock()
	delete(s.resumeCh, ch)
	s.fmu.Unlock()
	if offset < 0 || offset > st.Size() {
		offset = 0
	}
	if offset > 0 {
		s.logf("文件 %s 断点续传: 从 %d/%d 字节继续", hdr.Name, offset, st.Size())
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		prepFail("seek: " + err.Error())
		return
	}

	sf := &fileSend{id: ch, name: hdr.Name, path: abs, size: st.Size(), sent: offset, prog: progState{last: time.Now()}}
	s.fmu.Lock()
	s.sendFiles[ch] = sf
	s.fmu.Unlock()

	s.sendFileLoop(sf, conn, f, sum, rres)
}

type fileSend struct {
	id   uint16
	name string
	path string // 本地完整路径（自动续传用）
	size int64
	sent int64
	done bool
	prog progState
}

// resumeResp 断点协商应答：rejectMsg 非空表示接收方已提前拒绝/失败，
// 不再存在断点（合法断点非负，-1/负值不与真实偏移冲突）。
type resumeResp struct {
	off       int64
	rejectMsg string
}

func (s *Session) sendFileLoop(sf *fileSend, conn *rudp.Conn, f *os.File, sum string, rres <-chan FileResult) {
	defer func() { _ = f.Close() }()
	// 终端态（成功/失败/超时/会话关闭）统一回收通道：此前连接与发送泵
	// 协程随会话存活，64 通道上限触顶后 SendFile 永久失败。
	defer s.releaseFileChannel(sf.id)
	// 终态的处理分两种，不能一刀切删：
	//
	//   成功 → 立即从 sendFiles 移除。否则每传一个文件就永久留一条记录，
	//          UnfinishedFiles() 随会话寿命无限增长（此前只有 prepFail 删，
	//          成功路径漏了——真实的内存泄漏）。
	//
	//   中断 → **保留**。api 层的自动重连会在旧会话已经关闭之后调用
	//          sess.UnfinishedFiles() 决定续传哪些文件（api.go:1196）。
	//          提前删除会让"断线自动续传"完全失效（实测 TestE2EAutoReconnect
	//          60s 超时）。代价是中断记录留到会话对象被回收为止，
	//          而中断本身就意味着会话即将结束，不是长期增长路径。
	defer func() {
		s.fmu.Lock()
		done := sf.done
		if done {
			delete(s.sendFiles, sf.id)
		}
		s.fmu.Unlock()
	}()
	finish := func(ok bool, msg string) {
		s.fmu.Lock()
		sf.done = ok
		s.fmu.Unlock()
		if cb := s.getFileDone(); cb != nil {
			res := FileResult{FileID: sf.id, Name: sf.name, OK: ok, Err: msg}
			s.dispatch(func() { cb(res) })
		}
	}
	buf := make([]byte, fileChunkSize)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			// 发送前限速等待（令牌桶按配额放行，形成节流）
			if s.p.RateLimit != nil {
				s.p.RateLimit(true, n)
			}
			// Write 在发送窗口满时阻塞，形成对磁盘/对端的自然背压
			if _, err := conn.Write(buf[:n]); err != nil {
				finish(false, "send interrupted: "+err.Error())
				return
			}
			sf.sent += int64(n)
			s.progress(&sf.prog, sf.id, sf.name, sf.sent, sf.size)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			finish(false, "read file: "+rerr.Error())
			return
		}
	}
	conn.CloseWrite()
	// 等待接收方校验结果（按大小伸缩：5 分钟基础 + 每 GB 2 分钟，
	// 覆盖大文件接收端的写盘与整包哈希耗时）
	wait := 5*time.Minute + time.Duration(sf.size/(512<<20))*(2*time.Minute)
	select {
	case res := <-rres:
		finish(res.OK, res.Err)
	case <-time.After(wait):
		finish(false, "timeout waiting receiver result")
	case <-s.closed:
		finish(false, "session closed")
	}
}

// ---------- 接收方 ----------

func (s *Session) ensureFileReader(ch uint16) {
	s.fmu.Lock()
	if s.finished[ch] {
		// 该通道已结束（成功或失败）：FIN 重传不再重新起读协程，
		// 否则立即 EOF 又派发一次"失败"回调
		s.fmu.Unlock()
		return
	}
	busy := s.readers[ch]
	s.readers[ch] = true
	s.fmu.Unlock()
	if busy {
		return
	}
	go s.readFile(ch)
}

type fileRecv struct {
	id   uint16
	name string
	size int64
	done int64
	prog progState
}

func (s *Session) readFile(ch uint16) {
	rf := &fileRecv{id: ch}
	conn := s.lookupConn(ch)
	if conn == nil {
		// 与 ensureFileReader 的 readers[ch]=true 配对：通道已消失时
		// 不清理会让 busy 标记残留，后续该通道的读协程永远不会再启动
		s.fmu.Lock()
		delete(s.readers, ch)
		s.fmu.Unlock()
		return
	}
	fail := func(msg string) {
		s.fmu.Lock()
		delete(s.readers, ch)
		s.finished[ch] = true
		s.fmu.Unlock()
		// 接收侧终端态回收通道（宽限出表，见 releaseRecvChannel 注释）：
		// 否则发送泵随会话存活，长会话多次失败同样累积
		s.releaseRecvChannel(ch, conn)
		s.logf("文件接收失败: %s", msg)
		if cb := s.getFileDone(); cb != nil {
			res := FileResult{FileID: ch, Name: rf.name, OK: false, Err: msg}
			s.dispatch(func() { cb(res) })
		}
	}
	// 群组会话（免设备 KEY）不得传文件：文件传输是"用户级"能力，必须建立在
	// 设备 KEY 鉴权过的会话之上（与 CtrlUser 同一道闸，见 dispatchCtrl）。
	// 在读取之前就拒绝，避免对端把文件头之后的字节流当成有效传输。
	if s.Group() != "" {
		fail("文件传输仅限设备 KEY 会话（群组会话只用于 swarm 块共享）")
		return
	}
	head, err := readCtrlFrame(conn)
	if err != nil || head.Type != CtrlFileHeader {
		fail("bad file header")
		return
	}
	var hdr fileHeader
	if err := json.Unmarshal(head.Payload, &hdr); err != nil || hdr.Size < 0 {
		fail("bad file header json")
		return
	}
	// 大小上限：对端声明的 Size 是外部输入，不设上限可让接收方磁盘写满。
	if !recvSizeAllowed(hdr.Size, s.p.MaxRecvFileSize) {
		res := wire.NewBuf(64).U16(ch).U8(0).
			Str(fmt.Sprintf("file too large: %d > limit %d", hdr.Size, s.p.MaxRecvFileSize)).Bytes()
		select {
		case s.ctrlSend <- marshalCtrl(&FrameCtrl{Type: CtrlFileResult, Payload: res}):
		default:
		}
		fail(fmt.Sprintf("文件超过接收上限（%d > %d 字节）", hdr.Size, s.p.MaxRecvFileSize))
		return
	}
	rf.name, rf.size = sanitizeName(hdr.Name), hdr.Size

	// 接收确认钩子（未注册 = 自动接收；钩子超时 30 秒按拒绝处理，
	// 与 OnFileRequest 文档一致——初值必须为 false，否则确认 UI 卡死
	// 即静默接收任意入站文件）
	if s.getFileRequest() != nil {
		req := FileRequest{FileID: ch, Name: rf.name, Size: hdr.Size}
		allow := false
		done := make(chan bool, 1)
		s.dispatch(func() { done <- s.getFileRequest()(req) })
		select {
		case allow = <-done:
		case <-time.After(30 * time.Second):
		}
		if !allow {
			res := wire.NewBuf(16).U16(ch).U8(0).Str("rejected by receiver").Bytes()
			select {
			case s.ctrlSend <- marshalCtrl(&FrameCtrl{Type: CtrlFileResult, Payload: res}):
			default:
			}
			fail("文件被接收方拒绝")
			return
		}
	}

	if s.p.DownloadDir == "" {
		fail("download dir not configured")
		return
	}
	if err := os.MkdirAll(s.p.DownloadDir, 0o755); err != nil {
		fail("mkdir: " + err.Error())
		return
	}

	final := availablePath(s.p.DownloadDir, rf.name)
	partial := final + filePartSuffix
	metaPath := final + fileMetaSuffix

	// 磁盘空间预检：对端声明的 Size 是外部输入，空间不足时应在写入前就拒绝，
	// 而不是写到一半 ENOSPC 留下半成品。续传场景按"剩余待写量"计算，
	// 否则已有部分会被重复计入。
	//
	// freeSpace 在未知平台返回错误：此时跳过预检（加固而非功能前提），
	// 不能因平台缺实现就拒绝所有文件传输。
	if free, ferr := freeSpace(s.p.DownloadDir); ferr == nil {
		need := diskNeedFor(partial, rf.size)
		const headroom = 1 << 20 // 1MB 余量给元数据与文件系统开销
		if uint64(need)+headroom > free {
			msg := fmt.Sprintf("磁盘空间不足：需要约 %d MB，可用 %d MB",
				(need+int64(headroom))>>20, int64(free)>>20)
			res := wire.NewBuf(128).U16(ch).U8(0).Str(msg).Bytes()
			select {
			case s.ctrlSend <- marshalCtrl(&FrameCtrl{Type: CtrlFileResult, Payload: res}):
			default:
			}
			fail(msg)
			return
		}
	}

	// 同名并发接收互斥：两个协程按 os.Stat 各自算出同一个 partial 路径会交叉
	// 写同一文件，双方哈希全败。partial 已被占用时后来者直接失败退出。
	// 注册表为包级（非 per-Session）：不同会话（如同一对端的第二条会话、
	// 或对两个不同对端同时收同名文件）此前互不可见，照样交叉写坏。
	key := filepath.Clean(partial)
	partialBusyMu.Lock()
	if partialBusy[key] > 0 {
		partialBusyMu.Unlock()
		fail("concurrent transfer of the same filename in progress")
		return
	}
	partialBusy[key]++
	partialBusyMu.Unlock()
	defer func() {
		partialBusyMu.Lock()
		partialBusy[key]--
		if partialBusy[key] <= 0 {
			delete(partialBusy, key)
		}
		partialBusyMu.Unlock()
	}()

	// 断点判断
	var offset int64
	if fi, err := os.Stat(partial); err == nil {
		if m, err := readMeta(metaPath); err == nil && m.SHA256 == hdr.SHA256 && m.Size == hdr.Size && fi.Size() <= hdr.Size {
			offset = fi.Size()
		} else if os.Remove(partial) != nil {
			_ = os.Remove(metaPath)
		}
	}
	pfRaw, err := os.OpenFile(partial, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fail("open partial: " + err.Error())
		return
	}
	pf := bufio.NewWriterSize(pfRaw, fileChunkSize)
	writeMeta(metaPath, fileMeta{SHA256: hdr.SHA256, Size: hdr.Size})

	// 回复断点（经独立控制写协程，避免阻塞读取）
	rp := wire.NewBuf(12).U16(ch).U64(uint64(offset)).Bytes()
	select {
	case s.ctrlSend <- marshalCtrl(&FrameCtrl{Type: CtrlResumeAt, Payload: rp}):
	default:
	}
	if _, err := pfRaw.Seek(offset, io.SeekStart); err != nil {
		_ = pfRaw.Close()
		fail("seek: " + err.Error())
		return
	}

	// 续传时把已有前缀纳入哈希；若 .p2ppart 被外部截断/删除，
	// 不能把读不足当作有效前缀（否则算出错误 SHA-256 而整包重传）。
	hash := sha256.New()
	if offset > 0 {
		if rd, err := os.Open(partial); err == nil {
			n, cerr := io.CopyN(hash, rd, offset)
			_ = rd.Close()
			if cerr != nil || n != offset {
				s.logf("续传前缀不完整 (%d/%d)：从头接收", n, offset)
				offset = 0
				rf.done = 0
				hash.Reset()
				if _, err := pfRaw.Seek(0, io.SeekStart); err != nil {
					_ = pfRaw.Close()
					fail("seek: " + err.Error())
					return
				}
				if err := pfRaw.Truncate(0); err != nil {
					_ = pfRaw.Close()
					fail("truncate: " + err.Error())
					return
				}
				// 同步下发新的断点 0，避免发送方仍按旧 offset 发送
				rp0 := wire.NewBuf(12).U16(ch).U64(0).Bytes()
				select {
				case s.ctrlSend <- marshalCtrl(&FrameCtrl{Type: CtrlResumeAt, Payload: rp0}):
				default:
				}
			}
		} else {
			offset = 0
			rf.done = 0
		}
	}
	if offset > 0 {
		rf.done = offset
	}
	s.logf("接收文件: %s (%d 字节, 断点 %d)", rf.name, rf.size, offset)

	// 供流中重复 header 识别：重发帧的 payload 与首帧 header JSON 完全一致
	hbJSON, _ := json.Marshal(&hdr)

	buf := make([]byte, fileChunkSize)
	var lastFlush int64
	for rf.done < rf.size {
		want := int64(len(buf))
		if remain := rf.size - rf.done; remain < want {
			want = remain
		}
		n, rerr := conn.Read(buf[:want])
		if n > 0 {
			// 发送方断点协商超时会重发 CtrlFileHeader（新帧、同内容）。
			// 重复 header 若被当作文件数据写盘，之后全部字节错位、SHA 必败。
			// 接收方在流中再次识别到 header 时重走断点协商：重发 RESUME_AT，
			// 发送方收到后从头按断点重发——self-healing 而非静默损坏。
			if n >= ctrlHdrSz && buf[0] == CtrlFileHeader {
				if fl := binary.LittleEndian.Uint32(buf[6:10]); int(fl) <= len(hbJSON) && fl == uint32(len(hbJSON)) &&
					string(buf[ctrlHdrSz:ctrlHdrSz+len(hbJSON)]) == string(hbJSON) {
					s.logf("文件 %s 收到重发的 header：重发断点 %d", rf.name, offset)
					rp2 := wire.NewBuf(12).U16(ch).U64(uint64(offset)).Bytes()
					select {
					case s.ctrlSend <- marshalCtrl(&FrameCtrl{Type: CtrlResumeAt, Payload: rp2}):
					default:
					}
					continue
				}
			}
			// 接收方向限速（令牌桶节流）
			if s.p.RateLimit != nil {
				s.p.RateLimit(false, n)
			}
			if _, werr := pf.Write(buf[:n]); werr != nil {
				_ = pf.Flush()
				_ = pfRaw.Close()
				fail("write disk: " + werr.Error())
				return
			}
			if rf.done-fileChunkSize >= lastFlush+fileChunkSize {
				// 周期 flush 的错误不能吞：虽然 bufio.Writer 的 err 是粘滞的（下次
				// Write 会复现），但那样错误要等下一轮才暴露、bad 消息指向错误的
				// 位置。直接在此处报错并保留 partial（释放空间后可续传）。
				if ferr := pf.Flush(); ferr != nil {
					_ = pfRaw.Close()
					fail("flush at " + fmt.Sprint(rf.done) + ": " + ferr.Error() + " (partial kept, resumable)")
					return
				}
				lastFlush = rf.done
			}
			hash.Write(buf[:n])
			rf.done += int64(n)
			s.progress(&rf.prog, ch, rf.name, rf.done, rf.size)
		}
		if rerr != nil {
			// 保留 partial + meta，等待续传。flush 失败不改变结论（partial 仍可续传：
			// 续传 offset 取磁盘实际大小），但记录原因便于定位磁盘问题。
			flushErr := pf.Flush()
			_ = pfRaw.Close()
			msg := "connection lost at " + fmt.Sprint(rf.done) + "/" + fmt.Sprint(rf.size) + " (partial kept, resumable)"
			if flushErr != nil {
				msg = "connection lost at " + fmt.Sprint(rf.done) + "/" + fmt.Sprint(rf.size) +
					" (partial kept, resumable; flush: " + flushErr.Error() + ")"
			}
			fail(msg)
			return
		}
	}
	if err := pf.Flush(); err != nil {
		_ = pfRaw.Close()
		fail("flush: " + err.Error() + " (partial kept)")
		return
	}
	if err := pfRaw.Close(); err != nil {
		fail("close: " + err.Error() + " (partial kept)")
		return
	}
	if hex.EncodeToString(hash.Sum(nil)) != hdr.SHA256 {
		// 内容不匹配的 partial 是"中毒"状态：大小可能已完整但内容错位/损坏，
		// meta 却匹配——保留会导致后续重试 offset=size 零字节传输且哈希必再失败。删除重来。
		_ = os.Remove(partial)
		_ = os.Remove(metaPath)
		fail("sha256 mismatch (partial discarded, will restart from 0)")
		return
	}
	if err := os.Rename(partial, final); err != nil {
		fail("rename: " + err.Error())
		return
	}
	_ = os.Remove(metaPath)
	s.fmu.Lock()
	delete(s.readers, ch)
	s.finished[ch] = true // 防 FIN 重传再次触发回调
	s.fmu.Unlock()
	s.logf("文件接收完成: %s (%d 字节, SHA-256 校验通过)", rf.name, rf.size)
	res := wire.NewBuf(16).U16(ch).U8(1).Str("").Bytes()
	select {
	case s.ctrlSend <- marshalCtrl(&FrameCtrl{Type: CtrlFileResult, Payload: res}):
	default:
	}
	if cb := s.getFileDone(); cb != nil {
		res := FileResult{FileID: ch, Name: rf.name, OK: true}
		s.dispatch(func() { cb(res) })
	}
	s.releaseRecvChannel(ch, conn) // 接收完成：宽限出表
}

// ---------- 进度 ----------

func (s *Session) progress(st *progState, ch uint16, name string, done, total int64) {
	cb := s.getFileProgress()
	if cb == nil {
		return
	}
	now := time.Now()
	if total > 0 && done < total && now.Sub(st.last) < 300*time.Millisecond {
		return
	}
	speed := float64(0)
	if !st.last.IsZero() {
		dt := now.Sub(st.last).Seconds()
		if dt > 0 {
			speed = float64(done-st.lastBytes) / dt
		}
	}
	st.last, st.lastBytes = now, done
	fp := FileProgress{FileID: ch, Name: name, Done: done, Total: total, Speed: speed}
	s.dispatch(func() { cb(fp) })
}

// ---------- 工具 ----------

// availablePath 目标文件已存在时自动改名（name → "name (1).ext"），防误覆盖。
func availablePath(dir, name string) string {
	final := filepath.Join(dir, name)
	if _, err := os.Stat(final); err != nil {
		return final
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		alt := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if _, err := os.Stat(alt); err != nil {
			return alt
		}
	}
	// 极端情况（同名已存在 1000 个）：时间戳后缀兜底，绝不覆盖既有文件
	return filepath.Join(dir, fmt.Sprintf("%s (%s)%s", stem, time.Now().Format("150405"), ext))
}

func sanitizeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "..") {
		name = "unnamed.bin"
	}
	return name
}

func readMeta(path string) (fileMeta, error) {
	var m fileMeta
	data, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	err = json.Unmarshal(data, &m)
	return m, err
}

func writeMeta(path string, m fileMeta) {
	data, _ := json.Marshal(&m)
	_ = os.WriteFile(path, data, 0o644)
}

// recvSizeAllowed 判定对端声明的文件大小是否在接收上限内。
// limit <= 0 表示不限（Params.MaxRecvFileSize 的默认值为 0，保持向后兼容）。
//
// 边界语义：size == limit 允许（"上限"含端点），只有严格超过才拒绝。
func recvSizeAllowed(size, limit int64) bool {
	if limit <= 0 {
		return true
	}
	if size < 0 {
		return false
	}
	return size <= limit
}

// diskNeedFor 返回接收 size 字节还需要多少可用空间：
// 已有断点（partial 存在且不超过目标大小）的部分不再占用新空间。
//
// 断点大于目标（异常/被外部改动）时返回 0 而不是负值——负值会让上层
// 的 uint64 比较变成巨大的数，误判"空间严重不足"。
func diskNeedFor(partial string, size int64) int64 {
	if size <= 0 {
		return 0
	}
	if fi, err := os.Stat(partial); err == nil && fi.Size() > 0 {
		if fi.Size() >= size {
			return 0 // 断点已覆盖（甚至超过）目标：无需额外空间
		}
		return size - fi.Size()
	}
	return size
}
