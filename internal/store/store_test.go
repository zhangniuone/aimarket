package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenPathWithSpecialCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "我的 数据 #1 %20")
	os.Mkdir(dir, 0o700)
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := os.Stat(filepath.Join(dir, "aimarket.db")); err != nil {
		t.Error(err)
	}
}

func TestReadConnectionsCannotWrite(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.Read(func(tx *sql.Tx) error { return SetSetting(tx, "a", "b") }) == nil {
		t.Error("只读连接写入成功")
	}
}

func TestMigration(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	db.Write(func(tx *sql.Tx) error { return SetSetting(tx, "keep", "me") })
	db.Close()
	old := migrations
	defer func() { migrations = old }()

	// 升级失败时还原，数据仍在
	migrations = append(old[:len(old):len(old)], "CREATE TABLE extra(x); SELECT broken;")
	if _, err := Open(dir); err == nil {
		t.Fatal("错误的升级脚本未报错")
	}
	migrations = append(old[:len(old):len(old)], "CREATE TABLE extra(x)")
	if db, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	db.Read(func(tx *sql.Tx) error {
		if v, _ := Setting(tx, "keep", ""); v != "me" {
			t.Error("升级后数据丢失")
		}
		return nil
	})
	db.Close()
	if b, _ := filepath.Glob(filepath.Join(dir, "*.bak")); len(b) == 0 {
		t.Error("升级前没有备份")
	}
	// 旧程序拒绝打开新数据库
	migrations = old
	if _, err := Open(dir); err == nil {
		t.Error("旧程序打开了新数据库")
	}
}

func TestAuditChainDetectsTampering(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Write(func(tx *sql.Tx) error {
		for range 3 {
			Audit(tx, "a", "b", "c", map[string]any{"名": "<值>"})
		}
		if bad, err := VerifyAudit(tx); bad != 0 || err != nil {
			t.Error(bad, err)
		}
		tx.Exec("DROP TRIGGER audit_logs_no_update")
		tx.Exec("UPDATE audit_logs SET target='x' WHERE id=2")
		if bad, _ := VerifyAudit(tx); bad != 2 {
			t.Error("未发现篡改", bad)
		}
		return nil
	})
}
