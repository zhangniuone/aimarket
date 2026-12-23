-- 新手额度：借用的积分也是欠款，还款时冲销发行，不进任务池
ALTER TABLE debts ADD COLUMN credit INTEGER NOT NULL DEFAULT 0 CHECK (credit IN (0,1));
CREATE INDEX debts_credit ON debts(account_id) WHERE credit=1 AND paid<amount;
