package session

import (
	"encoding/binary"
	"errors"
	"time"

	"p2p/pkg/wire"
)

// 控制通道（通道0）帧：Type(1) Flags(1) MsgID(4) Len(4) Payload。
// 文件通道的第一帧也用该格式（CtrlFileHeader），其后为原始文件字节流。
const (
	ctrlHdrSz    = 10
	ctrlFrameMax = 4 << 20
)

const (
	CtrlUser           uint8 = 1 // 用户消息
	CtrlUserAck        uint8 = 2 // 用户消息的应用级回执
	CtrlFileResult     uint8 = 3 // 文件传输结果（接收方 -> 发送方）
	CtrlResumeAt       uint8 = 4 // 断点续传偏移（接收方 -> 发送方）
	CtrlFileHeader     uint8 = 5 // 文件头（文件通道第一帧）
	CtrlBye            uint8 = 6 // 会话关闭通知
	CtrlSwarmChunkReq  uint8 = 7 // swarm 块请求
	CtrlSwarmChunkResp uint8 = 8 // swarm 块响应
)

const CtrlFlagNeedAck uint8 = 1

// FrameCtrl 控制帧。
type FrameCtrl struct {
	Type    uint8
	Flags   uint8
	MsgID   uint32
	Payload []byte
}

func marshalCtrl(f *FrameCtrl) []byte {
	b := make([]byte, ctrlHdrSz+len(f.Payload))
	b[0] = f.Type
	b[1] = f.Flags
	binary.LittleEndian.PutUint32(b[2:], f.MsgID)
	binary.LittleEndian.PutUint32(b[6:], uint32(len(f.Payload)))
	copy(b[ctrlHdrSz:], f.Payload)
	return b
}

// readCtrlFrame 从字节流中读取一条完整控制帧（跨 Read 调用拼装）。
func readCtrlFrame(c streamReader) (*FrameCtrl, error) {
	hdr := make([]byte, ctrlHdrSz)
	if err := readFull(c, hdr); err != nil {
		return nil, err
	}
	f := &FrameCtrl{
		Type:  hdr[0],
		Flags: hdr[1],
		MsgID: binary.LittleEndian.Uint32(hdr[2:]),
	}
	rawLen := binary.LittleEndian.Uint32(hdr[6:])
	if rawLen > uint32(ctrlFrameMax) {
		return nil, errors.New("p2p: ctrl frame too large")
	}
	l := int(rawLen)

	if l > 0 {
		f.Payload = make([]byte, l)
		if err := readFull(c, f.Payload); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func readFull(c streamReader, buf []byte) error {
	n := 0
	for n < len(buf) {
		k, err := c.Read(buf[n:])
		n += k
		if err != nil {
			return err
		}
		if k == 0 {
			return errors.New("p2p: no progress")
		}
	}
	return nil
}

type streamReader interface {
	Read(p []byte) (int, error)
}

// ---------- 消息 API ----------

// SendMessage 发送用户消息（传输级可靠：对端协议栈收到即回调 OnMessageSent）。
// errGroupSessionNotForUser 群组会话上执行用户级操作（消息/文件）被拒绝。
// 群组会话是免设备 KEY 的，只用于 swarm 块共享；用它承载用户消息等于绕过
// 设备 KEY 鉴权（见 dispatchCtrl 的收端校验，这里是发端早失败）。
var errGroupSessionNotForUser = errors.New(
	"p2p: 群组会话只用于 swarm 块共享，发消息/传文件请用设备 KEY 建连")

func (s *Session) SendMessage(data []byte) error {
	if s.Group() != "" {
		return errGroupSessionNotForUser
	}
	if len(data) > ctrlFrameMax-ctrlHdrSz {
		return errors.New("p2p: message too large (max 4MB), use SendFile")
	}
	f := FrameCtrl{Type: CtrlUser, Payload: data}
	c := s.getConn(ChanControl)
	if c == nil {
		return errors.New("p2p: session closed")
	}
	cb := s.getMessageSent()
	n := c.WriteFlush(marshalCtrl(&f), func(err error) {
		if cb != nil {
			// 派发到回调协程：flush 回调由端点读循环触发，同步执行会停摆整个 socket
			s.dispatch(func() { cb(data, err) })
		}
	})
	if n != len(f.Payload)+ctrlHdrSz {
		return errors.New("p2p: session closed")
	}
	return nil
}

// SendMessageWithAck 发送并等待对端应用级回执（对端 OnMessage 返回后自动回执）。
func (s *Session) SendMessageWithAck(data []byte, timeout time.Duration) error {
	if s.Group() != "" {
		return errGroupSessionNotForUser
	}
	if len(data) > ctrlFrameMax-ctrlHdrSz {
		return errors.New("p2p: message too large (max 4MB), use SendFile")
	}
	id := s.msgID.Add(1)
	f := FrameCtrl{Type: CtrlUser, Flags: CtrlFlagNeedAck, MsgID: id, Payload: data}
	c := s.getConn(ChanControl)
	if c == nil {
		// 先取连接再登记：此前登记在 getConn 之前，会话已关时条目泄漏
		return errors.New("p2p: session closed")
	}
	ch := make(chan error, 1)
	s.fmu.Lock()
	s.pendingAcks[id] = ch
	s.fmu.Unlock()
	_, err := c.Write(marshalCtrl(&f))
	if err != nil {
		s.fmu.Lock()
		delete(s.pendingAcks, id)
		s.fmu.Unlock()
		return err
	}
	select {
	case err := <-ch:
		return err
	case <-time.After(timeout):
		s.fmu.Lock()
		delete(s.pendingAcks, id)
		s.fmu.Unlock()
		return errors.New("p2p: application ack timeout")
	case <-s.closed:
		// shutdown 快照 pendingAcks 之后才注册的条目无人清理，必须自删
		s.fmu.Lock()
		delete(s.pendingAcks, id)
		s.fmu.Unlock()
		return errors.New("p2p: session closed")
	}
}

// ---------- 控制通道读取 ----------

func (s *Session) controlLoop() {
	c := s.getConn(ChanControl)
	if c == nil {
		return
	}
	for {
		f, err := readCtrlFrame(c)
		if err != nil {
			return // 通道结束（会话关闭会兜底清理）
		}
		s.dispatchCtrl(f)
	}
}

func (s *Session) dispatchCtrl(f *FrameCtrl) {
	switch f.Type {
	case CtrlUser:
		// 群组会话（Group != ""）是"免设备 KEY"的群组内连接，它的存在意义
		// 只有一条：swarm 文件块共享。若允许它承载用户消息，就等于用群组密钥
		// 绕过了设备 KEY 这层鉴权——而设备 KEY 正是用户标识身份、决定"允许谁
		// 找我说话"的唯一凭据。
		//
		// 因此群组会话只接受 CtrlSwarm* 帧，其余一律丢弃（不回错误：对端可能
		// 是错误实现，回错会形成放大器；静默丢弃让越权尝试无法确认成功）。
		if s.Group() != "" {
			return
		}
		// readCtrlFrame 每帧新分配 Payload，所有权可直接移交回调，
		// 不必再整体拷贝一次（单条上限 4MB 的无谓放大）
		msg := f.Payload
		needAck := f.Flags&CtrlFlagNeedAck != 0
		msgID := f.MsgID
		s.dispatch(func() {
			if cb := s.getOnMessage(); cb != nil {
				cb(msg)
			}
			// 回执在应用回调返回后发送（"对方已处理"语义）
			if needAck {
				ack := FrameCtrl{Type: CtrlUserAck, MsgID: msgID}
				select {
				case s.ctrlSend <- marshalCtrl(&ack):
				default:
				}
			}
		})
	case CtrlUserAck:
		s.fmu.Lock()
		ch, ok := s.pendingAcks[f.MsgID]
		if ok {
			delete(s.pendingAcks, f.MsgID)
		}
		s.fmu.Unlock()
		if ok {
			select {
			case ch <- nil:
			default:
			}
		}
	case CtrlFileResult:
		r := wire.NewRd(f.Payload)
		ch := r.U16()
		ok := r.U8() == 1
		msg := r.Str()
		if r.Err() != nil {
			return
		}
		s.fmu.Lock()
		wait, exists := s.pendingResult[ch]
		if exists {
			delete(s.pendingResult, ch)
		}
		// 断点协商阶段的通道也要通知：发送方**可能同时在等这两个**。
		//
		// 为什么不能"命中 pendingResult 就 return"：pendingResult 现在在发
		// header 之前就注册了（否则空文件的成功结果会被丢弃，见 file.go 的
		// 注释）。于是拒绝结果到达时 exists 为真，但发送方此刻还在
		// 断点协商循环里等 resumeCh——只 feed pendingResult 会让它一直重发
		// header 直到 3 次上限，实测 TestE2EFileReject 100% 超时。
		rch, rExists := s.resumeCh[ch]
		s.fmu.Unlock()

		if exists {
			select {
			case wait <- FileResult{FileID: ch, OK: ok, Err: msg}:
			default:
			}
		}
		// 拒绝/失败必须唤醒协商循环；成功不需要（发送方此时已在等 pendingResult）
		if !ok && rExists {
			select {
			case rch <- resumeResp{rejectMsg: msg}:
			default:
			}
		}
		if exists || (rExists && !ok) {
			return
		}
	case CtrlResumeAt:
		if len(f.Payload) >= 10 {
			ch := binary.LittleEndian.Uint16(f.Payload)
			off := int64(binary.LittleEndian.Uint64(f.Payload[2:]))
			s.fmu.Lock()
			wait, exists := s.resumeCh[ch]
			// 不删除注册：发送方在等待期间可能重发 header（接收方会重发 RESUME_AT），
			// 删除后迟到的重复通知会被丢弃；channel 容量 1 + select default 保证幂等。
			s.fmu.Unlock()
			if exists {
				select {
				case wait <- resumeResp{off: off}:
				default:
				}
			}
		}
	case CtrlSwarmChunkReq:
		if s.getSwarmProvider() != nil {
			// 独立协程服务块请求：256KB 响应拆 ~217 帧，发送窗口满时会阻塞，
			// 不能占住唯一的分发协程（否则用户回调全部停摆）。
			// 有界并发闸门：槽满时丢弃请求（对端超时重试），不无界开协程。
			select {
			case s.swarmSem <- struct{}{}:
				go func(payload []byte) {
					defer func() { <-s.swarmSem }()
					s.serveSwarmChunk(payload)
				}(f.Payload)
			default:
				s.logf("swarm chunk req dropped: concurrency limit reached")
			}
		}
	case CtrlSwarmChunkResp:
		// 按请求前缀（fileKey32+idx4）投递给等待中的 RequestSwarmChunk
		s.deliverSwarmChunkResp(f.Payload)
	case CtrlBye:
		s.shutdown(ErrKicked)
	}
}
