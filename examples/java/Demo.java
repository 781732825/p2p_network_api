// Demo.java — Java 通过 JNA 调用 p2p.dll / libp2p.so 完整演示（轮询模式）。
// 覆盖：节点启动（含 DeviceKey 固定身份）、群发、连接、双向消息、确认消息、
//       文件收发进度（P2P/HTTP 分块）、统计/诊断 JSON、优雅退出。
//
// 前置：下载 JNA（https://github.com/java-native-access/jna）jna.jar 与 jna-platform.jar
// 编译: javac -cp "jna.jar;jna-platform.jar" Demo.java     (Linux 用 : 分隔)
// 运行: java -cp ".;jna.jar;jna-platform.jar" -Djna.library.path=<so/dll目录> \
//           Demo <服务器地址> <对端ID> <对端KEY>
// Linux 提示: -Djna.library.path=../../dist 会自动匹配 libp2p.so
import com.sun.jna.*;
import com.sun.jna.Structure;
import java.nio.charset.StandardCharsets;
import java.util.Arrays;
import java.util.List;
import java.util.Scanner;

public class Demo {
    /** p2p_event 结构（与 cgo/p2p.h 一致；64 位总长 88，num3@72 num4@80） */
    @Structure.FieldOrder({"ev_type", "session", "file_id", "num1", "num2",
                           "speed", "text", "data", "data_len", "num3", "num4"})
    public static class P2PEvent extends Structure {
        public int ev_type;
        public long session;
        public long file_id;
        public long num1;
        public long num2;
        public double speed;
        public Pointer text;
        public Pointer data;
        public int data_len;
        public long num3;
        public long num4;

        @Override
        protected List<String> getFieldOrder() {
            return Arrays.asList("ev_type", "session", "file_id", "num1", "num2",
                                 "speed", "text", "data", "data_len", "num3", "num4");
        }
    }

    public interface P2P extends Library {
        P2P INSTANCE = Native.load(
            System.getProperty("os.name", "").toLowerCase().contains("win") ? "p2p" : "p2p",
            P2P.class);

        int p2p_version();
        String p2p_version_string();
        long p2p_node_start(String server, String downloadDir, String name);
        long p2p_node_start_id(String server, String downloadDir, String name, String deviceKey);
        void p2p_node_stop(long node);
        long p2p_node_id(long node);
        int p2p_node_key(long node, byte[] buf, int cap);
        int p2p_node_nat(long node);
        long p2p_connect(long node, String peerId, String key);
        int p2p_send(long session, byte[] data, int len);
        int p2p_send_with_ack(long session, byte[] data, int len, int timeoutMs);
        int p2p_broadcast_message(long node, byte[] data, int len);
        long p2p_send_file(long session, String path);
        void p2p_close_session(long session);
        int p2p_close_peer(long node, String peerId);
        int p2p_disconnect_all(long node);
        int p2p_rotate_key(long node, byte[] buf, int cap);
        int p2p_poll_event(long node, P2PEvent ev);
        int p2p_get_stats(long node, byte[] buf, int cap);
        int p2p_diagnose(long node, byte[] buf, int cap);
        int p2p_last_error(byte[] buf, int cap);
    }

    static final int P2P_EV_MESSAGE = 1;
    static final int P2P_EV_SESSION_STATE = 2;
    static final int P2P_EV_FILE_PROGRESS = 3;
    static final int P2P_EV_FILE_DONE = 4;

    static String lastError(P2P p2p) {
        byte[] buf = new byte[8192];
        int n = p2p.p2p_last_error(buf, buf.length);
        return n < 0 ? "(error)" : new String(buf, 0, n, StandardCharsets.UTF_8);
    }

    /** 读统计/诊断 JSON；返回负值=所需大小，自动扩容重取。 */
    static String readJson(P2P p2p, long node, boolean stats) {
        int size = 65536;
        for (int i = 0; i < 2; i++) {
            byte[] buf = new byte[size];
            int n = stats ? p2p.p2p_get_stats(node, buf, size) : p2p.p2p_diagnose(node, buf, size);
            if (n >= 0) return new String(buf, 0, n, StandardCharsets.UTF_8);
            size = -n;
        }
        return "";
    }

    public static void main(String[] args) {
        if (args.length < 3) {
            System.out.println("用法: Demo <服务器地址> <对端ID> <对端KEY>");
            return;
        }
        P2P p2p = P2P.INSTANCE;
        System.out.println("P2P 框架版本: " + p2p.p2p_version() + " " + p2p.p2p_version_string());

        // 固定身份（同 deviceKey 永远同 ID/KEY）；改用 p2p_node_start(server, dir, name) 则为一次性身份
        String deviceKey = System.getenv().getOrDefault("P2P_DEVICE_KEY", "java-demo-stable-key");
        long node = p2p.p2p_node_start_id(args[0], "downloads", "java-demo", deviceKey);
        if (node < 0) {
            System.out.println("启动失败: " + lastError(p2p));
            return;
        }

        byte[] keyBuf = new byte[64];
        int keyLen = p2p.p2p_node_key(node, keyBuf, keyBuf.length);
        System.out.println("本机 ID : " + p2p.p2p_node_id(node));
        System.out.println("本机 KEY: " + new String(keyBuf, 0, Math.max(0, keyLen), StandardCharsets.UTF_8));
        System.out.println("本机 NAT: " + p2p.p2p_node_nat(node));

        long sess = p2p.p2p_connect(node, args[1], args[2]);
        if (sess < 0) {
            System.out.println("连接失败:\n" + lastError(p2p));
            p2p.p2p_node_stop(node);
            return;
        }
        System.out.println("连接成功! 命令: 直接输入发消息 / sendfile <路径> / ack <文本> / bc <文本> / dc <对端ID> / dall / rotatekey / quit");

        // 群发演示
        byte[] bcMsg = "hello to all sessions".getBytes(StandardCharsets.UTF_8);
        System.out.println("群发完成: " + p2p.p2p_broadcast_message(node, bcMsg, bcMsg.length) + " 个会话收到");

        Thread poller = new Thread(() -> {
            P2PEvent ev = new P2PEvent();
            while (!Thread.currentThread().isInterrupted()) {
                if (p2p.p2p_poll_event(node, ev) == 0) {
                    try { Thread.sleep(20); } catch (InterruptedException e) { break; }
                    continue;
                }
                switch (ev.ev_type) {
                case P2P_EV_MESSAGE: {
                    String msg = ev.data == null ? ""
                        : new String(ev.data.getByteArray(0, ev.data_len), StandardCharsets.UTF_8);
                    System.out.println("[消息·会话" + ev.session + "] " + msg);
                    break;
                }
                case P2P_EV_SESSION_STATE:
                    System.out.println((ev.num1 == 1 ? "[+] 会话连入: " : "[-] 会话关闭: ")
                        + (ev.text == null ? "" : ev.text.getString(0)));
                    break;
                case P2P_EV_FILE_PROGRESS:
                    if (ev.num2 > 0)
                        System.out.printf("\r[文件] %.1f%%  %.2f MB/s  [P2P块:%d HTTP块:%d]",
                            ev.num1 * 100.0 / ev.num2, ev.speed / 1024 / 1024, ev.num3, ev.num4);
                    break;
                case P2P_EV_FILE_DONE:
                    System.out.println(ev.num1 == 1 ? "\n[文件] 完成" : "\n[文件] 失败");
                    break;
                }
            }
        });
        poller.setDaemon(true);
        poller.start();

        Scanner scanner = new Scanner(System.in);
        try {
            while (scanner.hasNextLine()) {
                String line = scanner.nextLine();
                if (line == null || line.equals("quit") || line.equals("exit")) break;
                if (line.startsWith("sendfile ")) {
                    p2p.p2p_send_file(sess, line.substring(9).trim());
                } else if (line.startsWith("ack ")) {
                    byte[] data = line.substring(4).trim().getBytes(StandardCharsets.UTF_8);
                    System.out.println(p2p.p2p_send_with_ack(sess, data, data.length, 5000) == 0
                        ? "对方已确认收到" : "未获确认（超时）");
                } else if (line.startsWith("bc ")) {
                    byte[] data = line.substring(3).trim().getBytes(StandardCharsets.UTF_8);
                    System.out.println("群发: " + p2p.p2p_broadcast_message(node, data, data.length) + " 个会话收到");
                } else if (line.startsWith("dc ")) {
                    // 断开与指定对端的全部会话（含被连方向）；返回关闭数
                    System.out.println("已断开 " + p2p.p2p_close_peer(node, line.substring(3).trim()) + " 个会话");
                } else if (line.equals("dall")) {
                    // 断开全部会话（节点保持在线，仍可连接/被连入）
                    System.out.println("已断开全部 " + p2p.p2p_disconnect_all(node) + " 个会话");
                } else if (line.equals("rotatekey")) {
                    // 在线更换本机 KEY：ID 不变、服务器连接不断、旧 KEY 立即失效
                    byte[] kb = new byte[64];
                    int kn = p2p.p2p_rotate_key(node, kb, kb.length);
                    if (kn < 0) {
                        kb = new byte[-kn];
                        kn = p2p.p2p_rotate_key(node, kb, kb.length);
                    }
                    System.out.println(kn > 0
                        ? "新 KEY: " + new String(kb, 0, kn, StandardCharsets.UTF_8) + "（ID 不变，旧 KEY 已失效）"
                        : "换 KEY 失败");
                } else if (line.equals("stats")) {
                    System.out.println(readJson(p2p, node, true));
                } else if (line.equals("diag")) {
                    System.out.println(readJson(p2p, node, false));
                } else if (!line.isEmpty()) {
                    byte[] data = line.getBytes(StandardCharsets.UTF_8);
                    p2p.p2p_send(sess, data, data.length);
                }
            }
        } finally {
            System.out.println("── 统计 ──\n" + readJson(p2p, node, true));
            System.out.println("── 诊断 ──\n" + readJson(p2p, node, false));
            p2p.p2p_close_session(sess);
            p2p.p2p_node_stop(node);
        }
    }
}
