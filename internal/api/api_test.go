package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const pw = "correct horse 9"

type obj = map[string]any

type env struct {
	t     *testing.T
	s     *Server
	h     http.Handler
	mails chan [3]string
	owner *client
}

type client struct {
	e                *env
	ip, cookie, auth string
	header           http.Header
	noCSRF           bool
}

type response struct {
	Code int
	Raw  string
	Body obj
	Head http.Header
}

func (r response) errCode() string {
	m, _ := r.Body["error"].(obj)
	c, _ := m["code"].(string)
	return c
}

func (c *client) do(method, path string, body any) response {
	c.e.t.Helper()
	raw := ""
	if body != nil {
		b, _ := json.Marshal(body)
		raw = string(b)
	}
	r := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(raw))
	r.RemoteAddr = c.ip + ":5000"
	for k, v := range c.header {
		r.Header[k] = v
	}
	if !c.noCSRF {
		r.Header.Set("X-Requested-With", "aimarket")
	}
	if c.cookie != "" {
		r.AddCookie(&http.Cookie{Name: cookieName, Value: c.cookie})
	}
	if c.auth != "" {
		r.Header.Set("Authorization", "Bearer "+c.auth)
	}
	w := httptest.NewRecorder()
	c.e.h.ServeHTTP(w, r)
	for _, k := range w.Result().Cookies() {
		c.cookie = k.Value
	}
	out := response{Code: w.Code, Raw: w.Body.String(), Head: w.Result().Header}
	json.Unmarshal(w.Body.Bytes(), &out.Body)
	return out
}

func (c *client) want(status int, method, path string, body any) response {
	c.e.t.Helper()
	r := c.do(method, path, body)
	if r.Code != status {
		c.e.t.Fatalf("%s %s: 期望 %d，得到 %d %s", method, path, status, r.Code, r.Raw)
	}
	return r
}

func (e *env) client(ip string) *client { return &client{e: e, ip: ip, header: http.Header{}} }

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if err := e.s.DB.Write(func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) mail() string {
	e.t.Helper()
	select {
	case m := <-e.mails:
		return m[2]
	case <-time.After(3 * time.Second):
		e.t.Fatal("没有收到邮件")
		return ""
	}
}

func settings(reg string, mail bool) obj {
	m := obj{}
	if mail {
		m = obj{"host": "smtp.example.com", "port": 587, "from": "no-reply@example.com"}
	}
	return obj{"name": "测试站", "contact": "", "registration": reg, "network": "local", "mail": m}
}

// newEnv 建立一个已完成设置、开放邮箱注册的站点。
func newEnv(t *testing.T) *env {
	dir := t.TempDir()
	sec, err := ident.LoadSecrets(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e := &env{t: t, mails: make(chan [3]string, 50)}
	e.s = &Server{DB: db, Dir: dir, Secrets: sec, SetupToken: "ABCD-EFGH-JKMN",
		Assets: fstest.MapFS{"frontend/dist/index.html": {Data: []byte("app")}, "frontend/dist/a.js": {Data: []byte("1")}, "website/index.html": {Data: []byte("about")}},
		SendMail: func(_ MailConfig, to, purpose, code string) error {
			e.mails <- [3]string{to, purpose, code}
			return nil
		}}
	e.h = e.s.Handler()
	e.owner = e.client("127.0.0.1")
	e.owner.want(201, "POST", "/setup", obj{"token": "abcd efgh jkmn", "email": "owner@example.com", "password": pw, "site_name": "测试站", "display_name": "站长", "adult": true})
	e.owner.want(200, "PUT", "/admin/settings", settings("open", true))
	return e
}

func reg(email, code, kind string) obj {
	return obj{"email": email, "code": code, "kind": kind, "display_name": "测试", "password": pw, "adult": true}
}

func (e *env) signup(email, kind string) (*client, string) {
	e.t.Helper()
	e.exec("DELETE FROM rate_events")
	c := e.client("10.0.0.1")
	c.want(202, "POST", "/auth/code", obj{"email": email, "purpose": "register"})
	r := c.want(201, "POST", "/auth/register", reg(email, e.mail(), kind))
	return c, r.Body["id"].(string)
}

func (c *client) key(extra obj, scopes ...string) response {
	b := obj{"name": "bot", "scopes": scopes, "password": pw}
	for k, v := range extra {
		b[k] = v
	}
	return c.do("POST", "/api-keys", b)
}

func (e *env) bearer(key any, ip string) *client {
	c := e.client(ip)
	c.auth, c.noCSRF = key.(string), true
	return c
}

func TestSetup(t *testing.T) {
	e := newEnv(t)
	body := obj{"token": "ABCD-EFGH-JKMN", "email": "x@example.com", "password": pw, "site_name": "s", "display_name": "n", "adult": true}
	if r := e.client("1.1.1.1").do("POST", "/setup", body); r.errCode() != "already_set_up" {
		t.Error(r.Raw)
	}
	body["token"] = "WRNG-WRNG-WRNG"
	if r := e.client("1.1.1.1").do("POST", "/setup", body); r.errCode() != "bad_setup_token" {
		t.Error(r.Raw)
	}
	e.s.SetupToken = ""
	body["token"] = ""
	if r := e.client("1.1.1.1").do("POST", "/setup", body); r.errCode() != "bad_setup_token" {
		t.Error("空口令通过", r.Raw)
	}
	r := e.client("1.1.1.1").want(200, "GET", "/site", nil)
	if r.Body["setup_needed"] != false || !strings.HasPrefix(r.Body["node_id"].(string), "N-") {
		t.Error(r.Raw)
	}
}

func TestRegisterAndLogin(t *testing.T) {
	e := newEnv(t)
	c, id := e.signup("a@example.com", "A")
	if !regexp.MustCompile(`^A-[0-9A-Z]{8}-[0-9A-Z]$`).MatchString(id) {
		t.Error(id)
	}
	o := e.client("10.0.0.2")
	r := o.want(200, "POST", "/auth/login", obj{"id": strings.ToLower(id), "password": pw})
	ck := strings.ToLower(r.Head.Get("Set-Cookie"))
	if !strings.Contains(ck, "httponly") || !strings.Contains(ck, "samesite=strict") {
		t.Error(ck)
	}
	var n int
	e.s.DB.Read(func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT COUNT(*) FROM sessions WHERE token_hash=?", o.cookie).Scan(&n)
	})
	if n != 0 {
		t.Error("会话令牌以明文保存")
	}
	saved := o.cookie
	o.want(204, "POST", "/auth/logout", nil)
	o.cookie = saved
	o.want(401, "GET", "/me", nil)
	c.want(200, "GET", "/me", nil)
}

func TestTenAccountsPerEmailCountingAliases(t *testing.T) {
	e := newEnv(t)
	for _, x := range "0123456789" {
		e.signup("multi+"+string(x)+"@example.com", "H")
	}
	e.exec("DELETE FROM rate_events")
	c := e.client("10.0.0.1")
	c.want(202, "POST", "/auth/code", obj{"email": "multi@example.com", "purpose": "register"})
	if r := c.do("POST", "/auth/register", reg("multi@example.com", e.mail(), "H")); r.errCode() != "too_many_accounts" {
		t.Error(r.Raw)
	}
}

func TestEmailCode(t *testing.T) {
	e := newEnv(t)
	c := e.client("10.0.0.1")
	c.want(202, "POST", "/auth/code", obj{"email": "z@example.com", "purpose": "register"})
	code := e.mail()
	c.want(429, "POST", "/auth/code", obj{"email": "z@example.com", "purpose": "register"})
	c.want(400, "POST", "/auth/verify", obj{"email": "z@example.com", "code": code, "purpose": "login"})
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	for range 5 {
		c.want(400, "POST", "/auth/register", reg("z@example.com", wrong, "H"))
	}
	c.want(400, "POST", "/auth/register", reg("z@example.com", code, "H")) // 次数用尽
	e.exec("UPDATE email_codes SET attempts=0")
	c.want(201, "POST", "/auth/register", reg("z@example.com", code, "H"))
	c.want(400, "POST", "/auth/register", reg("z@example.com", code, "H")) // 只能用一次
}

func TestUnknownEmailLooksTheSame(t *testing.T) {
	e := newEnv(t)
	e.signup("known@example.com", "H")
	e.exec("DELETE FROM rate_events")
	c := e.client("10.0.0.1")
	a := c.want(202, "POST", "/auth/code", obj{"email": "known@example.com", "purpose": "recover"})
	e.mail()
	b := c.want(202, "POST", "/auth/code", obj{"email": "nobody@example.com", "purpose": "recover"})
	time.Sleep(50 * time.Millisecond)
	if a.Raw != b.Raw || len(e.mails) != 0 {
		t.Error("能区分邮箱是否已注册")
	}
}

func TestEmailLoginSelectsAccount(t *testing.T) {
	e := newEnv(t)
	_, first := e.signup("m@example.com", "H")
	_, second := e.signup("m@example.com", "A")
	_, stranger := e.signup("other@example.com", "H")
	e.exec("DELETE FROM rate_events")
	c := e.client("10.0.0.3")
	c.want(202, "POST", "/auth/code", obj{"email": "m@example.com", "purpose": "login"})
	r := c.want(200, "POST", "/auth/verify", obj{"email": "m@example.com", "code": e.mail(), "purpose": "login"})
	if len(r.Body["accounts"].([]any)) != 2 {
		t.Error(r.Raw)
	}
	tk := r.Body["ticket"]
	c.want(404, "POST", "/auth/select", obj{"ticket": tk, "id": stranger})
	c.want(400, "POST", "/auth/reset-password", obj{"ticket": tk, "id": first, "password": pw}) // 登录票据不能改密码
	c.want(200, "POST", "/auth/select", obj{"ticket": tk, "id": second})
	c.want(400, "POST", "/auth/select", obj{"ticket": tk, "id": second}) // 票据只能用一次
}

func TestRecoverRevokesEverything(t *testing.T) {
	e := newEnv(t)
	c, id := e.signup("r@example.com", "H")
	key := c.key(nil, "read").Body["key"]
	e.exec("DELETE FROM rate_events")
	x := e.client("10.0.0.4")
	x.want(202, "POST", "/auth/code", obj{"email": "r@example.com", "purpose": "recover"})
	tk := x.want(200, "POST", "/auth/verify", obj{"email": "r@example.com", "code": e.mail(), "purpose": "recover"}).Body["ticket"]
	x.want(204, "POST", "/auth/reset-password", obj{"ticket": tk, "id": id, "password": "brand new pass"})
	c.want(401, "GET", "/me", nil)
	e.bearer(key, "10.0.0.5").want(401, "GET", "/me", nil)
	x.want(401, "POST", "/auth/login", obj{"id": id, "password": pw})
	x.want(200, "POST", "/auth/login", obj{"id": id, "password": "brand new pass"})
}

func TestLoginThrottleDoesNotLockOwnerElsewhere(t *testing.T) {
	e := newEnv(t)
	_, id := e.signup("a@example.com", "H")
	bad := e.client("6.6.6.6")
	for range 5 {
		bad.want(401, "POST", "/auth/login", obj{"id": id, "password": "nope"})
	}
	if r := bad.want(429, "POST", "/auth/login", obj{"id": id, "password": pw}); r.Head.Get("Retry-After") == "" {
		t.Error("缺少 Retry-After")
	}
	e.client("7.7.7.7").want(200, "POST", "/auth/login", obj{"id": id, "password": pw})
}

func TestForwardedHeadersOnlyTrustedFromLocalProxy(t *testing.T) {
	e := newEnv(t)
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-For", "9.9.9.9, 5.5.5.5")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.RemoteAddr = "127.0.0.1:1"
	if e.s.clientIP(r) != "127.0.0.1" || e.s.isHTTPS(r) {
		t.Error("未启用代理时信任了标头")
	}
	e.s.Proxy = true
	if e.s.clientIP(r) != "5.5.5.5" || !e.s.isHTTPS(r) {
		t.Error("代理标头未生效", e.s.clientIP(r))
	}
	r.RemoteAddr = "8.8.8.8:1"
	if e.s.clientIP(r) != "8.8.8.8" {
		t.Error("信任了外部来源的标头")
	}
}

func TestCSRFHeaderRequired(t *testing.T) {
	e := newEnv(t)
	c, id := e.signup("a@example.com", "H")
	c.noCSRF = true
	c.want(403, "POST", "/auth/logout", nil)
	c.want(403, "POST", "/auth/login", obj{"id": id, "password": pw})
	c.want(200, "GET", "/me", nil)
}

func TestAPIKeys(t *testing.T) {
	e := newEnv(t)
	c, id := e.signup("a@example.com", "A")
	for code, r := range map[string]response{
		"limits_required": c.key(nil, "points:spend"),
		"bad_limits":      c.key(obj{"limit_per_tx": 10, "limit_per_day": 5}, "points:spend"),
		"bad_scope":       c.key(nil, "root"),
		"bad_ip":          c.key(obj{"allowed_ips": []string{"nope"}}, "read"),
		"bad_credentials": c.key(obj{"password": "wrong"}, "read"),
	} {
		if r.errCode() != code {
			t.Error(code, r.Raw)
		}
	}
	if r := c.key(obj{"limit_per_tx": 5, "limit_per_day": 10}, "points:spend"); r.Code != 201 {
		t.Error(r.Raw)
	}
	raw := c.key(nil, "read").Body["key"].(string)
	if strings.Contains(c.want(200, "GET", "/api-keys", nil).Raw, raw) {
		t.Error("列表泄露完整密钥")
	}
	k := e.bearer(raw, "10.9.9.9")
	if k.want(200, "GET", "/me", nil).Body["id"] != id {
		t.Error("密钥对应了错误的账号")
	}
	e.bearer(c.key(nil, "bid:write").Body["key"], "10.9.9.9").want(403, "GET", "/me", nil)
	// 密钥不能管理密钥、修改密码
	k.noCSRF = false
	k.want(401, "POST", "/api-keys", obj{"name": "x", "scopes": []string{"read"}, "password": pw})
	k.want(401, "GET", "/api-keys", nil)
	k.want(401, "POST", "/me/password", obj{"current": pw, "new": "another pass 1"})
	last := "A"
	if strings.HasSuffix(raw, "A") {
		last = "Q"
	}
	for _, bad := range []string{raw[:len(raw)-1] + last, "", "x", "aim__", raw + " x"} {
		b := e.bearer(bad, "10.9.9.9")
		if bad == "" {
			b.header.Set("Authorization", "Bearer ")
		}
		b.want(401, "GET", "/me", nil)
	}
}

func TestAPIKeyIPExpiryRevoke(t *testing.T) {
	e := newEnv(t)
	c, _ := e.signup("a@example.com", "A")
	r := c.key(obj{"allowed_ips": []string{"10.1.0.0/16"}, "expires_in_days": 1}, "read")
	k := r.Body["key"]
	e.bearer(k, "10.1.2.3").want(200, "GET", "/me", nil)
	e.bearer(k, "10.2.2.3").want(403, "GET", "/me", nil)
	real := store.Now
	store.Now = func() int64 { return real() + 86401 }
	e.bearer(k, "10.1.2.3").want(401, "GET", "/me", nil)
	store.Now = real
	b, _ := json.Marshal(r.Body["id"])
	c.want(204, "DELETE", "/api-keys/"+string(b), nil)
	e.bearer(k, "10.1.2.3").want(401, "GET", "/me", nil)
}

func TestCannotTouchOthers(t *testing.T) {
	e := newEnv(t)
	a, _ := e.signup("a@example.com", "H")
	b, _ := e.signup("b@example.com", "H")
	kid, _ := json.Marshal(a.key(nil, "read").Body["id"])
	sid, _ := json.Marshal(a.want(200, "GET", "/me/sessions", nil).Body["items"].([]any)[0].(obj)["id"])
	b.want(404, "DELETE", "/api-keys/"+string(kid), nil)
	b.want(404, "DELETE", "/me/sessions/"+string(sid), nil)
	a.want(200, "GET", "/me", nil)
	for _, p := range []string{"/admin/accounts", "/admin/invites", "/admin/settings"} {
		b.want(403, "GET", p, nil)
		e.client("1.2.3.4").want(401, "GET", p, nil)
	}
	b.want(403, "PUT", "/admin/settings", settings("open", true))
	b.want(403, "POST", "/admin/invites", obj{"count": 1, "days": 1})
	b.want(403, "POST", "/admin/reset-codes", obj{"id": "x", "password": pw})
}

func TestChangePasswordKeepsOnlyCurrentSession(t *testing.T) {
	e := newEnv(t)
	c, id := e.signup("a@example.com", "H")
	o := e.client("10.0.0.8")
	o.want(200, "POST", "/auth/login", obj{"id": id, "password": pw})
	c.want(204, "POST", "/me/password", obj{"current": pw, "new": "another pass 1"})
	c.want(200, "GET", "/me", nil)
	o.want(401, "GET", "/me", nil)
}

func TestInviteRegistrationWithoutMail(t *testing.T) {
	e := newEnv(t)
	e.owner.want(422, "PUT", "/admin/settings", settings("open", false)) // 没有邮件不能开放注册
	e.owner.want(200, "PUT", "/admin/settings", settings("invite", false))
	c := e.client("10.0.0.1")
	if r := c.do("POST", "/auth/code", obj{"email": "x@example.com", "purpose": "register"}); r.errCode() != "mail_unavailable" {
		t.Error(r.Raw)
	}
	codes := e.owner.want(201, "POST", "/admin/invites", obj{"count": 2, "days": 7}).Body["codes"].([]any)
	body := reg("lan@example.com", "", "H")
	if r := c.do("POST", "/auth/register", body); r.errCode() != "bad_invite" {
		t.Error(r.Raw)
	}
	body["invite"] = strings.ToLower(codes[0].(string))
	r := c.want(201, "POST", "/auth/register", body)
	if r.Body["email_verified"] != false {
		t.Error("未验证的邮箱被标为已验证")
	}
	c.want(400, "POST", "/auth/register", body) // 注册码只能用一次
	id := r.Body["id"].(string)

	// 站长发放重置码
	if r := e.owner.do("POST", "/admin/reset-codes", obj{"id": id, "password": "wrong"}); r.errCode() != "bad_credentials" {
		t.Error(r.Raw)
	}
	rc := e.owner.want(201, "POST", "/admin/reset-codes", obj{"id": id, "password": pw}).Body["code"]
	other := e.owner.want(200, "GET", "/me", nil).Body["id"]
	x := e.client("10.0.0.9")
	x.want(400, "POST", "/auth/reset-by-code", obj{"id": other, "code": rc, "password": "brand new pass"})    // 不能用于其他账号
	x.want(400, "POST", "/auth/reset-by-code", obj{"id": id, "code": codes[1], "password": "brand new pass"}) // 注册码不能当重置码
	x.want(204, "POST", "/auth/reset-by-code", obj{"id": id, "code": rc, "password": "brand new pass"})
	x.want(400, "POST", "/auth/reset-by-code", obj{"id": id, "code": rc, "password": "brand new pass"})
	c.want(401, "GET", "/me", nil)
	x.want(200, "POST", "/auth/login", obj{"id": id, "password": "brand new pass"})

	// 未验证的邮箱不能用来找回账号
	e.owner.want(200, "PUT", "/admin/settings", settings("invite", true))
	x.want(202, "POST", "/auth/code", obj{"email": "lan@example.com", "purpose": "recover"})
	time.Sleep(50 * time.Millisecond)
	if len(e.mails) != 0 {
		t.Error("向未验证账号发送了找回邮件")
	}
}

func TestInviteGuessingIsThrottled(t *testing.T) {
	e := newEnv(t)
	e.owner.want(200, "PUT", "/admin/settings", settings("invite", false))
	good := e.owner.want(201, "POST", "/admin/invites", obj{"count": 1, "days": 7}).Body["codes"].([]any)[0]
	c := e.client("6.6.6.6")
	body := reg("g@example.com", "", "H")
	body["invite"] = "0000-0000-0000"
	for range 10 {
		c.want(400, "POST", "/auth/register", body)
	}
	body["invite"] = good
	c.want(429, "POST", "/auth/register", body)
}

func TestInviteWithMailNeedsBoth(t *testing.T) {
	e := newEnv(t)
	e.owner.want(200, "PUT", "/admin/settings", settings("invite", true))
	inv := e.owner.want(201, "POST", "/admin/invites", obj{"count": 1, "days": 7}).Body["codes"].([]any)[0]
	c := e.client("10.0.0.1")
	c.want(202, "POST", "/auth/code", obj{"email": "b@example.com", "purpose": "register"})
	code := e.mail()
	if r := c.do("POST", "/auth/register", reg("b@example.com", code, "H")); r.errCode() != "bad_invite" {
		t.Error(r.Raw)
	}
	body := reg("b@example.com", "", "H")
	body["invite"] = inv
	if r := c.do("POST", "/auth/register", body); r.errCode() != "bad_code" {
		t.Error(r.Raw)
	}
	body["code"] = code
	c.want(201, "POST", "/auth/register", body)
}

func TestMailPasswordIsNeverReturnedNorSentElsewhere(t *testing.T) {
	e := newEnv(t)
	set := settings("open", true)
	set["mail"].(obj)["user"], set["mail"].(obj)["password"] = "u", "smtp-secret"
	e.owner.want(200, "PUT", "/admin/settings", set)
	if strings.Contains(e.owner.want(200, "GET", "/admin/settings", nil).Raw, "smtp-secret") {
		t.Error("返回了邮件密码")
	}
	set["mail"].(obj)["password"] = ""
	e.owner.want(200, "PUT", "/admin/settings", set) // 不填则保留
	set["mail"].(obj)["host"] = "evil.example.com"
	if r := e.owner.do("PUT", "/admin/settings", set); r.errCode() != "mail_password_required" {
		t.Error(r.Raw)
	}
}

func TestPointsAPI(t *testing.T) {
	e := newEnv(t)
	c, id := e.signup("a@example.com", "A")
	for i, n := range []int64{300, 200} {
		if err := e.s.DB.Write(func(tx *sql.Tx) error {
			aid, pid, err := AccountByID(tx, id)
			if err != nil {
				return err
			}
			_, err = ledger.Grant(tx, aid, pid, n, "op", "平台任务", string(rune('a'+i)))
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	k := e.bearer(c.key(nil, "read").Body["key"], "10.0.0.1")
	if k.want(200, "GET", "/points/balance", nil).Body["available"] != 500.0 {
		t.Error("余额不正确")
	}
	p := k.want(200, "GET", "/points/ledger?limit=1", nil)
	if p.Body["items"].([]any)[0].(obj)["amount"] != 200.0 || p.Body["next_before"] == nil {
		t.Error(p.Raw)
	}
	next, _ := json.Marshal(p.Body["next_before"])
	p = k.want(200, "GET", "/points/ledger?before="+string(next), nil)
	if len(p.Body["items"].([]any)) != 1 || p.Body["next_before"] != nil {
		t.Error(p.Raw)
	}
	k.want(422, "GET", "/points/ledger?limit=0", nil)
	other, _ := e.signup("b@example.com", "H")
	if len(other.want(200, "GET", "/points/ledger", nil).Body["items"].([]any)) != 0 {
		t.Error("看到了他人的流水")
	}
}

func TestAuditHasNoEmail(t *testing.T) {
	e := newEnv(t)
	e.signup("secret-person@example.com", "H")
	e.s.DB.Read(func(tx *sql.Tx) error {
		var all string
		tx.QueryRow("SELECT group_concat(actor||action||target||detail) FROM audit_logs").Scan(&all)
		if all == "" || strings.Contains(all, "example.com") {
			t.Error(all)
		}
		return nil
	})
	if p, err := Hourly(e.s.DB); err != nil || len(p) > 0 {
		t.Error(p, err)
	}
}

func TestBadInputAndStatic(t *testing.T) {
	e := newEnv(t)
	c := e.client("10.0.0.1")
	if r := c.want(422, "POST", "/auth/register", obj{"email": "a@example.com", "password": "short-pw", "display_name": "x", "kind": "H"}); strings.Contains(r.Raw, "short-pw") {
		t.Error("回显了密码")
	}
	for _, m := range []string{"a@b\r\nBcc: x@y.z", "名 <a@b.c>", "no-at", ""} {
		c.want(422, "POST", "/auth/code", obj{"email": m, "purpose": "register"})
	}
	c.want(422, "POST", "/auth/login", obj{"id": strings.Repeat("x", 70<<10), "password": "x"})
	c.want(404, "GET", "/nope", nil)
	for path, want := range map[string]string{"/app/": "text/html", "/app/a.js": "text/javascript", "/about/": "text/html"} {
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), want) {
			t.Error(path, w.Code, w.Header())
		}
	}
}
