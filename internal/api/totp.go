package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"aimarket/internal/ident"
	"aimarket/internal/store"
)

var errBadTOTP = fail(401, "bad_two_step", "两步验证码不正确或已用过")
var errNeedTOTP = fail(401, "two_step_required", "请输入两步验证码")

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// totpAt 按 RFC 6238 计算验证码：SHA-1、30 秒、6 位，通用验证器均支持。
func totpAt(secret string, step int64) string {
	key, _ := b32.DecodeString(secret)
	m := hmac.New(sha1.New, key)
	binary.Write(m, binary.BigEndian, step)
	h := m.Sum(nil)
	o := h[19] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[o:])&0x7fffffff)%1_000_000)
}

// totpStep 返回匹配的时间片（允许前后误差 30 秒），不匹配时返回 0。
func totpStep(secret, code string, last int64) int64 {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	now := store.Now() / 30
	for _, step := range []int64{now - 1, now, now + 1} {
		if step > last && ident.Same(totpAt(secret, step), code) {
			return step
		}
	}
	return 0
}

func (s *Server) useTOTP(tx *sql.Tx, a *account, code string) error {
	if code == "" {
		return errNeedTOTP
	}
	if n, err := rateCount(tx, ref("totp", a.ID), 900); err != nil {
		return err
	} else if n >= 10 {
		return tooMany(900)
	}
	step := totpStep(a.TOTP, code, a.TOTPLast)
	if step == 0 {
		return errBadTOTP
	}
	_, err := tx.Exec("UPDATE accounts SET totp_last=? WHERE id=?", step, a.ID)
	return err
}

// totpFailed 另开事务计数，因为登录事务已经回滚。
func (s *Server) totpFailed(a *account, err error) error {
	if e := s.DB.Write(func(tx *sql.Tx) error { return rateHit(tx, ref("totp", a.ID)) }); e != nil {
		return e
	}
	return err
}

type totpInput struct{ Password, Code string }

func (s *Server) totpUser(r *http.Request) (*principal, *totpInput, error) {
	p, err := s.webUser(r)
	if err != nil {
		return nil, nil, err
	}
	in := &totpInput{}
	if err := decode(r, in); err != nil {
		return nil, nil, err
	}
	return p, in, s.checkPassword(r, p.PublicID, in.Password, p.account)
}

func (s *Server) setupTOTP(w http.ResponseWriter, r *http.Request) error {
	p, _, err := s.totpUser(r)
	if err != nil {
		return err
	}
	if p.TOTP != "" {
		return errState
	}
	b := make([]byte, 20)
	rand.Read(b)
	secret := b32.EncodeToString(b)
	name := ""
	err = s.DB.Write(func(tx *sql.Tx) error {
		c, err := loadConfig(tx)
		name = c.Name
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE accounts SET totp_pending=? WHERE id=?", secret, p.ID)
		return err
	})
	if err != nil {
		return err
	}
	uri := "otpauth://totp/" + url.PathEscape(name+":"+p.PublicID) + "?" + url.Values{"secret": {secret}, "issuer": {name}}.Encode()
	return reply(w, 200, map[string]any{"secret": secret, "uri": uri})
}

func (s *Server) enableTOTP(w http.ResponseWriter, r *http.Request) error {
	p, in, err := s.totpUser(r)
	if err != nil {
		return err
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		var pending string
		if err := tx.QueryRow("SELECT totp_pending FROM accounts WHERE id=? AND totp_secret=''", p.ID).Scan(&pending); err != nil {
			return errState
		}
		step := int64(0)
		if pending != "" {
			step = totpStep(pending, in.Code, 0)
		}
		if step == 0 {
			return errBadTOTP
		}
		if _, err := tx.Exec("UPDATE accounts SET totp_secret=totp_pending, totp_pending='', totp_last=? WHERE id=?", step, p.ID); err != nil {
			return err
		}
		if err := revokeSessions(tx, p.ID, p.session); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "account.two_step", p.PublicID, map[string]any{"enabled": true})
	})
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}

func (s *Server) disableTOTP(w http.ResponseWriter, r *http.Request) error {
	p, in, err := s.totpUser(r)
	if err != nil {
		return err
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		if p.TOTP == "" {
			return errState
		}
		if err := s.useTOTP(tx, p.account, in.Code); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE accounts SET totp_secret='', totp_last=0 WHERE id=?", p.ID); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "account.two_step", p.PublicID, map[string]any{"enabled": false})
	})
	if err == errBadTOTP {
		return s.totpFailed(p.account, err)
	}
	if err != nil {
		return err
	}
	return reply(w, 204, nil)
}
