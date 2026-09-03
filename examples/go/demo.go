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
		fmt.Println("启动节点失败:", err)
		return
	}
	fmt.Printf("本机 ID : %d\n", node.ID())
	fmt.Printf("本机 KEY: %s\n", node.Key())
	fmt.Printf("本机 NAT: %d\n", node.NATType())

	// 所有会话统一接线（含主动 Connect 的会话——OnSession 对两种方向都会触发）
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

	// 主动连接（该会话也会触发上面的 OnSession，这里无需再重复注册）
	sess, report, err := node.Connect(parseID(peerID), peerKey)
	if err != nil {
		fmt.Println("连接失败:", err)
		if report != nil {
			fmt.Println("诊断报告:", report.String())
		}
		node.Close()
		return
	}
	fmt.Println("连接成功! 命令: sendfile <路径> / ack <文本> / broadcast / sessions / disconnect <ID> / disconnect-all / rotatekey / quit")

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
			sent, err := node.BroadcastMessage([]byte("broadcast test"))
			if err != nil && sent > 0 {
				fmt.Printf("群发部分成功: %d 个会话（首个失败: %v）\n", sent, err)
			} else if err != nil {
				fmt.Println("群发失败:", err)
			} else {
				fmt.Printf("群发完成: %d 个会话\n", sent)
			}
		} else if strings.HasPrefix(line, "disconnect ") {
			// 断开与指定对端的全部会话（含被连方向）；此后不会对该对端自动重连
			fmt.Printf("已断开 %d 个会话\n", node.DisconnectPeer(parseID(strings.TrimSpace(line[11:]))))
		} else if line == "disconnect-all" {
			// 断开全部会话（节点继续运行，之后仍可被连入）；自动重连一并终止
			fmt.Printf("已断开全部 %d 个会话\n", node.DisconnectAll())
		} else if line == "rotatekey" {
			// 在线更换本机 KEY：ID 不变、服务器连接不断、旧 KEY 立即失效
			nk, err := node.RotateKey()
			if err != nil {
				fmt.Println("换 KEY 失败:", err)
			} else {
				fmt.Println("新 KEY:", nk, "（ID 不变，旧 KEY 已失效）")
			}
		} else if line == "sessions" {
			for _, ps := range node.Sessions() {
				fmt.Printf("  对端 %d（本端发起=%v）\n", ps.PeerID, ps.Initiate)
			}
		} else if line != "" {
			sess.SendMessage([]byte(line))
		}
	}
	sess.Close()
	node.Close()
}

func parseID(s string) uint32 {
	var id uint32
	if _, err := fmt.Sscanf(s, "%d", &id); err != nil {
		fmt.Printf("警告: 对端 ID %q 解析失败（%v），将以 0 发起连接\n", s, err)
	}
	return id
}
