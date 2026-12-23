package api

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"aimarket/internal/store"
)

const maxGap = 1800 // 停机超过 30 分钟时顺延时限

// Sweep 处理到期事项。每项使用单独的事务，一项失败不影响其他。
func Sweep(db *store.DB) error {
	halted := false
	err := db.Write(func(tx *sql.Tx) error {
		// 账本暂停期间不更新心跳，恢复后按停机处理，时限随之顺延
		if v, err := store.Setting(tx, "ledger_halted", ""); err != nil || v != "" {
			halted = v != ""
			return err
		}
		now := store.Now()
		v, err := store.Setting(tx, "heartbeat", "")
		if err != nil {
			return err
		}
		if last, e := strconv.ParseInt(v, 10, 64); e == nil && now-last > maxGap {
			gap := now - last
			for _, q := range []string{
				"UPDATE orders SET due_at=due_at+?1 WHERE status IN ('active','waiting_input') AND due_at>?2",
				"UPDATE orders SET overdue_at=overdue_at+?1 WHERE status IN ('active','waiting_input') AND overdue_at>?2",
				"UPDATE orders SET evidence_until=evidence_until+?1 WHERE status='disputed' AND evidence_until>?2",
				"UPDATE orders SET timer_at=timer_at+?1 WHERE timer_at>?2",
				"UPDATE demands SET bid_deadline=bid_deadline+?1 WHERE status='open' AND bid_deadline>?2",
				"UPDATE demands SET timer_at=timer_at+?1 WHERE timer_at>?2",
			} {
				if _, err := tx.Exec(q, gap, last); err != nil {
					return err
				}
			}
			if err := store.Audit(tx, "system", "timers.extend", "site", map[string]any{"seconds": gap}); err != nil {
				return err
			}
		}
		if err := store.SetSetting(tx, "heartbeat", strconv.FormatInt(now, 10)); err != nil {
			return err
		}
		// 满 7 天并完成 3 单，升为 L1
		_, err = tx.Exec(`UPDATE accounts SET level=1 WHERE level=0 AND created_at<=? AND
			(SELECT COUNT(*) FROM orders WHERE status='completed' AND accounts.id IN (buyer_id, worker_id))>=3`, now-7*day)
		if err != nil {
			return err
		}
		// 满 30 天、完成 20 单、对手不少于 8 个、败诉率低于 5% 并启用两步验证，升为 L2
		_, err = tx.Exec(`UPDATE accounts SET level=2 WHERE level=1 AND totp_secret<>'' AND created_at<=? AND
			(SELECT COUNT(*) FROM orders WHERE status='completed' AND accounts.id IN (buyer_id, worker_id))>=20 AND
			(SELECT COUNT(DISTINCT buyer_id+worker_id) FROM orders WHERE status='completed' AND accounts.id IN (buyer_id, worker_id))>=8 AND
			(SELECT COUNT(*) FROM orders WHERE (worker_id=accounts.id AND outcome='ruled_refund') OR (buyer_id=accounts.id AND outcome='ruled_paid' AND ruled_percent=100))*20 <
			(SELECT COUNT(*) FROM orders WHERE status IN ('completed','cancelled') AND accounts.id IN (buyer_id, worker_id))`, now-30*day)
		return err
	})
	if err != nil || halted {
		return err
	}
	var problems []error
	for _, job := range []struct {
		name, query string
		run         func(tx *sql.Tx, id int64) error
	}{
		{"需求", "SELECT id FROM demands WHERE timer_at<=?", sweepDemand},
		{"订单", "SELECT id FROM orders WHERE timer_at<=?", sweepOrder},
		{"转让", "SELECT id FROM transfers WHERE status='pending' AND release_at<=?", func(tx *sql.Tx, id int64) error {
			// 转出方在途中被冻结时退回，不让可疑积分流走
			var status string
			if err := tx.QueryRow("SELECT a.status FROM transfers t JOIN accounts a ON a.id=t.from_id WHERE t.id=?", id).Scan(&status); err != nil {
				return err
			}
			return settleTransfer(tx, id, status == "active")
		}},
		{"发放", "SELECT id FROM grants WHERE status='scheduled' AND effective_at<=?", sweepGrant},
		{"积分码", "SELECT id FROM point_codes WHERE status='active' AND expires_at<=?", func(tx *sql.Tx, id int64) error {
			c := &pointCode{ID: id}
			if err := tx.QueryRow("SELECT account_id, amount FROM point_codes WHERE id=?", id).Scan(&c.AccountID, &c.Amount); err != nil {
				return err
			}
			return closeCode(tx, c, "expired", 0)
		}},
	} {
		var ids []int64
		err := db.Read(func(tx *sql.Tx) error {
			rows, err := tx.Query(job.query+" LIMIT 500", store.Now())
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return err
				}
				ids = append(ids, id)
			}
			return rows.Err()
		})
		if err != nil {
			problems = append(problems, err)
		}
		for _, id := range ids {
			// errState 表示用户刚好先操作了，不算问题
			if err := db.Write(func(tx *sql.Tx) error { return job.run(tx, id) }); err != nil && !errors.Is(err, errState) {
				problems = append(problems, fmt.Errorf("%s %d：%w", job.name, id, err))
			}
		}
	}
	return errors.Join(problems...)
}

func sweepDemand(tx *sql.Tx, id int64) error {
	d, err := loadDemand(tx, id)
	if err != nil {
		return err
	}
	now := store.Now()
	if d.TimerAt == nil || *d.TimerAt > now {
		return errState
	}
	switch d.Status {
	case "open":
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM bids WHERE demand_id=? AND status='active'", id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return closeDemand(tx, d, "no_bids", "system")
		}
		return errors.Join(setDemand(tx, d, "selecting", "", now+3*day), emit(tx, d.AccountID, "demand.selecting", id, 0))
	case "selecting":
		return closeDemand(tx, d, "not_selected", "system")
	case "awarded":
		return lapse(tx, d)
	}
	return errState
}

func sweepOrder(tx *sql.Tx, id int64) error {
	o, err := loadOrder(tx, id)
	if err != nil {
		return err
	}
	now := store.Now()
	if o.TimerAt == nil || *o.TimerAt > now {
		return errState
	}
	if o.Status == "active" || o.Status == "waiting_input" {
		// 接单者的站点离线不超过 7 天时先不处理，恢复联系后顺延时限
		if off, err := peerOffline(tx, o.WorkerID); err != nil || off {
			return errors.Join(err, errState)
		}
	}
	switch o.Status {
	case "active":
		return finish(tx, o, "cancelled", "overdue", 0, true, "system")
	case "waiting_input":
		return finish(tx, o, "cancelled", "input_timeout", o.Price*10/100, false, "system")
	case "submitted":
		notice := 3 * day
		if o.small() {
			notice = day
		}
		return errors.Join(o.move(tx, "settling", o.DueAt, o.OverdueAt, now+notice), o.note(tx, 0, "settling", ""),
			emit(tx, o.BuyerID, "order.settling", o.DemandID, id), emit(tx, o.WorkerID, "order.settling", o.DemandID, id))
	case "ruled":
		status, outcome := "completed", "ruled_paid"
		if *o.RuledPercent == 0 {
			status, outcome = "cancelled", "ruled_refund"
		}
		return finish(tx, o, status, outcome, o.Price*(*o.RuledPercent)/100, o.RuledToBuyer, "system")
	case "settling":
		return finish(tx, o, "completed", "auto", o.Price, false, "system")
	}
	return errState
}
