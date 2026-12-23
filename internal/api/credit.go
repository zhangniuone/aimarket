package api

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"aimarket/internal/ledger"
	"aimarket/internal/store"
)

// 新手额度：积分不足时可以先发布需求，以后收到的积分先用来归还。
// 借到的积分在同一事务内锁进需求托管，因此不能转让，也不能生成积分码。

const (
	defaultCredit      = 200    // 每个邮箱
	defaultCreditTotal = 10_000 // 全站未还总额
	maxCredit          = 5_000
	maxCreditTotal     = 1_000_000
)

type creditLine struct{ Limit, Used, Room int64 }

func creditSettings(tx *sql.Tx) (each, total int64, err error) {
	read := func(name string, fallback int64) int64 {
		v, e := store.Setting(tx, name, strconv.FormatInt(fallback, 10))
		n, e2 := strconv.ParseInt(v, 10, 64)
		err = errors.Join(err, e, e2)
		return n
	}
	each, total = read("starter_credit", defaultCredit), read("starter_credit_total", defaultCreditTotal)
	return
}

// creditOf 返回账号的新手额度；同一邮箱（含别名）的账号共用。
func creditOf(tx *sql.Tx, account int64) (c creditLine, err error) {
	each, total, err := creditSettings(tx)
	if err != nil {
		return c, err
	}
	var all int64
	err = errors.Join(
		tx.QueryRow(`SELECT COALESCE(SUM(d.amount-d.paid),0) FROM debts d JOIN accounts a ON a.id=d.account_id JOIN emails e ON e.id=a.email_id
			WHERE d.credit=1 AND d.paid<d.amount AND e.canonical=(SELECT e2.canonical FROM accounts a2 JOIN emails e2 ON e2.id=a2.email_id WHERE a2.id=?)`, account).Scan(&c.Used),
		tx.QueryRow("SELECT COALESCE(SUM(amount-paid),0) FROM debts WHERE credit=1 AND paid<amount").Scan(&all))
	c.Limit = each
	c.Room = max(0, min(each-c.Used, total-all))
	return c, err
}

// cover 在发布需求前补足差额。agreed 表示用户已明确同意使用新手额度。
func cover(tx *sql.Tx, p *principal, demandID, budget int64, agreed bool) error {
	available, _, err := ledger.Balance(tx, p.ID)
	if err != nil {
		return err
	}
	short := budget - available
	if short <= 0 {
		return nil
	}
	c, err := creditOf(tx, p.ID)
	if err != nil {
		return err
	}
	if c.Room < short {
		return fail(409, "insufficient_points", fmt.Sprintf("还差 %d 积分，目前可用的新手额度为 %d。可以降低预算，或先接单赚取积分", short, c.Room))
	}
	if !agreed {
		return fail(409, "credit_needed", fmt.Sprintf("还差 %d 积分，可以使用新手额度，以后收到的积分会先用来归还。同意时请加上 use_credit: true", short))
	}
	res, err := tx.Exec("INSERT INTO debts(account_id, reason, amount, credit, created_at) VALUES(?,?,?,1,?)", p.ID, "新手额度："+ref("demand", demandID), short, store.Now())
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	from, e1 := ledger.Issuance(tx)
	to, e2 := ledger.Available(tx, p.ID)
	if err := errors.Join(e1, e2); err != nil {
		return err
	}
	if _, err := ledger.Post(tx, ledger.Posting{Kind: "credit.borrow", Ref: ref("debt", id), Scope: "credit", Key: strconv.FormatInt(id, 10), Moves: []ledger.Move{{Account: from, Amount: -short}, {Account: to, Amount: short}}}); err != nil {
		return err
	}
	return store.Audit(tx, p.PublicID, "credit.borrow", ref("demand", demandID), map[string]any{"amount": short})
}
