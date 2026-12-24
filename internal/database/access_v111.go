package database

import "github.com/jmoiron/sqlx"

func migrateV111(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_recycles(
 use_id TEXT PRIMARY KEY NOT NULL REFERENCES access_uses, destination TEXT NOT NULL, discarded_at INTEGER
 );
 INSERT INTO access_recycles(use_id,destination)
 SELECT u.id,json_object('Host',h.id,'Target',t.id,'Address',r.address,'Port',r.port,
 'Account',a.id,'Login',a.login,'Service',s.id,'Project',s.project,'Owner',h.owner,
 'Executor',g.executor,'Revision',g.executor_revision,'Pin',g.target_key,'Environment',h.environment,'OS',h.os)
 FROM access_uses u JOIN access_grants g ON g.id=u.grant_id JOIN access_services s ON s.id=g.service
 JOIN access_accounts a ON a.id=s.account JOIN access_targets t ON t.id=a.target
 JOIN access_hosts h ON h.id=t.host JOIN access_routes r ON r.target=t.id
 JOIN projects p ON p.id=s.project AND lower(p.ssh_host)=r.address AND coalesce(nullif(p.ssh_port,0),22)=r.port
 WHERE g.delivery='isolated' AND (u.state IN ('running','stopping','indeterminate','delivered','completed')
 OR EXISTS(SELECT 1 FROM access_deliveries d WHERE d.use_id=u.id));
 INSERT OR IGNORE INTO access_recycles(use_id,destination)
 SELECT u.id,'' FROM access_uses u JOIN access_grants g ON g.id=u.grant_id
 WHERE g.delivery='isolated' AND (u.state IN ('running','stopping','indeterminate','delivered','completed')
 OR EXISTS(SELECT 1 FROM access_deliveries d WHERE d.use_id=u.id));`)
	return err
}
