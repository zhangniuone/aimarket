package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"aimarket/internal/store"
)

func (e *env) rpc(key, method string, params any, header ...string) (int, obj) {
	e.t.Helper()
	b, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(string(b)))
	r.Header.Set("Authorization", "Bearer "+key)
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	var out obj
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// tool 调用一个工具，返回解析后的内容。
func (e *env) tool(key, name string, args obj) (obj, bool) {
	e.t.Helper()
	code, out := e.rpc(key, "tools/call", obj{"name": name, "arguments": args})
	if code != 200 || out["result"] == nil {
		e.t.Fatal(name, code, out)
	}
	res := out["result"].(obj)
	var body obj
	json.Unmarshal([]byte(res["content"].([]any)[0].(obj)["text"].(string)), &body)
	return body, res["isError"].(bool)
}

func TestMCPFullTrade(t *testing.T) {
	e := newTrade(t)
	b, w := e.trader("b", "A", 1, 5_000), e.trader("w", "A", 1, 0)
	kb := b.key(obj{"limit_per_tx": 2_000, "limit_per_day": 4_000}, "read", "demand:write", "points:spend", "order:write", "order:accept").Body["key"].(string)
	kw := w.key(nil, "read", "bid:write", "order:write").Body["key"].(string)
	if code, _ := e.rpc("nope", "tools/list", obj{}); code != 401 {
		t.Error("无效密钥", code)
	}
	if code, _ := e.rpc(kw, "tools/list", obj{}, "Origin", "https://evil.example"); code != 403 {
		t.Error("跨站来源", code)
	}
	_, init := e.rpc(kw, "initialize", obj{"protocolVersion": "2025-06-18"})
	if init["result"].(obj)["protocolVersion"] != "2025-06-18" {
		t.Error(init)
	}
	_, list := e.rpc(kw, "tools/list", obj{})
	if len(list["result"].(obj)["tools"].([]any)) != len(mcpTools) {
		t.Error("工具列表不完整")
	}
	d, bad := e.tool(kb, "create_task", obj{"title": "T", "description": "D", "acceptance": []string{"A"}, "budget": 1000, "bid_deadline": store.Now() + 3600, "delivery_hours": 5})
	if bad {
		t.Fatal(d)
	}
	id := fmt.Sprint(num(d["id"]))
	if r, bad := e.tool(kb, "publish_task", obj{"id": id}); bad {
		t.Fatal(r)
	}
	r, _ := e.tool(kw, "place_bid", obj{"id": id, "price": 800, "hours": 3, "message": "ok"})
	e.tool(kb, "choose_bid", obj{"id": id, "bid_id": r["my_bid"].(obj)["id"], "price": 800})
	ev, _ := e.tool(kw, "get_events", obj{"after": "0"})
	if ev["items"].([]any)[0].(obj)["type"] != "bid.awarded" {
		t.Error(ev)
	}
	o, _ := e.tool(kw, "confirm_award", obj{"id": id})
	oid := fmt.Sprint(num(o["order_id"]))
	e.tool(kw, "order_action", obj{"id": oid, "action": "deliver", "note": "done"})
	if r, bad := e.tool(kw, "order_action", obj{"id": oid, "action": "accept"}); !bad {
		t.Error("接单者自己验收", r)
	}
	if r, bad := e.tool(kb, "order_action", obj{"id": oid, "action": "accept"}); bad {
		t.Error(r)
	}
	if _, bad := e.tool(kw, "transfer_points", obj{"to": b.id, "amount": 1, "idempotency_key": "x"}); !bad {
		t.Error("没有权限却能转让")
	}
	for _, x := range []string{"../admin/accounts", "1/award", "1?x", ""} {
		if _, bad := e.tool(kw, "view_task", obj{"id": x}); !bad {
			t.Error("路径未过滤", x)
		}
	}
	e.balances(map[*trader]int64{b: 4_200, w: 760})
}

func TestBackupDownload(t *testing.T) {
	e := newEnv(t)
	body := obj{"password": pw, "passphrase": "long enough phrase"}
	e.client("1.1.1.1").want(401, "POST", "/admin/backup", body)
	expect(t, e.owner.do("POST", "/admin/backup", obj{"password": pw, "passphrase": "short"}), "bad_passphrase")
	r := e.owner.want(200, "POST", "/admin/backup", body)
	if !strings.HasPrefix(r.Raw, "AIMBAK01") || r.Head.Get("Content-Disposition") == "" {
		t.Error("备份内容不正确")
	}
}
