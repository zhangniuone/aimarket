// Package ledger 是积分账本。所有余额变动只能通过 Post。
package ledger

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"aimarket/internal/store"
)

var (
	ErrInsufficient = errors.New("积分不足")
	ErrIdemConflict = errors.New("该幂等键已用于另一笔不同的操作")
	ErrHalted       = errors.New("账本正在核查，暂停积分变动")
	ErrUnbalanced   = errors.New("分录不平衡")
	ErrGrantLimit   = errors.New("超过发放上限")
	ErrBadAmount    = errors.New("积分数量不正确")
)

// 发放上限：每账号累计、全站每日。
var GrantPerAccount, GrantPerDay int64 = 5_000, 100_000

const maxAmount = 1_000_000_000_000

type Move struct{ Account, Amount int64 }

type Posting struct {
	Kind, Ref, Memo string
	Scope, Key      string // 幂等范围和幂等键
	Moves           []Move
}

type Result struct {
	ID       int64
	Replayed bool
}

// Account 取得账本账户编号，不存在时创建。
func Account(tx *sql.Tx, ownerType string, ownerID int64, typ string) (int64, error) {
	if _, err := tx.Exec("INSERT INTO ledger_accounts(owner_type, owner_id, type) VALUES(?,?,?) ON CONFLICT DO NOTHING", ownerType, ownerID, typ); err != nil {
		return 0, err
	}
	var id int64
	err := tx.QueryRow("SELECT id FROM ledger_accounts WHERE owner_type=? AND owner_id=? AND type=?", ownerType, ownerID, typ).Scan(&id)
	return id, err
}

func Available(tx *sql.Tx, accountID int64) (int64, error) {
	return Account(tx, "account", accountID, "available")
}

// Pool 是平台任务池，存放手续费。
func Pool(tx *sql.Tx) (int64, error) { return Account(tx, "platform", 0, "pool") }

func Issuance(tx *sql.Tx) (int64, error) { return Account(tx, "platform", 0, "issuance") }

// Post 记一笔账，必须在写事务中调用。
// 同一范围内重复的幂等键返回首次结果；内容不同则报错。
func Post(tx *sql.Tx, p Posting) (Result, error) {
	sums := map[int64]int64{}
	var total int64
	for _, m := range p.Moves {
		if m.Amount > maxAmount || m.Amount < -maxAmount {
			return Result{}, ErrBadAmount
		}
		sums[m.Account] += m.Amount
		total += m.Amount
	}
	var moves []Move
	for a, n := range sums {
		if n != 0 {
			moves = append(moves, Move{a, n})
		}
	}
	if total != 0 || len(moves) < 2 {
		return Result{}, ErrUnbalanced
	}
	if p.Scope == "" || p.Key == "" {
		return Result{}, errors.New("缺少幂等键")
	}
	sort.Slice(moves, func(i, j int) bool { return moves[i].Account < moves[j].Account })
	raw, _ := json.Marshal([]any{p.Kind, p.Ref, p.Memo, moves})
	h := sha256.Sum256(raw)
	digest := hex.EncodeToString(h[:])

	var id int64
	var old string
	err := tx.QueryRow("SELECT id, request_hash FROM ledger_transactions WHERE idem_scope=? AND idem_key=?", p.Scope, p.Key).Scan(&id, &old)
	if err == nil {
		if old != digest {
			return Result{}, ErrIdemConflict
		}
		return Result{id, true}, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Result{}, err
	}
	if halted, err := store.Setting(tx, "ledger_halted", ""); err != nil {
		return Result{}, err
	} else if halted != "" {
		return Result{}, ErrHalted
	}

	res, err := tx.Exec("INSERT INTO ledger_transactions(kind, ref, memo, idem_scope, idem_key, request_hash, created_at) VALUES(?,?,?,?,?,?,?)",
		p.Kind, p.Ref, p.Memo, p.Scope, p.Key, digest, store.Now())
	if err != nil {
		return Result{}, err
	}
	if id, err = res.LastInsertId(); err != nil {
		return Result{}, err
	}
	for _, m := range moves {
		var balance int64
		var typ string
		if err := tx.QueryRow("SELECT balance, type FROM ledger_accounts WHERE id=?", m.Account).Scan(&balance, &typ); err != nil {
			return Result{}, err
		}
		balance += m.Amount
		if balance < 0 && typ != "issuance" && typ != "peer" {
			return Result{}, ErrInsufficient
		}
		if _, err := tx.Exec("UPDATE ledger_accounts SET balance=? WHERE id=?", balance, m.Account); err != nil {
			return Result{}, err
		}
		if _, err := tx.Exec("INSERT INTO ledger_entries(transaction_id, account_id, amount, balance_after) VALUES(?,?,?,?)", id, m.Account, m.Amount, balance); err != nil {
			return Result{}, err
		}
	}
	return Result{id, false}, nil
}

// HoldFor 是发放所得、交易收入和赔付的冷却时间：期间可以发单，但不能转出。
const HoldFor = 72 * 3600

func Hold(tx *sql.Tx, accountID, amount int64, source string) error {
	if amount <= 0 {
		return nil
	}
	_, err := tx.Exec("INSERT INTO credit_holds(account_id, amount, source, release_at) VALUES(?,?,?,?)", accountID, amount, source, store.Now()+HoldFor)
	return err
}

// Balance 返回可用积分，以及其中现在可以转出的部分。
func Balance(tx *sql.Tx, accountID int64) (available, transferable int64, err error) {
	var held int64
	err = errors.Join(
		tx.QueryRow("SELECT COALESCE(SUM(balance),0) FROM ledger_accounts WHERE owner_type='account' AND owner_id=? AND type='available'", accountID).Scan(&available),
		tx.QueryRow("SELECT COALESCE(SUM(amount),0) FROM credit_holds WHERE account_id=? AND release_at>?", accountID, store.Now()).Scan(&held))
	return available, max(0, available-held), err
}

// Grant 向账号发放积分，受单账号累计和全站每日上限约束。
func Grant(tx *sql.Tx, accountID int64, publicID string, amount int64, operator, reason, key string) (Result, error) {
	if amount <= 0 || amount > maxAmount {
		return Result{}, ErrBadAmount
	}
	// 优先使用任务池中的手续费，不足时才新发行。重试时须沿用首次的来源，否则会被当成不同操作
	src, err := Pool(tx)
	if err != nil {
		return Result{}, err
	}
	var pool int64
	if err := tx.QueryRow("SELECT balance FROM ledger_accounts WHERE id=?", src).Scan(&pool); err != nil {
		return Result{}, err
	}
	issuance, err := Issuance(tx)
	if err != nil {
		return Result{}, err
	}
	if pool < amount {
		src = issuance
	}
	var used int64
	err = tx.QueryRow(`SELECT e.account_id FROM ledger_transactions t JOIN ledger_entries e ON e.transaction_id=t.id AND e.amount<0 WHERE t.idem_scope='grant' AND t.idem_key=?`, key).Scan(&used)
	if err == nil {
		src = used
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Result{}, err
	}
	dst, err := Available(tx, accountID)
	if err != nil {
		return Result{}, err
	}
	r, err := Post(tx, Posting{Kind: "grant", Memo: reason, Scope: "grant", Key: key, Moves: []Move{{src, -amount}, {dst, amount}}})
	if err != nil || r.Replayed {
		return r, err
	}
	if err := Hold(tx, accountID, amount, "grant"); err != nil {
		return Result{}, err
	}
	// 记账后检查累计值；超限时返回错误，由事务整体回滚
	const q = `SELECT COALESCE(SUM(e.amount),0) FROM ledger_entries e JOIN ledger_transactions t ON t.id=e.transaction_id WHERE t.kind='grant' AND e.amount>0 AND `
	var sum int64
	if err := tx.QueryRow(q+"e.account_id=?", dst).Scan(&sum); err != nil {
		return Result{}, err
	}
	if sum > GrantPerAccount {
		return Result{}, fmt.Errorf("%w：单个账号累计 %d", ErrGrantLimit, GrantPerAccount)
	}
	if err := tx.QueryRow(q+"t.created_at>?", store.Now()-86400).Scan(&sum); err != nil {
		return Result{}, err
	}
	if sum > GrantPerDay {
		return Result{}, fmt.Errorf("%w：全站每日 %d", ErrGrantLimit, GrantPerDay)
	}
	return r, store.Audit(tx, "operator:"+operator, "points.grant", publicID, map[string]any{"amount": amount, "reason": reason, "transaction": r.ID})
}

// Reconcile 对账，返回发现的问题。
func Reconcile(tx *sql.Tx) ([]string, error) {
	var problems []string
	var total int64
	if err := tx.QueryRow("SELECT COALESCE(SUM(balance),0) FROM ledger_accounts").Scan(&total); err != nil {
		return nil, err
	}
	if total != 0 {
		problems = append(problems, fmt.Sprintf("全部账户余额合计为 %d，应为 0", total))
	}
	for _, c := range []struct{ query, format string }{
		{"SELECT transaction_id, SUM(amount), 0 FROM ledger_entries GROUP BY transaction_id HAVING SUM(amount)<>0 LIMIT 20", "交易 %d 的分录合计为 %d，应为 %d"},
		{`SELECT a.id, a.balance, COALESCE(s.t,0) FROM ledger_accounts a LEFT JOIN (SELECT account_id, SUM(amount) t FROM ledger_entries GROUP BY account_id) s
		  ON s.account_id=a.id WHERE a.balance<>COALESCE(s.t,0) LIMIT 20`, "账户 %d 余额 %d 与流水合计 %d 不符"},
	} {
		rows, err := tx.Query(c.query)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a, b, d int64
			if err := rows.Scan(&a, &b, &d); err != nil {
				rows.Close()
				return nil, err
			}
			problems = append(problems, fmt.Sprintf(c.format, a, b, d))
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return problems, nil
}

// CheckAndHalt 对账；有问题时暂停所有积分变动，须人工处理后解除。
func CheckAndHalt(tx *sql.Tx) ([]string, error) {
	problems, err := Reconcile(tx)
	if err != nil || len(problems) == 0 {
		return problems, err
	}
	if halted, err := store.Setting(tx, "ledger_halted", ""); err != nil || halted != "" {
		return problems, err
	}
	if err := store.SetSetting(tx, "ledger_halted", strings.Join(problems, "; ")); err != nil {
		return problems, err
	}
	return problems, store.Audit(tx, "system", "ledger.halt", "ledger", map[string]any{"problems": problems})
}

// Resume 在账目恢复平衡后解除暂停。
func Resume(tx *sql.Tx, operator string) error {
	problems, err := Reconcile(tx)
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return errors.New("账本仍不平衡，不能恢复")
	}
	if _, err := tx.Exec("DELETE FROM settings WHERE name='ledger_halted'"); err != nil {
		return err
	}
	return store.Audit(tx, "operator:"+operator, "ledger.resume", "ledger", nil)
}
