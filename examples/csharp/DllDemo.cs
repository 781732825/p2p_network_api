// DllDemo.cs —— C# 通过 P/Invoke 调用 p2p.dll 完整演示（轮询模式）。
// 覆盖：节点启动（含 DeviceKey 固定身份）、群发、连接、双向消息、确认消息、
//       文件收发进度（P2P/HTTP 分块）、统计/诊断 JSON、事件轮询线程。
//
// 编译: csc DllDemo.cs   （或放入任意 C# 工程）
//       语言版本要求 C# 5 及以上（.NET Framework 4.0 自带的 csc.exe 即可编译）；
//       刻意不用插值字符串 / 表达式体 / PtrToStringUTF8，以兼容 4.0 的 BCL。
// 运行: DllDemo.exe <服务器地址> <对端ID> <对端KEY>
//       注意 p2p-windows-amd64.dll（64 位）或 p2p-windows-386.dll（32 位）
//       均需改名为 p2p.dll、与本程序位数一致并放在同目录。
using System;
using System.Runtime.InteropServices;
using System.Text;
using System.Threading;

class DllDemo
{
    const string DllName = "p2p.dll";

    // ----- p2p.dll C ABI 常用子集（完整 33 个导出见 cgo/p2p.h） -----
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_version();
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern IntPtr p2p_version_string();
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern long p2p_node_start(byte[] server, byte[] downloadDir, byte[] name);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern long p2p_node_start_id(byte[] server, byte[] downloadDir, byte[] name, byte[] deviceKey);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern void p2p_node_stop(long node);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern long p2p_node_id(long node);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_node_key(long node, byte[] buf, int cap);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_node_nat(long node);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern long p2p_connect(long node, byte[] peerId, byte[] key);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_send(long session, byte[] data, int len);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_send_with_ack(long session, byte[] data, int len, int timeoutMs);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_broadcast_message(long node, byte[] data, int len);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern long p2p_send_file(long session, byte[] path);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern void p2p_close_session(long session);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_close_peer(long node, string peerId);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_disconnect_all(long node);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_rotate_key(long node, byte[] buf, int cap);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_poll_event(long node, ref P2PEvent ev);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_get_stats(long node, byte[] buf, int cap);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_diagnose(long node, byte[] buf, int cap);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_last_error(byte[] buf, int cap);
    // 节点级上下行限速（字节/秒，0 = 不限）
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern void p2p_set_upload_limit(long node, long bytesPerSec);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern void p2p_set_download_limit(long node, long bytesPerSec);
    // 群组准入前置校验：0 = 可加入；<0 = 被拒，原因写入 errBuf
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_ensure_group(long node, byte[] groupKey, byte[] errBuf, int cap);
    // swarm 下载：groupKey 非空才有 P2P 加速（空 = 纯 HTTP）
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern long p2p_download_file(long node, byte[] url, byte[] groupKey, byte[] outputPath);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern long p2p_download_file_sha(long node, byte[] url, byte[] groupKey, byte[] outputPath, byte[] sha256Hex);
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern void p2p_download_cancel(long task);
    // 做种共享：0 = 成功，-1 = 失败（与其它函数返回句柄不一致）
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_share_file(long node, byte[] url, byte[] groupKey, byte[] path);
    // 运行时更新群组密钥表（JSON 数组文本，"[]" 清空）
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_set_swarm_keys(long node, byte[] keysJson);
    // 群组成员/共享清单（JSON，分页）；负值 = 所需缓冲大小
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_group_members(long node, byte[] group, int page, int size, byte[] buf, int cap);
    // 进程级下载并发度
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern void p2p_set_download_workers(int workers);
    // 信令 HMAC 密钥（进程级）；服务器配了 api_secret 时必须一致，要在 node_start 之前调用
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern void p2p_set_api_secret(byte[] key);
    // 回调模式：注册委托后事件由内部协程直接投递，无需轮询。
    // C# 侧需用 [UnmanagedFunctionPointer] 声明委托并保持引用存活（否则被 GC）；
    // 本示例保持轮询以展示事件结构，回调模式见 examples/python/callbacks_demo.py。
    [DllImport(DllName, CallingConvention = CallingConvention.Winapi)] static extern int p2p_set_callbacks(long node, IntPtr msgCB, IntPtr stateCB, IntPtr progCB, IntPtr doneCB);

    [StructLayout(LayoutKind.Sequential)]
    struct P2PEvent
    {
        public int evType;
        public long session;
        public long fileId;
        public long num1;
        public long num2;
        public double speed;
        public IntPtr text;
        public IntPtr data;
        public int dataLen;
        public long num3;
        public long num4;
    }

    // 启动时校验 p2p_event 布局与 DLL ABI 一致（32 位: num3@64 总长80；64 位: num3@72 总长88）
    static DllDemo()
    {
        int expectedNum3 = IntPtr.Size == 4 ? 64 : 72;
        int expectedNum4 = expectedNum3 + sizeof(long);
        int expectedSize = IntPtr.Size == 4 ? 80 : 88;
        int actualNum3 = Marshal.OffsetOf(typeof(P2PEvent), "num3").ToInt32();
        int actualNum4 = Marshal.OffsetOf(typeof(P2PEvent), "num4").ToInt32();
        int actualSize = Marshal.SizeOf(typeof(P2PEvent));
        if (actualNum3 != expectedNum3 || actualNum4 != expectedNum4 || actualSize != expectedSize)
            throw new TypeLoadException(string.Format(
                    "p2p_event ABI mismatch: num3@{0} num4@{1} size={2}",
                    actualNum3, actualNum4, actualSize));
    }

    const int EV_MESSAGE = 1, EV_SESSION_STATE = 2, EV_FILE_PROGRESS = 3, EV_FILE_DONE = 4;

    static string LastError()
    {
        var buf = new byte[8192];
        int n = p2p_last_error(buf, buf.Length);
        return n < 0 ? "(error)" : Encoding.UTF8.GetString(buf, 0, n);
    }

    static byte[] Utf8(string s)
    {
        return s == null ? null : Encoding.UTF8.GetBytes(s);
    }

    static string PtrToUtf8(IntPtr p, int len)
    {
        if (p == IntPtr.Zero || len == 0) return "";
        var b = new byte[len];
        Marshal.Copy(p, b, 0, len);
        return Encoding.UTF8.GetString(b);
    }

    /// ev.text 是 C 字符串（NUL 结尾，按实际长度分配）。按 256 固定拷贝会读过
    /// 分配末尾（堆越界读）；这里以 NUL 为界精确读取。
    ///
    /// 不用 Marshal.PtrToStringUTF8：它要求 .NET Framework 4.7.1+ / .NET Core，
    /// 而示例的目标是"Framework 4.x 也能编"（4.0 自带的 csc 就没有这个 API）。
    static string TextOf(IntPtr p)
    {
        if (p == IntPtr.Zero) return "";
        return Utf8ToString(p);
    }

    /// 从非托管内存读 NUL 结尾的 UTF-8 字符串。
    /// 先按字节找 NUL（不信任长度），再整体解码——避免越界读与截断多字节序列。
    static string Utf8ToString(IntPtr p)
    {
        // 逐字节 ReadByte 找 NUL（不要求 /unsafe，代价是多次 P/Invoke 读一字节；
        // 事件文本只有几十字节，可接受）。
        int n = 0;
        while (Marshal.ReadByte(p, n) != 0) n++;
        if (n == 0) return "";
        var buf = new byte[n];
        Marshal.Copy(p, buf, 0, n);
        return Encoding.UTF8.GetString(buf);
    }

    /// 读取统计/诊断 JSON；DLL 返回负值 = 所需缓冲大小，自动扩容重取。
    static string ReadJson(long node, bool stats)
    {
        int size = 65536;
        for (int i = 0; i < 2; i++)
        {
            var buf = new byte[size];
            int n = stats ? p2p_get_stats(node, buf, size) : p2p_diagnose(node, buf, size);
            if (n >= 0) return Encoding.UTF8.GetString(buf, 0, n);
            size = -n;
        }
        return "";
    }

    static void Main(string[] args)
    {
        if (args.Length < 3)
        {
            Console.WriteLine("用法: DllDemo <服务器地址> <对端ID> <对端KEY>");
            return;
        }
        string server = args[0];
        Console.WriteLine("P2P 框架版本: " + p2p_version() + " " + TextOf(p2p_version_string()));

        // 固定身份：同 deviceKey 永远得到同一 ID/KEY；改用 p2p_node_start 则每次启动新身份
        string deviceKey = Environment.GetEnvironmentVariable("P2P_DEVICE_KEY") ?? "csharp-demo-stable-key";
        // 服务器配置了 api_secret 时必须先设（进程级，要在 node_start 之前）
        var apiSecret = Environment.GetEnvironmentVariable("P2P_API_SECRET");
        if (!string.IsNullOrEmpty(apiSecret))
        {
            p2p_set_api_secret(Utf8(apiSecret));
            Console.WriteLine("API secret 已设置");
        }

        long node = p2p_node_start_id(Utf8(server), Utf8("downloads"), Utf8("csharp-demo"), Utf8(deviceKey));
        if (node < 0) { Console.WriteLine("启动失败: " + LastError()); return; }

        var keyBuf = new byte[64];
        int keyLen = p2p_node_key(node, keyBuf, keyBuf.Length);
        Console.WriteLine("本机 ID : " + p2p_node_id(node));
        Console.WriteLine("本机 KEY: " + Encoding.UTF8.GetString(keyBuf, 0, Math.Max(0, keyLen)));
        Console.WriteLine("本机 NAT: " + p2p_node_nat(node));

        // 限速示例：设了 P2P_LIMIT_KBPS 才开启（默认不限速）
        var limitEnv = Environment.GetEnvironmentVariable("P2P_LIMIT_KBPS");
        if (!string.IsNullOrEmpty(limitEnv))
        {
            long bps = long.Parse(limitEnv) * 1024;
            p2p_set_upload_limit(node, bps);
            p2p_set_download_limit(node, bps);
            Console.WriteLine(string.Format("已限速: {0} KB/s（上下行各一）", limitEnv));
        }

        // 群组准入前置校验（可选）：设了环境变量才跑
        var groupKey = Environment.GetEnvironmentVariable("P2P_GROUP_KEY");
        if (!string.IsNullOrEmpty(groupKey))
        {
            var gerr = new byte[512];
            int rc = p2p_ensure_group(node, Utf8(groupKey), gerr, gerr.Length);
            if (rc == 0)
            {
                Console.WriteLine("群组准入: 允许接入");
            }
            else
            {
                int n = Array.IndexOf(gerr, (byte)0);
                if (n < 0) n = gerr.Length;
                Console.WriteLine(string.Format("群组准入: 被拒（{0}）- {1}",
                    rc, System.Text.Encoding.UTF8.GetString(gerr, 0, n)));
            }
        }

        // ---- swarm：P2P 加速下载 / 做种 / 群组密钥 / 成员查询 ----
        var dlURL = Environment.GetEnvironmentVariable("P2P_DL_URL");
        var dlGroup = Environment.GetEnvironmentVariable("P2P_GROUP_KEY") ?? "";
        if (!string.IsNullOrEmpty(dlURL))
        {
            long task = p2p_download_file(node, Utf8(dlURL), Utf8(dlGroup), Utf8("downloads/demo.bin"));
            if (task >= 0)
                Console.WriteLine(string.Format("下载任务已提交（句柄 {0}），进度见事件循环", task));
            else
                Console.WriteLine("提交下载失败: " + LastError());
            // 取消在途任务：p2p_download_cancel(task);
        }

        var shareURL = Environment.GetEnvironmentVariable("P2P_SHARE_URL");
        var sharePath = Environment.GetEnvironmentVariable("P2P_SHARE_PATH");
        if (!string.IsNullOrEmpty(shareURL) && !string.IsNullOrEmpty(sharePath))
        {
            int rc = p2p_share_file(node, Utf8(shareURL), Utf8(dlGroup), Utf8(sharePath));
            Console.WriteLine(rc == 0 ? "做种已发布: " + sharePath : "做种失败: " + LastError());
        }

        var keysJson = Environment.GetEnvironmentVariable("P2P_SWARM_KEYS_JSON");
        if (!string.IsNullOrEmpty(keysJson))
            Console.WriteLine(p2p_set_swarm_keys(node, Utf8(keysJson)) == 0
                ? "群组密钥表已更新" : "群组密钥表更新失败");

        var workers = Environment.GetEnvironmentVariable("P2P_DOWNLOAD_WORKERS");
        if (!string.IsNullOrEmpty(workers))
            p2p_set_download_workers(int.Parse(workers));

        if (!string.IsNullOrEmpty(dlGroup))
        {
            var mbuf = new byte[65536];
            int mn = p2p_group_members(node, Utf8(dlGroup), 1, 100, mbuf, mbuf.Length);
            if (mn > 0)
                Console.WriteLine("群组成员/清单（JSON，前 200 字节）: "
                    + System.Text.Encoding.UTF8.GetString(mbuf, 0, Math.Min(200, mn)) + "...");
            else
                Console.WriteLine("群组查询失败或群组不存在");
        }

        long sess = p2p_connect(node, Utf8(args[1]), Utf8(args[2]));
        if (sess < 0)
        {
            Console.WriteLine("连接失败:\n" + LastError());
            p2p_node_stop(node);
            return;
        }
        Console.WriteLine("连接成功! 命令: 直接输入发消息 / sendfile <路径> / ack <文本> / bc <文本> / dc <对端ID> / dall / rotatekey / quit");

        // 群发演示：向本节点全部活动会话统一发送
        var bcMsg = Encoding.UTF8.GetBytes("hello to all sessions");
        Console.WriteLine("群发完成: " + p2p_broadcast_message(node, bcMsg, bcMsg.Length) + " 个会话收到");

        // 后台轮询事件
        var stopping = new ManualResetEvent(false);
        var pollThread = new Thread(() =>
        {
            var ev = new P2PEvent();
            while (!stopping.WaitOne(0))
            {
                if (p2p_poll_event(node, ref ev) == 0) { Thread.Sleep(20); continue; }
                switch (ev.evType)
                {
                    case EV_MESSAGE:
                        Console.WriteLine("[消息·会话" + ev.session + "] " + PtrToUtf8(ev.data, ev.dataLen));
                        break;
                    case EV_SESSION_STATE:
                        Console.WriteLine(ev.num1 == 1 ? "[+] 会话连入: " + TextOf(ev.text)
                                                       : "[-] 会话关闭: " + TextOf(ev.text));
                        break;
                    case EV_FILE_PROGRESS:
                        if (ev.num2 > 0)
                            Console.Write("[文件] {0:F1}%  {1:F2} MB/s  [P2P块:{2} HTTP块:{3}]\r",
                                ev.num1 * 100.0 / ev.num2, ev.speed / 1024 / 1024, ev.num3, ev.num4);
                        break;
                    case EV_FILE_DONE:
                        Console.WriteLine(ev.num1 == 1 ? "\n[文件] 传输完成并通过校验"
                                                       : "\n[文件] 传输失败: " + TextOf(ev.text));
                        break;
                }
            }
        });
        pollThread.IsBackground = true;
        pollThread.Start();

        try
        {
            while (true)
            {
                var cmd = Console.ReadLine();
                if (cmd == null || cmd.Trim() == "quit" || cmd.Trim() == "exit") break;
                if (string.IsNullOrEmpty(cmd)) continue;
                if (cmd.StartsWith("sendfile "))
                {
                    p2p_send_file(sess, Utf8(cmd.Substring(9).Trim()));
                }
                else if (cmd.StartsWith("ack "))
                {
                    var data = Encoding.UTF8.GetBytes(cmd.Substring(4).Trim());
                    Console.WriteLine(p2p_send_with_ack(sess, data, data.Length, 5000) == 0
                        ? "对方已确认收到" : "未获确认（超时）");
                }
                else if (cmd.StartsWith("bc "))
                {
                    var data = Encoding.UTF8.GetBytes(cmd.Substring(3).Trim());
                    Console.WriteLine("群发: " + p2p_broadcast_message(node, data, data.Length) + " 个会话收到");
                }
                else if (cmd.StartsWith("dc "))
                {
                    // 断开与指定对端的全部会话（含被连方向）；返回关闭数
                    Console.WriteLine("已断开 " + p2p_close_peer(node, cmd.Substring(3).Trim()) + " 个会话");
                }
                else if (cmd == "dall")
                {
                    // 断开全部会话（节点保持在线，仍可连接/被连入）
                    Console.WriteLine("已断开全部 " + p2p_disconnect_all(node) + " 个会话");
                }
                else if (cmd == "rotatekey")
                {
                    // 在线更换本机 KEY：ID 不变、服务器连接不断、旧 KEY 立即失效
                    var kb = new byte[64];
                    int kn = p2p_rotate_key(node, kb, kb.Length);
                    if (kn < 0) { kb = new byte[-kn]; kn = p2p_rotate_key(node, kb, kb.Length); }
                    Console.WriteLine(kn > 0
                        ? "新 KEY: " + Encoding.UTF8.GetString(kb, 0, kn) + "（ID 不变，旧 KEY 已失效）"
                        : "换 KEY 失败");
                }
                else if (cmd == "stats")
                {
                    Console.WriteLine(ReadJson(node, true));
                }
                else if (cmd == "diag")
                {
                    Console.WriteLine(ReadJson(node, false));
                }
                else
                {
                    var data = Encoding.UTF8.GetBytes(cmd);
                    p2p_send(sess, data, data.Length);
                }
            }
        }
        finally
        {
            Console.WriteLine("── 统计 ──\n" + ReadJson(node, true));
            Console.WriteLine("── 诊断 ──\n" + ReadJson(node, false));
            stopping.Set();
            p2p_close_session(sess);
            p2p_node_stop(node);
        }
    }
}
