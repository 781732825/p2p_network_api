// C# 通过 P/Invoke 调用 p2p.dll 的完整示例。
// 编译: csc DllDemo.cs  (或放入任意 C# 工程)
// 运行: DllDemo.exe <服务器地址>   例如 DllDemo.exe 127.0.0.1:9000
using System;
using System.Runtime.InteropServices;
using System.Text;

class DllDemo
{
    // ----- p2p.dll C ABI -----
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern long p2p_node_start(string server, string downloadDir, string name);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern long p2p_node_id(long node);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern int p2p_node_key(long node, byte[] buf, int cap);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern int p2p_node_nat(long node);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern long p2p_connect(long node, string peerId, string key);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern int p2p_send(long session, byte[] data, int len);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern long p2p_send_file(long session, string path);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern void p2p_close_session(long session);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern void p2p_node_stop(long node);
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern int p2p_last_error(byte[] buf, int cap);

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
    [DllImport("p2p.dll", CallingConvention = CallingConvention.Winapi)] static extern int p2p_poll_event(long node, ref P2PEvent ev);

    static DllDemo()
    {
        int expectedNum3 = IntPtr.Size == 4 ? 64 : 72;
        int expectedNum4 = expectedNum3 + sizeof(long);
        int expectedSize = IntPtr.Size == 4 ? 80 : 88;
        int actualNum3 = Marshal.OffsetOf(typeof(P2PEvent), "num3").ToInt32();
        int actualNum4 = Marshal.OffsetOf(typeof(P2PEvent), "num4").ToInt32();
        int actualSize = Marshal.SizeOf(typeof(P2PEvent));
        if (actualNum3 != expectedNum3 || actualNum4 != expectedNum4 || actualSize != expectedSize)
            throw new TypeLoadException("p2p_event ABI mismatch");
    }
    const int EV_MESSAGE = 1, EV_SESSION_STATE = 2, EV_FILE_PROGRESS = 3, EV_FILE_DONE = 4;

    static string LastError()
    {
        var buf = new byte[4096];
        int n = p2p_last_error(buf, buf.Length);
        return n < 0 ? "(buffer too small)" : Encoding.UTF8.GetString(buf, 0, n);
    }

    static string PtrToUtf8(IntPtr p, int len)
    {
        if (p == IntPtr.Zero || len == 0) return "";
        var b = new byte[len];
        Marshal.Copy(p, b, 0, len);
        return Encoding.UTF8.GetString(b);
    }

    [STAThread]
    static void Main(string[] args)
    {
        string server = args.Length > 0 ? args[0] : "127.0.0.1:9000";

        long node = p2p_node_start(server, "downloads", "");
        if (node < 0) { Console.WriteLine("启动失败: " + LastError()); return; }

        var keyBuf = new byte[64];
        int keyLen = p2p_node_key(node, keyBuf, keyBuf.Length);
        Console.WriteLine("本机 ID : " + p2p_node_id(node));
        Console.WriteLine("本机 KEY: " + Encoding.UTF8.GetString(keyBuf, 0, keyLen));
        Console.WriteLine("本机 NAT: " + p2p_node_nat(node));

        Console.WriteLine("输入对端 ID 和 KEY 开始连接，输入格式: <ID> <KEY>，直接回车退出");
        var line = Console.ReadLine();
        if (line == null || line.Trim() == "") { p2p_node_stop(node); return; }
        var parts = line.Trim().Split(' ');
        if (parts.Length < 2) { Console.WriteLine("参数错误"); return; }

        long sess = p2p_connect(node, parts[0], parts[1]);
        if (sess < 0) { Console.WriteLine("连接失败:\n" + LastError()); p2p_node_stop(node); return; }
        Console.WriteLine("连接成功! 输入消息发送，quit 退出。");

        // 后台线程轮询事件
        var pollThread = new System.Threading.Thread(() =>
        {
            var ev = new P2PEvent();
            while (true)
            {
                if (p2p_poll_event(node, ref ev) == 0) { System.Threading.Thread.Sleep(20); continue; }
                switch (ev.evType)
                {
                    case EV_MESSAGE:
                        Console.WriteLine("[消息] " + PtrToUtf8(ev.data, ev.dataLen));
                        break;
                    case EV_SESSION_STATE:
                        Console.WriteLine(ev.num1 == 1 ? "[+] 会话连入: " + PtrToUtf8(ev.text, 256)
                                                       : "[-] 会话关闭: " + PtrToUtf8(ev.text, 256));
                        break;
                    case EV_FILE_PROGRESS:
                        if (ev.num2 > 0)
                            Console.Write("[文件] {0:F1}%  {1:F2} MB/s\r", ev.num1 * 100.0 / ev.num2, ev.speed / 1024 / 1024);
                        break;
                    case EV_FILE_DONE:
                        Console.WriteLine(ev.num1 == 1 ? "[文件] 传输完成并通过校验" : "[文件] 传输失败: " + PtrToUtf8(ev.text, 256));
                        break;
                }
            }
        });
        pollThread.IsBackground = true;
        pollThread.Start();

        while (true)
        {
            var cmd = Console.ReadLine();
            if (cmd == null || cmd.Trim() == "quit") break;
            if (!string.IsNullOrEmpty(cmd))
                p2p_send(sess, Encoding.UTF8.GetBytes(cmd), Encoding.UTF8.GetByteCount(cmd));
        }
        p2p_close_session(sess);
        p2p_node_stop(node);
    }
}
