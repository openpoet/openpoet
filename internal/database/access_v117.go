package database

import "github.com/jmoiron/sqlx"

func migrateV117(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_cursor_gaps(low INTEGER NOT NULL, high INTEGER NOT NULL CHECK(high>low),PRIMARY KEY(low,high));`)
	return err
}
