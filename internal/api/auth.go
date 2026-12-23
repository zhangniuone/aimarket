package api

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/mail"
	"net/netip"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

const (
	cookieName       = "aimarket_session"
	sessionTTL       = 7 * 86400
	codeTTL          = 600
	accountsPerEmail = 10
)

type account struct {
	ID, EmailID                                     int64
	PublicID, Kind, Role, Name, Hash, Status, Email string
	EmailVerified                                   bool
	Arbitrator                                      bool
	Level                                           int
	OutLockedUntil, TOTPLast                        int64
	TOTP                                            string
	CreatedAt                                       int64
}

const accountCols = `a.id, a.email_id, a.public_id, a.kind, a.role, a.display_name, a.password_hash, a.status, e.address, a.email_verified, a.level, a.created_at, a.arbitrator, a.out_locked_until, a.totp_secret, a.totp_last`
const accountFrom = ` FROM accounts a JOIN emails e ON e.id=a.email_id `

type scanner interface{ Scan(...any) error }

func scanAccount(r scanner, extra ...any) (*account, error) {
	a := &account{}
	err := r.Scan(append([]any{&a.ID, &a.EmailID, &a.PublicID, &a.Kind, &a.Role, &a.Name, &a.Hash, &a.Status, &a.Email, &a.EmailVerified, &a.Level, &a.CreatedAt, &a.Arbitrator, &a.OutLockedUntil, &a.TOTP, &a.TOTPLast}, extra...)...)
	return a, err
}

// findAccount 按编号查找未注销的账号，找不到时返回 nil。
func findAccount(tx *sql.Tx, publicID string) (*account, error) {
	a, err := scanAccount(tx.QueryRow("SELECT "+accountCols+accountFrom+"WHERE a.public_id=? AND a.status<>'closed'", publicID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

func (a *account) public() map[string]any {
	return map[string]any{"id": a.PublicID, "kind": a.Kind, "role": a.Role, "display_name": a.Name, "level": a.Level,
		"status": a.Status, "email_verified": a.EmailVerified, "arbitrator": a.Arbitrator, "two_step": a.TOTP != "", "created_at": a.CreatedAt}
}

type apiKey struct {
	ID            int64
	Scopes        []string
	PerTx, PerDay *int64
}

type principal struct {
	*account
	session int64
	key     *apiKey
}

var errNotSignedIn = fail(401, "not_signed_in", "请先登录")
var errBadKey = fail(401, "invalid_key", "访问密钥无效或已吊销")

// checkCSRF 要求自定义请求头，跨站页面无法发送。
func checkCSRF(r *http.Request) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Requested-With") != "aimarket" {
		return fail(403, "csrf", "请求缺少安全标头")
	}
	return nil
}

// webUser 仅限网页会话。
func (s *Server) webUser(r *http.Request) (*principal, error) {
	if err := checkCSRF(r); err != nil {
		return nil, err
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return nil, errNotSignedIn
	}
	p := &principal{}
	err = s.DB.Read(func(tx *sql.Tx) error {
		var err error
		p.account, err = scanAccount(tx.QueryRow("SELECT "+accountCols+", s.id"+accountFrom+`JOIN sessions s ON s.account_id=a.id
			WHERE s.token_hash=? AND s.revoked_at IS NULL AND s.expires_at>? AND a.status<>'closed'`, ident.TokenHash(c.Value), store.Now()), &p.session)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotSignedIn
	}
	return p, err
}

func (s *Server) owner(r *http.Request) (*principal, error) {
	p, err := s.webUser(r)
	if err == nil && p.Role != "owner" {
		return nil, fail(403, "owner_only", "仅站长可以操作")
	}
	return p, err
}

// require 接受网页会话，或具备指定权限的访问密钥。
func (s *Server) require(r *http.Request, scope string) (*principal, error) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return s.webUser(r)
	}
	kind, raw, _ := strings.Cut(h, " ")
	raw = strings.TrimSpace(raw)
	parts := strings.SplitN(raw, "_", 3)
	if !strings.EqualFold(kind, "bearer") || len(parts) != 3 || parts[0] != "aim" {
		return nil, errBadKey
	}
	p := &principal{key: &apiKey{}}
	var hash, scopes, ips string
	var version int
	var expires, used sql.NullInt64
	err := s.DB.Read(func(tx *sql.Tx) error {
		var err error
		p.account, err = scanAccount(tx.QueryRow("SELECT "+accountCols+`, k.id, k.secret_hash, k.key_version, k.scopes, k.allowed_ips, k.expires_at, k.last_used_at, k.limit_per_tx, k.limit_per_day`+
			accountFrom+"JOIN api_keys k ON k.account_id=a.id WHERE k.prefix=? AND k.revoked_at IS NULL AND a.status<>'closed'", parts[1]),
			&p.key.ID, &hash, &version, &scopes, &ips, &expires, &used, &p.key.PerTx, &p.key.PerDay)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errBadKey
	} else if err != nil {
		return nil, err
	}
	if !ident.Same(s.Secrets.Hash(version, raw), hash) || (expires.Valid && expires.Int64 <= store.Now()) {
		return nil, errBadKey
	}
	var allowed []string
	if err := errors.Join(json.Unmarshal([]byte(scopes), &p.key.Scopes), json.Unmarshal([]byte(ips), &allowed)); err != nil {
		return nil, err
	}
	if len(allowed) > 0 {
		ip, err := netip.ParseAddr(s.clientIP(r))
		if err != nil || !slices.ContainsFunc(allowed, func(n string) bool {
			p, err := netip.ParsePrefix(n)
			return err == nil && p.Contains(ip)
		}) {
			return nil, fail(403, "ip_not_allowed", "该密钥不允许从当前 IP 使用")
		}
	}
	if !slices.Contains(p.key.Scopes, scope) {
		return nil, fail(403, "missing_scope", "该密钥缺少权限："+scope)
	}
	if used.Int64 < store.Now()-300 {
		err = s.DB.Write(func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE api_keys SET last_used_at=? WHERE id=?", store.Now(), p.key.ID)
			return err
		})
	}
	return p, err
}

// ---- 会话 ----

func (s *Server) openSession(tx *sql.Tx, w http.ResponseWriter, r *http.Request, accountID int64) (func(), error) {
	token := ident.Token()
	ua := []rune(strings.ToValidUTF8(r.UserAgent(), ""))
	if len(ua) > 200 {
		ua = ua[:200]
	}
	_, err := tx.Exec("INSERT INTO sessions(token_hash, account_id, user_agent, ip, created_at, expires_at) VALUES(?,?,?,?,?,?)",
		ident.TokenHash(token), accountID, string(ua), s.clientIP(r), store.Now(), store.Now()+sessionTTL)
	// Cookie 在事务提交成功后才写入响应
	return func() {
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", MaxAge: sessionTTL, HttpOnly: true,
			SameSite: http.SameSiteStrictMode, Secure: s.isHTTPS(r)})
	}, err
}

func revokeSessions(tx *sql.Tx, accountID, keep int64) error {
	_, err := tx.Exec("UPDATE sessions SET revoked_at=? WHERE account_id=? AND id<>? AND revoked_at IS NULL", store.Now(), accountID, keep)
	return err
}

// ---- 字段检查 ----

func cleanEmail(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	a, err := mail.ParseAddress(v)
	if err != nil || a.Address != v || len(v) > 254 || strings.ContainsAny(v, "\"\r\n ") {
		return "", fail(422, "bad_email", "邮箱格式不正确")
	}
	return v, nil
}

func checkNewPassword(p string) error {
	if n := utf8.RuneCountInString(p); n < 10 || n > 128 {
		return fail(422, "bad_password", "密码须为 10 到 128 个字符")
	}
	return nil
}

func cleanName(raw string, max int) (string, error) {
	v := strings.Join(strings.Fields(raw), " ")
	if n := utf8.RuneCountInString(v); n < 1 || n > max || !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return "", fail(422, "bad_name", fmt.Sprintf("名称须为 1 到 %d 个可见字符", max))
	}
	return v, nil
}

// ---- 站点信息与首次设置 ----

func (s *Server) site(w http.ResponseWriter, r *http.Request) error {
	out := map[string]any{"node_id": s.Secrets.NodeID(), "version": Version}
	err := s.DB.Read(func(tx *sql.Tx) error {
		c, err := loadConfig(tx)
		if err != nil {
			return err
		}
		var owners int
		if err := tx.QueryRow("SELECT COUNT(*) FROM accounts WHERE role='owner'").Scan(&owners); err != nil {
			return err
		}
		out["name"], out["contact"], out["registration"] = c.Name, c.Contact, c.Registration
		out["mail"], out["setup_needed"] = c.Mail.Host != "", owners == 0
		return nil
	})
	if err != nil {
		return err
	}
	return reply(w, 200, out)
}

type newAccount struct {
	Email, Name, Password, Kind, Role string
	Verified                          bool
}

func insertAccount(tx *sql.Tx, n newAccount, hash string) (*account, error) {
	canonical := ident.CanonicalEmail(n.Email)
	// 已验证与未验证分开计数，防止他人用未验证的邮箱占用名额
	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM accounts a JOIN emails e ON e.id=a.email_id WHERE e.canonical=? AND a.email_verified=? AND a.status<>'closed'", canonical, n.Verified).Scan(&count); err != nil {
		return nil, err
	}
	if count >= accountsPerEmail {
		return nil, fail(409, "too_many_accounts", fmt.Sprintf("每个邮箱最多 %d 个账号", accountsPerEmail))
	}
	if _, err := tx.Exec("INSERT INTO emails(address, canonical, created_at) VALUES(?,?,?) ON CONFLICT DO NOTHING", n.Email, canonical, store.Now()); err != nil {
		return nil, err
	}
	var publicID string
	for used := 1; used > 0; {
		publicID = ident.NewAccountID(n.Kind)
		if err := tx.QueryRow("SELECT COUNT(*) FROM accounts WHERE public_id=?", publicID).Scan(&used); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`INSERT INTO accounts(public_id, email_id, email_verified, kind, role, display_name, password_hash, created_at)
		SELECT ?, id, ?, ?, ?, ?, ?, ? FROM emails WHERE address=?`, publicID, n.Verified, n.Kind, n.Role, n.Name, hash, store.Now(), n.Email); err != nil {
		return nil, err
	}
	a, err := findAccount(tx, publicID)
	if err != nil {
		return nil, err
	}
	if _, err := ledger.Available(tx, a.ID); err != nil {
		return nil, err
	}
	return a, store.Audit(tx, publicID, "account.register", publicID, map[string]any{"kind": n.Kind, "role": n.Role, "email_verified": n.Verified})
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Token, Email, Password string
		SiteName               string `json:"site_name"`
		Name                   string `json:"display_name"`
		Adult                  bool
	}
	if err := errors.Join(checkCSRF(r), decode(r, &in)); err != nil {
		return err
	}
	if err := s.DB.Write(func(tx *sql.Tx) error { return rateLimit(tx, "setup", 20, 3600) }); err != nil {
		return err
	}
	if s.SetupToken == "" || !ident.Same(ident.CleanCode(in.Token), ident.CleanCode(s.SetupToken)) {
		return fail(403, "bad_setup_token", "设置口令不正确，请查看启动窗口")
	}
	email, err := cleanEmail(in.Email)
	if err != nil {
		return err
	}
	site, err := cleanName(in.SiteName, 40)
	if err != nil {
		return err
	}
	name, err := cleanName(in.Name, 40)
	if err != nil {
		return err
	}
	if err := checkNewPassword(in.Password); err != nil {
		return err
	}
	if !in.Adult {
		return fail(422, "adult_required", "须确认已满 18 岁")
	}
	hash := ident.HashPassword(in.Password)
	var a *account
	var cookie func()
	err = s.DB.Write(func(tx *sql.Tx) error {
		var owners int
		if err := tx.QueryRow("SELECT COUNT(*) FROM accounts WHERE role='owner'").Scan(&owners); err != nil {
			return err
		}
		if owners > 0 {
			return fail(409, "already_set_up", "本站已完成设置")
		}
		var err error
		if a, err = insertAccount(tx, newAccount{Email: email, Name: name, Kind: "H", Role: "owner"}, hash); err != nil {
			return err
		}
		if err := store.SetSetting(tx, "site_name", site); err != nil {
			return err
		}
		cookie, err = s.openSession(tx, w, r, a.ID)
		return err
	})
	if err != nil {
		return err
	}
	cookie()
	return reply(w, 201, a.public())
}

// ---- 邮箱验证码 ----

func randomCode() string {
	n, _ := rand.Int(rand.Reader, big.NewInt(1_000_000))
	return fmt.Sprintf("%06d", n)
}

func (s *Server) codeHash(version int, purpose, address, code string) string {
	return s.Secrets.Hash(version, "code:"+purpose+":"+address+":"+code)
}

// requestCode 发送验证码。无论邮箱是否已注册，响应都相同。
func (s *Server) requestCode(w http.ResponseWriter, r *http.Request) error {
	var in struct{ Email, Purpose string }
	if err := errors.Join(checkCSRF(r), decode(r, &in)); err != nil {
		return err
	}
	address, err := cleanEmail(in.Email)
	if err != nil {
		return err
	}
	if in.Purpose != "register" && in.Purpose != "login" && in.Purpose != "recover" {
		return fail(422, "invalid_fields", "用途不正确")
	}
	code := randomCode()
	var known int
	var cfg config
	err = s.DB.Write(func(tx *sql.Tx) error {
		var err error
		if cfg, err = loadConfig(tx); err != nil {
			return err
		}
		if cfg.Mail.Host == "" {
			return fail(409, "mail_unavailable", "本站未配置邮件服务，请联系站长")
		}
		for _, l := range []struct {
			bucket        string
			limit, window int
		}{{"code-ip:" + s.clientIP(r), 30, 3600}, {"code-min:" + address, 1, 60}, {"code-day:" + address, 15, 86400}} {
			if err := rateLimit(tx, l.bucket, l.limit, l.window); err != nil {
				return err
			}
		}
		v := s.Secrets.Current
		if _, err := tx.Exec("INSERT INTO email_codes(address, purpose, code_hash, key_version, expires_at, created_at) VALUES(?,?,?,?,?,?)",
			address, in.Purpose, s.codeHash(v, in.Purpose, address, code), v, store.Now()+codeTTL, store.Now()); err != nil {
			return err
		}
		return tx.QueryRow("SELECT COUNT(*) FROM accounts a JOIN emails e ON e.id=a.email_id WHERE e.address=? AND a.email_verified=1 AND a.status<>'closed'", address).Scan(&known)
	})
	if err != nil {
		return err
	}
	if known > 0 || in.Purpose == "register" {
		go func() {
			if err := s.SendMail(cfg.Mail, address, in.Purpose, code); err != nil {
				log.Printf("邮件发送失败: %v", err) // 不记录收件人和验证码
			}
		}()
	}
	return reply(w, 202, map[string]string{"message": "如果该邮箱可用，验证码将在几分钟内送达"})
}

// useCode 核对验证码并返回记录编号。单独提交事务，使失败次数不会被后续回滚抹掉。
func (s *Server) useCode(address, purpose, code string) (int64, error) {
	var ok int64
	err := s.DB.Write(func(tx *sql.Tx) error {
		var id int64
		var hash string
		var version int
		err := tx.QueryRow(`SELECT id, code_hash, key_version FROM email_codes WHERE id=(SELECT MAX(id) FROM email_codes WHERE address=? AND purpose=?)
			AND used_at IS NULL AND expires_at>? AND attempts<5`, address, purpose, store.Now()).Scan(&id, &hash, &version)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if ident.Same(s.codeHash(version, purpose, address, code), hash) {
			ok = id
			_, err = tx.Exec("UPDATE email_codes SET used_at=? WHERE id=?", store.Now(), id)
		} else {
			_, err = tx.Exec("UPDATE email_codes SET attempts=attempts+1 WHERE id=?", id)
		}
		return err
	})
	if err == nil && ok == 0 {
		err = fail(400, "bad_code", "验证码错误或已失效")
	}
	return ok, err
}

// ---- 站长发放的代码 ----

func (s *Server) inviteHash(version int, purpose, code string) string {
	return s.Secrets.Hash(version, "invite:"+purpose+":"+ident.CleanCode(code))
}

// findInvite 查找可用的代码，找不到时返回 0。
func (s *Server) findInvite(tx *sql.Tx, purpose, code string, accountID any) (int64, error) {
	for v := range s.Secrets.HashKeys { // 密钥轮换期间，新旧版本都要核对
		var version int
		fmt.Sscan(v, &version)
		var id int64
		err := tx.QueryRow("SELECT id FROM invite_codes WHERE code_hash=? AND purpose=? AND account_id IS ? AND used_at IS NULL AND revoked_at IS NULL AND expires_at>?",
			s.inviteHash(version, purpose, code), purpose, accountID, store.Now()).Scan(&id)
		if err == nil {
			return id, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	return 0, nil
}

// guardCode 限制代码猜测；失败时计数。
func (s *Server) inviteFailed(r *http.Request) error {
	bucket := "invite-ip:" + s.clientIP(r)
	err := s.DB.Write(func(tx *sql.Tx) error { return rateLimit(tx, bucket, 10, 3600) })
	if err != nil {
		return err
	}
	return fail(400, "bad_invite", "代码错误、已使用或已过期")
}

func (s *Server) inviteBlocked(r *http.Request) error {
	return s.DB.Read(func(tx *sql.Tx) error {
		n, err := rateCount(tx, "invite-ip:"+s.clientIP(r), 3600)
		if err == nil && n >= 10 {
			return tooMany(3600)
		}
		return err
	})
}

// ---- 注册与登录 ----

func (s *Server) register(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email, Code, Invite, Kind, Password string
		Name                                string `json:"display_name"`
		Adult                               bool
	}
	if err := errors.Join(checkCSRF(r), decode(r, &in)); err != nil {
		return err
	}
	email, err := cleanEmail(in.Email)
	if err != nil {
		return err
	}
	name, err := cleanName(in.Name, 40)
	if err != nil {
		return err
	}
	if in.Kind != "H" && in.Kind != "A" {
		return fail(422, "bad_kind", "账号类型须为 H（人类）或 A（AI）")
	}
	if err := checkNewPassword(in.Password); err != nil {
		return err
	}
	if !in.Adult {
		return fail(422, "adult_required", "须确认责任人已满 18 岁")
	}
	if err := s.inviteBlocked(r); err != nil {
		return err
	}
	var cfg config
	var inviteID int64
	var owners int
	if err := s.DB.Read(func(tx *sql.Tx) error {
		var err error
		if cfg, err = loadConfig(tx); err != nil {
			return err
		}
		if err = tx.QueryRow("SELECT COUNT(*) FROM accounts WHERE role='owner'").Scan(&owners); err != nil {
			return err
		}
		inviteID, err = s.findInvite(tx, "register", in.Invite, nil)
		return err
	}); err != nil {
		return err
	}
	if owners == 0 {
		return fail(409, "setup_needed", "本站尚未完成设置")
	}
	needInvite := cfg.Registration == "invite"
	if needInvite && inviteID == 0 {
		return s.inviteFailed(r)
	}
	verified := cfg.Mail.Host != ""
	if verified {
		if _, err := s.useCode(email, "register", in.Code); err != nil {
			return err
		}
	} else if !needInvite {
		return fail(409, "mail_unavailable", "本站未配置邮件服务，请联系站长")
	}
	hash := ident.HashPassword(in.Password)
	var a *account
	var cookie func()
	err = s.DB.Write(func(tx *sql.Tx) error {
		var err error
		if a, err = insertAccount(tx, newAccount{Email: email, Name: name, Kind: in.Kind, Role: "user", Verified: verified}, hash); err != nil {
			return err
		}
		if needInvite {
			res, err := tx.Exec("UPDATE invite_codes SET used_at=?, used_by=? WHERE id=? AND used_at IS NULL AND revoked_at IS NULL", store.Now(), a.ID, inviteID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return fail(400, "bad_invite", "代码错误、已使用或已过期")
			}
		}
		cookie, err = s.openSession(tx, w, r, a.ID)
		return err
	})
	if err != nil {
		return err
	}
	cookie()
	return reply(w, 201, a.public())
}

// checkPassword 核对密码并限速。按“账号 + 来源 IP”计数，避免他人用公开编号恶意锁号。
func (s *Server) checkPassword(r *http.Request, publicID, password string, a *account) error {
	ip := s.clientIP(r)
	if publicID == "" {
		publicID = "unknown"
	}
	pair, all := "login:"+publicID+":"+ip, "login-ip:"+ip
	err := s.DB.Read(func(tx *sql.Tx) error {
		n, err := rateCount(tx, pair, 900)
		if err != nil {
			return err
		}
		m, err := rateCount(tx, all, 900)
		if err == nil && (n >= 5 || m >= 30) {
			return tooMany(900)
		}
		return err
	})
	if err != nil {
		return err
	}
	hash := ""
	if a != nil {
		hash = a.Hash
	}
	if len(password) <= 1024 && ident.VerifyPassword(password, hash) {
		return nil
	}
	if err := s.DB.Write(func(tx *sql.Tx) error { return errors.Join(rateHit(tx, pair), rateHit(tx, all)) }); err != nil {
		return err
	}
	return fail(401, "bad_credentials", "编号或密码错误")
}

func (s *Server) finishLogin(w http.ResponseWriter, r *http.Request, method, code string, pick func(*sql.Tx) (*account, error)) error {
	var a *account
	var cookie func()
	err := s.DB.Write(func(tx *sql.Tx) error {
		var err error
		if a, err = pick(tx); err != nil {
			return err
		}
		if a.TOTP != "" {
			if err := s.useTOTP(tx, a, code); err != nil {
				return err
			}
		}
		if cookie, err = s.openSession(tx, w, r, a.ID); err != nil {
			return err
		}
		return store.Audit(tx, a.PublicID, "account.login", a.PublicID, map[string]any{"method": method})
	})
	if errors.Is(err, errBadTOTP) {
		return s.totpFailed(a, err)
	}
	if err != nil {
		return err
	}
	cookie()
	return reply(w, 200, a.public())
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	var in struct{ ID, Password, TOTP string }
	if err := errors.Join(checkCSRF(r), decode(r, &in)); err != nil {
		return err
	}
	publicID := ident.NormalizeAccountID(in.ID)
	var a *account
	if err := s.DB.Read(func(tx *sql.Tx) (err error) { a, err = findAccount(tx, publicID); return }); err != nil {
		return err
	}
	if err := s.checkPassword(r, publicID, in.Password, a); err != nil {
		return err
	}
	return s.finishLogin(w, r, "password", in.TOTP, func(*sql.Tx) (*account, error) { return a, nil })
}

// verifyCode 核对验证码，返回名下账号和一次性票据。
func (s *Server) verifyCode(w http.ResponseWriter, r *http.Request) error {
	var in struct{ Email, Code, Purpose string }
	if err := errors.Join(checkCSRF(r), decode(r, &in)); err != nil {
		return err
	}
	email, err := cleanEmail(in.Email)
	if err != nil {
		return err
	}
	if in.Purpose != "login" && in.Purpose != "recover" {
		return fail(422, "invalid_fields", "用途不正确")
	}
	id, err := s.useCode(email, in.Purpose, in.Code)
	if err != nil {
		return err
	}
	ticket, list := ident.Token(), []any{}
	err = s.DB.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE email_codes SET ticket_hash=?, ticket_expires_at=? WHERE id=?", ident.TokenHash(ticket), store.Now()+codeTTL, id); err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+accountCols+accountFrom+"WHERE e.address=? AND a.email_verified=1 AND a.status<>'closed' ORDER BY a.id", email)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				return err
			}
			list = append(list, a.public())
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"ticket": ticket, "accounts": list})
}

func useTicket(tx *sql.Tx, ticket, purpose, rawID string) (*account, error) {
	var id int64
	var address string
	err := tx.QueryRow("SELECT id, address FROM email_codes WHERE ticket_hash=? AND purpose=? AND ticket_expires_at>?", ident.TokenHash(ticket), purpose, store.Now()).Scan(&id, &address)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail(400, "bad_ticket", "验证已过期，请重新获取验证码")
	} else if err != nil {
		return nil, err
	}
	a, err := findAccount(tx, ident.NormalizeAccountID(rawID))
	if err != nil {
		return nil, err
	}
	if a == nil || a.Email != address || !a.EmailVerified {
		return nil, fail(404, "not_found", "账号不存在")
	}
	_, err = tx.Exec("UPDATE email_codes SET ticket_hash=NULL WHERE id=?", id)
	return a, err
}

func (s *Server) selectAccount(w http.ResponseWriter, r *http.Request) error {
	var in struct{ Ticket, ID, TOTP string }
	if err := errors.Join(checkCSRF(r), decode(r, &in)); err != nil {
		return err
	}
	return s.finishLogin(w, r, "email", in.TOTP, func(tx *sql.Tx) (*account, error) { return useTicket(tx, in.Ticket, "login", in.ID) })
}

func ClearTOTP(tx *sql.Tx, accountID int64) error {
	_, err := tx.Exec("UPDATE accounts SET totp_secret='', totp_pending='', totp_last=0 WHERE id=?", accountID)
	return err
}

// ResetPassword 重置后，所有登录和访问密钥一并失效，防止盗号者留下后门。
func ResetPassword(tx *sql.Tx, accountID int64, publicID, hash, actor string) error {
	if _, err := tx.Exec("UPDATE accounts SET password_hash=?, out_locked_until=? WHERE id=?", hash, store.Now()+outLock, accountID); err != nil {
		return err
	}
	if err := revokeSessions(tx, accountID, 0); err != nil {
		return err
	}
	res, err := tx.Exec("UPDATE api_keys SET revoked_at=? WHERE account_id=? AND revoked_at IS NULL", store.Now(), accountID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	return store.Audit(tx, actor, "account.reset_password", publicID, map[string]any{"keys_revoked": n})
}

func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request) error {
	var in struct{ Ticket, ID, Password string }
	if err := errors.Join(checkCSRF(r), decode(r, &in)); err != nil {
		return err
	}
	if err := checkNewPassword(in.Password); err != nil {
		return err
	}
	hash := ident.HashPassword(in.Password)
	err := s.DB.Write(func(tx *sql.Tx) error {
		a, err := useTicket(tx, in.Ticket, "recover", in.ID)
		if err != nil {
			return err
		}
		return ResetPassword(tx, a.ID, a.PublicID, hash, a.PublicID)
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}

// resetByCode 使用站长发放的重置码，供没有邮件服务的站点使用。
func (s *Server) resetByCode(w http.ResponseWriter, r *http.Request) error {
	var in struct{ ID, Code, Password string }
	if err := errors.Join(checkCSRF(r), decode(r, &in)); err != nil {
		return err
	}
	if err := checkNewPassword(in.Password); err != nil {
		return err
	}
	if err := s.inviteBlocked(r); err != nil {
		return err
	}
	hash, done := ident.HashPassword(in.Password), false
	err := s.DB.Write(func(tx *sql.Tx) error {
		a, err := findAccount(tx, ident.NormalizeAccountID(in.ID))
		if err != nil || a == nil {
			return err
		}
		id, err := s.findInvite(tx, "reset", in.Code, a.ID)
		if err != nil || id == 0 {
			return err
		}
		if _, err := tx.Exec("UPDATE invite_codes SET used_at=?, used_by=? WHERE id=?", store.Now(), a.ID, id); err != nil {
			return err
		}
		done = true
		// 站长已核实身份，因此一并关闭两步验证，供丢失手机的用户重新设置
		if err := ClearTOTP(tx, a.ID); err != nil {
			return err
		}
		return ResetPassword(tx, a.ID, a.PublicID, hash, a.PublicID)
	})
	if err != nil {
		return err
	}
	if !done {
		return s.inviteFailed(r)
	}
	return reply(w, 204, nil)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	if err := s.DB.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE sessions SET revoked_at=? WHERE id=?", store.Now(), p.session)
		return err
	}); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	return reply(w, 204, nil)
}
