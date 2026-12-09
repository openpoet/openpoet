// Decision queue: one card on the desk at a time, answered with an option,
// free text or dictated audio. The server keeps the order and the desk; this
// view only shows the desk, the queue and the counters, and sends answers.

const DECISION_URGENCY_LABELS = { now: 'Now', today: 'Today', week: 'This week', whenever: 'Whenever' };
const DECISION_EFFORT_LABELS = { quick: 'Quick', medium: 'Medium', long: 'Long' };
const DECISION_COMPLEMENT_MS = 10 * 60 * 1000;
const DECISION_PROMPTS_SETTING = 'decisions_session_prompts';

class DecisionQueue {
    constructor() {
        this.root = document.getElementById('view-decisions');
        this.desk = null;
        this.counts = { open: 0, queued: 0, quick: 0, snoozed: 0, now: 0, on_desk: 0 };
        this.quickOnly = false;
        this.queueOpen = false;
        this.queue = [];
        this.otherOpen = false;
        this.fromAudio = false;
        this.complement = null; // { ref, until }
        this.complementFromAudio = false;
        this.busy = false;
        this.pendingRef = '';
        this.promptsEnabled = true;
        this._refreshTimer = null;
        if (!this.root) return;
        this.root.addEventListener('click', (event) => this.onClick(event));
        document.addEventListener('keydown', (event) => this.onKey(event));
        // The app may have restored a decisions URL before this script ran.
        if (window.app?.currentView === 'decisions') {
            const ref = window.app._pendingDecisionRef || new URLSearchParams(window.location.search).get('decision');
            if (ref) this.pendingRef = ref;
            this.refresh();
        } else {
            this.loadCounts();
        }
    }

    api(method, path, data) {
        return window.app.api(method, path, data);
    }

    isActive() {
        return window.app?.currentView === 'decisions';
    }

    // Called when the view is shown.
    async refresh() {
        if (!this.root) return;
        await Promise.all([this.loadDesk(true), this.loadPromptsSetting()]);
        if (this.queueOpen) await this.loadQueue();
    }

    // Opens a card by ref (D-N) — links from notifications and URLs.
    async openRef(ref) {
        if (!ref) return;
        this.pendingRef = String(ref);
        if (!this.isActive()) {
            window.app?.showView('decisions');
            return;
        }
        await this.openCard(this.pendingRef);
    }

    getURLState() {
        return this.desk?.ref || '';
    }

    async loadCounts() {
        try {
            const desk = await this.api('GET', '/decisions/desk');
            this.applyDesk(desk, false);
        } catch (err) {
            // The badge simply stays as it was.
        }
    }

    async loadDesk(present) {
        try {
            if (this.pendingRef) {
                const ref = this.pendingRef;
                this.pendingRef = '';
                await this.openCard(ref);
                return;
            }
            let desk = await this.api('GET', '/decisions/desk');
            const needsCard = !desk.card || (this.quickOnly && desk.card.effort !== 'quick');
            if (present && needsCard && (this.quickOnly ? desk.counts.quick : desk.counts.queued) > 0) {
                desk = await this.api('POST', '/decisions/next', this.quickOnly ? { effort: 'quick' } : {});
            }
            this.applyDesk(desk, true);
        } catch (err) {
            this.renderError(err);
        }
    }

    applyDesk(desk, render) {
        const previous = this.desk?.id;
        this.desk = desk?.card || null;
        this.counts = desk?.counts || this.counts;
        if (this.desk?.id !== previous) {
            this.otherOpen = false;
            this.fromAudio = false;
        }
        this.updateBadges();
        if (render) this.render();
    }

    async openCard(ref) {
        if (window.app) window.app._pendingDecisionRef = '';
        try {
            const desk = await this.api('POST', `/decisions/${encodeURIComponent(ref)}/open`, {});
            this.applyDesk(desk, true);
            window.app?._syncURLState?.({ replace: true });
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
            await this.loadDesk(true);
        }
    }

    async loadQueue() {
        try {
            const status = 'open';
            const result = await this.api('GET', `/decisions?status=${status}${this.quickOnly ? '&effort=quick' : ''}`);
            this.queue = result.cards || [];
        } catch (err) {
            this.queue = [];
        }
        this.renderQueue();
    }

    async loadPromptsSetting() {
        try {
            const settings = await this.api('GET', '/config/settings');
            this.promptsEnabled = String(settings?.[DECISION_PROMPTS_SETTING] || '').trim() !== 'off';
        } catch (err) {
            this.promptsEnabled = true;
        }
        const toggle = this.root.querySelector('[data-decision-action="toggle-prompts"]');
        if (toggle) {
            toggle.setAttribute('aria-pressed', String(this.promptsEnabled));
            toggle.textContent = this.promptsEnabled ? 'Session questions: on' : 'Session questions: off';
        }
    }

    // A change arrived over the events WebSocket.
    handleChange(data) {
        clearTimeout(this._refreshTimer);
        this._refreshTimer = setTimeout(() => {
            if (this.isActive()) {
                this.loadDesk(!this.complement && !this.busy);
                if (this.queueOpen) this.loadQueue();
            } else {
                this.loadCounts();
            }
        }, 250);
        if (data?.event === 'decision.presented' && data.urgency === 'now' && !this.isActive()) {
            window.app?.showToast('Urgent decision', `D-${data.number} is waiting for you`, 'warning', `/app/decision/D-${data.number}`);
        }
    }

    updateBadges() {
        const count = this.counts?.queued || 0;
        ['decisions-count-sidebar', 'decisions-count-mobile'].forEach(id => {
            const badge = document.getElementById(id);
            if (!badge) return;
            badge.textContent = count > 99 ? '99+' : String(count);
            badge.classList.toggle('hidden', count === 0);
            badge.classList.toggle('urgent', (this.counts?.now || 0) > 0);
        });
        const counter = this.root?.querySelector('.decision-counter');
        if (counter) {
            const snoozed = this.counts.snoozed ? ` · ${this.counts.snoozed} later` : '';
            counter.textContent = `${this.counts.queued} in queue · ${this.counts.quick} quick${snoozed}`;
        }
    }

    onKey(event) {
        if (!this.isActive() || !this.desk || this.busy) return;
        const target = event.target;
        if (target && (target.tagName === 'TEXTAREA' || target.tagName === 'INPUT' || target.isContentEditable)) return;
        if (event.metaKey || event.ctrlKey || event.altKey) return;
        const index = Number(event.key);
        if (Number.isInteger(index) && index >= 1 && index <= (this.desk.options || []).length) {
            event.preventDefault();
            this.answer({ option: this.desk.options[index - 1].id });
        }
    }

    async onClick(event) {
        const button = event.target.closest('[data-decision-action]');
        if (!button || !this.root.contains(button)) return;
        const action = button.dataset.decisionAction;
        switch (action) {
            case 'option':
                return this.answer({ option: button.dataset.option });
            case 'other':
                this.otherOpen = !this.otherOpen;
                this.render();
                if (this.otherOpen) this.revealTextField();
                return;
            case 'send-text':
                return this.sendText();
            case 'dictate':
                return this.dictate('.decision-text', false);
            case 'dictate-complement':
                return this.dictate('.decision-complement-text', true);
            case 'send-complement':
                return this.sendComplement();
            case 'close-complement':
                this.complement = null;
                this.render();
                return this.loadDesk(true);
            case 'snooze':
                return this.snooze(Number(button.dataset.minutes) || 240);
            case 'quick':
                this.quickOnly = !this.quickOnly;
                await this.loadDesk(true);
                if (this.queueOpen) await this.loadQueue();
                return;
            case 'queue':
                this.queueOpen = !this.queueOpen;
                this.render();
                if (this.queueOpen) await this.loadQueue();
                return;
            case 'open-card':
                return this.openCard(button.dataset.ref);
            case 'open-ref': {
                const input = this.root.querySelector('.decision-ref-input');
                const ref = (input?.value || '').trim();
                if (ref) return this.openCard(ref);
                return;
            }
            case 'read':
                return this.openDocument();
            case 'toggle-prompts':
                return this.togglePrompts();
            default:
                return;
        }
    }

    // Focuses the answer field and scrolls so its send button is in view: on
    // a tall card it would otherwise sit below the fold.
    revealTextField() {
        const field = this.root.querySelector('.decision-text');
        field?.focus({ preventScroll: true });
        const send = this.root.querySelector('.decision-send');
        (send || field)?.scrollIntoView({ block: 'nearest' });
    }

    // The card question is capped (200 characters) and ends with "…" when it
    // was cut; the full text then also sits in the context, as a paragraph of
    // its own (or, on older cards, after "Full question:"). Returns the title
    // to show and the context with that paragraph removed.
    splitQuestion(card) {
        const question = card.question || '';
        const context = card.context || '';
        if (!question.endsWith('…')) return { title: question, context };
        const prefix = question.slice(0, -1).trimEnd();
        const start = prefix ? context.indexOf(prefix) : -1;
        if (start < 0) return { title: question, context };
        const breakAt = context.indexOf('\n\n', start);
        const end = breakAt < 0 ? context.length : breakAt;
        let full = context.slice(start, end).trim();
        if (start === 0 && breakAt >= 0) {
            return { title: full, context: context.slice(breakAt).trim() };
        }
        // Older prompt cards: "... Full question: <text> Tool: <name>."
        full = full.replace(/\s+Tool: \S+[\s\S]*$/, '').trim();
        return { title: full.length > prefix.length ? full : question, context };
    }

    dictate(selector, complement) {
        if (!window.voiceInput) return;
        window.voiceInput.startRecordingWithCallback((text) => {
            const field = this.root.querySelector(selector);
            if (!field || !text) return;
            field.value = field.value ? `${field.value} ${text}` : text;
            if (complement) this.complementFromAudio = true; else this.fromAudio = true;
            field.focus();
        });
    }

    async sendText() {
        const field = this.root.querySelector('.decision-text');
        const text = (field?.value || '').trim();
        if (!text) {
            field?.focus();
            return;
        }
        await this.answer({ text, from_audio: this.fromAudio });
    }

    async answer(input) {
        if (!this.desk || this.busy) return;
        const card = this.desk;
        const field = this.root.querySelector('.decision-text');
        const comment = (field?.value || '').trim();
        const payload = { ...input, expected_version: card.version };
        if (input.option && comment) {
            payload.text = comment;
            payload.from_audio = this.fromAudio;
        }
        this.busy = true;
        this.setBusy(true);
        try {
            await this.api('POST', `/decisions/${encodeURIComponent(card.id)}/answer`, payload);
            this.complement = { ref: card.ref, id: card.id, question: card.question, until: Date.now() + DECISION_COMPLEMENT_MS };
            this.complementFromAudio = false;
            this.desk = null;
            this.otherOpen = false;
            this.fromAudio = false;
            setTimeout(() => {
                if (this.complement && this.complement.until <= Date.now()) {
                    this.complement = null;
                    if (this.isActive()) this.loadDesk(true);
                }
            }, DECISION_COMPLEMENT_MS + 500);
            this.busy = false;
            await this.loadDesk(true);
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
            this.busy = false;
            await this.loadDesk(true);
        } finally {
            this.busy = false;
            this.setBusy(false);
        }
    }

    async sendComplement() {
        if (!this.complement) return;
        const field = this.root.querySelector('.decision-complement-text');
        const text = (field?.value || '').trim();
        if (!text) {
            field?.focus();
            return;
        }
        try {
            await this.api('POST', `/decisions/${encodeURIComponent(this.complement.id)}/complement`, { text, from_audio: this.complementFromAudio });
            window.app?.showToast('Decision', `Complement sent to ${this.complement.ref}`, 'success');
            this.complement = null;
            this.render();
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
        }
    }

    async snooze(minutes) {
        if (!this.desk || this.busy) return;
        this.busy = true;
        try {
            await this.api('POST', `/decisions/${encodeURIComponent(this.desk.id)}/snooze`, { minutes });
            this.desk = null;
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
        } finally {
            this.busy = false;
        }
        await this.loadDesk(true);
        if (this.queueOpen) await this.loadQueue();
    }

    openDocument() {
        const card = this.desk;
        if (!card) return;
        if (card.artifact_id) {
            window.artifactViewer?.open(card.artifact_id);
            return;
        }
        if (!card.link) return;
        if (card.link.startsWith('/app/')) {
            window.notifBadge?._navigateToLink(card.link);
            return;
        }
        window.open(card.link, '_blank', 'noopener');
    }

    async togglePrompts() {
        const next = this.promptsEnabled ? 'off' : 'on';
        try {
            await this.api('PUT', '/config/settings', { [DECISION_PROMPTS_SETTING]: next });
            this.promptsEnabled = next !== 'off';
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
        }
        await this.loadPromptsSetting();
    }

    setBusy(busy) {
        this.root.querySelectorAll('.decision-card button').forEach(button => { button.disabled = busy; });
    }

    renderError(err) {
        const stage = this.root.querySelector('.decision-stage');
        if (!stage) return;
        stage.innerHTML = '';
        const box = document.createElement('div');
        box.className = 'decision-empty';
        box.textContent = `Could not load the decision queue: ${err?.message || err}`;
        stage.appendChild(box);
    }

    render() {
        const stage = this.root?.querySelector('.decision-stage');
        if (!stage) return;
        this.root.querySelector('[data-decision-action="quick"]')?.setAttribute('aria-pressed', String(this.quickOnly));
        this.root.querySelector('[data-decision-action="queue"]')?.setAttribute('aria-pressed', String(this.queueOpen));
        this.root.querySelector('.decision-queue')?.classList.toggle('hidden', !this.queueOpen);
        this.updateBadges();
        stage.innerHTML = '';
        if (this.complement && this.complement.until > Date.now()) {
            stage.appendChild(this.renderComplement());
        }
        if (this.desk) {
            stage.appendChild(this.renderCard(this.desk));
        } else {
            const empty = document.createElement('div');
            empty.className = 'decision-empty';
            if (this.quickOnly && this.counts.queued > 0) {
                empty.textContent = 'No quick decisions left. Turn off "Quick only" to see the others.';
            } else if (this.counts.snoozed > 0) {
                empty.textContent = `Nothing to decide now. ${this.counts.snoozed} card(s) come back later.`;
            } else {
                empty.textContent = 'Nothing to decide. New questions from agents and sessions appear here.';
            }
            stage.appendChild(empty);
        }
    }

    el(tag, className, text) {
        const node = document.createElement(tag);
        if (className) node.className = className;
        if (text !== undefined && text !== null) node.textContent = text;
        return node;
    }

    renderComplement() {
        const box = this.el('div', 'decision-complement');
        box.appendChild(this.el('div', 'decision-complement-title', `${this.complement.ref} answered. Anything to add?`));
        const row = this.el('div', 'decision-input-row');
        const field = this.el('textarea', 'decision-complement-text');
        field.rows = 2;
        field.placeholder = 'Complement (up to 10 minutes after the answer)';
        row.appendChild(field);
        const mic = this.el('button', 'btn btn-icon decision-mic');
        mic.dataset.decisionAction = 'dictate-complement';
        mic.title = 'Dictate the complement';
        mic.setAttribute('aria-label', 'Dictate the complement');
        mic.innerHTML = DECISION_MIC_ICON;
        row.appendChild(mic);
        box.appendChild(row);
        const actions = this.el('div', 'decision-row');
        const send = this.el('button', 'btn btn-primary', 'Send complement');
        send.dataset.decisionAction = 'send-complement';
        const close = this.el('button', 'btn btn-secondary', 'Done');
        close.dataset.decisionAction = 'close-complement';
        actions.append(send, close);
        box.appendChild(actions);
        return box;
    }

    renderCard(card) {
        const node = this.el('article', `decision-card urgency-${card.urgency}`);
        node.dataset.id = card.id;

        const meta = this.el('div', 'decision-meta');
        meta.appendChild(this.el('span', 'decision-ref', card.ref));
        if (card.front) meta.appendChild(this.el('span', 'decision-front', card.front));
        meta.appendChild(this.el('span', `decision-chip urgency-${card.urgency}`, DECISION_URGENCY_LABELS[card.urgency] || card.urgency));
        meta.appendChild(this.el('span', 'decision-chip', DECISION_EFFORT_LABELS[card.effort] || card.effort));
        if (card.due_at) {
            const due = new Date(card.due_at);
            const label = `${card.overdue ? 'Overdue · ' : 'Due '}${due.toLocaleString([], { dateStyle: 'short', timeStyle: 'short' })}`;
            meta.appendChild(this.el('span', `decision-chip${card.overdue ? ' overdue' : ''}`, label));
        }
        if (card.owner?.agent) meta.appendChild(this.el('span', 'decision-owner', card.owner.agent));
        node.appendChild(meta);

        const { title, context } = this.splitQuestion(card);
        node.appendChild(this.el('h3', 'decision-question', title));
        if (context) node.appendChild(this.el('p', 'decision-context', context));
        if (card.blocks) node.appendChild(this.el('p', 'decision-note', `Blocked: ${card.blocks}`));
        if (card.authorizes) node.appendChild(this.el('p', 'decision-note', `Authorizes only: ${card.authorizes}`));

        if (card.link || card.artifact_id) {
            const read = this.el('button', 'btn btn-secondary decision-read', card.read_minutes ? `Read the document (${card.read_minutes} min)` : 'Read the document');
            read.dataset.decisionAction = 'read';
            node.appendChild(read);
        }

        const options = this.el('div', 'decision-options');
        (card.options || []).forEach((option, index) => {
            const button = this.el('button', `decision-option${option.id === card.recommended ? ' recommended' : ''}`);
            button.dataset.decisionAction = 'option';
            button.dataset.option = option.id;
            const label = this.el('span', 'decision-option-label', `${index + 1}. ${option.label}`);
            if (option.id === card.recommended) label.appendChild(this.el('span', 'decision-recommended', ' ★ recommended'));
            button.appendChild(label);
            if (option.consequence) button.appendChild(this.el('span', 'decision-option-consequence', option.consequence));
            options.appendChild(button);
        });
        const hasOptions = (card.options || []).length > 0;
        if (hasOptions) {
            const other = this.el('button', 'decision-option decision-other', "Other / I'll explain");
            other.dataset.decisionAction = 'other';
            other.setAttribute('aria-expanded', String(this.otherOpen));
            options.appendChild(other);
        }
        node.appendChild(options);

        if (!hasOptions || this.otherOpen) {
            const row = this.el('div', 'decision-input-row');
            const field = this.el('textarea', 'decision-text');
            field.rows = 3;
            field.placeholder = hasOptions ? 'Explain your answer' : 'Your answer';
            row.appendChild(field);
            const mic = this.el('button', 'btn btn-icon decision-mic');
            mic.dataset.decisionAction = 'dictate';
            mic.title = 'Dictate the answer';
            mic.setAttribute('aria-label', 'Dictate the answer');
            mic.innerHTML = DECISION_MIC_ICON;
            row.appendChild(mic);
            node.appendChild(row);
            const send = this.el('button', 'btn btn-primary decision-send', 'Send answer');
            send.dataset.decisionAction = 'send-text';
            node.appendChild(send);
        }

        const footer = this.el('div', 'decision-row decision-footer');
        [[60, 'Later (1h)'], [240, 'Later (4h)'], [24 * 60, 'Tomorrow']].forEach(([minutes, label]) => {
            const later = this.el('button', 'btn btn-secondary', label);
            later.dataset.decisionAction = 'snooze';
            later.dataset.minutes = String(minutes);
            footer.appendChild(later);
        });
        node.appendChild(footer);
        return node;
    }

    renderQueue() {
        const list = this.root.querySelector('.decision-queue-list');
        if (!list) return;
        list.innerHTML = '';
        if (!this.queue.length) {
            list.appendChild(this.el('li', 'decision-queue-empty', 'The queue is empty.'));
            return;
        }
        this.queue.forEach(card => {
            const item = this.el('li', `decision-queue-item status-${card.status}`);
            const button = this.el('button', 'decision-queue-open');
            button.dataset.decisionAction = 'open-card';
            button.dataset.ref = card.ref;
            button.title = `Open ${card.ref}`;
            button.appendChild(this.el('span', 'decision-ref', card.ref));
            button.appendChild(this.el('span', `decision-chip urgency-${card.urgency}`, DECISION_URGENCY_LABELS[card.urgency] || card.urgency));
            button.appendChild(this.el('span', 'decision-chip', DECISION_EFFORT_LABELS[card.effort] || card.effort));
            if (card.status !== 'queued') button.appendChild(this.el('span', 'decision-chip', card.status === 'on_desk' ? 'on the desk' : 'later'));
            button.appendChild(this.el('span', 'decision-queue-question', card.question));
            item.appendChild(button);
            list.appendChild(item);
        });
    }
}

const DECISION_MIC_ICON = '<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><rect x="9" y="2" width="6" height="12" rx="3"></rect><path d="M5 10v1a7 7 0 0 0 14 0v-1"></path><line x1="12" y1="18" x2="12" y2="22"></line></svg>';

window.decisionQueue = new DecisionQueue();
