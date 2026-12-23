package api

import (
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"

	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

// export 导出自己的流水和订单，由站点签名，供站点关闭后证明历史。
func (s *Server) export(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	out := map[string]any{"node": s.Secrets.NodeID(), "exported_at": store.Now(), "account": p.public()}
	if out["ledger"], err = s.list(`SELECT t.id, t.kind, t.ref, t.memo, e.amount, e.balance_after, t.created_at FROM ledger_entries e JOIN ledger_transactions t ON t.id=e.transaction_id
		JOIN ledger_accounts l ON l.id=e.account_id WHERE l.owner_type='account' AND l.owner_id=? ORDER BY e.id`, []any{p.ID}, func(rows *sql.Rows) (any, error) {
		var id, amount, balance, at int64
		var kind, ref, memo string
		err := rows.Scan(&id, &kind, &ref, &memo, &amount, &balance, &at)
		return map[string]any{"id": id, "kind": kind, "ref": ref, "memo": memo, "amount": amount, "balance": balance, "created_at": at}, err
	}); err != nil {
		return err
	}
	if out["orders"], err = s.list(`SELECT o.id, d.title, b.public_id, k.public_id, o.price, o.status, o.outcome, o.worker_amount, o.started_at, o.finished_at FROM orders o JOIN demands d ON d.id=o.demand_id
		JOIN accounts b ON b.id=o.buyer_id JOIN accounts k ON k.id=o.worker_id WHERE ? IN (o.buyer_id, o.worker_id) ORDER BY o.id`, []any{p.ID}, func(rows *sql.Rows) (any, error) {
		var id, price, started int64
		var title, buyer, worker, status, outcome string
		var amount, finished *int64
		err := rows.Scan(&id, &title, &buyer, &worker, &price, &status, &outcome, &amount, &started, &finished)
		return map[string]any{"id": id, "title": title, "buyer": buyer, "worker": worker, "price": price, "status": status, "outcome": outcome, "worker_amount": amount, "started_at": started, "finished_at": finished}, err
	}); err != nil {
		return err
	}
	if out["other_sites"], err = s.remoteList(p, true); err != nil {
		return err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return err
	}
	x := s.sign(raw)
	w.Header().Set("Content-Disposition", `attachment; filename="aimarket-records.json"`)
	// record 用原文字符串，签名针对它的 UTF-8 字节
	return reply(w, 200, map[string]any{"record": string(x.Raw), "signature": x.Sig, "public_key": s.Secrets.SignKey().Public().(ed25519.PublicKey), "algorithm": "Ed25519"})
}

// closeAccount 注销账号：须先结清业务，之后删除个人信息，账本和审计只留编号。
func (s *Server) closeAccount(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	var in struct {
		Password string
		Forfeit  bool
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := s.checkPassword(r, p.PublicID, in.Password, p.account); err != nil {
		return err
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		if p.Role == "owner" {
			return forbidden("站长不能注销；请先由另一名站长取消你的站长身份")
		}
		for _, c := range []struct{ query, message string }{
			{"SELECT COUNT(*) FROM orders WHERE ? IN (buyer_id, worker_id) AND status NOT IN ('completed','cancelled')", "还有进行中的订单"},
			{"SELECT COUNT(*) FROM remote_deals WHERE account_id=? AND reserved>0", "其他站点还有进行中的订单"},
			{"SELECT COUNT(*) FROM remote_acts WHERE account_id=? AND status='pending'", "还有等待其他站点答复的操作"},
			{"SELECT COUNT(*) FROM demands WHERE account_id=? AND status IN ('open','selecting','awarded')", "还有未结束的需求"},
			{"SELECT COUNT(*) FROM transfers WHERE from_id=?1 AND status='pending' OR to_id=?1 AND status='pending'", "还有等待到账的转让"},
			{"SELECT COUNT(*) FROM point_codes WHERE account_id=? AND status='active'", "还有未使用的积分码"},
			{"SELECT COUNT(*) FROM debts WHERE account_id=? AND paid<amount", "还有未还清的欠款"},
		} {
			var n int
			if err := tx.QueryRow(c.query, p.ID).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return fail(409, "not_settled", c.message+"，暂时不能注销")
			}
		}
		balance, _, err := ledger.Balance(tx, p.ID)
		if err != nil {
			return err
		}
		if balance > 0 {
			if !in.Forfeit {
				return fail(409, "has_points", fmt.Sprintf("账号中还有 %d 积分，请先用完、转出，或确认放弃", balance))
			}
			from, err := ledger.Available(tx, p.ID)
			if err != nil {
				return err
			}
			pool, err := ledger.Pool(tx)
			if err != nil {
				return err
			}
			if _, err := ledger.Post(tx, ledger.Posting{Kind: "account.forfeit", Scope: "account", Key: "close:" + p.PublicID, Moves: []ledger.Move{{Account: from, Amount: -balance}, {Account: pool, Amount: balance}}}); err != nil {
				return err
			}
		}
		blank := "closed:" + p.PublicID
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{"INSERT INTO emails(address, canonical, created_at) VALUES(?1,?1,?2)", []any{blank, store.Now()}},
			{"UPDATE accounts SET status='closed', display_name='-', password_hash='', totp_secret='', totp_pending='', email_verified=0, arbitrator=0, email_id=(SELECT id FROM emails WHERE address=?) WHERE id=?", []any{blank, p.ID}},
			{"DELETE FROM emails WHERE id=?1 AND NOT EXISTS (SELECT 1 FROM accounts WHERE email_id=?1)", []any{p.EmailID}},
			{"DELETE FROM email_codes WHERE address=?1 AND NOT EXISTS (SELECT 1 FROM emails WHERE address=?1)", []any{p.Email}},
			{"DELETE FROM sessions WHERE account_id=?", []any{p.ID}},
			{"UPDATE api_keys SET revoked_at=? WHERE account_id=? AND revoked_at IS NULL", []any{store.Now(), p.ID}},
			{"DELETE FROM webhooks WHERE account_id=?", []any{p.ID}},
			{"UPDATE bids SET status='withdrawn', message='' WHERE account_id=? AND status='active'", []any{p.ID}},
			{"UPDATE demands SET status='closed', close_reason='withdrawn' WHERE account_id=? AND status='draft'", []any{p.ID}},
		} {
			if _, err := tx.Exec(q.sql, q.args...); err != nil {
				return err
			}
		}
		return store.Audit(tx, p.PublicID, "account.close", p.PublicID, map[string]any{"forfeited": balance})
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}
