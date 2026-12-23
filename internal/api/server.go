// Package api 提供 HTTP 接口和内嵌网页。
package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const Version = "0.3.0"

// Error 是返回给调用方的业务错误。
type Error struct {
	Status        int
	Code, Message string
	RetryAfter    int
}

func (e *Error) Error() string { return e.Message }

func fail(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

type Server struct {
	DB      *store.DB
	Secrets *ident.Secrets
	// SetupToken 是首次设置口令，仅显示在启动窗口中
	SetupToken string
	// Proxy 为真时，信任来自本机反向代理的 X-Forwarded-* 标头
	Proxy bool
	// SendMail 可在测试中替换
	SendMail func(cfg MailConfig, to, purpose, code string) error
	Assets   fs.FS
	// Dir 是数据目录，备份时读取节点密钥
	Dir string
	// LocalAddrs 返回本机在内网中的访问地址
	LocalAddrs func() []string
	// Loopback 允许连接本机地址，仅供测试
	Loopback bool
	hub      hub
}

type handler func(w http.ResponseWriter, r *http.Request) error

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern string, h handler) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.Handle(method+" /api/v1"+path, s.wrap(h))
	}
	api("GET /site", s.site)
	api("POST /setup", s.setup)
	api("POST /auth/code", s.requestCode)
	api("POST /auth/register", s.register)
	api("POST /auth/login", s.login)
	api("POST /auth/verify", s.verifyCode)
	api("POST /auth/select", s.selectAccount)
	api("POST /auth/reset-password", s.resetPassword)
	api("POST /auth/reset-by-code", s.resetByCode)
	api("POST /auth/logout", s.logout)
	api("GET /me", s.me)
	api("POST /me/password", s.changePassword)
	api("GET /me/sessions", s.listSessions)
	api("DELETE /me/sessions/{id}", s.revokeSession)
	api("GET /api-keys", s.listKeys)
	api("POST /api-keys", s.createKey)
	api("DELETE /api-keys/{id}", s.revokeKey)
	api("GET /webhooks", s.listWebhooks)
	api("POST /webhooks", s.createWebhook)
	api("DELETE /webhooks/{id}", s.deleteWebhook)
	api("GET /me/export", s.export)
	api("POST /me/close", s.closeAccount)
	api("GET /points/balance", s.balance)
	api("GET /points/ledger", s.ledger)
	api("GET /accounts/{id}", s.viewAccount)
	api("GET /events", s.events)
	api("GET /todo", s.todo)
	api("GET /demands", s.listDemands)
	api("POST /demands", s.createDemand)
	api("GET /demands/{id}", s.viewDemand)
	api("PUT /demands/{id}", s.editDemand)
	api("POST /demands/{id}/publish", s.publishDemand)
	api("POST /demands/{id}/cancel", s.cancelDemand)
	api("PUT /demands/{id}/bid", s.putBid)
	api("DELETE /demands/{id}/bid", s.withdrawBid)
	api("POST /demands/{id}/award", s.award)
	api("POST /demands/{id}/award/confirm", s.confirmAward)
	api("POST /demands/{id}/award/decline", s.declineAward)
	api("POST /demands/{id}/grab", s.grab)
	api("GET /bids", s.listBids)
	api("GET /orders", s.listOrders)
	api("GET /orders/{id}", s.viewOrder)
	for path, h := range s.orderActions() {
		api("POST /orders/{id}/"+path, h)
	}
	api("GET /points/transfers", s.listTransfers)
	api("POST /points/transfers", s.createTransfer)
	api("POST /points/transfers/{id}/cancel", s.cancelTransfer)
	api("GET /point-codes", s.listCodes)
	api("POST /point-codes", s.createCode)
	api("POST /point-codes/inspect", s.inspectCode)
	api("POST /point-codes/redeem", s.redeemCode)
	api("POST /point-codes/{id}/revoke", s.revokeCode)
	api("POST /admin/accounts/{id}/arbitrator", s.setArbitrator)
	api("POST /admin/demands/{id}/takedown", s.takedown)
	api("POST /admin/accounts/{id}/freeze", s.freeze)
	api("POST /admin/accounts/{id}/owner", s.setOwner)
	api("GET /accounts/{id}/reviews", s.listReviews)
	api("POST /reports", s.createReport)
	api("GET /admin/reports", s.listReports)
	api("POST /admin/reports/{id}/resolve", s.resolveReport)
	api("GET /stats", s.stats)
	api("GET /grants", s.publicGrants)
	api("GET /admin/grants", s.listGrants)
	api("POST /admin/grants", s.createGrant)
	api("POST /admin/grants/{id}/{action}", s.decideGrant)
	api("POST /me/two-step/setup", s.setupTOTP)
	api("POST /me/two-step/enable", s.enableTOTP)
	api("POST /me/two-step/disable", s.disableTOTP)
	api("POST /admin/backup", s.backup)
	api("GET /admin/accounts", s.adminAccounts)
	api("GET /admin/invites", s.listInvites)
	api("POST /admin/invites", s.createInvites)
	api("DELETE /admin/invites/{id}", s.revokeInvite)
	api("POST /admin/reset-codes", s.createResetCode)
	api("GET /admin/settings", s.getSettings)
	api("PUT /admin/settings", s.putSettings)
	mux.Handle("/api/", s.wrap(func(http.ResponseWriter, *http.Request) error {
		return fail(404, "not_found", "接口不存在")
	}))
	if s.Assets != nil {
		// Windows 会从注册表读取类型，可能把 .js 识别错，因此显式指定
		mime.AddExtensionType(".js", "text/javascript; charset=utf-8")
		mime.AddExtensionType(".css", "text/css; charset=utf-8")
		mime.AddExtensionType(".svg", "image/svg+xml")
		mount := func(prefix, dir string) {
			sub, err := fs.Sub(s.Assets, dir)
			if err != nil {
				panic(err)
			}
			mux.Handle("GET "+prefix, http.StripPrefix(prefix, http.FileServerFS(sub)))
		}
		mount("/app/", "frontend/dist")
		mount("/about/", "website")
		mux.Handle("GET /{$}", http.RedirectHandler("/app/", http.StatusFound))
	}
	s.peerRoutes(mux, api)
	mux.Handle("/mcp", s.mcp(mux))
	return s.headers(mux)
}

func (s *Server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		} else {
			h.Set("Cache-Control", "no-cache")
			if strings.HasPrefix(r.URL.Path, "/app/") {
				h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) wrap(h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/peer/") { // 站点间的包另有上限
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		}
		err := h(w, r)
		if err == nil {
			return
		}
		var e *Error
		if !errors.As(err, &e) {
			e = translate(err)
			if e.Status == 500 {
				log.Printf("内部错误 %s %s: %v", r.Method, r.URL.Path, err)
			}
		}
		if e.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
		}
		reply(w, e.Status, map[string]any{"error": map[string]string{"code": e.Code, "message": e.Message}})
	})
}

func translate(err error) *Error {
	switch {
	case errors.Is(err, ledger.ErrInsufficient):
		return fail(409, "insufficient_points", err.Error())
	case errors.Is(err, ledger.ErrIdemConflict):
		return fail(409, "idempotency_conflict", err.Error())
	case errors.Is(err, ledger.ErrHalted):
		return fail(503, "ledger_halted", err.Error())
	}
	return fail(500, "internal", "服务器内部错误")
}

func reply(w http.ResponseWriter, status int, body any) error {
	if body == nil {
		w.WriteHeader(status)
		return nil
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
	return nil
}

func decode(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	if err := d.Decode(v); err != nil {
		return fail(422, "invalid_fields", "提交的内容格式不正确")
	}
	if _, err := d.Token(); err != io.EOF {
		return fail(422, "invalid_fields", "提交的内容格式不正确")
	}
	return nil
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, fail(404, "not_found", "记录不存在")
	}
	return id, nil
}

// ---- 请求来源 ----

func (s *Server) fromProxy(r *http.Request) bool {
	if !s.Proxy {
		return false
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && ap.Addr().Unmap().IsLoopback()
}

func (s *Server) clientIP(r *http.Request) string {
	if s.fromProxy(r) {
		// 最右侧一项由本机代理写入，左侧各项可由客户端伪造
		list := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if ip, err := netip.ParseAddr(strings.TrimSpace(list[len(list)-1])); err == nil {
			return ip.Unmap().String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().WithZone("").String()
	}
	return host
}

func (s *Server) isHTTPS(r *http.Request) bool {
	return r.TLS != nil || (s.fromProxy(r) && r.Header.Get("X-Forwarded-Proto") == "https")
}

// ---- 限速 ----

func rateCount(tx *sql.Tx, bucket string, window int64) (n int, err error) {
	err = tx.QueryRow("SELECT COUNT(*) FROM rate_events WHERE bucket=? AND created_at>?", bucket, store.Now()-window).Scan(&n)
	return
}

func rateHit(tx *sql.Tx, bucket string) error {
	_, err := tx.Exec("INSERT INTO rate_events(bucket, created_at) VALUES(?,?)", bucket, store.Now())
	return err
}

func tooMany(window int) *Error {
	return &Error{429, "too_many_requests", "操作过于频繁，请稍后再试", window}
}

// rateLimit 超限时报错，否则计数一次。
func rateLimit(tx *sql.Tx, bucket string, limit, window int) error {
	n, err := rateCount(tx, bucket, int64(window))
	if err != nil {
		return err
	}
	if n >= limit {
		return tooMany(window)
	}
	return rateHit(tx, bucket)
}

// Hourly 执行定时检查，返回账目或审计问题。
func Hourly(db *store.DB) (problems []string, err error) {
	err = db.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM rate_events WHERE created_at<?", store.Now()-2*86400); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM email_codes WHERE created_at<?", store.Now()-2*86400); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM idempotency WHERE created_at<?", store.Now()-30*86400); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM key_spend WHERE created_at<?", store.Now()-2*86400); err != nil {
			return err
		}
		problems, err = ledger.CheckAndHalt(tx)
		return err
	})
	if err != nil {
		return problems, err
	}
	err = db.Read(func(tx *sql.Tx) error {
		bad, err := store.VerifyAudit(tx)
		if bad > 0 {
			problems = append(problems, "审计日志从第 "+strconv.FormatInt(bad, 10)+" 条起被改动")
		}
		return err
	})
	return problems, err
}
