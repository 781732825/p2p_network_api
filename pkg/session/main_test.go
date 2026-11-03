package session

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain 用 goleak 兜住协程泄漏。
//
// 为什么这个包最需要它：会话层是全项目起协程最多的地方
// （dispatchLoop / controlLoop / ticker / 每个文件通道的发送泵），
// 而且所有协程的退出都依赖 Session.Close 把 closed 关掉。
// 曾经真实发生过的泄漏：心跳协程的 hbStop 从未关闭、Close 后仍常驻
// 一个 10s ticker（那条修复的注释还留在 api.Close 里）。
//
// 这类问题不会让任何断言失败——进程照常跑，只是协程与定时器越积越多，
// 只有泄漏检测能发现。
func TestMain(m *testing.M) {
	// net.Pipe / rudp 的少量后台协程在 Close 后可能还需一拍才退出，
	// 给一个宽容但有限的忽略集：只忽略标准库里生命周期由 runtime
	// 管理的项，不忽略本项目自己的协程。
	goleak.VerifyTestMain(m,
		// Go 运行时与测试框架自身的常驻协程
		goleak.IgnoreTopFunction("go.uber.org/goleak.internal.(*defaultTracer).getStacks"),
		goleak.IgnoreTopFunction("internal/poll.runtime_pollWait"),
		goleak.IgnoreTopFunction("testing.(*T).Run"),
	)
}
