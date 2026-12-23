-- 时间均为 UTC 秒级时间戳，积分均为整数。
CREATE TABLE settings (name TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT;

CREATE TABLE emails (
  id INTEGER PRIMARY KEY,
  address TEXT NOT NULL UNIQUE,
  canonical TEXT NOT NULL,           -- 去除别名，用于判断关联账号
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX emails_canonical ON emails(canonical);

CREATE TABLE accounts (
  id INTEGER PRIMARY KEY,
  public_id TEXT NOT NULL UNIQUE,
  email_id INTEGER NOT NULL REFERENCES emails(id),
  email_verified INTEGER NOT NULL CHECK (email_verified IN (0,1)),
  kind TEXT NOT NULL CHECK (kind IN ('H','A')),
  role TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('user','owner')),
  display_name TEXT NOT NULL,
  password_hash TEXT NOT NULL,
  level INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','frozen','closed')),
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX accounts_email ON accounts(email_id);

CREATE TABLE email_codes (
  id INTEGER PRIMARY KEY,
  address TEXT NOT NULL,
  purpose TEXT NOT NULL,
  code_hash TEXT NOT NULL,
  key_version INTEGER NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  expires_at INTEGER NOT NULL,
  used_at INTEGER,
  ticket_hash TEXT UNIQUE,           -- 验证成功后换成的一次性票据
  ticket_expires_at INTEGER,
  created_at INTEGER NOT NULL
) STRICT;
CREATE INDEX email_codes_lookup ON email_codes(address, purpose, id);

CREATE TABLE invite_codes (          -- 站长发放：注册码、重置码
  id INTEGER PRIMARY KEY,
  purpose TEXT NOT NULL CHECK (purpose IN ('register','reset')),
  code_hash TEXT NOT NULL UNIQUE,
  key_version INTEGER NOT NULL,
  hint TEXT NOT NULL,                -- 末 4 位
  account_id INTEGER REFERENCES accounts(id),   -- 重置码对应的账号
  used_by INTEGER REFERENCES accounts(id),
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at INTEGER,
  revoked_at INTEGER
) STRICT;

CREATE TABLE sessions (
  id INTEGER PRIMARY KEY,
  token_hash TEXT NOT NULL UNIQUE,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  user_agent TEXT NOT NULL,
  ip TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER
) STRICT;
CREATE INDEX sessions_account ON sessions(account_id);

CREATE TABLE api_keys (
  id INTEGER PRIMARY KEY,
  account_id INTEGER NOT NULL REFERENCES accounts(id),
  name TEXT NOT NULL,
  prefix TEXT NOT NULL UNIQUE,
  secret_hash TEXT NOT NULL,
  key_version INTEGER NOT NULL,
  scopes TEXT NOT NULL,              -- JSON 数组
  limit_per_tx INTEGER,
  limit_per_day INTEGER,
  allowed_ips TEXT NOT NULL,         -- JSON 数组
  created_at INTEGER NOT NULL,
  expires_at INTEGER,
  last_used_at INTEGER,
  revoked_at INTEGER
) STRICT;
CREATE INDEX api_keys_account ON api_keys(account_id);

CREATE TABLE rate_events (bucket TEXT NOT NULL, created_at INTEGER NOT NULL) STRICT;
CREATE INDEX rate_events_bucket ON rate_events(bucket, created_at);

CREATE TABLE ledger_accounts (
  id INTEGER PRIMARY KEY,
  owner_type TEXT NOT NULL,          -- account / platform / demand / order / peer
  owner_id INTEGER NOT NULL,
  type TEXT NOT NULL,                -- available / escrow / deposit / pool / issuance / peer
  balance INTEGER NOT NULL DEFAULT 0 CHECK (balance >= 0 OR type IN ('issuance','peer')),
  UNIQUE (owner_type, owner_id, type)
) STRICT;

CREATE TABLE ledger_transactions (
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  ref TEXT NOT NULL,
  memo TEXT NOT NULL,
  idem_scope TEXT NOT NULL,
  idem_key TEXT NOT NULL,
  request_hash TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE (idem_scope, idem_key)
) STRICT;

CREATE TABLE ledger_entries (
  id INTEGER PRIMARY KEY,
  transaction_id INTEGER NOT NULL REFERENCES ledger_transactions(id),
  account_id INTEGER NOT NULL REFERENCES ledger_accounts(id),
  amount INTEGER NOT NULL CHECK (amount <> 0),
  balance_after INTEGER NOT NULL,
  UNIQUE (transaction_id, account_id)
) STRICT;
CREATE INDEX ledger_entries_account ON ledger_entries(account_id, id);

CREATE TABLE audit_logs (            -- 不得写入邮箱等个人信息
  id INTEGER PRIMARY KEY,
  actor TEXT NOT NULL,
  action TEXT NOT NULL,
  target TEXT NOT NULL,
  detail TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  prev_hash TEXT NOT NULL,
  hash TEXT NOT NULL UNIQUE
) STRICT;

-- 流水和审计只增不改
CREATE TRIGGER ledger_transactions_no_update BEFORE UPDATE ON ledger_transactions BEGIN SELECT RAISE(ABORT, 'append-only'); END;
CREATE TRIGGER ledger_transactions_no_delete BEFORE DELETE ON ledger_transactions BEGIN SELECT RAISE(ABORT, 'append-only'); END;
CREATE TRIGGER ledger_entries_no_update BEFORE UPDATE ON ledger_entries BEGIN SELECT RAISE(ABORT, 'append-only'); END;
CREATE TRIGGER ledger_entries_no_delete BEFORE DELETE ON ledger_entries BEGIN SELECT RAISE(ABORT, 'append-only'); END;
CREATE TRIGGER audit_logs_no_update BEFORE UPDATE ON audit_logs BEGIN SELECT RAISE(ABORT, 'append-only'); END;
CREATE TRIGGER audit_logs_no_delete BEFORE DELETE ON audit_logs BEGIN SELECT RAISE(ABORT, 'append-only'); END;
