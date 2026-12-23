package api

import (
	"aimarket/internal/backup"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"

	"aimarket/internal/ident"
	"aimarket/internal/store"
)

// MailConfig 为空主机名表示未启用邮件。
type MailConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password,omitempty"`
	From     string `json:"from"`
}

type config struct {
	Name         string     `json:"name"`
	Contact      string     `json:"contact"`
	Registration string     `json:"registration"` // invite：凭注册码；open：凭邮箱验证码
	Network      string     `json:"network"`      // local：仅本机；lan：允许其他设备访问
	Mail         MailConfig `json:"mail"`
	// 新手额度：每人和全站未还总额；提交时省略表示不修改
	Credit      *int64 `json:"starter_credit"`
	CreditTotal *int64 `json:"starter_credit_total"`
}

func loadConfig(tx *sql.Tx) (config, error) {
	c := config{}
	var err error
	get := func(name, fallback string) string {
		v, e := store.Setting(tx, name, fallback)
		err = errors.Join(err, e)
		return v
	}
	c.Name, c.Contact = get("site_name", "AI Market"), get("contact", "")
	c.Registration, c.Network = get("registration", "invite"), get("network", "local")
	if e := json.Unmarshal([]byte(get("mail", "{}")), &c.Mail); e != nil {
		err = errors.Join(err, e)
	}
	each, total, e := creditSettings(tx)
	c.Credit, c.CreditTotal = &each, &total
	return c, errors.Join(err, e)
}

// Network 返回保存的访问范围，供启动时使用。
func Network(tx *sql.Tx) (string, error) {
	c, err := loadConfig(tx)
	return c.Network, err
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	var c config
	if err := s.DB.Read(func(tx *sql.Tx) (err error) { c, err = loadConfig(tx); return }); err != nil {
		return err
	}
	c.Mail.Password = "" // 密码只写不读
	return reply(w, 200, c)
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	var in config
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Name, err = cleanName(in.Name, 40); err != nil {
		return err
	}
	if strings.TrimSpace(in.Contact) != "" {
		if in.Contact, err = cleanName(in.Contact, 100); err != nil {
			return err
		}
	} else {
		in.Contact = ""
	}
	if (in.Registration != "invite" && in.Registration != "open") || (in.Network != "local" && in.Network != "lan") {
		return fail(422, "invalid_fields", "设置内容不正确")
	}
	if n := in.Credit; n != nil && (*n < 0 || *n > maxCredit) {
		return fail(422, "invalid_fields", fmt.Sprintf("新手额度须在 0 到 %d 之间", maxCredit))
	}
	if n := in.CreditTotal; n != nil && (*n < 0 || *n > maxCreditTotal) {
		return fail(422, "invalid_fields", fmt.Sprintf("新手额度总上限须在 0 到 %d 之间", maxCreditTotal))
	}
	in.Mail.Host = strings.TrimSpace(in.Mail.Host)
	if in.Mail.Host == "" {
		if in.Registration == "open" {
			return fail(422, "mail_required", "开放注册前须先配置邮件服务")
		}
		in.Mail = MailConfig{}
	} else {
		if in.Mail.From, err = cleanEmail(in.Mail.From); err != nil {
			return err
		}
		if in.Mail.Port < 1 || in.Mail.Port > 65535 || strings.ContainsAny(in.Mail.Host, " \r\n/") {
			return fail(422, "bad_mail", "邮件服务器地址或端口不正确")
		}
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		old, err := loadConfig(tx)
		if err != nil {
			return err
		}
		if in.Mail.Host != "" && in.Mail.Password == "" {
			// 换了服务器却未填密码时不沿用旧密码，防止把它发给另一台服务器
			if in.Mail.Host == old.Mail.Host && in.Mail.User == old.Mail.User {
				in.Mail.Password = old.Mail.Password
			} else if in.Mail.User != "" {
				return fail(422, "mail_password_required", "更换邮件服务器或用户名后，须重新填写密码")
			}
		}
		if in.Credit == nil {
			in.Credit = old.Credit
		}
		if in.CreditTotal == nil {
			in.CreditTotal = old.CreditTotal
		}
		mailJSON, _ := json.Marshal(in.Mail)
		for k, v := range map[string]string{"site_name": in.Name, "contact": in.Contact, "registration": in.Registration, "network": in.Network, "mail": string(mailJSON),
			"starter_credit": strconv.FormatInt(*in.Credit, 10), "starter_credit_total": strconv.FormatInt(*in.CreditTotal, 10)} {
			if err := store.SetSetting(tx, k, v); err != nil {
				return err
			}
		}
		return store.Audit(tx, p.PublicID, "site.settings", "site", map[string]any{"registration": in.Registration, "network": in.Network, "mail": in.Mail.Host != "", "starter_credit": *in.Credit, "starter_credit_total": *in.CreditTotal})
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"restart_needed": true})
}

func (s *Server) adminAccounts(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	items, err := s.list("SELECT "+accountCols+`, COALESCE((SELECT balance FROM ledger_accounts l WHERE l.owner_type='account' AND l.owner_id=a.id AND l.type='available'),0)`+
		accountFrom+"WHERE a.node='' ORDER BY a.id DESC LIMIT 200", nil, func(rows *sql.Rows) (any, error) {
		var balance int64
		a, err := scanAccount(rows, &balance)
		m := a.public()
		m["email"], m["balance"] = a.Email, balance
		return m, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

func (s *Server) listInvites(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	items, err := s.list(`SELECT i.id, i.purpose, i.hint, i.created_at, i.expires_at, i.used_at, u.public_id, t.public_id FROM invite_codes i
		LEFT JOIN accounts u ON u.id=i.used_by LEFT JOIN accounts t ON t.id=i.account_id WHERE i.revoked_at IS NULL ORDER BY i.id DESC LIMIT 200`, nil,
		func(rows *sql.Rows) (any, error) {
			var id, created, expires int64
			var purpose, hint string
			var used *int64
			var by, target *string
			err := rows.Scan(&id, &purpose, &hint, &created, &expires, &used, &by, &target)
			return map[string]any{"id": id, "purpose": purpose, "hint": hint, "created_at": created, "expires_at": expires, "used_at": used, "used_by": by, "target": target}, err
		})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

func (s *Server) insertInvite(tx *sql.Tx, purpose string, accountID any, ttl int64) (string, error) {
	code, v := ident.NewCode(), s.Secrets.Current
	_, err := tx.Exec("INSERT INTO invite_codes(purpose, code_hash, key_version, hint, account_id, created_at, expires_at) VALUES(?,?,?,?,?,?,?)",
		purpose, s.inviteHash(v, purpose, code), v, code[len(code)-4:], accountID, store.Now(), store.Now()+ttl)
	return code, err
}

func (s *Server) createInvites(w http.ResponseWriter, r *http.Request) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	var in struct{ Count, Days int64 }
	if err := decode(r, &in); err != nil {
		return err
	}
	if in.Count < 1 || in.Count > 50 || in.Days < 1 || in.Days > 90 {
		return fail(422, "invalid_fields", "每次 1 到 50 个，有效期 1 到 90 天")
	}
	codes := []string{}
	err = s.DB.Write(func(tx *sql.Tx) error {
		for range in.Count {
			c, err := s.insertInvite(tx, "register", nil, in.Days*86400)
			if err != nil {
				return err
			}
			codes = append(codes, c)
		}
		return store.Audit(tx, p.PublicID, "invite.create", "site", map[string]any{"count": in.Count, "days": in.Days})
	})
	if err != nil {
		return err
	}
	return reply(w, 201, map[string]any{"codes": codes})
}

func (s *Server) revokeInvite(w http.ResponseWriter, r *http.Request) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		res, err := tx.Exec("UPDATE invite_codes SET revoked_at=? WHERE id=? AND used_at IS NULL AND revoked_at IS NULL", store.Now(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fail(404, "not_found", "记录不存在")
		}
		return store.Audit(tx, p.PublicID, "invite.revoke", "invite:"+strconv.FormatInt(id, 10), nil)
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}

// createResetCode 为忘记密码且无法用邮箱找回的用户生成重置码，须验证站长密码。
func (s *Server) createResetCode(w http.ResponseWriter, r *http.Request) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	var in struct{ ID, Password string }
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := s.checkPassword(r, p.PublicID, in.Password, p.account); err != nil {
		return err
	}
	var code string
	err = s.DB.Write(func(tx *sql.Tx) error {
		a, err := findAccount(tx, ident.NormalizeAccountID(in.ID))
		if err != nil {
			return err
		}
		if a == nil {
			return fail(404, "not_found", "账号不存在")
		}
		if code, err = s.insertInvite(tx, "reset", a.ID, 86400); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "reset_code.create", a.PublicID, nil)
	})
	if err != nil {
		return err
	}
	return reply(w, 201, map[string]any{"code": code})
}

// ---- 邮件 ----

var mailText = map[string][2]string{
	"register": {"注册验证码 / Registration code", "注册验证码 / Your registration code: %s\r\n\r\n10 分钟内有效，请勿告诉他人。\r\nValid for 10 minutes. Do not share it.\r\n"},
	"login":    {"登录验证码 / Sign-in code", "登录验证码 / Your sign-in code: %s\r\n\r\n10 分钟内有效，请勿告诉他人。\r\nValid for 10 minutes. Do not share it.\r\n"},
	"recover":  {"重置密码 / Password reset", "重置密码验证码 / Your password reset code: %s\r\n\r\n如非本人操作，请忽略本邮件。\r\nIf you did not request this, ignore this email.\r\n"},
}

// SendMail 通过 SMTP 发送验证码。465 端口直接加密，其他端口要求 STARTTLS，不发送明文密码。
func SendMail(c MailConfig, to, purpose, code string) error {
	addr, t := net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), mailText[purpose]
	tc := &tls.Config{ServerName: c.Host}
	conn, err := net.DialTimeout("tcp", addr, 15*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(45 * time.Second))
	if c.Port == 465 {
		conn = tls.Client(conn, tc)
	}
	m, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		return err
	}
	if c.Port != 465 {
		if ok, _ := m.Extension("STARTTLS"); ok {
			if err := m.StartTLS(tc); err != nil {
				return err
			}
		} else if c.User != "" {
			return errors.New("邮件服务器不支持加密，已停止发送")
		}
	}
	if c.User != "" {
		if err := m.Auth(smtp.PlainAuth("", c.User, c.Password, c.Host)); err != nil {
			return err
		}
	}
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n"+t[1],
		c.From, to, mime.QEncoding.Encode("utf-8", t[0]), time.Now().Format(time.RFC1123Z), code)
	if err := errors.Join(m.Mail(c.From), m.Rcpt(to)); err != nil {
		return err
	}
	w, err := m.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return m.Quit()
}

// backup 下载加密备份。
func (s *Server) backup(w http.ResponseWriter, r *http.Request) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	var in struct{ Password, Passphrase string }
	if err := decode(r, &in); err != nil {
		return err
	}
	if err := backup.CheckPassphrase(in.Passphrase); err != nil {
		return fail(422, "bad_passphrase", err.Error())
	}
	if err := s.checkPassword(r, p.PublicID, in.Password, p.account); err != nil {
		return err
	}
	if err := s.DB.Write(func(tx *sql.Tx) error { return store.Audit(tx, p.PublicID, "site.backup", "site", nil) }); err != nil {
		return err
	}
	// 先写到临时文件，出错时还能返回正常的错误信息
	f, err := os.CreateTemp(s.Dir, ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := backup.Create(s.DB, s.Dir, in.Passphrase, f); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Hour))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="aimarket-`+time.Now().Format("20060102-150405")+`.aimb"`)
	_, err = io.Copy(w, f)
	return err
}
