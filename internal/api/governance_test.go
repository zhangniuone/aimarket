package api

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"aimarket/internal/store"
)

func TestAppealNeedsAnotherArbiter(t *testing.T) {
	e := newTrade(t)
	b, w, j := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0), e.trader("j", "H", 0, 0)
	run := func() string {
		o := deal(b, w, 1_000, 1_000)
		w.want(200, "POST", o+"/dispute", obj{"note": "x"})
		e.skip(86400)
		e.owner.want(200, "POST", o+"/rule", obj{"worker_percent": 0, "note": "退款"})
		w.want(200, "POST", o+"/appeal", obj{"note": "不服"})
		e.skip(86400)
		return o
	}
	// 没有其他合格的人时，允许同一人复核；复核立即执行，不能再申诉
	o := run()
	r := e.owner.want(200, "POST", o+"/rule", obj{"worker_percent": 0, "note": "维持"})
	if r.Body["outcome"] != "ruled_refund" {
		t.Error(r.Raw)
	}
	expect(t, w.do("POST", o+"/appeal", obj{"note": "再来"}), "wrong_state")
	e.exec("UPDATE accounts SET arbitrator=1 WHERE id=?", j.n)
	o = run()
	if r := e.owner.do("POST", o+"/rule", obj{"worker_percent": 0, "note": "维持"}); r.Code == 200 {
		t.Error("初裁人又作了复核")
	}
	j.want(200, "POST", o+"/rule", obj{"worker_percent": 100, "note": "改判"})
	e.balances(map[*trader]int64{b: 4_000, w: 950})
}

func TestReviewsAreHiddenUntilBothOrExpiry(t *testing.T) {
	e := newTrade(t)
	b, w, x := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0), e.trader("x", "H", 1, 0)
	seen := func(who *trader) int {
		return len(x.want(200, "GET", "/accounts/"+who.id+"/reviews", nil).Body["items"].([]any))
	}
	finish := func() string {
		o := deal(b, w, 100, 100)
		w.want(200, "POST", o+"/deliver", obj{"note": "x"})
		expect(t, b.do("POST", o+"/review", obj{"rating": 5}), "wrong_state")
		b.want(200, "POST", o+"/accept", nil)
		return o
	}
	o := finish()
	b.want(200, "POST", o+"/review", obj{"rating": 2, "note": "慢"})
	expect(t, b.do("POST", o+"/review", obj{"rating": 5}), "wrong_state")
	expect(t, w.do("POST", o+"/review", obj{"rating": 6}), "invalid_fields")
	if len(w.want(200, "GET", o, nil).Body["reviews"].([]any)) != 0 || seen(w) != 0 {
		t.Error("对方未评价前就公开了")
	}
	w.want(200, "POST", o+"/review", obj{"rating": 5})
	if seen(w) != 1 || seen(b) != 1 {
		t.Error("双方评价后未公开")
	}
	b.want(200, "POST", finish()+"/review", obj{"rating": 4})
	if seen(w) != 1 {
		t.Error("过早公开")
	}
	e.skip(7 * 86400)
	p := x.want(200, "GET", "/accounts/"+w.id, nil).Body
	if seen(w) != 2 || p["rating"] != 3.0 || p["rating_count"] != 1.0 {
		t.Error("同一对手应只计一票", p)
	}
}

func TestFreeze(t *testing.T) {
	e := newTrade(t)
	a, b := e.trader("a", "H", 1, 5_000), e.trader("b", "A", 1, 0)
	o := deal(b2(e), a, 100, 100)
	a.send("1", obj{"to": b.id, "amount": 1_000}) // 在途
	b.want(403, "POST", "/admin/accounts/"+a.id+"/freeze", obj{"frozen": true, "reason": "可疑"})
	e.owner.want(204, "POST", "/admin/accounts/"+a.id+"/freeze", obj{"frozen": true, "reason": "可疑"})
	expect(t, a.send("2", obj{"to": b.id, "amount": 1}), "account_frozen")
	a.want(200, "POST", o+"/deliver", obj{"note": "x"}) // 已有订单可以继续
	e.skip(86400)
	e.balances(map[*trader]int64{a: 5_000, b: 0})
	me := e.owner.want(200, "GET", "/me", nil).Body["id"].(string)
	e.owner.want(403, "POST", "/admin/accounts/"+me+"/freeze", obj{"frozen": true, "reason": "自己"})
}

func b2(e *env) *trader { return e.trader("buyer", "H", 1, 1_000) }

func TestGrantApproval(t *testing.T) {
	e := newTrade(t)
	a, o2 := e.trader("a", "H", 0, 0), e.trader("o2", "H", 0, 0)
	grant := func(n int64) response {
		return e.owner.do("POST", "/admin/grants", obj{"to": a.id, "amount": n, "reason": "平台任务"})
	}
	last := func() string {
		return fmt.Sprint("/admin/grants/", num(e.owner.want(200, "GET", "/admin/grants", nil).Body["items"].([]any)[0].(obj)["id"]))
	}
	// 只有一名站长：延迟 24 小时
	grant(1_000)
	e.balances(map[*trader]int64{a: 0})
	e.skip(86400)
	e.balances(map[*trader]int64{a: 1_000})
	// 两名站长：须另一人批准
	e.owner.want(204, "POST", "/admin/accounts/"+o2.id+"/owner", obj{"enabled": true, "password": pw})
	grant(500)
	expect(t, e.owner.do("POST", last()+"/approve", nil), "not_allowed")
	e.skip(86400)
	e.balances(map[*trader]int64{a: 1_000})
	o2.want(204, "POST", last()+"/approve", nil)
	expect(t, o2.do("POST", last()+"/approve", nil), "wrong_state")
	e.balances(map[*trader]int64{a: 1_500})
	grant(4_000)
	expect(t, o2.do("POST", last()+"/approve", nil), "grant_limit")
	if n := len(a.want(200, "GET", "/grants", nil).Body["items"].([]any)); n != 2 {
		t.Error("公开记录数", n)
	}
	// 花掉后被冲回：余额不足部分成为欠款，之后入账自动抵扣
	d := a.publish("bid", 1_200)
	e.exec("UPDATE grants SET status='done' WHERE amount=1000")
	e.owner.want(204, "POST", "/admin/grants/1/reverse", nil)
	expect(t, e.owner.do("POST", "/admin/grants/1/reverse", nil), "wrong_state")
	e.balances(map[*trader]int64{a: 0})
	x := e.trader("x", "H", 1, 900)
	x.send("1", obj{"to": a.id, "amount": 900})
	e.balances(map[*trader]int64{a: 200}) // 欠 700
	a.want(200, "POST", d+"/cancel", nil)
	e.balances(map[*trader]int64{a: 1_400})
	// 任务池有积分时优先使用，不新增发行
	issued := num(a.want(200, "GET", "/stats", nil).Body["issued"])
	grant(300)
	o2.want(204, "POST", last()+"/approve", nil)
	if s := a.want(200, "GET", "/stats", nil).Body; num(s["issued"]) != issued || num(s["pool"]) != 700 {
		t.Error("未优先使用任务池", s)
	}
}

func TestScheduledGrantOverLimitFailsCleanly(t *testing.T) {
	e := newTrade(t)
	a := e.trader("a", "H", 0, 0)
	for range 2 {
		e.owner.want(204, "POST", "/admin/grants", obj{"to": a.id, "amount": 3_000, "reason": "平台任务"})
	}
	e.skip(86400)
	e.sweep()
	e.balances(map[*trader]int64{a: 3_000})
	g := e.owner.want(200, "GET", "/admin/grants", nil).Body["items"].([]any)
	if g[0].(obj)["status"] != "failed" || g[1].(obj)["status"] != "done" {
		t.Error(g)
	}
}

func TestReports(t *testing.T) {
	e := newTrade(t)
	b, x := e.trader("b", "H", 1, 1_000), e.trader("x", "H", 1, 0)
	d := b.publish("bid", 100)
	expect(t, x.do("POST", "/reports", obj{"kind": "demand", "target": "999", "reason": "违规内容"}), "not_found")
	x.want(200, "POST", "/reports", obj{"kind": "demand", "target": d[len("/demands/"):], "reason": "违规内容"})
	x.want(403, "GET", "/admin/reports", nil)
	id := num(e.owner.want(200, "GET", "/admin/reports", nil).Body["items"].([]any)[0].(obj)["id"])
	e.owner.want(204, "POST", fmt.Sprint("/admin/reports/", id, "/resolve"), obj{"resolution": "已处理"})
	expect(t, e.owner.do("POST", fmt.Sprint("/admin/reports/", id, "/resolve"), obj{"resolution": "x"}), "wrong_state")
}

func TestTwoStepLogin(t *testing.T) {
	// RFC 6238 附录 B 的标准向量（取后 6 位）
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 2000000000: "279037"} {
		if got := totpAt(secret, at/30); got != want {
			t.Error(at, got, want)
		}
	}
	e := newTrade(t)
	a := e.trader("a", "H", 0, 0)
	s := a.want(200, "POST", "/me/two-step/setup", obj{"password": pw}).Body["secret"].(string)
	expect(t, a.do("POST", "/me/two-step/enable", obj{"password": pw, "code": "000000"}), "bad_two_step")
	code := func() string { return totpAt(s, store.Now()/30) }
	a.want(204, "POST", "/me/two-step/enable", obj{"password": pw, "code": code()})
	l := e.client("10.0.3.3")
	login := func(c string) response {
		return l.do("POST", "/auth/login", obj{"id": a.id, "password": pw, "totp": c})
	}
	expect(t, login(""), "two_step_required")
	expect(t, login(code()), "bad_two_step") // 启用时用过，不能重放
	e.skip(60)
	if r := login(code()); r.Code != 200 {
		t.Error(r.Raw)
	}
	expect(t, login(code()), "bad_two_step")
	for range 10 {
		login("111111")
	}
	e.skip(60)
	expect(t, login(code()), "too_many_requests")
	if strings.Contains(a.want(200, "GET", "/me", nil).Raw, s) {
		t.Error("泄露了密钥")
	}
}

func TestLevelTwoNeedsTwoStep(t *testing.T) {
	e := newTrade(t)
	a := e.trader("a", "H", 1, 0)
	e.s.DB.Write(func(tx *sql.Tx) error {
		for i := range 20 {
			b := int64(0)
			tx.QueryRow("SELECT id FROM accounts WHERE display_name=?", fmt.Sprint("p", i%9)).Scan(&b)
			if b == 0 {
				x, err := insertAccount(tx, newAccount{Email: fmt.Sprint("p", i, "@e.com"), Name: fmt.Sprint("p", i%9), Kind: "H", Role: "user", Verified: true}, "")
				if err != nil {
					t.Fatal(err)
				}
				b = x.ID
			}
			if _, err := tx.Exec(`INSERT INTO demands(id,account_id,mode,title,description,acceptance,budget,allowed,bid_deadline,delivery_hours,acceptance_hours,status,created_at) VALUES(?,?,'bid','','','[]',20,'any',0,1,24,'ordered',0)`, i+1, b); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`INSERT INTO orders(demand_id,buyer_id,worker_id,price,deposit,hours,acceptance_hours,status,started_at,due_at,overdue_at,outcome) VALUES(?,?,?,20,0,1,24,'completed',0,0,0,'accepted')`, i+1, b, a.n); err != nil {
				t.Fatal(err)
			}
		}
		_, err := tx.Exec("UPDATE accounts SET created_at=created_at-31*86400 WHERE id=?", a.n)
		return err
	})
	e.sweep()
	if num(a.want(200, "GET", "/me", nil).Body["level"]) != 1 {
		t.Error("未启用两步验证却升级了")
	}
	e.exec("UPDATE accounts SET totp_secret='X' WHERE id=?", a.n)
	e.sweep()
	if num(a.want(200, "GET", "/me", nil).Body["level"]) != 2 {
		t.Error("符合条件却未升级")
	}
}
