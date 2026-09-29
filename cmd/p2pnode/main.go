// p2pnode 是 P2P 客户端（单程序）：启动自动注册/登录拿 ID/KEY 并检测 NAT；
// 既可以被别人连入，也可以输入对方 ID+KEY 主动连接。
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"p2p/pkg/api"
	"p2p/pkg/session"
	"p2p/pkg/wire"
)

// fmtSpeed 速度格式化（B/s → 可读文本）。
func fmtSpeed(bps float64) string {
	switch {
	case bps >= 1024*1024:
		return fmt.Sprintf("%.1f MB/s", bps/1024/1024)
	case bps >= 1024:
		return fmt.Sprintf("%.1f KB/s", bps/1024)
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}

// sessEntry 一个活动会话及其 UI 状态。
// sentMu 保护 sent：OnFileProgress/OnFileDone 回调跑在会话派发协程，
// sendfile 命令写在 stdin 主协程，无锁并发读写 map 会 fatal 整个进程。
type sessEntry struct {
	sess   *session.Session
	sentMu sync.Mutex
	sent   map[uint16]bool // 本端发起的文件通道（用于区分收/发方向）
}

func (se *sessEntry) isSent(id uint16) bool {
	se.sentMu.Lock()
	defer se.sentMu.Unlock()
	return se.sent[id]
}

func (se *sessEntry) markSent(id uint16) {
	se.sentMu.Lock()
	se.sent[id] = true
	se.sentMu.Unlock()
}

// dlEntry 一个下载任务（CLI 层管理，供 downloads/cancel 命令查询与取消）。
type dlEntry struct {
	id        int
	task      *api.DownloadTask
	name      string
	state     string // 运行中/已完成/失败/已取消
	err       error
	lastPrint time.Time
}

var (
	dlMu   sync.Mutex
	dlList []*dlEntry
	dlNext int
)

func findDL(id int) *dlEntry {
	dlMu.Lock()
	defer dlMu.Unlock()
	for _, e := range dlList {
		if e.id == id {
			return e
		}
	}
	return nil
}

func main() {
	server := flag.String("server", "", "信令服务器 host:port（不填则启动时提示输入）")
	tracker := flag.String("tracker", "", "swarm tracker HTTP 地址（可选）")
	dl := flag.String("dl", "downloads", "接收文件目录")
	name := flag.String("name", "", "设备名")
	lossOut := flag.Float64("loss-out", 0, "发送方向丢包率 0~1（弱网模拟）")
	lossIn := flag.Float64("loss-in", 0, "接收方向丢包率 0~1（弱网模拟）")
	delay := flag.Duration("delay", 0, "附加随机延迟（弱网模拟）")
	latency := flag.Bool("latency", false, "低延迟模式（不做拥塞收敛，内网/专线建议开启）")
	autoRe := flag.Bool("auto-reconnect", false, "发起的会话断开后自动重连并续传文件")
	keyLen := flag.Int("keylen", 6, "新注册时生成的 KEY 长度（4~8）")
	flag.Parse()

	if *lossOut < 0 || *lossOut > 1 {
		fmt.Fprintf(os.Stderr, "无效的 -loss-out %g：应为 0~1 之间的丢包率\n", *lossOut)
		flag.Usage()
		os.Exit(2)
	}
	if *lossIn < 0 || *lossIn > 1 {
		fmt.Fprintf(os.Stderr, "无效的 -loss-in %g：应为 0~1 之间的丢包率\n", *lossIn)
		flag.Usage()
		os.Exit(2)
	}
	if *keyLen < 4 || *keyLen > 8 {
		fmt.Fprintf(os.Stderr, "无效的 -keylen %d：应为 4~8\n", *keyLen)
		flag.Usage()
		os.Exit(2)
	}
	if *delay < 0 {
		fmt.Fprintf(os.Stderr, "无效的 -delay %s：应为非负时长\n", *delay)
		flag.Usage()
		os.Exit(2)
	}

	// 单一 stdin 读取器：既用于服务器地址提示，也用于后续命令行
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)

	srvAddr := strings.TrimSpace(*server)
	if srvAddr == "" {
		fmt.Print("请输入信令服务器地址 (host:port，直接回车默认 127.0.0.1:9000): ")
		if !sc.Scan() {
			fmt.Fprintln(os.Stderr, "未读到服务器地址（stdin 已关闭）。可用 -server 参数指定。")
			os.Exit(1)
		}
		srvAddr = strings.TrimSpace(sc.Text())
		if srvAddr == "" {
			srvAddr = "127.0.0.1:9000"
		}
	}

	var outMu sync.Mutex
	logf := func(f string, a ...any) {
		outMu.Lock()
		defer outMu.Unlock()
		fmt.Fprintf(os.Stderr, f+"\n", a...)
	}

	node, err := api.StartNode(api.Config{
		Server:        srvAddr,
		Name:          *name,
		DownloadDir:   *dl,
		LossOut:       *lossOut,
		LossIn:        *lossIn,
		Delay:         *delay,
		LatencyMode:   *latency,
		AutoReconnect: *autoRe,
		KeyLength:     *keyLen,
		TrackerURL:    *tracker,
		Logf:          logf,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	defer node.Close()

	fmt.Println("========================================")
	fmt.Printf("  本机 ID : %d\n", node.ID())
	fmt.Printf("  本机 KEY: %s\n", node.Key())
	fmt.Printf("  本机 NAT: %s\n", wire.NATName(node.NATType()))
	fmt.Println("========================================")
	if runtime.GOOS == "windows" {
		fmt.Println("提示: 首次运行 Windows 可能弹出防火墙授权，请选择\"允许访问\"，否则无法被连入。")
	}
	fmt.Println("命令: connect <ID> <KEY> | download <URL> [群组] [SHA256] | share <文件> [URL] [群组] | send <文本> | ack <文本> | broadcast <文本> | sendfile <路径> |")
	fmt.Println("      stats | diag | sessions | use <序号> | close | disconnect <对端ID> | disconnect-all | rotatekey | help | quit")
	fmt.Println()

	var sessions []*sessEntry
	var current *sessEntry
	// current 在网络协程（attach）与 stdin 协程（use/命令）之间共享，
	// 全部读写必须经 outMu：直接读是数据竞争，最坏消息发错会话。
	getCurrent := func() *sessEntry {
		outMu.Lock()
		c := current
		outMu.Unlock()
		return c
	}

	attach := func(se *sessEntry) {
		outMu.Lock()
		sessions = append(sessions, se)
		current = se
		idx := len(sessions)
		outMu.Unlock()
		fmt.Printf("[+] 会话 #%d 建立成功，对端 %s（已设为当前会话）\n", idx, se.sess.Remote())
		se.sess.OnMessage(func(msg []byte) {
			outMu.Lock()
			fmt.Printf("[消息] %s\n", msg)
			outMu.Unlock()
		})
		se.sess.OnMessageSent(func(data []byte, err error) {
			if err != nil {
				logf("[送达失败] %s: %v", data, err)
			}
		})
		se.sess.OnFileProgress(func(p session.FileProgress) {
			outMu.Lock()
			if p.Total > 0 {
				dir := "接收"
				if se.isSent(p.FileID) {
					dir = "发送"
				}
				fmt.Printf("[文件][%s] %s: %.1f%%  %.2f MB/s\r", dir, p.Name,
					float64(p.Done)/float64(p.Total)*100, p.Speed/1024/1024)
			}
			outMu.Unlock()
		})
		se.sess.OnFileDone(func(r session.FileResult) {
			outMu.Lock()
			fmt.Println()
			dir := "接收"
			if se.isSent(r.FileID) {
				dir = "发送"
			}
			if r.OK {
				fmt.Printf("[文件][%s] 传输完成并通过校验: %s\n", dir, r.Name)
			} else {
				fmt.Printf("[文件][%s] 传输失败: %s: %s\n", dir, r.Name, r.Err)
			}
			outMu.Unlock()
		})
		se.sess.OnClosed(func(err error) {
			outMu.Lock()
			fmt.Printf("[-] 会话关闭（对端 %s）: %v\n", se.sess.Remote(), err)
			outMu.Unlock()
		})
	}

	node.OnSession(func(s *session.Session) { attach(&sessEntry{sess: s, sent: map[uint16]bool{}}) })

	fmt.Print("> ")
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		fields := strings.Fields(line)
		if len(fields) == 0 {
			fmt.Print("> ")
			continue
		}
		switch fields[0] {
		case "connect":
			if len(fields) < 3 {
				fmt.Println("用法: connect <ID> <KEY>")
				break
			}
			id64, err := strconv.ParseUint(fields[1], 10, 32)
			if err != nil {
				fmt.Println("ID 必须是数字")
				break
			}
			fmt.Printf("正在验证并打洞连接 %d ...\n", id64)
			s, _, err := node.Connect(uint32(id64), fields[2])
			if err != nil {
				if pe, ok := err.(*api.PunchError); ok {
					fmt.Println("打洞失败，详细诊断：")
					fmt.Println(pe.Report.String())
				} else {
					fmt.Println("连接失败:", err)
				}
				break
			}
			attach(&sessEntry{sess: s, sent: map[uint16]bool{}})
		case "send":
			cur := getCurrent()
			if cur == nil {
				fmt.Println("无当前会话，先 connect")
				break
			}
			text := strings.TrimSpace(strings.TrimPrefix(line, "send"))
			if err := cur.sess.SendMessage([]byte(text)); err != nil {
				fmt.Println("发送失败:", err)
			}
		case "broadcast":
			text := strings.TrimSpace(strings.TrimPrefix(line, "broadcast"))
			sent, err := node.BroadcastMessage([]byte(text))
			if err != nil {
				fmt.Println("群发失败:", err)
			} else {
				fmt.Printf("群发完成: %d 个活动会话收到\n", sent)
			}
		case "ack":
			cur := getCurrent()
			if cur == nil {
				fmt.Println("无当前会话，先 connect")
				break
			}
			text := strings.TrimSpace(strings.TrimPrefix(line, "ack"))
			if err := cur.sess.SendMessageWithAck([]byte(text), 5*time.Second); err != nil {
				fmt.Println("未获确认:", err)
			} else {
				fmt.Println("对方已确认收到")
			}
		case "sendfile":
			if len(fields) < 2 {
				fmt.Println("用法: sendfile <路径>")
				break
			}
			cur := getCurrent()
			if cur == nil {
				fmt.Println("无当前会话，先 connect")
				break
			}
			fid, err := cur.sess.SendFile(fields[1])
			if err != nil {
				fmt.Println("发送失败:", err)
			} else {
				cur.markSent(fid)
				fmt.Printf("文件传输已启动 (fileID=%d)\n", fid)
			}
		case "stats":
			outMu.Lock()
			fmt.Println(node.StatsString())
			outMu.Unlock()
		case "download":
			// download <URL> [群组密钥] [SHA256]
			// SHA256 留空 → 纯 HTTP 直接下载（完成后自动算 SHA256 并做种）
			// SHA256 非空 → P2P 加速下载（服务器无匹配则回退 HTTP 并校验内容一致）
			if len(fields) < 2 {
				fmt.Println("用法: download <URL> [群组密钥] [SHA256(64位hex,可选)]")
				break
			}
			dlURL := fields[1]
			dlGroup := ""
			dlSHA := ""
			if len(fields) >= 3 {
				dlGroup = fields[2]
			}
			if len(fields) >= 4 {
				dlSHA = strings.ToLower(fields[3])
				if len(dlSHA) != 64 {
					fmt.Println("SHA256 必须是 64 位十六进制（可省略）")
					break
				}
			}
			name := dlURL
			if i := strings.LastIndexAny(name, "/\\"); i >= 0 {
				name = name[i+1:]
			}
			if i := strings.IndexAny(name, "?#"); i >= 0 {
				name = name[:i]
			}
			if name == "" {
				name = "download.bin"
			}
			task := &api.DownloadTask{
				URL:        dlURL,
				GroupKey:   dlGroup,
				SHA256:     dlSHA,
				OutputPath: filepath.Join(*dl, name),
			}
			dlMu.Lock()
			dlNext++
			id := dlNext
			entry := &dlEntry{id: id, task: task, name: name, state: "运行中"}
			dlList = append(dlList, entry)
			dlMu.Unlock()
			task.OnProgress = func(p api.DownloadProgress) {
				dlMu.Lock()
				e := entry
				if e.state != "运行中" {
					dlMu.Unlock()
					return
				}
				printIt := time.Since(e.lastPrint) >= time.Second
				if printIt {
					e.lastPrint = time.Now()
				}
				dlMu.Unlock()
				if !printIt {
					return
				}
				outMu.Lock()
				fmt.Printf("[下载#%d] %s  %d/%d 块  %s  P2P:%d HTTP:%d\n",
					id, name, p.ChunkDone, p.ChunkTotal,
					fmtSpeed(p.Speed), p.P2PChunks, p.HTTPChunks)
				outMu.Unlock()
			}
			task.OnComplete = func(err error) {
				dlMu.Lock()
				if entry.state == "已取消" {
					dlMu.Unlock()
					return
				}
				if err != nil {
					entry.state, entry.err = "失败", err
				} else {
					entry.state = "已完成"
				}
				dlMu.Unlock()
				outMu.Lock()
				if err != nil {
					fmt.Printf("[下载#%d] %s 失败: %v\n", id, name, err)
				} else {
					fmt.Printf("[下载#%d] %s 完成（已自动做种，其他节点可从本机 P2P 拉块）\n", id, name)
				}
				outMu.Unlock()
			}
			go func() {
				if err := node.DownloadFile(task); err != nil {
					outMu.Lock()
					if p := task.Progress(); p.DoneBytes > 0 {
						fmt.Printf("[下载#%d] 下载失败（已完成 %d/%d 字节）: %v\n", id, p.DoneBytes, p.TotalBytes, err)
					} else {
						fmt.Printf("[下载#%d] 启动失败: %v\n", id, err)
					}
					outMu.Unlock()
				}
			}()
			fmt.Printf("下载任务 #%d 已启动 → %s\n", id, task.OutputPath)
		case "downloads":
			dlMu.Lock()
			list := append([]*dlEntry(nil), dlList...)
			dlMu.Unlock()
			if len(list) == 0 {
				fmt.Println("无下载任务")
				break
			}
			for _, e := range list {
				line := fmt.Sprintf("#%d [%s] %s", e.id, e.state, e.name)
				if e.state == "失败" && e.err != nil {
					line += "（" + fmt.Sprintf("%v", e.err) + "）"
				}
				if e.state == "运行中" {
					p := e.task.Progress()
					line += fmt.Sprintf("  %d/%d 块  %s  P2P:%d HTTP:%d",
						p.ChunkDone, p.ChunkTotal, fmtSpeed(p.Speed), p.P2PChunks, p.HTTPChunks)
				}
				fmt.Println(line)
			}
		case "cancel":
			if len(fields) < 2 {
				fmt.Println("用法: cancel <任务号>")
				break
			}
			cid, cerr := strconv.Atoi(fields[1])
			if cerr != nil {
				fmt.Println("任务号必须是数字")
				break
			}
			e := findDL(cid)
			if e == nil {
				fmt.Println("任务不存在:", cid)
				break
			}
			if e.state != "运行中" {
				fmt.Printf("任务 #%d 状态为 %s，无需取消\n", e.id, e.state)
				break
			}
			e.task.Cancel()
			dlMu.Lock()
			e.state = "已取消"
			dlMu.Unlock()
			fmt.Printf("任务 #%d 已请求取消\n", e.id)
		case "share":
			// share <文件路径> [源URL] [群组密钥] —— 把本地文件做种共享
			// 源URL 可选（登记进清单，供下载方做 HTTP 兜底；留空 = 纯 P2P 共享）
			if len(fields) < 2 {
				fmt.Println("用法: share <文件路径> [源URL] [群组密钥]")
				break
			}
			shURL := ""
			grp := ""
			if len(fields) >= 3 {
				if strings.HasPrefix(fields[2], "http://") || strings.HasPrefix(fields[2], "https://") {
					shURL = fields[2]
					if len(fields) >= 4 {
						grp = fields[3]
					}
				} else {
					grp = fields[2]
				}
			}
			if err := node.ShareFile(shURL, grp, fields[1]); err != nil {
				fmt.Println("共享失败:", err)
			}
		case "shared":
			list := node.SharedFiles()
			if len(list) == 0 {
				fmt.Println("本机未共享任何文件（下载完成会自动共享；也可用 share 命令）")
				break
			}
			fmt.Println("本机共享（做种）文件:")
			for _, sh := range list {
				// FileKey 可能来自 tracker HTTP 清单（外部输入），截断展示必须防越界
				fk := sh.FileKey
				if len(fk) > 12 {
					fk = fk[:12]
				}
				fmt.Printf("  %s…  %s\n", fk, sh.Path)
			}
		case "diag":
			fmt.Print(node.Diagnose().String())
		case "sessions":
			outMu.Lock()
			for i, se := range sessions {
				cur := ""
				if se == current {
					cur = "  <- 当前"
				}
				fmt.Printf("  #%d  %s%s\n", i+1, se.sess.Remote(), cur)
			}
			outMu.Unlock()
		case "use":
			if len(fields) < 2 {
				break
			}
			idx, err := strconv.Atoi(fields[1])
			if err != nil {
				fmt.Println("无效序号")
				break
			}
			outMu.Lock()
			if idx < 1 || idx > len(sessions) {
				outMu.Unlock()
				fmt.Println("无效序号")
				break
			}
			current = sessions[idx-1]
			remote := current.sess.Remote()
			outMu.Unlock()
			fmt.Println("当前会话:", remote)
		case "close":
			if cur := getCurrent(); cur != nil {
				cur.sess.Close()
				fmt.Println("已关闭当前会话")
			}
		case "disconnect":
			// 用法: disconnect <对端ID>  断开与该对端的全部会话（含被连方向）
			if len(fields) >= 2 {
				var pid uint32
				if _, err := fmt.Sscanf(fields[1], "%d", &pid); err != nil {
					fmt.Println("用法: disconnect <对端ID>")
					break
				}
				fmt.Printf("已断开 %d 个会话（对端 %d）\n", node.DisconnectPeer(pid), pid)
			} else {
				fmt.Println("用法: disconnect <对端ID>")
			}
		case "disconnect-all":
			fmt.Printf("已断开全部 %d 个会话\n", node.DisconnectAll())
		case "rotatekey":
			// 在线更换本机 KEY：ID 不变、服务器连接不断、旧 KEY 立即失效
			nk, err := node.RotateKey()
			if err != nil {
				fmt.Println("换 KEY 失败:", err)
			} else {
				fmt.Println("新 KEY:", nk, "（ID 不变，旧 KEY 已失效）")
			}
		case "quit", "exit":
			node.Close()
			return
		case "help", "?":
			printHelp()
		default:
			fmt.Println("未知命令:", fields[0])
			printHelp()
		}
		fmt.Print("> ")
	}
}

// printHelp 输出可用命令列表。
func printHelp() {
	fmt.Println(`可用命令:
  connect <ID> <KEY>          连接对端节点
  send <文本>                 向当前会话发送消息
  ack <文本>                  发送需确认回执的消息
  broadcast <文本>            群发消息给全部会话
  sendfile <路径>             向当前会话发送文件
  share <文件路径> [源URL] [群组密钥]  做种共享（源URL 登记进清单供下载方 HTTP 兜底，留空为纯 P2P）
  shared                      查看本机已共享文件
  download <URL> [群组] [SHA256]      下载（支持 swarm 群组与完整性校验）
  downloads                   查看下载任务列表
  cancel <任务号>             取消下载任务
  stats                       查看会话统计
  diag                        诊断信息
  sessions                    列出全部会话
  use <序号>                  切换当前会话
  close                       关闭当前会话
  disconnect <对端ID>         断开与该对端的全部会话
  disconnect-all              断开全部会话
  rotatekey                   在线更换本机 KEY
  help | ?                    显示本帮助
  quit | exit                 退出`)
}
