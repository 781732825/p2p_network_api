// Demo.java — Java 通过 JNA 调用 p2p.dll / libp2p.so 演示。
// 编译与运行:
//   1. 下载 JNA: https://github.com/java-native-access/jna
//   2. javac -cp jna.jar Demo.java
//   3. java -cp .:jna.jar Demo <服务器地址> <对端ID> <对端KEY>
import com.sun.jna.*;
import com.sun.jna.ptr.*;
import com.sun.jna.Structure;
import java.util.Arrays;
import java.util.List;
import java.util.Scanner;

public class Demo {
    // ----- p2p_event 结构体 -----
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

    // ----- JNA 接口映射 -----
    public interface P2P extends Library {
        P2P INSTANCE = Native.load(
            System.getProperty("os.name").toLowerCase().contains("win") ? "p2p" : "p2p",
            P2P.class
        );

        int p2p_version();
        long p2p_node_start(String server, String downloadDir, String name);
        void p2p_node_stop(long node);
        long p2p_node_id(long node);
        int p2p_node_key(long node, byte[] buf, int cap);
        int p2p_node_nat(long node);
        long p2p_connect(long node, String peerId, String key);
        int p2p_send(long session, byte[] data, int len);
        long p2p_send_file(long session, String path);
        void p2p_close_session(long session);
        int p2p_poll_event(long node, P2PEvent ev);
        int p2p_last_error(byte[] buf, int cap);
    }

    static final int P2P_EV_MESSAGE = 1;
    static final int P2P_EV_SESSION_STATE = 2;
    static final int P2P_EV_FILE_PROGRESS = 3;
    static final int P2P_EV_FILE_DONE = 4;

    public static void main(String[] args) {
        if (args.length < 3) {
            System.out.println("用法: Demo <服务器地址> <对端ID> <对端KEY>");
            return;
        }
        P2P p2p = P2P.INSTANCE;
        System.out.println("P2P v" + p2p.p2p_version());

        long node = p2p.p2p_node_start(args[0], "downloads", "");
        if (node < 0) {
            byte[] err = new byte[4096];
            p2p.p2p_last_error(err, err.length);
            System.out.println("启动失败: " + new String(err).trim());
            return;
        }

        byte[] keyBuf = new byte[64];
        int keyLen = p2p.p2p_node_key(node, keyBuf, keyBuf.length);
        System.out.println("本机 ID : " + p2p.p2p_node_id(node));
        System.out.println("本机 KEY: " + new String(keyBuf, 0, keyLen));
        System.out.println("本机 NAT: " + p2p.p2p_node_nat(node));

        long sess = p2p.p2p_connect(node, args[1], args[2]);
        if (sess < 0) {
            byte[] err = new byte[4096];
            p2p.p2p_last_error(err, err.length);
            System.out.println("连接失败:\n" + new String(err).trim());
            p2p.p2p_node_stop(node);
            return;
        }
        System.out.println("连接成功! 输入消息发送，quit 退出");

        // 事件轮询线程
        Thread pollThread = new Thread(() -> {
            P2PEvent ev = new P2PEvent();
            while (true) {
                if (p2p.p2p_poll_event(node, ev) == 0) {
                    try { Thread.sleep(20); } catch (InterruptedException e) { break; }
                    continue;
                }
                switch (ev.ev_type) {
                case P2P_EV_MESSAGE:
                    byte[] msg = ev.data.getByteArray(0, ev.data_len);
                    System.out.println("[消息] " + new String(msg));
                    break;
                case P2P_EV_SESSION_STATE:
                    System.out.println(ev.num1 == 1 ? "[+] 会话连入" : "[-] 会话关闭");
                    break;
                case P2P_EV_FILE_PROGRESS:
                    if (ev.num2 > 0)
                        System.out.printf("\r[文件] %.1f%%  %.2f MB/s",
                            ev.num1 * 100.0 / ev.num2, ev.speed / 1024 / 1024);
                    break;
                case P2P_EV_FILE_DONE:
                    System.out.println(ev.num1 == 1 ? "\n[文件] 完成" : "\n[文件] 失败");
                    break;
                }
            }
        });
        pollThread.setDaemon(true);
        pollThread.start();

        Scanner scanner = new Scanner(System.in);
        while (true) {
            String line = scanner.nextLine();
            if (line == null || line.equals("quit") || line.equals("exit")) break;
            byte[] data = line.getBytes(java.nio.charset.StandardCharsets.UTF_8);
            p2p.p2p_send(sess, data, data.length);
        }
        p2p.p2p_close_session(sess);
        p2p.p2p_node_stop(node);
    }
}