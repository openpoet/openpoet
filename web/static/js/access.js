(() => {
    'use strict';
    const status = document.querySelector('#status');
    const grants = document.querySelector('#grants');
    const events = document.querySelector('#events');
    const date = seconds => seconds ? new Date(seconds * 1000).toLocaleString() : 'Never';
    const element = (tag, text) => {
        const node = document.createElement(tag);
        node.textContent = text;
        return node;
    };
    async function request(path, body) {
        const options = body ? {
            method: 'POST',
            headers: {'Content-Type': 'application/json', 'Idempotency-Key': crypto.randomUUID()},
            body: JSON.stringify(body),
        } : {};
        const response = await fetch('/api/access/' + path, { ...options, cache: 'no-store' });
        if (!response.ok) throw new Error('Action unavailable');
        return response.json();
    }
    function card(row) {
        const state = row.State === 'closed_unconfirmed' ? 'Closed without confirmation' : row.State;
        const article = document.createElement('article');
        article.append(
            element('strong', row.Operation + ' · ' + state),
            element('p', row.Owner + ' → ' + row.Consumer + ' via ' + row.Client + ' · ' + row.Purpose),
            element('p', 'Project ' + row.Project + ' · ' + row.Host + ' / ' + row.Target + ' · ' + row.Account),
            element('p', 'Credential ' + row.Credential + ' · ' + row.Delivery),
            element('p', 'Session ' + (row.Session || '—') + ' · Last use ' + date(row.LastUse) + ' · Active ' + row.Active)
        );
        if (row.RevocationReason) article.append(element('p', 'Reason · ' + row.RevocationReason));
        if (row.EmergencyActor) {
            article.append(element('strong', 'Emergency revocation · ' + row.EmergencyActor + ' · ' + date(row.EmergencyAt)));
        }
        const id = encodeURIComponent(row.ID);
        function button(label, path, body) {
            const action = element('button', label);
            action.onclick = () => update(path, body);
            article.append(action);
        }
        if (row.State === 'pending') {
            button('Allow until revoked', 'v1/requests/' + id + '/decision', {Approve: true});
            button('Decline', 'v1/requests/' + id + '/decision', {Approve: false});
        } else if (row.State === 'declined') {
            button('Reconsider and allow until revoked', 'v1/requests/' + id + '/decision', {Approve: true});
        } else if (row.State === 'approved') {
            button('Revoke', 'v1/grants/' + id + '/revoke', {});
        }
        if (row.Unconfirmed) article.append(element('p', 'A receiver never confirmed disposal. Material may still be present.'));
        if (row.OverdueUse) {
            article.append(element('p', 'Disposal overdue · ' + row.OverdueUse));
            const label = element('label', 'Reason ');
            const reason = document.createElement('select');
            reason.append(new Option('Security incident', 'security_incident'), new Option('Retired', 'retired'));
            label.append(reason);
            const close = element('button', 'Close without confirmation');
            close.onclick = () => {
                if (window.confirm('Stop retries for this delivery? The receiver may still hold the credential. This action is recorded.')) {
                    update('v1/discards/' + encodeURIComponent(row.OverdueUse) + '/close', {Reason: reason.value});
                }
            };
            article.append(label, close);
        }
        return article;
    }
    async function update(path, body) {
        document.querySelectorAll('button').forEach(b => b.disabled = true);
        try {
            const result = path && await request(path, body);
            const rows = await request('v1/grants');
            const inventory = await request('v1/inventory');
            document.querySelector('#inventory').replaceChildren(...inventory.map(d => element('li',
                [d.Host, d.Environment, d.OS, d.Target, d.Account, d.Service, d.Executor, d.Revision, 'Project ' + d.Project].join(' · '))));
            let activity = await request('v1/events');
            let page = activity;
            while (page.length === 100) {
                const cursor = page.at(-1).Seq;
                page = await request('v1/events?after=' + cursor);
                if (page.length && page[0].Seq <= cursor) throw new Error('Invalid activity cursor');
                activity = activity.concat(page).slice(-100);
            }
            const challenges = await request('v1/challenges');
            document.querySelector('#challenges').replaceChildren(...challenges.map(c => element('p',
                [date(c.Opened), c.Credential, c.Reason, 'Private verification required'].join(' · '))));
            grants.replaceChildren(...rows.map(card));
            events.replaceChildren(...activity.reverse().map(e => element('li',
                [date(e.At), e.Kind, e.Actor, e.Session, e.Operation, e.Service, e.Purpose, e.UseID].filter(Boolean).join(' · '))));
            status.textContent = result?.Result || result?.State || (result?.Pending ? 'Stopping' : 'Up to date');
        } catch {
            status.textContent = 'Unable to confirm the current state. Refresh before retrying.';
            document.querySelector('#challenges').replaceChildren();
            document.querySelector('#inventory').replaceChildren();
            grants.replaceChildren();
            events.replaceChildren();
        } finally {
            document.querySelectorAll('button').forEach(b => b.disabled = false);
        }
    }
    document.querySelector('#simulate').onclick = () => update('simulate', {});
    document.querySelector('#delivery').onclick = () => update('delivery', {});
    document.querySelector('#refresh').onclick = () => update();
    update();
})();
