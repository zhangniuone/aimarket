package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const maxKeys = 10

var basicScopes = []string{"read", "demand:write", "bid:write", "order:write"}
var fundScopes = []string{"order:accept", "points:spend", "points:transfer", "code:create"}

func (s *Server) me(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	return reply(w, 200, p.public())
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	var in struct{ Current, New string }
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := checkNewPassword(in.New); err != nil {
		return err
	}
	if err := s.checkPassword(r, p.PublicID, in.Current, p.account); err != nil {
		return err
	}
	hash := ident.HashPassword(in.New)
	err = s.DB.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE accounts SET password_hash=?, out_locked_until=? WHERE id=?", hash, store.Now()+outLock, p.ID); err != nil {
			return err
		}
		if err := revokeSessions(tx, p.ID, p.session); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "account.change_password", p.PublicID, nil)
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}

// list 执行查询并逐行转换。
func (s *Server) list(query string, args []any, row func(*sql.Rows) (any, error)) ([]any, error) {
	items := []any{}
	err := s.DB.Read(func(tx *sql.Tx) error {
		rows, err := tx.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			v, err := row(rows)
			if err != nil {
				return err
			}
			items = append(items, v)
		}
		return rows.Err()
	})
	return items, err
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	items, err := s.list("SELECT id, ip, user_agent, created_at FROM sessions WHERE account_id=? AND revoked_at IS NULL AND expires_at>? ORDER BY id DESC",
		[]any{p.ID, store.Now()}, func(rows *sql.Rows) (any, error) {
			var id, at int64
			var ip, ua string
			err := rows.Scan(&id, &ip, &ua, &at)
			return map[string]any{"id": id, "ip": ip, "user_agent": ua, "created_at": at, "current": id == p.session}, err
		})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

// revokeOwned 吊销属于当前账号的一条记录。
func (s *Server) revokeOwned(w http.ResponseWriter, r *http.Request, table, action string) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		res, err := tx.Exec("UPDATE "+table+" SET revoked_at=? WHERE id=? AND account_id=? AND revoked_at IS NULL", store.Now(), id, p.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fail(404, "not_found", "记录不存在")
		}
		return store.Audit(tx, p.PublicID, action, table+":"+strconv.FormatInt(id, 10), nil)
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}

func (s *Server) revokeSession(w http.ResponseWriter, r *http.Request) error {
	return s.revokeOwned(w, r, "sessions", "session.revoke")
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) error {
	return s.revokeOwned(w, r, "api_keys", "key.revoke")
}

// ---- 访问密钥（仅网页会话可管理） ----

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	items, err := s.list(`SELECT id, name, prefix, scopes, limit_per_tx, limit_per_day, allowed_ips, created_at, expires_at, last_used_at
		FROM api_keys WHERE account_id=? AND revoked_at IS NULL ORDER BY id DESC`, []any{p.ID}, func(rows *sql.Rows) (any, error) {
		var id, created int64
		var name, prefix, scopes, ips string
		var perTx, perDay, expires, used *int64
		err := rows.Scan(&id, &name, &prefix, &scopes, &perTx, &perDay, &ips, &created, &expires, &used)
		return map[string]any{"id": id, "name": name, "prefix": "aim_" + prefix, "scopes": json.RawMessage(scopes), "limit_per_tx": perTx, "limit_per_day": perDay,
			"allowed_ips": json.RawMessage(ips), "created_at": created, "expires_at": expires, "last_used_at": used}, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	var in struct {
		Name, Password string
		Scopes         []string
		PerTx          *int64   `json:"limit_per_tx"`
		PerDay         *int64   `json:"limit_per_day"`
		Days           *int64   `json:"expires_in_days"`
		IPs            []string `json:"allowed_ips"`
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	name, err := cleanName(in.Name, 40)
	if err != nil {
		return err
	}
	slices.Sort(in.Scopes)
	scopes, funds := slices.Compact(in.Scopes), false
	for _, x := range scopes {
		if slices.Contains(fundScopes, x) {
			funds = true
		} else if !slices.Contains(basicScopes, x) {
			return fail(422, "bad_scope", "未知权限："+x)
		}
	}
	if len(scopes) == 0 {
		return fail(422, "bad_scope", "请至少选择一项权限")
	}
	if funds && (in.PerTx == nil || in.PerDay == nil) {
		return fail(422, "limits_required", "涉及积分的权限必须设置单笔和每日上限")
	}
	if !funds {
		in.PerTx, in.PerDay = nil, nil
	} else if *in.PerTx < 1 || *in.PerDay < *in.PerTx || *in.PerDay > 1_000_000_000 {
		return fail(422, "bad_limits", "上限须大于 0，且单笔不能大于每日")
	}
	var expires *int64
	if in.Days != nil {
		if *in.Days < 1 || *in.Days > 365 {
			return fail(422, "bad_expiry", "有效期须为 1 到 365 天")
		}
		t := store.Now() + *in.Days*86400
		expires = &t
	}
	if len(in.IPs) > 20 {
		return fail(422, "bad_ip", "最多 20 个 IP 或网段")
	}
	ips := []string{}
	for _, x := range in.IPs {
		x = strings.TrimSpace(x)
		n, err := netip.ParsePrefix(x)
		if err != nil {
			ip, err2 := netip.ParseAddr(x)
			if err2 != nil || ip.Zone() != "" {
				return fail(422, "bad_ip", "IP 或网段格式不正确")
			}
			n = netip.PrefixFrom(ip, ip.BitLen())
		}
		ips = append(ips, n.Masked().String())
	}
	if p.Status != "active" {
		return fail(403, "account_frozen", "账号已冻结，不能创建密钥")
	}
	if err := s.checkPassword(r, p.PublicID, in.Password, p.account); err != nil {
		return err
	}
	prefix, v := ident.RandomHex(5), s.Secrets.Current
	raw := "aim_" + prefix + "_" + ident.Token()
	scopeJSON, _ := json.Marshal(scopes)
	ipJSON, _ := json.Marshal(ips)
	var id int64
	err = s.DB.Write(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM api_keys WHERE account_id=? AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>?)", p.ID, store.Now()).Scan(&n); err != nil {
			return err
		}
		if n >= maxKeys {
			return fail(409, "too_many_keys", fmt.Sprintf("最多 %d 个有效密钥", maxKeys))
		}
		res, err := tx.Exec(`INSERT INTO api_keys(account_id, name, prefix, secret_hash, key_version, scopes, limit_per_tx, limit_per_day, allowed_ips, created_at, expires_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`, p.ID, name, prefix, s.Secrets.Hash(v, raw), v, string(scopeJSON), in.PerTx, in.PerDay, string(ipJSON), store.Now(), expires)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "key.create", fmt.Sprintf("api_keys:%d", id), map[string]any{"scopes": scopes})
	})
	if err != nil {
		return err
	}
	return reply(w, 201, map[string]any{"id": id, "key": raw})
}

// ---- 积分 ----

func (s *Server) balance(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	var n, out, debt int64
	var c creditLine
	err = s.DB.Read(func(tx *sql.Tx) (err error) {
		if n, out, err = ledger.Balance(tx, p.ID); err != nil {
			return err
		}
		if c, err = creditOf(tx, p.ID); err != nil {
			return err
		}
		return tx.QueryRow("SELECT COALESCE(SUM(amount-paid),0) FROM debts WHERE account_id=? AND paid<amount", p.ID).Scan(&debt)
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"available": n, "transferable": out, "debt": debt, "credit_limit": c.Limit, "credit_available": c.Room})
}

func (s *Server) ledger(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	number := func(name string, fallback, max int64) (int64, error) {
		v := r.URL.Query().Get(name)
		if v == "" {
			return fallback, nil
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 || n > max {
			return 0, fail(422, "invalid_fields", name+" 不正确")
		}
		return n, nil
	}
	const top = int64(1) << 62
	before, e1 := number("before", top, top)
	limit, e2 := number("limit", 20, 100)
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	var last int64
	items, err := s.list(`SELECT e.id, t.kind, e.amount, e.balance_after, t.memo, t.ref, t.created_at FROM ledger_entries e
		JOIN ledger_transactions t ON t.id=e.transaction_id JOIN ledger_accounts a ON a.id=e.account_id
		WHERE a.owner_type='account' AND a.owner_id=? AND a.type='available' AND e.id<? ORDER BY e.id DESC LIMIT ?`,
		[]any{p.ID, before, limit + 1}, func(rows *sql.Rows) (any, error) {
			var id, amount, after, at int64
			var kind, memo, ref string
			err := rows.Scan(&id, &kind, &amount, &after, &memo, &ref, &at)
			return map[string]any{"id": id, "kind": kind, "amount": amount, "balance_after": after, "memo": memo, "ref": ref, "created_at": at}, err
		})
	if err != nil {
		return err
	}
	out := map[string]any{"next_before": nil}
	if int64(len(items)) > limit {
		items = items[:limit]
		last = items[limit-1].(map[string]any)["id"].(int64)
		out["next_before"] = last
	}
	out["items"] = items
	return reply(w, 200, out)
}

// AccountByID 供命令行查找账号。
func AccountByID(tx *sql.Tx, raw string) (id int64, publicID string, err error) {
	a, err := findAccount(tx, ident.NormalizeAccountID(raw))
	if err != nil {
		return 0, "", err
	}
	if a == nil {
		return 0, "", errors.New("账号不存在，请检查编号")
	}
	if a.Status != "active" {
		return 0, "", errors.New("账号不可用")
	}
	return a.ID, a.PublicID, nil
}
