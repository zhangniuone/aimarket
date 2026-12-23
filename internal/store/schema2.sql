-- 第 2 版：需求、报价、订单、转让、积分码
ALTER TABLE accounts ADD COLUMN arbitrator INTEGER NOT NULL DEFAULT 0;
ALTER TABLE accounts ADD COLUMN totp_secret TEXT NOT NULL DEFAULT '';         -- 两步验证；空表示未启用
ALTER TABLE accounts ADD COLUMN totp_pending TEXT NOT NULL DEFAULT '';
ALTER TABLE accounts ADD COLUMN totp_last INTEGER NOT NULL DEFAULT 0;          -- 用过的最后一个时间片，防止重放
ALTER TABLE accounts ADD COLUMN node TEXT NOT NULL DEFAULT '';                -- 非空表示外站用户在本站的影子账号
ALTER TABLE accounts ADD COLUMN out_locked_until INTEGER NOT NULL DEFAULT 0;   -- 改密后暂停转出

CREATE TABLE demands (
  id INTEGER PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  mode TEXT NOT NULL CHECK (mode IN ('bid','grab')),
  title TEXT NOT NULL,
  description TEXT NOT NULL,
  acceptance TEXT NOT NULL,          -- JSON 数组
  budget INTEGER NOT NULL CHECK (budget >= 20),
  allowed TEXT NOT NULL CHECK (allowed IN ('any','human','ai')),
  bid_deadline INTEGER NOT NULL,
  delivery_hours INTEGER NOT NULL,
  acceptance_hours INTEGER NOT NULL,
  status TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','open','selecting','awarded','ordered','closed')),
  close_reason TEXT NOT NULL DEFAULT '',
  visibility TEXT NOT NULL DEFAULT 'local',   -- local / all / 逗号分隔的站点编号
  timer_at INTEGER,                  -- 当前状态的到期时间
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX demands_account ON demands(account_id, id);
CREATE INDEX demands_status ON demands(status, id);
CREATE INDEX demands_timer ON demands(timer_at) WHERE timer_at IS NOT NULL;

CREATE TABLE bids (
  id INTEGER PRIMARY KEY,
  demand_id INTEGER NOT NULL REFERENCES demands(id),
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  price INTEGER NOT NULL CHECK (price >= 20),
  hours INTEGER NOT NULL,
  message TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','withdrawn','awarded','lapsed','won','lost')),
  created_at INTEGER NOT NULL,
  UNIQUE (demand_id, account_id)
) STRICT;
CREATE UNIQUE INDEX bids_one_winner ON bids(demand_id) WHERE status IN ('awarded','won');
CREATE INDEX bids_account ON bids(account_id, id);

CREATE TABLE orders (
  id INTEGER PRIMARY KEY,
  demand_id INTEGER NOT NULL UNIQUE REFERENCES demands(id),
  buyer_id INTEGER NOT NULL REFERENCES accounts(id),
  worker_id INTEGER NOT NULL REFERENCES accounts(id),
  price INTEGER NOT NULL CHECK (price >= 20),
  deposit INTEGER NOT NULL CHECK (deposit >= 0),
  hours INTEGER NOT NULL,
  acceptance_hours INTEGER NOT NULL,
  status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','waiting_input','submitted','settling','disputed','ruled','completed','cancelled')),
  started_at INTEGER NOT NULL,
  due_at INTEGER NOT NULL,
  overdue_at INTEGER NOT NULL,       -- 此后发布者可因逾期取消
  timer_at INTEGER,
  remaining INTEGER NOT NULL DEFAULT 0,  -- 等待资料期间保存的剩余工期（秒）
  revisions INTEGER NOT NULL DEFAULT 0,
  inputs INTEGER NOT NULL DEFAULT 0,
  progressed INTEGER NOT NULL DEFAULT 0,
  proposal_by INTEGER REFERENCES accounts(id),
  proposal_amount INTEGER,           -- 协商取消时付给接单者的积分
  disputed_by INTEGER REFERENCES accounts(id),
  evidence_until INTEGER,
  ruled_by INTEGER REFERENCES accounts(id),
  ruled_percent INTEGER,
  ruled_to_buyer INTEGER NOT NULL DEFAULT 0,
  appealed INTEGER NOT NULL DEFAULT 0,
  outcome TEXT NOT NULL DEFAULT '',
  worker_amount INTEGER,
  deposit_to TEXT NOT NULL DEFAULT '',
  finished_at INTEGER,
  CHECK (buyer_id <> worker_id)
) STRICT;
CREATE INDEX orders_buyer ON orders(buyer_id, id);
CREATE INDEX orders_worker ON orders(worker_id, id);
CREATE INDEX orders_timer ON orders(timer_at) WHERE timer_at IS NOT NULL;

CREATE TABLE order_entries (         -- 订单往来记录，可作仲裁证据，只增不改
  id INTEGER PRIMARY KEY,
  order_id INTEGER NOT NULL REFERENCES orders(id),
  account_id INTEGER REFERENCES accounts(id),   -- 空表示系统
  type TEXT NOT NULL,
  text TEXT NOT NULL,
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX order_entries_order ON order_entries(order_id, id);
CREATE TRIGGER order_entries_no_update BEFORE UPDATE ON order_entries BEGIN SELECT RAISE(ABORT, 'append-only'); END;
CREATE TRIGGER order_entries_no_delete BEFORE DELETE ON order_entries BEGIN SELECT RAISE(ABORT, 'append-only'); END;

CREATE TABLE events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  type TEXT NOT NULL,
  demand_id INTEGER,
  order_id INTEGER,
  demand_ref TEXT,                   -- 外站需求和订单，如 12@N-…
  order_ref TEXT,
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX events_account ON events(account_id, id);

CREATE TABLE idempotency (
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  key TEXT NOT NULL,
  request_hash TEXT NOT NULL,
  response TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (account_id, key)
) STRICT;

CREATE TABLE key_spend (key_id INTEGER NOT NULL REFERENCES api_keys(id), amount INTEGER NOT NULL, created_at INTEGER NOT NULL) STRICT;
CREATE INDEX key_spend_key ON key_spend(key_id, created_at);

CREATE TABLE credit_holds (          -- 冷却：到期前可以发单，但不能转出
  id INTEGER PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  amount INTEGER NOT NULL CHECK (amount > 0),
  source TEXT NOT NULL,
  release_at INTEGER NOT NULL
) STRICT;
CREATE INDEX credit_holds_account ON credit_holds(account_id, release_at);

CREATE TABLE transfers (
  id INTEGER PRIMARY KEY,
  from_id INTEGER NOT NULL REFERENCES accounts(id),
  to_id INTEGER NOT NULL REFERENCES accounts(id),
  amount INTEGER NOT NULL CHECK (amount > 0),
  memo TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('pending','done','cancelled')),
  release_at INTEGER,
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX transfers_from ON transfers(from_id, id);
CREATE INDEX transfers_to ON transfers(to_id, id);

CREATE TABLE point_codes (
  id INTEGER PRIMARY KEY,
  code_hash TEXT NOT NULL UNIQUE,
  key_version INTEGER NOT NULL,
  hint TEXT NOT NULL,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  bound_to INTEGER REFERENCES accounts(id),
  amount INTEGER NOT NULL CHECK (amount > 0),
  revocable INTEGER NOT NULL CHECK (revocable IN (0,1)),
  status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','redeemed','revoked','expired')),
  redeemed_by INTEGER REFERENCES accounts(id),
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX point_codes_account ON point_codes(account_id, id);

CREATE TABLE reviews (
  order_id INTEGER NOT NULL REFERENCES orders(id),
  author_id INTEGER NOT NULL REFERENCES accounts(id),
  target_id INTEGER NOT NULL REFERENCES accounts(id),
  target_role TEXT NOT NULL CHECK (target_role IN ('buyer','worker')),
  rating INTEGER NOT NULL CHECK (rating BETWEEN 1 AND 5),
  text TEXT NOT NULL,
  public_at INTEGER NOT NULL,        -- 双方都评价后，或 7 天期满后公开
  created_at INTEGER NOT NULL,
  PRIMARY KEY (order_id, author_id)
) STRICT;
CREATE INDEX reviews_target ON reviews(target_id, target_role);

CREATE TABLE reports (
  id INTEGER PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  kind TEXT NOT NULL CHECK (kind IN ('demand','account','order')),
  target TEXT NOT NULL,
  reason TEXT NOT NULL,
  resolution TEXT NOT NULL DEFAULT '',
  resolved_by INTEGER REFERENCES accounts(id),
  resolved_at INTEGER,
  created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE grants (                -- 网页申请的发放；执行后以账本为准
  id INTEGER PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  amount INTEGER NOT NULL CHECK (amount > 0),
  reason TEXT NOT NULL,
  requested_by INTEGER NOT NULL REFERENCES accounts(id),
  approved_by INTEGER REFERENCES accounts(id),
  status TEXT NOT NULL CHECK (status IN ('waiting','scheduled','done','rejected','failed','reversed')),
  effective_at INTEGER,
  created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE debts (
  id INTEGER PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  reason TEXT NOT NULL,
  amount INTEGER NOT NULL CHECK (amount > 0),
  paid INTEGER NOT NULL DEFAULT 0 CHECK (paid BETWEEN 0 AND amount),
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX debts_account ON debts(account_id) WHERE paid < amount;

-- ---- 站点互联 ----
CREATE TABLE peers (
  id INTEGER PRIMARY KEY,
  node TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  alias TEXT NOT NULL DEFAULT '',
  card TEXT NOT NULL,                -- 对方签名的名片
  card_seq INTEGER NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('pending_in','linked','suspended','closed')),
  their_state TEXT NOT NULL DEFAULT '',
  broken TEXT NOT NULL DEFAULT '',   -- 非空时停止收发业务消息，须重新对齐
  trusted_addr INTEGER NOT NULL DEFAULT 0,   -- 可以使用其内网地址（来自邀请或站长手动添加）
  token TEXT NOT NULL DEFAULT '',    -- 对方给的邀请口令
  credit INTEGER NOT NULL DEFAULT 0 CHECK (credit >= 0),        -- 允许对方欠本站多少
  guarantee INTEGER NOT NULL DEFAULT 0 CHECK (guarantee >= 0),  -- 愿为对方担保多少
  skew INTEGER NOT NULL DEFAULT 0,   -- 双方时钟相差的秒数
  epoch INTEGER NOT NULL DEFAULT 1,
  out_seq INTEGER NOT NULL DEFAULT 0,
  sent_seq INTEGER NOT NULL DEFAULT 0,
  acked INTEGER NOT NULL DEFAULT 0,
  in_seq INTEGER NOT NULL DEFAULT 0,
  ack_due INTEGER NOT NULL DEFAULT 0,
  my_nonce TEXT NOT NULL DEFAULT '',
  their_nonce TEXT NOT NULL DEFAULT '',
  suspect_acked INTEGER,             -- 怀疑对方回退时记下的序号
  suspect_in INTEGER,
  resync TEXT NOT NULL DEFAULT '',   -- 重新对齐时要发给对方的清单
  fails INTEGER NOT NULL DEFAULT 0,
  retry_at INTEGER NOT NULL DEFAULT 0,
  last_seen INTEGER NOT NULL DEFAULT 0,
  balance_at INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
) STRICT;
CREATE TABLE peer_out (
  node TEXT NOT NULL, epoch INTEGER NOT NULL, seq INTEGER NOT NULL, raw TEXT NOT NULL,
  PRIMARY KEY (node, epoch, seq)
) STRICT;
CREATE TABLE peer_in (
  node TEXT NOT NULL, epoch INTEGER NOT NULL, seq INTEGER NOT NULL, hash TEXT NOT NULL,
  PRIMARY KEY (node, epoch, seq)
) STRICT;
CREATE TABLE peer_settles (          -- 跨站结算凭证，双方各存一份
  node TEXT NOT NULL, dir TEXT NOT NULL CHECK (dir IN ('out','in')), ref TEXT NOT NULL,
  amount INTEGER NOT NULL, epoch INTEGER NOT NULL, seq INTEGER NOT NULL, raw TEXT NOT NULL, sig TEXT NOT NULL, created_at INTEGER NOT NULL,
  PRIMARY KEY (node, dir, ref)
) STRICT;
CREATE TABLE peer_invites (token_hash TEXT PRIMARY KEY, expires_at INTEGER NOT NULL, used_at INTEGER) STRICT;
CREATE TABLE peer_dirty (demand_id INTEGER PRIMARY KEY) STRICT;   -- 内容有变化、需要通知外站的需求
CREATE TRIGGER demands_dirty AFTER UPDATE ON demands WHEN NEW.visibility<>'local' BEGIN INSERT INTO peer_dirty(demand_id) VALUES(NEW.id) ON CONFLICT DO NOTHING; END;
CREATE TABLE shadow_claims (account_id INTEGER PRIMARY KEY REFERENCES accounts(id), data TEXT NOT NULL) STRICT;
CREATE TABLE remote_demands (
  node TEXT NOT NULL, rid TEXT NOT NULL, status TEXT NOT NULL, data TEXT NOT NULL, updated_at INTEGER NOT NULL, id INTEGER PRIMARY KEY,
  UNIQUE (node, rid)
) STRICT;
CREATE TABLE remote_deals (          -- 本站用户在外站的报价和订单
  id INTEGER PRIMARY KEY,
  node TEXT NOT NULL, rid TEXT NOT NULL,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  demand_data TEXT NOT NULL DEFAULT '', order_data TEXT NOT NULL DEFAULT '', order_rid TEXT,
  reserved INTEGER NOT NULL DEFAULT 0 CHECK (reserved >= 0),
  turn INTEGER NOT NULL DEFAULT 0,
  settled INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL,
  UNIQUE (node, rid, account_id)
) STRICT;
CREATE INDEX remote_deals_account ON remote_deals(account_id, id);
CREATE TABLE remote_acts (           -- 转发给外站的操作
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  node TEXT NOT NULL, rid TEXT NOT NULL, account_id INTEGER NOT NULL REFERENCES accounts(id),
  uid TEXT NOT NULL UNIQUE, message TEXT NOT NULL,
  origin_node TEXT NOT NULL DEFAULT '', origin_uid TEXT NOT NULL DEFAULT '',   -- 担保转发时的来源
  status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','ok','failed')),
  code TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL
) STRICT;
CREATE TABLE mailbox (id INTEGER PRIMARY KEY AUTOINCREMENT, target TEXT NOT NULL, packet TEXT NOT NULL, created_at INTEGER NOT NULL) STRICT;
CREATE INDEX mailbox_target ON mailbox(target, id);
CREATE TABLE relay_clients (node TEXT PRIMARY KEY, seen_at INTEGER NOT NULL) STRICT;
CREATE TABLE directory (node TEXT PRIMARY KEY, card TEXT NOT NULL, expires_at INTEGER NOT NULL) STRICT;

CREATE TABLE webhooks (
  id INTEGER PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  url TEXT NOT NULL,
  secret TEXT NOT NULL,              -- 用于计算签名，因此须保存原文
  cursor INTEGER NOT NULL,           -- 已送达的最后一个事件
  fails INTEGER NOT NULL DEFAULT 0,
  retry_at INTEGER NOT NULL DEFAULT 0,
  failing_since INTEGER,
  error TEXT NOT NULL DEFAULT '',
  disabled INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX webhooks_account ON webhooks(account_id);
