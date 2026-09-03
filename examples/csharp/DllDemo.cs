// DllDemo.cs —— C# 通过 P/Invoke 调用 p2p.dll 完整演示（轮询模式）。
// 覆盖：节点启动（含 DeviceKey 固定身份）、群发、连接、双向消息、确认消息、
//       文件收发进度（P2P/HTTP 分块）、统计/诊断 JSON、事件轮询线程。
//
// 编译: csc DllDemo.cs   （或放入任意 C# 工程；.NET Framework 4.x / .NET 6+ 均可）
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

    // ----- p2p.dll C ABI 常用子集（完整 32 个导出见 cgo/p2p.h） -----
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
            throw new TypeLoadException($"p2p_event ABI mismatch: num3@{actualNum3} num4@{actualNum4} size={actualSize}");
    }

    const int EV_MESSAGE = 1, EV_SESSION_STATE = 2, EV_FILE_PROGRESS = 3, EV_FILE_DONE = 4;

    static string LastError()
    {
        var buf = new byte[8192];
        int n = p2p_last_error(buf, buf.Length);
        return n < 0 ? "(error)" : Encoding.UTF8.GetString(buf, 0, n);
    }

    static byte[] Utf8(string s) => s == null ? null : Encoding.UTF8.GetBytes(s);

    static string PtrToUtf8(IntPtr p, int len)
    {
        if (p == IntPtr.Zero || len == 0) return "";
        var b = new byte[len];
        Marshal.Copy(p, b, 0, len);
        return Encoding.UTF8.GetString(b);
    }

    /// ev.text 是 C 字符串（NUL 结尾，按实际长度分配）。按 256 固定拷贝会读过
    /// 分配末尾（堆越界读）；PtrToStringUTF8 以 NUL 为界精确读取。
    static string TextOf(IntPtr p) => p == IntPtr.Zero ? "" : Marshal.PtrToStringUTF8(p);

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
        Console.WriteLine("P2P 框架版本: " + p2p_version() + " " + Marshal.PtrToStringUTF8(p2p_version_string()));

        // 固定身份：同 deviceKey 永远得到同一 ID/KEY；改用 p2p_node_start 则每次启动新身份
        string deviceKey = Environment.GetEnvironmentVariable("P2P_DEVICE_KEY") ?? "csharp-demo-stable-key";
        long node = p2p_node_start_id(Utf8(server), Utf8("downloads"), Utf8("csharp-demo"), Utf8(deviceKey));
        if (node < 0) { Console.WriteLine("启动失败: " + LastError()); return; }

        var keyBuf = new byte[64];
        int keyLen = p2p_node_key(node, keyBuf, keyBuf.Length);
        Console.WriteLine("本机 ID : " + p2p_node_id(node));
        Console.WriteLine("本机 KEY: " + Encoding.UTF8.GetString(keyBuf, 0, Math.Max(0, keyLen)));
        Console.WriteLine("本机 NAT: " + p2p_node_nat(node));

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
