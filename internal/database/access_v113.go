package database

import "github.com/jmoiron/sqlx"

func migrateV113(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 ALTER TABLE access_requests RENAME TO access_requests_old;
 CREATE TABLE access_requests(
 id TEXT PRIMARY KEY NOT NULL, agent TEXT NOT NULL,client TEXT NOT NULL,session TEXT NOT NULL,
 project INTEGER NOT NULL,service TEXT NOT NULL,operation TEXT NOT NULL,purpose TEXT NOT NULL,
 credential TEXT NOT NULL, delivery TEXT NOT NULL, owner TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','approved','declined','revoked','expired')), created_at INTEGER NOT NULL
 );
 INSERT INTO access_requests SELECT * FROM access_requests_old;
 DROP TABLE access_requests_old;
 CREATE UNIQUE INDEX access_equivalent_request ON access_requests(agent,client,project,service,operation,purpose,credential,delivery) WHERE state IN ('pending','declined');`)
	return err
}
