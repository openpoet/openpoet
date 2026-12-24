package database

import "github.com/jmoiron/sqlx"

func migrateV105(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_principals (
   id TEXT PRIMARY KEY NOT NULL CHECK(length(id)>0),
   kind TEXT NOT NULL CHECK(kind IN ('owner','operator','agent','session','client','device','service')),
   issuer TEXT NOT NULL, subject TEXT NOT NULL,
   enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
   UNIQUE(issuer,subject)
 );
 CREATE TABLE access_hosts (
   id TEXT PRIMARY KEY NOT NULL, owner TEXT NOT NULL REFERENCES access_principals,
   environment TEXT NOT NULL, os TEXT NOT NULL
 );
 CREATE TABLE access_targets (
   id TEXT PRIMARY KEY NOT NULL, host TEXT NOT NULL REFERENCES access_hosts,
   verified_key TEXT NOT NULL CHECK(length(verified_key)>0), enabled INTEGER NOT NULL DEFAULT 1
 );
 CREATE TABLE access_routes (
   target TEXT NOT NULL REFERENCES access_targets, address TEXT NOT NULL, port INTEGER NOT NULL CHECK(port BETWEEN 1 AND 65535),
   PRIMARY KEY(address,port)
 );
 CREATE TABLE access_accounts (
   id TEXT PRIMARY KEY NOT NULL, target TEXT NOT NULL REFERENCES access_targets,
   login TEXT NOT NULL, UNIQUE(target,login)
 );
 CREATE TABLE access_services (
   id TEXT PRIMARY KEY NOT NULL, account TEXT NOT NULL REFERENCES access_accounts,
   project INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
   executor TEXT NOT NULL, revision TEXT NOT NULL, UNIQUE(id,project)
 );
 CREATE TABLE access_bindings (
   session TEXT PRIMARY KEY NOT NULL REFERENCES access_principals,
   agent TEXT NOT NULL REFERENCES access_principals, client TEXT NOT NULL REFERENCES access_principals,
   project INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
   enabled INTEGER NOT NULL DEFAULT 1
 );
 CREATE TABLE access_permissions (
   principal TEXT NOT NULL REFERENCES access_principals, service TEXT NOT NULL REFERENCES access_services ON DELETE CASCADE,
   operation TEXT NOT NULL, PRIMARY KEY(principal,service,operation)
 );
 CREATE INDEX access_services_project ON access_services(project);
 CREATE INDEX access_routes_target ON access_routes(target);`)
	return err
}
