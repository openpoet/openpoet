package access

import (
	"context"
	"github.com/jmoiron/sqlx"
)

type AccessRow struct {
	OverdueUse                                                                                                            string
	Unconfirmed                                                                                                           bool
	RevocationReason                                                                                                      string
	EmergencyActor                                                                                                        string
	EmergencyAt                                                                                                           int64
	ID, Owner, Consumer, Client, Service, Operation, Purpose, Delivery, Credential, Host, Target, Account, State, Session string
	Project, Created, LastUse, Active                                                                                     int64
}
type Event struct {
	Seq, At, Project, Revision, Version                                                          int64
	Kind, Actor, Client, Session, Service, Host, Target, Account, Operation, Purpose, Credential string
	GrantID                                                                                      string `db:"grant_id"`
	UseID                                                                                        string `db:"use_id"`
}

// List shows requests and grants to the owner. A client can only see its
// bound agent's rows. Neither list includes private vault handles.
func (b *Broker) List(ctx context.Context, owner string, i Identity) ([]AccessRow, error) {
	rows := []AccessRow{}
	err := b.db.Reader().SelectContext(ctx, &rows, `WITH items AS (
 SELECT g.id,g.granted_by owner,g.consumer,g.client,g.service,g.operation,g.purpose,g.delivery,g.credential,g.project,g.issued_at created,
 CASE WHEN g.revoked_at IS NULL THEN 'approved' WHEN EXISTS(SELECT 1 FROM access_uses u WHERE u.grant_id=g.id AND u.state='stopping') OR EXISTS(SELECT 1 FROM access_recycles WHERE grant_id=g.id AND discarded_at IS NULL) THEN 'stopping' WHEN EXISTS(SELECT 1 FROM access_unconfirmed WHERE grant_id=g.id) THEN 'closed_unconfirmed' ELSE 'revoked' END state,
 coalesce((SELECT session FROM access_uses WHERE grant_id=g.id ORDER BY rowid DESC LIMIT 1),'') session,
 coalesce((SELECT max(started_at) FROM access_uses WHERE grant_id=g.id),0) lastuse,
 (SELECT count(*) FROM access_uses WHERE grant_id=g.id AND state IN ('queued','running','stopping')) active
 FROM access_grants g
 UNION ALL
 SELECT id,owner,agent,client,service,operation,purpose,delivery,credential,project,created_at,state,session,0,0 FROM access_requests WHERE state IN ('pending','declined'))
 SELECT x.*,EXISTS(SELECT 1 FROM access_unconfirmed WHERE grant_id=x.id) unconfirmed,
 coalesce((SELECT use_id FROM access_recycles WHERE grant_id=x.id AND x.owner=? AND warned_at IS NOT NULL AND discarded_at IS NULL ORDER BY warned_at,use_id LIMIT 1),'') overdueuse,a.target,a.id account,t.host,coalesce(n.actor,'') emergencyactor,coalesce(n.at,0) emergencyat,coalesce((SELECT reason FROM access_cuts WHERE scope='grant' AND target=x.id AND owner=? ORDER BY seq DESC LIMIT 1),'') revocationreason
 FROM items x LEFT JOIN access_revocations n ON n.grant_id=x.id AND n.owner=? AND n.reason='emergency'
 JOIN access_services s ON s.id=x.service
 JOIN access_accounts a ON a.id=s.account JOIN access_targets t ON t.id=a.target
 JOIN access_principals p ON p.id=x.owner AND p.kind='owner' AND p.enabled=1
 WHERE x.owner=? OR (x.consumer=? AND x.client=? AND EXISTS(SELECT 1 FROM `+deviceBindings+` b
 JOIN access_principals agent ON agent.id=b.agent AND agent.enabled=1
 JOIN access_principals client ON client.id=b.client AND client.enabled=1
 JOIN access_principals session ON session.id=b.session AND session.enabled=1
 JOIN access_permissions ap ON ap.principal=b.agent AND ap.service=x.service AND ap.operation=x.operation
 JOIN access_permissions cp ON cp.principal=b.client AND cp.service=x.service AND cp.operation=x.operation
 WHERE b.device_owner=x.owner AND b.session=? AND b.project=x.project AND b.client=x.client AND b.agent=x.consumer AND b.enabled=1))
 ORDER BY created DESC,x.id`, owner, owner, owner, owner, i.Agent, i.Client, i.Session)
	return rows, err
}

func (b *Broker) History(ctx context.Context, owner string, after int64) ([]Event, error) {
	if after != 0 {
		var invalid bool
		if b.db.Reader().GetContext(ctx, &invalid, `SELECT ?<0 OR ?>max(watermark,coalesce((SELECT max(seq) FROM access_events),0))
 OR EXISTS(SELECT 1 FROM access_cursor_gaps WHERE low<? AND high>=?) FROM access_retention_checkpoints WHERE id=1`, after, after, after, after) != nil {
			return nil, ErrUnavailable
		}
		if invalid {
			return nil, ErrCursor
		}
	}
	events := []Event{}
	err := b.db.Reader().SelectContext(ctx, &events, `SELECT e.seq,e.at,e.kind,e.actor,e.client,e.session,e.project,e.service,e.host,e.target,e.account,e.operation,e.purpose,e.grant_id,e.revision,e.credential,e.version,e.use_id
 FROM access_events e JOIN access_principals p ON p.id=e.owner_id
 WHERE p.id=? AND p.enabled=1 AND p.kind='owner' AND e.seq>? ORDER BY e.seq LIMIT 100`, owner, after)
	return events, err
}

func (b *Broker) Receipt(ctx context.Context, i Identity, id string) (Receipt, error) {
	var r Receipt
	err := b.write(ctx, func(tx *sqlx.Tx) error {
		var s Scope
		var grant string
		err := tx.QueryRowContext(ctx, `SELECT u.id,u.state,coalesce(r.result,''),g.id,g.project,g.service,g.operation,g.purpose
 FROM access_uses u JOIN access_grants g ON g.id=u.grant_id LEFT JOIN access_receipts r ON r.use_id=u.id
 WHERE u.id=? AND u.actor=? AND u.client=?`, id, i.Agent, i.Client).Scan(&r.ID, &r.State, &r.Result, &grant, &s.Project, &s.Service, &s.Operation, &s.Purpose)
		if err != nil {
			return ErrDenied
		}
		_, err = b.authorize(ctx, tx, i, grant, s)
		return err
	})
	if err != nil {
		return Receipt{}, err
	}
	return r, nil
}

type Capability struct {
	Project                    int64
	Service, Target, Operation string
}

func (b *Broker) Targets(ctx context.Context, i Identity) ([]Capability, error) {
	rows := []Capability{}
	err := b.db.Reader().SelectContext(ctx, &rows, `SELECT s.project,s.id service,a.target,x.operation
 FROM `+deviceBindings+` b JOIN access_principals p ON p.id=b.session AND p.kind='session' AND p.enabled=1
 JOIN access_principals agent ON agent.id=b.agent AND agent.kind='agent' AND agent.enabled=1
 JOIN access_principals client ON client.id=b.client AND client.kind='client' AND client.enabled=1
 JOIN access_services s ON s.project=b.project JOIN access_accounts a ON a.id=s.account
 JOIN access_targets t ON t.id=a.target AND t.enabled=1
 JOIN access_permissions x ON x.principal=agent.id AND x.service=s.id
 JOIN access_permissions y ON y.principal=client.id AND y.service=s.id AND y.operation=x.operation
 JOIN access_hosts h ON h.id=t.host AND h.owner=b.device_owner WHERE b.agent=? AND b.client=? AND b.session=? AND b.enabled=1 ORDER BY s.id,x.operation`, i.Agent, i.Client, i.Session)
	return rows, err
}
