package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const overdueGrace = 7 * day // 逾期后双方都不处理时，再过这么久自动取消

type order struct {
	ID, DemandID, BuyerID, WorkerID, Price, Deposit, Hours, AcceptHours int64
	Status, Outcome, DepositTo                                          string
	StartedAt, DueAt, OverdueAt, Remaining, Revisions, Inputs           int64
	Progressed                                                          bool
	TimerAt, ProposalBy, ProposalAmount, DisputedBy, EvidenceUntil      *int64
	WorkerAmount, FinishedAt, RuledBy, RuledPercent                     *int64
	RuledToBuyer, Appealed                                              bool
}

const orderCols = `o.id, o.demand_id, o.buyer_id, o.worker_id, o.price, o.deposit, o.hours, o.acceptance_hours, o.status, o.outcome, o.deposit_to, o.started_at, o.due_at, o.overdue_at,
	o.remaining, o.revisions, o.inputs, o.progressed, o.timer_at, o.proposal_by, o.proposal_amount, o.disputed_by, o.evidence_until, o.worker_amount, o.finished_at, o.ruled_by, o.ruled_percent, o.ruled_to_buyer, o.appealed`

func scanOrder(r scanner, extra ...any) (*order, error) {
	o := &order{}
	err := r.Scan(append([]any{&o.ID, &o.DemandID, &o.BuyerID, &o.WorkerID, &o.Price, &o.Deposit, &o.Hours, &o.AcceptHours, &o.Status, &o.Outcome, &o.DepositTo, &o.StartedAt, &o.DueAt, &o.OverdueAt,
		&o.Remaining, &o.Revisions, &o.Inputs, &o.Progressed, &o.TimerAt, &o.ProposalBy, &o.ProposalAmount, &o.DisputedBy, &o.EvidenceUntil, &o.WorkerAmount, &o.FinishedAt, &o.RuledBy, &o.RuledPercent, &o.RuledToBuyer, &o.Appealed}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return o, err
}

func loadOrder(tx *sql.Tx, id int64) (*order, error) {
	return scanOrder(tx.QueryRow("SELECT "+orderCols+" FROM orders o WHERE o.id=?", id))
}

func (o *order) small() bool { return o.Price <= smallOrder }

func (o *order) open() bool { return o.Status != "completed" && o.Status != "cancelled" }

func (o *order) other(id int64) int64 {
	if id == o.BuyerID {
		return o.WorkerID
	}
	return o.BuyerID
}

// arbiter 判断能否裁决：须为站长或仲裁员，且与双方都无关联。
func arbiter(tx *sql.Tx, p *principal, o *order) (bool, error) {
	if (p.Role != "owner" && !p.Arbitrator) || p.ID == o.BuyerID || p.ID == o.WorkerID {
		return false, nil
	}
	a, e1 := related(tx, p.ID, o.BuyerID)
	b, e2 := related(tx, p.ID, o.WorkerID)
	if err := errors.Join(e1, e2); err != nil || a || b {
		return false, err
	}
	if o.Appealed && o.RuledBy != nil && *o.RuledBy == p.ID && o.Status == "disputed" {
		// 复核须换人；站内没有其他合格的人时，才允许同一人复核
		var others int
		err := tx.QueryRow(`SELECT COUNT(*) FROM accounts a JOIN emails e ON e.id=a.email_id WHERE a.status='active' AND (a.role='owner' OR a.arbitrator=1) AND a.id<>?1
			AND e.canonical NOT IN (SELECT e2.canonical FROM accounts a2 JOIN emails e2 ON e2.id=a2.email_id WHERE a2.id IN (?2,?3))`, p.ID, o.BuyerID, o.WorkerID).Scan(&others)
		return others == 0, err
	}
	return true, nil
}

// startOrder 生成订单：退回差价，收取保证金。
func startOrder(tx *sql.Tx, p *principal, d *demand, b *bid) error {
	var running int64
	if err := tx.QueryRow("SELECT COUNT(*) FROM orders WHERE worker_id=? AND status NOT IN ('completed','cancelled')", p.ID).Scan(&running); err != nil {
		return err
	}
	if running >= p.limits().Orders {
		return fail(403, "level_limit", fmt.Sprintf("当前等级最多同时进行 %d 个订单", p.limits().Orders))
	}
	deposit := int64(0)
	if b.Price > smallOrder {
		deposit = b.Price / 10
	}
	if err := p.spend(tx, "points:spend", deposit); err != nil {
		return err
	}
	now := store.Now()
	due := now + b.Hours*hour
	if err := setDemand(tx, d, "ordered", "", 0); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE bids SET status='won' WHERE id=?", b.ID); err != nil {
		return err
	}
	res, err := tx.Exec(`INSERT INTO orders(demand_id, buyer_id, worker_id, price, deposit, hours, acceptance_hours, started_at, due_at, overdue_at, timer_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		d.ID, d.AccountID, b.AccountID, b.Price, deposit, b.Hours, d.AcceptHours, now, due, due+day, due+day+overdueGrace)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	lock, e1 := escrow(tx, d.ID)
	buyer, e2 := ledger.Available(tx, d.AccountID)
	worker, e3 := ledger.Available(tx, b.AccountID)
	pledge, e4 := ledger.Account(tx, "order", id, "deposit")
	if err := errors.Join(e1, e2, e3, e4); err != nil {
		return err
	}
	if diff := d.Budget - b.Price; diff > 0 || deposit > 0 {
		if _, err := ledger.Post(tx, ledger.Posting{Kind: "order.start", Ref: ref("order", id), Scope: "order", Key: "start:" + strconv.FormatInt(id, 10),
			Moves: []ledger.Move{{Account: lock, Amount: -diff}, {Account: buyer, Amount: diff}, {Account: worker, Amount: -deposit}, {Account: pledge, Amount: deposit}}}); err != nil {
			return err
		}
		if err := collectDebt(tx, d.AccountID); err != nil { // 退回的差价先还欠款
			return err
		}
	}
	rows, err := tx.Query("UPDATE bids SET status='lost' WHERE demand_id=? AND status='active' RETURNING account_id", d.ID)
	if err != nil {
		return err
	}
	var losers []int64
	for rows.Next() {
		var a int64
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return err
		}
		losers = append(losers, a)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, a := range losers {
		if err := emit(tx, a, "bid.lost", d.ID, 0); err != nil {
			return err
		}
	}
	return errors.Join(emit(tx, b.AccountID, "order.started", d.ID, id), emit(tx, d.AccountID, "order.confirmed", d.ID, id),
		store.Audit(tx, p.PublicID, "order.start", ref("order", id), map[string]any{"price": b.Price, "deposit": deposit}))
}

// finish 结清订单。workerAmount 为付给接单者的部分（含手续费），其余退给发布者。
func finish(tx *sql.Tx, o *order, status, outcome string, workerAmount int64, depositToBuyer bool, actor string) error {
	if workerAmount < 0 || workerAmount > o.Price {
		return ledger.ErrBadAmount
	}
	fee := workerAmount * feePercent / 100
	lock, e1 := escrow(tx, o.DemandID)
	pledge, e2 := ledger.Account(tx, "order", o.ID, "deposit")
	buyer, e3 := ledger.Available(tx, o.BuyerID)
	worker, e4 := ledger.Available(tx, o.WorkerID)
	pool, e5 := ledger.Account(tx, "platform", 0, "pool")
	if err := errors.Join(e1, e2, e3, e4, e5); err != nil {
		return err
	}
	// 接单者在外站时，应得部分记到对方站点名下，手续费两站各半
	node, err := accountNode(tx, o.WorkerID)
	if err != nil {
		return err
	}
	pay, poolShare := workerAmount-fee, fee
	if node != "" {
		peer, err := loadPeer(tx, node)
		if err != nil {
			return err
		}
		if worker, err = peerAccount(tx, peer); err != nil {
			return err
		}
		poolShare = fee / 2
		pay = workerAmount - poolShare
	}
	depositTo, target := "worker", worker
	if depositToBuyer {
		depositTo, target = "buyer", buyer
	}
	res, err := tx.Exec(`UPDATE orders SET status=?, outcome=?, worker_amount=?, deposit_to=?, finished_at=?, timer_at=NULL, proposal_by=NULL, proposal_amount=NULL WHERE id=? AND status=?`,
		status, outcome, workerAmount, depositTo, store.Now(), o.ID, o.Status)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errState
	}
	if _, err := ledger.Post(tx, ledger.Posting{Kind: "order." + status, Ref: ref("order", o.ID), Scope: "order", Key: "finish:" + strconv.FormatInt(o.ID, 10),
		Moves: []ledger.Move{{Account: lock, Amount: -o.Price}, {Account: worker, Amount: pay}, {Account: pool, Amount: poolShare}, {Account: buyer, Amount: o.Price - workerAmount},
			{Account: pledge, Amount: -o.Deposit}, {Account: target, Amount: o.Deposit}}}); err != nil {
		return err
	}
	if node != "" {
		if err := issueSettle(tx, node, o, settle{Order: strconv.FormatInt(o.ID, 10), Demand: strconv.FormatInt(o.DemandID, 10), WorkerAmount: workerAmount, Fee: fee, Amount: pay, Status: status, Outcome: outcome}); err != nil {
			return err
		}
	} else if err := ledger.Hold(tx, o.WorkerID, pay, "order"); err != nil {
		return err
	}
	if depositToBuyer {
		if err := ledger.Hold(tx, o.BuyerID, o.Deposit, "deposit"); err != nil {
			return err
		}
	}
	o.Status = status
	if err := errors.Join(collectDebt(tx, o.WorkerID), collectDebt(tx, o.BuyerID)); err != nil {
		return err
	}
	return errors.Join(emit(tx, o.BuyerID, "order."+status, o.DemandID, o.ID), emit(tx, o.WorkerID, "order."+status, o.DemandID, o.ID),
		store.Audit(tx, actor, "order."+status, ref("order", o.ID), map[string]any{"outcome": outcome, "worker_amount": workerAmount, "fee": fee, "deposit_to": depositTo}))
}

// move 改变订单状态，同时作废未确认的协商提议。
func (o *order) move(tx *sql.Tx, status string, due, overdue, timer int64) error {
	var t any
	if timer > 0 {
		t = timer
	}
	res, err := tx.Exec("UPDATE orders SET status=?, due_at=?, overdue_at=?, timer_at=?, proposal_by=NULL, proposal_amount=NULL WHERE id=? AND status=?", status, due, overdue, t, o.ID, o.Status)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errState
	}
	o.Status = status
	return nil
}

func (o *order) note(tx *sql.Tx, accountID int64, typ, text string) error {
	var who any
	if accountID != 0 {
		who = accountID
	}
	_, err := tx.Exec("INSERT INTO order_entries(order_id, account_id, type, text, created_at) VALUES(?,?,?,?,?)", o.ID, who, typ, text, store.Now())
	return err
}

// penalty 是发布者单方取消时给接单者的补偿：未提交进度为 10%，否则按已用工期 20%～80%。
func (o *order) penalty() int64 {
	if !o.Progressed {
		return o.Price * 10 / 100
	}
	left := o.Remaining
	if o.Status == "active" {
		left = max(0, o.DueAt-store.Now())
	}
	return o.Price * min(max(100-left*100/(o.Hours*hour), 20), 80) / 100
}

// ---- 查看 ----

func (o *order) summary(tx *sql.Tx, p *principal) (map[string]any, error) {
	var title string
	if err := tx.QueryRow("SELECT title FROM demands WHERE id=?", o.DemandID).Scan(&title); err != nil {
		return nil, err
	}
	buyer, e1 := profile(tx, o.BuyerID)
	worker, e2 := profile(tx, o.WorkerID)
	role := "arbiter"
	if p.ID == o.BuyerID {
		role = "buyer"
	} else if p.ID == o.WorkerID {
		role = "worker"
	}
	var by any
	if o.ProposalBy != nil {
		by = "worker"
		if *o.ProposalBy == o.BuyerID {
			by = "buyer"
		}
	}
	yours := role == "worker" && o.Status == "active" || role == "buyer" && slices.Contains([]string{"submitted", "settling", "waiting_input"}, o.Status) || by != nil && by != role && role != "arbiter"
	return map[string]any{"id": o.ID, "demand_id": o.DemandID, "role": role, "buyer": buyer, "worker": worker, "price": o.Price, "deposit": o.Deposit, "hours": o.Hours,
		"acceptance_hours": o.AcceptHours, "status": o.Status, "outcome": o.Outcome, "started_at": o.StartedAt, "due_at": o.DueAt, "overdue_at": o.OverdueAt, "timer_at": o.TimerAt,
		"revisions": o.Revisions, "input_requests": o.Inputs, "proposal_by": by, "proposal_amount": o.ProposalAmount, "evidence_until": o.EvidenceUntil,
		"worker_amount": o.WorkerAmount, "deposit_to": o.DepositTo, "ruled_percent": o.RuledPercent, "ruled_to_buyer": o.RuledToBuyer, "appealed": o.Appealed, "finished_at": o.FinishedAt, "your_turn": yours,
		"untrusted_content": map[string]any{"title": title}}, errors.Join(e1, e2)
}

func (o *order) view(tx *sql.Tx, p *principal) (map[string]any, error) {
	judge, err := arbiter(tx, p, o)
	if err != nil {
		return nil, err
	}
	// 站长和仲裁员只能看到进入过仲裁的订单
	if p.ID != o.BuyerID && p.ID != o.WorkerID && !(judge && o.DisputedBy != nil) && !(o.RuledBy != nil && *o.RuledBy == p.ID) {
		return nil, errNotFound
	}
	m, err := o.summary(tx, p)
	if err != nil {
		return nil, err
	}
	d, err := loadDemand(tx, o.DemandID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT x.id, x.type, x.text, x.created_at, a.public_id, x.account_id FROM order_entries x LEFT JOIN accounts a ON a.id=x.account_id WHERE x.order_id=? ORDER BY x.id", o.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []any{}
	for rows.Next() {
		var id, at int64
		var typ, text string
		var who *string
		var account *int64
		if err := rows.Scan(&id, &typ, &text, &at, &who, &account); err != nil {
			return nil, err
		}
		role := "system"
		if account != nil {
			role = "arbiter"
			if *account == o.BuyerID {
				role = "buyer"
			} else if *account == o.WorkerID {
				role = "worker"
			}
		}
		entries = append(entries, map[string]any{"id": id, "type": typ, "author": who, "role": role, "created_at": at, "untrusted_content": map[string]any{"text": text}})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if m["reviews"], m["can_review"], err = o.reviews(tx, p); err != nil {
		return nil, err
	}
	m["entries"], m["can_rule"], m["cancel_compensation"] = entries, judge && o.Status == "disputed", o.penalty()
	m["untrusted_content"] = map[string]any{"title": d.Title, "description": d.Description, "acceptance": d.Acceptance}
	return m, rows.Err()
}

func (s *Server) listOrders(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	before, err := queryInt(r, "before", maxID, maxID)
	if err != nil {
		return err
	}
	disputes := r.URL.Query().Get("disputes") == "1"
	if disputes && p.Role != "owner" && !p.Arbitrator {
		return forbidden("只有站长和仲裁员可以查看")
	}
	items := []any{}
	var next any
	err = s.DB.Read(func(tx *sql.Tx) error {
		where, args := "? IN (o.buyer_id, o.worker_id)", []any{p.ID, before}
		if disputes {
			where = "? NOT IN (o.buyer_id, o.worker_id) AND o.status='disputed'"
		}
		rows, err := tx.Query("SELECT "+orderCols+" FROM orders o WHERE "+where+" AND o.id<? ORDER BY o.id DESC LIMIT 51", args...)
		if err != nil {
			return err
		}
		var list []*order
		for rows.Next() {
			o, err := scanOrder(rows)
			if err != nil {
				rows.Close()
				return err
			}
			list = append(list, o)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(list) > 50 {
			list = list[:50]
			next = list[49].ID
		}
		for _, o := range list {
			if disputes {
				if ok, err := arbiter(tx, p, o); err != nil {
					return err
				} else if !ok {
					continue
				}
			}
			m, err := o.summary(tx, p)
			if err != nil {
				return err
			}
			items = append(items, m)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !disputes && before == maxID { // 外站订单放在第一页
		remote, err := s.remoteList(p, true)
		if err != nil {
			return err
		}
		items = append(remote, items...)
	}
	return reply(w, 200, map[string]any{"items": items, "next_before": next})
}

func (s *Server) viewOrder(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	if raw := r.PathValue("id"); strings.Contains(raw, "@") {
		return s.viewRemote(w, p, raw, true)
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var out map[string]any
	err = s.DB.Read(func(tx *sql.Tx) error {
		o, err := loadOrder(tx, id)
		if err != nil {
			return err
		}
		out, err = o.view(tx, p)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

// ---- 操作 ----

type orderInput struct {
	Note         string `json:"note"`
	WorkerAmount *int64 `json:"worker_amount"`
	Percent      *int64 `json:"worker_percent"`
	ToBuyer      bool   `json:"deposit_to_buyer"`
	Rating       int    `json:"rating"`
}

type orderAction struct {
	scope string
	who   string // buyer / worker / both / arbiter
	from  []string
	text  int // 说明的最大长度；0 表示不需要说明
	run   func(tx *sql.Tx, p *principal, o *order, in *orderInput) error
}

const (
	noteMax     = 2_000
	deliveryMax = 20_000
)

// orderTable 是订单操作表，本站和外站的请求共用。
var orderTable map[string]orderAction

func init() {
	working := []string{"active", "waiting_input", "submitted", "settling"}
	all := append(slices.Clone(working), "disputed", "ruled")
	orderTable = map[string]orderAction{
		"message": {"order:write", "both", all, noteMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			if err := errors.Join(rateLimit(tx, ref("order-note", p.ID), 120, 3600), o.note(tx, p.ID, "message", in.Note)); err != nil {
				return err
			}
			if p.ID != o.BuyerID && p.ID != o.WorkerID {
				return errors.Join(emit(tx, o.BuyerID, "order.message", o.DemandID, o.ID), emit(tx, o.WorkerID, "order.message", o.DemandID, o.ID))
			}
			return emit(tx, o.other(p.ID), "order.message", o.DemandID, o.ID)
		}},
		"progress": {"order:write", "worker", []string{"active"}, noteMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			if err := rateLimit(tx, ref("order-note", p.ID), 120, 3600); err != nil {
				return err
			}
			_, err := tx.Exec("UPDATE orders SET progressed=1 WHERE id=?", o.ID)
			return errors.Join(err, o.note(tx, p.ID, "progress", in.Note), emit(tx, o.BuyerID, "order.progress", o.DemandID, o.ID))
		}},
		"request-input": {"order:write", "worker", []string{"active"}, noteMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			now := store.Now()
			if o.Inputs >= 2 {
				return fail(409, "too_many_requests_for_input", "每个订单最多索要 2 次资料")
			}
			if now >= o.DueAt {
				return fail(409, "overdue", "已超过交付期限，不能再索要资料")
			}
			if _, err := tx.Exec("UPDATE orders SET inputs=inputs+1, remaining=? WHERE id=?", o.DueAt-now, o.ID); err != nil {
				return err
			}
			// due_at 改作补充资料的截止时间；此后接单者可以取消，再过 7 天自动取消
			return errors.Join(o.move(tx, "waiting_input", now+3*day, now+3*day, now+3*day+overdueGrace), o.note(tx, p.ID, "input_request", in.Note),
				emit(tx, o.BuyerID, "order.input_requested", o.DemandID, o.ID))
		}},
		"provide-input": {"order:write", "buyer", []string{"waiting_input"}, deliveryMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			due := store.Now() + o.Remaining
			return errors.Join(o.move(tx, "active", due, due+day, due+day+overdueGrace), o.note(tx, p.ID, "input", in.Note), emit(tx, o.WorkerID, "order.input_provided", o.DemandID, o.ID))
		}},
		"deliver": {"order:write", "worker", []string{"active"}, deliveryMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			return errors.Join(o.move(tx, "submitted", o.DueAt, o.OverdueAt, store.Now()+o.AcceptHours*hour), o.note(tx, p.ID, "delivery", in.Note), emit(tx, o.BuyerID, "order.delivered", o.DemandID, o.ID))
		}},
		"request-revision": {"order:write", "buyer", []string{"submitted"}, noteMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			if o.Revisions >= 2 {
				return fail(409, "too_many_revisions", "最多要求修改 2 次；请验收或申请仲裁")
			}
			if _, err := tx.Exec("UPDATE orders SET revisions=revisions+1 WHERE id=?", o.ID); err != nil {
				return err
			}
			due := store.Now() + 3*day
			return errors.Join(o.move(tx, "active", due, due, due+overdueGrace), o.note(tx, p.ID, "revision", in.Note), emit(tx, o.WorkerID, "order.revision_requested", o.DemandID, o.ID))
		}},
		"accept": {"order:accept", "buyer", []string{"submitted", "settling"}, 0, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			if err := p.spend(tx, "order:accept", o.Price); err != nil {
				return err
			}
			return finish(tx, o, "completed", "accepted", o.Price, false, p.PublicID)
		}},
		"cancel":         {"order:write", "both", working, 0, cancelOrder},
		"propose-cancel": {"order:write", "both", all, 0, proposeCancel},
		"accept-cancel":  {"order:write", "both", all, 0, acceptCancel},
		"dispute": {"order:write", "both", working, noteMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			until := store.Now() + 2*day
			if o.small() {
				until = store.Now() + day
			}
			if _, err := tx.Exec("UPDATE orders SET disputed_by=?, evidence_until=? WHERE id=?", p.ID, until, o.ID); err != nil {
				return err
			}
			return errors.Join(o.move(tx, "disputed", o.DueAt, o.OverdueAt, 0), o.note(tx, p.ID, "dispute", in.Note), emit(tx, o.other(p.ID), "order.disputed", o.DemandID, o.ID),
				store.Audit(tx, p.PublicID, "order.dispute", ref("order", o.ID), nil))
		}},
		"rule": {"", "arbiter", []string{"disputed"}, noteMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			if o.EvidenceUntil != nil && store.Now() < *o.EvidenceUntil {
				return fail(409, "evidence_period", "举证期尚未结束，暂时不能裁决")
			}
			if in.Percent == nil || *in.Percent < 0 || *in.Percent > 100 {
				return fail(422, "invalid_fields", "支付比例须为 0 到 100")
			}
			status, outcome := "completed", "ruled_paid"
			if *in.Percent == 0 {
				status, outcome = "cancelled", "ruled_refund"
			}
			if _, err := tx.Exec("UPDATE orders SET ruled_by=?, ruled_percent=?, ruled_to_buyer=? WHERE id=?", p.ID, *in.Percent, in.ToBuyer, o.ID); err != nil {
				return err
			}
			if err := o.note(tx, p.ID, "ruling", in.Note); err != nil {
				return err
			}
			if o.Appealed { // 复核为终局，立即执行
				return finish(tx, o, status, outcome, o.Price*(*in.Percent)/100, in.ToBuyer, p.PublicID)
			}
			return errors.Join(o.move(tx, "ruled", o.DueAt, o.OverdueAt, store.Now()+3*day), emit(tx, o.BuyerID, "order.ruled", o.DemandID, o.ID), emit(tx, o.WorkerID, "order.ruled", o.DemandID, o.ID),
				store.Audit(tx, p.PublicID, "order.rule", ref("order", o.ID), map[string]any{"percent": *in.Percent, "deposit_to_buyer": in.ToBuyer}))
		}},
		"appeal": {"order:write", "both", []string{"ruled"}, noteMax, func(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
			if p.ID != o.BuyerID && p.ID != o.WorkerID {
				return forbidden("只有订单双方可以申诉")
			}
			if _, err := tx.Exec("UPDATE orders SET appealed=1, evidence_until=? WHERE id=?", store.Now()+day, o.ID); err != nil {
				return err
			}
			return errors.Join(o.move(tx, "disputed", o.DueAt, o.OverdueAt, 0), o.note(tx, p.ID, "appeal", in.Note), emit(tx, o.other(p.ID), "order.appealed", o.DemandID, o.ID),
				store.Audit(tx, p.PublicID, "order.appeal", ref("order", o.ID), nil))
		}},
		"review": {"order:write", "both", []string{"completed", "cancelled"}, 0, reviewOrder},
	}
}

func (s *Server) orderActions() map[string]handler {
	out := map[string]handler{}
	for name, a := range orderTable {
		out[name] = s.orderHandler(name, a)
	}
	return out
}

func (s *Server) orderHandler(name string, a orderAction) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		var p *principal
		var err error
		if a.who == "arbiter" {
			p, err = s.webUser(r) // 裁决只能在网页上由人操作
		} else {
			p, err = s.require(r, a.scope)
		}
		if err != nil {
			return err
		}
		in := &orderInput{}
		if err := readBody(r, in); err != nil {
			return err
		}
		if raw := r.PathValue("id"); strings.Contains(raw, "@") && a.who != "arbiter" {
			return s.remoteOrderAct(w, r, p, raw, name, in)
		}
		id, err := pathID(r)
		if err != nil {
			return err
		}
		out, err := s.act(p, r, in, false, func(tx *sql.Tx) (any, error) {
			o, err := runOrder(tx, p, id, a, in)
			if err != nil {
				return nil, err
			}
			return o.view(tx, p)
		})
		if err != nil {
			return err
		}
		return reply(w, 200, out)
	}
}

// runOrder 检查身份和状态后执行操作，返回最新的订单。
func runOrder(tx *sql.Tx, p *principal, id int64, a orderAction, in *orderInput) (*order, error) {
	if a.text > 0 {
		var err error
		if in.Note, err = cleanText(in.Note, 1, a.text, "说明"); err != nil {
			return nil, err
		}
	}
	o, err := loadOrder(tx, id)
	if err != nil {
		return nil, err
	}
	if _, err := o.view(tx, p); err != nil { // 无关人员一律视为不存在
		return nil, err
	}
	party := p.ID == o.BuyerID || p.ID == o.WorkerID
	switch {
	case a.who == "buyer" && p.ID != o.BuyerID:
		return nil, forbidden("只有发布者可以操作")
	case a.who == "worker" && p.ID != o.WorkerID:
		return nil, forbidden("只有接单者可以操作")
	case a.who == "arbiter" && party:
		return nil, forbidden("不能裁决自己参与的订单")
	case a.who == "both" && !party && a.text == 0:
		return nil, forbidden("只有订单双方可以操作")
	}
	if !slices.Contains(a.from, o.Status) {
		return nil, errState
	}
	if a.who == "arbiter" {
		if ok, err := arbiter(tx, p, o); err != nil {
			return nil, err
		} else if !ok {
			return nil, forbidden("你不能裁决这个订单；复核须由另一名仲裁员进行")
		}
	}
	if err := a.run(tx, p, o, in); err != nil {
		return nil, err
	}
	return loadOrder(tx, id)
}

// cancelOrder 单方取消，后果由当前情形决定。
func cancelOrder(tx *sql.Tx, p *principal, o *order, _ *orderInput) error {
	now := store.Now()
	if o.Status == "submitted" || o.Status == "settling" {
		return fail(409, "wrong_state", "已经交付，不能单方取消；可以协商取消或申请仲裁")
	}
	if p.ID == o.WorkerID {
		if o.Status == "waiting_input" && now >= o.DueAt {
			return finish(tx, o, "cancelled", "input_timeout", o.Price*10/100, false, p.PublicID)
		}
		return finish(tx, o, "cancelled", "abandoned", 0, true, p.PublicID)
	}
	if o.Status == "active" && now >= o.OverdueAt {
		return finish(tx, o, "cancelled", "overdue", 0, true, p.PublicID)
	}
	if o.Revisions > 0 {
		return fail(409, "wrong_state", "对方已交付过成果，修改期内不能单方取消；可以协商或申请仲裁")
	}
	amount := o.penalty()
	if err := p.spend(tx, "order:accept", amount); err != nil {
		return err
	}
	return finish(tx, o, "cancelled", "buyer_cancelled", amount, false, p.PublicID)
}

func proposeCancel(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
	if in.WorkerAmount == nil || *in.WorkerAmount < 0 || *in.WorkerAmount > o.Price {
		return fail(422, "bad_amount", fmt.Sprintf("付给接单者的积分须在 0 到 %d 之间", o.Price))
	}
	if p.ID == o.BuyerID {
		if err := p.spend(tx, "order:accept", *in.WorkerAmount); err != nil {
			return err
		}
	}
	_, err := tx.Exec("UPDATE orders SET proposal_by=?, proposal_amount=? WHERE id=?", p.ID, *in.WorkerAmount, o.ID)
	return errors.Join(err, o.note(tx, p.ID, "cancel_proposal", strconv.FormatInt(*in.WorkerAmount, 10)), emit(tx, o.other(p.ID), "order.cancel_proposed", o.DemandID, o.ID))
}

func acceptCancel(tx *sql.Tx, p *principal, o *order, in *orderInput) error {
	if o.ProposalBy == nil || *o.ProposalBy == p.ID {
		return fail(409, "wrong_state", "没有等待你确认的取消提议")
	}
	// 必须写明看到的数额，防止对方在确认前改动
	if in.WorkerAmount == nil || *in.WorkerAmount != *o.ProposalAmount {
		return fail(409, "proposal_changed", "提议内容已变化，请重新确认")
	}
	if p.ID == o.BuyerID {
		if err := p.spend(tx, "order:accept", *in.WorkerAmount); err != nil {
			return err
		}
	}
	return finish(tx, o, "cancelled", "agreed", *o.ProposalAmount, false, p.PublicID)
}

func (s *Server) setArbitrator(w http.ResponseWriter, r *http.Request) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	var in struct{ Enabled bool }
	if err := decode(r, &in); err != nil {
		return err
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		a, err := findAccount(tx, r.PathValue("id"))
		if err != nil {
			return err
		}
		if a == nil {
			return errNotFound
		}
		if _, err := tx.Exec("UPDATE accounts SET arbitrator=? WHERE id=?", in.Enabled, a.ID); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "account.arbitrator", a.PublicID, map[string]any{"enabled": in.Enabled})
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}
