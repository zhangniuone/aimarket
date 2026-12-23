package aimarket.node;

import android.app.*;
import android.content.*;
import android.net.Uri;
import android.os.*;
import android.text.InputType;
import android.view.*;
import android.widget.*;
import java.io.*;
import java.lang.Process;
import java.nio.charset.StandardCharsets;

/** 只负责启动、停止、恢复和打开浏览器；其余操作都在网页中完成。 */
public class MainActivity extends Activity {
    private final Handler handler = new Handler(Looper.getMainLooper());
    private TextView status, detail;
    private Button open, toggle, restore;
    private boolean busy;

    @Override protected void onCreate(Bundle b) {
        super.onCreate(b);
        int p = (int) (24 * getResources().getDisplayMetrics().density);
        LinearLayout v = new LinearLayout(this);
        v.setOrientation(LinearLayout.VERTICAL);
        v.setPadding(p, p, p, p);
        status = new TextView(this);
        status.setTextSize(22);
        v.addView(status);
        open = button(v, R.string.open, () -> startActivity(new Intent(Intent.ACTION_VIEW, Uri.parse(NodeService.url))));
        toggle = button(v, R.string.start, () -> { if (NodeService.process == null) start(); else stopService(new Intent(this, NodeService.class)); });
        restore = button(v, R.string.restore, () -> startActivityForResult(new Intent(Intent.ACTION_OPEN_DOCUMENT).addCategory(Intent.CATEGORY_OPENABLE).setType("*/*"), 1));
        TextView note = new TextView(this);
        note.setText(R.string.note);
        note.setPadding(0, p, 0, p);
        v.addView(note);
        detail = new TextView(this);
        detail.setTextIsSelectable(true);
        detail.setTextSize(12);
        v.addView(detail);
        ScrollView s = new ScrollView(this);
        s.addView(v);
        setContentView(s);
        if (Build.VERSION.SDK_INT >= 33) requestPermissions(new String[]{"android.permission.POST_NOTIFICATIONS"}, 1);
        if (b == null && NodeService.data(this).exists()) start(); // 首次打开时先让用户选择新建或恢复
    }

    private Button button(ViewGroup v, int text, Runnable run) {
        Button b = new Button(this);
        b.setText(text);
        b.setOnClickListener(x -> run.run());
        v.addView(b);
        return b;
    }

    private void start() { startForegroundService(new Intent(this, NodeService.class)); }

    private void refresh() {
        boolean on = NodeService.process != null, ready = !NodeService.url.isEmpty();
        status.setText(ready ? R.string.running : on ? R.string.starting : R.string.stopped);
        open.setEnabled(ready);
        toggle.setText(on ? R.string.stop : R.string.start);
        toggle.setEnabled(!busy);
        restore.setVisibility(on || busy || new File(NodeService.data(this), "aimarket.db").exists() ? View.GONE : View.VISIBLE);
        if (!busy) detail.setText(NodeService.output);
        handler.postDelayed(this::refresh, 700);
    }

    @Override protected void onResume() { super.onResume(); refresh(); }

    @Override protected void onPause() { super.onPause(); handler.removeCallbacksAndMessages(null); }

    @Override protected void onActivityResult(int code, int result, Intent i) {
        if (result != RESULT_OK || i == null || i.getData() == null) return;
        EditText e = new EditText(this);
        e.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD);
        new AlertDialog.Builder(this).setTitle(R.string.passphrase).setView(e).setNegativeButton(R.string.cancel, null)
            .setPositiveButton(R.string.restore, (d, w) -> restore(i.getData(), e.getText().toString())).show();
    }

    private void restore(Uri from, String passphrase) {
        busy = true;
        new Thread(() -> {
            File copy = new File(getCacheDir(), "restore.aimb");
            String text;
            boolean ok = false;
            try (InputStream in = getContentResolver().openInputStream(from); OutputStream out = new FileOutputStream(copy)) {
                byte[] buf = new byte[65536];
                for (int n; (n = in.read(buf)) > 0; ) out.write(buf, 0, n);
                ProcessBuilder b = NodeService.command(this, "restore", copy.getPath());
                b.environment().put("AIMARKET_PASSPHRASE", passphrase);
                Process p = b.start();
                ByteArrayOutputStream log = new ByteArrayOutputStream();
                for (int n; (n = p.getInputStream().read(buf)) > 0; ) log.write(buf, 0, n);
                ok = p.waitFor() == 0;
                text = new String(log.toByteArray(), StandardCharsets.UTF_8);
            } catch (Exception e) {
                text = String.valueOf(e.getMessage());
            }
            copy.delete();
            boolean done = ok;
            String message = text;
            runOnUiThread(() -> { busy = false; NodeService.output = message; if (done) start(); });
        }).start();
    }
}
