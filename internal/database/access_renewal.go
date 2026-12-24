package database

import "github.com/jmoiron/sqlx"

func migrateV109(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_renewals(
 credential TEXT NOT NULL, version INTEGER NOT NULL, attempt TEXT NOT NULL UNIQUE, service TEXT NOT NULL, operation TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('running','retry','challenge','renewed','discarded')),
 next_at INTEGER NOT NULL, tries INTEGER NOT NULL, expires_at INTEGER,
 PRIMARY KEY(credential,version),
 FOREIGN KEY(credential,version) REFERENCES access_versions(credential,version)
 );
 CREATE TABLE access_auth_challenges(
 id TEXT PRIMARY KEY NOT NULL,credential TEXT NOT NULL REFERENCES access_credentials,
 version INTEGER NOT NULL,reason TEXT NOT NULL,opened_at INTEGER NOT NULL,closed_at INTEGER
 );
 CREATE UNIQUE INDEX access_pending_auth ON access_auth_challenges(credential) WHERE closed_at IS NULL;
 `)
	return err
}
