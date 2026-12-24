package database

import "github.com/jmoiron/sqlx"

func migrateV110(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_migration_items(
 source_ref TEXT PRIMARY KEY NOT NULL, kind TEXT NOT NULL, credential TEXT NOT NULL REFERENCES access_credentials,
 service TEXT NOT NULL REFERENCES access_services, version INTEGER NOT NULL,
 handle TEXT UNIQUE NOT NULL,receipt TEXT UNIQUE NOT NULL, state TEXT NOT NULL CHECK(state IN ('planned','staged','verified','consumed','active')),
 updated_at INTEGER NOT NULL, UNIQUE(credential,version)
 );
 CREATE TABLE access_daily_totals(
 day TEXT NOT NULL,kind TEXT NOT NULL,total INTEGER NOT NULL, PRIMARY KEY(day,kind)
 );
 CREATE TABLE access_retention_checkpoints(
 id INTEGER PRIMARY KEY CHECK(id=1), watermark INTEGER NOT NULL, pruned_before INTEGER NOT NULL
 );
 INSERT INTO access_retention_checkpoints VALUES(1,0,0);
 `)
	return err
}
