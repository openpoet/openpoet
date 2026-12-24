package access

import (
	"context"
	"github.com/jmoiron/sqlx"
	"openpoet/internal/database"
	"time"
)

// Prune aggregates in UTC before removing detail. Only the day, fixed
// event class and count survive. Live grants and cuts are policy state.
func (b *Broker) Prune(ctx context.Context) error {
	now := b.now().UTC()
	cutoff := now.Add(-90 * 24 * time.Hour).Unix()
	firstDay := now.AddDate(-1, 0, 0).Format("2006-01-02")
	err := b.write(ctx, func(tx *sqlx.Tx) error {
		if database.VerifyAccessEvents(ctx, tx) != nil {
			return ErrUnavailable
		}
		var last int64
		if tx.GetContext(ctx, &last, "SELECT pruned_before FROM access_retention_checkpoints WHERE id=1") != nil || cutoff < last {
			return ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO access_daily_totals(day,kind,total)
 SELECT date(at,'unixepoch'),kind,count(*) FROM access_events WHERE at<? GROUP BY date(at,'unixepoch'),kind
 ON CONFLICT(day,kind) DO UPDATE SET total=total+excluded.total`, cutoff); err != nil {
			return ErrUnavailable
		}
		if _, err := tx.ExecContext(ctx, `UPDATE access_retention_checkpoints SET watermark=max(watermark,coalesce((SELECT max(seq) FROM access_events),0)),pruned_before=? WHERE id=1`, cutoff); err != nil {
			return ErrUnavailable
		}
		if err := bridgeExpired(ctx, tx, cutoff); err != nil {
			return err
		}
		const oldUses = "SELECT id FROM access_uses WHERE started_at<? AND state NOT IN ('queued','running','stopping')"
		for _, q := range []string{
			"DELETE FROM access_recycles WHERE discarded_at<?",
			"DELETE FROM access_deliveries WHERE use_id IN (" + oldUses + ")",
			"DELETE FROM access_receipts WHERE use_id IN (" + oldUses + ")",
			"DELETE FROM access_uses WHERE id IN (" + oldUses + ")",
			"DELETE FROM access_events WHERE at<?",
			"DELETE FROM access_incidents WHERE at<?",
			"DELETE FROM access_requests WHERE state IN ('approved','revoked','expired') AND created_at<?",
			"UPDATE access_requests SET session='' WHERE state='declined' AND created_at<?",
			"DELETE FROM access_auth_challenges WHERE closed_at<?",
		} {
			if _, err := tx.ExecContext(ctx, q, cutoff); err != nil {
				return ErrUnavailable
			}
		}
		if database.VerifyAccessEvents(ctx, tx) != nil {
			return ErrUnavailable
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM access_audit_fault"); err != nil {
			return ErrUnavailable
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM access_daily_totals WHERE day<?", firstDay); err != nil {
			return ErrUnavailable
		}
		return nil
	})
	if err != nil {
		return err
	}
	v, ok := b.vault.(WritableVault)
	if !ok {
		return nil
	}
	// Version handles are immutable and never reactivated. Forget is
	// idempotent so an interrupted sweep can be retried outside the writer.
	var refs []string
	if b.db.Reader().SelectContext(ctx, &refs, `SELECT v.handle FROM access_versions v WHERE v.active=0 AND NOT EXISTS(
 SELECT 1 FROM access_uses u JOIN access_grants g ON g.id=u.grant_id
 WHERE g.credential=v.credential AND u.version=v.version AND u.state IN ('queued','running','stopping'))`) != nil {
		return ErrUnavailable
	}
	for _, ref := range refs {
		if ctx.Err() != nil {
			return ErrUnavailable
		}
		v.Forget(ref)
	}
	return nil
}

// RunMaintenance is owned by the serving runtime. Tests and offline
// recovery can invoke a single sweep without creating a background task.
func (b *Broker) RunMaintenance(ctx context.Context, interval time.Duration, report func(error)) {
	if interval <= 0 {
		interval = time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		var ids []string
		err := b.db.Reader().SelectContext(ctx, &ids, `SELECT DISTINCT g.id FROM access_grants g JOIN access_recycles r ON r.grant_id=g.id WHERE (g.revoked_at IS NOT NULL OR r.recall=1) AND r.discarded_at IS NULL`)
		if err == nil {
			for _, id := range ids {
				op, stop := context.WithTimeout(ctx, 10*time.Second)
				_, e := b.recycle(op, id)
				stop()
				if e != nil {
					err = e
				}
			}
		}
		if e := b.Prune(ctx); e != nil {
			err = e
		}
		if err != nil && ctx.Err() == nil && report != nil {
			report(ErrUnavailable)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Preserve only the digest at the end of each expired sequence range.
// Event timestamps may move backwards. Never delete a surviving event
// merely to make the older ones a prefix of the chain.
func bridgeExpired(ctx context.Context, tx *sqlx.Tx, cutoff int64) error {
	type boundary struct {
		Seq, Prior, End int64
		Seal            string
	}
	var list []boundary
	if err := tx.SelectContext(ctx, &list, `SELECT e.seq,coalesce((SELECT max(seq) FROM access_events WHERE seq<e.seq),0) prior,coalesce(l.end_seq,e.seq) AS [end],coalesce(l.end_seal,e.seal) seal
 FROM access_events e LEFT JOIN access_chain_links l ON l.before_seq=e.seq WHERE e.at<? ORDER BY e.seq`, cutoff); err != nil {
		return err
	}
	for i := 0; i < len(list); {
		first := list[i].Prior
		j := i
		for j+1 < len(list) && list[j+1].Prior == list[j].Seq {
			j++
		}
		last := list[j]
		if _, err := tx.ExecContext(ctx, "DELETE FROM access_chain_links WHERE before_seq BETWEEN ? AND ?", first, last.Seq); err != nil {
			return err
		}
		if first == 0 {
			if _, err := tx.ExecContext(ctx, "UPDATE access_chain SET anchor=?", last.Seal); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, "INSERT INTO access_chain_links VALUES(?,?,?)", first, last.End, last.Seal); err != nil {
			return err
		}
		i = j + 1
	}
	return nil
}
