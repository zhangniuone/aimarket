package backup

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"aimarket/internal/ident"
	"aimarket/internal/store"
)

const pass = "一个足够长的备份口令 123"

func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := ident.LoadSecrets(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	big := make([]byte, 3<<20) // 跨越多个加密块
	rand.Read(big)
	db.Write(func(tx *sql.Tx) error { return store.SetSetting(tx, "x", hex.EncodeToString(big)) })
	if Create(db, dir, "short", &bytes.Buffer{}) == nil {
		t.Error("接受了过短的口令")
	}
	var out bytes.Buffer
	if err := Create(db, dir, pass, &out); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out.Bytes(), []byte("SQLite format")) {
		t.Error("备份未加密")
	}
	file := filepath.Join(t.TempDir(), "b.aimb")
	try := func(b []byte, p string) (string, error) {
		os.WriteFile(file, b, 0o600)
		to := filepath.Join(t.TempDir(), "new")
		return to, Restore(file, to, p)
	}
	to, err := try(out.Bytes(), pass)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := ident.LoadSecrets(to, false)
	if err != nil || s2.NodeID() != s.NodeID() {
		t.Error("节点身份改变", err)
	}
	db2, err := store.Open(to)
	if err != nil {
		t.Fatal(err)
	}
	db2.Read(func(tx *sql.Tx) error {
		if v, _ := store.Setting(tx, "x", ""); v != hex.EncodeToString(big) {
			t.Error("数据不一致")
		}
		if v, _ := store.Setting(tx, "restored", ""); v == "" {
			t.Error("未标记为恢复")
		}
		return nil
	})
	db2.Close()
	if Restore(file, to, pass) == nil {
		t.Error("覆盖了已有数据")
	}
	if _, err := try(out.Bytes(), pass+"x"); err != ErrPassphrase {
		t.Error(err)
	}
	// 截断（正好在块边界）、篡改、换序都要被发现
	block := chunk + 16
	b := out.Bytes()
	cut := b[:24+block]
	bad := bytes.Clone(b)
	bad[len(bad)/2] ^= 1
	swap := append(append(append(bytes.Clone(b[:24]), b[24+block:24+2*block]...), b[24:24+block]...), b[24+2*block:]...)
	for name, x := range map[string][]byte{"截断": cut, "篡改": bad, "换序": swap, "空": b[:24], "无关": []byte("hello")} {
		if to, err := try(x, pass); err == nil {
			t.Error("未发现", name)
		} else if _, e := os.Stat(filepath.Join(to, "aimarket.db")); e == nil {
			t.Error("失败后留下了数据", name)
		}
	}
}
