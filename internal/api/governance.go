package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const reviewWindow = 7 * day

// ---- 评价 ----

func (o *order) reviews(tx *sql.Tx, p *principal) (list []any, can bool, err error) {
	rows, err := tx.Query(`SELECT r.author_id, a.public_id, r.target_role, r.rating, r.text, r.public_at, r.created_at FROM reviews r JOIN accounts a ON a.id=r.author_id WHERE r.order_id=?`, o.ID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	list, mine := []any{}, false
	for rows.Next() {
		var author, rating, public, at int64
		var id, role, text string
		if err := rows.Scan(&author, &id, &role, &rating, &text, &public, &at); err != nil {
			return nil, false, err
		}
		mine = mine || author == p.ID
		if author == p.ID || public <= store.Now() {
			list = append(list, map[string]any{"author": id, "about": role, "rating": rating, "created_at": at, "public": public <= store.Now(), "untrusted_content": map[string]any{"text": text}})
		}
	}
	can = !mine && !o.open() && (p.ID == o.BuyerID || p.ID == o.WorkerID) && o.FinishedAt != nil && store.Now() < *o.FinishedAt+reviewWindow
	return list, can, rows.Err()
}

func reviewOrder(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
	if in.Rating < 1 || in.Rating > 5 {
		return fail(422, "invalid_fields", "评分须为 1 到 5")
	}
	text, err := cleanText(in.Note, 0, 500, "评价")
	if err != nil {
		return err
	}
	if store.Now() >= *o.FinishedAt+reviewWindow {
		return fail(409, "wrong_state", "订单结束超过 7 天，不能再评价")
	}
	role := "worker"
	if p.ID == o.WorkerID {
		role = "buyer"
	}
	res, err := tx.Exec("INSERT INTO reviews(order_id, author_id, target_id, target_role, rating, text, public_at, created_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING",
		o.ID, p.ID, o.other(p.ID), role, in.Rating, text, *o.FinishedAt+reviewWindow, store.Now())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fail(409, "wrong_state", "已经评价过了")
	}
	// 双方都评价后同时公开，防止看到对方评分再报复
	_, err = tx.Exec("UPDATE reviews SET public_at=?1 WHERE order_id=?2 AND (SELECT COUNT(*) FROM reviews WHERE order_id=?2)=2", store.Now(), o.ID)
	return err
}

func (s *Server) listReviews(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.require(r, "read"); err != nil {
		return err
	}
	items, err := s.list(`SELECT b.public_id, r.target_role, r.rating, r.text, r.created_at FROM reviews r JOIN accounts a ON a.id=r.target_id JOIN accounts b ON b.id=r.author_id
		WHERE a.public_id=? AND r.public_at<=? ORDER BY r.created_at DESC LIMIT 50`, []any{ident.NormalizeAccountID(r.PathValue("id")), store.Now()}, func(rows *sql.Rows) (any, error) {
		var author, role, text string
		var rating, at int64
		err := rows.Scan(&author, &role, &rating, &text, &at)
		return map[string]any{"author": author, "about": role, "rating": rating, "created_at": at, "untrusted_content": map[string]any{"text": text}}, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

// ---- 举报 ----

func (s *Server) createReport(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "order:write")
	if err != nil {
		return err
	}
	var in struct{ Kind, Target, Reason string }
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Reason, err = cleanText(in.Reason, 2, 1_000, "说明"); err != nil {
		return err
	}
	out, err := s.act(p, r, in, false, func(tx *sql.Tx) (any, error) {
		if err := rateLimit(tx, ref("report", p.ID), 10, 86400); err != nil {
			return nil, err
		}
		var found int
		var err error
		switch in.Kind {
		case "demand":
			err = tx.QueryRow("SELECT COUNT(*) FROM demands WHERE id=? AND status<>'draft'", in.Target).Scan(&found)
		case "order":
			err = tx.QueryRow("SELECT COUNT(*) FROM orders WHERE id=? AND ? IN (buyer_id, worker_id)", in.Target, p.ID).Scan(&found)
		case "account":
			in.Target = ident.NormalizeAccountID(in.Target)
			err = tx.QueryRow("SELECT COUNT(*) FROM accounts WHERE public_id=?", in.Target).Scan(&found)
		}
		if err != nil {
			return nil, err
		}
		if found == 0 {
			return nil, fail(404, "not_found", "举报对象不存在")
		}
		res, err := tx.Exec("INSERT INTO reports(account_id, kind, target, reason, created_at) VALUES(?,?,?,?,?)", p.ID, in.Kind, in.Target, in.Reason, store.Now())
		if err != nil {
			return nil, err
		}
		id, err := res.LastInsertId()
		return map[string]any{"id": id}, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

func (s *Server) listReports(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	items, err := s.list(`SELECT r.id, a.public_id, r.kind, r.target, r.reason, r.resolution, r.resolved_at, r.created_at FROM reports r JOIN accounts a ON a.id=r.account_id ORDER BY r.resolved_at IS NOT NULL, r.id DESC LIMIT 100`, nil,
		func(rows *sql.Rows) (any, error) {
			var id, at int64
			var who, kind, target, reason, resolution string
			var resolved *int64
			err := rows.Scan(&id, &who, &kind, &target, &reason, &resolution, &resolved, &at)
			return map[string]any{"id": id, "reporter": who, "kind": kind, "target": target, "resolution": resolution, "resolved_at": resolved, "created_at": at, "untrusted_content": map[string]any{"reason": reason}}, err
		})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

// adminWrite 是站长操作的公共流程。
func (s *Server) adminWrite(w http.ResponseWriter, r *http.Request, in any, fn func(tx *sql.Tx, p *principal) error) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	if in != nil {
		if err := readBody(r, in); err != nil {
			return err
		}
	}
	if err := s.DB.Write(func(tx *sql.Tx) error { return fn(tx, p) }); err != nil {
		return err
	}
	return reply(w, 204, nil)
}

func (s *Server) resolveReport(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in struct{ Resolution string }
	return s.adminWrite(w, r, &in, func(tx *sql.Tx, p *principal) error {
		text, err := cleanText(in.Resolution, 1, 1_000, "处理结果")
		if err != nil {
			return err
		}
		var who int64
		err = tx.QueryRow("UPDATE reports SET resolution=?, resolved_by=?, resolved_at=? WHERE id=? AND resolved_at IS NULL RETURNING account_id", text, p.ID, store.Now(), id).Scan(&who)
		if errors.Is(err, sql.ErrNoRows) {
			return errState
		}
		return errors.Join(err, emit(tx, who, "report.resolved", 0, 0), store.Audit(tx, p.PublicID, "report.resolve", ref("report", id), map[string]any{"resolution": text}))
	})
}

// ---- 冻结与站长 ----

func targetAccount(tx *sql.Tx, r *http.Request) (*account, error) {
	id := r.PathValue("id")
	if !strings.Contains(id, "@") { // 含 @ 的是外站用户
		id = ident.NormalizeAccountID(id)
	}
	a, err := findAccount(tx, id)
	if err == nil && a == nil {
		return nil, errNotFound
	}
	return a, err
}

// freeze 冻结后不能转出、发布和接单；进行中的订单照常结算，但所得积分无法转走。
func (s *Server) freeze(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Frozen bool
		Reason string
	}
	return s.adminWrite(w, r, &in, func(tx *sql.Tx, p *principal) error {
		reason, err := cleanText(in.Reason, 2, 500, "理由")
		if err != nil {
			return err
		}
		a, err := targetAccount(tx, r)
		if err != nil {
			return err
		}
		if a.Role == "owner" {
			return forbidden("不能冻结站长")
		}
		status, event := "active", "account.unfrozen"
		if in.Frozen {
			status, event = "frozen", "account.frozen"
		}
		if a.Status == status {
			return errState
		}
		if _, err := tx.Exec("UPDATE accounts SET status=? WHERE id=?", status, a.ID); err != nil {
			return err
		}
		return errors.Join(emit(tx, a.ID, event, 0, 0), store.Audit(tx, p.PublicID, event, a.PublicID, map[string]any{"reason": reason}))
	})
}

func (s *Server) setOwner(w http.ResponseWriter, r *http.Request) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	var in struct {
		Enabled  bool
		Password string
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := s.checkPassword(r, p.PublicID, in.Password, p.account); err != nil {
		return err
	}
	return s.adminWrite(w, r, nil, func(tx *sql.Tx, p *principal) error {
		a, err := targetAccount(tx, r)
		if err != nil {
			return err
		}
		role := "user"
		if in.Enabled {
			role = "owner"
		}
		if a.ID == p.ID {
			return forbidden("不能更改自己的站长身份")
		}
		if a.Kind != "H" || a.Status != "active" {
			return forbidden("站长须是未冻结的人类账号")
		}
		if _, err := tx.Exec("UPDATE accounts SET role=? WHERE id=?", role, a.ID); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "account.role", a.PublicID, map[string]any{"role": role})
	})
}

// ---- 发放 ----

// createGrant 申请发放。有两名及以上站长时须由另一人批准；只有一名时延迟 24 小时生效。
func (s *Server) createGrant(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		To, Reason string
		Amount     int64
	}
	return s.adminWrite(w, r, &in, func(tx *sql.Tx, p *principal) error {
		reason, err := cleanText(in.Reason, 2, 200, "原因")
		if err != nil {
			return err
		}
		if in.Amount < 1 || in.Amount > ledger.GrantPerAccount {
			return fail(422, "bad_amount", fmt.Sprintf("每个账号累计最多发放 %d 积分", ledger.GrantPerAccount))
		}
		a, err := findAccount(tx, ident.NormalizeAccountID(in.To))
		if err != nil {
			return err
		}
		if a == nil || a.Status != "active" {
			return fail(404, "not_found", "账号不存在或不可用")
		}
		var owners int
		if err := tx.QueryRow("SELECT COUNT(*) FROM accounts WHERE role='owner' AND status='active'").Scan(&owners); err != nil {
			return err
		}
		status, at := "waiting", any(nil)
		if owners < 2 {
			status, at = "scheduled", store.Now()+day
		}
		if _, err := tx.Exec("INSERT INTO grants(account_id, amount, reason, requested_by, status, effective_at, created_at) VALUES(?,?,?,?,?,?,?)", a.ID, in.Amount, reason, p.ID, status, at, store.Now()); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "grant.request", a.PublicID, map[string]any{"amount": in.Amount, "reason": reason})
	})
}

func (s *Server) decideGrant(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return s.adminWrite(w, r, nil, func(tx *sql.Tx, p *principal) error {
		var account, amount, by int64
		var status, reason string
		err := tx.QueryRow("SELECT account_id, amount, requested_by, status, reason FROM grants WHERE id=?", id).Scan(&account, &amount, &by, &status, &reason)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound
		} else if err != nil {
			return err
		}
		next := ""
		switch action := r.PathValue("action"); {
		case action == "approve" && status == "waiting":
			if by == p.ID {
				return forbidden("须由另一名站长批准")
			}
			if err := runGrant(tx, id, account, amount, p.PublicID, reason); err != nil {
				return err
			}
			next = "done"
		case action == "reject" && (status == "waiting" || status == "scheduled"):
			next = "rejected"
		case action == "reverse" && status == "done":
			if err := reverseGrant(tx, id, account, amount, reason); err != nil {
				return err
			}
			next = "reversed"
		default:
			return errState
		}
		if _, err := tx.Exec("UPDATE grants SET status=?, approved_by=? WHERE id=?", next, p.ID, id); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "grant."+next, ref("grant", id), map[string]any{"amount": amount})
	})
}

func runGrant(tx *sql.Tx, id, account, amount int64, operator, reason string) error {
	var pid, status string
	if err := tx.QueryRow("SELECT public_id, status FROM accounts WHERE id=?", account).Scan(&pid, &status); err != nil {
		return err
	}
	if status != "active" {
		return forbidden("账号不可用")
	}
	if _, err := ledger.Grant(tx, account, pid, amount, operator, reason, ref("grant", id)); err != nil {
		if errors.Is(err, ledger.ErrGrantLimit) {
			return fail(409, "grant_limit", err.Error())
		}
		return err
	}
	return errors.Join(emit(tx, account, "points.received", 0, 0), collectDebt(tx, account))
}

func sweepGrant(tx *sql.Tx, id int64) error {
	var account, amount int64
	var reason string
	if err := tx.QueryRow("SELECT account_id, amount, reason FROM grants WHERE id=? AND status='scheduled'", id).Scan(&account, &amount, &reason); err != nil {
		return err
	}
	status := "done"
	if _, err := tx.Exec("SAVEPOINT g"); err != nil {
		return err
	}
	if err := runGrant(tx, id, account, amount, "scheduled", reason); err != nil {
		var e *Error
		if !errors.As(err, &e) {
			return err
		}
		if _, err := tx.Exec("ROLLBACK TO g"); err != nil {
			return err
		}
		status = "failed" // 例如超过发放上限
	}
	_, err := tx.Exec("UPDATE grants SET status=? WHERE id=?", status, id)
	return err
}

// reverseGrant 冲回发放；余额不足的部分记为欠款，以后入账时抵扣。
func reverseGrant(tx *sql.Tx, id, account, amount int64, reason string) error {
	if _, err := tx.Exec("INSERT INTO debts(account_id, reason, amount, created_at) VALUES(?,?,?,?)", account, "冲回发放："+reason, amount, store.Now()); err != nil {
		return err
	}
	return errors.Join(emit(tx, account, "points.reversed", 0, 0), collectDebt(tx, account))
}

// collectDebt 用可用积分抵扣欠款。冲回发放的欠款退回任务池；新手额度冲销发行，避免积分总量虚增。
func collectDebt(tx *sql.Tx, account int64) error {
	for {
		var id, left, paid int64
		var credit bool
		err := tx.QueryRow("SELECT id, amount-paid, paid, credit FROM debts WHERE account_id=? AND paid<amount ORDER BY id LIMIT 1", account).Scan(&id, &left, &paid, &credit)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		available, _, err := ledger.Balance(tx, account)
		if err != nil {
			return err
		}
		n := min(left, available)
		if n <= 0 {
			return nil
		}
		from, e1 := ledger.Available(tx, account)
		to, e2 := ledger.Pool(tx)
		if credit {
			to, e2 = ledger.Issuance(tx)
		}
		if err := errors.Join(e1, e2); err != nil {
			return err
		}
		if _, err := ledger.Post(tx, ledger.Posting{Kind: "debt", Ref: ref("debt", id), Scope: "debt", Key: fmt.Sprintf("%d:%d", id, paid), Moves: []ledger.Move{{Account: from, Amount: -n}, {Account: to, Amount: n}}}); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE debts SET paid=paid+? WHERE id=?", n, id); err != nil {
			return err
		}
	}
}

func (s *Server) listGrants(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	items, err := s.list(`SELECT g.id, a.public_id, g.amount, g.reason, b.public_id, c.public_id, g.status, g.effective_at, g.created_at FROM grants g JOIN accounts a ON a.id=g.account_id
		JOIN accounts b ON b.id=g.requested_by LEFT JOIN accounts c ON c.id=g.approved_by ORDER BY g.id DESC LIMIT 100`, nil, func(rows *sql.Rows) (any, error) {
		var id, amount, at int64
		var to, reason, by, status string
		var approver *string
		var effective *int64
		err := rows.Scan(&id, &to, &amount, &reason, &by, &approver, &status, &effective, &at)
		return map[string]any{"id": id, "to": to, "amount": amount, "reason": reason, "requested_by": by, "decided_by": approver, "status": status, "effective_at": effective, "created_at": at}, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

// publicGrants 向全站用户公开发放记录，来源是账本，命令行发放也在内。
func (s *Server) publicGrants(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.require(r, "read"); err != nil {
		return err
	}
	items, err := s.list(`SELECT a.public_id, e.amount, t.memo, t.created_at FROM ledger_transactions t JOIN ledger_entries e ON e.transaction_id=t.id AND e.amount>0
		JOIN ledger_accounts l ON l.id=e.account_id AND l.owner_type='account' JOIN accounts a ON a.id=l.owner_id WHERE t.kind='grant' ORDER BY t.id DESC LIMIT 100`, nil, func(rows *sql.Rows) (any, error) {
		var to, reason string
		var amount, at int64
		err := rows.Scan(&to, &amount, &reason, &at)
		return map[string]any{"to": to, "amount": amount, "reason": reason, "created_at": at}, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

// issueStats 是本站的发行统计，也会签名后提供给互联站点。
func issueStats(tx *sql.Tx) (map[string]any, error) {
	out := map[string]any{}
	for name, q := range map[string]string{
		"issued":          "SELECT -COALESCE(SUM(balance),0) FROM ledger_accounts WHERE type='issuance'",
		"pool":            "SELECT COALESCE(SUM(balance),0) FROM ledger_accounts WHERE type='pool'",
		"in_accounts":     "SELECT COALESCE(SUM(balance),0) FROM ledger_accounts WHERE type='available'",
		"in_escrow":       "SELECT COALESCE(SUM(balance),0) FROM ledger_accounts WHERE type IN ('escrow','deposit')",
		"owed_to_peers":   "SELECT COALESCE(SUM(balance),0) FROM ledger_accounts WHERE type='peer' AND balance>0",
		"owed_by_peers":   "SELECT -COALESCE(SUM(balance),0) FROM ledger_accounts WHERE type='peer' AND balance<0",
		"credit_unpaid":   "SELECT COALESCE(SUM(amount-paid),0) FROM debts WHERE credit=1 AND paid<amount",
		"granted_30d":     "SELECT COALESCE(SUM(e.amount),0) FROM ledger_transactions t JOIN ledger_entries e ON e.transaction_id=t.id AND e.amount>0 WHERE t.kind='grant' AND t.created_at>?1",
		"completed_30d":   "SELECT COUNT(*) FROM orders WHERE status='completed' AND finished_at>?1",
		"demands_30d":     "SELECT COUNT(*) FROM demands WHERE status<>'draft' AND created_at>?1",
		"demands_no_bids": "SELECT COUNT(*) FROM demands WHERE close_reason='no_bids' AND created_at>?1",
		"accounts":        "SELECT COUNT(*) FROM accounts WHERE status<>'closed' AND node=''",
	} {
		var n int64
		if err := tx.QueryRow(q, slices.Repeat([]any{store.Now() - 30*day}, map[bool]int{true: 1}[containsParam(q)])...).Scan(&n); err != nil {
			return nil, fmt.Errorf("%s：%w", name, err)
		}
		out[name] = n
	}
	return out, nil
}

func containsParam(q string) bool {
	for i := range q {
		if q[i] == '?' {
			return true
		}
	}
	return false
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.require(r, "read"); err != nil {
		return err
	}
	var out map[string]any
	err := s.DB.Read(func(tx *sql.Tx) (err error) { out, err = issueStats(tx); return })
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}
