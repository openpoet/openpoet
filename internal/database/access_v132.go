package database

import "github.com/jmoiron/sqlx"

func migrateV132(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE access_cancellations(credential TEXT NOT NULL REFERENCES access_credentials(id) ON DELETE CASCADE,consumer TEXT NOT NULL,at INTEGER NOT NULL);
CREATE INDEX access_cancel_window ON access_cancellations(credential,at);`)
	return err
}
