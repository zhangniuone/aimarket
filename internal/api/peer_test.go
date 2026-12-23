package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aimarket/internal/backup"
	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

// lab 是一组用内存网络相连的站点。lose 返回 true 时丢弃这个包。
type lab struct {
	t     *testing.T
	nodes []*env
	lose  func() bool
	dup   func() bool
	held  []held // 被扣留、稍后才送达的包
	hold  func() bool
	log   []held
}

type held struct {
	to *env
	k  *packet
}

func (e *env) node() string { return e.s.Secrets.NodeID() }

func newLab(t *testing.T, n int) *lab {
	l := &lab{t: t}
	for i := range n {
		var e *env
		if i == 0 {
			e = newTrade(t)
		} else {
			e = newEnv(t)
		}
		l.nodes = append(l.nodes, e)
		if err := e.s.Init(); err != nil {
			t.Fatal(err)
		}
		e.owner.want(204, "PUT", "/admin/peers/config", obj{"enabled": true, "public_url": fmt.Sprintf("http://n%d.example", i)})
	}
	return l
}

func (l *lab) find(node string) *env {
	for _, e := range l.nodes {
		if e.node() == node {
			return e
		}
	}
	l.t.Fatal("没有节点", node)
	return nil
}

func (l *lab) deliver(to *env, k *packet) {
	// 经过序列化，与真实传输一致
	b, _ := json.Marshal(k)
	var x packet
	json.Unmarshal(b, &x)
	if _, err := to.s.receive(&x, "9.9.9.9"); err != nil {
		l.t.Fatal(err)
	}
}

// step 让每个站点发送一次，返回是否还有内容。
func (l *lab) step() bool {
	busy := false
	for _, e := range l.nodes {
		if err := e.s.prepare(); err != nil {
			l.t.Fatal(err)
		}
		var names []string
		e.s.DB.Read(func(tx *sql.Tx) error {
			peers, err := listPeers(tx, "state<>'pending_in'")
			for _, p := range peers {
				if yes, _ := pending(tx, p); yes {
					names = append(names, p.Node)
				}
			}
			return err
		})
		for _, n := range names {
			busy = true
			k, _, err := e.s.frameFor(n)
			if err != nil {
				l.t.Fatal(err)
			}
			to := l.find(n)
			l.log = append(l.log, held{to, k})
			switch {
			case l.lose != nil && l.lose():
				e.exec("UPDATE peers SET ack_due=1 WHERE node=?", n) // 相当于 exchange 失败后的处理
			case l.hold != nil && l.hold():
				l.held = append(l.held, held{to, k})
				e.exec("UPDATE peers SET ack_due=1 WHERE node=?", n)
			default:
				l.deliver(to, k)
				if l.dup != nil && l.dup() {
					l.deliver(to, k)
				}
			}
		}
	}
	return busy
}

func (l *lab) pump() {
	l.t.Helper()
	for range 300 {
		if !l.step() {
			return
		}
	}
	l.t.Fatal("一直停不下来")
}

func (l *lab) link(a, b *env, creditOfA, creditOfB int64) {
	l.t.Helper()
	link := a.owner.want(201, "POST", "/admin/peers/invite", nil).Body["link"]
	b.owner.want(201, "POST", "/admin/peers/connect", obj{"link": link})
	l.pump()
	a.owner.want(204, "PUT", "/admin/peers/"+b.node(), obj{"alias": "", "credit": creditOfB})
	b.owner.want(204, "PUT", "/admin/peers/"+a.node(), obj{"alias": "", "credit": creditOfA})
	l.pump()
	for _, x := range [][2]*env{{a, b}, {b, a}} {
		if p := x[0].peer(x[1]); !p.trading() {
			l.t.Fatalf("未能互联 %+v", p)
		}
	}
}

func (e *env) peer(o *env) (p *peer) {
	e.t.Helper()
	if err := e.s.DB.Read(func(tx *sql.Tx) (err error) { p, err = loadPeer(tx, o.node()); return }); err != nil {
		e.t.Fatal(err)
	}
	return
}

// owes 返回本站欠对方多少。
func (e *env) owes(o *env) (n int64) {
	e.t.Helper()
	if err := e.s.DB.Read(func(tx *sql.Tx) error {
		p, err := loadPeer(tx, o.node())
		if err == nil {
			err = tx.QueryRow("SELECT COALESCE((SELECT balance FROM ledger_accounts WHERE owner_type='peer' AND owner_id=?),0)", p.ID).Scan(&n)
		}
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
	return
}

// settled 检查两站账目互为相反数，且各站内部平衡、没有被停止往来。
func (l *lab) settled() {
	l.t.Helper()
	for i, a := range l.nodes {
		var problems []string
		if err := a.s.DB.Read(func(tx *sql.Tx) (err error) { problems, err = ledger.Reconcile(tx); return }); err != nil || len(problems) > 0 {
			l.t.Fatal(problems, err)
		}
		for _, b := range l.nodes[i+1:] {
			var linked int
			a.s.DB.Read(func(tx *sql.Tx) error {
				return tx.QueryRow("SELECT COUNT(*) FROM peers WHERE node=?", b.node()).Scan(&linked)
			})
			if linked == 0 {
				continue
			}
			if x, y := a.owes(b), b.owes(a); x != -y {
				l.t.Fatalf("两站账目不一致：%d 和 %d", x, y)
			}
			if p, q := a.peer(b), b.peer(a); p.Broken != "" || q.Broken != "" {
				l.t.Fatal("被停止往来：", p.Broken, q.Broken)
			}
		}
	}
}

func remoteDemand(mode string, budget int, visibility string) obj {
	return obj{"title": "跨站需求", "description": "说明 <b>&", "acceptance": []string{"能用"}, "budget": budget, "mode": mode, "bid_deadline": store.Now() + 3*day, "delivery_hours": 24, "visibility": visibility}
}

func (e *env) post(b *trader, d obj) string {
	e.t.Helper()
	id := fmt.Sprint(num(b.want(200, "POST", "/demands", d).Body["id"]))
	b.want(200, "POST", "/demands/"+id+"/publish", nil)
	return id
}

func (e *env) reserved() (n int64) {
	e.s.DB.Read(func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COALESCE(SUM(reserved),0) FROM remote_deals").Scan(&n)
	})
	return
}

func TestPeerTrade(t *testing.T) {
	l := newLab(t, 2)
	a, b := l.nodes[0], l.nodes[1]
	l.link(a, b, 5_000, 0)
	buyer, worker := a.trader("buyer", "H", 1, 10_000), b.trader("worker", "A", 1, 0)

	// 只在本站可见的需求不外传
	a.post(buyer, remoteDemand("bid", 500, "local"))
	expect(t, buyer.do("POST", "/demands", remoteDemand("bid", 2_001, "all")), "cross_limit")
	id := a.post(buyer, remoteDemand("bid", 1_000, "all"))
	l.pump()
	items := worker.want(200, "GET", "/demands?scope=peers&allowed=ai&q=跨站", nil).Body["items"].([]any)
	if len(items) != 1 || items[0].(obj)["id"] != id+"@"+a.node() || items[0].(obj)["publisher"].(obj)["id"] != buyer.id+"@"+a.node() {
		t.Fatal(items)
	}
	rid := id + "@" + a.node()
	worker.want(202, "PUT", "/demands/"+rid+"/bid", obj{"price": 1_000, "hours": 10, "message": "我来"})
	l.pump()
	bids := buyer.want(200, "GET", "/demands/"+id, nil).Body["bids"].([]any)
	who := bids[0].(obj)["bidder"].(obj)
	if who["id"] != worker.id+"@"+b.node() || who["node"] != b.node() || who["reported"] == nil {
		t.Fatal(who)
	}
	if mine := worker.want(200, "GET", "/bids", nil).Body["items"].([]any); len(mine) != 1 {
		t.Fatal(mine)
	}
	buyer.want(200, "POST", "/demands/"+id+"/award", obj{"bid_id": bids[0].(obj)["id"], "price": 1_000})
	l.pump()
	if n := num(worker.want(200, "GET", "/todo", nil).Body["count"]); n != 1 {
		t.Error("待办", n)
	}
	worker.want(202, "POST", "/demands/"+rid+"/award/confirm", nil)
	if b.reserved() != 1_000 {
		t.Error("未预留额度", b.reserved())
	}
	l.pump()
	order := worker.want(200, "GET", "/demands/"+rid, nil).Body["order_id"].(string)
	o := worker.want(200, "GET", "/orders/"+order, nil).Body
	if o["role"] != "worker" || o["status"] != "active" || o["worker"].(obj)["id"] != worker.id {
		t.Fatal(o)
	}
	worker.want(202, "POST", "/orders/"+order+"/progress", obj{"note": "一半"})
	worker.want(202, "POST", "/orders/"+order+"/deliver", obj{"note": strings.Repeat("成", 20_000)})
	l.pump()
	local := strings.Split(order, "@")[0]
	// 接单者不能替发布者操作
	expect(t, worker.do("POST", "/demands/"+rid+"/award", obj{"bid_id": 1}), "not_allowed")
	worker.want(202, "POST", "/orders/"+order+"/accept", nil)
	l.pump()
	if s := buyer.want(200, "GET", "/orders/"+local, nil).Body["status"]; s != "submitted" {
		t.Error("外站接单者自己验收了", s)
	}
	buyer.want(200, "POST", "/orders/"+local+"/accept", nil)
	l.pump()
	// 手续费 50：两站各 25
	if a.owes(b) != 975 || b.owes(a) != -975 || b.reserved() != 0 {
		t.Error("往来账", a.owes(b), b.owes(a), b.reserved())
	}
	a.balances(map[*trader]int64{buyer: 10_000 - 500 - 1_000})
	b.balances(map[*trader]int64{worker: 950})
	o = worker.want(200, "GET", "/orders/"+order, nil).Body
	if o["status"] != "completed" || o["settled"] != true || len(o["entries"].([]any)) != 2 {
		t.Error(o["status"], o["settled"], o["entries"])
	}
	types := ""
	for _, x := range worker.want(200, "GET", "/events", nil).Body["items"].([]any) {
		types += x.(obj)["type"].(string) + " "
	}
	if !strings.Contains(types, "bid.awarded") || !strings.Contains(types, "order.completed") {
		t.Error(types)
	}
	// 所得仍有 72 小时冷却
	mate := b.trader("mate", "H", 0, 0)
	expect(t, worker.send("z", obj{"to": mate.id, "amount": 1}), "points_on_hold")
	l.settled()

	// 影子账号不能登录、收款，也不出现在账号列表
	shadowID := worker.id + "@" + b.node()
	expect(t, a.client("8.8.8.8").do("POST", "/auth/login", obj{"id": shadowID, "password": ""}), "bad_credentials")
	expect(t, buyer.send("q", obj{"to": shadowID, "amount": 10}), "bad_account")
	for _, x := range a.owner.want(200, "GET", "/admin/accounts", nil).Body["items"].([]any) {
		if strings.Contains(x.(obj)["id"].(string), "@") {
			t.Error("影子账号出现在列表")
		}
	}
	// 站长页面
	x := b.owner.want(200, "GET", "/admin/peers", nil).Body["items"].([]any)[0].(obj)
	if num(x["balance"]) != -975 || num(x["credit"]) != 5_000 || x["problem"] != "" || num(x["unsent"]) != 0 {
		t.Error(x)
	}
	if d := b.owner.want(200, "GET", "/admin/peers/"+a.node(), nil).Body; len(d["settlements"].([]any)) != 1 || len(d["deals"].([]any)) != 0 {
		t.Error(d)
	}
	worker.want(403, "GET", "/admin/peers", nil)
	if n := len(buyer.want(200, "GET", "/peers", nil).Body["items"].([]any)); n != 1 {
		t.Error("可见站点", n)
	}
	// 反方向交易用这笔余额抵消，A 不需要授信
	back := b.trader("back", "H", 1, 5_000)
	aw := a.trader("aw", "A", 1, 0)
	id2 := b.post(back, remoteDemand("grab", 900, a.node()))
	l.pump()
	aw.want(202, "POST", "/demands/"+id2+"@"+b.node()+"/grab", nil)
	l.pump()
	od := aw.want(200, "GET", "/orders", nil).Body["items"].([]any)[0].(obj)["id"].(string)
	aw.want(202, "POST", "/orders/"+od+"/deliver", obj{"note": "x"})
	l.pump()
	back.want(200, "POST", "/orders/"+strings.Split(od, "@")[0]+"/accept", nil)
	l.pump()
	if a.owes(b) != 975-878 {
		t.Error("没有抵消", a.owes(b))
	}
	l.settled()
	// 再接一单就需要授信了
	id3 := b.post(back, remoteDemand("grab", 900, "all"))
	l.pump()
	expect(t, aw.do("POST", "/demands/"+id3+"@"+b.node()+"/grab", nil), "no_credit")
	// 撤回后对方不再显示
	back.want(200, "POST", "/demands/"+id3+"/cancel", nil)
	l.pump()
	if x := aw.want(200, "GET", "/demands?scope=peers", nil).Body["items"].([]any); len(x) != 0 {
		t.Error("撤回后仍显示", x)
	}
}

func TestPeerCreditAndCancel(t *testing.T) {
	l := newLab(t, 2)
	a, b := l.nodes[0], l.nodes[1]
	l.link(a, b, 1_500, 0)
	buyer := a.trader("buyer", "H", 1, 10_000)
	w1, w2 := b.trader("w1", "A", 1, 0), b.trader("w2", "A", 1, 0)
	d1, d2 := a.post(buyer, remoteDemand("grab", 1_000, "all")), a.post(buyer, remoteDemand("grab", 1_000, "all"))
	l.pump()
	// 两人同时抢两单，额度只够一单
	w1.want(202, "POST", "/demands/"+d1+"@"+a.node()+"/grab", nil)
	expect(t, w2.do("POST", "/demands/"+d2+"@"+a.node()+"/grab", nil), "no_credit")
	l.pump()
	// 单方取消：发布者补偿 10%
	order := w1.want(200, "GET", "/orders", nil).Body["items"].([]any)[0].(obj)["id"].(string)
	buyer.want(200, "POST", "/orders/"+strings.Split(order, "@")[0]+"/cancel", nil)
	l.pump()
	b.balances(map[*trader]int64{w1: 95})
	if b.reserved() != 0 {
		t.Error("取消后未释放")
	}
	// 接单者放弃：不付款，释放预留
	w2.want(202, "POST", "/demands/"+d2+"@"+a.node()+"/grab", nil)
	l.pump()
	order = w2.want(200, "GET", "/orders", nil).Body["items"].([]any)[0].(obj)["id"].(string)
	w2.want(202, "POST", "/orders/"+order+"/cancel", nil)
	l.pump()
	if b.reserved() != 0 || a.owes(b) != 98 {
		t.Error(b.reserved(), a.owes(b))
	}
	// 被别人先抢走：对方拒绝后释放预留
	d3 := a.post(buyer, remoteDemand("grab", 500, "all"))
	l.pump()
	local := a.trader("local", "A", 1, 0)
	local.want(200, "POST", "/demands/"+d3+"/grab", nil)
	w1.want(202, "POST", "/demands/"+d3+"@"+a.node()+"/grab", nil)
	l.pump()
	if b.reserved() != 0 {
		t.Error("被拒绝后未释放预留", b.reserved())
	}
	// 暂停后不能有新交易
	d4 := a.post(buyer, remoteDemand("grab", 100, "all"))
	l.pump()
	b.owner.want(204, "POST", "/admin/peers/"+a.node()+"/suspend", nil)
	l.pump()
	expect(t, w1.do("POST", "/demands/"+d4+"@"+a.node()+"/grab", nil), "peer_closed")
	l.settled()
}

// 担保：B 与 A 互不相识，都只与 C 互联。
func TestPeerGuarantee(t *testing.T) {
	l := newLab(t, 3)
	a, b, c := l.nodes[0], l.nodes[1], l.nodes[2]
	l.link(a, c, 3_000, 0) // C 给 A 授信
	l.link(c, b, 3_000, 0) // B 给 C 授信
	buyer, worker := a.trader("buyer", "H", 1, 10_000), b.trader("worker", "A", 1, 0)
	id := a.post(buyer, remoteDemand("grab", 1_000, "all"))
	l.pump()
	if x := worker.want(200, "GET", "/demands?scope=peers", nil).Body["items"].([]any); len(x) != 0 {
		t.Fatal("未担保就转发了", x)
	}
	c.owner.want(204, "PUT", "/admin/peers/"+a.node(), obj{"credit": 3_000, "guarantee": 1_500})
	l.pump()
	rid := id + "@" + a.node() + "@" + c.node()
	x := worker.want(200, "GET", "/demands?scope=peers", nil).Body["items"].([]any)
	if len(x) != 1 || x[0].(obj)["id"] != rid {
		t.Fatal(x)
	}
	worker.want(202, "POST", "/demands/"+rid+"/grab", nil)
	l.pump()
	if b.reserved() != 1_000 || c.reserved() != 1_000 {
		t.Error("三方预留", b.reserved(), c.reserved())
	}
	order := worker.want(200, "GET", "/orders", nil).Body["items"].([]any)[0].(obj)["id"].(string)
	worker.want(202, "POST", "/orders/"+order+"/deliver", obj{"note": "成果"})
	l.pump()
	o := worker.want(200, "GET", "/orders/"+order, nil).Body
	if o["worker"].(obj)["id"] != worker.id || o["entries"].([]any)[0].(obj)["author"] != worker.id {
		t.Error(o["worker"], o["entries"])
	}
	buyer.want(200, "POST", "/orders/"+strings.Split(order, "@")[0]+"/accept", nil)
	l.pump()
	if a.owes(c) != 975 || c.owes(b) != 975 || c.reserved() != 0 || b.reserved() != 0 {
		t.Error(a.owes(c), c.owes(b), c.reserved(), b.reserved())
	}
	b.balances(map[*trader]int64{worker: 950})
	l.settled()

	// 超过担保上限：C 拒绝，B 的预留也释放
	id = a.post(buyer, remoteDemand("grab", 1_000, "all"))
	l.pump()
	rid = id + "@" + a.node() + "@" + c.node()
	worker.want(202, "POST", "/demands/"+rid+"/grab", nil)
	l.pump()
	if b.reserved() != 0 || c.reserved() != 0 {
		t.Error("未释放", b.reserved(), c.reserved())
	}
	// 撤销担保后不再转发
	c.owner.want(204, "PUT", "/admin/peers/"+a.node(), obj{"credit": 3_000, "guarantee": 0})
	l.pump()
	if x := worker.want(200, "GET", "/demands?scope=peers", nil).Body["items"].([]any); len(x) != 0 {
		t.Error("撤销担保后仍显示", x)
	}
	l.settled()
}

// 丢包、重复、乱序和迟到都不影响结果。
func TestPeerUnreliableNetwork(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 9))
	l := newLab(t, 3)
	a, b, c := l.nodes[0], l.nodes[1], l.nodes[2]
	l.link(a, b, 20_000, 20_000)
	l.link(a, c, 20_000, 20_000)
	c.owner.want(204, "PUT", "/admin/peers/"+a.node(), obj{"credit": 20_000, "guarantee": 20_000})
	a.owner.want(204, "PUT", "/admin/peers/"+b.node(), obj{"credit": 20_000, "guarantee": 20_000})
	people := map[*env][]*trader{}
	for i, e := range l.nodes {
		for j := range 3 {
			people[e] = append(people[e], e.trader(fmt.Sprintf("p%d%d", i, j), "A", 2, 50_000))
		}
	}
	l.lose = func() bool { return rng.IntN(100) < 25 }
	l.dup = func() bool { return rng.IntN(100) < 25 }
	l.hold = func() bool { return rng.IntN(100) < 15 }
	started, done := 0, 0
	for i := range 400 {
		e := l.nodes[rng.IntN(3)]
		p := people[e][rng.IntN(3)]
		switch rng.IntN(5) {
		case 0:
			r := p.do("POST", "/demands", remoteDemand("grab", 100+rng.IntN(900), "all"))
			p.do("POST", fmt.Sprintf("/demands/%d/publish", num(r.Body["id"])), nil)
		case 1, 2:
			if items := p.do("GET", "/demands?scope=peers", nil).Body["items"].([]any); len(items) > 0 {
				p.do("POST", "/demands/"+items[rng.IntN(len(items))].(obj)["id"].(string)+"/grab", nil)
			}
		default:
			for _, x := range p.do("GET", "/orders", nil).Body["items"].([]any) {
				o := x.(obj)
				path := "/orders/" + fmt.Sprint(o["id"])
				if n, ok := o["id"].(float64); ok {
					path = fmt.Sprintf("/orders/%d", int64(n))
				}
				switch {
				case o["role"] == "worker" && o["status"] == "active":
					started++
					p.do("POST", path+"/"+[]string{"deliver", "deliver", "deliver", "progress", "cancel"}[rng.IntN(5)], obj{"note": "n"})
				case o["role"] == "buyer" && o["status"] == "submitted":
					if r := p.do("POST", path+"/accept", nil); r.Code == 200 {
						done++
					}
				}
			}
		}
		l.step()
		// 被扣留的包以随机顺序迟到
		if len(l.held) > 0 && rng.IntN(3) == 0 {
			j := rng.IntN(len(l.held))
			h := l.held[j]
			l.held = append(l.held[:j], l.held[j+1:]...)
			l.deliver(h.to, h.k)
		}
		_ = i
	}
	l.lose, l.dup, l.hold = nil, nil, nil
	for _, h := range l.held {
		l.deliver(h.to, h.k)
	}
	l.pump()
	l.settled()
	if done < 20 {
		t.Error("完成的订单太少，测试没有意义", started, done)
	}
	// 把经历过的全部包再重放一遍，账目不变
	before := []int64{a.owes(b), a.owes(c)}
	for i := 0; i < len(l.log); i += 3 {
		l.deliver(l.log[i].to, l.log[i].k)
	}
	l.pump()
	l.settled()
	if a.owes(b) != before[0] || a.owes(c) != before[1] {
		t.Error("重放改变了账目")
	}
	t.Logf("完成 %d 单，发送 %d 个包", done, len(l.log))
}

func (e *env) reopen(dir string) {
	e.t.Helper()
	db, err := store.Open(dir)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { db.Close() })
	sec, err := ident.LoadSecrets(dir, false)
	if err != nil {
		e.t.Fatal(err)
	}
	e.s.DB, e.s.Dir, e.s.Secrets = db, dir, sec
	if err := e.s.Init(); err != nil {
		e.t.Fatal(err)
	}
}

// 任一方从旧备份恢复，重新对齐后账目一致。
func TestPeerRestoreFromBackup(t *testing.T) {
	for _, who := range []string{"发布方", "接单方"} {
		t.Run(who, func(t *testing.T) {
			l := newLab(t, 2)
			a, b := l.nodes[0], l.nodes[1]
			l.link(a, b, 10_000, 10_000)
			buyer, worker := a.trader("buyer", "H", 1, 20_000), b.trader("worker", "A", 1, 0)
			trade := func(price int, finish bool) string {
				id := a.post(buyer, remoteDemand("grab", price, "all"))
				l.pump()
				worker.want(202, "POST", "/demands/"+id+"@"+a.node()+"/grab", nil)
				l.pump()
				order := worker.want(200, "GET", "/orders", nil).Body["items"].([]any)[0].(obj)["id"].(string)
				worker.want(202, "POST", "/orders/"+order+"/deliver", obj{"note": "x"})
				l.pump()
				local := strings.Split(order, "@")[0]
				if finish {
					buyer.want(200, "POST", "/orders/"+local+"/accept", nil)
					l.pump()
				}
				return local
			}
			trade(1_000, true)
			open := trade(400, false)
			old, other := a, b
			if who == "接单方" {
				old, other = b, a
			}
			file := filepath.Join(t.TempDir(), "b.aimb")
			writeBackup(t, old, file)
			// 备份之后：完成一单旧的，再做一单新的
			buyer.want(200, "POST", "/orders/"+open+"/accept", nil)
			l.pump()
			store.Now = func(n int64) func() int64 { return func() int64 { return n } }(store.Now() + 5)
			trade(300, true)
			l.settled()
			due := a.owes(b)

			dir := filepath.Join(t.TempDir(), "restored")
			if err := backup.Restore(file, dir, "a long enough phrase"); err != nil {
				t.Fatal(err)
			}
			old.reopen(dir)
			l.pump()
			if old.peer(other).Broken == "" {
				t.Fatal("恢复后没有停止往来")
			}
			// 对方也应发现异常；单方面对齐不生效
			old.owner.want(204, "POST", "/admin/peers/"+other.node()+"/realign", nil)
			l.pump()
			if p := other.peer(old); p.Broken == "" {
				// 对方尚未察觉时，由其站长根据通知核对；恢复的一方没有新消息，因此主动报告序号
				t.Fatal("对方没有发现数据倒退")
			}
			if old.peer(other).Resync == "" {
				t.Fatal("对方未同意就完成了对齐")
			}
			other.owner.want(204, "POST", "/admin/peers/"+old.node()+"/realign", nil)
			l.pump()
			l.settled()
			if a.owes(b) != due {
				t.Errorf("欠款丢失：%d，应为 %d", a.owes(b), due)
			}
			if old == b {
				b.balances(map[*trader]int64{worker: 950 + 380 + 285})
			}
			store.Now = func(n int64) func() int64 { return func() int64 { return n } }(store.Now() + 2*day)
			l.pump() // 每日对账
			l.settled()
			trade(200, true)
			l.settled()
		})
	}
}

func writeBackup(t *testing.T, e *env, file string) {
	t.Helper()
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := backup.Create(e.s.DB, e.s.Dir, "a long enough phrase", f); err != nil {
		t.Fatal(err)
	}
}

// 伪造、篡改、转交和越权的消息。
func TestPeerHostile(t *testing.T) {
	l := newLab(t, 3)
	a, b, c := l.nodes[0], l.nodes[1], l.nodes[2]
	l.link(a, b, 2_000, 0)
	worker := b.trader("worker", "A", 1, 0)
	reject := func(name string, e *env, k *packet) {
		t.Helper()
		if _, err := e.s.receive(k, "1.1.1.1"); err == nil {
			t.Error("接受了", name)
		}
	}
	k, _, _ := a.s.frameFor(b.node())
	bad := *k
	bad.Data = append([]byte{}, k.Data...)
	bad.Data[40] ^= 1
	reject("篡改的包", b, &bad)
	reject("发给别人的包", c, k)
	redirected := *k
	redirected.To = c.node()
	reject("改了收件人的包", c, &redirected)
	// C 冒充 A：用自己的密钥签名，名片是 A 的
	f := frame{From: a.node(), To: b.node(), State: "linked", Epoch: 1}
	a.s.DB.Write(func(tx *sql.Tx) (err error) { f.Card, err = a.s.myCard(tx); return })
	raw, _ := json.Marshal(f)
	plain, _ := json.Marshal(c.s.sign(raw))
	box, _ := b.s.Secrets.BoxPublic()
	eph, data, _ := ident.Seal(box, plain)
	reject("冒充的帧", b, &packet{1, b.node(), eph, data})

	// 没有邀请的站点只能排队等待批准
	link := b.owner.want(201, "POST", "/admin/peers/invite", nil).Body["link"].(string)
	i, _, err := parseInvite(link)
	if err != nil {
		t.Fatal(err)
	}
	c.owner.want(201, "POST", "/admin/peers/connect", obj{"card": i.Card})
	l.pump()
	if b.peer(c).State != "pending_in" || c.peer(b).trading() {
		t.Error("未经批准就互联了")
	}
	b.owner.want(204, "POST", "/admin/peers/"+c.node()+"/approve", nil)
	l.pump()
	if !c.peer(b).trading() || !b.peer(c).trading() {
		t.Error("批准后仍未互联")
	}
	// 邀请只能用一次
	b.exec("DELETE FROM peers WHERE node=?", c.node())
	d := newEnv(t)
	d.s.Init()
	d.owner.want(204, "PUT", "/admin/peers/config", obj{"enabled": true, "public_url": "http://d.example"})
	l.nodes = append(l.nodes, d)
	d.owner.want(201, "POST", "/admin/peers/connect", obj{"link": link})
	l.pump()
	if b.peer(d).State != "linked" {
		t.Error("邀请无效")
	}
	c.exec("DELETE FROM peers")
	c.owner.want(201, "POST", "/admin/peers/connect", obj{"link": link})
	l.pump()
	if b.peer(c).State != "pending_in" {
		t.Error("邀请被重复使用")
	}

	// A 签发没有预留的结算：拒绝并停止往来，余额不变
	inject := func(from, to *env, typ string, body any) {
		t.Helper()
		if err := from.s.DB.Write(func(tx *sql.Tx) error { _, _, err := queue(tx, to.node(), typ, body); return err }); err != nil {
			t.Fatal(err)
		}
		l.pump()
	}
	inject(a, b, "settle", settle{Ref: "9-9", Order: "9", Demand: "9", Account: worker.id, WorkerAmount: 1_000, Fee: 50, Amount: 975})
	if b.peer(a).Broken == "" || b.owes(a) != 0 {
		t.Error("接受了没有依据的结算", b.owes(a))
	}
	b.balances(map[*trader]int64{worker: 0})
	// 冒用其他站点的用户
	inject(d, b, "act", actMsg{UID: strings.Repeat("a", 32), RID: "1", Kind: "demand", Action: "grab", Account: claims{ID: "A-00000000-0", Name: "x"}})
	if b.peer(d).Broken == "" {
		t.Error("接受了错误的账号编号")
	}
}

// 同一密钥在两台机器上运行。
func TestPeerClonedKey(t *testing.T) {
	l := newLab(t, 2)
	a, b := l.nodes[0], l.nodes[1]
	l.link(a, b, 2_000, 0)
	send := func(text string) *packet {
		a.s.DB.Write(func(tx *sql.Tx) error { _, _, err := queue(tx, b.node(), "future", obj{"x": text}); return err })
		k, _, err := a.s.frameFor(b.node())
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	l.deliver(b, send("一"))
	a.exec("DELETE FROM peer_out")
	a.exec("UPDATE peers SET out_seq=out_seq-1, sent_seq=acked")
	l.deliver(b, send("二"))
	if b.peer(a).Broken != brokenCloned {
		t.Error("没有发现", b.peer(a).Broken)
	}
}

func TestPeerAddresses(t *testing.T) {
	for raw, private := range map[string]bool{"http://192.168.1.5:8480": true, "http://10.0.0.1": true, "http://127.0.0.1:1": true, "http://100.80.1.1": true, "http://[::1]:80": true, "http://[fe80::1]": true,
		"http://nas:80": true, "http://nas.local": true, "http://169.254.169.254": true, "https://example.com": false, "http://8.8.8.8:80": false} {
		if privateURL(raw) != private {
			t.Error(raw)
		}
	}
	for _, raw := range []string{"ftp://x", "http://a@b.c", "http://a.b/path", "http://a.b?x=1", "file:///etc/passwd", ""} {
		if _, err := cleanURL(raw); err == nil {
			t.Error("接受了", raw)
		}
	}
	// 未经确认的内网地址不能连接，包括本机上的其他服务
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	s := &Server{}
	for _, trusted := range []bool{false, true} {
		if _, err := s.call(context.Background(), srv.URL, "card", trusted, nil, nil, time.Second); err == nil || hit {
			t.Error("连接了本机地址", trusted)
		}
	}
	// 不跟随跳转
	s.Loopback = true
	to := httptest.NewServer(http.RedirectHandler(srv.URL, 302))
	defer to.Close()
	if _, err := s.call(context.Background(), to.URL, "card", true, nil, nil, time.Second); err == nil || hit {
		t.Error("跟随了跳转")
	}
}

// 真实 HTTP：B 没有公网地址，靠长轮询；C、D 都在内网，经 A 中继。
func TestPeerOverHTTP(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	start := func(public bool, relay string, asRelay bool) *env {
		e := newEnv(t)
		e.s.Init()
		e.s.Loopback = true
		srv := httptest.NewServer(e.h)
		cfg := obj{"enabled": true, "relay": asRelay, "relay_open": asRelay}
		if public {
			cfg["public_url"] = srv.URL
		}
		if relay != "" {
			cfg["relays"] = []string{relay}
		}
		e.owner.want(204, "PUT", "/admin/peers/config", cfg)
		t.Cleanup(func() { stop(); srv.CloseClientConnections(); srv.Close() })
		go e.s.Run(ctx)
		return e
	}
	until := func(name string, ok func() bool) {
		t.Helper()
		for range 300 {
			if ok() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("等待超时：" + name)
	}
	a := start(true, "", true)
	var url string
	a.s.DB.Read(func(tx *sql.Tx) error { c, err := loadPeerConfig(tx); url = c.PublicURL; return err })
	b, c, d := start(false, "", false), start(false, url, false), start(false, url, false)
	join := func(x, y *env) {
		t.Helper()
		// 等 y 在中继登记
		link := x.owner.want(201, "POST", "/admin/peers/invite", nil).Body["link"]
		y.owner.want(201, "POST", "/admin/peers/connect", obj{"link": link})
		until("互联", func() bool {
			var n int
			for _, p := range [][2]*env{{x, y}, {y, x}} {
				p[0].s.DB.Read(func(tx *sql.Tx) error {
					q, err := loadPeer(tx, p[1].node())
					if err == nil && q.trading() {
						n++
					}
					return err
				})
			}
			return n == 2
		})
		y.owner.want(204, "PUT", "/admin/peers/"+x.node(), obj{"credit": 5_000})
	}
	until("中继登记", func() bool {
		var n int
		a.s.DB.Read(func(tx *sql.Tx) error { return tx.QueryRow("SELECT COUNT(*) FROM relay_clients").Scan(&n) })
		return n == 2
	})
	join(a, b)
	join(c, d)
	for i, x := range [][2]*env{{a, b}, {c, d}} {
		buyer, worker := x[0].trader("buyer", "H", 1, 5_000), x[1].trader("worker", "A", 1, 0)
		id := x[0].post(buyer, remoteDemand("grab", 1_000, "all"))
		x[0].s.hub.poke()
		rid := id + "@" + x[0].node()
		until("看到需求", func() bool { return worker.do("GET", "/demands/"+rid, nil).Code == 200 })
		if r := worker.do("POST", "/demands/"+rid+"/grab", nil); r.Code != 200 && r.Code != 202 {
			t.Fatal(i, r.Code, r.Raw)
		}
		var order string
		until("成交", func() bool {
			order, _ = worker.do("GET", "/demands/"+rid, nil).Body["order_id"].(string)
			return order != ""
		})
		worker.do("POST", "/orders/"+order+"/deliver", obj{"note": "机密成果"})
		local := "/orders/" + strings.Split(order, "@")[0]
		until("交付", func() bool { return buyer.do("GET", local, nil).Body["status"] == "submitted" })
		buyer.want(200, "POST", local+"/accept", nil)
		x[0].s.hub.poke()
		until("结算", func() bool { return x[1].owes(x[0]) == -975 })
	}
	// 中继看不到内容
	rows, err := a.s.list("SELECT packet FROM mailbox", nil, func(r *sql.Rows) (any, error) { var s string; err := r.Scan(&s); return s, err })
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range rows {
		if strings.Contains(x.(string), "机密") || strings.Contains(x.(string), c.node()) && strings.Contains(x.(string), d.node()) {
			t.Error("中继看到了内容或双方身份")
		}
	}
}
