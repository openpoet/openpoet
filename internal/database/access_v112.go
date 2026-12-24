package database

import "github.com/jmoiron/sqlx"

func migrateV112(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_version_scopes(
 credential TEXT NOT NULL,version INTEGER NOT NULL,service TEXT NOT NULL,operation TEXT NOT NULL,
 PRIMARY KEY(credential,version,service,operation),
 FOREIGN KEY(credential,version) REFERENCES access_versions(credential,version));
 INSERT INTO access_version_scopes SELECT credential,version+1,service,operation FROM access_renewals WHERE state='renewed';`)
	return err
}
