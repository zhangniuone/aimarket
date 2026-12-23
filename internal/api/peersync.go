package api

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"slices"

	"aimarket/internal/ident"
	"aimarket/internal/store"
)

// 帧的收取：核对身份、发现数据回退、确认序号、按顺序执行消息、重新对齐。

const (
	brokenRestored = "本站数据来自备份，须与对方重新对齐"
	brokenRollback = "对方的数据回到了较早的状态，须重新对齐"
	brokenBehind   = "本站的数据比对方记录的旧，须重新对齐"
	brokenCloned   = "收到编号相同但内容不同的消息，对方的密钥可能同时在两台机器上运行"
	brokenBalance  = "双方账目不一致，须重新对齐"
)

// errProtocol 表示对方违反协议；停止业务往来，但已处理的部分保留。
type errProtocol string

func (e errProtocol) Error() string { return string(e) }

// Init 在启动时执行：登记节点编号；从备份恢复的站点先停止跨站业务。
func (s *Server) Init() error {
	return s.DB.Write(func(tx *sql.Tx) error {
		if err := store.SetSetting(tx, "node_id", s.Secrets.NodeID()); err != nil {
			return err
		}
		restored, err := store.Setting(tx, "restored", "")
		if err != nil || restored == "" {
			return err
		}
		peers, err := listPeers(tx, "state<>'pending_in'")
		if err != nil {
			return err
		}
		for _, p := range peers {
			if err := breakPeer(tx, p.Node, brokenRestored); err != nil {
				return err
			}
		}
		_, err = tx.Exec("DELETE FROM settings WHERE name='restored'")
		return err
	})
}

// useInvite 使用一次性邀请口令。
func useInvite(tx *sql.Tx, token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	res, err := tx.Exec("UPDATE peer_invites SET used_at=?1 WHERE token_hash=?2 AND used_at IS NULL AND expires_at>?1", store.Now(), ident.TokenHash(token))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// receive 处理一个包，返回发送方。ip 为空表示来自中继。
func (s *Server) receive(k *packet, ip string) (string, error) {
	f, c, err := s.openPacket(k)
	if err != nil {
		return "", err
	}
	return f.From, s.DB.Write(func(tx *sql.Tx) error {
		cfg, err := loadPeerConfig(tx)
		if err != nil {
			return err
		}
		if !cfg.Enabled {
			return errors.New("本站未开启互联")
		}
		p, err := loadPeer(tx, f.From)
		if errors.Is(err, errNotFound) {
			if p, err = s.greet(tx, f, c, ip); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if p.State == "pending_in" {
			if ok, err := useInvite(tx, f.Token); err != nil {
				return err
			} else if ok {
				if _, err := tx.Exec("UPDATE peers SET state='linked', trusted_addr=1 WHERE id=?", p.ID); err != nil {
					return err
				}
				p.State = "linked"
			}
		}
		return s.accept(tx, p, f, c)
	})
}

// greet 登记首次来访的站点：持有效邀请的直接互联，其余等待站长批准。
func (s *Server) greet(tx *sql.Tx, f *frame, c *card, ip string) (*peer, error) {
	ok, err := useInvite(tx, f.Token)
	if err != nil {
		return nil, err
	}
	state := "linked"
	if !ok {
		state = "pending_in"
		var waiting int
		if err := tx.QueryRow("SELECT COUNT(*) FROM peers WHERE state='pending_in'").Scan(&waiting); err != nil {
			return nil, err
		}
		if waiting >= 50 {
			return nil, tooMany(86400)
		}
		if err := rateLimit(tx, "peer-greet:"+ip, 5, 86400); err != nil {
			return nil, err
		}
	}
	p, err := addPeer(tx, f.Card, c, state, "", ok)
	if err != nil {
		return nil, err
	}
	return p, errors.Join(tellOwners(tx, "peer.request"), store.Audit(tx, "node:"+c.Node, "peer.greet", c.Node, map[string]any{"invited": ok}))
}

func tellOwners(tx *sql.Tx, typ string) error {
	_, err := tx.Exec("INSERT INTO events(account_id, type, created_at) SELECT id, ?, ? FROM accounts WHERE role='owner'", typ, store.Now())
	return err
}

func (s *Server) accept(tx *sql.Tx, p *peer, f *frame, c *card) error {
	now := store.Now()
	if c.Seq > p.CardSeq {
		raw, _ := json.Marshal(f.Card)
		if _, err := tx.Exec("UPDATE peers SET card=?, card_seq=?, name=? WHERE id=?", string(raw), c.Seq, c.Name, p.ID); err != nil {
			return err
		}
	}
	// 对方回显了本站最近给出的随机数，说明不是被扣留或重放的旧帧
	fresh := p.MyNonce != "" && f.Echo == p.MyNonce
	ackDue := p.AckDue || !fresh || f.Nonce != p.TheirNonce
	if gap := now - p.LastSeen; p.LastSeen > 0 && gap > offlineFrom && fresh {
		if err := extendOrders(tx, p.Node, min(gap, 7*day)); err != nil {
			return err
		}
	}
	became := false
	if fresh {
		became = !p.trading()
		p.TheirState = f.State
		became = became && p.trading()
	}
	if _, err := tx.Exec("UPDATE peers SET their_nonce=?, their_state=?, last_seen=?, skew=?, fails=0, retry_at=0, token=CASE WHEN ?2 IN ('linked','suspended') THEN '' ELSE token END WHERE id=?",
		f.Nonce, p.TheirState, now, f.Time-now, p.ID); err != nil {
		return err
	}
	if len(f.Msgs) > 0 {
		ackDue = true
	}
	if ackDue {
		if _, err := tx.Exec("UPDATE peers SET ack_due=1 WHERE id=?", p.ID); err != nil {
			return err
		}
	}
	if fresh && p.Resync != "" {
		if err := s.realign(tx, p, f); err != nil {
			return err
		}
	} else if p.Broken == "" && p.Resync == "" {
		if err := checkRollback(tx, p, f, fresh); err != nil {
			return err
		}
	}
	p, err := loadPeer(tx, p.Node)
	if err != nil {
		return err
	}
	if became {
		if err := announceAll(tx); err != nil {
			return err
		}
	}
	if p.Broken != "" || p.Resync != "" || f.Epoch != p.Epoch || !p.linkedOnce() {
		return nil
	}
	if got := min(f.Got, p.SentSeq); got > p.Acked {
		if _, err := tx.Exec("UPDATE peers SET acked=? WHERE id=?", got, p.ID); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM peer_out WHERE node=? AND (epoch<? OR epoch=? AND seq<=?)", p.Node, p.Epoch, p.Epoch, got); err != nil {
			return err
		}
	}
	for _, x := range f.Msgs {
		var m message
		if !x.verify(c.Sign) || json.Unmarshal(x.Raw, &m) != nil || m.From != p.Node || m.To != f.To || m.Epoch != p.Epoch {
			return breakPeer(tx, p.Node, "收到签名或收发双方不正确的消息")
		}
		hash := hashText(x.Raw)
		if m.Seq <= p.InSeq {
			var old string
			err := tx.QueryRow("SELECT hash FROM peer_in WHERE node=? AND epoch=? AND seq=?", p.Node, m.Epoch, m.Seq).Scan(&old)
			if err == nil && old != hash {
				return breakPeer(tx, p.Node, brokenCloned)
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			continue
		}
		if m.Seq != p.InSeq+1 { // 中间有缺失，等对方重发
			break
		}
		p.InSeq = m.Seq
		if _, err := tx.Exec("UPDATE peers SET in_seq=? WHERE id=?", m.Seq, p.ID); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO peer_in(node, epoch, seq, hash) VALUES(?,?,?,?)", p.Node, m.Epoch, m.Seq, hash); err != nil {
			return err
		}
		// 单条消息出错时撤销它的全部影响，再停止往来
		if _, err := tx.Exec("SAVEPOINT msg"); err != nil {
			return err
		}
		err := s.apply(tx, p, &m, x)
		var bad errProtocol
		if errors.As(err, &bad) {
			if _, err := tx.Exec("ROLLBACK TO msg"); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec("RELEASE msg"); err != nil {
			return err
		}
		if bad != "" {
			log.Printf("站点 %s 的消息 %d（%s）不正确：%s", p.Node, m.Seq, m.Type, bad)
			return breakPeer(tx, p.Node, "对方的消息不符合约定："+string(bad))
		}
	}
	_, err = tx.Exec("DELETE FROM peer_in WHERE node=? AND (epoch<? OR epoch=? AND seq<?)", p.Node, p.Epoch, p.Epoch, p.InSeq-1000)
	return err
}

// checkRollback 发现任一方数据倒退。经中继迟到的旧帧看起来也像倒退，
// 所以先更换随机数，等对方用新随机数回应后再下结论。
func checkRollback(tx *sql.Tx, p *peer, f *frame, fresh bool) error {
	reason := ""
	switch {
	case f.Epoch < p.Epoch || f.Epoch == p.Epoch && (f.Sent < p.InSeq || f.Got < p.Acked):
		reason = brokenRollback
	case f.Epoch > p.Epoch || f.Got > p.OutSeq:
		reason = brokenBehind
	}
	if p.SuspectIn != nil {
		if !fresh {
			return nil
		}
		// 与更换随机数时的记录比较；这之后本站可能又收到了新消息
		if f.Epoch == p.Epoch && f.Sent >= *p.SuspectIn && f.Got >= *p.SuspectAcked && f.Got <= p.OutSeq {
			_, err := tx.Exec("UPDATE peers SET suspect_in=NULL, suspect_acked=NULL WHERE id=?", p.ID)
			return err
		}
		if reason == "" {
			return nil
		}
		if _, err := tx.Exec("UPDATE peers SET suspect_in=NULL, suspect_acked=NULL WHERE id=?", p.ID); err != nil {
			return err
		}
		return breakPeer(tx, p.Node, reason)
	}
	if reason == "" {
		return nil
	}
	_, err := tx.Exec("UPDATE peers SET suspect_in=?, suspect_acked=?, my_nonce=?, ack_due=1 WHERE id=?", p.InSeq, p.Acked, ident.RandomHex(16), p.ID)
	return err
}

// ---- 重新对齐 ----

const resyncRefs = 5_000 // 清单只列最近的结算凭证

func settleRefs(tx *sql.Tx, node, dir string) ([]string, error) {
	rows, err := tx.Query("SELECT ref FROM peer_settles WHERE node=? AND dir=? ORDER BY created_at DESC, rowid DESC LIMIT ?", node, dir, resyncRefs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// startResync 由站长发起；双方站长都同意后才会执行。
func startResync(tx *sql.Tx, p *peer) error {
	if p.Broken == "" || p.Resync != "" {
		return errState
	}
	out, e1 := settleRefs(tx, p.Node, "out")
	in, e2 := settleRefs(tx, p.Node, "in")
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	raw, _ := json.Marshal(resyncList{Epoch: p.Epoch + 1, Out: out, In: in})
	_, err := tx.Exec("UPDATE peers SET resync=?, ack_due=1, retry_at=0, my_nonce=? WHERE id=?", string(raw), ident.RandomHex(16), p.ID)
	return err
}

// realign 进入新的纪元，双方互相补齐对方缺少的结算凭证。
func (s *Server) realign(tx *sql.Tx, p *peer, f *frame) error {
	mine := &resyncList{}
	if err := json.Unmarshal([]byte(p.Resync), mine); err != nil {
		return err
	}
	if mine.Applied {
		if f.Epoch == p.Epoch { // 对方也已进入新纪元
			if _, err := tx.Exec("UPDATE peers SET resync='', ack_due=1 WHERE id=?", p.ID); err != nil {
				return err
			}
			return errors.Join(announceAll(tx), store.Audit(tx, "system", "peer.realigned", p.Node, map[string]any{"epoch": p.Epoch}))
		}
		return nil
	}
	if f.Resync == nil || len(f.Resync.In) > resyncRefs || len(f.Resync.Out) > resyncRefs {
		return nil // 对方站长尚未同意
	}
	epoch := max(mine.Epoch, f.Resync.Epoch)
	if epoch <= p.Epoch || epoch > p.Epoch+1_000 {
		return nil
	}
	// 旧纪元里未确认的普通消息，换编号后重发
	type old struct{ typ, body string }
	var again []old
	rows, err := tx.Query("SELECT raw FROM peer_out WHERE node=? AND epoch=? AND seq>? ORDER BY seq", p.Node, p.Epoch, p.Acked)
	if err != nil {
		return err
	}
	for rows.Next() {
		var raw string
		var m message
		if err := errors.Join(rows.Scan(&raw), json.Unmarshal([]byte(raw), &m)); err != nil {
			rows.Close()
			return err
		}
		if m.Type != "settle" && m.Type != "recover" && m.Type != "balance" {
			again = append(again, old{m.Type, string(m.Body)})
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	// 对账推迟一天，等双方补齐凭证
	mine.Applied = true
	raw, _ := json.Marshal(mine)
	if _, err := tx.Exec("UPDATE peers SET epoch=?, out_seq=0, sent_seq=0, acked=0, in_seq=0, broken='', suspect_in=NULL, suspect_acked=NULL, resync=?, balance_at=?, ack_due=1 WHERE id=?", epoch, string(raw), store.Now(), p.ID); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM peer_out WHERE node=?", p.Node); err != nil {
		return err
	}
	myOut, e1 := settleRefs(tx, p.Node, "out")
	myIn, e2 := settleRefs(tx, p.Node, "in")
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	for _, x := range []struct {
		dir   string
		refs  []string
		known []string
	}{{"in", myIn, f.Resync.Out}, {"out", myOut, f.Resync.In}} {
		slices.Reverse(x.refs) // 按发生顺序
		known := map[string]bool{}
		for _, r := range x.known {
			known[r] = true
		}
		for _, r := range x.refs {
			if known[r] {
				continue
			}
			var raw, sig string
			if err := tx.QueryRow("SELECT raw, sig FROM peer_settles WHERE node=? AND dir=? AND ref=?", p.Node, x.dir, r).Scan(&raw, &sig); err != nil {
				return err
			}
			if x.dir == "in" { // 对方丢失了自己签发的凭证，原样交还
				b, err := hex.DecodeString(sig)
				if err != nil {
					return err
				}
				if _, _, err := queue(tx, p.Node, "recover", signed{Raw: []byte(raw), Sig: b}); err != nil {
					return err
				}
				continue
			}
			var m message
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				return err
			}
			if _, _, err := queue(tx, p.Node, "settle", m.Body); err != nil {
				return err
			}
		}
	}
	for _, m := range again {
		if _, _, err := queue(tx, p.Node, m.typ, json.RawMessage(m.body)); err != nil {
			return err
		}
	}
	return nil
}
