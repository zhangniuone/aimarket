package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const (
	delayFrom = 1_000 // 首次向某人转让达到此数额时，延迟到账
	bindFrom  = 5_000 // 积分码超过此面额须绑定账号
)

// allowOut 检查能否转出：转让和积分码共用等级额度、冷却和改密限制。
func allowOut(tx *sql.Tx, p *principal, scope string, amount int64) error {
	if err := p.active(); err != nil {
		return err
	}
	if amount < 1 || amount > 1_000_000_000 {
		return fail(422, "bad_amount", "积分数量不正确")
	}
	if p.OutLockedUntil > store.Now() {
		return fail(403, "out_locked", "修改或重置密码后 72 小时内不能转出积分")
	}
	var used int64
	if err := tx.QueryRow(`SELECT (SELECT COALESCE(SUM(amount),0) FROM transfers WHERE from_id=?1 AND status<>'cancelled' AND created_at>?2)
		+ (SELECT COALESCE(SUM(amount),0) FROM point_codes WHERE account_id=?1 AND status<>'revoked' AND created_at>?2)`, p.ID, store.Now()-day).Scan(&used); err != nil {
		return err
	}
	if m := p.limits().DailyOut; used+amount > m {
		return fail(403, "level_limit", fmt.Sprintf("当前等级每日最多转出 %d 积分，今天还可转出 %d", m, max(0, m-used)))
	}
	available, out, err := ledger.Balance(tx, p.ID)
	if err != nil {
		return err
	}
	if amount > available {
		return ledger.ErrInsufficient
	}
	if amount > out {
		return fail(409, "points_on_hold", fmt.Sprintf("新获得的积分 72 小时后才能转出，目前可转出 %d", out))
	}
	return p.spend(tx, scope, amount)
}

// confirm 要求网页用户再次输入密码；访问密钥受额度约束，不需要密码。
func (s *Server) confirm(r *http.Request, p *principal, password string) error {
	if p.key != nil {
		return nil
	}
	return s.checkPassword(r, p.PublicID, password, p.account)
}

func postMove(tx *sql.Tx, kind, memo string, id, from, to, amount int64) error {
	_, err := ledger.Post(tx, ledger.Posting{Kind: kind, Ref: ref("transfer", id), Memo: memo, Scope: kind, Key: strconv.FormatInt(id, 10),
		Moves: []ledger.Move{{Account: from, Amount: -amount}, {Account: to, Amount: amount}}})
	return err
}

func (s *Server) createTransfer(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "points:transfer")
	if err != nil {
		return err
	}
	var in struct {
		To, Memo, Password string
		Amount             int64
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Memo, err = cleanText(in.Memo, 0, 100, "备注"); err != nil {
		return err
	}
	if in.To = ident.NormalizeAccountID(in.To); in.To == "" {
		return fail(422, "bad_account", "对方编号不正确")
	}
	if err := s.confirm(r, p, in.Password); err != nil {
		return err
	}
	in.Password = ""
	out, err := s.act(p, r, in, true, func(tx *sql.Tx) (any, error) {
		to, err := findAccount(tx, in.To)
		if err != nil {
			return nil, err
		}
		if to == nil || to.Status != "active" {
			return nil, fail(404, "not_found", "对方账号不存在或不可用")
		}
		if to.ID == p.ID {
			return nil, fail(422, "bad_account", "不能转给自己")
		}
		if err := allowOut(tx, p, "points:transfer", in.Amount); err != nil {
			return nil, err
		}
		var known int
		if err := tx.QueryRow("SELECT COUNT(*) FROM transfers WHERE from_id=? AND to_id=? AND status='done'", p.ID, to.ID).Scan(&known); err != nil {
			return nil, err
		}
		status, release := "done", any(nil)
		if known == 0 && in.Amount >= delayFrom {
			status, release = "pending", store.Now()+day
		}
		res, err := tx.Exec("INSERT INTO transfers(from_id, to_id, amount, memo, status, release_at, created_at) VALUES(?,?,?,?,?,?,?)", p.ID, to.ID, in.Amount, in.Memo, status, release, store.Now())
		if err != nil {
			return nil, err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		from, e1 := ledger.Available(tx, p.ID)
		target, e2 := ledger.Available(tx, to.ID)
		if status == "pending" {
			target, e2 = ledger.Account(tx, "transfer", id, "transit")
		}
		if err := errors.Join(e1, e2); err != nil {
			return nil, err
		}
		if err := postMove(tx, "transfer.send", in.Memo, id, from, target, in.Amount); err != nil {
			return nil, err
		}
		if status == "done" {
			if err := errors.Join(emit(tx, to.ID, "points.received", 0, 0), collectDebt(tx, to.ID)); err != nil {
				return nil, err
			}
		}
		return map[string]any{"id": id, "to": to.PublicID, "amount": in.Amount, "status": status, "release_at": release},
			store.Audit(tx, p.PublicID, "points.transfer", to.PublicID, map[string]any{"transfer": id, "amount": in.Amount, "status": status})
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

// settleTransfer 结束一笔在途转让：到账或退回。
func settleTransfer(tx *sql.Tx, id int64, done bool) error {
	var from, to, amount int64
	var memo string
	err := tx.QueryRow("SELECT from_id, to_id, amount, memo FROM transfers WHERE id=? AND status='pending'", id).Scan(&from, &to, &amount, &memo)
	if errors.Is(err, sql.ErrNoRows) {
		return errState
	} else if err != nil {
		return err
	}
	status, kind, target := "cancelled", "transfer.return", from
	if done {
		status, kind, target = "done", "transfer.arrive", to
	}
	if _, err := tx.Exec("UPDATE transfers SET status=? WHERE id=?", status, id); err != nil {
		return err
	}
	src, e1 := ledger.Account(tx, "transfer", id, "transit")
	dst, e2 := ledger.Available(tx, target)
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	if err := postMove(tx, kind, memo, id, src, dst, amount); err != nil {
		return err
	}
	if done {
		return errors.Join(emit(tx, to, "points.received", 0, 0), collectDebt(tx, to))
	}
	return collectDebt(tx, from)
}

func (s *Server) cancelTransfer(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "points:transfer")
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM transfers WHERE id=? AND from_id=?", id, p.ID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return errNotFound
		}
		return errors.Join(settleTransfer(tx, id, false), store.Audit(tx, p.PublicID, "points.transfer_cancel", ref("transfer", id), nil))
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}

func (s *Server) listTransfers(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	items, err := s.list(`SELECT t.id, f.public_id, f.display_name, g.public_id, g.display_name, t.amount, t.memo, t.status, t.release_at, t.created_at
		FROM transfers t JOIN accounts f ON f.id=t.from_id JOIN accounts g ON g.id=t.to_id WHERE t.from_id=?1 OR (t.to_id=?1 AND t.status='done') ORDER BY t.id DESC LIMIT 50`,
		[]any{p.ID}, func(rows *sql.Rows) (any, error) {
			var id, amount, at int64
			var from, fromName, to, toName, memo, status string
			var release *int64
			err := rows.Scan(&id, &from, &fromName, &to, &toName, &amount, &memo, &status, &release, &at)
			return map[string]any{"id": id, "from": from, "from_name": fromName, "to": to, "to_name": toName, "amount": amount, "status": status, "release_at": release, "created_at": at,
				"untrusted_content": map[string]any{"memo": memo}}, err
		})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

// ---- 积分码 ----

func codePool(tx *sql.Tx) (int64, error) { return ledger.Account(tx, "platform", 0, "codes") }

func (s *Server) createCode(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "code:create")
	if err != nil {
		return err
	}
	var in struct {
		Amount, Days int64
		BindTo       string `json:"bind_to"`
		Revocable    bool
		Password     string
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Days == 0 {
		in.Days = 90
	}
	if in.Days < 1 || in.Days > 90 {
		return fail(422, "bad_expiry", "有效期须为 1 到 90 天")
	}
	if in.BindTo != "" {
		if in.BindTo = ident.NormalizeAccountID(in.BindTo); in.BindTo == "" {
			return fail(422, "bad_account", "对方编号不正确")
		}
	} else if in.Amount > bindFrom {
		return fail(422, "bind_required", fmt.Sprintf("超过 %d 积分的积分码须绑定对方编号", bindFrom))
	}
	if err := s.confirm(r, p, in.Password); err != nil {
		return err
	}
	in.Password = ""
	code, v := ident.NewPointCode(), s.Secrets.Current
	body, created := ident.CleanPointCode(code), false
	out, err := s.act(p, r, in, true, func(tx *sql.Tx) (any, error) {
		if p.Level < 1 {
			return nil, fail(403, "level_limit", "新账号不能生成积分码；满 7 天并完成 3 单后开放")
		}
		var bound any
		if in.BindTo != "" {
			a, err := findAccount(tx, in.BindTo)
			if err != nil {
				return nil, err
			}
			if a == nil || a.ID == p.ID {
				return nil, fail(422, "bad_account", "绑定的账号不正确")
			}
			bound = a.ID
		}
		if err := allowOut(tx, p, "code:create", in.Amount); err != nil {
			return nil, err
		}
		expires := store.Now() + in.Days*day
		res, err := tx.Exec("INSERT INTO point_codes(code_hash, key_version, hint, account_id, bound_to, amount, revocable, expires_at, created_at) VALUES(?,?,?,?,?,?,?,?,?)",
			s.codeDigest(v, body), v, body[16:], p.ID, bound, in.Amount, in.Revocable, expires, store.Now())
		if err != nil {
			return nil, err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		from, e1 := ledger.Available(tx, p.ID)
		to, e2 := codePool(tx)
		if err := errors.Join(e1, e2, postCode(tx, "code.create", id, from, to, in.Amount)); err != nil {
			return nil, err
		}
		created = true
		return map[string]any{"id": id, "amount": in.Amount, "expires_at": expires, "revocable": in.Revocable, "code": nil},
			store.Audit(tx, p.PublicID, "code.create", ref("code", id), map[string]any{"amount": in.Amount})
	})
	if err != nil {
		return err
	}
	// 明文不入库，所以重复请求只能得到记录，得不到明文
	if m, ok := out.(map[string]any); ok && created {
		m["code"] = code
	}
	return reply(w, 200, out)
}

func postCode(tx *sql.Tx, kind string, id, from, to, amount int64) error {
	_, err := ledger.Post(tx, ledger.Posting{Kind: kind, Ref: ref("code", id), Scope: kind, Key: strconv.FormatInt(id, 10), Moves: []ledger.Move{{Account: from, Amount: -amount}, {Account: to, Amount: amount}}})
	return err
}

func (s *Server) codeDigest(version int, body string) string {
	return s.Secrets.Hash(version, "point-code:"+body)
}

type pointCode struct {
	ID, AccountID, Amount, ExpiresAt int64
	BoundTo                          *int64
	Revocable                        bool
	Status, CreatorStatus            string
}

func (s *Server) findCode(tx *sql.Tx, raw string) (*pointCode, error) {
	body := ident.CleanPointCode(raw)
	if body == "" {
		return nil, nil
	}
	for v := range s.Secrets.HashKeys {
		version, _ := strconv.Atoi(v)
		c := &pointCode{}
		err := tx.QueryRow("SELECT c.id, c.account_id, c.amount, c.expires_at, c.bound_to, c.revocable, c.status, a.status FROM point_codes c JOIN accounts a ON a.id=c.account_id WHERE c.code_hash=?",
			s.codeDigest(version, body)).Scan(&c.ID, &c.AccountID, &c.Amount, &c.ExpiresAt, &c.BoundTo, &c.Revocable, &c.Status, &c.CreatorStatus)
		if err == nil {
			return c, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return nil, nil
}

// withCode 查找积分码并限制猜测：每个账号、每个 IP 每小时最多错 5 次。
func (s *Server) withCode(w http.ResponseWriter, r *http.Request, fn func(tx *sql.Tx, p *principal, c *pointCode) error) error {
	p, err := s.require(r, "code:create")
	if err != nil {
		return err
	}
	var in struct{ Code string }
	if err := decode(r, &in); err != nil {
		return err
	}
	buckets := []string{ref("code-try", p.ID), "code-try-ip:" + s.clientIP(r)}
	var c *pointCode
	missed := false
	err = s.DB.Write(func(tx *sql.Tx) error {
		for _, b := range buckets {
			if n, err := rateCount(tx, b, 3600); err != nil {
				return err
			} else if n >= 5 {
				return tooMany(3600)
			}
		}
		if c, err = s.findCode(tx, in.Code); err != nil {
			return err
		}
		if c == nil {
			missed = true
			return errors.Join(rateHit(tx, buckets[0]), rateHit(tx, buckets[1]))
		}
		return fn(tx, p, c)
	})
	if err != nil {
		return err
	}
	if missed {
		return fail(404, "bad_point_code", "积分码不正确")
	}
	return reply(w, 200, map[string]any{"amount": c.Amount, "status": c.Status, "expires_at": c.ExpiresAt, "revocable": c.Revocable, "bound": c.BoundTo != nil, "for_you": c.BoundTo == nil || *c.BoundTo == p.ID})
}

func (s *Server) inspectCode(w http.ResponseWriter, r *http.Request) error {
	return s.withCode(w, r, func(*sql.Tx, *principal, *pointCode) error { return nil })
}

func (s *Server) redeemCode(w http.ResponseWriter, r *http.Request) error {
	return s.withCode(w, r, func(tx *sql.Tx, p *principal, c *pointCode) error {
		switch {
		case c.Status != "active" || c.ExpiresAt <= store.Now():
			return fail(409, "code_used", "该积分码已兑换、已撤销或已过期")
		case c.CreatorStatus != "active":
			return fail(409, "code_frozen", "该积分码暂时不能兑换")
		case c.AccountID == p.ID:
			return forbidden("不能兑换自己生成的积分码")
		case c.BoundTo != nil && *c.BoundTo != p.ID:
			return forbidden("该积分码绑定了其他账号")
		}
		if err := p.active(); err != nil {
			return err
		}
		if err := closeCode(tx, c, "redeemed", p.ID); err != nil {
			return err
		}
		return errors.Join(emit(tx, c.AccountID, "code.redeemed", 0, 0), collectDebt(tx, p.ID), store.Audit(tx, p.PublicID, "code.redeem", ref("code", c.ID), map[string]any{"amount": c.Amount}))
	})
}

// closeCode 结束一个积分码：兑换给 redeemer，或退回生成者。
func closeCode(tx *sql.Tx, c *pointCode, status string, redeemer int64) error {
	target, kind, by := c.AccountID, "code.return", any(nil)
	if status == "redeemed" {
		target, kind, by = redeemer, "code.redeem", redeemer
	}
	res, err := tx.Exec("UPDATE point_codes SET status=?, redeemed_by=? WHERE id=? AND status='active'", status, by, c.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errState
	}
	c.Status = status
	from, e1 := codePool(tx)
	to, e2 := ledger.Available(tx, target)
	return errors.Join(e1, e2, postCode(tx, kind, c.ID, from, to, c.Amount), collectDebt(tx, target))
}

func (s *Server) revokeCode(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "code:create")
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		c := &pointCode{ID: id, AccountID: p.ID}
		err := tx.QueryRow("SELECT amount, revocable, status FROM point_codes WHERE id=? AND account_id=?", id, p.ID).Scan(&c.Amount, &c.Revocable, &c.Status)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound
		} else if err != nil {
			return err
		}
		if !c.Revocable {
			return fail(409, "not_revocable", "该积分码生成时选择了不可撤销")
		}
		return errors.Join(closeCode(tx, c, "revoked", 0), store.Audit(tx, p.PublicID, "code.revoke", ref("code", id), nil))
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}

func (s *Server) listCodes(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	items, err := s.list(`SELECT c.id, c.hint, c.amount, c.revocable, c.status, c.expires_at, c.created_at, b.public_id, u.public_id FROM point_codes c
		LEFT JOIN accounts b ON b.id=c.bound_to LEFT JOIN accounts u ON u.id=c.redeemed_by WHERE c.account_id=? ORDER BY c.id DESC LIMIT 50`, []any{p.ID}, func(rows *sql.Rows) (any, error) {
		var id, amount, expires, at int64
		var hint, status string
		var revocable bool
		var bound, used *string
		err := rows.Scan(&id, &hint, &amount, &revocable, &status, &expires, &at, &bound, &used)
		return map[string]any{"id": id, "hint": hint, "amount": amount, "revocable": revocable, "status": status, "expires_at": expires, "created_at": at, "bind_to": bound, "redeemed_by": used}, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}
