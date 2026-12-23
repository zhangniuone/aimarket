package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"aimarket/internal/ident"
	"aimarket/internal/store"
)

// Webhook 把事件推送到用户的网址。按编号顺序送达，失败时重试；连续失败 3 天后停用。

const webhooksPerAccount = 3

func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	items, err := s.list("SELECT id, url, error, disabled, created_at FROM webhooks WHERE account_id=? ORDER BY id", []any{p.ID}, func(rows *sql.Rows) (any, error) {
		var id, at int64
		var u, problem string
		var disabled bool
		err := rows.Scan(&id, &u, &problem, &disabled, &at)
		return map[string]any{"id": id, "url": u, "error": problem, "disabled": disabled, "created_at": at}, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

func (s *Server) createWebhook(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	var in struct{ URL string }
	if err := decode(r, &in); err != nil {
		return err
	}
	u, err := url.Parse(in.URL)
	if err != nil || u.Scheme != "https" && !(s.Loopback && u.Scheme == "http") || u.Host == "" || u.User != nil || len(in.URL) > 500 || !s.Loopback && privateURL(u.Scheme+"://"+u.Host) {
		return fail(422, "bad_webhook", "网址须以 https:// 开头，且能从公网访问")
	}
	secret := ident.Token()
	if err := s.DB.Write(func(tx *sql.Tx) error {
		var count int
		var last int64
		if err := errors.Join(tx.QueryRow("SELECT COUNT(*) FROM webhooks WHERE account_id=?", p.ID).Scan(&count),
			tx.QueryRow("SELECT COALESCE(MAX(id),0) FROM events").Scan(&last)); err != nil {
			return err
		}
		if count >= webhooksPerAccount {
			return fail(409, "too_many_webhooks", fmt.Sprintf("最多登记 %d 个网址", webhooksPerAccount))
		}
		_, err := tx.Exec("INSERT INTO webhooks(account_id, url, secret, cursor, created_at) VALUES(?,?,?,?,?)", p.ID, u.String(), secret, last, store.Now())
		return err
	}); err != nil {
		return err
	}
	return reply(w, 201, map[string]any{"secret": secret})
}

func (s *Server) deleteWebhook(w http.ResponseWriter, r *http.Request) error {
	p, err := s.webUser(r)
	if err != nil {
		return err
	}
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := s.DB.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM webhooks WHERE id=? AND account_id=?", id, p.ID)
		return err
	}); err != nil {
		return err
	}
	return reply(w, 204, nil)
}

type hook struct {
	id, account, cursor, fails, since int64
	url, secret                       string
}

func (s *Server) runWebhooks(ctx context.Context) {
	for pause(ctx, 3*time.Second) {
		if err := s.pushEvents(ctx); err != nil && ctx.Err() == nil {
			log.Println("推送事件失败：", err)
		}
	}
}

// pushEvents 向每个有新事件的网址推送，最多同时 8 个。
func (s *Server) pushEvents(ctx context.Context) error {
	rows, err := s.list(`SELECT id, account_id, cursor, fails, COALESCE(failing_since,0), url, secret FROM webhooks w WHERE disabled=0 AND retry_at<=?
		AND EXISTS (SELECT 1 FROM events e WHERE e.account_id=w.account_id AND e.id>w.cursor) LIMIT 200`, []any{store.Now()}, func(rows *sql.Rows) (any, error) {
		h := &hook{}
		return h, rows.Scan(&h.id, &h.account, &h.cursor, &h.fails, &h.since, &h.url, &h.secret)
	})
	if err != nil {
		return err
	}
	slots, done := make(chan struct{}, 8), make(chan error)
	for _, x := range rows {
		go func() {
			slots <- struct{}{}
			err := s.pushTo(ctx, x.(*hook))
			<-slots
			done <- err
		}()
	}
	for range rows {
		err = errors.Join(err, <-done)
	}
	return err
}

func (s *Server) pushTo(ctx context.Context, h *hook) error {
	events, err := s.list(eventQuery, []any{h.account, h.cursor, 20}, scanEvent)
	if err != nil {
		return err
	}
	for _, e := range events {
		body, _ := json.Marshal(e)
		if err := s.push(ctx, h, body); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if h.since == 0 {
				h.since = store.Now()
			}
			return s.DB.Write(func(tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE webhooks SET fails=fails+1, retry_at=?, failing_since=?, error=?, disabled=? WHERE id=?",
					store.Now()+backoff(h.fails), h.since, limitText(err.Error(), 200), store.Now()-h.since > 3*day, h.id)
				return err
			})
		}
		h.cursor, _ = strconv.ParseInt(e.(map[string]any)["id"].(string), 10, 64)
		h.since = 0
		if err := s.DB.Write(func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE webhooks SET cursor=?, fails=0, retry_at=0, failing_since=NULL, error='' WHERE id=?", h.cursor, h.id)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func webhookSignature(secret, at string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	io.WriteString(m, at+".")
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func (s *Server) push(ctx context.Context, h *hook, body []byte) error {
	r, err := http.NewRequestWithContext(ctx, "POST", h.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	at := strconv.FormatInt(store.Now(), 10)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", "aimarket")
	r.Header.Set("X-Aimarket-Timestamp", at)
	r.Header.Set("X-Aimarket-Signature", webhookSignature(h.secret, at, body))
	res, err := s.client(false, 15*time.Second).Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("对方返回 %d", res.StatusCode)
	}
	return nil
}
