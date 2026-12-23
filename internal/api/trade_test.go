package api

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

// skip 让时间前进，并保持心跳，模拟程序一直在运行。
func (e *env) skip(seconds int64) {
	e.t.Helper()
	old := store.Now
	t := old() + seconds
	store.Now = func() int64 { return t }
	e.exec("INSERT INTO settings VALUES('heartbeat',?) ON CONFLICT(name) DO UPDATE SET value=excluded.value", fmt.Sprint(t))
	e.sweep()
}

func (e *env) sweep() {
	e.t.Helper()
	if err := Sweep(e.s.DB); err != nil {
		e.t.Fatal(err)
	}
}

type trader struct {
	*client
	id string
	n  int64
}

var traderHash = ident.HashPassword(pw)

// trader 直接建立账号和会话，跳过注册流程以加快测试。
func (e *env) trader(name, kind string, level int, points int64) *trader {
	e.t.Helper()
	tr := &trader{client: e.client("10.0.1.1")}
	err := e.s.DB.Write(func(tx *sql.Tx) error {
		a, err := insertAccount(tx, newAccount{Email: name + "@example.com", Name: name, Kind: kind, Role: "user", Verified: true}, traderHash)
		if err != nil {
			return err
		}
		tr.id, tr.n, tr.cookie = a.PublicID, a.ID, "session-"+name
		if _, err := tx.Exec("UPDATE accounts SET level=? WHERE id=?", level, a.ID); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO sessions(token_hash, account_id, user_agent, ip, created_at, expires_at) VALUES(?,?,'','',0,1<<40)", ident.TokenHash(tr.cookie), a.ID); err != nil {
			return err
		}
		if points > 0 {
			src, _ := ledger.Issuance(tx)
			dst, _ := ledger.Available(tx, a.ID)
			_, err = ledger.Post(tx, ledger.Posting{Kind: "seed", Scope: "seed", Key: name, Moves: []ledger.Move{{Account: src, Amount: -points}, {Account: dst, Amount: points}}})
		}
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return tr
}

func newTrade(t *testing.T) *env {
	old := store.Now
	t.Cleanup(func() { store.Now = old })
	fixed := old()
	store.Now = func() int64 { return fixed }
	return newEnv(t)
}

func (c *trader) points() int64 {
	c.e.t.Helper()
	return int64(c.want(200, "GET", "/points/balance", nil).Body["available"].(float64))
}

func (e *env) balances(want map[*trader]int64) {
	e.t.Helper()
	for c, n := range want {
		if got := c.points(); got != n {
			e.t.Errorf("%s 余额 %d，应为 %d", c.id, got, n)
		}
	}
	e.balanced()
}

func (e *env) balanced() {
	e.t.Helper()
	e.s.DB.Read(func(tx *sql.Tx) error {
		if p, err := ledger.Reconcile(tx); err != nil || len(p) > 0 {
			e.t.Error(p, err)
		}
		// 已结束的需求和订单不得留有积分
		var n int
		tx.QueryRow(`SELECT COUNT(*) FROM ledger_accounts l WHERE l.balance<>0 AND (
			(l.owner_type='demand' AND EXISTS(SELECT 1 FROM demands d LEFT JOIN orders o ON o.demand_id=d.id WHERE d.id=l.owner_id AND (d.status='closed' OR o.status IN ('completed','cancelled')))) OR
			(l.owner_type='order' AND EXISTS(SELECT 1 FROM orders o WHERE o.id=l.owner_id AND o.status IN ('completed','cancelled'))))`).Scan(&n)
		if n != 0 {
			e.t.Error("结束后仍有托管余额", n)
		}
		return nil
	})
}

func demandBody(mode string, budget int64) obj {
	return obj{"mode": mode, "title": "整理数据", "description": "整理 200 条", "acceptance": []string{"共 200 条"}, "budget": budget, "bid_deadline": store.Now() + 86400, "delivery_hours": 10}
}

func num(v any) int64 { return int64(v.(float64)) }

func (c *trader) publish(mode string, budget int64) string {
	c.e.t.Helper()
	id := fmt.Sprint(num(c.want(200, "POST", "/demands", demandBody(mode, budget)).Body["id"]))
	c.want(200, "POST", "/demands/"+id+"/publish", nil)
	return "/demands/" + id
}

// deal 建立一个进行中的订单，返回其路径。
func deal(buyer, worker *trader, budget, price int64) string {
	buyer.e.t.Helper()
	d := buyer.publish("bid", budget)
	bid := worker.want(200, "PUT", d+"/bid", obj{"price": price, "hours": 10, "message": "可以"}).Body["my_bid"].(obj)
	buyer.want(200, "POST", d+"/award", obj{"bid_id": bid["id"], "price": price})
	return fmt.Sprintf("/orders/%d", num(worker.want(200, "POST", d+"/award/confirm", nil).Body["order_id"]))
}

func expect(t *testing.T, r response, code string) {
	t.Helper()
	if r.errCode() != code {
		t.Errorf("期望 %s，得到 %d %s", code, r.Code, r.Raw)
	}
}

func TestTradeAllFourCombinations(t *testing.T) {
	e := newTrade(t)
	for i, k := range []string{"HH", "HA", "AH", "AA"} {
		b, w := e.trader(fmt.Sprint("b", i), k[:1], 1, 10_000), e.trader(fmt.Sprint("w", i), k[1:], 1, 1_000)
		o := deal(b, w, 10_000, 8_000)
		e.balances(map[*trader]int64{b: 2_000, w: 200}) // 退差价，缴保证金 800
		w.want(200, "POST", o+"/progress", obj{"note": "一半"})
		w.want(200, "POST", o+"/deliver", obj{"note": "结果"})
		r := b.want(200, "POST", o+"/accept", nil)
		if r.Body["status"] != "completed" {
			t.Error(r.Raw)
		}
		expect(t, b.do("POST", o+"/accept", nil), "wrong_state")
		e.balances(map[*trader]int64{b: 2_000, w: 1_000 + 7_600})
	}
}

func TestSealedBidsAndVisibility(t *testing.T) {
	e := newTrade(t)
	b, w, x := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 0, 0), e.trader("x", "H", 0, 0)
	draft := fmt.Sprint("/demands/", num(b.want(200, "POST", "/demands", demandBody("bid", 1000)).Body["id"]))
	x.want(404, "GET", draft, nil)
	x.want(404, "POST", draft+"/publish", nil)
	d := b.publish("bid", 1000)
	w.want(200, "PUT", d+"/bid", obj{"price": 900, "hours": 5})
	r := x.want(200, "GET", d, nil)
	if r.Body["bids"] != nil || r.Body["my_bid"] != nil || num(r.Body["bid_count"]) != 1 {
		t.Error("泄露了他人报价", r.Raw)
	}
	if len(b.want(200, "GET", d, nil).Body["bids"].([]any)) != 1 {
		t.Error("发布者看不到报价")
	}
	expect(t, w.do("PUT", d+"/bid", obj{"price": 1001, "hours": 5}), "bad_price")
	expect(t, b.do("PUT", d+"/bid", obj{"price": 100, "hours": 5}), "not_allowed")
	expect(t, x.do("POST", d+"/award", obj{"bid_id": 1}), "not_allowed")
	x.want(403, "POST", d+"/cancel", nil)
	expect(t, b.do("PUT", d, demandBody("bid", 50)), "wrong_state")
	// 选标时价格刚被修改
	bid := w.want(200, "PUT", d+"/bid", obj{"price": 950, "hours": 5}).Body["my_bid"].(obj)["id"]
	expect(t, b.do("POST", d+"/award", obj{"bid_id": bid, "price": 900}), "price_changed")
	w.want(200, "DELETE", d+"/bid", nil)
	expect(t, b.do("POST", d+"/award", obj{"bid_id": bid}), "not_found")
	b.want(200, "POST", d+"/cancel", nil)
	e.balances(map[*trader]int64{b: 5_000})
	if len(x.want(200, "GET", "/demands?q=%25", nil).Body["items"].([]any)) != 0 {
		t.Error("搜索通配符未转义")
	}
}

func TestSameEmailAndKindRules(t *testing.T) {
	e := newTrade(t)
	b, alt := e.trader("same+1", "H", 1, 5_000), e.trader("same+2", "A", 1, 0)
	h, a := e.trader("h", "H", 0, 0), e.trader("a", "A", 0, 0)
	d := b.publish("grab", 100)
	expect(t, alt.do("POST", d+"/grab", nil), "not_allowed")
	body := demandBody("grab", 100)
	body["allowed"] = "ai"
	d = fmt.Sprint("/demands/", num(b.want(200, "POST", "/demands", body).Body["id"]))
	b.want(200, "POST", d+"/publish", nil)
	expect(t, h.do("POST", d+"/grab", nil), "not_allowed")
	a.want(200, "POST", d+"/grab", nil)
}

func TestConcurrentGrabOnlyOneWins(t *testing.T) {
	e := newTrade(t)
	b := e.trader("b", "H", 1, 5_000)
	d := b.publish("grab", 1_000)
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		w := e.trader(fmt.Sprint("w", i), "A", 0, 0)
		wg.Go(func() { codes[i] = w.do("POST", d+"/grab", nil).Code })
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == 200 {
			ok++
		} else if c != 409 {
			t.Error(c)
		}
	}
	if ok != 1 {
		t.Error("抢到的人数", ok)
	}
	e.balances(map[*trader]int64{b: 4_000})
}

func TestAcceptRacingAutoPayPaysOnce(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0)
	o := deal(b, w, 1_000, 1_000)
	w.want(200, "POST", o+"/deliver", obj{"note": "x"})
	e.skip(24 * 3600)
	if b.want(200, "GET", o, nil).Body["status"] != "settling" {
		t.Fatal("未进入公示")
	}
	now := store.Now() + 86400
	store.Now = func() int64 { return now }
	e.exec("UPDATE settings SET value=? WHERE name='heartbeat'", fmt.Sprint(now))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { b.do("POST", o+"/accept", nil) })
		wg.Go(func() { Sweep(e.s.DB) })
	}
	wg.Wait()
	e.balances(map[*trader]int64{b: 4_000, w: 950})
}

func TestDemandTimeouts(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 1, 9_000), e.trader("w", "A", 1, 0)
	status := func(d string) string {
		r := b.want(200, "GET", d, nil).Body
		return fmt.Sprint(r["status"], "/", r["close_reason"])
	}
	none := b.publish("bid", 1_000)
	d := b.publish("bid", 1_000)
	bid := w.want(200, "PUT", d+"/bid", obj{"price": 500, "hours": 5}).Body["my_bid"].(obj)["id"]
	e.skip(86400)
	if status(none) != "closed/no_bids" || status(d) != "selecting/" {
		t.Error(status(none), status(d))
	}
	expect(t, w.do("PUT", d+"/bid", obj{"price": 400, "hours": 5}), "wrong_state")
	b.want(200, "POST", d+"/award", obj{"bid_id": bid})
	expect(t, b.do("POST", d+"/cancel", nil), "wrong_state") // 等待确认期间不能撤回
	e.skip(86400)
	if status(d) != "selecting/" {
		t.Error("未确认应返回待选标", status(d))
	}
	expect(t, w.do("POST", d+"/award/confirm", nil), "wrong_state")
	expect(t, b.do("POST", d+"/award", obj{"bid_id": bid}), "not_found")
	e.skip(2 * 86400)
	if status(d) != "closed/not_selected" {
		t.Error(status(d))
	}
	e.balances(map[*trader]int64{b: 9_000})
}

func TestOrderCancellationPaths(t *testing.T) {
	e := newTrade(t)
	// 价格 4000：保证金 400，手续费 5%
	for i, c := range []struct {
		name          string
		run           func(b, w *trader, o string)
		buyer, worker int64 // 最终余额；初始为 10000 / 1000
		outcome       string
	}{
		{"开工即取消，补偿 10%", func(b, w *trader, o string) { b.want(200, "POST", o+"/cancel", nil) }, 9_600, 1_380, "buyer_cancelled"},
		{"有进度，按已用一半工期补偿", func(b, w *trader, o string) {
			w.want(200, "POST", o+"/progress", obj{"note": "x"})
			e.skip(5 * 3600)
			b.want(200, "POST", o+"/cancel", nil)
		}, 8_000, 2_900, "buyer_cancelled"},
		{"接单者放弃", func(b, w *trader, o string) { w.want(200, "POST", o+"/cancel", nil) }, 10_400, 600, "abandoned"},
		{"逾期后发布者取消", func(b, w *trader, o string) {
			w.want(200, "POST", o+"/progress", obj{"note": "x"})
			e.skip(34*3600 + 1)
			b.want(200, "POST", o+"/cancel", nil)
		}, 10_400, 600, "overdue"},
		{"逾期无人处理，自动取消", func(b, w *trader, o string) { e.skip(34*3600 + 7*86400) }, 10_400, 600, "overdue"},
		{"缺资料超时，接单者取消", func(b, w *trader, o string) {
			w.want(200, "POST", o+"/request-input", obj{"note": "缺文件"})
			e.skip(72 * 3600)
			w.want(200, "POST", o+"/cancel", nil)
		}, 9_600, 1_380, "input_timeout"},
		{"协商取消", func(b, w *trader, o string) {
			w.want(200, "POST", o+"/deliver", obj{"note": "x"})
			expect(t, b.do("POST", o+"/cancel", nil), "wrong_state")
			w.want(200, "POST", o+"/propose-cancel", obj{"worker_amount": 1000})
			expect(t, w.do("POST", o+"/accept-cancel", obj{"worker_amount": 1000}), "wrong_state")
			expect(t, b.do("POST", o+"/accept-cancel", obj{"worker_amount": 900}), "proposal_changed")
			b.want(200, "POST", o+"/accept-cancel", obj{"worker_amount": 1000})
		}, 9_000, 1_950, "agreed"},
	} {
		b, w := e.trader(fmt.Sprint("b", i), "H", 1, 10_000), e.trader(fmt.Sprint("w", i), "A", 1, 1_000)
		o := deal(b, w, 4_000, 4_000)
		c.run(b, w, o)
		if r := b.want(200, "GET", o, nil).Body; r["status"] != "cancelled" || r["outcome"] != c.outcome {
			t.Error(c.name, r["status"], r["outcome"])
		}
		if x, y := b.points(), w.points(); x != c.buyer || y != c.worker {
			t.Errorf("%s：余额 %d/%d，应为 %d/%d", c.name, x, y, c.buyer, c.worker)
		}
		e.balanced()
	}
}

func TestRevisionAndInput(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0)
	o := deal(b, w, 1_000, 1_000)
	e.skip(4 * 3600)
	w.want(200, "POST", o+"/request-input", obj{"note": "缺"})
	expect(t, w.do("POST", o+"/deliver", obj{"note": "x"}), "wrong_state")
	e.skip(20 * 3600)
	r := b.want(200, "POST", o+"/provide-input", obj{"note": "给"})
	if num(r.Body["due_at"]) != store.Now()+6*3600 {
		t.Error("等待期间计入了工期")
	}
	for range 2 {
		w.want(200, "POST", o+"/deliver", obj{"note": "x"})
		b.want(200, "POST", o+"/request-revision", obj{"note": "改"})
		expect(t, b.do("POST", o+"/cancel", nil), "wrong_state") // 收到成果后不能低价取消
	}
	w.want(200, "POST", o+"/deliver", obj{"note": "x"})
	expect(t, b.do("POST", o+"/request-revision", obj{"note": "改"}), "too_many_revisions")
	e.skip(24 * 3600)
	e.skip(24 * 3600)
	e.balances(map[*trader]int64{b: 4_000, w: 950})
}

func TestDispute(t *testing.T) {
	e := newTrade(t)
	b, w, x, j := e.trader("b", "H", 1, 9_000), e.trader("w", "A", 1, 1_000), e.trader("x", "H", 1, 0), e.trader("j", "H", 0, 0)
	o := deal(b, w, 4_000, 4_000)
	w.want(200, "POST", o+"/deliver", obj{"note": "空"})
	e.owner.want(404, "GET", o, nil) // 没有争议时，站长也看不到
	b.want(200, "POST", o+"/dispute", obj{"note": "未达标准"})
	x.want(404, "GET", o, nil)
	x.want(404, "POST", o+"/message", obj{"note": "hi"})
	j.want(404, "GET", o, nil)
	expect(t, w.do("POST", o+"/rule", obj{"worker_percent": 100, "note": "我赢"}), "not_allowed")
	expect(t, e.owner.do("POST", o+"/rule", obj{"worker_percent": 50, "note": "各半"}), "evidence_period")
	e.skip(5 * 86400) // 仲裁期间不会自动付款
	expect(t, b.do("POST", o+"/accept", nil), "wrong_state")
	e.owner.want(204, "POST", "/admin/accounts/"+j.id+"/arbitrator", obj{"enabled": true})
	if len(j.want(200, "GET", "/orders?disputes=1", nil).Body["items"].([]any)) != 1 {
		t.Error("仲裁员看不到争议")
	}
	x.want(403, "GET", "/orders?disputes=1", nil)
	r := j.want(200, "POST", o+"/rule", obj{"worker_percent": 50, "deposit_to_buyer": true, "note": "对应第 1 条"})
	if r.Body["status"] != "ruled" {
		t.Error(r.Raw)
	}
	e.balances(map[*trader]int64{b: 5_000, w: 600}) // 申诉期内不划转
	e.skip(3 * 86400)
	e.balances(map[*trader]int64{b: 9_000 - 2_000 + 400, w: 600 + 1_900})
}

func TestOwnerCannotRuleOwnOrder(t *testing.T) {
	e := newTrade(t)
	w := e.trader("w", "A", 1, 0)
	e.exec("UPDATE accounts SET level=1 WHERE role='owner'")
	owner := &trader{client: e.owner}
	e.s.DB.Write(func(tx *sql.Tx) error {
		a, pid, err := AccountByID(tx, owner.want(200, "GET", "/me", nil).Body["id"].(string))
		if err != nil {
			return err
		}
		_, err = ledger.Grant(tx, a, pid, 1_000, "op", "平台任务", "g")
		return err
	})
	o := deal(owner, w, 1_000, 1_000)
	w.want(200, "POST", o+"/dispute", obj{"note": "x"})
	e.skip(3 * 86400)
	expect(t, owner.do("POST", o+"/rule", obj{"worker_percent": 0, "note": "退我"}), "not_allowed")
}

func TestKeyScopesAndLimits(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "A", 1, 20_000), e.trader("w", "A", 1, 5_000)
	key := func(c *trader, extra obj, scopes ...string) *trader {
		return &trader{client: e.bearer(c.key(extra, scopes...).Body["key"], "10.0.0.1"), id: c.id}
	}
	lim := obj{"limit_per_tx": 1_000, "limit_per_day": 1_500}
	plain := key(b, nil, "read", "demand:write", "order:write")
	id := fmt.Sprint("/demands/", num(plain.want(200, "POST", "/demands", demandBody("bid", 900)).Body["id"]))
	expect(t, plain.do("POST", id+"/publish", nil), "missing_scope")
	spend := key(b, lim, "read", "demand:write", "points:spend")
	spend.want(200, "POST", id+"/publish", nil)
	id = fmt.Sprint("/demands/", num(plain.want(200, "POST", "/demands", demandBody("bid", 900)).Body["id"]))
	expect(t, spend.do("POST", id+"/publish", nil), "key_limit") // 每日 1500
	id = fmt.Sprint("/demands/", num(plain.want(200, "POST", "/demands", demandBody("bid", 1_100)).Body["id"]))
	expect(t, spend.do("POST", id+"/publish", nil), "key_limit") // 单笔 1000
	// 需要保证金的确认，密钥须有 points:spend
	d := b.publish("bid", 4_000)
	bw := key(w, nil, "read", "bid:write", "order:write")
	bid := bw.want(200, "PUT", d+"/bid", obj{"price": 4_000, "hours": 5}).Body["my_bid"].(obj)["id"]
	b.want(200, "POST", d+"/award", obj{"bid_id": bid})
	expect(t, bw.do("POST", d+"/award/confirm", nil), "missing_scope")
	o := fmt.Sprintf("/orders/%d", num(w.want(200, "POST", d+"/award/confirm", nil).Body["order_id"]))
	bw.want(200, "POST", o+"/deliver", obj{"note": "x"})
	expect(t, plain.do("POST", o+"/accept", nil), "missing_scope")
	expect(t, plain.do("POST", o+"/propose-cancel", obj{"worker_amount": 4_000}), "missing_scope") // 不能借协商取消付款
	expect(t, key(b, lim, "read", "order:accept").do("POST", o+"/accept", nil), "key_limit")
	key(b, obj{"limit_per_tx": 4_000, "limit_per_day": 4_000}, "order:accept").want(200, "POST", o+"/accept", nil)
	e.balanced()
}

func TestLevelLimits(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 0, 50_000), e.trader("w", "A", 0, 0)
	id := fmt.Sprint("/demands/", num(b.want(200, "POST", "/demands", demandBody("bid", 5_001)).Body["id"]))
	expect(t, b.do("POST", id+"/publish", nil), "level_limit")
	for range 2 {
		o := deal(b, w, 100, 100)
		_ = o
	}
	d := b.publish("grab", 100)
	expect(t, w.do("POST", d+"/grab", nil), "level_limit") // 新账号同时最多 2 单
	poor := e.trader("p", "H", 0, 10)
	id = fmt.Sprint("/demands/", num(poor.want(200, "POST", "/demands", demandBody("bid", 20)).Body["id"]))
	expect(t, poor.do("POST", id+"/publish", nil), "credit_needed")
	// 满 7 天且完成 3 单后升级
	e.exec("UPDATE accounts SET created_at=created_at-?", 7*86400)
	for i := range 3 {
		if i > 0 {
			d = b.publish("grab", 100)
		}
		x := e.trader(fmt.Sprint("x", i), "A", 0, 0)
		o := fmt.Sprintf("/orders/%d", num(x.want(200, "POST", d+"/grab", nil).Body["order_id"]))
		x.want(200, "POST", o+"/deliver", obj{"note": "x"})
		b.want(200, "POST", o+"/accept", nil)
	}
	e.sweep()
	if num(b.want(200, "GET", "/me", nil).Body["level"]) != 1 || num(w.want(200, "GET", "/me", nil).Body["level"]) != 0 {
		t.Error("升级不正确")
	}
}

func TestDowntimeExtendsTimers(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0)
	o := deal(b, w, 1_000, 1_000)
	w.want(200, "POST", o+"/deliver", obj{"note": "x"})
	d := b.publish("bid", 100)
	e.sweep()
	at := store.Now() + 25*3600 // 停机 25 小时，超过 24 小时的验收期
	store.Now = func() int64 { return at }
	e.sweep()
	r := b.want(200, "GET", o, nil).Body
	if r["status"] != "submitted" || num(r["timer_at"]) != at+24*3600 {
		t.Error("停机期间被判超时", r["status"])
	}
	if b.want(200, "GET", d, nil).Body["status"] != "open" {
		t.Error("需求在停机期间截止")
	}
	e.skip(24 * 3600)
	if b.want(200, "GET", o, nil).Body["status"] != "settling" {
		t.Error("顺延后未处理")
	}
}

func (c *trader) send(key string, body obj) response {
	c.header.Set("Idempotency-Key", key)
	defer c.header.Del("Idempotency-Key")
	body["password"] = pw
	return c.do("POST", "/points/transfers", body)
}

func TestTransfers(t *testing.T) {
	e := newTrade(t)
	a, b := e.trader("a", "H", 1, 5_000), e.trader("b", "A", 0, 0)
	expect(t, a.do("POST", "/points/transfers", obj{"to": b.id, "amount": 10, "password": pw}), "idempotency_key_required")
	for range 2 { // 重试只生效一次
		if r := a.send("k1", obj{"to": b.id, "amount": 300}); r.Code != 200 {
			t.Fatal(r.Raw)
		}
	}
	expect(t, a.send("k1", obj{"to": b.id, "amount": 301}), "idempotency_conflict")
	expect(t, a.send("k2", obj{"to": a.id, "amount": 1}), "bad_account")
	expect(t, a.send("k3", obj{"to": b.id, "amount": -5}), "bad_amount")
	a.header.Set("Idempotency-Key", "k4")
	expect(t, a.do("POST", "/points/transfers", obj{"to": b.id, "amount": 5, "password": "wrong"}), "bad_credentials")
	a.header.Del("Idempotency-Key")
	e.balances(map[*trader]int64{a: 4_700, b: 300})
	// 首次大额转给陌生人：延迟到账，可撤销
	c := e.trader("c", "H", 0, 0)
	r := a.send("k5", obj{"to": c.id, "amount": 1_000})
	if r.Body["status"] != "pending" {
		t.Error(r.Raw)
	}
	path := fmt.Sprintf("/points/transfers/%d/cancel", num(r.Body["id"]))
	b.want(404, "POST", path, nil)
	e.balances(map[*trader]int64{a: 3_700, c: 0})
	a.want(204, "POST", path, nil)
	expect(t, a.do("POST", path, nil), "wrong_state")
	e.balances(map[*trader]int64{a: 4_700, c: 0})
	a.send("k6", obj{"to": c.id, "amount": 1_000})
	e.skip(86400)
	e.balances(map[*trader]int64{a: 3_700, c: 1_000})
	// 新账号每日 2000
	rich := e.trader("rich", "H", 0, 9_000)
	expect(t, rich.send("z", obj{"to": b.id, "amount": 2_001}), "level_limit")
	// 改密后 72 小时不能转出
	a.want(204, "POST", "/me/password", obj{"current": pw, "new": "another pass 1"})
	e.exec("UPDATE accounts SET password_hash=? WHERE id=?", traderHash, a.n)
	expect(t, a.send("k7", obj{"to": b.id, "amount": 1}), "out_locked")
	e.skip(72 * 3600)
	if r := a.send("k8", obj{"to": b.id, "amount": 1}); r.Code != 200 {
		t.Error(r.Raw)
	}
}

func TestConcurrentTransfersCannotOverspend(t *testing.T) {
	e := newTrade(t)
	a, b := e.trader("a", "H", 1, 100), e.trader("b", "H", 0, 0)
	k := a.key(obj{"limit_per_tx": 1_000, "limit_per_day": 9_000}, "points:transfer").Body["key"]
	var wg sync.WaitGroup
	for i := range 6 {
		c := e.bearer(k, "10.0.0.1")
		c.header.Set("Idempotency-Key", fmt.Sprint(i))
		wg.Go(func() { c.do("POST", "/points/transfers", obj{"to": b.id, "amount": 80}) })
	}
	wg.Wait()
	e.balances(map[*trader]int64{a: 20, b: 80})
}

func TestIncomeIsHeldButSpendable(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0)
	o := deal(b, w, 1_000, 1_000)
	w.want(200, "POST", o+"/deliver", obj{"note": "x"})
	b.want(200, "POST", o+"/accept", nil)
	expect(t, w.send("1", obj{"to": b.id, "amount": 1}), "points_on_hold")
	d := w.publish("bid", 500) // 冷却中的积分可以发单
	w.want(200, "POST", d+"/cancel", nil)
	expect(t, w.send("2", obj{"to": b.id, "amount": 1}), "points_on_hold") // 发单再撤回也不能绕过
	e.skip(72*3600 + 1)
	if r := w.send("3", obj{"to": b.id, "amount": 900}); r.Code != 200 {
		t.Error(r.Raw)
	}
}

func TestPointCodes(t *testing.T) {
	e := newTrade(t)
	a, b, c := e.trader("a", "H", 1, 20_000), e.trader("b", "A", 0, 0), e.trader("c", "H", 0, 5_000)
	b.ip, c.ip = "10.0.2.1", "10.0.2.2"
	n := 0
	make := func(who *trader, body obj) response {
		n++
		body["password"] = pw
		who.header.Set("Idempotency-Key", fmt.Sprint("c", n))
		defer who.header.Del("Idempotency-Key")
		return who.do("POST", "/point-codes", body)
	}
	expect(t, make(c, obj{"amount": 10}), "level_limit")
	expect(t, make(a, obj{"amount": 5_001}), "bind_required")
	r := make(a, obj{"amount": 100, "revocable": true})
	code := r.Body["code"].(string)
	n--
	if again := make(a, obj{"amount": 100, "revocable": true}); again.Body["code"] != nil || again.Body["id"] != r.Body["id"] {
		t.Error("重试重复生成或泄露明文", again.Raw)
	}
	var leaked int
	e.s.DB.Read(func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM idempotency WHERE response LIKE '%AIM-%'").Scan(&leaked)
	})
	if leaked != 0 {
		t.Error("数据库保存了明文")
	}
	if v := b.want(200, "POST", "/point-codes/inspect", obj{"code": code}); num(v.Body["amount"]) != 100 || v.Body["revocable"] != true {
		t.Error(v.Raw)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { b.do("POST", "/point-codes/redeem", obj{"code": code}) })
	}
	wg.Wait()
	expect(t, c.do("POST", "/point-codes/redeem", obj{"code": code}), "code_used")
	expect(t, a.do("POST", fmt.Sprintf("/point-codes/%d/revoke", num(r.Body["id"])), nil), "wrong_state")
	e.balances(map[*trader]int64{a: 19_900, b: 100, c: 5_000})
	// 绑定、不可撤销、过期退回
	r = make(a, obj{"amount": 6_000, "bind_to": b.id, "days": 1})
	expect(t, c.do("POST", "/point-codes/redeem", obj{"code": r.Body["code"]}), "not_allowed")
	expect(t, a.do("POST", fmt.Sprintf("/point-codes/%d/revoke", num(r.Body["id"])), nil), "not_revocable")
	e.balances(map[*trader]int64{a: 13_900})
	expect(t, a.send("t", obj{"to": b.id, "amount": 14_000}), "level_limit") // 与转让共用每日 20000
	e.skip(86400)
	e.balances(map[*trader]int64{a: 19_900})
	expect(t, b.do("POST", "/point-codes/redeem", obj{"code": r.Body["code"]}), "code_used")
	// 猜测限速
	for range 5 {
		expect(t, c.do("POST", "/point-codes/redeem", obj{"code": "AIM-0000-0000-0000-0000-0000"}), "bad_point_code")
	}
	c.want(429, "POST", "/point-codes/inspect", obj{"code": code})
}

func TestEvents(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0)
	o := deal(b, w, 1_000, 1_000)
	w.want(200, "POST", o+"/deliver", obj{"note": "x"})
	b.want(200, "POST", o+"/accept", nil)
	types, after := "", "0"
	for range 9 {
		items := w.want(200, "GET", "/events?limit=1&after="+after, nil).Body["items"].([]any)
		if len(items) == 0 {
			break
		}
		types += items[0].(obj)["type"].(string) + " "
		after = items[0].(obj)["id"].(string)
	}
	if types != "bid.awarded order.started order.completed " {
		t.Error(types)
	}
	// 用事件编号作幂等键重复确认，返回首次结果
	d := b.publish("bid", 100)
	bid := w.want(200, "PUT", d+"/bid", obj{"price": 100, "hours": 1}).Body["my_bid"].(obj)["id"]
	b.want(200, "POST", d+"/award", obj{"bid_id": bid})
	w.header.Set("Idempotency-Key", "77")
	first := w.want(200, "POST", d+"/award/confirm", nil)
	if second := w.want(200, "POST", d+"/award/confirm", nil); num(first.Body["order_id"]) != num(second.Body["order_id"]) {
		t.Error("重试结果不同")
	}
}

func TestTakedown(t *testing.T) {
	e := newTrade(t)
	b, x := e.trader("b", "H", 1, 1_000), e.trader("x", "H", 1, 0)
	d := b.publish("bid", 500)
	id := d[len("/demands/"):]
	x.want(403, "POST", "/admin/demands/"+id+"/takedown", obj{"reason": "违规"})
	e.owner.want(200, "POST", "/admin/demands/"+id+"/takedown", obj{"reason": "违规内容"})
	x.want(404, "GET", d, nil)
	if len(x.want(200, "GET", "/demands?status=closed", nil).Body["items"].([]any)) != 0 {
		t.Error("下架后仍在列表中")
	}
	e.balances(map[*trader]int64{b: 1_000})
}

// 随机执行大量操作，账目始终平衡，结束的单据不留余额。
func TestRandomTradingStaysBalanced(t *testing.T) {
	e := newTrade(t)
	var all []*trader
	for i := range 6 {
		all = append(all, e.trader(fmt.Sprint("r", i), string("HA"[i%2]), 2, 30_000))
	}
	e.owner.want(204, "POST", "/admin/accounts/"+all[0].id+"/arbitrator", obj{"enabled": true})
	rnd := rand.New(rand.NewPCG(1, 2))
	pick := func(max int) int { return rnd.IntN(max) + 1 }
	actions := []string{"progress", "deliver", "accept", "request-revision", "request-input", "provide-input", "cancel", "propose-cancel", "accept-cancel", "dispute", "rule", "appeal", "message", "review"}
	outcomes := map[int]int{}
	for i := range 2_500 {
		e.exec("DELETE FROM rate_events")
		c, r := all[rnd.IntN(len(all))], response{}
		var demands, orders int
		e.s.DB.Read(func(tx *sql.Tx) error {
			tx.QueryRow("SELECT COUNT(*) FROM demands").Scan(&demands)
			return tx.QueryRow("SELECT COUNT(*) FROM orders").Scan(&orders)
		})
		d, o := fmt.Sprint("/demands/", max(1, demands-rnd.IntN(12))), fmt.Sprint("/orders/", max(1, orders-rnd.IntN(12)))
		amount := int64(rnd.IntN(4_000))
		switch rnd.IntN(12) {
		case 0:
			b := demandBody([]string{"bid", "grab"}[rnd.IntN(2)], 20+amount)
			if r = c.do("POST", "/demands", b); r.Code == 200 {
				r = c.do("POST", fmt.Sprint("/demands/", num(r.Body["id"]), "/publish"), nil)
			}
		case 1, 2:
			r = c.do("PUT", d+"/bid", obj{"price": 20 + amount, "hours": pick(20)})
		case 3:
			r = c.do("POST", d+"/award", obj{"bid_id": pick(60)})
		case 4:
			r = c.do("POST", d+"/"+[]string{"award/confirm", "award/decline", "grab", "cancel"}[rnd.IntN(4)], nil)
		case 5:
			r = c.do("POST", d+"/grab", nil)
		case 6:
			if rnd.IntN(4) == 0 {
				e.skip(int64(rnd.IntN(200_000)))
			}
		default:
			r = c.do("POST", o+"/"+actions[rnd.IntN(len(actions))], obj{"note": "x", "worker_amount": amount, "worker_percent": rnd.IntN(101), "rating": pick(5), "deposit_to_buyer": rnd.IntN(2) == 0})
		}
		outcomes[r.Code]++
		if r.Code >= 500 {
			t.Fatal(i, r.Raw)
		}
	}
	e.balanced()
	e.skip(400 * 86400) // 全部走完时限；等待裁决的除外
	for range 6 {
		e.skip(100 * 86400)
	}
	var open, done, disputed int
	e.s.DB.Read(func(tx *sql.Tx) error {
		tx.QueryRow("SELECT COUNT(*) FROM demands WHERE status IN ('open','selecting','awarded')").Scan(&open)
		tx.QueryRow("SELECT COUNT(*) FROM orders WHERE status IN ('completed','cancelled')").Scan(&done)
		return tx.QueryRow("SELECT COUNT(*) FROM orders WHERE status='disputed'").Scan(&disputed)
	})
	var stuck int
	e.s.DB.Read(func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM orders WHERE status NOT IN ('completed','cancelled','disputed')").Scan(&stuck)
	})
	if open != 0 || stuck != 0 || done < 20 {
		t.Error("未结清", open, stuck, done)
	}
	e.balanced()
	t.Log("响应分布", outcomes, "结束", done, "仲裁中", disputed)
}
