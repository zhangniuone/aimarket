// Package store 管理 SQLite 数据库、表结构升级和审计日志。
package store

import (
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Now 返回当前 UTC 秒数；测试时可替换。
var Now = func() int64 { return time.Now().Unix() }

//go:embed schema.sql
var schema string

//go:embed schema2.sql
var schema2 string

//go:embed schema3.sql
var schema3 string

// migrations 按顺序执行，已发布的条目不可修改，只能在末尾追加。
var migrations = []string{schema, schema2, schema3}

// DB 使用一个写连接和一组只读连接。
// 写事务一开始就取得写锁，“先查余额再扣款”之间不会插入其他写入。
type DB struct{ w, r *sql.DB }

func dsn(path string, readonly bool) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	q := url.Values{"_pragma": {"busy_timeout(15000)", "foreign_keys(1)", "synchronous(FULL)"}}
	if readonly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Set("_txlock", "immediate")
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: q.Encode()}).String()
}

func Open(dir string) (*DB, error) {
	path, err := filepath.Abs(filepath.Join(dir, "aimarket.db"))
	if err != nil {
		return nil, err
	}
	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	if err := migrate(w, dir); err != nil {
		w.Close()
		return nil, err
	}
	r, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(8)
	return &DB{w, r}, nil
}

func migrate(w *sql.DB, dir string) error {
	var v int
	if err := w.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("打开数据库失败：%w", err)
	}
	if v > len(migrations) {
		return errors.New("数据库由更新版本的程序创建，请使用新版程序打开")
	}
	if v > 0 && v < len(migrations) {
		backup := filepath.Join(dir, fmt.Sprintf("aimarket-v%d-%s.bak", v, time.Now().Format("20060102-150405.000000000")))
		if _, err := w.Exec("VACUUM INTO ?", backup); err != nil {
			return fmt.Errorf("升级前备份失败，未作任何改动：%w", err)
		}
		os.Chmod(backup, 0o600)
	}
	for ; v < len(migrations); v++ {
		tx, err := w.Begin()
		if err != nil {
			return err
		}
		if _, err = tx.Exec(migrations[v]); err == nil {
			_, err = tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", v+1))
		}
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("表结构升级失败，已还原：%w", err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) Close() error { return errors.Join(d.r.Close(), d.w.Close()) }

func run(db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Write 执行写事务：fn 返回错误时全部回滚。fn 内不得再调用 Write。
func (d *DB) Write(fn func(*sql.Tx) error) error { return run(d.w, fn) }

func (d *DB) Read(fn func(*sql.Tx) error) error { return run(d.r, fn) }

// ---- 设置 ----

func Setting(tx *sql.Tx, name, fallback string) (string, error) {
	var v string
	err := tx.QueryRow("SELECT value FROM settings WHERE name = ?", name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	return v, err
}

func SetSetting(tx *sql.Tx, name, value string) error {
	_, err := tx.Exec("INSERT INTO settings(name, value) VALUES(?, ?) ON CONFLICT(name) DO UPDATE SET value = excluded.value", name, value)
	return err
}

// ---- 审计 ----

func auditHash(prev, actor, action, target, detail string, at int64) string {
	b, _ := json.Marshal([]any{prev, actor, action, target, detail, at})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

var genesis = strings.Repeat("0", 64)

// Audit 追加一条审计记录，每条包含上一条的哈希。
func Audit(tx *sql.Tx, actor, action, target string, detail map[string]any) error {
	prev := genesis
	err := tx.QueryRow("SELECT hash FROM audit_logs ORDER BY id DESC LIMIT 1").Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if detail == nil {
		detail = map[string]any{}
	}
	d, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	at := Now()
	_, err = tx.Exec("INSERT INTO audit_logs(actor, action, target, detail, created_at, prev_hash, hash) VALUES(?,?,?,?,?,?,?)",
		actor, action, target, string(d), at, prev, auditHash(prev, actor, action, target, string(d), at))
	return err
}

// VerifyAudit 返回第一条被破坏的记录编号；完好时返回 0。
func VerifyAudit(tx *sql.Tx) (int64, error) {
	rows, err := tx.Query("SELECT id, actor, action, target, detail, created_at, prev_hash, hash FROM audit_logs ORDER BY id")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	prev := genesis
	for rows.Next() {
		var id, at int64
		var actor, action, target, detail, p, h string
		if err := rows.Scan(&id, &actor, &action, &target, &detail, &at, &p, &h); err != nil {
			return 0, err
		}
		if p != prev || h != auditHash(prev, actor, action, target, detail, at) {
			return id, nil
		}
		prev = h
	}
	return 0, rows.Err()
}

// Snapshot 生成数据库的一致性副本，可在运行中执行。
func (d *DB) Snapshot(path string) error {
	_, err := d.w.Exec("VACUUM INTO ?", path)
	return err
}

// MarkRestored 标记数据来自备份：与其他站点重新对齐前，不做跨站交易。
func MarkRestored(dir string) error {
	db, err := Open(dir)
	if err != nil {
		return err
	}
	err = db.Write(func(tx *sql.Tx) error { return SetSetting(tx, "restored", fmt.Sprint(Now())) })
	// 切回单文件，方便移动
	_, e := db.w.Exec("PRAGMA journal_mode=DELETE")
	return errors.Join(err, db.r.Close(), e, db.w.Close())
}
