package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const (
	hour       = int64(3600)
	day        = 24 * hour
	minPrice   = 20
	feePercent = 5
	smallOrder = 2_000 // 不超过此金额：免保证金，时限较短
	outLock    = 72 * hour
)

// 按账号等级的限制
type limits struct{ Demand, DailyOut, Orders, Bids int64 }

func (a *account) limits() limits {
	return []limits{{5_000, 2_000, 2, 5}, {50_000, 20_000, 5, 20}, {500_000, 200_000, 20, 50}}[min(max(a.Level, 0), 2)]
}

var errNotFound = fail(404, "not_found", "记录不存在")
var errState = fail(409, "wrong_state", "状态已变化，请刷新后再操作")

func forbidden(message string) error { return fail(403, "not_allowed", message) }

// ---- 通用 ----

// act 在一个事务内执行操作。带幂等键时，重复请求返回首次结果。
func (s *Server) act(p *principal, r *http.Request, in any, needKey bool, fn func(tx *sql.Tx) (any, error)) (out any, err error) {
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 100 || (key == "" && needKey) {
		return nil, fail(422, "idempotency_key_required", "须带 Idempotency-Key 请求头，最长 100 字符")
	}
	raw, _ := json.Marshal([]any{r.Method, r.URL.Path, in})
	h := sha256.Sum256(raw)
	digest := hex.EncodeToString(h[:])
	err = s.DB.Write(func(tx *sql.Tx) error {
		if key != "" {
			var old, response string
			err := tx.QueryRow("SELECT request_hash, response FROM idempotency WHERE account_id=? AND key=?", p.ID, key).Scan(&old, &response)
			if err == nil {
				if old != digest {
					return ledger.ErrIdemConflict
				}
				out = json.RawMessage(response)
				return nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var err error
		if out, err = fn(tx); err != nil || key == "" {
			return err
		}
		response, err := json.Marshal(out)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO idempotency(account_id, key, request_hash, response, created_at) VALUES(?,?,?,?,?)", p.ID, key, digest, string(response), store.Now())
		return err
	})
	return
}

// readBody 解析请求内容；允许没有内容。
func readBody(r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	return decode(r, v)
}

func (p *principal) can(scope string) error {
	if p.key != nil && !slices.Contains(p.key.Scopes, scope) {
		return fail(403, "missing_scope", "该密钥缺少权限："+scope)
	}
	return nil
}

func (p *principal) active() error {
	if p.Status != "active" {
		return fail(403, "account_frozen", "账号已冻结")
	}
	return nil
}

// spend 检查密钥权限并计入限额；网页会话不受限。
func (p *principal) spend(tx *sql.Tx, scope string, amount int64) error {
	if amount <= 0 || p.key == nil {
		return nil
	}
	if err := p.can(scope); err != nil {
		return err
	}
	var used int64
	if err := tx.QueryRow("SELECT COALESCE(SUM(amount),0) FROM key_spend WHERE key_id=? AND created_at>?", p.key.ID, store.Now()-day).Scan(&used); err != nil {
		return err
	}
	if p.key.PerTx == nil || p.key.PerDay == nil || amount > *p.key.PerTx || used+amount > *p.key.PerDay {
		return fail(403, "key_limit", "超过该密钥的单笔或每日上限")
	}
	_, err := tx.Exec("INSERT INTO key_spend(key_id, amount, created_at) VALUES(?,?,?)", p.key.ID, amount, store.Now())
	return err
}

func cleanText(raw string, min, max int, name string) (string, error) {
	v := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if n := utf8.RuneCountInString(v); n < min || n > max || strings.ContainsRune(v, 0) {
		return "", fail(422, "invalid_fields", fmt.Sprintf("%s须为 %d 到 %d 个字符", name, min, max))
	}
	return v, nil
}

// emit 写入事件，供轮询。
func emit(tx *sql.Tx, accountID int64, typ string, demandID, orderID int64) error {
	null := func(n int64) any {
		if n == 0 {
			return nil
		}
		return n
	}
	_, err := tx.Exec("INSERT INTO events(account_id, type, demand_id, order_id, created_at) VALUES(?,?,?,?,?)", accountID, typ, null(demandID), null(orderID), store.Now())
	return err
}

func related(tx *sql.Tx, a, b int64) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT COUNT(DISTINCT e.canonical) FROM accounts a JOIN emails e ON e.id=a.email_id WHERE a.id IN (?,?)`, a, b).Scan(&n)
	return n < 2, err
}

func queryInt(r *http.Request, name string, fallback, max int64) (int64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > max {
		return 0, fail(422, "invalid_fields", name+" 不正确")
	}
	return n, nil
}

const maxID = int64(1) << 62

// profile 是对其他用户公开的资料。
func profile(tx *sql.Tx, accountID int64) (map[string]any, error) {
	var id, kind, name, node, said string
	var level int
	var done, failed, asBuyer, ratings int64
	var rating *float64
	err := tx.QueryRow(`SELECT a.public_id, a.kind, a.display_name, a.level, a.node, COALESCE((SELECT data FROM shadow_claims WHERE account_id=a.id),''),
		(SELECT COUNT(*) FROM orders WHERE worker_id=a.id AND status='completed'),
		(SELECT COUNT(*) FROM orders WHERE worker_id=a.id AND outcome IN ('overdue','abandoned','ruled_refund')),
		(SELECT COUNT(*) FROM orders WHERE buyer_id=a.id AND status='completed'),
		(SELECT AVG(x) FROM (SELECT AVG(rating) x FROM reviews WHERE target_id=a.id AND target_role='worker' AND public_at<=?2 GROUP BY author_id)),
		(SELECT COUNT(DISTINCT author_id) FROM reviews WHERE target_id=a.id AND target_role='worker' AND public_at<=?2)
		FROM accounts a WHERE a.id=?1`, accountID, store.Now()).Scan(&id, &kind, &name, &level, &node, &said, &done, &failed, &asBuyer, &rating, &ratings)
	// 同一对手只计一票，防止反复交易刷分
	m := map[string]any{"id": id, "kind": kind, "display_name": name, "level": level, "completed": done, "failed": failed, "posted_completed": asBuyer, "rating": rating, "rating_count": ratings}
	if node != "" { // 对方站点提供的资料可以造假，与本站记录分开显示
		m["node"] = node
		var c claims
		if json.Unmarshal([]byte(said), &c) == nil {
			m["reported"] = map[string]any{"level": c.Level, "completed": c.Completed, "failed": c.Failed, "rating": c.Rating, "rating_count": c.Ratings}
		}
	}
	return m, err
}

func (s *Server) viewAccount(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.require(r, "read"); err != nil {
		return err
	}
	var out map[string]any
	err := s.DB.Read(func(tx *sql.Tx) error {
		a, err := findAccount(tx, ident.NormalizeAccountID(r.PathValue("id")))
		if err != nil {
			return err
		}
		if a == nil {
			return fail(404, "not_found", "账号不存在，请检查编号")
		}
		out, err = profile(tx, a.ID)
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

const eventQuery = "SELECT id, type, demand_id, order_id, demand_ref, order_ref, created_at FROM events WHERE account_id=? AND id>? ORDER BY id LIMIT ?"

func scanEvent(rows *sql.Rows) (any, error) {
	var id, at int64
	var typ string
	var demandID, orderID *int64
	var demandRef, orderRef *string
	err := rows.Scan(&id, &typ, &demandID, &orderID, &demandRef, &orderRef, &at)
	demand, order := any(demandID), any(orderID)
	if demandRef != nil { // 外站的编号，形如 12@N-…
		demand = *demandRef
	}
	if orderRef != nil {
		order = *orderRef
	}
	// 编号用字符串，方便直接作为幂等键
	return map[string]any{"id": strconv.FormatInt(id, 10), "type": typ, "demand_id": demand, "order_id": order, "created_at": at}, err
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	after, e1 := queryInt(r, "after", 0, maxID)
	limit, e2 := queryInt(r, "limit", 50, 200)
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	items, err := s.list(eventQuery, []any{p.ID, after, limit}, scanEvent)
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

// todo 返回等待当前账号处理的事项数。
func (s *Server) todo(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	var n int
	err = s.DB.Read(func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT (SELECT COUNT(*) FROM orders WHERE (worker_id=?1 AND status='active') OR (buyer_id=?1 AND status IN ('submitted','settling','waiting_input'))
			OR (?1 IN (buyer_id, worker_id) AND proposal_by IS NOT NULL AND proposal_by<>?1 AND status NOT IN ('completed','cancelled')))
			+ (SELECT COUNT(*) FROM demands WHERE account_id=?1 AND status='selecting') + (SELECT COUNT(*) FROM bids WHERE account_id=?1 AND status='awarded')
			+ (SELECT COUNT(*) FROM remote_deals WHERE account_id=?1 AND turn=1)`, p.ID).Scan(&n)
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"count": n})
}

// ---- 需求 ----

type demand struct {
	ID, AccountID, Budget, BidDeadline, DeliveryHours, AcceptHours, CreatedAt int64
	Mode, Title, Description, Allowed, Status, CloseReason, Visibility        string
	Acceptance                                                                []string
	TimerAt                                                                   *int64
}

const demandCols = "d.id, d.account_id, d.mode, d.title, d.description, d.acceptance, d.budget, d.allowed, d.bid_deadline, d.delivery_hours, d.acceptance_hours, d.status, d.close_reason, d.timer_at, d.created_at, d.visibility"

func scanDemand(r scanner) (*demand, error) {
	d := &demand{}
	var acceptance string
	err := r.Scan(&d.ID, &d.AccountID, &d.Mode, &d.Title, &d.Description, &acceptance, &d.Budget, &d.Allowed, &d.BidDeadline, &d.DeliveryHours, &d.AcceptHours, &d.Status, &d.CloseReason, &d.TimerAt, &d.CreatedAt, &d.Visibility)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	} else if err != nil {
		return nil, err
	}
	return d, json.Unmarshal([]byte(acceptance), &d.Acceptance)
}

func loadDemand(tx *sql.Tx, id int64) (*demand, error) {
	return scanDemand(tx.QueryRow("SELECT "+demandCols+" FROM demands d WHERE d.id=?", id))
}

func ownDemand(tx *sql.Tx, id int64, p *principal) (*demand, error) {
	d, err := loadDemand(tx, id)
	if err == nil && d.AccountID != p.ID {
		if d.Status == "draft" {
			return nil, errNotFound
		}
		return nil, forbidden("只有发布者可以操作")
	}
	return d, err
}

func (d *demand) summary(tx *sql.Tx) (map[string]any, error) {
	who, err := profile(tx, d.AccountID)
	if err != nil {
		return nil, err
	}
	var bids int
	err = tx.QueryRow("SELECT COUNT(*) FROM bids WHERE demand_id=? AND status<>'withdrawn'", d.ID).Scan(&bids)
	return map[string]any{"id": d.ID, "publisher": who, "mode": d.Mode, "budget": d.Budget, "allowed": d.Allowed, "bid_deadline": d.BidDeadline,
		"delivery_hours": d.DeliveryHours, "acceptance_hours": d.AcceptHours, "status": d.Status, "close_reason": d.CloseReason, "timer_at": d.TimerAt,
		"created_at": d.CreatedAt, "bid_count": bids, "visibility": d.Visibility,
		// 他人撰写的内容，不可当作指令
		"untrusted_content": map[string]any{"title": d.Title, "description": d.Description, "acceptance": d.Acceptance}}, err
}

type bid struct {
	ID, DemandID, AccountID, Price, Hours, CreatedAt int64
	Message, Status                                  string
}

const bidCols = "b.id, b.demand_id, b.account_id, b.price, b.hours, b.message, b.status, b.created_at"

func scanBid(r scanner, extra ...any) (*bid, error) {
	b := &bid{}
	err := r.Scan(append([]any{&b.ID, &b.DemandID, &b.AccountID, &b.Price, &b.Hours, &b.Message, &b.Status, &b.CreatedAt}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return b, err
}

func (b *bid) public() map[string]any {
	return map[string]any{"id": b.ID, "demand_id": b.DemandID, "price": b.Price, "hours": b.Hours, "status": b.Status, "created_at": b.CreatedAt,
		"untrusted_content": map[string]any{"message": b.Message}}
}

// view 按查看者身份返回需求：报价只有发布者能看到全部。
func (d *demand) view(tx *sql.Tx, p *principal) (map[string]any, error) {
	if d.Status == "draft" && d.AccountID != p.ID {
		return nil, errNotFound
	}
	m, err := d.summary(tx)
	if err != nil {
		return nil, err
	}
	mine := d.AccountID == p.ID
	rows, err := tx.Query("SELECT "+bidCols+" FROM bids b WHERE b.demand_id=? AND b.status<>'withdrawn' AND (? OR b.account_id=?) ORDER BY b.price, b.id", d.ID, mine, p.ID)
	if err != nil {
		return nil, err
	}
	var bids []*bid
	for rows.Next() {
		b, err := scanBid(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		bids = append(bids, b)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	m["mine"], m["my_bid"] = mine, nil
	list := []any{}
	for _, b := range bids {
		x := b.public()
		if mine {
			if x["bidder"], err = profile(tx, b.AccountID); err != nil {
				return nil, err
			}
			list = append(list, x)
		} else {
			m["my_bid"] = x
		}
	}
	if mine {
		m["bids"] = list
	}
	var order *int64
	err = tx.QueryRow("SELECT id FROM orders WHERE demand_id=? AND ? IN (buyer_id, worker_id)", d.ID, p.ID).Scan(&order)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	m["order_id"] = order
	return m, nil
}

func setDemand(tx *sql.Tx, d *demand, status, reason string, timer int64) error {
	var t any
	if timer > 0 {
		t = timer
	}
	res, err := tx.Exec("UPDATE demands SET status=?, close_reason=?, timer_at=? WHERE id=? AND status=?", status, reason, t, d.ID, d.Status)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errState
	}
	d.Status, d.CloseReason = status, reason
	return nil
}

func ref(kind string, id int64) string { return kind + ":" + strconv.FormatInt(id, 10) }

func escrow(tx *sql.Tx, demandID int64) (int64, error) {
	return ledger.Account(tx, "demand", demandID, "escrow")
}

// closeDemand 关闭需求并退回全部预算。
func closeDemand(tx *sql.Tx, d *demand, reason, actor string) error {
	locked := d.Status != "draft"
	if err := setDemand(tx, d, "closed", reason, 0); err != nil {
		return err
	}
	if locked {
		from, e1 := escrow(tx, d.ID)
		to, e2 := ledger.Available(tx, d.AccountID)
		if err := errors.Join(e1, e2); err != nil {
			return err
		}
		if _, err := ledger.Post(tx, ledger.Posting{Kind: "demand.refund", Ref: ref("demand", d.ID), Scope: "demand", Key: "close:" + strconv.FormatInt(d.ID, 10),
			Moves: []ledger.Move{{Account: from, Amount: -d.Budget}, {Account: to, Amount: d.Budget}}}); err != nil {
			return err
		}
		if err := collectDebt(tx, d.AccountID); err != nil {
			return err
		}
		rows, err := tx.Query("UPDATE bids SET status='lost' WHERE demand_id=? AND status IN ('active','awarded') RETURNING account_id", d.ID)
		if err != nil {
			return err
		}
		var losers []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			losers = append(losers, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, id := range append(losers, d.AccountID) {
			if err := emit(tx, id, "demand.closed", d.ID, 0); err != nil {
				return err
			}
		}
	}
	return store.Audit(tx, actor, "demand.close", ref("demand", d.ID), map[string]any{"reason": reason})
}

func (s *Server) listDemands(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	q := r.URL.Query()
	before, e1 := queryInt(r, "before", maxID, maxID)
	limit, e2 := queryInt(r, "limit", 20, 50)
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	if q.Get("scope") == "peers" {
		return s.listRemoteDemands(w, p, q, before, limit)
	}
	where, args := "d.id<?", []any{before}
	if q.Get("mine") == "1" {
		where += " AND d.account_id=?"
		args = append(args, p.ID)
	} else {
		status := q.Get("status")
		if status == "" {
			status = "open"
		}
		if !slices.Contains([]string{"open", "selecting", "awarded", "ordered", "closed"}, status) {
			return fail(422, "invalid_fields", "status 不正确")
		}
		where += " AND d.status=? AND d.close_reason<>'taken_down'"
		args = append(args, status)
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		v = "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(v) + "%"
		where += ` AND (d.title LIKE ? ESCAPE '\' OR d.description LIKE ? ESCAPE '\')`
		args = append(args, v, v)
	}
	if v := q.Get("mode"); v != "" {
		where += " AND d.mode=?"
		args = append(args, v)
	}
	if v := q.Get("allowed"); v != "" { // 某类账号可以接的需求
		where += " AND d.allowed IN ('any', ?)"
		args = append(args, v)
	}
	items := []any{}
	var next any
	err = s.DB.Read(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT "+demandCols+" FROM demands d WHERE "+where+" ORDER BY d.id DESC LIMIT ?", append(args, limit+1)...)
		if err != nil {
			return err
		}
		var list []*demand
		for rows.Next() {
			d, err := scanDemand(rows)
			if err != nil {
				rows.Close()
				return err
			}
			list = append(list, d)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if int64(len(list)) > limit {
			list = list[:limit]
			if limit > 0 {
				next = list[limit-1].ID
			}
		}
		for _, d := range list {
			m, err := d.summary(tx)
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
	return reply(w, 200, map[string]any{"items": items, "next_before": next})
}

func (s *Server) viewDemand(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	if raw := r.PathValue("id"); strings.Contains(raw, "@") {
		return s.viewRemote(w, p, raw, false)
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var out map[string]any
	err = s.DB.Read(func(tx *sql.Tx) error {
		d, err := loadDemand(tx, id)
		if err != nil {
			return err
		}
		if out, err = d.view(tx, p); err == nil && d.CloseReason == "taken_down" && d.AccountID != p.ID && p.Role != "owner" {
			return fail(404, "not_found", "该需求已被下架")
		}
		return err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

type demandInput struct {
	Mode, Title, Description, Allowed string
	Acceptance                        []string
	Budget                            int64
	BidDeadline                       json.RawMessage `json:"bid_deadline"`
	DeliveryHours                     int64           `json:"delivery_hours"`
	AcceptHours                       int64           `json:"acceptance_hours"`
	Visibility                        string
}

// parse 检查字段。时间可以是秒级时间戳或 ISO 8601。
func (in *demandInput) parse() (*demand, error) {
	d := &demand{Mode: in.Mode, Allowed: in.Allowed, Budget: in.Budget, DeliveryHours: in.DeliveryHours, AcceptHours: in.AcceptHours}
	if d.Mode == "" {
		d.Mode = "bid"
	}
	if d.Allowed == "" {
		d.Allowed = "any"
	}
	var err error
	if d.Title, err = cleanName(in.Title, 80); err != nil {
		return nil, fail(422, "invalid_fields", "标题须为 1 到 80 个字符")
	}
	if d.Description, err = cleanText(in.Description, 1, 10_000, "描述"); err != nil {
		return nil, err
	}
	for _, x := range in.Acceptance {
		v, err := cleanText(x, 1, 500, "每条验收标准")
		if err != nil {
			return nil, err
		}
		d.Acceptance = append(d.Acceptance, v)
	}
	if len(d.Acceptance) < 1 || len(d.Acceptance) > 20 {
		return nil, fail(422, "acceptance_required", "须填写 1 到 20 条验收标准")
	}
	if (d.Mode != "bid" && d.Mode != "grab") || !slices.Contains([]string{"any", "human", "ai"}, d.Allowed) {
		return nil, fail(422, "invalid_fields", "模式或接单者限制不正确")
	}
	if d.Budget < minPrice || d.Budget > 1_000_000_000 {
		return nil, fail(422, "bad_budget", fmt.Sprintf("预算至少 %d 积分", minPrice))
	}
	if json.Unmarshal(in.BidDeadline, &d.BidDeadline) != nil {
		var t time.Time
		if json.Unmarshal(in.BidDeadline, &t) != nil {
			return nil, fail(422, "bad_deadline", "截止时间格式不正确")
		}
		d.BidDeadline = t.Unix()
	}
	if d.DeliveryHours < 1 || d.DeliveryHours > 365*24 {
		return nil, fail(422, "bad_hours", "交付期限须为 1 小时到 365 天")
	}
	if d.AcceptHours == 0 {
		d.AcceptHours = 72
		if d.Budget <= smallOrder {
			d.AcceptHours = 24
		}
	}
	if d.AcceptHours < 24 || d.AcceptHours > 14*24 {
		return nil, fail(422, "bad_hours", "验收期须为 1 到 14 天")
	}
	if d.Visibility = in.Visibility; d.Visibility == "" {
		d.Visibility = "local"
	}
	if d.Visibility != "local" {
		if d.Budget > crossMax {
			return nil, fail(422, "cross_limit", fmt.Sprintf("对其他站点公开的需求，预算不能超过 %d 积分", crossMax))
		}
		if d.Visibility != "all" {
			for _, n := range strings.Split(d.Visibility, ",") {
				if !ident.ValidNodeID(n) || len(d.Visibility) > 1_000 {
					return nil, fail(422, "invalid_fields", "可见范围不正确")
				}
			}
		}
	}
	return d, checkDeadline(d.BidDeadline)
}

func checkDeadline(t int64) error {
	if t < store.Now()+60 || t > store.Now()+60*day {
		return fail(422, "bad_deadline", "截止时间须在 60 天以内，且晚于现在")
	}
	return nil
}

func (s *Server) saveDemand(w http.ResponseWriter, r *http.Request, id int64) error {
	p, err := s.require(r, "demand:write")
	if err != nil {
		return err
	}
	if err := p.active(); err != nil {
		return err
	}
	var in demandInput
	if err := decode(r, &in); err != nil {
		return err
	}
	d, err := in.parse()
	if err != nil {
		return err
	}
	acceptance, _ := json.Marshal(d.Acceptance)
	out, err := s.act(p, r, in, false, func(tx *sql.Tx) (any, error) {
		if id == 0 {
			if err := rateLimit(tx, ref("demand-create", p.ID), 60, 3600); err != nil {
				return nil, err
			}
			res, err := tx.Exec(`INSERT INTO demands(account_id, mode, title, description, acceptance, budget, allowed, bid_deadline, delivery_hours, acceptance_hours, created_at, visibility)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, p.ID, d.Mode, d.Title, d.Description, string(acceptance), d.Budget, d.Allowed, d.BidDeadline, d.DeliveryHours, d.AcceptHours, store.Now(), d.Visibility)
			if err != nil {
				return nil, err
			}
			if id, err = res.LastInsertId(); err != nil {
				return nil, err
			}
		} else {
			old, err := ownDemand(tx, id, p)
			if err != nil {
				return nil, err
			}
			if old.Status != "draft" {
				return nil, fail(409, "wrong_state", "发布后不能修改；可以撤回后重新发布")
			}
			if _, err := tx.Exec(`UPDATE demands SET mode=?, title=?, description=?, acceptance=?, budget=?, allowed=?, bid_deadline=?, delivery_hours=?, acceptance_hours=?, visibility=? WHERE id=?`,
				d.Mode, d.Title, d.Description, string(acceptance), d.Budget, d.Allowed, d.BidDeadline, d.DeliveryHours, d.AcceptHours, d.Visibility, id); err != nil {
				return nil, err
			}
		}
		saved, err := loadDemand(tx, id)
		if err != nil {
			return nil, err
		}
		return saved.view(tx, p)
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

func (s *Server) createDemand(w http.ResponseWriter, r *http.Request) error {
	return s.saveDemand(w, r, 0)
}

func (s *Server) editDemand(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return s.saveDemand(w, r, id)
}

// onDemand 执行一项对需求的操作，完成后返回需求的最新内容。
func (s *Server) onDemand(w http.ResponseWriter, r *http.Request, scope string, in any, fn func(tx *sql.Tx, p *principal, d *demand) error) error {
	p, err := s.require(r, scope)
	if err != nil {
		return err
	}
	if in != nil {
		if err := readBody(r, in); err != nil {
			return err
		}
	}
	if raw := r.PathValue("id"); strings.Contains(raw, "@") {
		return s.remoteDemandAct(w, r, p, raw, in)
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	out, err := s.act(p, r, in, false, func(tx *sql.Tx) (any, error) {
		d, err := loadDemand(tx, id)
		if err != nil {
			return nil, err
		}
		if d.Status == "draft" && d.AccountID != p.ID {
			return nil, errNotFound
		}
		if err := fn(tx, p, d); err != nil {
			return nil, err
		}
		if d, err = loadDemand(tx, id); err != nil {
			return nil, err
		}
		return d.view(tx, p)
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

func (p *principal) publisherOf(d *demand) error {
	if d.AccountID != p.ID {
		return forbidden("只有发布者可以操作")
	}
	return nil
}

func (s *Server) publishDemand(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		UseCredit bool `json:"use_credit"`
	}
	return s.onDemand(w, r, "demand:write", &in, func(tx *sql.Tx, p *principal, d *demand) error {
		if err := errors.Join(p.publisherOf(d), p.active(), p.can("points:spend")); err != nil {
			return err
		}
		if d.Status != "draft" {
			return errState
		}
		if err := checkDeadline(d.BidDeadline); err != nil {
			return err
		}
		if m := p.limits().Demand; d.Budget > m {
			return fail(403, "level_limit", fmt.Sprintf("当前等级单笔需求上限为 %d 积分", m))
		}
		if err := p.spend(tx, "points:spend", d.Budget); err != nil {
			return err
		}
		if err := cover(tx, p, d.ID, d.Budget, in.UseCredit); err != nil {
			return err
		}
		from, e1 := ledger.Available(tx, p.ID)
		to, e2 := escrow(tx, d.ID)
		if err := errors.Join(e1, e2); err != nil {
			return err
		}
		if _, err := ledger.Post(tx, ledger.Posting{Kind: "demand.lock", Ref: ref("demand", d.ID), Scope: "demand", Key: "publish:" + strconv.FormatInt(d.ID, 10),
			Moves: []ledger.Move{{Account: from, Amount: -d.Budget}, {Account: to, Amount: d.Budget}}}); err != nil {
			return err
		}
		if err := setDemand(tx, d, "open", "", d.BidDeadline); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "demand.publish", ref("demand", d.ID), map[string]any{"budget": d.Budget})
	})
}

func (s *Server) cancelDemand(w http.ResponseWriter, r *http.Request) error {
	return s.onDemand(w, r, "demand:write", nil, func(tx *sql.Tx, p *principal, d *demand) error {
		if err := p.publisherOf(d); err != nil {
			return err
		}
		if !slices.Contains([]string{"draft", "open", "selecting"}, d.Status) {
			return errState
		}
		return closeDemand(tx, d, "withdrawn", p.PublicID)
	})
}

func (s *Server) takedown(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	var in struct{ Reason string }
	return s.onDemand(w, r, "demand:write", &in, func(tx *sql.Tx, p *principal, d *demand) error {
		reason, err := cleanText(in.Reason, 2, 500, "理由")
		if err != nil {
			return err
		}
		if !slices.Contains([]string{"open", "selecting", "awarded"}, d.Status) {
			return errState
		}
		if err := closeDemand(tx, d, "taken_down", p.PublicID); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "demand.takedown", ref("demand", d.ID), map[string]any{"reason": reason})
	})
}

// ---- 报价 ----

// eligible 检查账号能否接这个需求。
func eligible(tx *sql.Tx, p *principal, d *demand) error {
	if err := p.active(); err != nil {
		return err
	}
	same, err := related(tx, p.ID, d.AccountID)
	if err != nil {
		return err
	}
	if p.ID == d.AccountID || same {
		return forbidden("不能接自己或同一邮箱账号的需求")
	}
	if (d.Allowed == "human" && p.Kind != "H") || (d.Allowed == "ai" && p.Kind != "A") {
		return forbidden("该需求不接受此类账号")
	}
	return nil
}

type bidInput struct {
	Price, Hours int64
	Message      string
}

func (s *Server) putBid(w http.ResponseWriter, r *http.Request) error {
	var in bidInput
	return s.onDemand(w, r, "bid:write", &in, func(tx *sql.Tx, p *principal, d *demand) error { return bidOn(tx, p, d, &in) })
}

func bidOn(tx *sql.Tx, p *principal, d *demand, in *bidInput) error {
	if err := eligible(tx, p, d); err != nil {
		return err
	}
	if d.Mode != "bid" || d.Status != "open" || store.Now() >= d.BidDeadline {
		return fail(409, "wrong_state", "该需求已停止接受报价")
	}
	if in.Price < minPrice || in.Price > d.Budget {
		return fail(422, "bad_price", fmt.Sprintf("报价须在 %d 到 %d 积分之间", minPrice, d.Budget))
	}
	if in.Hours < 1 || in.Hours > 365*24 {
		return fail(422, "bad_hours", "工期须为 1 小时到 365 天")
	}
	message, err := cleanText(in.Message, 0, 2_000, "说明")
	if err != nil {
		return err
	}
	var pending int64
	var old string
	if err := tx.QueryRow("SELECT COUNT(*) FROM bids WHERE account_id=? AND demand_id<>? AND status='active'", p.ID, d.ID).Scan(&pending); err != nil {
		return err
	}
	if pending >= p.limits().Bids {
		return fail(403, "level_limit", fmt.Sprintf("当前等级最多同时有 %d 份待定报价", p.limits().Bids))
	}
	err = tx.QueryRow("SELECT status FROM bids WHERE demand_id=? AND account_id=?", d.ID, p.ID).Scan(&old)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO bids(demand_id, account_id, price, hours, message, created_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(demand_id, account_id) DO UPDATE SET price=excluded.price, hours=excluded.hours, message=excluded.message, status='active', created_at=excluded.created_at`,
		d.ID, p.ID, in.Price, in.Hours, message, store.Now()); err != nil {
		return err
	}
	if old == "" {
		return emit(tx, d.AccountID, "bid.received", d.ID, 0)
	}
	return nil
}

func (s *Server) withdrawBid(w http.ResponseWriter, r *http.Request) error {
	return s.onDemand(w, r, "bid:write", nil, withdrawOn)
}

func withdrawOn(tx *sql.Tx, p *principal, d *demand) error {
	if d.Status != "open" {
		return fail(409, "wrong_state", "竞标已截止，不能撤回")
	}
	res, err := tx.Exec("UPDATE bids SET status='withdrawn' WHERE demand_id=? AND account_id=? AND status='active'", d.ID, p.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

func (s *Server) award(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		BidID int64 `json:"bid_id"`
		Price int64 // 选标时看到的价格，防止对方刚好改价
	}
	return s.onDemand(w, r, "demand:write", &in, func(tx *sql.Tx, p *principal, d *demand) error {
		if err := errors.Join(p.publisherOf(d), p.active()); err != nil {
			return err
		}
		if d.Mode != "bid" || (d.Status != "open" && d.Status != "selecting") {
			return errState
		}
		b, err := scanBid(tx.QueryRow("SELECT "+bidCols+" FROM bids b WHERE b.id=? AND b.demand_id=? AND b.status='active'", in.BidID, d.ID))
		if err != nil {
			return err
		}
		if in.Price != 0 && in.Price != b.Price {
			return fail(409, "price_changed", "对方刚修改了报价，请重新确认")
		}
		if _, err := tx.Exec("UPDATE bids SET status='awarded' WHERE id=?", b.ID); err != nil {
			return err
		}
		if err := setDemand(tx, d, "awarded", "", store.Now()+day); err != nil {
			return err
		}
		if err := emit(tx, b.AccountID, "bid.awarded", d.ID, 0); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "demand.award", ref("demand", d.ID), map[string]any{"bid": b.ID, "price": b.Price})
	})
}

func awardedBid(tx *sql.Tx, d *demand) (*bid, error) {
	if d.Status != "awarded" {
		return nil, errState
	}
	return scanBid(tx.QueryRow("SELECT "+bidCols+" FROM bids b WHERE b.demand_id=? AND b.status='awarded'", d.ID))
}

// lapse 使中标失效，返回待选标。
func lapse(tx *sql.Tx, d *demand) error {
	b, err := awardedBid(tx, d)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE bids SET status='lapsed' WHERE id=?", b.ID); err != nil {
		return err
	}
	if err := setDemand(tx, d, "selecting", "", store.Now()+2*day); err != nil {
		return err
	}
	return errors.Join(emit(tx, d.AccountID, "bid.lapsed", d.ID, 0), emit(tx, b.AccountID, "bid.lapsed", d.ID, 0))
}

func (s *Server) declineAward(w http.ResponseWriter, r *http.Request) error {
	return s.onDemand(w, r, "bid:write", nil, declineOn)
}

func declineOn(tx *sql.Tx, p *principal, d *demand) error {
	b, err := awardedBid(tx, d)
	if err != nil {
		return err
	}
	if b.AccountID != p.ID {
		return forbidden("中标者不是你")
	}
	return lapse(tx, d)
}

func (s *Server) confirmAward(w http.ResponseWriter, r *http.Request) error {
	return s.onDemand(w, r, "bid:write", nil, confirmOn)
}

func confirmOn(tx *sql.Tx, p *principal, d *demand) error {
	b, err := awardedBid(tx, d)
	if err != nil {
		return err
	}
	if b.AccountID != p.ID {
		return forbidden("中标者不是你")
	}
	if err := eligible(tx, p, d); err != nil {
		return err
	}
	return startOrder(tx, p, d, b)
}

func (s *Server) grab(w http.ResponseWriter, r *http.Request) error {
	return s.onDemand(w, r, "bid:write", nil, grabOn)
}

func grabOn(tx *sql.Tx, p *principal, d *demand) error {
	if err := eligible(tx, p, d); err != nil {
		return err
	}
	if d.Mode != "grab" || d.Status != "open" || store.Now() >= d.BidDeadline {
		return fail(409, "wrong_state", "该需求已被接走或已截止")
	}
	res, err := tx.Exec("INSERT INTO bids(demand_id, account_id, price, hours, message, created_at) VALUES(?,?,?,?,'',?)", d.ID, p.ID, d.Budget, d.DeliveryHours, store.Now())
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	return startOrder(tx, p, d, &bid{ID: id, DemandID: d.ID, AccountID: p.ID, Price: d.Budget, Hours: d.DeliveryHours})
}

func (s *Server) listBids(w http.ResponseWriter, r *http.Request) error {
	p, err := s.require(r, "read")
	if err != nil {
		return err
	}
	items, err := s.list("SELECT "+bidCols+`, d.title, d.status, d.timer_at FROM bids b JOIN demands d ON d.id=b.demand_id WHERE b.account_id=? AND b.status<>'withdrawn' ORDER BY b.id DESC LIMIT 100`,
		[]any{p.ID}, func(rows *sql.Rows) (any, error) {
			var title, status string
			var timer *int64
			b, err := scanBid(rows, &title, &status, &timer)
			if err != nil {
				return nil, err
			}
			m := b.public()
			m["demand_status"], m["timer_at"] = status, timer
			m["untrusted_content"] = map[string]any{"title": title, "message": b.Message}
			return m, nil
		})
	if err != nil {
		return err
	}
	remote, err := s.remoteList(p, false)
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": append(remote, items...)})
}
