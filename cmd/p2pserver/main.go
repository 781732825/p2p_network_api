// p2pserver 是信令服务器（单进程）：设备发号、KEY 验证、打洞协调、NAT 检测辅助。
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"p2p/pkg/buildinfo"
	"p2p/pkg/server"
)

func main() {
	config := flag.String("config", "config.json", "配置文件（不存在则自动创建默认配置）")
	port := flag.Int("port", 0, "主 UDP 端口（0 = 使用 config.json；副端口 = port+1 用于 NAT 检测）")
	ip2 := flag.String("ip2", "", "可选：第二公网 IPv4（启用后可区分全锥/地址受限锥）")
	showVer := flag.Bool("version", false, "打印构建与协议版本后退出")
	flag.Parse()

	if *showVer {
		fmt.Println(buildinfo.String())
		fmt.Printf("protocol: %d\n", buildinfo.ProtocolVersion)
		return
	}

	logf := func(f string, a ...any) {
		fmt.Fprintf(os.Stderr, "[服务器] "+f+"\n", a...)
	}
	if *port > 0 {
		// 仅在显式指定时提示：实际端口以 config.json（或随机分配）为准，
		// 由 server.Run 启动时打印
		logf("P2P 信令服务器启动: 主端口 %d，副端口 %d", *port, *port+1)
	}

	var inst atomic.Pointer[server.Server]
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Run(server.Config{
			Port:       *port,
			IP2:        *ip2,
			ConfigPath: *config,
			Instance:   func(s *server.Server) { inst.Store(s) },
			Logf:       logf,
		}); err != nil {
			logf("服务器退出: %v", err)
			os.Exit(1)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sig:
	case <-done: // Run 自行退出（如配置错误后返回）
		os.Exit(0)
	}
	logf("收到退出信号，正在停止 ...")
	if s := inst.Load(); s != nil {
		s.Close() // 优雅停止：关闭监听、Web 管理台与 tracker
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			logf("清理超时，强制退出")
		}
	}
	os.Exit(0) // 显式退出：防止清理协程挂起导致进程残留
}
