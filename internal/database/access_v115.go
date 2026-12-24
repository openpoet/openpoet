package database

import "github.com/jmoiron/sqlx"

func migrateV115(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 ALTER TABLE access_events ADD COLUMN owner_id TEXT;
 CREATE INDEX access_owner_seq ON access_events(owner_id,seq);
 CREATE VIEW access_event_origins AS
 SELECT e.seq, CASE WHEN e.session<>'' AND e.kind IN ('request_denied','denied','preview_denied')
 THEN (SELECT CASE WHEN count(DISTINCT h.owner)=1 THEN min(h.owner) END
 FROM access_bindings b JOIN access_services s ON s.project=b.project
 JOIN access_accounts a ON a.id=s.account JOIN access_targets t ON t.id=a.target
 JOIN access_hosts h ON h.id=t.host
 WHERE b.session=e.session AND b.agent=e.actor AND b.client=e.client)
 ELSE coalesce((SELECT c.owner FROM access_credentials c WHERE c.id=e.credential),
 (SELECT h.owner FROM access_services s JOIN access_accounts a ON a.id=s.account
 JOIN access_targets t ON t.id=a.target JOIN access_hosts h ON h.id=t.host
 WHERE s.id=e.service AND e.project=s.project)) END AS owner_id FROM access_events e;
 UPDATE access_events SET owner_id=(SELECT owner_id FROM access_event_origins WHERE seq=access_events.seq);
 CREATE TRIGGER access_event_owner AFTER INSERT ON access_events BEGIN
 UPDATE access_events SET owner_id=(SELECT owner_id FROM access_event_origins WHERE seq=NEW.seq) WHERE seq=NEW.seq;
 END;`)
	return err
}
