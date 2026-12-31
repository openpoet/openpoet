// Settings > Automation Clients: what each client of the automation API may do.
// Adds its methods to the app, like the rest of the settings screen.
Object.assign(OpenPoet.prototype, {
    async loadAutomationClients() {
        const list = document.getElementById('automation-clients-list');
        if (!list) return;
        try {
            const { clients, scopes } = await this.api('GET', '/config/automation-clients');
            this._automationScopes = scopes;
            if (!clients.length) {
                list.innerHTML = '<div class="ac-muted">No automation client yet</div>';
                return;
            }
            list.innerHTML = clients.map(client => `
                <div class="ac-client" data-client-id="${this.escapeHtml(client.id)}">
                    <div class="ac-client-info">
                        <div class="ac-client-name">${this.escapeHtml(client.name)}</div>
                        <div class="ac-muted">${client.scopes.length} permission${client.scopes.length === 1 ? '' : 's'}${client.enabled ? '' : ' · disabled'}</div>
                    </div>
                    <button class="btn btn-sm btn-secondary" onclick="app.editAutomationClient(this.closest('.ac-client').dataset.clientId)">Permissions</button>
                </div>`).join('');
        } catch (error) {
            list.innerHTML = `<div class="ac-muted">Could not load the automation clients: ${this.escapeHtml(error.message)}</div>`;
        }
    },

    async editAutomationClient(id) {
        try {
            const { client, changes } = await this.api('GET', `/config/automation-clients/${encodeURIComponent(id)}`);
            this._automationEdit = { client, changes, selected: new Set(client.scopes), notice: '' };
            this._renderAutomationClient();
        } catch (error) {
            this._showApiError(error);
        }
    },

    // What the selection grants and removes, compared with the client's scopes.
    _automationDiff() {
        const { client, selected } = this._automationEdit;
        return {
            granted: [...selected].filter(scope => !client.scopes.includes(scope)).sort(),
            removed: client.scopes.filter(scope => !selected.has(scope)),
        };
    },

    _renderAutomationClient() {
        const { client, changes, selected, notice } = this._automationEdit;
        const known = new Set(this._automationScopes.map(scope => scope.name));
        // A stored name that is no longer a scope is shown so it can be removed.
        const all = this._automationScopes.concat(client.scopes.filter(name => !known.has(name)).map(name => (
            { name, group: 'Not recognized', description: 'This version of OpenPoet does not know this permission: remove it to save', sensitive: false })));
        const groups = [...new Set(all.map(scope => scope.group))];
        const content = `
            ${notice ? `<div class="ac-notice" role="status">${this.escapeHtml(notice)}</div>` : ''}
            ${client.enabled ? '' : '<div class="ac-notice">This client is disabled: it cannot connect, whatever its permissions.</div>'}
            ${groups.map(group => `
                <div class="ac-group" role="group" aria-label="${this.escapeHtml(group)}">
                    <div class="ac-group-title">${this.escapeHtml(group)}</div>
                    ${all.filter(scope => scope.group === group).map(scope => `
                        <label class="ac-scope">
                            <input type="checkbox" value="${this.escapeHtml(scope.name)}" ${selected.has(scope.name) ? 'checked' : ''}
                                onchange="app.toggleAutomationScope(this.value, this.checked)">
                            <span class="ac-scope-text">${this.escapeHtml(scope.description)}${scope.sensitive ? ' <span class="ac-sensitive">· sensitive</span>' : ''}
                                <span class="ac-scope-name">${this.escapeHtml(scope.name)}</span></span>
                        </label>`).join('')}
                </div>`).join('')}
            <div class="ac-history">
                <div class="ac-group-title">Latest changes</div>
                ${changes.length ? changes.map(change => this._automationChangeHTML(change)).join('') : '<div class="ac-muted">No change recorded yet</div>'}
            </div>`;
        this.showModal(`Permissions of ${this.escapeHtml(client.name)}`, content, `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-primary" id="automation-review-btn" onclick="app.reviewAutomationScopes()">Review changes</button>`);
        this._updateAutomationReview();
    },

    _automationChangeHTML(change) {
        const before = new Set(change.scopes_before);
        const after = new Set(change.scopes_after);
        const granted = change.scopes_after.filter(scope => !before.has(scope));
        const removed = change.scopes_before.filter(scope => !after.has(scope));
        return `<div class="ac-change">
            <div class="ac-muted">${this.escapeHtml(new Date(change.created_at).toLocaleString())} · ${this.escapeHtml(change.actor_name || change.actor_id)}</div>
            ${granted.length ? `<div><span class="ac-granted">Granted</span> ${this.escapeHtml(granted.join(', '))}</div>` : ''}
            ${removed.length ? `<div><span class="ac-removed">Removed</span> ${this.escapeHtml(removed.join(', '))}</div>` : ''}
        </div>`;
    },

    toggleAutomationScope(scope, checked) {
        const { selected } = this._automationEdit;
        if (checked) selected.add(scope);
        else selected.delete(scope);
        this._updateAutomationReview();
    },

    _updateAutomationReview() {
        const button = document.getElementById('automation-review-btn');
        if (!button) return;
        const { granted, removed } = this._automationDiff();
        const count = granted.length + removed.length;
        button.disabled = count === 0;
        button.textContent = count === 0 ? 'No changes' : `Review ${count} change${count === 1 ? '' : 's'}`;
    },

    reviewAutomationScopes() {
        const { granted, removed } = this._automationDiff();
        if (granted.length + removed.length === 0) return;
        const describe = name => {
            const scope = this._automationScopes.find(item => item.name === name);
            return `${this.escapeHtml(scope ? scope.description : name)}${scope?.sensitive ? ' <span class="ac-sensitive">· sensitive</span>' : ''} <span class="ac-scope-name">${this.escapeHtml(name)}</span>`;
        };
        showConfirmModal(
            `Change what ${this.escapeHtml(this._automationEdit.client.name)} may do?`,
            `It applies to the client's next request.
            <ul class="ac-diff">
                ${granted.map(name => `<li><span class="ac-granted">Grant</span> ${describe(name)}</li>`).join('')}
                ${removed.map(name => `<li><span class="ac-removed">Remove</span> ${describe(name)}</li>`).join('')}
            </ul>`,
            () => this.saveAutomationScopes(),
            'Save'
        );
    },

    async saveAutomationScopes() {
        const edit = this._automationEdit;
        const { granted, removed } = this._automationDiff();
        try {
            const { client, changes } = await this.api('PUT', `/config/automation-clients/${encodeURIComponent(edit.client.id)}/scopes`, {
                scopes: [...edit.selected].sort(),
                expected_scopes: edit.client.scopes,
            });
            this._automationEdit = { client, changes, selected: new Set(client.scopes), notice: 'Saved. It applies to the next request of this client.' };
            this._renderAutomationClient();
        } catch (error) {
            if (error.status !== 409) {
                this._showApiError(error);
                return;
            }
            // Someone else saved first: start from what is stored now and keep
            // this person's own changes on top, to be reviewed again.
            try {
                const { client, changes } = await this.api('GET', `/config/automation-clients/${encodeURIComponent(edit.client.id)}`);
                const selected = new Set(client.scopes);
                granted.forEach(scope => selected.add(scope));
                removed.forEach(scope => selected.delete(scope));
                this._automationEdit = { client, changes, selected };
            } catch (loadError) {
                this._showApiError(loadError);
                return;
            }
            const pending = this._automationDiff();
            this._automationEdit.notice = pending.granted.length + pending.removed.length
                ? 'These permissions changed while you were editing, so nothing was saved. The list is up to date and still has your changes: review them again.'
                : 'These permissions changed while you were editing, and already are what you wanted: there is nothing left to save.';
            this._renderAutomationClient();
        }
        this.loadAutomationClients();
    },
});

// The settings screen may have been drawn before this script loaded.
window.app?.loadAutomationClients();
