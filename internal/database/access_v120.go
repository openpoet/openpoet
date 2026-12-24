package database

import "github.com/jmoiron/sqlx"

func migrateV120(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE access_recipients(credential TEXT,version INTEGER,consumer TEXT NOT NULL,client TEXT NOT NULL,delivery TEXT NOT NULL,
 PRIMARY KEY(credential,version), FOREIGN KEY(credential,version) REFERENCES access_versions(credential,version));`)
	return err
}
