// demo.go — Go 语言调用 P2P 框架示例（原生库方式）。
// 运行: go run demo.go <服务器地址> <对端ID> <对端KEY>
// 依赖: 此文件需在 p2p 项目目录内运行（依赖 go.mod 中的 module p2p）
package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"time"

	"p2p/pkg/api"
	"p2p/pkg/session"
)

func main() {
	if len(os.Args) < 4 {
		fmt.Println("用法: go run demo.go <服务器地址> <对端ID> <对端KEY>")
		return
	}
	server, peerID, peerKey := os.Args[1], os.Args[2], os.Args[3]

	node, err := api.StartNode(api.Config{
		Server:      server,
		DownloadDir: "downloads",
		Name:        "",
	})
	if err != nil {
		panic(err)
	}
	fmt.Printf("本机 ID : %d\n", node.ID())
	fmt.Printf("本机 KEY: %s\n", node.Key())
	fmt.Printf("本机 NAT: %d\n", node.NATType())

	// 被连方向：别人连入时自动触发
	node.OnSession(func(s *session.Session) {
		s.OnMessage(func(msg []byte) {
			fmt.Printf("[消息 from %d] %s\n", s.ID(), string(msg))
		})
		s.OnFileDone(func(r session.FileResult) {
			if r.OK {
				fmt.Printf("[文件 from %d] 完成: %s\n", s.ID(), r.Name)
			} else {
				fmt.Printf("[文件 from %d] 失败: %s\n", s.ID(), r.Err)
			}
		})
	})

	// 主动连接
	sess, report, err := node.Connect(parseID(peerID), peerKey)
	if err != nil {
		fmt.Println("连接失败:", err)
		if report != nil {
			fmt.Println("诊断报告:", report.String())
		}
		node.Close()
		return
	}
	fmt.Println("连接成功! 输入消息发送，输入 ? 查看命令")

	sess.OnMessage(func(msg []byte) {
		fmt.Printf("[消息] %s\n", string(msg))
	})
	sess.OnFileDone(func(r session.FileResult) {
		if r.OK {
			fmt.Printf("[文件] 完成: %s\n", r.Name)
		} else {
			fmt.Printf("[文件] 失败: %s\n", r.Err)
		}
	})

	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "quit" || line == "exit" {
			break
		}
		if strings.HasPrefix(line, "sendfile ") {
			path := strings.TrimSpace(line[9:])
			fid, err := sess.SendFile(path)
			if err != nil {
				fmt.Println("发送文件失败:", err)
			} else {
				fmt.Printf("文件已提交，通道号: %d\n", fid)
			}
		} else if strings.HasPrefix(line, "ack ") {
			text := strings.TrimSpace(line[4:])
			if err := sess.SendMessageWithAck([]byte(text), 5*time.Second); err != nil {
				fmt.Println("未获确认:", err)
			} else {
				fmt.Println("对方已确认收到")
			}
		} else if line == "broadcast" {
			// 群发空消息只是演示，实际可自行构造内容
			sent, _ := node.BroadcastMessage([]byte("broadcast test"))
			fmt.Printf("群发完成: %d 个会话\n", sent)
		} else if line != "" {
			sess.SendMessage([]byte(line))
		}
	}
	sess.Close()
	node.Close()
}

func parseID(s string) uint32 {
	var id uint32
	fmt.Sscanf(s, "%d", &id)
	return id
}