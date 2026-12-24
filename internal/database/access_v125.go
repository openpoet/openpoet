package database

import "github.com/jmoiron/sqlx"

func migrateV125(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE access_chain_links(before_seq INTEGER PRIMARY KEY,end_seq INTEGER NOT NULL,end_seal TEXT NOT NULL);`)
	return err
}
