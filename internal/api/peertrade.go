package api

import (
	"bytes"
	"crypto/ed25519"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

// 跨站交易。需求和订单始终由发布者所在站点管理；接单者的站点保存副本、转发操作，
// 成交前预留额度，收到签名的结算凭证后给接单者记账。
//
// 担保：站点 C 把 A 的需求转给 B，编号写作“12@A”。对 B 来说交易对象就是 C，
// 对 A 来说接单者就是 C 的用户，C 对两边分别负责。只转一层。

func accountNode(tx *sql.Tx, id int64) (node string, err error) {
	err = tx.QueryRow("SELECT node FROM accounts WHERE id=?", id).Scan(&node)
	return
}

func peerOffline(tx *sql.Tx, accountID int64) (bool, error) {
	node, err := accountNode(tx, accountID)
	if err != nil || node == "" {
		return false, err
	}
	p, err := loadPeer(tx, node)
	if err != nil {
		return false, err
	}
	gap := store.Now() - p.LastSeen
	return gap > offlineFrom && gap < 7*day, nil
}

// extendOrders 在恢复联系后，顺延对方用户的交付时限。
func extendOrders(tx *sql.Tx, node string, gap int64) error {
	_, err := tx.Exec("UPDATE orders SET due_at=due_at+?1, overdue_at=overdue_at+?1, timer_at=timer_at+?1 WHERE status IN ('active','waiting_input') AND worker_id IN (SELECT id FROM accounts WHERE node=?2)", gap, node)
	return err
}

// ---- 消息内容 ----

type claims struct { // 用户所在站点对其资料的说明，仅供参考
	ID        string   `json:"id"`
	Name      string   `json:"display_name"`
	Level     int      `json:"level"`
	Completed int64    `json:"completed"`
	Failed    int64    `json:"failed"`
	Rating    *float64 `json:"rating"`
	Ratings   int64    `json:"rating_count"`
}

type demandMsg struct {
	RID    string          `json:"rid"`
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data,omitempty"`
}

type actMsg struct {
	UID     string          `json:"uid"`
	RID     string          `json:"rid"`
	Kind    string          `json:"kind"` // demand / order
	Action  string          `json:"action"`
	Account claims          `json:"account"`
	Input   json.RawMessage `json:"input,omitempty"`
}

type dealMsg struct {
	UID     string         `json:"uid,omitempty"` // 非空时为操作结果
	Code    string         `json:"code,omitempty"`
	Message string         `json:"message,omitempty"`
	Event   string         `json:"event,omitempty"`
	Account string         `json:"account"`
	RID     string         `json:"rid"`
	Demand  map[string]any `json:"demand,omitempty"`
	Order   map[string]any `json:"order,omitempty"`
}

type settle struct {
	Ref          string `json:"ref"`
	Order        string `json:"order"`
	Demand       string `json:"demand"`
	Account      string `json:"account"`
	WorkerAmount int64  `json:"worker_amount"` // 应付给接单者，含手续费
	Fee          int64  `json:"fee"`
	Amount       int64  `json:"amount"` // 本站因此欠对方的积分
	Status       string `json:"status"`
	Outcome      string `json:"outcome"`
}

type balanceMsg struct {
	Sum   int64 `json:"sum"` // 到这条消息为止，本站签发给对方的结算合计
	Count int64 `json:"count"`
}

func (s *Server) apply(tx *sql.Tx, p *peer, m *message, x signed) error {
	read := func(v any) error {
		d := json.NewDecoder(bytes.NewReader(m.Body))
		d.UseNumber()
		if d.Decode(v) != nil {
			return errProtocol("内容格式不正确")
		}
		return nil
	}
	switch m.Type {
	case "demand":
		var v demandMsg
		if err := read(&v); err != nil {
			return err
		}
		return applyDemand(tx, p, &v)
	case "act":
		var v actMsg
		if err := read(&v); err != nil {
			return err
		}
		return s.applyAct(tx, p, &v)
	case "result", "deal":
		var v dealMsg
		if err := read(&v); err != nil {
			return err
		}
		return applyDeal(tx, p, &v, m.Type == "result")
	case "settle":
		var v settle
		if err := read(&v); err != nil {
			return err
		}
		return applySettle(tx, p, &v, m, x)
	case "recover":
		var v signed
		if err := read(&v); err != nil {
			return err
		}
		return s.applyRecover(tx, p, v)
	case "balance":
		var v, have balanceMsg
		if err := read(&v); err != nil {
			return err
		}
		if err := tx.QueryRow("SELECT COALESCE(SUM(amount),0), COUNT(*) FROM peer_settles WHERE node=? AND dir='in'", p.Node).Scan(&have.Sum, &have.Count); err != nil {
			return err
		}
		if v != have {
			return breakPeer(tx, p.Node, brokenBalance)
		}
		return nil
	}
	return nil // 不认识的消息来自更新的版本，忽略
}

// ---- 编号转换 ----

// localID 把对方视角的编号换成本站视角：本站的去掉后缀，其余加上对方编号。
func localID(id any, self, node string) string {
	v := fmt.Sprint(id)
	if rest, ok := strings.CutSuffix(v, "@"+self); ok {
		return rest
	}
	return v + "@" + node
}

func rename(m map[string]any, key, self, node string) {
	if v := m[key]; v != nil {
		m[key] = localID(v, self, node)
	}
}

func object(v any) map[string]any { m, _ := v.(map[string]any); return m }

func localDemand(m map[string]any, self, node string) {
	rename(m, "id", self, node)
	rename(m, "order_id", self, node)
	rename(object(m["publisher"]), "id", "", node)
	rename(object(m["my_bid"]), "demand_id", self, node)
	delete(m, "bids")
	m["mine"] = false
}

func localOrder(m map[string]any, self, node string) {
	for _, k := range []string{"id", "demand_id"} {
		rename(m, k, self, node)
	}
	rename(object(m["buyer"]), "id", "", node)
	rename(object(m["worker"]), "id", self, node)
	for _, k := range []string{"entries", "reviews"} {
		list, _ := m[k].([]any)
		for _, x := range list {
			rename(object(x), "author", self, node)
		}
	}
	m["can_rule"] = false
}

// ---- 需求互通 ----

func (d *demand) visibleTo(node string) bool {
	return d.Status != "draft" && (d.Visibility == "all" || slices.Contains(strings.Split(d.Visibility, ","), node))
}

// announce 把需求的最新内容发给可见的站点。
func announce(tx *sql.Tx, id int64) error {
	d, err := loadDemand(tx, id)
	if err != nil {
		return err
	}
	peers, err := listPeers(tx, "state='linked' AND their_state='linked' AND broken=''")
	if err != nil {
		return err
	}
	for _, p := range peers {
		if !d.visibleTo(p.Node) {
			continue
		}
		v := demandMsg{RID: strconv.FormatInt(d.ID, 10), Status: d.Status}
		if d.Status == "open" {
			m, err := d.summary(tx)
			if err != nil {
				return err
			}
			if d.Visibility != "all" { // 不透露还发给了谁
				m["visibility"] = "selected"
			}
			if v.Data, err = json.Marshal(m); err != nil {
				return err
			}
		}
		if _, _, err := queue(tx, p.Node, "demand", v); err != nil {
			return err
		}
	}
	return nil
}

// announceAll 在有站点恢复往来时，重新通知全部公开需求。
func announceAll(tx *sql.Tx) error {
	if _, err := tx.Exec("INSERT INTO peer_dirty(demand_id) SELECT id FROM demands WHERE visibility<>'local' AND status='open' ON CONFLICT DO NOTHING"); err != nil {
		return err
	}
	return forwardAll(tx, "")
}

// forward 把有担保的站点的需求转给其他站点。
func forward(tx *sql.Tx, from *peer, rid, status, data string) error {
	if strings.Contains(rid, "@") {
		return nil
	}
	v := demandMsg{RID: nodeRef(rid, from.Node), Status: status}
	if status == "open" {
		var m map[string]any
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			return err
		}
		if m["visibility"] != "all" {
			return nil
		}
		v.Data = json.RawMessage(data)
	}
	peers, err := listPeers(tx, "state='linked' AND their_state='linked' AND broken='' AND node<>?", from.Node)
	if err != nil {
		return err
	}
	for _, p := range peers {
		if _, _, err := queue(tx, p.Node, "demand", v); err != nil {
			return err
		}
	}
	return nil
}

// forwardAll 转发全部有担保站点（或指定站点）的需求；不再担保时改为通知撤下。
func forwardAll(tx *sql.Tx, only string) error {
	peers, err := listPeers(tx, "(?1='' AND guarantee>0 OR node=?1) AND state='linked'", only)
	if err != nil {
		return err
	}
	for _, p := range peers {
		rows, err := tx.Query("SELECT rid, status, data FROM remote_demands WHERE node=? AND status='open'", p.Node)
		if err != nil {
			return err
		}
		var list [][3]string
		for rows.Next() {
			var x [3]string
			if err := rows.Scan(&x[0], &x[1], &x[2]); err != nil {
				rows.Close()
				return err
			}
			if p.Guarantee == 0 {
				x[1] = "closed"
			}
			list = append(list, x)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, x := range list {
			if err := forward(tx, p, x[0], x[1], x[2]); err != nil {
				return err
			}
		}
	}
	return nil
}

func validRID(rid string) bool {
	id, node, forwarded := strings.Cut(rid, "@")
	n, err := strconv.ParseInt(id, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == id && (!forwarded || ident.ValidNodeID(node))
}

func applyDemand(tx *sql.Tx, p *peer, v *demandMsg) error {
	if !validRID(v.RID) {
		return errProtocol("需求编号不正确")
	}
	if !p.trading() && v.Status == "open" {
		return nil
	}
	if v.Status != "open" {
		res, err := tx.Exec("UPDATE remote_demands SET status=?, updated_at=? WHERE node=? AND rid=? AND status<>'hidden'", "closed", store.Now(), p.Node, v.RID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 && p.Guarantee > 0 {
			return forward(tx, p, v.RID, "closed", "")
		}
		return nil
	}
	// 外站内容按本站规则重新检查，只保留认识的字段
	var in struct {
		demandInput
		BidCount  int64          `json:"bid_count"`
		CreatedAt int64          `json:"created_at"`
		Publisher map[string]any `json:"publisher"`
		Content   struct {
			Title, Description string
			Acceptance         []string
		} `json:"untrusted_content"`
	}
	if json.Unmarshal(v.Data, &in) != nil {
		return errProtocol("需求内容不正确")
	}
	visible := in.Visibility
	in.Title, in.Description, in.Acceptance, in.Visibility = in.Content.Title, in.Content.Description, in.Content.Acceptance, "all"
	d, err := in.parse()
	var bad *Error
	if errors.As(err, &bad) {
		return nil // 例如刚好截止；不影响其他业务
	} else if err != nil {
		return err
	}
	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM remote_demands WHERE node=? AND status='open' AND rid<>?", p.Node, v.RID).Scan(&count); err != nil {
		return err
	}
	if count >= 2_000 {
		return nil
	}
	self, err := store.Setting(tx, "node_id", "")
	if err != nil {
		return err
	}
	if visible != "all" {
		visible = "selected"
	}
	who := map[string]any{}
	for _, k := range []string{"id", "kind", "display_name", "level", "completed", "failed", "posted_completed", "rating", "rating_count"} {
		switch in.Publisher[k].(type) {
		case string, float64, nil:
			who[k] = in.Publisher[k]
		}
	}
	m := map[string]any{"id": v.RID, "publisher": who, "mode": d.Mode, "budget": d.Budget, "allowed": d.Allowed, "bid_deadline": d.BidDeadline, "delivery_hours": d.DeliveryHours,
		"acceptance_hours": d.AcceptHours, "status": "open", "close_reason": "", "timer_at": d.BidDeadline, "created_at": in.CreatedAt, "bid_count": in.BidCount, "visibility": visible,
		"untrusted_content": map[string]any{"title": d.Title, "description": d.Description, "acceptance": d.Acceptance}}
	localDemand(m, self, p.Node)
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO remote_demands(node, rid, status, data, updated_at) VALUES(?,?,'open',?,?)
		ON CONFLICT(node, rid) DO UPDATE SET data=excluded.data, updated_at=excluded.updated_at, status=CASE WHEN status='hidden' THEN status ELSE 'open' END`, p.Node, v.RID, string(data), store.Now()); err != nil {
		return err
	}
	if p.Guarantee > 0 {
		return forward(tx, p, v.RID, "open", string(data))
	}
	return nil
}

// ---- 需求所在站点 ----

// shadow 取得外站用户在本站的影子账号。影子账号没有密码，不能登录、收款或转让。
func shadow(tx *sql.Tx, p *peer, c *claims) (*principal, error) {
	base, home, forwarded := strings.Cut(c.ID, "@")
	if ident.NormalizeAccountID(base) != base || base == "" || forwarded && !ident.ValidNodeID(home) {
		return nil, errProtocol("账号编号不正确")
	}
	name, err := cleanName(c.Name, 40)
	if err != nil {
		name = base
	}
	id := c.ID + "@" + p.Node
	a, err := findAccount(tx, id)
	if err != nil {
		return nil, err
	}
	if a == nil {
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM accounts WHERE node=?", p.Node).Scan(&count); err != nil {
			return nil, err
		}
		if count >= 5_000 {
			return nil, fail(429, "too_many_accounts", "该站点在此交易的用户过多")
		}
		address := "node:" + id // 不是邮箱，因此不能用来登录
		if _, err := tx.Exec("INSERT INTO emails(address, canonical, created_at) VALUES(?,?,?)", address, address, store.Now()); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`INSERT INTO accounts(public_id, email_id, email_verified, kind, display_name, password_hash, node, created_at)
			SELECT ?, id, 0, ?, ?, '', ?, ? FROM emails WHERE address=?`, id, base[:1], name, p.Node, store.Now(), address); err != nil {
			return nil, err
		}
		if a, err = findAccount(tx, id); err != nil {
			return nil, err
		}
	}
	raw, _ := json.Marshal(c)
	if _, err := tx.Exec("INSERT INTO shadow_claims(account_id, data) VALUES(?,?) ON CONFLICT(account_id) DO UPDATE SET data=excluded.data", a.ID, string(raw)); err != nil {
		return nil, err
	}
	_, err = tx.Exec("UPDATE accounts SET display_name=? WHERE id=?", name, a.ID)
	return &principal{account: a}, err
}

func (s *Server) applyAct(tx *sql.Tx, p *peer, v *actMsg) error {
	if len(v.UID) != 32 || !validRID(v.RID) || len(v.Input) > 200<<10 {
		return errProtocol("操作内容不正确")
	}
	who, err := shadow(tx, p, &v.Account)
	out := dealMsg{UID: v.UID, Account: v.Account.ID, RID: v.RID}
	refuse := func(err error) error {
		e := &Error{}
		if !errors.As(err, &e) {
			e = translate(err)
		}
		out.Code, out.Message = e.Code, e.Message
		_, _, err = queue(tx, p.Node, "result", out)
		return err
	}
	var business *Error
	if errors.As(err, &business) {
		return refuse(err)
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec("SAVEPOINT act"); err != nil {
		return err
	}
	rid, home, forwarded := splitRef(v.RID)
	var demandID int64
	if forwarded {
		var g *peer
		if g, err = loadPeer(tx, home); err == nil && (g.Guarantee == 0 && v.Kind == "demand" || home == p.Node) {
			err = errNotFound
		}
		if err == nil {
			_, err = remoteAct(tx, who, g, rid, v.Kind, v.Action, v.Input, p.Node, v.UID)
		}
	} else {
		demandID, err = s.localAct(tx, p, who, v)
	}
	if err != nil {
		if errors.As(err, new(errProtocol)) {
			return err
		}
		if _, e := tx.Exec("ROLLBACK TO act; RELEASE act"); e != nil {
			return errors.Join(err, e)
		}
		if demandID > 0 && !forwarded { // 附上最新情况，避免对方一直显示旧内容
			if out.Demand, out.Order, err = dealViews(tx, who, demandID, err); err != nil {
				return refuse(err)
			}
		}
		return refuse(err)
	}
	if _, err := tx.Exec("RELEASE act"); err != nil || forwarded { // 转发的等对方答复后再回
		return err
	}
	if out.Demand, out.Order, err = dealViews(tx, who, demandID, nil); err != nil {
		return err
	}
	_, _, err = queue(tx, p.Node, "result", out)
	return err
}

// localAct 执行外站用户的操作。同一操作重复到达时只执行一次。
func (s *Server) localAct(tx *sql.Tx, p *peer, who *principal, v *actMsg) (demandID int64, err error) {
	id, _ := strconv.ParseInt(v.RID, 10, 64)
	if v.Kind == "order" {
		o, err := loadOrder(tx, id)
		if err != nil {
			return 0, err
		}
		if o.WorkerID != who.ID {
			return 0, errNotFound
		}
		demandID = o.DemandID
	} else {
		d, err := loadDemand(tx, id)
		if err != nil {
			return 0, err
		}
		var bids int
		if err := tx.QueryRow("SELECT COUNT(*) FROM bids WHERE demand_id=? AND account_id=?", id, who.ID).Scan(&bids); err != nil {
			return 0, err
		}
		if bids == 0 && !d.visibleTo(p.Node) {
			return 0, errNotFound
		}
		demandID = id
	}
	res, err := tx.Exec("INSERT INTO idempotency(account_id, key, request_hash, response, created_at) VALUES(?,?,'','',?) ON CONFLICT DO NOTHING", who.ID, "act:"+v.UID, store.Now())
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	if v.Kind == "order" {
		a, ok := orderTable[v.Action]
		if !ok || a.who != "worker" && a.who != "both" {
			return demandID, forbidden("不支持的操作")
		}
		in := &orderInput{}
		if len(v.Input) > 0 && json.Unmarshal(v.Input, in) != nil {
			return demandID, fail(422, "invalid_fields", "提交的内容格式不正确")
		}
		_, err = runOrder(tx, who, id, a, in)
		return demandID, err
	}
	if !p.trading() && v.Action != "decline" && v.Action != "withdraw" {
		return demandID, fail(409, "peer_closed", "两站之间已停止新交易")
	}
	d, err := loadDemand(tx, id)
	if err != nil {
		return demandID, err
	}
	switch v.Action {
	case "bid":
		in := &bidInput{}
		if json.Unmarshal(v.Input, in) != nil {
			return demandID, fail(422, "invalid_fields", "提交的内容格式不正确")
		}
		err = bidOn(tx, who, d, in)
	case "withdraw":
		err = withdrawOn(tx, who, d)
	case "confirm":
		err = confirmOn(tx, who, d)
	case "decline":
		err = declineOn(tx, who, d)
	case "grab":
		err = grabOn(tx, who, d)
	default:
		err = forbidden("不支持的操作")
	}
	return demandID, err
}

// dealViews 返回接单者能看到的需求和订单。keep 原样返回，方便在出错时调用。
func dealViews(tx *sql.Tx, who *principal, demandID int64, keep error) (demand, order map[string]any, err error) {
	d, err := loadDemand(tx, demandID)
	if err != nil {
		return nil, nil, err
	}
	if demand, err = d.view(tx, who); err != nil {
		return nil, nil, err
	}
	o, err := scanOrder(tx.QueryRow("SELECT "+orderCols+" FROM orders o WHERE o.demand_id=? AND o.worker_id=?", demandID, who.ID))
	if errors.Is(err, errNotFound) {
		return demand, nil, keep
	} else if err != nil {
		return nil, nil, err
	}
	if order, err = o.view(tx, who); err != nil {
		return nil, nil, err
	}
	// 只带最近的往来记录，对方会与已有的合并
	entries := order["entries"].([]any)
	size, from := 0, len(entries)
	for from > 0 {
		b, _ := json.Marshal(entries[from-1])
		if size += len(b); size > 100<<10 && from < len(entries) {
			break
		}
		from--
	}
	order["entries"] = entries[from:]
	return demand, order, keep
}

// issueSettle 签发结算凭证，与本站记账在同一事务内。
func issueSettle(tx *sql.Tx, node string, o *order, v settle) error {
	var id string
	if err := tx.QueryRow("SELECT public_id FROM accounts WHERE id=?", o.WorkerID).Scan(&id); err != nil {
		return err
	}
	v.Account = strings.TrimSuffix(id, "@"+node)
	// 带上开始时间：从旧备份恢复后订单编号可能重复使用
	v.Ref = fmt.Sprintf("%d-%d", o.ID, o.StartedAt)
	return sendSettle(tx, node, &v)
}

func sendSettle(tx *sql.Tx, node string, v *settle) error {
	raw, p, err := queue(tx, node, "settle", v)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO peer_settles(node, dir, ref, amount, epoch, seq, raw, sig, created_at) VALUES(?,'out',?,?,?,?,?,'',?)", node, v.Ref, v.Amount, p.Epoch, p.OutSeq, raw, store.Now())
	return err
}

// ---- 接单者所在站点 ----

func dealAccount(tx *sql.Tx, id string) (*account, error) {
	a, err := findAccount(tx, id)
	if err == nil && a == nil {
		return nil, errProtocol("账号不存在")
	}
	return a, err
}

// reserve 检查并预留额度：对方已欠 + 已预留 + 本单 ≤ 授信。
func reserve(tx *sql.Tx, p *peer, dealID, amount int64, forwarded bool) error {
	balance, err := p.balance(tx)
	if err != nil {
		return err
	}
	var others int64
	if err := tx.QueryRow("SELECT COALESCE(SUM(reserved),0) FROM remote_deals WHERE node=? AND id<>?", p.Node, dealID).Scan(&others); err != nil {
		return err
	}
	need := others + amount - balance
	if need > p.Credit || forwarded && need > p.Guarantee {
		return fail(409, "no_credit", "对方站点在本站的可用额度不足，暂时不能接这个需求；可以请站长调整")
	}
	_, err = tx.Exec("UPDATE remote_deals SET reserved=? WHERE id=?", amount, dealID)
	return err
}

type remoteDeal struct {
	ID, AccountID, Reserved, Settled int64
	Node, RID, Demand, Order         string
	OrderRID                         *string
}

const dealCols = "id, account_id, reserved, settled, node, rid, demand_data, order_data, order_rid"

func scanDeal(r scanner) (*remoteDeal, error) {
	d := &remoteDeal{}
	err := r.Scan(&d.ID, &d.AccountID, &d.Reserved, &d.Settled, &d.Node, &d.RID, &d.Demand, &d.Order, &d.OrderRID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return d, err
}

func loadDeal(tx *sql.Tx, node, rid string, account int64) (*remoteDeal, error) {
	return scanDeal(tx.QueryRow("SELECT "+dealCols+" FROM remote_deals WHERE node=? AND rid=? AND account_id=?", node, rid, account))
}

// remoteAct 登记并发出一项对外站的操作，返回操作编号。
func remoteAct(tx *sql.Tx, who *principal, p *peer, rid, kind, action string, input json.RawMessage, originNode, originUID string) (string, error) {
	if !p.linkedOnce() {
		return "", errNotFound
	}
	var old string
	if originUID != "" { // 担保转发的操作重复到达
		err := tx.QueryRow("SELECT uid FROM remote_acts WHERE origin_node=? AND origin_uid=?", originNode, originUID).Scan(&old)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return old, err
		}
	}
	var pending int
	if err := tx.QueryRow("SELECT COUNT(*) FROM remote_acts WHERE account_id=? AND status='pending'", who.ID).Scan(&pending); err != nil {
		return "", err
	}
	if pending >= 20 {
		return "", tooMany(600)
	}
	fresh := kind == "demand" && slices.Contains([]string{"bid", "grab", "confirm"}, action)
	if fresh {
		if err := who.active(); err != nil {
			return "", err
		}
		if !p.trading() {
			return "", fail(409, "peer_closed", "两站之间已停止新交易")
		}
	}
	demandRID := rid
	if kind == "demand" {
		var status, data string
		err := tx.QueryRow("SELECT status, data FROM remote_demands WHERE node=? AND rid=?", p.Node, rid).Scan(&status, &data)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if fresh && action != "confirm" && status != "open" {
			return "", fail(409, "wrong_state", "该需求已停止接受报价")
		}
		if fresh {
			if _, err := tx.Exec(`INSERT INTO remote_deals(node, rid, account_id, updated_at) VALUES(?1,?2,?3,?4) ON CONFLICT(node, rid, account_id) DO UPDATE SET updated_at=?4,
				demand_data=CASE WHEN settled=1 THEN '' ELSE demand_data END, order_data=CASE WHEN settled=1 THEN '' ELSE order_data END, order_rid=CASE WHEN settled=1 THEN NULL ELSE order_rid END, settled=0`,
				p.Node, rid, who.ID, store.Now()); err != nil {
				return "", err
			}
		}
		d, err := loadDeal(tx, p.Node, rid, who.ID)
		if err != nil {
			return "", err
		}
		if action == "confirm" || action == "grab" {
			var v struct {
				Budget int64
				MyBid  *struct {
					Price  int64
					Status string
				} `json:"my_bid"`
			}
			if action == "confirm" {
				data = d.Demand
			}
			if json.Unmarshal([]byte(data), &v) != nil || action == "confirm" && (v.MyBid == nil || v.MyBid.Status != "awarded") {
				return "", errState
			}
			price := v.Budget
			if action == "confirm" {
				price = v.MyBid.Price
			}
			if price < 1 || price > crossMax {
				return "", errState
			}
			if err := reserve(tx, p, d.ID, price, originNode != ""); err != nil {
				return "", err
			}
		}
	} else {
		d, err := scanDeal(tx.QueryRow("SELECT "+dealCols+" FROM remote_deals WHERE node=? AND order_rid=? AND account_id=?", p.Node, rid, who.ID))
		if err != nil {
			return "", err
		}
		demandRID = d.RID
	}
	c := claims{ID: who.PublicID, Name: who.Name, Level: who.Level}
	prof, err := profile(tx, who.ID)
	if err != nil {
		return "", err
	}
	c.Completed, c.Failed, c.Rating, c.Ratings = prof["completed"].(int64), prof["failed"].(int64), prof["rating"].(*float64), prof["rating_count"].(int64)
	m := actMsg{UID: ident.RandomHex(16), RID: rid, Kind: kind, Action: action, Account: c, Input: input}
	if _, err := tx.Exec("INSERT INTO remote_acts(node, rid, account_id, uid, message, origin_node, origin_uid, created_at) VALUES(?,?,?,?,?,?,?,?)", p.Node, demandRID, who.ID, m.UID, action, originNode, originUID, store.Now()); err != nil {
		return "", err
	}
	_, _, err = queue(tx, p.Node, "act", m)
	return m.UID, err
}

func isTrue(v any) bool { b, _ := v.(bool); return b }

// applyDeal 更新本站保存的副本。操作结果和事件通知内容相同。
func applyDeal(tx *sql.Tx, p *peer, v *dealMsg, result bool) error {
	if !validRID(v.RID) {
		return errProtocol("编号不正确")
	}
	a, err := dealAccount(tx, v.Account)
	if err != nil {
		return err
	}
	self, err := store.Setting(tx, "node_id", "")
	if err != nil {
		return err
	}
	if v.Demand != nil {
		localDemand(v.Demand, self, p.Node)
	}
	if v.Order != nil {
		localOrder(v.Order, self, p.Node)
	}
	rid, action, originNode, originUID := v.RID, "", "", ""
	if result {
		var status string
		err := tx.QueryRow("SELECT rid, message, origin_node, origin_uid, status FROM remote_acts WHERE uid=? AND node=? AND account_id=?", v.UID, p.Node, a.ID).Scan(&rid, &action, &originNode, &originUID, &status)
		if errors.Is(err, sql.ErrNoRows) || err == nil && status != "pending" {
			return nil
		} else if err != nil {
			return err
		}
		status = "ok"
		if v.Code != "" {
			status = "failed"
		}
		if _, err := tx.Exec("UPDATE remote_acts SET status=?, code=?, detail=? WHERE uid=?", status, limitText(v.Code, 60), limitText(v.Message, 300), v.UID); err != nil {
			return err
		}
	}
	d, err := loadDeal(tx, p.Node, rid, a.ID)
	if errors.Is(err, errNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	orderRID := d.OrderRID
	demand, order := v.Demand, v.Order
	if demand == nil && d.Demand != "" {
		json.Unmarshal([]byte(d.Demand), &demand)
	}
	if order != nil {
		full, _, ok := splitRef(fmt.Sprint(order["id"]))
		if !ok || !validRID(full) {
			return errProtocol("订单编号不正确")
		}
		orderRID = &full
		mergeEntries(order, d.Order)
	} else if d.Order != "" {
		json.Unmarshal([]byte(d.Order), &order)
	}
	turn := order != nil && isTrue(order["your_turn"]) || order == nil && demand != nil && demand["status"] == "awarded" && object(demand["my_bid"])["status"] == "awarded"
	text := func(m map[string]any) string {
		if m == nil {
			return ""
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	if _, err := tx.Exec("UPDATE remote_deals SET demand_data=?, order_data=?, order_rid=?, turn=?, updated_at=? WHERE id=?", text(demand), text(order), orderRID, turn, store.Now(), d.ID); err != nil {
		return err
	}
	if result && v.Code != "" && (action == "confirm" || action == "grab") && orderRID == nil {
		if _, err := tx.Exec("UPDATE remote_deals SET reserved=0 WHERE id=?", d.ID); err != nil {
			return err
		}
	}
	home, err := accountNode(tx, a.ID)
	if err != nil {
		return err
	}
	if home != "" { // 本站是担保方，转给接单者的站点
		out := dealMsg{UID: originUID, Code: v.Code, Message: v.Message, Event: v.Event, Account: strings.TrimSuffix(a.PublicID, "@"+home), RID: nodeRef(rid, p.Node), Demand: v.Demand, Order: v.Order}
		typ := "deal"
		if result {
			typ = "result"
		}
		_, _, err = queue(tx, home, typ, out)
		return err
	}
	if v.Event != "" && !result {
		var ref any
		if orderRID != nil {
			ref = nodeRef(*orderRID, p.Node)
		}
		_, err = tx.Exec("INSERT INTO events(account_id, type, demand_ref, order_ref, created_at) VALUES(?,?,?,?,?)", a.ID, limitText(v.Event, 60), nodeRef(rid, p.Node), ref, store.Now())
	}
	return err
}

func limitText(s string, n int) string {
	r := []rune(s)
	return string(r[:min(len(r), n)])
}

// mergeEntries 把已保存的较早记录补回去。
func mergeEntries(order map[string]any, old string) {
	var prev map[string]any
	if json.Unmarshal([]byte(old), &prev) != nil {
		return
	}
	now, _ := order["entries"].([]any)
	before, _ := prev["entries"].([]any)
	if len(now) == 0 {
		order["entries"] = before
		return
	}
	first, _ := strconv.ParseInt(fmt.Sprint(object(now[0])["id"]), 10, 64)
	var keep []any
	for _, x := range before {
		n, ok := object(x)["id"].(float64)
		if ok && int64(n) < first {
			keep = append(keep, x)
		}
	}
	order["entries"] = append(keep, now...)
}

// applySettle 按对方签名的凭证记账。凭证编号保证只生效一次。
func applySettle(tx *sql.Tx, p *peer, v *settle, m *message, x signed) error {
	var old int64
	err := tx.QueryRow("SELECT amount FROM peer_settles WHERE node=? AND dir='in' AND ref=?", p.Node, v.Ref).Scan(&old)
	if err == nil {
		if old != v.Amount {
			return errProtocol("同一结算凭证的金额前后不同")
		}
		return nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if v.Ref == "" || len(v.Ref) > 100 || !validRID(v.Demand) || v.WorkerAmount < 0 || v.WorkerAmount > crossMax || v.Fee != v.WorkerAmount*feePercent/100 || v.Amount < v.WorkerAmount-v.Fee || v.Amount > v.WorkerAmount {
		return errProtocol("结算金额不正确")
	}
	a, err := dealAccount(tx, v.Account)
	if err != nil {
		return err
	}
	d, err := loadDeal(tx, p.Node, v.Demand, a.ID)
	if err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	if d == nil || v.Amount > d.Reserved {
		// 从备份恢复后可能缺少预留记录，此时仍受授信额度约束
		balance, err := p.balance(tx)
		if err != nil {
			return err
		}
		if p.Epoch == 1 || v.Amount-balance > p.Credit {
			return errProtocol("结算金额超过预留的额度")
		}
	}
	if _, err := tx.Exec("INSERT INTO peer_settles(node, dir, ref, amount, epoch, seq, raw, sig, created_at) VALUES(?,'in',?,?,?,?,?,?,?)", p.Node, v.Ref, v.Amount, m.Epoch, m.Seq, string(x.Raw), hex.EncodeToString(x.Sig), store.Now()); err != nil {
		return err
	}
	if d != nil {
		if _, err := tx.Exec("UPDATE remote_deals SET reserved=0, settled=1, updated_at=? WHERE id=?", store.Now(), d.ID); err != nil {
			return err
		}
	}
	owed, err := peerAccount(tx, p)
	if err != nil {
		return err
	}
	home, err := accountNode(tx, a.ID)
	if err != nil {
		return err
	}
	posting := ledger.Posting{Kind: "peer.settle", Ref: v.Order + "@" + p.Node, Scope: "peer:" + p.Node, Key: "in:" + v.Ref}
	if home != "" { // 担保方：对方欠本站，本站欠接单者的站点
		next, err := loadPeer(tx, home)
		if err != nil {
			return err
		}
		to, err := peerAccount(tx, next)
		if err != nil {
			return err
		}
		if v.Amount > 0 {
			posting.Moves = []ledger.Move{{Account: owed, Amount: -v.Amount}, {Account: to, Amount: v.Amount}}
			if _, err := ledger.Post(tx, posting); err != nil {
				return err
			}
		}
		out := *v
		out.Ref, out.Order, out.Demand, out.Account = nodeRef(v.Ref, p.Node), nodeRef(v.Order, p.Node), nodeRef(v.Demand, p.Node), strings.TrimSuffix(a.PublicID, "@"+home)
		return sendSettle(tx, home, &out)
	}
	if v.Amount == 0 {
		return nil
	}
	net := v.WorkerAmount - v.Fee
	worker, e1 := ledger.Available(tx, a.ID)
	pool, e2 := ledger.Pool(tx)
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	posting.Moves = []ledger.Move{{Account: owed, Amount: -v.Amount}, {Account: worker, Amount: net}, {Account: pool, Amount: v.Amount - net}}
	if _, err := ledger.Post(tx, posting); err != nil {
		return err
	}
	return errors.Join(ledger.Hold(tx, a.ID, net, "order"), collectDebt(tx, a.ID), store.Audit(tx, "node:"+p.Node, "peer.settle", a.PublicID, map[string]any{"ref": v.Ref, "amount": v.Amount}))
}

// applyRecover 处理对方交还的、由本站签发但因恢复旧备份而丢失的凭证。
func (s *Server) applyRecover(tx *sql.Tx, p *peer, x signed) error {
	var m message
	var v settle
	if !x.verify(s.Secrets.SignKey().Public().(ed25519.PublicKey)) || json.Unmarshal(x.Raw, &m) != nil || m.From != s.Secrets.NodeID() || m.To != p.Node || m.Type != "settle" || json.Unmarshal(m.Body, &v) != nil {
		return errProtocol("交还的凭证不是本站签发的")
	}
	var have int
	if err := tx.QueryRow("SELECT COUNT(*) FROM peer_settles WHERE node=? AND dir='out' AND ref=?", p.Node, v.Ref).Scan(&have); err != nil || have > 0 {
		return err
	}
	if id, err := strconv.ParseInt(v.Order, 10, 64); err == nil {
		o, err := loadOrder(tx, id)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		if err == nil && o.open() && v.Ref == fmt.Sprintf("%d-%d", o.ID, o.StartedAt) {
			return finish(tx, o, v.Status, v.Outcome, v.WorkerAmount, false, "node:"+p.Node)
		}
	}
	// 订单本身也已丢失：承认这笔欠款，差额计入发行账户
	from, e1 := ledger.Issuance(tx)
	to, e2 := peerAccount(tx, p)
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	if v.Amount > 0 {
		if _, err := ledger.Post(tx, ledger.Posting{Kind: "peer.recover", Ref: v.Order + "@" + p.Node, Scope: "peer:" + p.Node, Key: "recover:" + v.Ref, Moves: []ledger.Move{{Account: from, Amount: -v.Amount}, {Account: to, Amount: v.Amount}}}); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("INSERT INTO peer_settles(node, dir, ref, amount, epoch, seq, raw, sig, created_at) VALUES(?,'out',?,?,?,?,?,'',?)", p.Node, v.Ref, v.Amount, m.Epoch, m.Seq, string(x.Raw), store.Now()); err != nil {
		return err
	}
	return store.Audit(tx, "node:"+p.Node, "peer.recover", v.Order, map[string]any{"ref": v.Ref, "amount": v.Amount})
}

// ---- 定时整理 ----

// prepare 把本站的变化转成待发消息。
func (s *Server) prepare() error {
	return s.DB.Write(func(tx *sql.Tx) error {
		cursor, err := store.Setting(tx, "peer_events", "0")
		if err != nil {
			return err
		}
		after, _ := strconv.ParseInt(cursor, 10, 64)
		rows, err := tx.Query("SELECT e.id, e.type, COALESCE(e.demand_id,0), a.id, a.node FROM events e JOIN accounts a ON a.id=e.account_id WHERE e.id>? AND a.node<>'' ORDER BY e.id LIMIT 200", after)
		if err != nil {
			return err
		}
		type item struct {
			id, demand, account int64
			typ, node           string
		}
		var items []item
		for rows.Next() {
			var x item
			if err := rows.Scan(&x.id, &x.typ, &x.demand, &x.account, &x.node); err != nil {
				rows.Close()
				return err
			}
			items = append(items, x)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, x := range items {
			after = x.id
			if x.demand == 0 {
				continue
			}
			a, err := scanAccount(tx.QueryRow("SELECT "+accountCols+accountFrom+"WHERE a.id=?", x.account))
			if err != nil {
				return err
			}
			demand, order, err := dealViews(tx, &principal{account: a}, x.demand, nil)
			if err != nil {
				return err
			}
			if _, _, err := queue(tx, x.node, "deal", dealMsg{Event: x.typ, Account: strings.TrimSuffix(a.PublicID, "@"+x.node), RID: strconv.FormatInt(x.demand, 10), Demand: demand, Order: order}); err != nil {
				return err
			}
		}
		if len(items) > 0 {
			if err := store.SetSetting(tx, "peer_events", strconv.FormatInt(after, 10)); err != nil {
				return err
			}
		}
		dirty, err := intList(tx, "SELECT demand_id FROM peer_dirty LIMIT 200")
		if err != nil {
			return err
		}
		for _, id := range dirty {
			if err := announce(tx, id); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM peer_dirty WHERE demand_id=?", id); err != nil {
				return err
			}
		}
		// 每日对账
		peers, err := listPeers(tx, "state<>'pending_in' AND broken='' AND resync='' AND balance_at<?", store.Now()-day)
		if err != nil {
			return err
		}
		for _, p := range peers {
			var b balanceMsg
			if err := tx.QueryRow("SELECT COALESCE(SUM(amount),0), COUNT(*) FROM peer_settles WHERE node=? AND dir='out'", p.Node).Scan(&b.Sum, &b.Count); err != nil {
				return err
			}
			if !p.flowing() {
				continue
			}
			if _, _, err := queue(tx, p.Node, "balance", b); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE peers SET balance_at=? WHERE id=?", store.Now(), p.ID); err != nil {
				return err
			}
		}
		_, err = tx.Exec("UPDATE remote_demands SET status='closed' WHERE status='open' AND json_extract(data,'$.bid_deadline')<?", store.Now())
		return err
	})
}

func intList(tx *sql.Tx, q string, args ...any) ([]int64, error) {
	rows, err := tx.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ---- 本站用户的接口 ----

func remoteRef(raw string) (rid, node string, err error) {
	rid, node, ok := splitRef(raw)
	if !ok || !ident.ValidNodeID(node) || !validRID(rid) {
		return "", "", errNotFound
	}
	return
}

func (s *Server) remoteDemandAct(w http.ResponseWriter, r *http.Request, p *principal, raw string, in any) error {
	rid, node, err := remoteRef(raw)
	if err != nil {
		return err
	}
	part := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	action := map[string]string{"PUT bid": "bid", "DELETE bid": "withdraw", "POST confirm": "confirm", "POST decline": "decline", "POST grab": "grab"}[r.Method+" "+part]
	if part == "takedown" { // 只在本站隐藏
		if err := s.DB.Write(func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE remote_demands SET status='hidden' WHERE node=? AND rid=?", node, rid)
			return errors.Join(err, store.Audit(tx, p.PublicID, "demand.hide", raw, nil))
		}); err != nil {
			return err
		}
		return reply(w, 204, nil)
	}
	if action == "" {
		return forbidden("只有发布者可以操作")
	}
	if b, ok := in.(*bidInput); ok && (b.Price < minPrice || b.Price > crossMax) {
		return fail(422, "bad_price", fmt.Sprintf("跨站报价须在 %d 到 %d 积分之间", minPrice, crossMax))
	}
	return s.relayAct(w, r, p, rid, node, "demand", action, in)
}

func (s *Server) remoteOrderAct(w http.ResponseWriter, r *http.Request, p *principal, raw, action string, in *orderInput) error {
	rid, node, err := remoteRef(raw)
	if err != nil {
		return err
	}
	return s.relayAct(w, r, p, rid, node, "order", action, in)
}

// relayAct 发出操作并短暂等待对方答复；超时则返回 202，结果随后以事件通知。
func (s *Server) relayAct(w http.ResponseWriter, r *http.Request, p *principal, rid, node, kind, action string, in any) error {
	var input json.RawMessage
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		input = b
	}
	out, err := s.act(p, r, in, false, func(tx *sql.Tx) (any, error) {
		peer, err := loadPeer(tx, node)
		if err != nil {
			return nil, err
		}
		uid, err := remoteAct(tx, p, peer, rid, kind, action, input, "", "")
		return map[string]string{"uid": uid}, err
	})
	if err != nil {
		return err
	}
	b, _ := json.Marshal(out)
	var v struct{ UID string }
	json.Unmarshal(b, &v)
	s.hub.poke()
	var status, code, detail string
	for i := 0; ; i++ {
		if err := s.DB.Read(func(tx *sql.Tx) error {
			return tx.QueryRow("SELECT status, code, detail FROM remote_acts WHERE uid=?", v.UID).Scan(&status, &code, &detail)
		}); err != nil {
			return err
		}
		if status != "pending" || i >= s.waitSteps() {
			break
		}
		select {
		case <-r.Context().Done():
			return r.Context().Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	switch status {
	case "failed":
		return fail(409, code, detail)
	case "pending":
		return reply(w, 202, map[string]any{"pending": true, "id": nodeRef(rid, node), "message": "已发送给对方站点，正在等待答复"})
	}
	return s.viewRemote(w, p, nodeRef(rid, node), kind == "order")
}

func (s *Server) waitSteps() int {
	if s.hub.idle() { // 测试中没有后台发送
		return 0
	}
	return 50
}

func (p *peer) brief() map[string]any {
	name := p.Alias
	if name == "" {
		name = p.Name
	}
	return map[string]any{"node": p.Node, "name": name, "last_seen": p.LastSeen, "offline": store.Now()-p.LastSeen > offlineFrom, "open": p.trading()}
}

func (s *Server) viewRemote(w http.ResponseWriter, p *principal, raw string, order bool) error {
	rid, node, err := remoteRef(raw)
	if err != nil {
		return err
	}
	var out map[string]any
	err = s.DB.Read(func(tx *sql.Tx) error {
		peer, err := loadPeer(tx, node)
		if err != nil {
			return err
		}
		var d *remoteDeal
		data := ""
		if order {
			if d, err = scanDeal(tx.QueryRow("SELECT "+dealCols+" FROM remote_deals WHERE node=? AND order_rid=? AND account_id=?", node, rid, p.ID)); err != nil {
				return err
			}
			data = d.Order
		} else {
			if d, err = loadDeal(tx, node, rid, p.ID); err != nil && !errors.Is(err, errNotFound) {
				return err
			}
			if d != nil {
				data = d.Demand
			}
			if data == "" {
				var status string
				err := tx.QueryRow("SELECT data, status FROM remote_demands WHERE node=? AND rid=? AND status<>'hidden'", node, rid).Scan(&data, &status)
				if errors.Is(err, sql.ErrNoRows) {
					return errNotFound
				} else if err != nil {
					return err
				}
				if err := json.Unmarshal([]byte(data), &out); err != nil {
					return err
				}
				out["status"], out["my_bid"], out["order_id"] = status, nil, nil
			}
		}
		if out == nil {
			if err := json.Unmarshal([]byte(data), &out); err != nil {
				return err
			}
		}
		out["peer"] = peer.brief()
		var pending int
		if err := tx.QueryRow("SELECT COUNT(*) FROM remote_acts WHERE account_id=? AND node=? AND status='pending'", p.ID, node).Scan(&pending); err != nil {
			return err
		}
		out["pending"] = pending > 0
		if order {
			out["settled"] = d.Settled == 1
		}
		return nil
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

func (s *Server) listRemoteDemands(w http.ResponseWriter, p *principal, q url.Values, before, limit int64) error {
	where, args := "r.id<? AND r.status='open' AND p.state='linked' AND p.their_state='linked' AND p.broken=''", []any{before}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		where += " AND (instr(lower(json_extract(r.data,'$.untrusted_content.title')), lower(?))>0 OR instr(lower(json_extract(r.data,'$.untrusted_content.description')), lower(?))>0)"
		args = append(args, v, v)
	}
	if v := q.Get("mode"); v != "" {
		where += " AND json_extract(r.data,'$.mode')=?"
		args = append(args, v)
	}
	if v := q.Get("allowed"); v != "" {
		where += " AND json_extract(r.data,'$.allowed') IN ('any', ?)"
		args = append(args, v)
	}
	var next any
	var last int64
	items, err := s.list("SELECT r.id, r.data, r.node FROM remote_demands r JOIN peers p ON p.node=r.node WHERE "+where+" ORDER BY r.id DESC LIMIT ?", append(args, limit), func(rows *sql.Rows) (any, error) {
		var data, node string
		var m map[string]any
		if err := rows.Scan(&last, &data, &node); err != nil {
			return nil, err
		}
		return m, errors.Join(json.Unmarshal([]byte(data), &m))
	})
	if err != nil {
		return err
	}
	if int64(len(items)) == limit && limit > 0 {
		next = last
	}
	return reply(w, 200, map[string]any{"items": items, "next_before": next})
}

// remoteList 返回自己在外站的报价或订单。
func (s *Server) remoteList(p *principal, orders bool) ([]any, error) {
	q := "SELECT demand_data FROM remote_deals WHERE account_id=? AND demand_data<>'' ORDER BY id DESC LIMIT 100"
	if orders {
		q = "SELECT order_data FROM remote_deals WHERE account_id=? AND order_data<>'' ORDER BY id DESC LIMIT 100"
	}
	items, err := s.list(q, []any{p.ID}, func(rows *sql.Rows) (any, error) {
		var data string
		var m map[string]any
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &m); err != nil || orders {
			delete(m, "entries")
			return m, err
		}
		b := object(m["my_bid"])
		if b == nil {
			return nil, nil
		}
		b["demand_status"], b["timer_at"] = m["status"], m["timer_at"]
		b["untrusted_content"] = map[string]any{"title": object(m["untrusted_content"])["title"], "message": object(b["untrusted_content"])["message"]}
		return b, nil
	})
	return slices.DeleteFunc(items, func(x any) bool { m, ok := x.(map[string]any); return !ok || m == nil }), err
}
