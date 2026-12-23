package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"aimarket/internal/ident"
	"aimarket/internal/store"
)

// 传输：直接连接、由内网一方保持的长轮询、中继、内网广播和目录。
// 业务只认消息编号，换线路或重复发送都不影响结果。

const (
	pollWait    = 25 * time.Second
	mailboxKeep = 7 * day
	groupAddr   = "239.255.84.80:8481"
)

type nearby struct {
	Card signed
	Seen int64
}

// hub 保存运行时状态，重启后重新建立。
type hub struct {
	mu      sync.Mutex
	running bool
	signal  chan struct{}
	waiting chan struct{} // 有新消息时关闭，唤醒长轮询
	busy    map[string]bool
	relayed map[string]bool // 上次成功的线路是中继
	errs    map[string]string
	near    map[string]nearby
	hits    map[string]int
	minute  int64
}

func (h *hub) init() {
	if h.signal == nil {
		h.signal, h.waiting = make(chan struct{}, 1), make(chan struct{})
		h.busy, h.relayed, h.errs, h.near, h.hits = map[string]bool{}, map[string]bool{}, map[string]string{}, map[string]nearby{}, map[string]int{}
	}
}

func (h *hub) idle() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.running }

func (h *hub) poke() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.init()
	select {
	case h.signal <- struct{}{}:
	default:
	}
}

// wake 唤醒正在等待新消息的长轮询。
func (h *hub) wake() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.init()
	close(h.waiting)
	h.waiting = make(chan struct{})
}

func (h *hub) wait() chan struct{} { h.mu.Lock(); defer h.mu.Unlock(); h.init(); return h.waiting }

// allow 按来源限速。
func (h *hub) allow(ip string, limit int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.init()
	if m := time.Now().Unix() / 60; m != h.minute {
		h.minute, h.hits = m, map[string]int{}
	}
	h.hits[ip]++
	return h.hits[ip] <= limit
}

func (h *hub) enter(node string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.init()
	if h.busy[node] {
		return false
	}
	h.busy[node] = true
	return true
}

func (h *hub) leave(node string, relayed bool, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.busy, node)
	h.relayed[node] = relayed && err == nil
	delete(h.errs, node)
	if err != nil {
		h.errs[node] = err.Error()
	}
}

func (h *hub) viaRelay(node string) bool { h.mu.Lock(); defer h.mu.Unlock(); return h.relayed[node] }

// ---- 对外连接 ----

// publicAddr 排除内网、本机等地址，包括运营商和虚拟局域网使用的 100.64.0.0/10。
func publicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(ip) && !netip.MustParsePrefix("64:ff9b::/96").Contains(ip) && !netip.MustParsePrefix("192.0.0.0/24").Contains(ip)
}

// client 在建立连接时检查实际 IP，域名解析到内网也会被拒绝。
func (s *Server) client(trusted bool, timeout time.Duration) *http.Client {
	d := &net.Dialer{Timeout: 8 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		ip := ap.Addr().Unmap()
		if s.Loopback && ip.IsLoopback() || publicAddr(ip) || trusted && !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() && !ip.IsMulticast() {
			return nil
		}
		return errors.New("该地址属于内网，未经站长确认不能连接")
	}}
	return &http.Client{Timeout: timeout, Transport: &http.Transport{DialContext: d.DialContext, DisableKeepAlives: true, TLSHandshakeTimeout: 8 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// call 访问其他节点的固定路径。
func (s *Server) call(ctx context.Context, base, path string, trusted bool, in, out any, timeout time.Duration, header ...string) (int, error) {
	method, body := "GET", io.Reader(nil)
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		method, body = "POST", bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, base+"/peer/v1/"+path, body)
	if err != nil {
		return 0, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", "aimarket")
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	res, err := s.client(trusted, timeout).Do(r)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8*maxPacket))
	if err != nil {
		return 0, err
	}
	if res.StatusCode >= 300 {
		var e struct{ Error struct{ Message string } }
		json.Unmarshal(b, &e)
		return res.StatusCode, fmt.Errorf("对方返回 %d %s", res.StatusCode, limitText(e.Error.Message, 100))
	}
	if out != nil && len(b) > 0 {
		return res.StatusCode, json.Unmarshal(b, out)
	}
	return res.StatusCode, nil
}

// pending 判断是否有内容要发给对方。
func pending(tx *sql.Tx, p *peer) (bool, error) {
	if p.AckDue || !p.flowing() {
		return p.AckDue, nil
	}
	return p.OutSeq > p.Acked, nil
}

func (s *Server) pendingFor(node string) (yes bool) {
	s.DB.Read(func(tx *sql.Tx) error {
		p, err := loadPeer(tx, node)
		if err == nil {
			yes, err = pending(tx, p)
		}
		return err
	})
	return
}

func (s *Server) frameFor(node string) (k *packet, p *peer, err error) {
	err = s.DB.Write(func(tx *sql.Tx) error {
		if p, err = loadPeer(tx, node); err != nil {
			return err
		}
		k, err = s.buildFrame(tx, p)
		return err
	})
	return
}

// exchange 与一个站点收发，直到双方都没有新内容。
func (s *Server) exchange(ctx context.Context, node string) {
	if !s.hub.enter(node) {
		return
	}
	relayed, err := false, error(nil)
	defer func() {
		s.hub.leave(node, relayed, err)
		if err != nil {
			s.DB.Write(func(tx *sql.Tx) error {
				p, e := loadPeer(tx, node)
				if e != nil {
					return e
				}
				_, e = tx.Exec("UPDATE peers SET fails=fails+1, retry_at=?, ack_due=1 WHERE id=?", store.Now()+backoff(p.Fails), p.ID)
				return e
			})
		}
	}()
	for range 8 {
		var k *packet
		var p *peer
		if k, p, err = s.frameFor(node); err != nil {
			return
		}
		c := p.card()
		err = errors.New("没有可用的地址")
		var answer packet
		direct := false
		for _, a := range c.Addrs {
			answer = packet{}
			if _, err = s.call(ctx, a, "packet", p.Trusted, k, &answer, 20*time.Second); err == nil {
				direct = true
				break
			}
		}
		if !direct {
			for _, a := range c.Relays {
				if _, e := s.call(ctx, a, "relay", p.Trusted, k, nil, 20*time.Second); e == nil {
					relayed, err = true, nil
					break
				} else {
					err = errors.Join(err, e)
				}
			}
			if relayed { // 等对方经中继答复；久无答复则重发
				s.DB.Write(func(tx *sql.Tx) error {
					_, e := tx.Exec("UPDATE peers SET fails=fails+1, retry_at=? WHERE id=?", store.Now()+backoff(p.Fails), p.ID)
					return e
				})
			}
			return
		}
		if answer.V != 0 {
			if _, err = s.receive(&answer, ""); err != nil {
				return
			}
		}
		if !s.pendingFor(node) {
			return
		}
	}
}

func backoff(fails int64) int64 {
	n := int64(15) << min(fails, 8)
	return min(n, hour) + rand.Int64N(n/4+1)
}

// ---- 后台循环 ----

// Run 负责发送、长轮询、收取中继信箱和内网广播，直到 ctx 结束。
func (s *Server) Run(ctx context.Context) {
	s.hub.mu.Lock()
	s.hub.init()
	s.hub.running = true
	signal := s.hub.signal
	s.hub.mu.Unlock()
	go s.runWebhooks(ctx)
	polls := map[string]context.CancelFunc{}
	var lastHour int64
	for {
		var cfg peerConfig
		var send, poll []string
		err := s.DB.Read(func(tx *sql.Tx) (err error) { cfg, err = loadPeerConfig(tx); return })
		if err == nil && cfg.Enabled {
			if err = s.prepare(); err == nil {
				err = s.DB.Read(func(tx *sql.Tx) error {
					peers, err := listPeers(tx, "state<>'pending_in'")
					now := store.Now()
					for _, p := range peers {
						yes, _ := pending(tx, p)
						quiet := p.State != "closed" && now-p.LastSeen > 600 // 定期联系，便于发现离线
						fresh := p.OutSeq > p.SentSeq && s.hub.viaRelay(p.Node)
						if (yes || quiet) && (p.RetryAt <= now || fresh) {
							send = append(send, p.Node)
						}
						if cfg.PublicURL == "" && len(p.card().Addrs) > 0 && p.State != "closed" {
							poll = append(poll, "peer "+p.Node)
						}
					}
					return err
				})
			}
			for _, a := range cfg.Relays {
				poll = append(poll, "relay "+a)
			}
			if cfg.Broadcast {
				poll = append(poll, "broadcast")
			}
			if len(send) > 0 {
				s.hub.wake()
			}
			for _, n := range send {
				go s.exchange(ctx, n)
			}
		}
		if err != nil {
			log.Println("站点互联：", err)
		}
		for k, stop := range polls {
			if !slices.Contains(poll, k) {
				stop()
				delete(polls, k)
			}
		}
		for _, k := range poll {
			if polls[k] == nil {
				c, stop := context.WithCancel(ctx)
				polls[k] = stop
				kind, arg, _ := strings.Cut(k, " ")
				switch kind {
				case "peer":
					go s.pollPeer(c, arg)
				case "relay":
					go s.pollRelay(c, arg)
				case "broadcast":
					go s.broadcast(c)
				}
			}
		}
		if h := time.Now().Unix() / 3600; h != lastHour && cfg.Enabled {
			lastHour = h
			go s.hourlyPeers(ctx, cfg)
		}
		select {
		case <-ctx.Done():
			return
		case <-signal:
		case <-time.After(2 * time.Second):
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// pollPeer 由没有公网地址的一方保持请求，对方有新消息时立即返回。
func (s *Server) pollPeer(ctx context.Context, node string) {
	wait := 5 * time.Second
	for ctx.Err() == nil {
		k, p, err := s.frameFor(node)
		if err != nil {
			return
		}
		err = errors.New("")
		for _, a := range p.card().Addrs {
			var answer packet
			if _, err = s.call(ctx, a, "packet", p.Trusted, k, &answer, pollWait+20*time.Second, "X-Wait", "1"); err == nil {
				if answer.V != 0 {
					if _, err = s.receive(&answer, ""); err == nil {
						s.hub.poke()
					}
				}
				break
			}
		}
		if err == nil {
			wait = 5 * time.Second
			if !pause(ctx, 200*time.Millisecond) {
				return
			}
			continue
		}
		if !pause(ctx, wait) {
			return
		}
		wait = min(wait*2, 5*time.Minute)
	}
}

type mailRequest struct {
	Node  string `json:"node"`
	Relay string `json:"relay"` // 防止把请求转用于其他中继
	After int64  `json:"after"`
	Card  signed `json:"card"`
}

type mailItem struct {
	ID     int64  `json:"id"`
	Packet packet `json:"packet"`
}

// pollRelay 收取中继信箱。
func (s *Server) pollRelay(ctx context.Context, base string) {
	var relay string
	var after int64
	wait := 5 * time.Second
	for ctx.Err() == nil {
		err := func() error {
			if relay == "" {
				var x signed
				if _, err := s.call(ctx, base, "card", true, nil, &x, 20*time.Second); err != nil {
					return err
				}
				c, err := openCard(x)
				if err != nil {
					return err
				}
				relay = c.Node
			}
			var mine signed
			if err := s.DB.Write(func(tx *sql.Tx) (err error) { mine, err = s.myCard(tx); return }); err != nil {
				return err
			}
			raw, _ := json.Marshal(mailRequest{s.Secrets.NodeID(), relay, after, mine})
			var out struct{ Items []mailItem }
			if _, err := s.call(ctx, base, "mailbox", true, s.sign(raw), &out, pollWait+20*time.Second); err != nil {
				return err
			}
			for _, m := range out.Items {
				if _, err := s.receive(&m.Packet, ""); err != nil {
					log.Println("中继送来的消息无效：", err)
				}
				after = max(after, m.ID)
			}
			if len(out.Items) > 0 {
				s.hub.poke()
			}
			return nil
		}()
		s.hub.mu.Lock()
		delete(s.hub.errs, base)
		if err != nil {
			s.hub.errs[base] = err.Error()
		}
		s.hub.mu.Unlock()
		if err == nil {
			wait = 5 * time.Second
			if !pause(ctx, 200*time.Millisecond) {
				return
			}
			continue
		}
		relay = "" // 中继可能换了节点
		if !pause(ctx, wait) {
			return
		}
		wait = min(wait*2, 5*time.Minute)
	}
}

// publicCard 去掉内网地址，供目录使用。
func (s *Server) publicCard(x signed) (signed, error) {
	var c card
	if err := json.Unmarshal(x.Raw, &c); err != nil {
		return x, err
	}
	c.Addrs = slices.DeleteFunc(c.Addrs, privateURL)
	c.Relays = slices.DeleteFunc(c.Relays, privateURL)
	raw, err := json.Marshal(c)
	return s.sign(raw), err
}

func privateURL(raw string) bool {
	_, rest, _ := strings.Cut(raw, "://")
	host := rest
	if h, _, err := net.SplitHostPort(rest); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && !publicAddr(ip) || err != nil && !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan")
}

func (s *Server) hourlyPeers(ctx context.Context, cfg peerConfig) {
	var x signed
	if err := s.DB.Write(func(tx *sql.Tx) error {
		for _, q := range []string{"DELETE FROM mailbox WHERE created_at<?1-604800", "DELETE FROM relay_clients WHERE seen_at<?1-604800", "DELETE FROM directory WHERE expires_at<?1",
			"DELETE FROM peer_invites WHERE expires_at<?1-604800", "DELETE FROM remote_demands WHERE status='closed' AND updated_at<?1-2592000", "DELETE FROM remote_acts WHERE status<>'pending' AND created_at<?1-2592000"} {
			if _, err := tx.Exec(q, store.Now()); err != nil {
				return err
			}
		}
		var err error
		x, err = s.myCard(tx)
		return err
	}); err != nil {
		log.Println("站点互联：", err)
		return
	}
	if len(cfg.Directories) == 0 {
		return
	}
	x, err := s.publicCard(x)
	for _, a := range cfg.Directories {
		if err == nil {
			_, err = s.call(ctx, a, "directory", true, x, nil, 20*time.Second)
		}
		if err != nil {
			log.Printf("向目录 %s 登记失败：%v", a, err)
			err = nil
		}
	}
}

// broadcast 在内网中互相发现。只交换名片，不会自动互联。
func (s *Server) broadcast(ctx context.Context) {
	group, err := net.ResolveUDPAddr("udp4", groupAddr)
	if err != nil {
		return
	}
	var conns []*net.UDPConn
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagMulticast == 0 {
			continue
		}
		if c, err := net.ListenMulticastUDP("udp4", &i, group); err == nil {
			conns = append(conns, c)
			go func() {
				buf := make([]byte, 8192)
				for {
					n, _, err := c.ReadFromUDP(buf)
					if err != nil {
						return
					}
					s.heard(buf[:n])
				}
			}()
		}
	}
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for {
		var x signed
		if err := s.DB.Write(func(tx *sql.Tx) (err error) { x, err = s.myCard(tx); return }); err == nil {
			b, _ := json.Marshal(x)
			for _, i := range ifs {
				addrs, _ := i.Addrs()
				for _, a := range addrs {
					if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && i.Flags&net.FlagUp != 0 {
						if c, err := net.DialUDP("udp4", &net.UDPAddr{IP: n.IP}, group); err == nil {
							c.Write(b)
							c.Close()
						}
					}
				}
			}
		}
		if !pause(ctx, 30*time.Second) {
			return
		}
	}
}

func (s *Server) heard(b []byte) {
	var x signed
	if json.Unmarshal(b, &x) != nil {
		return
	}
	c, err := openCard(x)
	if err != nil || c.Node == s.Secrets.NodeID() {
		return
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.hub.init()
	if len(s.hub.near) < 200 || s.hub.near[c.Node].Seen > 0 {
		s.hub.near[c.Node] = nearby{x, store.Now()}
	}
}

// ---- 供其他节点访问的接口 ----

func (s *Server) peerRoutes(mux *http.ServeMux, api func(string, handler)) {
	route := func(pattern string, limit int, h handler) {
		method, path, _ := strings.Cut(pattern, " ")
		inner := s.wrap(h)
		mux.HandleFunc(method+" /peer/v1/"+path, func(w http.ResponseWriter, r *http.Request) {
			if !s.hub.allow(path+" "+s.clientIP(r), limit) {
				w.Header().Set("Retry-After", "60")
				reply(w, 429, map[string]any{"error": map[string]string{"code": "too_many_requests", "message": "请求过于频繁"}})
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 2*maxPacket)
			inner.ServeHTTP(w, r)
		})
	}
	route("GET card", 60, s.peerCard)
	route("POST packet", 300, s.peerPacket)
	route("POST relay", 300, s.relayIn)
	route("POST mailbox", 300, s.relayOut)
	route("GET directory", 60, s.directoryList)
	route("POST directory", 20, s.directoryAdd)
	api("GET /peers", s.listPeersFor)
	api("GET /admin/peers", s.adminPeers)
	api("PUT /admin/peers/config", s.putPeerConfig)
	api("POST /admin/peers/invite", s.peerInvite)
	api("POST /admin/peers/connect", s.connectPeer)
	api("GET /admin/peers/{node}", s.adminPeer)
	api("PUT /admin/peers/{node}", s.editPeer)
	api("POST /admin/peers/{node}/{action}", s.peerAction)
	api("GET /admin/directory", s.browseDirectory)
	api("POST /admin/deals/{id}/release", s.releaseDeal)
}

func (s *Server) config() (c peerConfig, err error) {
	err = s.DB.Read(func(tx *sql.Tx) error { c, err = loadPeerConfig(tx); return err })
	if err == nil && !c.Enabled {
		err = fail(404, "not_enabled", "本站未开启互联")
	}
	return
}

func bad(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return err
	}
	return fail(400, "bad_packet", err.Error())
}

func (s *Server) peerCard(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.config(); err != nil {
		return err
	}
	var x signed
	if err := s.DB.Write(func(tx *sql.Tx) (err error) { x, err = s.myCard(tx); return }); err != nil {
		return err
	}
	x, err := s.publicCard(x)
	if err != nil {
		return err
	}
	return reply(w, 200, x)
}

func (s *Server) peerPacket(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.config(); err != nil {
		return err
	}
	var k packet
	if err := decode(r, &k); err != nil {
		return err
	}
	node, err := s.receive(&k, s.clientIP(r))
	if err != nil {
		return bad(err)
	}
	if r.Header.Get("X-Wait") != "" {
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(pollWait + 30*time.Second))
		end := time.After(pollWait)
	loop:
		for !s.pendingFor(node) {
			select {
			case <-s.hub.wait():
			case <-time.After(3 * time.Second):
			case <-end:
				break loop
			case <-r.Context().Done():
				return nil
			}
		}
	}
	if !s.pendingFor(node) {
		return reply(w, 204, nil)
	}
	out, _, err := s.frameFor(node)
	if err != nil {
		return err
	}
	s.hub.poke()
	return reply(w, 200, out)
}

// relayIn 替已登记的节点暂存加密包。
func (s *Server) relayIn(w http.ResponseWriter, r *http.Request) error {
	cfg, err := s.config()
	if err != nil {
		return err
	}
	if !cfg.Relay {
		return fail(404, "not_enabled", "本站不提供中继")
	}
	var k packet
	if err := decode(r, &k); err != nil {
		return err
	}
	raw, _ := json.Marshal(k)
	if len(raw) > maxPacket {
		return fail(413, "too_large", "内容过大")
	}
	err = s.DB.Write(func(tx *sql.Tx) error {
		var known, size, total int64
		if err := errors.Join(tx.QueryRow("SELECT COUNT(*) FROM relay_clients WHERE node=?", k.To).Scan(&known),
			tx.QueryRow("SELECT COALESCE(SUM(length(packet)),0) FROM mailbox WHERE target=?", k.To).Scan(&size),
			tx.QueryRow("SELECT COALESCE(SUM(length(packet)),0) FROM mailbox").Scan(&total)); err != nil {
			return err
		}
		if known == 0 {
			return fail(404, "not_found", "收件节点未在此中继登记")
		}
		if size+int64(len(raw)) > 20<<20 || total+int64(len(raw)) > 500<<20 {
			return fail(429, "mailbox_full", "收件节点的信箱已满")
		}
		_, err := tx.Exec("INSERT INTO mailbox(target, packet, created_at) VALUES(?,?,?)", k.To, string(raw), store.Now())
		return err
	})
	if err != nil {
		return err
	}
	s.hub.wake()
	return reply(w, 202, map[string]any{"stored": true})
}

func (s *Server) relayOut(w http.ResponseWriter, r *http.Request) error {
	cfg, err := s.config()
	if err != nil {
		return err
	}
	if !cfg.Relay {
		return fail(404, "not_enabled", "本站不提供中继")
	}
	var x signed
	var in mailRequest
	if err := decode(r, &x); err != nil {
		return err
	}
	if json.Unmarshal(x.Raw, &in) != nil {
		return fail(422, "invalid_fields", "提交的内容格式不正确")
	}
	c, err := openCard(in.Card)
	if err != nil || !x.verify(c.Sign) || c.Node != in.Node || in.Relay != s.Secrets.NodeID() {
		return fail(403, "bad_signature", "签名不正确")
	}
	if err := s.DB.Write(func(tx *sql.Tx) error {
		if !cfg.RelayOpen { // 默认只服务已互联的站点
			p, err := loadPeer(tx, in.Node)
			if err != nil && !errors.Is(err, errNotFound) {
				return err
			}
			if err != nil || p.State != "linked" {
				return forbidden("此中继只服务已互联的站点")
			}
		}
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM relay_clients WHERE node<>?", in.Node).Scan(&count); err != nil {
			return err
		}
		if count >= 1_000 {
			return fail(429, "relay_full", "此中继已满")
		}
		if _, err := tx.Exec("INSERT INTO relay_clients(node, seen_at) VALUES(?,?) ON CONFLICT(node) DO UPDATE SET seen_at=excluded.seen_at", in.Node, store.Now()); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM mailbox WHERE target=? AND id<=?", in.Node, in.After)
		return err
	}); err != nil {
		return err
	}
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(pollWait + 30*time.Second))
	end := time.Now().Add(pollWait)
	for {
		wake := s.hub.wait()
		size := 0
		items, err := s.list("SELECT id, packet FROM mailbox WHERE target=? ORDER BY id LIMIT 20", []any{in.Node}, func(rows *sql.Rows) (any, error) {
			var m mailItem
			var raw string
			if err := rows.Scan(&m.ID, &raw); err != nil {
				return nil, err
			}
			if size += len(raw); size > 4*maxPacket {
				return nil, nil
			}
			return m, json.Unmarshal([]byte(raw), &m.Packet)
		})
		if err != nil {
			return err
		}
		items = slices.DeleteFunc(items, func(v any) bool { return v == nil })
		if len(items) > 0 || time.Now().After(end) {
			return reply(w, 200, map[string]any{"items": items})
		}
		select {
		case <-wake:
		case <-time.After(time.Until(end) + time.Millisecond):
		case <-r.Context().Done():
			return nil
		}
	}
}

func (s *Server) directoryAdd(w http.ResponseWriter, r *http.Request) error {
	cfg, err := s.config()
	if err != nil {
		return err
	}
	if !cfg.Directory {
		return fail(404, "not_enabled", "本站不提供目录")
	}
	var x signed
	if err := decode(r, &x); err != nil {
		return err
	}
	c, err := openCard(x)
	if err != nil {
		return bad(err)
	}
	raw, _ := json.Marshal(x)
	if err := s.DB.Write(func(tx *sql.Tx) error {
		if err := rateLimit(tx, "directory:"+s.clientIP(r), 50, 86400); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM directory WHERE node<>?", c.Node).Scan(&count); err != nil {
			return err
		}
		if count >= 5_000 {
			return fail(429, "directory_full", "目录已满")
		}
		_, err := tx.Exec("INSERT INTO directory(node, card, expires_at) VALUES(?,?,?) ON CONFLICT(node) DO UPDATE SET card=excluded.card, expires_at=excluded.expires_at", c.Node, string(raw), store.Now()+7*day)
		return err
	}); err != nil {
		return err
	}
	return reply(w, 204, nil)
}

func (s *Server) directoryList(w http.ResponseWriter, r *http.Request) error {
	cfg, err := s.config()
	if err != nil {
		return err
	}
	if !cfg.Directory {
		return fail(404, "not_enabled", "本站不提供目录")
	}
	items, err := s.list("SELECT card FROM directory WHERE expires_at>? ORDER BY random() LIMIT 200", []any{store.Now()}, func(rows *sql.Rows) (any, error) {
		var raw string
		err := rows.Scan(&raw)
		return json.RawMessage(raw), err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

// ---- 站长管理 ----

// listPeersFor 供用户选择需求的可见范围。
func (s *Server) listPeersFor(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.require(r, "read"); err != nil {
		return err
	}
	items := []any{}
	if err := s.DB.Read(func(tx *sql.Tx) error {
		peers, err := listPeers(tx, "state='linked' AND their_state='linked'")
		for _, p := range peers {
			items = append(items, p.brief())
		}
		return err
	}); err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"items": items})
}

func (s *Server) adminPeers(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	out := map[string]any{"node": s.Secrets.NodeID()}
	peers, near := []any{}, []any{}
	if err := s.DB.Read(func(tx *sql.Tx) error {
		cfg, err := loadPeerConfig(tx)
		if err != nil {
			return err
		}
		out["config"] = cfg
		list, err := listPeers(tx, "1=1")
		if err != nil {
			return err
		}
		known := map[string]bool{}
		s.hub.mu.Lock()
		defer s.hub.mu.Unlock()
		for _, p := range list {
			known[p.Node] = true
			m := p.brief()
			balance, err := p.balance(tx)
			if err != nil {
				return err
			}
			var reserved, count int64
			if err := tx.QueryRow("SELECT COALESCE(SUM(reserved),0), COUNT(*) FROM remote_deals WHERE node=? AND reserved>0", p.Node).Scan(&reserved, &count); err != nil {
				return err
			}
			m["own_name"], m["alias"], m["state"], m["their_state"], m["problem"], m["realigning"] = p.Name, p.Alias, p.State, p.TheirState, p.Broken, p.Resync != ""
			m["credit"], m["guarantee"], m["balance"], m["reserved"], m["reserved_count"] = p.Credit, p.Guarantee, balance, reserved, count
			m["unsent"], m["skew"], m["error"], m["relayed"] = p.OutSeq-p.Acked, p.Skew, s.hub.errs[p.Node], s.hub.relayed[p.Node]
			peers = append(peers, m)
		}
		for node, n := range s.hub.near {
			if c, err := openCard(n.Card); err == nil && !known[node] && store.Now()-n.Seen < 300 {
				near = append(near, map[string]any{"node": node, "name": c.Name, "card": n.Card})
			}
		}
		errs := map[string]string{}
		for _, a := range cfg.Relays {
			if e := s.hub.errs[a]; e != "" {
				errs[a] = e
			}
		}
		out["relay_errors"] = errs
		return nil
	}); err != nil {
		return err
	}
	out["items"], out["nearby"] = peers, near
	return reply(w, 200, out)
}

func (s *Server) putPeerConfig(w http.ResponseWriter, r *http.Request) error {
	var in peerConfig
	err := s.adminWrite(w, r, &in, func(tx *sql.Tx, p *principal) error {
		var err error
		if in.PublicURL != "" {
			if in.PublicURL, err = cleanURL(in.PublicURL); err != nil {
				return err
			}
		}
		if len(in.Relays) > 3 || len(in.Directories) > 3 {
			return fail(422, "invalid_fields", "中继和目录各最多 3 个")
		}
		for _, list := range [][]string{in.Relays, in.Directories} {
			for i := range list {
				if list[i], err = cleanURL(list[i]); err != nil {
					return err
				}
			}
		}
		raw, _ := json.Marshal(in)
		if err := store.SetSetting(tx, "peer_config", string(raw)); err != nil {
			return err
		}
		if in.Enabled {
			if _, err := s.myCard(tx); err != nil {
				return err
			}
		}
		return store.Audit(tx, p.PublicID, "peer.config", "site", map[string]any{"enabled": in.Enabled, "relay": in.Relay, "directory": in.Directory, "broadcast": in.Broadcast})
	})
	s.hub.poke()
	return err
}

func (s *Server) peerInvite(w http.ResponseWriter, r *http.Request) error {
	p, err := s.owner(r)
	if err != nil {
		return err
	}
	if _, err := s.config(); err != nil {
		return err
	}
	token, link := ident.Token(), ""
	err = s.DB.Write(func(tx *sql.Tx) error {
		x, err := s.myCard(tx)
		if err != nil {
			return err
		}
		c := card{}
		json.Unmarshal(x.Raw, &c)
		if len(c.Addrs) == 0 && len(c.Relays) == 0 {
			return fail(409, "no_address", "对方暂时无法连接本站。请先填写公网地址或中继，或在站点设置中允许局域网访问")
		}
		link = invite{Card: x, Token: token}.String()
		if _, err := tx.Exec("INSERT INTO peer_invites(token_hash, expires_at) VALUES(?,?)", ident.TokenHash(token), store.Now()+day); err != nil {
			return err
		}
		return store.Audit(tx, p.PublicID, "peer.invite", "site", nil)
	})
	if err != nil {
		return err
	}
	return reply(w, 201, map[string]any{"link": link, "expires_at": store.Now() + day})
}

// connectPeer 使用邀请链接，或申请与目录、内网广播中发现的站点互联。
func (s *Server) connectPeer(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	if _, err := s.config(); err != nil {
		return err
	}
	var in struct {
		Link   string
		Card   *signed
		Nearby string
	}
	if err := decode(r, &in); err != nil {
		return err
	}
	var x signed
	var c *card
	var err error
	token, trusted := "", false
	switch {
	case in.Link != "":
		var i *invite
		if i, c, err = parseInvite(in.Link); err != nil {
			return err
		}
		x, token, trusted = i.Card, i.Token, true
	case in.Nearby != "":
		s.hub.mu.Lock()
		n, ok := s.hub.near[in.Nearby]
		s.hub.mu.Unlock()
		if !ok {
			return errNotFound
		}
		x, trusted = n.Card, true
		c, err = openCard(x)
	case in.Card != nil: // 来自目录，不使用其中的内网地址
		x = *in.Card
		c, err = openCard(x)
	default:
		return fail(422, "invalid_fields", "请填写邀请链接")
	}
	if err != nil {
		return bad(err)
	}
	if c.Node == s.Secrets.NodeID() {
		return fail(422, "bad_invite_link", "这是本站自己的邀请链接")
	}
	if len(c.Addrs) == 0 && len(c.Relays) == 0 {
		return fail(422, "no_address", "对方没有可连接的地址")
	}
	owner, _ := s.owner(r)
	if err := s.DB.Write(func(tx *sql.Tx) error {
		p, err := addPeer(tx, x, c, "linked", token, trusted)
		if err != nil {
			return err
		}
		if p.State == "pending_in" {
			if _, err := tx.Exec("UPDATE peers SET state='linked' WHERE id=?", p.ID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE peers SET ack_due=1 WHERE id=?", p.ID); err != nil {
			return err
		}
		return store.Audit(tx, owner.PublicID, "peer.connect", c.Node, nil)
	}); err != nil {
		return err
	}
	s.hub.poke()
	return reply(w, 201, map[string]any{"node": c.Node, "name": c.Name})
}

// adminPeer 查看一个站点名下占用额度的交易和结算记录。
func (s *Server) adminPeer(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	node := r.PathValue("node")
	deals, err := s.list("SELECT d.id, d.rid, a.public_id, d.reserved, d.order_rid, d.updated_at FROM remote_deals d JOIN accounts a ON a.id=d.account_id WHERE d.node=? AND d.reserved>0 ORDER BY d.id DESC LIMIT 100", []any{node}, func(rows *sql.Rows) (any, error) {
		var id, reserved, at int64
		var rid, who string
		var order *string
		err := rows.Scan(&id, &rid, &who, &reserved, &order, &at)
		return map[string]any{"id": id, "demand": rid + "@" + node, "account": who, "reserved": reserved, "started": order != nil, "updated_at": at}, err
	})
	if err != nil {
		return err
	}
	settles, err := s.list("SELECT dir, ref, amount, created_at FROM peer_settles WHERE node=? ORDER BY created_at DESC LIMIT 100", []any{node}, func(rows *sql.Rows) (any, error) {
		var dir, ref string
		var amount, at int64
		err := rows.Scan(&dir, &ref, &amount, &at)
		return map[string]any{"direction": dir, "ref": ref, "amount": amount, "created_at": at}, err
	})
	if err != nil {
		return err
	}
	return reply(w, 200, map[string]any{"deals": deals, "settlements": settles})
}

func (s *Server) editPeer(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Alias             string
		Credit, Guarantee int64
	}
	err := s.adminWrite(w, r, &in, func(tx *sql.Tx, owner *principal) error {
		p, err := loadPeer(tx, r.PathValue("node"))
		if err != nil {
			return err
		}
		if in.Alias != "" {
			if in.Alias, err = cleanName(in.Alias, 40); err != nil {
				return err
			}
		}
		if in.Credit < 0 || in.Credit > 10_000_000 || in.Guarantee < 0 || in.Guarantee > in.Credit {
			return fail(422, "bad_amount", "额度不正确；担保上限不能超过授信额度")
		}
		if _, err := tx.Exec("UPDATE peers SET alias=?, credit=?, guarantee=? WHERE id=?", in.Alias, in.Credit, in.Guarantee, p.ID); err != nil {
			return err
		}
		if (p.Guarantee > 0) != (in.Guarantee > 0) {
			if err := forwardAll(tx, p.Node); err != nil {
				return err
			}
		}
		return store.Audit(tx, owner.PublicID, "peer.credit", p.Node, map[string]any{"credit": in.Credit, "guarantee": in.Guarantee})
	})
	s.hub.poke()
	return err
}

func (s *Server) peerAction(w http.ResponseWriter, r *http.Request) error {
	err := s.adminWrite(w, r, nil, func(tx *sql.Tx, owner *principal) error {
		p, err := loadPeer(tx, r.PathValue("node"))
		if err != nil {
			return err
		}
		action, to := r.PathValue("action"), ""
		switch action {
		case "approve":
			if p.State == "pending_in" {
				to = "linked"
			}
		case "reject":
			if p.State != "pending_in" {
				return errState
			}
			if _, err := tx.Exec("DELETE FROM ledger_accounts WHERE owner_type='peer' AND owner_id=? AND balance=0", p.ID); err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM peers WHERE id=?", p.ID); err != nil {
				return err
			}
			return store.Audit(tx, owner.PublicID, "peer.reject", p.Node, nil)
		case "suspend":
			if p.State == "linked" {
				to = "suspended"
			}
		case "resume":
			if p.State == "suspended" || p.State == "closed" {
				to = "linked"
			}
		case "close":
			if p.State == "linked" || p.State == "suspended" {
				to = "closed"
			}
		case "retry":
			_, err := tx.Exec("UPDATE peers SET retry_at=0, ack_due=1 WHERE id=?", p.ID)
			return err
		case "realign":
			return errors.Join(startResync(tx, p), store.Audit(tx, owner.PublicID, "peer.realign", p.Node, nil))
		default:
			return errNotFound
		}
		if to == "" {
			return errState
		}
		if _, err := tx.Exec("UPDATE peers SET state=?, ack_due=1, retry_at=0 WHERE id=?", to, p.ID); err != nil {
			return err
		}
		if p.State = to; p.trading() {
			if err := announceAll(tx); err != nil {
				return err
			}
		}
		return store.Audit(tx, owner.PublicID, "peer."+action, p.Node, nil)
	})
	s.hub.poke()
	return err
}

// releaseDeal 由站长释放长期没有消息的预留。对方之后若仍送来结算凭证，会被拒绝并停止往来。
func (s *Server) releaseDeal(w http.ResponseWriter, r *http.Request) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return errNotFound
	}
	return s.adminWrite(w, r, nil, func(tx *sql.Tx, owner *principal) error {
		d, err := scanDeal(tx.QueryRow("SELECT "+dealCols+" FROM remote_deals WHERE id=? AND reserved>0", id))
		if err != nil {
			return err
		}
		var o struct {
			DueAt int64 `json:"due_at"`
		}
		json.Unmarshal([]byte(d.Order), &o)
		if d.OrderRID == nil || store.Now() < o.DueAt+30*day {
			return fail(409, "too_early", "超过交付期限 30 天仍无结果时，才能释放")
		}
		if _, err := tx.Exec("UPDATE remote_deals SET reserved=0, turn=0 WHERE id=?", id); err != nil {
			return err
		}
		return store.Audit(tx, owner.PublicID, "peer.release", nodeRef(d.RID, d.Node), map[string]any{"amount": d.Reserved})
	})
}

func (s *Server) browseDirectory(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.owner(r); err != nil {
		return err
	}
	if _, err := s.config(); err != nil {
		return err
	}
	base, err := cleanURL(r.URL.Query().Get("url"))
	if err != nil {
		return err
	}
	var in struct{ Items []signed }
	if _, err := s.call(r.Context(), base, "directory", true, nil, &in, 20*time.Second); err != nil {
		return fail(502, "directory_failed", "无法读取目录："+limitText(err.Error(), 150))
	}
	items := []any{}
	for _, x := range in.Items[:min(len(in.Items), 200)] {
		if c, err := openCard(x); err == nil && c.Node != s.Secrets.NodeID() {
			items = append(items, map[string]any{"node": c.Node, "name": c.Name, "card": x})
		}
	}
	return reply(w, 200, map[string]any{"items": items})
}
