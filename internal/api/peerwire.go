package api

import (
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"aimarket/internal/ident"
	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

// 节点间通信的格式。
//
// 名片：节点签名的公开资料。
// 消息：按“节点 + 纪元 + 序号”编号的业务内容，逐条签名，可以单独作为凭证。
// 帧：  一次传输，含名片、确认号和若干消息，整体签名。
// 包：  加密后的帧。中继只能看到收件节点。

const (
	maxPacket   = 1 << 20
	maxMessage  = 400 << 10
	crossMax    = smallOrder // 跨站订单上限，因此不涉及保证金
	offlineFrom = hour       // 这么久没有收到对方消息，视为离线
)

type signed struct {
	Raw []byte `json:"raw"`
	Sig []byte `json:"sig"`
}

type card struct {
	Node   string   `json:"node"`
	Sign   []byte   `json:"sign"`
	Box    []byte   `json:"box"`
	Name   string   `json:"name"`
	Addrs  []string `json:"addrs"`
	Relays []string `json:"relays"`
	Seq    int64    `json:"seq"`
	Expire int64    `json:"expire"`
}

type message struct {
	From  string          `json:"from"`
	To    string          `json:"to"`
	Epoch int64           `json:"epoch"`
	Seq   int64           `json:"seq"`
	Type  string          `json:"type"`
	At    int64           `json:"at"`
	Body  json.RawMessage `json:"body"`
}

type frame struct {
	From   string      `json:"from"`
	To     string      `json:"to"`
	Card   signed      `json:"card"`
	State  string      `json:"state"` // 发送方如何看待这段关系
	Token  string      `json:"token,omitempty"`
	Epoch  int64       `json:"epoch"`
	Sent   int64       `json:"sent"` // 已用到的最大序号
	Got    int64       `json:"got"`  // 已连续收到的最大序号
	Nonce  string      `json:"nonce"`
	Echo   string      `json:"echo"`
	Msgs   []signed    `json:"msgs,omitempty"`
	Resync *resyncList `json:"resync,omitempty"`
	Time   int64       `json:"time"`
}

// resyncList 是重新对齐时交换的结算凭证清单。
type resyncList struct {
	Epoch int64    `json:"epoch"`
	Out   []string `json:"out"`
	In    []string `json:"in"`
	// Applied 表示本站已进入新纪元，等对方跟上
	Applied bool `json:"applied"`
}

type packet struct {
	V    int    `json:"v"`
	To   string `json:"to"`
	Eph  []byte `json:"eph"`
	Data []byte `json:"data"`
}

func (s *Server) sign(raw []byte) signed {
	return signed{raw, ed25519.Sign(s.Secrets.SignKey(), raw)}
}

func (x signed) verify(key []byte) bool {
	return len(key) == ed25519.PublicKeySize && ed25519.Verify(key, x.Raw, x.Sig)
}

// openCard 核对名片：节点编号必须由其中的公钥得出。
func openCard(x signed) (*card, error) {
	c := &card{}
	if json.Unmarshal(x.Raw, c) != nil || !x.verify(c.Sign) || ident.NodeIDFor(c.Sign) != c.Node || len(c.Box) != 32 {
		return nil, errors.New("名片无效")
	}
	name, err := cleanName(c.Name, 40)
	if err != nil || len(c.Addrs) > 8 || len(c.Relays) > 4 {
		return nil, errors.New("名片内容不正确")
	}
	c.Name = name
	for _, a := range append(slices.Clone(c.Addrs), c.Relays...) {
		if _, err := cleanURL(a); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// cleanURL 只接受不带路径和账号信息的 http(s) 地址。
func cleanURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || len(raw) > 200 {
		return "", fail(422, "bad_address", "站点地址不正确，应类似 https://example.com")
	}
	return u.String(), nil
}

// ---- 设置 ----

type peerConfig struct {
	Enabled     bool     `json:"enabled"`
	PublicURL   string   `json:"public_url"`  // 其他站点能直接访问的地址；内网站点留空
	Relays      []string `json:"relays"`      // 本站使用的中继
	Relay       bool     `json:"relay"`       // 为他人做中继
	RelayOpen   bool     `json:"relay_open"`  // 中继也服务未互联的站点
	Directory   bool     `json:"directory"`   // 为他人做目录
	Directories []string `json:"directories"` // 本站登记到哪些目录
	Broadcast   bool     `json:"broadcast"`   // 内网广播
}

func loadPeerConfig(tx *sql.Tx) (c peerConfig, err error) {
	raw, err := store.Setting(tx, "peer_config", "{}")
	if err == nil {
		err = json.Unmarshal([]byte(raw), &c)
	}
	if c.Relays == nil {
		c.Relays = []string{}
	}
	if c.Directories == nil {
		c.Directories = []string{}
	}
	return c, err
}

// myCard 返回本站名片。内容变化或接近到期时换新序号。
func (s *Server) myCard(tx *sql.Tx) (signed, error) {
	c, err := loadPeerConfig(tx)
	if err != nil {
		return signed{}, err
	}
	site, err := loadConfig(tx)
	if err != nil {
		return signed{}, err
	}
	box, err := s.Secrets.BoxPublic()
	if err != nil {
		return signed{}, err
	}
	key := s.Secrets.SignKey()
	want := card{Node: s.Secrets.NodeID(), Sign: key.Public().(ed25519.PublicKey), Box: box, Name: site.Name, Addrs: []string{}, Relays: c.Relays}
	if c.PublicURL != "" {
		want.Addrs = append(want.Addrs, c.PublicURL)
	}
	if s.LocalAddrs != nil && site.Network == "lan" {
		want.Addrs = append(want.Addrs, s.LocalAddrs()...)
	}
	want.Addrs = want.Addrs[:min(len(want.Addrs), 8)]
	var old signed
	var have card
	raw, err := store.Setting(tx, "my_card", "")
	if err != nil {
		return signed{}, err
	}
	if json.Unmarshal([]byte(raw), &old) == nil && json.Unmarshal(old.Raw, &have) == nil {
		want.Seq, want.Expire = have.Seq, have.Expire
		if b, _ := json.Marshal(want); string(b) == string(old.Raw) && have.Expire > store.Now()+3*day {
			return old, nil
		}
	}
	// 以时间为下限，从旧备份恢复后也不会倒退
	want.Seq, want.Expire = max(have.Seq+1, store.Now()), store.Now()+7*day
	b, _ := json.Marshal(want)
	x := s.sign(b)
	b, _ = json.Marshal(x)
	if err := store.SetSetting(tx, "my_card", string(b)); err != nil {
		return x, err
	}
	// 通知所有互联站点
	_, err = tx.Exec("UPDATE peers SET ack_due=1 WHERE state<>'pending_in'")
	return x, err
}

// ---- 站点记录 ----

type peer struct {
	ID, Epoch, OutSeq, SentSeq, Acked, InSeq, Credit, Guarantee, Skew, Fails, RetryAt, LastSeen, CardSeq, BalanceAt, CreatedAt int64
	Node, Name, Alias, Card, State, TheirState, Broken, Token, MyNonce, TheirNonce, Resync                                     string
	Trusted, AckDue                                                                                                            bool
	SuspectAcked, SuspectIn                                                                                                    *int64
}

const peerCols = `id, epoch, out_seq, sent_seq, acked, in_seq, credit, guarantee, skew, fails, retry_at, last_seen, card_seq, balance_at, created_at,
	node, name, alias, card, state, their_state, broken, token, my_nonce, their_nonce, resync, trusted_addr, ack_due, suspect_acked, suspect_in`

func scanPeer(r scanner) (*peer, error) {
	p := &peer{}
	err := r.Scan(&p.ID, &p.Epoch, &p.OutSeq, &p.SentSeq, &p.Acked, &p.InSeq, &p.Credit, &p.Guarantee, &p.Skew, &p.Fails, &p.RetryAt, &p.LastSeen, &p.CardSeq, &p.BalanceAt, &p.CreatedAt,
		&p.Node, &p.Name, &p.Alias, &p.Card, &p.State, &p.TheirState, &p.Broken, &p.Token, &p.MyNonce, &p.TheirNonce, &p.Resync, &p.Trusted, &p.AckDue, &p.SuspectAcked, &p.SuspectIn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return p, err
}

func loadPeer(tx *sql.Tx, node string) (*peer, error) {
	return scanPeer(tx.QueryRow("SELECT "+peerCols+" FROM peers WHERE node=?", node))
}

func listPeers(tx *sql.Tx, where string, args ...any) ([]*peer, error) {
	rows, err := tx.Query("SELECT "+peerCols+" FROM peers WHERE "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*peer
	for rows.Next() {
		p, err := scanPeer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (p *peer) card() *card {
	var x signed
	c := &card{}
	json.Unmarshal([]byte(p.Card), &x)
	json.Unmarshal(x.Raw, c)
	return c
}

// flowing 表示可以收发业务消息。暂停和断开后仍要走完已有订单，所以照常收发。
func (p *peer) flowing() bool {
	return p.Broken == "" && p.Resync == "" && p.linkedOnce() && (p.TheirState == "linked" || p.TheirState == "suspended" || p.TheirState == "closed")
}

func (p *peer) linkedOnce() bool {
	return p.State == "linked" || p.State == "suspended" || p.State == "closed"
}

// trading 表示可以发生新交易。
func (p *peer) trading() bool {
	return p.Broken == "" && p.State == "linked" && p.TheirState == "linked"
}

func peerAccount(tx *sql.Tx, p *peer) (int64, error) { return ledger.Account(tx, "peer", p.ID, "peer") }

func (p *peer) balance(tx *sql.Tx) (n int64, err error) {
	err = tx.QueryRow("SELECT COALESCE(SUM(balance),0) FROM ledger_accounts WHERE owner_type='peer' AND owner_id=?", p.ID).Scan(&n)
	return
}

// breakPeer 停止与对方的业务往来，等待站长处理。
func breakPeer(tx *sql.Tx, node, reason string) error {
	if _, err := tx.Exec("UPDATE peers SET broken=?, ack_due=1 WHERE node=? AND broken=''", reason, node); err != nil {
		return err
	}
	return store.Audit(tx, "system", "peer.halt", node, map[string]any{"reason": reason})
}

// queue 在当前事务中排入一条待发消息，返回原文和序号。
func queue(tx *sql.Tx, node, typ string, body any) (string, *peer, error) {
	p, err := loadPeer(tx, node)
	if err != nil {
		return "", nil, err
	}
	b, err := json.Marshal(body)
	if err != nil {
		return "", nil, err
	}
	self, err := store.Setting(tx, "node_id", "")
	if err != nil {
		return "", nil, err
	}
	p.OutSeq++
	raw, err := json.Marshal(message{From: self, To: node, Epoch: p.Epoch, Seq: p.OutSeq, Type: typ, At: store.Now(), Body: b})
	if err != nil {
		return "", nil, err
	}
	if len(raw) > maxMessage {
		return "", nil, fail(422, "too_large", "内容过大，无法发送到其他站点")
	}
	if _, err := tx.Exec("INSERT INTO peer_out(node, epoch, seq, raw) VALUES(?,?,?,?)", node, p.Epoch, p.OutSeq, string(raw)); err != nil {
		return "", nil, err
	}
	_, err = tx.Exec("UPDATE peers SET out_seq=? WHERE node=?", p.OutSeq, node)
	return string(raw), p, err
}

// buildFrame 生成发给对方的帧。
func (s *Server) buildFrame(tx *sql.Tx, p *peer) (*packet, error) {
	mine, err := s.myCard(tx)
	if err != nil {
		return nil, err
	}
	if p.MyNonce == "" {
		p.MyNonce = ident.RandomHex(16)
		if _, err := tx.Exec("UPDATE peers SET my_nonce=? WHERE id=?", p.MyNonce, p.ID); err != nil {
			return nil, err
		}
	}
	f := frame{From: s.Secrets.NodeID(), To: p.Node, Card: mine, State: p.State, Token: p.Token, Epoch: p.Epoch, Sent: p.OutSeq, Got: p.InSeq, Nonce: p.MyNonce, Echo: p.TheirNonce, Time: store.Now()}
	if p.Resync != "" {
		f.Resync = &resyncList{}
		if err := json.Unmarshal([]byte(p.Resync), f.Resync); err != nil {
			return nil, err
		}
	}
	last := p.SentSeq
	if p.flowing() {
		rows, err := tx.Query("SELECT seq, raw FROM peer_out WHERE node=? AND epoch=? AND seq>? ORDER BY seq LIMIT 50", p.Node, p.Epoch, p.Acked)
		if err != nil {
			return nil, err
		}
		size := 0
		for rows.Next() {
			var seq int64
			var raw string
			if err := rows.Scan(&seq, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			if size += len(raw); size > 100<<10 && len(f.Msgs) > 0 {
				break
			}
			f.Msgs = append(f.Msgs, s.sign([]byte(raw)))
			last = max(last, seq)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec("UPDATE peers SET sent_seq=?, ack_due=0 WHERE id=?", last, p.ID); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	plain, _ := json.Marshal(s.sign(raw))
	eph, data, err := ident.Seal(p.card().Box, plain)
	return &packet{V: 1, To: p.Node, Eph: eph, Data: data}, err
}

// openPacket 解密并核对签名。
func (s *Server) openPacket(k *packet) (*frame, *card, error) {
	if k.V != 1 {
		return nil, nil, errors.New("协议版本不同，请升级")
	}
	if k.To != s.Secrets.NodeID() {
		return nil, nil, errors.New("收件节点不是本站")
	}
	plain, err := s.Secrets.Open(k.Eph, k.Data)
	if err != nil {
		return nil, nil, errors.New("无法解密")
	}
	var x signed
	f := &frame{}
	if json.Unmarshal(plain, &x) != nil || json.Unmarshal(x.Raw, f) != nil {
		return nil, nil, errors.New("内容格式不正确")
	}
	c, err := openCard(f.Card)
	if err != nil {
		return nil, nil, err
	}
	// 收发双方写在签名内容里，防止把发给别人的帧转交给本站
	if !x.verify(c.Sign) || f.From != c.Node || f.To != s.Secrets.NodeID() || f.From == f.To {
		return nil, nil, errors.New("签名不正确")
	}
	return f, c, nil
}

func hashText(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// ---- 邀请 ----

type invite struct {
	Card  signed `json:"card"`
	Token string `json:"token"`
}

const invitePrefix = "aimarket-invite:"

func (i invite) String() string {
	b, _ := json.Marshal(i)
	return invitePrefix + base64.RawURLEncoding.EncodeToString(b)
}

func parseInvite(raw string) (*invite, *card, error) {
	bad := fail(422, "bad_invite_link", "邀请链接不正确或不完整")
	raw, ok := strings.CutPrefix(strings.Join(strings.Fields(raw), ""), invitePrefix)
	if !ok {
		return nil, nil, bad
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	i := &invite{}
	if err != nil || json.Unmarshal(b, i) != nil {
		return nil, nil, bad
	}
	c, err := openCard(i.Card)
	if err != nil {
		return nil, nil, bad
	}
	return i, c, nil
}

// addPeer 登记一个站点；已存在时只更新名片和信任标记。
func addPeer(tx *sql.Tx, x signed, c *card, state, token string, trusted bool) (*peer, error) {
	raw, _ := json.Marshal(x)
	if _, err := tx.Exec(`INSERT INTO peers(node, name, card, card_seq, state, token, trusted_addr, created_at) VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(node) DO UPDATE SET trusted_addr=max(trusted_addr, excluded.trusted_addr), token=CASE WHEN excluded.token<>'' THEN excluded.token ELSE token END, fails=0, retry_at=0,
		card=CASE WHEN excluded.card_seq>card_seq THEN excluded.card ELSE card END, name=CASE WHEN excluded.card_seq>card_seq THEN excluded.name ELSE name END, card_seq=max(card_seq, excluded.card_seq)`,
		c.Node, c.Name, string(raw), c.Seq, state, token, trusted, store.Now()); err != nil {
		return nil, err
	}
	p, err := loadPeer(tx, c.Node)
	if err != nil {
		return nil, err
	}
	_, err = peerAccount(tx, p)
	return p, err
}

func nodeRef(id any, node string) string { return fmt.Sprint(id) + "@" + node }

// splitRef 拆分“编号@站点”；担保转发的编号可含多个 @，以最后一个为准。
func splitRef(ref string) (rid, node string, ok bool) {
	i := strings.LastIndexByte(ref, '@')
	if i <= 0 || len(ref) > 120 {
		return "", "", false
	}
	return ref[:i], ref[i+1:], strings.HasPrefix(ref[i+1:], "N-")
}
