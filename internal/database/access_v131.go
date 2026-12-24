package database

import "github.com/jmoiron/sqlx"

func migrateV131(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE access_unconfirmed(grant_id TEXT PRIMARY KEY REFERENCES access_grants(id) ON DELETE CASCADE);
INSERT OR IGNORE INTO access_unconfirmed SELECT g.id FROM access_grants g JOIN access_events e ON e.grant_id=g.id WHERE e.kind='closed_unconfirmed';`)
	return err
}
