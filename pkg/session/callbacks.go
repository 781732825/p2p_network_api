package session

// 回调存取统一经 cbMu 保护：回调注册可能发生在会话建立后
// （此时分发协程已在运行），直接读写会有数据竞争（race detector 实测确认）。

func (s *Session) setCallback(set func()) {
	s.cbMu.Lock()
	set()
	s.cbMu.Unlock()
}

func (s *Session) getOnMessage() func(data []byte) {
	s.cbMu.RLock()
	defer s.cbMu.RUnlock()
	return s.onMessage
}

func (s *Session) getMessageSent() func(data []byte, err error) {
	s.cbMu.RLock()
	defer s.cbMu.RUnlock()
	return s.onMessageSent
}

func (s *Session) getFileProgress() func(FileProgress) {
	s.cbMu.RLock()
	defer s.cbMu.RUnlock()
	return s.onFileProgress
}

func (s *Session) getFileDone() func(FileResult) {
	s.cbMu.RLock()
	defer s.cbMu.RUnlock()
	return s.onFileDone
}

func (s *Session) getFileRequest() func(FileRequest) bool {
	s.cbMu.RLock()
	defer s.cbMu.RUnlock()
	return s.onFileRequest
}

func (s *Session) getOnClosedList() []func(error) {
	s.cbMu.RLock()
	defer s.cbMu.RUnlock()
	out := make([]func(error), len(s.onClosed))
	copy(out, s.onClosed)
	return out
}

// OnMessage 注册收到用户消息回调。
func (s *Session) OnMessage(fn func(data []byte)) {
	s.setCallback(func() { s.onMessage = fn })
}

// OnMessageSent 注册"消息已送达对端协议栈"回调（传输级确认）。
func (s *Session) OnMessageSent(fn func(data []byte, err error)) {
	s.setCallback(func() { s.onMessageSent = fn })
}

// OnFileProgress 注册文件传输进度回调（约 300ms 节流）。
func (s *Session) OnFileProgress(fn func(FileProgress)) {
	s.setCallback(func() { s.onFileProgress = fn })
}

// OnFileDone 注册文件传输结果回调。
func (s *Session) OnFileDone(fn func(FileResult)) {
	s.setCallback(func() { s.onFileDone = fn })
}

// FileRequest 文件接收请求。
type FileRequest struct {
	FileID uint16
	Name   string
	Size   int64
}

// OnFileRequest 注册文件接收确认钩子：返回 false 拒绝本次传输。
// 未注册时默认自动接收。钩子在分发协程执行，超时 30 秒未返回按拒绝处理。
func (s *Session) OnFileRequest(fn func(FileRequest) bool) {
	s.setCallback(func() { s.onFileRequest = fn })
}

// OnClosed 注册会话关闭回调（可多次注册，依次多播；此前为单槽覆盖，
// api 层与 DLL 层同时注册时会静默顶掉对方的清理逻辑）。
func (s *Session) OnClosed(fn func(err error)) {
	s.setCallback(func() { s.onClosed = append(s.onClosed, fn) })
}

// SwarmFileProvider swarm 块供应接口。
//
// group 是**本会话**建连时使用的群组密钥（空 = 设备 KEY 会话）。供应方必须用它
// 做授权判定：只有群组匹配的共享才能回块。早期版本回调里没有这个参数，上层
// 无法得知呼求方归属，导致任何设备会话都能拉走本机全部群的共享内容。
type SwarmFileProvider func(fileKey string, chunkIndex int, group string) ([]byte, error)

// SetSwarmProvider 注册 swarm 块供应器（本端作为 seeder 时被调用）。
func (s *Session) SetSwarmProvider(fn SwarmFileProvider) {
	s.setCallback(func() { s.swarmProvider = fn })
}

// Group 返回本会话建连时使用的群组密钥（空字符串 = 设备 KEY 会话）。
// 会话握手完成后不再变化，可在任意协程并发调用。
func (s *Session) Group() string {
	if v, ok := s.group.Load().(string); ok {
		return v
	}
	return ""
}

func (s *Session) getSwarmProvider() SwarmFileProvider {
	s.cbMu.RLock()
	defer s.cbMu.RUnlock()
	return s.swarmProvider
}
