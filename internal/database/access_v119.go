package database

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/jmoiron/sqlx"
)

func migrateV119(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 ALTER TABLE access_events ADD COLUMN seal TEXT NOT NULL DEFAULT '';
 CREATE TABLE access_chain(id INTEGER PRIMARY KEY CHECK(id=1),anchor TEXT NOT NULL,tip TEXT NOT NULL,last_seq INTEGER NOT NULL);
 INSERT INTO access_chain VALUES(1,'','',0);`)
	if err != nil {
		return err
	}
	return SealAccessEvents(context.Background(), tx)
}

// The canonical payload has an explicit field order. An external trusted
// checkpoint is still needed against complete replacement of the database.
const auditPayload = `SELECT seq,json_array(seq,at,kind,actor,client,session,project,service,host,target,account,operation,purpose,grant_id,revision,credential,version,use_id,owner_id),seal FROM access_events WHERE seq>? ORDER BY seq`

func auditDigest(previous, payload string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(previous+"\n"+payload)))
}

func SealAccessEvents(ctx context.Context, tx *sqlx.Tx) error {
	var previous string
	var last int64
	if err := tx.QueryRowContext(ctx, "SELECT tip,last_seq FROM access_chain WHERE id=1").Scan(&previous, &last); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, auditPayload, last)
	if err != nil {
		return err
	}
	defer rows.Close()
	type seal struct {
		seq    int64
		digest string
	}
	var batch []seal
	for rows.Next() {
		var payload, current string
		if err = rows.Scan(&last, &payload, &current); err != nil {
			return err
		}
		if current != "" {
			return errBrokenChain
		}
		previous = auditDigest(previous, payload)
		batch = append(batch, seal{last, previous})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	for _, item := range batch {
		if _, err = tx.ExecContext(ctx, "UPDATE access_events SET seal=? WHERE seq=?", item.digest, item.seq); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE access_chain SET tip=?,last_seq=? WHERE id=1", previous, last)
	return err
}

var errBrokenChain = errors.New("audit chain mismatch")

func VerifyAccessEvents(ctx context.Context, tx *sqlx.Tx) error {
	var previous, tip string
	var last int64
	if err := tx.QueryRowContext(ctx, "SELECT anchor,tip,last_seq FROM access_chain WHERE id=1").Scan(&previous, &tip, &last); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, auditPayload, 0)
	if err != nil {
		return err
	}
	defer rows.Close()
	var seq int64
	type jump struct {
		Before int64
		End    int64
		Seal   string
	}
	var links []jump
	if err := tx.SelectContext(ctx, &links, "SELECT before_seq AS [before],end_seq AS [end],end_seal AS seal FROM access_chain_links ORDER BY before_seq"); err != nil {
		return err
	}
	for rows.Next() {
		var payload, current string
		if err = rows.Scan(&seq, &payload, &current); err != nil {
			return err
		}
		if current != auditDigest(previous, payload) {
			return errBrokenChain
		}
		previous = current
		if len(links) > 0 && links[0].Before == seq {
			previous, seq = links[0].Seal, links[0].End
			links = links[1:]
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(links) != 0 || previous != tip || (seq != 0 && seq != last) {
		return errBrokenChain
	}
	return nil
}
