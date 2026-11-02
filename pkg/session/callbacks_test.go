package session

import (
	"sync"
	"testing"
)

// 回调存取必须线程安全，且后注册覆盖前值（除 OnClosed 是多播）。
//
// 这些存取器看起来琐碎，但它们是"运行后注册回调"这条路径的全部保护：
// 此前不加锁时 race detector 实测发现注册与分发协程并发读写。
func TestCallbackAccessorsAreSafe(t *testing.T) {
	s := &Session{}

	// 并发注册与读取：必须无 race（-race 下验证）
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.OnMessage(func([]byte) {})
			s.OnFileProgress(func(FileProgress) {})
			s.OnFileDone(func(FileResult) {})
			s.OnFileRequest(func(FileRequest) bool { return true })
			s.OnMessageSent(func([]byte, error) {})
			s.SetSwarmProvider(func(string, int, string) ([]byte, error) { return nil, nil })
		}()
		go func() {
			defer wg.Done()
			_ = s.getOnMessage()
			_ = s.getFileProgress()
			_ = s.getFileDone()
			_ = s.getFileRequest()
			_ = s.getMessageSent()
			_ = s.getSwarmProvider()
			_ = s.getOnClosedList()
		}()
	}
	wg.Wait()
}

// 后注册覆盖单槽回调。
func TestSingleSlotCallbackOverwrites(t *testing.T) {
	s := &Session{}
	called := ""
	s.OnMessage(func([]byte) { called = "first" })
	s.OnMessage(func([]byte) { called = "second" })
	s.getOnMessage()(nil)
	if called != "second" {
		t.Errorf("后注册应覆盖前值，实际 %q", called)
	}

	s.OnFileProgress(func(FileProgress) { called = "p1" })
	s.OnFileProgress(func(FileProgress) { called = "p2" })
	called = ""
	s.getFileProgress()(FileProgress{})
	if called != "p2" {
		t.Errorf("进度回调应被覆盖，实际 %q", called)
	}
}

// OnClosed 是多播：多次注册必须全部保留。
//
// 此前为单槽覆盖，api 层与 DLL 层同时注册时会静默顶掉对方的清理逻辑——
// 表现为"某层的资源没释放"这类难查的泄漏。
func TestOnClosedMulticasts(t *testing.T) {
	s := &Session{}
	var order []string
	s.OnClosed(func(error) { order = append(order, "first") })
	s.OnClosed(func(error) { order = append(order, "second") })
	s.OnClosed(func(error) { order = append(order, "third") })

	list := s.getOnClosedList()
	if len(list) != 3 {
		t.Fatalf("应保留 3 个回调，实际 %d", len(list))
	}
	for _, fn := range list {
		fn(nil)
	}
	if len(order) != 3 {
		t.Fatalf("应全部执行，实际 %v", order)
	}
	want := []string{"first", "second", "third"}
	for i := range want {
		if order[i] != want[i] {
			t.Errorf("执行顺序不符: %v want %v", order, want)
			break
		}
	}
}

// getOnClosedList 返回**副本**：调用方遍历期间有人注册，
// 不得因此修改正在遍历的切片（会导致漏执行或 panic）。
func TestGetOnClosedListReturnsCopy(t *testing.T) {
	s := &Session{}
	s.OnClosed(func(error) {})
	list := s.getOnClosedList()
	s.OnClosed(func(error) {}) // 追加新回调
	if len(list) != 1 {
		t.Errorf("副本不应反映后续追加，实际长度 %d", len(list))
	}
	if got := len(s.getOnClosedList()); got != 2 {
		t.Errorf("重新读取应看到 2 个，实际 %d", got)
	}
}

// 未注册时各 getter 必须返回 nil（调用方据此跳过），不得 panic。
func TestUnsetCallbacksReturnNil(t *testing.T) {
	s := &Session{}
	if s.getOnMessage() != nil {
		t.Error("未注册的消息回调应为 nil")
	}
	if s.getFileProgress() != nil {
		t.Error("未注册的进度回调应为 nil")
	}
	if s.getFileDone() != nil {
		t.Error("未注册的完成回调应为 nil")
	}
	if s.getFileRequest() != nil {
		t.Error("未注册的请求钩子应为 nil")
	}
	if s.getMessageSent() != nil {
		t.Error("未注册的发送回调应为 nil")
	}
	if s.getSwarmProvider() != nil {
		t.Error("未注册的 swarm 供应器应为 nil")
	}
	if l := s.getOnClosedList(); len(l) != 0 {
		t.Errorf("未注册时关闭回调列表应为空，实际 %d", len(l))
	}
}

// Group() 的默认值：未设置时返回空串（= 设备 KEY 会话）。
//
// 这个默认值承载授权语义：swarm 供应方据此判定"是否同一群组"。
// 若默认返回非空值，任何设备会话都会被误认为某个群组的成员。
func TestGroupDefaultsToEmpty(t *testing.T) {
	s := &Session{}
	if got := s.Group(); got != "" {
		t.Errorf("未设置时 Group() 应为空串，实际 %q", got)
	}
	s.group.Store("mygroup")
	if got := s.Group(); got != "mygroup" {
		t.Errorf("设置后应为 mygroup，实际 %q", got)
	}
}
