package database

import "github.com/jmoiron/sqlx"

func migrateV107(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_requests(
 id TEXT PRIMARY KEY NOT NULL, agent TEXT NOT NULL,client TEXT NOT NULL,session TEXT NOT NULL,
 project INTEGER NOT NULL,service TEXT NOT NULL,operation TEXT NOT NULL,purpose TEXT NOT NULL,
 credential TEXT NOT NULL, delivery TEXT NOT NULL, owner TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','approved','declined','revoked')), created_at INTEGER NOT NULL
 );
 CREATE UNIQUE INDEX access_equivalent_request ON access_requests(agent,client,project,service,operation,purpose,credential,delivery) WHERE state IN ('pending','declined');
 CREATE TABLE access_uses(
 id TEXT PRIMARY KEY NOT NULL,grant_id TEXT NOT NULL REFERENCES access_grants,
 actor TEXT NOT NULL,client TEXT NOT NULL,session TEXT NOT NULL,request_id TEXT NOT NULL,
 version INTEGER NOT NULL, revision INTEGER NOT NULL, started_at INTEGER NOT NULL,
 state TEXT NOT NULL, UNIQUE(actor,client,session,request_id)
 );
 CREATE INDEX access_grant_active ON access_uses(grant_id,state);
 CREATE TABLE access_receipts(
 use_id TEXT PRIMARY KEY NOT NULL REFERENCES access_uses,finished_at INTEGER NOT NULL,
 result TEXT NOT NULL
 );
 CREATE TABLE access_revocations(
 grant_id TEXT PRIMARY KEY NOT NULL REFERENCES access_grants,actor TEXT NOT NULL,
 reason TEXT NOT NULL,at INTEGER NOT NULL,owner TEXT NOT NULL,
 acknowledged_at INTEGER
 );
 CREATE TABLE access_incidents(
 id TEXT PRIMARY KEY NOT NULL, reporter TEXT NOT NULL, category TEXT NOT NULL,at INTEGER NOT NULL
 );`)
	return err
}
