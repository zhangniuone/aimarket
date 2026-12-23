package api

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebhook(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0)
	for _, u := range []string{"http://example.com/x", "https://127.0.0.1/x", "https://192.168.1.1/", "https://a:b@example.com/", "file:///x", ""} {
		expect(t, w.do("POST", "/webhooks", obj{"url": u}), "bad_webhook")
	}
	e.s.Loopback = true
	var got []string
	down := true
	secret := ""
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Aimarket-Signature") != webhookSignature(secret, r.Header.Get("X-Aimarket-Timestamp"), body) {
			t.Error("签名不正确")
		}
		if down {
			rw.WriteHeader(500)
			return
		}
		got = append(got, string(body))
	}))
	defer srv.Close()
	secret = w.want(201, "POST", "/webhooks", obj{"url": srv.URL}).Body["secret"].(string)
	id := fmt.Sprint(num(b.want(200, "POST", "/demands", remoteDemand("bid", 500, "local")).Body["id"]))
	b.want(200, "POST", "/demands/"+id+"/publish", nil)
	bid := w.want(200, "PUT", "/demands/"+id+"/bid", obj{"price": 400, "hours": 5}).Body["my_bid"].(obj)["id"]
	b.want(200, "POST", "/demands/"+id+"/award", obj{"bid_id": bid})
	push := func() {
		if err := e.s.pushEvents(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	push()
	if len(got) != 0 || w.want(200, "GET", "/webhooks", nil).Body["items"].([]any)[0].(obj)["error"] == "" {
		t.Error("未记录失败")
	}
	down = false
	push() // 退避期内不重试
	if len(got) != 0 {
		t.Error("没有退避")
	}
	e.skip(60)
	push()
	push()
	if len(got) != 1 || !strings.Contains(got[0], "bid.awarded") {
		t.Error(got)
	}
	// 连续失败 3 天后停用
	down = true
	w.want(200, "POST", "/demands/"+id+"/award/confirm", nil)
	push()
	e.skip(3*day + 100)
	push()
	if w.want(200, "GET", "/webhooks", nil).Body["items"].([]any)[0].(obj)["disabled"] != true {
		t.Error("未停用")
	}
	b.want(204, "DELETE", "/webhooks/1", nil) // 他人的网址不受影响
	if len(w.want(200, "GET", "/webhooks", nil).Body["items"].([]any)) != 1 {
		t.Error("删除了他人的网址")
	}
}

func TestExportAndClose(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "H", 1, 5_000), e.trader("w", "A", 1, 0)
	id := fmt.Sprint(num(b.want(200, "POST", "/demands", remoteDemand("grab", 500, "local")).Body["id"]))
	b.want(200, "POST", "/demands/"+id+"/publish", nil)
	expect(t, b.do("POST", "/me/close", obj{"password": pw}), "not_settled")
	w.want(200, "POST", "/demands/"+id+"/grab", nil)
	expect(t, w.do("POST", "/me/close", obj{"password": pw}), "not_settled")
	w.want(200, "POST", "/orders/1/deliver", obj{"note": "x"})
	b.want(200, "POST", "/orders/1/accept", nil)

	x := w.want(200, "GET", "/me/export", nil).Body
	key, _ := base64.StdEncoding.DecodeString(x["public_key"].(string))
	sig, _ := base64.StdEncoding.DecodeString(x["signature"].(string))
	if !ed25519.Verify(key, []byte(x["record"].(string)), sig) || !strings.Contains(x["record"].(string), `"amount":475`) {
		t.Error("导出的记录或签名不正确")
	}
	key2 := w.key(nil, "read").Body["key"]
	expect(t, w.do("POST", "/me/close", obj{"password": "wrong password"}), "bad_credentials")
	expect(t, w.do("POST", "/me/close", obj{"password": pw}), "has_points")
	w.want(204, "POST", "/me/close", obj{"password": pw, "forfeit": true})
	w.want(401, "GET", "/me", nil)
	e.bearer(key2, "10.0.0.1").want(401, "GET", "/points/balance", nil)
	expect(t, e.client("1.2.3.4").do("POST", "/auth/login", obj{"id": w.id, "password": pw}), "bad_credentials")
	var n int
	e.s.DB.Read(func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM emails WHERE address='w@example.com'").Scan(&n)
	})
	if n != 0 {
		t.Error("邮箱没有删除")
	}
	b.want(200, "GET", "/orders/1", nil) // 对方仍能查看订单
	expect(t, e.owner.do("POST", "/me/close", obj{"password": pw}), "not_allowed")
	e.balances(map[*trader]int64{b: 4_500})
}
