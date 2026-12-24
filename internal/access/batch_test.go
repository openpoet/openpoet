package access

import (
	"context"
	"github.com/jmoiron/sqlx"
	"os"
	"testing"
	"time"
)

func TestPruneBatch(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	total := 1100
	if os.Getenv("OPENPOET_TEST_LARGE_PRUNE") == "1" {
		total = 50000
	}
	check(t, f.write(ctx, func(tx *sqlx.Tx) error {
		_, e := tx.Exec(`WITH RECURSIVE ids(n) AS(SELECT 1 UNION ALL SELECT n+1 FROM ids WHERE n<?)
 INSERT INTO access_events(seq,at,kind,actor,client,session,project,service,host,target,account,operation,purpose,grant_id,revision,credential,version,use_id)
 SELECT n,?,'synthetic','','','',0,'','','','','','','',0,'',0,'' FROM ids`, total, f.clock.Unix())
		return e
	}))
	f.clock = f.clock.Add(91 * 24 * time.Hour)
	_, e := f.db.Exec("CREATE TRIGGER fail_part BEFORE DELETE ON access_events WHEN OLD.seq=800 BEGIN SELECT RAISE(ABORT,'interrupt');END")
	check(t, e)
	started := time.Now()
	if f.Prune(ctx) == nil {
		t.Fatal("missed interruption")
	}
	var n int
	check(t, f.db.Get(&n, "SELECT count(*) FROM access_events"))
	t.Logf("rows committed before interruption %d elapsed %s", total-n, time.Since(started))
	if n >= total || n < total-799 {
		t.Fatal("no bounded commits")
	}
	_, e = f.db.Exec("DROP TRIGGER fail_part")
	check(t, e)
	op, cancel := context.WithCancel(ctx)
	done := make(chan time.Duration, 1)
	go func() {
		var longest time.Duration
		for op.Err() == nil {
			start := time.Now()
			_, _ = f.db.ExecContext(op, "UPDATE projects SET name=name WHERE id=-1")
			longest = max(longest, time.Since(start))
			time.Sleep(2 * time.Millisecond)
		}
		done <- longest
	}()
	e = f.Prune(ctx)
	cancel()
	t.Logf("peak competing writer wait %s", <-done)
	check(t, e)
	check(t, f.db.Get(&n, "SELECT sum(total) FROM access_daily_totals"))
	if n != total {
		t.Fatal("aggregate lost or duplicated")
	}
	check(t, New(f.db, f.mem, f.now).startupErr)
}
