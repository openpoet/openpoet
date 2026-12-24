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
        const article = document.createElement('article');
        article.append(
            element('strong', row.Operation + ' · ' + row.State),
            element('p', row.Owner + ' → ' + row.Consumer + ' via ' + row.Client + ' · ' + row.Purpose),
            element('p', 'Project ' + row.Project + ' · ' + row.Host + ' / ' + row.Target + ' · ' + row.Account),
            element('p', 'Credential ' + row.Credential + ' · ' + row.Delivery),
            element('p', 'Session ' + (row.Session || '—') + ' · Last use ' + date(row.LastUse) + ' · Active ' + row.Active)
        );
        const id = encodeURIComponent(row.ID);
        function button(label, path, body) {
            const action = element('button', label);
            action.onclick = () => update(path, body);
            article.append(action);
        }
        if (row.State === 'pending') {
            button('Allow until revoked', 'v1/requests/' + id + '/decision', {Approve: true});
            button('Decline', 'v1/requests/' + id + '/decision', {Approve: false});
        } else if (row.State === 'approved') {
            button('Revoke', 'v1/grants/' + id + '/revoke', {});
        }
        return article;
    }
    async function update(path, body) {
        document.querySelectorAll('button').forEach(b => b.disabled = true);
        try {
            const result = path && await request(path, body);
            const rows = await request('v1/grants');
            const activity = await request('v1/events');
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
