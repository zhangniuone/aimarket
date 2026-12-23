package aimarket.node;

import android.app.*;
import android.content.*;
import android.net.*;
import android.os.*;
import java.io.*;
import java.lang.Process;
import java.net.InetAddress;
import java.nio.charset.StandardCharsets;

/** 在前台服务中运行节点程序，并把当前网络信息告诉它。 */
public class NodeService extends Service {
    static volatile Process process;
    static volatile String url = "", output = "";
    private ConnectivityManager.NetworkCallback callback;
    private PowerManager.WakeLock lock;

    static File data(Context c) { return new File(c.getFilesDir(), "aimarket-data"); }

    static ProcessBuilder command(Context c, String... args) {
        String[] all = new String[args.length + 3];
        all[0] = c.getApplicationInfo().nativeLibraryDir + "/libaimarket.so";
        all[1] = "-data";
        all[2] = data(c).getPath();
        System.arraycopy(args, 0, all, 3, args.length);
        ProcessBuilder b = new ProcessBuilder(all).directory(c.getFilesDir()).redirectErrorStream(true);
        b.environment().put("AIMARKET_NET", new File(c.getFilesDir(), "network").getPath());
        b.environment().put("TMPDIR", c.getCacheDir().getPath());
        b.environment().put("HOME", c.getFilesDir().getPath());
        return b;
    }

    @Override public IBinder onBind(Intent i) { return null; }

    @Override public void onCreate() {
        NotificationManager m = getSystemService(NotificationManager.class);
        m.createNotificationChannel(new NotificationChannel("node", getString(R.string.app), NotificationManager.IMPORTANCE_LOW));
        PendingIntent open = PendingIntent.getActivity(this, 0, new Intent(this, MainActivity.class), PendingIntent.FLAG_IMMUTABLE);
        startForeground(1, new Notification.Builder(this, "node").setSmallIcon(R.drawable.icon).setContentTitle(getString(R.string.running)).setContentIntent(open).setOngoing(true).build());
        lock = getSystemService(PowerManager.class).newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "aimarket:node");
        lock.acquire();
        ConnectivityManager net = getSystemService(ConnectivityManager.class);
        writeNetwork(net.getLinkProperties(net.getActiveNetwork()));
        callback = new ConnectivityManager.NetworkCallback() {
            @Override public void onLinkPropertiesChanged(Network n, LinkProperties p) { writeNetwork(p); }
        };
        net.registerDefaultNetworkCallback(callback);
        new Thread(this::run).start();
    }

    @Override public int onStartCommand(Intent i, int flags, int id) { return START_STICKY; }

    private synchronized void writeNetwork(LinkProperties p) {
        StringBuilder b = new StringBuilder();
        if (p != null) {
            for (InetAddress a : p.getDnsServers()) b.append("dns ").append(a.getHostAddress()).append('\n');
            for (LinkAddress a : p.getLinkAddresses()) b.append("ip ").append(a.getAddress().getHostAddress()).append('\n');
        }
        File to = new File(getFilesDir(), "network"), tmp = new File(getFilesDir(), "network.tmp");
        try (FileOutputStream f = new FileOutputStream(tmp)) {
            f.write(b.toString().getBytes(StandardCharsets.UTF_8));
        } catch (IOException e) {
            return;
        }
        tmp.renameTo(to);
    }

    private void run() {
        String address = "http://127.0.0.1:8480/app/", token = "";
        StringBuilder log = new StringBuilder();
        try {
            Process p = command(this, "-no-browser").start();
            process = p;
            BufferedReader r = new BufferedReader(new InputStreamReader(p.getInputStream(), StandardCharsets.UTF_8));
            for (String line; (line = r.readLine()) != null; ) {
                if (line.startsWith("设置口令")) token = line.substring(4).trim().split("\\s+")[0];
                else if (log.length() < 4000) log.append(line).append('\n');
                if (line.startsWith("关闭此窗口")) url = address + (token.isEmpty() ? "" : "#/setup?token=" + token);
                output = log.toString();
            }
        } catch (IOException e) {
            output = log + String.valueOf(e.getMessage());
        }
        url = "";
        process = null;
        stopSelf();
    }

    @Override public void onDestroy() {
        getSystemService(ConnectivityManager.class).unregisterNetworkCallback(callback);
        Process p = process;
        if (p != null) p.destroy(); // SIGTERM，程序会正常退出
        lock.release();
    }
}
