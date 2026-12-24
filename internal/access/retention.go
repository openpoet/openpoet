package access

import (
	"context"
	"github.com/jmoiron/sqlx"
	"time"
)

// Prune aggregates in UTC before removing detail. Only the day, fixed
// event class and count survive. Live grants and cuts are policy state.
func (b *Broker) Prune(ctx context.Context) error {
	now := b.now().UTC()
	cutoff := now.Add(-90 * 24 * time.Hour).Unix()
	firstDay := now.AddDate(-1, 0, 0).Format("2006-01-02")
	return b.write(ctx, func(tx *sqlx.Tx) error {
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
		const oldUses = "SELECT id FROM access_uses WHERE started_at<? AND state NOT IN ('queued','running','stopping') AND NOT EXISTS(SELECT 1 FROM access_recycles r WHERE r.use_id=access_uses.id AND r.discarded_at IS NULL)"
		for _, q := range []string{
			"DELETE FROM access_recycles WHERE use_id IN (" + oldUses + ")",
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
		if _, err := tx.ExecContext(ctx, "DELETE FROM access_daily_totals WHERE day<?", firstDay); err != nil {
			return ErrUnavailable
		}
		return nil
	})
}
