package ledger

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"

	"aimarket/internal/store"
)

func open(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// fund 建立 n 个账户并各发放 amount 积分。
func fund(t *testing.T, db *store.DB, n int, amount int64) (ids []int64) {
	must(t, db.Write(func(tx *sql.Tx) error {
		src, err := Issuance(tx)
		must(t, err)
		for i := range n {
			a, err := Available(tx, int64(i+1))
			must(t, err)
			_, err = Post(tx, Posting{Kind: "seed", Scope: "seed", Key: fmt.Sprint(i), Moves: []Move{{src, -amount}, {a, amount}}})
			must(t, err)
			ids = append(ids, a)
		}
		return nil
	}))
	return
}

func move(db *store.DB, from, to, n int64, scope, key string) (r Result, err error) {
	err = db.Write(func(tx *sql.Tx) (err error) {
		r, err = Post(tx, Posting{Kind: "move", Scope: scope, Key: key, Moves: []Move{{from, -n}, {to, n}}})
		return
	})
	return
}

func balance(t *testing.T, db *store.DB, id int64) (n int64) {
	must(t, db.Read(func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT balance FROM ledger_accounts WHERE id=?", id).Scan(&n)
	}))
	return
}

func balanced(t *testing.T, db *store.DB) {
	t.Helper()
	must(t, db.Read(func(tx *sql.Tx) error {
		p, err := Reconcile(tx)
		if len(p) > 0 {
			t.Error(p)
		}
		return err
	}))
}

func TestConcurrentOverspendOnlyOneWins(t *testing.T) {
	db := open(t)
	a := fund(t, db, 2, 100)
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() { _, errs[i] = move(db, a[0], a[1], 80, "t", fmt.Sprint(i)) })
	}
	wg.Wait()
	ok := 0
	for _, e := range errs {
		if e == nil {
			ok++
		} else if !errors.Is(e, ErrInsufficient) {
			t.Error(e)
		}
	}
	if ok != 1 || balance(t, db, a[0]) != 20 || balance(t, db, a[1]) != 180 {
		t.Error(ok, balance(t, db, a[0]))
	}
	balanced(t, db)
}

func TestConcurrentRetryPostsOnce(t *testing.T) {
	db := open(t)
	a := fund(t, db, 2, 100)
	var wg sync.WaitGroup
	res := make([]Result, 16)
	for i := range res {
		wg.Go(func() { res[i], _ = move(db, a[0], a[1], 10, "t", "same") })
	}
	wg.Wait()
	fresh := 0
	for _, r := range res {
		if r.ID != res[0].ID || r.ID == 0 {
			t.Error("流水号不一致")
		}
		if !r.Replayed {
			fresh++
		}
	}
	if fresh != 1 || balance(t, db, a[0]) != 90 {
		t.Error(fresh, balance(t, db, a[0]))
	}
}

func TestSameKeyDifferentRequest(t *testing.T) {
	db := open(t)
	a := fund(t, db, 2, 100)
	_, err := move(db, a[0], a[1], 10, "t", "k")
	must(t, err)
	if _, err = move(db, a[0], a[1], 11, "t", "k"); !errors.Is(err, ErrIdemConflict) {
		t.Error(err)
	}
	if r, err := move(db, a[0], a[1], 11, "other", "k"); err != nil || r.Replayed {
		t.Error(r, err)
	}
}

func TestRejectsUnbalanced(t *testing.T) {
	db := open(t)
	a := fund(t, db, 2, 100)
	const huge = 1 << 62
	for _, m := range [][]Move{{{a[0], -5}, {a[1], 4}}, {{a[0], 0}, {a[1], 0}}, {{a[0], 5}, {a[0], -5}}, {}, {{a[0], huge}, {a[0], huge}, {a[1], huge}, {a[1], huge}}} {
		if err := db.Write(func(tx *sql.Tx) error {
			_, err := Post(tx, Posting{Kind: "bad", Scope: "t", Key: "z", Moves: m})
			return err
		}); !errors.Is(err, ErrUnbalanced) && !errors.Is(err, ErrBadAmount) {
			t.Error(m, err)
		}
	}
}

func TestFailureRollsBackEverything(t *testing.T) {
	db := open(t)
	a := fund(t, db, 2, 100)
	err := db.Write(func(tx *sql.Tx) error {
		_, err := Post(tx, Posting{Kind: "m", Scope: "t", Key: "1", Moves: []Move{{a[0], -50}, {a[1], 50}}})
		must(t, err)
		_, err = Post(tx, Posting{Kind: "m", Scope: "t", Key: "2", Moves: []Move{{a[0], -51}, {a[1], 51}}})
		return err
	})
	if !errors.Is(err, ErrInsufficient) || balance(t, db, a[0]) != 100 {
		t.Error(err, balance(t, db, a[0]))
	}
	balanced(t, db)
}

func TestRandomConcurrentActivityStaysBalanced(t *testing.T) {
	db := open(t)
	a := fund(t, db, 6, 500)
	var wg sync.WaitGroup
	for w := range 8 {
		rnd := rand.New(rand.NewPCG(7, uint64(w)))
		wg.Go(func() {
			for range 50 {
				i, j := rnd.IntN(6), rnd.IntN(6)
				move(db, a[i], a[j], int64(1+rnd.IntN(300)), "t", fmt.Sprint(rnd.IntN(250)))
			}
		})
	}
	wg.Wait()
	var sum int64
	for _, id := range a {
		n := balance(t, db, id)
		if n < 0 {
			t.Error("出现负余额")
		}
		sum += n
	}
	if sum != 3000 {
		t.Error(sum)
	}
	balanced(t, db)
}

func TestHistoryIsAppendOnly(t *testing.T) {
	db := open(t)
	fund(t, db, 1, 100)
	must(t, db.Write(func(tx *sql.Tx) error { return store.Audit(tx, "a", "b", "c", nil) }))
	for _, table := range []string{"ledger_entries", "ledger_transactions", "audit_logs"} {
		for _, q := range []string{"UPDATE " + table + " SET id=id+1000", "DELETE FROM " + table} {
			err := db.Write(func(tx *sql.Tx) error { _, err := tx.Exec(q); return err })
			if err == nil || !strings.Contains(err.Error(), "append-only") {
				t.Error(q, err)
			}
		}
	}
}

func TestTamperingHaltsLedgerUntilRepaired(t *testing.T) {
	db := open(t)
	a := fund(t, db, 2, 100)
	set := func(n int64) {
		must(t, db.Write(func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE ledger_accounts SET balance=? WHERE id=?", n, a[0])
			return err
		}))
	}
	set(9999)
	must(t, db.Write(func(tx *sql.Tx) error {
		p, err := CheckAndHalt(tx)
		if len(p) == 0 {
			t.Error("未发现篡改")
		}
		return err
	}))
	if _, err := move(db, a[0], a[1], 1, "t", "k"); !errors.Is(err, ErrHalted) {
		t.Error(err)
	}
	resume := func() error { return db.Write(func(tx *sql.Tx) error { return Resume(tx, "x") }) }
	if resume() == nil {
		t.Error("未修复就恢复了")
	}
	set(100)
	must(t, resume())
	_, err := move(db, a[0], a[1], 1, "t", "k")
	must(t, err)
}

func TestGrantLimits(t *testing.T) {
	db := open(t)
	defer func(d int64) { GrantPerDay = d }(GrantPerDay)
	must(t, db.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO emails VALUES(1,'a@b.c','a@b.c',0);
			INSERT INTO accounts(id,public_id,email_id,email_verified,kind,display_name,password_hash,created_at) VALUES(1,'x',1,1,'H','x','',0),(2,'y',1,1,'H','y','',0)`)
		return err
	}))
	GrantPerDay = 8000
	grant := func(acct, n int64, key string) (r Result, err error) {
		err = db.Write(func(tx *sql.Tx) (err error) {
			r, err = Grant(tx, acct, "H-X", n, "op", "平台任务", key)
			return
		})
		return
	}
	_, err := grant(1, 3000, "g1")
	must(t, err)
	if r, err := grant(1, 3000, "g1"); err != nil || !r.Replayed {
		t.Error(r, err)
	}
	if _, err := grant(1, 2001, "g2"); !errors.Is(err, ErrGrantLimit) {
		t.Error(err)
	}
	_, err = grant(1, 2000, "g3")
	must(t, err)
	if _, err := grant(2, 3001, "g4"); !errors.Is(err, ErrGrantLimit) {
		t.Error("每日上限未生效", err)
	}
	for _, n := range []int64{0, -5} {
		if _, err := grant(2, n, "g5"); !errors.Is(err, ErrBadAmount) {
			t.Error(n, err)
		}
	}
	balanced(t, db)
	must(t, db.Read(func(tx *sql.Tx) error {
		bad, err := store.VerifyAudit(tx)
		if bad != 0 {
			t.Error("审计链断裂")
		}
		return err
	}))
}
