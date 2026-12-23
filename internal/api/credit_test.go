package api

import (
	"database/sql"
	"fmt"
	"testing"
)

func (c *trader) draft(mode string, budget int) string {
	c.e.t.Helper()
	return fmt.Sprint(num(c.want(200, "POST", "/demands", remoteDemand(mode, budget, "local")).Body["id"]))
}

func (c *trader) borrow(id string) *trader {
	c.e.t.Helper()
	c.want(200, "POST", "/demands/"+id+"/publish", obj{"use_credit": true})
	return c
}

func (c *trader) credit(debt, room int64) {
	c.e.t.Helper()
	b := c.want(200, "GET", "/points/balance", nil).Body
	if num(b["debt"]) != debt || num(b["credit_available"]) != room {
		c.e.t.Errorf("%s 欠款 %v、额度 %v，应为 %d、%d", c.id, b["debt"], b["credit_available"], debt, room)
	}
}

func (e *env) issued() (n int64) {
	e.s.DB.Read(func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT -COALESCE(SUM(balance),0) FROM ledger_accounts WHERE type='issuance'").Scan(&n)
	})
	return
}

func TestStarterCredit(t *testing.T) {
	e := newTrade(t)
	a, b := e.trader("a", "H", 0, 0), e.trader("b", "A", 0, 0)
	a.credit(0, 200)
	id := a.draft("bid", 200)
	expect(t, a.do("POST", "/demands/"+id+"/publish", nil), "credit_needed") // 须明确同意
	expect(t, a.do("POST", "/demands/"+a.draft("bid", 201)+"/publish", obj{"use_credit": true}), "insufficient_points")
	a.credit(0, 200)

	// 撤回后全部归还，发行量恢复
	a.borrow(id).credit(200, 0)
	expect(t, a.do("POST", "/demands/"+a.draft("bid", 20)+"/publish", obj{"use_credit": true}), "insufficient_points")
	expect(t, a.do("POST", "/me/close", obj{"password": pw}), "not_settled")
	a.want(200, "POST", "/demands/"+id+"/cancel", nil)
	a.credit(0, 200)
	if e.issued() != 0 {
		t.Error("归还后发行量没有恢复", e.issued())
	}
	e.balances(map[*trader]int64{a: 0})

	// 竞标差价先还款；成交后接单者拿到积分
	id = a.draft("bid", 200)
	a.borrow(id)
	bid := b.want(200, "PUT", "/demands/"+id+"/bid", obj{"price": 150, "hours": 5}).Body["my_bid"].(obj)["id"]
	a.want(200, "POST", "/demands/"+id+"/award", obj{"bid_id": bid})
	b.want(200, "POST", "/demands/"+id+"/award/confirm", nil)
	a.credit(150, 50)
	b.want(200, "POST", "/orders/1/deliver", obj{"note": "x"})
	a.want(200, "POST", "/orders/1/accept", nil)
	a.credit(150, 50)
	e.balances(map[*trader]int64{a: 0, b: 143})

	// 接单者自己的积分加额度发布；欠款者接单后先还款
	id = b.draft("grab", 300)
	b.borrow(id).credit(157, 43)
	a.want(200, "POST", "/demands/"+id+"/grab", nil)
	a.want(200, "POST", "/orders/2/deliver", obj{"note": "x"})
	b.want(200, "POST", "/orders/2/accept", nil)
	a.credit(0, 200)
	e.balances(map[*trader]int64{a: 135, b: 0})
	if e.issued() != 157 {
		t.Error("发行量应等于未还的额度", e.issued())
	}
}

func TestStarterCreditLimits(t *testing.T) {
	e := newTrade(t)
	a, alias := e.trader("a", "H", 0, 0), e.trader("a+x", "A", 0, 0)
	a.borrow(a.draft("bid", 150))
	a.credit(150, 50)
	alias.credit(0, 50) // 同一邮箱共用额度
	expect(t, alias.do("POST", "/demands/"+alias.draft("bid", 100)+"/publish", obj{"use_credit": true}), "insufficient_points")

	set := func(each, total any) *client {
		body := obj{"name": "站", "registration": "invite", "network": "local"}
		if each != nil {
			body["starter_credit"], body["starter_credit_total"] = each, total
		}
		e.owner.want(200, "PUT", "/admin/settings", body)
		return e.owner
	}
	expect(t, e.owner.do("PUT", "/admin/settings", obj{"name": "站", "registration": "invite", "network": "local", "starter_credit": -1}), "invalid_fields")
	set(300, 200)
	set(nil, nil) // 省略时不修改
	c := e.trader("c", "H", 0, 0)
	c.credit(0, 50) // 全站上限 200，已用 150
	set(0, 200)
	c.credit(0, 0)
	a.credit(150, 0)
	expect(t, c.do("POST", "/demands/"+c.draft("bid", 20)+"/publish", obj{"use_credit": true}), "insufficient_points")
	if n := num(c.want(200, "GET", "/stats", nil).Body["credit_unpaid"]); n != 150 {
		t.Error("未还总额", n)
	}
	e.balanced()
}

// 先把积分转走再借用，退回的积分也要先还款。
func TestStarterCreditNoBypass(t *testing.T) {
	e := newTrade(t)
	a, b := e.trader("a", "H", 1, 1_500), e.trader("b", "H", 0, 0)
	a.header.Set("Idempotency-Key", "t1")
	id := a.want(200, "POST", "/points/transfers", obj{"to": b.id, "amount": 1_500, "password": pw}).Body["id"]
	a.header.Del("Idempotency-Key")
	a.borrow(a.draft("bid", 200))
	a.want(204, "POST", fmt.Sprintf("/points/transfers/%v/cancel", num(id)), nil)
	a.credit(0, 200)
	e.balances(map[*trader]int64{a: 1_300})
}

// 并发发布不会超过额度。
func TestStarterCreditRace(t *testing.T) {
	e := newTrade(t)
	a := e.trader("a", "H", 0, 0)
	ids := []string{a.draft("bid", 150), a.draft("bid", 150), a.draft("bid", 150)}
	codes := make(chan int, len(ids))
	for _, id := range ids {
		go func() { codes <- a.do("POST", "/demands/"+id+"/publish", obj{"use_credit": true}).Code }()
	}
	ok := 0
	for range ids {
		if <-codes == 200 {
			ok++
		}
	}
	if ok != 1 {
		t.Error("成功次数", ok)
	}
	a.credit(150, 50)
	e.balanced()
}

// 一系列借还之后账目平衡，且欠款与账本一致。
func TestCreditMatchesLedger(t *testing.T) {
	e := newTrade(t)
	a, b := e.trader("a", "H", 0, 0), e.trader("b", "H", 0, 0)
	for i := range 12 {
		p, w := a, b
		if i%3 == 0 {
			p, w = b, a
		}
		id := p.draft("grab", 20+i*13)
		if p.do("POST", "/demands/"+id+"/publish", obj{"use_credit": true}).Code != 200 {
			continue
		}
		if i%4 == 1 {
			p.want(200, "POST", "/demands/"+id+"/cancel", nil)
			continue
		}
		o := fmt.Sprint(num(w.want(200, "POST", "/demands/"+id+"/grab", nil).Body["order_id"]))
		w.want(200, "POST", "/orders/"+o+"/deliver", obj{"note": "x"})
		p.want(200, "POST", "/orders/"+o+"/accept", nil)
	}
	e.balanced()
	unpaid := num(a.want(200, "GET", "/stats", nil).Body["credit_unpaid"])
	if unpaid == 0 || unpaid != e.issued() {
		t.Errorf("欠款 %d 与发行 %d 不符", unpaid, e.issued())
	}
}
