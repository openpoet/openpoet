package database

import "github.com/jmoiron/sqlx"

func migrateV106(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_credentials (
   id TEXT PRIMARY KEY NOT NULL, owner TEXT NOT NULL REFERENCES access_principals,
   account TEXT NOT NULL REFERENCES access_accounts, provider TEXT NOT NULL, identity TEXT NOT NULL,
   enabled INTEGER NOT NULL DEFAULT 1
 );
 CREATE TABLE access_versions (
   credential TEXT NOT NULL REFERENCES access_credentials, version INTEGER NOT NULL CHECK(version>0),
   handle TEXT NOT NULL UNIQUE, expires_at INTEGER, active INTEGER NOT NULL CHECK(active IN (0,1)),
   PRIMARY KEY(credential,version)
 );
 CREATE UNIQUE INDEX access_one_active ON access_versions(credential) WHERE active=1;
 CREATE TABLE access_grants (
   id TEXT PRIMARY KEY NOT NULL, credential TEXT NOT NULL REFERENCES access_credentials,
   granted_by TEXT NOT NULL REFERENCES access_principals, consumer TEXT NOT NULL REFERENCES access_principals,
   client TEXT NOT NULL REFERENCES access_principals, project INTEGER NOT NULL,
   service TEXT NOT NULL, operation TEXT NOT NULL, purpose TEXT NOT NULL,
   executor TEXT NOT NULL, executor_revision TEXT NOT NULL, target_key TEXT NOT NULL,
   delivery TEXT NOT NULL CHECK(delivery IN ('mediated','isolated')),
   issued_at INTEGER NOT NULL, revision INTEGER NOT NULL DEFAULT 1,
   revoked_at INTEGER, revoked_by TEXT REFERENCES access_principals, reason TEXT,
   FOREIGN KEY(service,project) REFERENCES access_services(id,project)
 );
 CREATE UNIQUE INDEX access_current_grant ON access_grants(consumer,client,service,operation,purpose,credential) WHERE revoked_at IS NULL;
 CREATE TABLE access_events (
   seq INTEGER PRIMARY KEY, at INTEGER NOT NULL, kind TEXT NOT NULL,
   actor TEXT NOT NULL, client TEXT NOT NULL, session TEXT NOT NULL, project INTEGER NOT NULL,
   service TEXT NOT NULL, host TEXT NOT NULL, target TEXT NOT NULL, account TEXT NOT NULL,
   operation TEXT NOT NULL, purpose TEXT NOT NULL, grant_id TEXT NOT NULL, revision INTEGER NOT NULL,
   credential TEXT NOT NULL, version INTEGER NOT NULL, use_id TEXT NOT NULL
 );
 CREATE INDEX access_by_actor ON access_events(actor,at);
 CREATE INDEX access_by_target ON access_events(target,at);
 CREATE INDEX access_by_credential ON access_events(credential,at);
 CREATE INDEX access_by_time ON access_events(at);
 CREATE INDEX access_by_use ON access_events(use_id);`)
	return err
}
