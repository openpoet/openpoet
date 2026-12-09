// Decision queue: one card on the desk at a time. The server keeps the order
// and the desk; this view shows the desk, the queue and the counters, and
// sends answers.
//
// Rules this view keeps (a reported bug: a dictated text answer was recorded
// as option 1 after background events rebuilt the card under the finger):
// - The card is built once per (id, version). Events about other cards only
//   touch the counters, the queue list and a banner, never the card, so a
//   field being typed in keeps its focus and the phone keeps its keyboard.
// - The answer is one explicit choice in one radio group: an option, or
//   "Write my own answer". Nothing starts selected. Selecting changes classes
//   and attributes in place; it never rebuilds the card.
// - Nothing is sent from a tap on an option. "Review answer" shows exactly
//   what will be sent (the option or the text, never both) and only
//   "Confirm and send" posts it, with mode so the server refuses a mix.

const DECISION_URGENCY_LABELS = { now: 'Now', today: 'Today', week: 'This week', whenever: 'Whenever' };
const DECISION_EFFORT_LABELS = { quick: 'Quick', medium: 'Medium', long: 'Long' };
const DECISION_COMPLEMENT_MS = 10 * 60 * 1000;
const DECISION_PROMPTS_SETTING = 'decisions_session_prompts';
const DECISION_TEXT_CHOICE = '__text__';
const DECISION_SNOOZES = [[60, 'Later (1h)'], [240, 'Later (4h)'], [24 * 60, 'Tomorrow']];

class DecisionQueue {
    constructor() {
        this.root = document.getElementById('view-decisions');
        this.card = null;        // the card shown (may differ from the server desk)
        this.cardClosed = '';    // set when the shown card was closed elsewhere
        this.counts = { open: 0, queued: 0, quick: 0, snoozed: 0, now: 0, on_desk: 0 };
        this.quickOnly = false;
        this.queueOpen = false;
        this.queue = [];
        this.choice = '';        // '' | option id | DECISION_TEXT_CHOICE
        this.draft = '';
        this.fromAudio = false;
        this.complement = null;  // { ref, id, question, summary, until }
        this.complementDraft = '';
        this.complementFromAudio = false;
        this.review = null;      // { kind: 'answer'|'complement', payload, cardId, ref }
        this.busy = false;
        this.pendingRef = '';
        this.promptsEnabled = true;
        this._refreshTimer = null;
        if (!this.root) return;
        this.scroll = this.root.querySelector('.dq-scroll');
        this.actionbar = this.root.querySelector('.dq-actionbar');
        this.banner = this.root.querySelector('.dq-banner');
        this.desk = this.root.querySelector('.dq-desk');
        this.reviewBox = this.root.querySelector('.dq-review');
        this.root.addEventListener('click', (event) => this.onClick(event));
        this.root.addEventListener('input', (event) => this.onInput(event));
        document.addEventListener('keydown', (event) => this.onKey(event));
        this.watchViewport();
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

    // ---- loading -------------------------------------------------------

    // Called when the view is shown.
    async refresh() {
        if (!this.root) return;
        await Promise.all([this.loadDesk({ present: true }), this.loadPromptsSetting()]);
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
        return this.card?.ref || '';
    }

    async loadCounts() {
        try {
            const desk = await this.api('GET', '/decisions/desk');
            this.applyCounts(desk);
        } catch (err) {
            // The badge simply stays as it was.
        }
    }

    // Loads the desk. A user action (present) puts the next card on the desk
    // when it is empty; a background refresh never changes what is shown
    // while the person is answering.
    async loadDesk({ present = false, background = false } = {}) {
        try {
            if (this.pendingRef) {
                const ref = this.pendingRef;
                this.pendingRef = '';
                await this.openCard(ref);
                return;
            }
            let desk = await this.api('GET', '/decisions/desk');
            const needsCard = !desk.card || (this.quickOnly && desk.card.effort !== 'quick');
            if (present && !this.complement && needsCard && (this.quickOnly ? desk.counts.quick : desk.counts.queued) > 0) {
                desk = await this.api('POST', '/decisions/next', this.quickOnly ? { effort: 'quick' } : {});
            }
            this.applyCounts(desk);
            if (background) await this.reconcile(desk.card || null);
            else this.showCard(desk.card || null);
        } catch (err) {
            if (!background) this.renderError(err);
        }
    }

    async openCard(ref) {
        if (window.app) window.app._pendingDecisionRef = '';
        try {
            const desk = await this.api('POST', `/decisions/${encodeURIComponent(ref)}/open`, {});
            this.applyCounts(desk);
            this.complement = null;
            this.showCard(desk.card || null, { force: true });
            window.app?._syncURLState?.({ replace: true });
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
            await this.loadDesk({ present: true });
        }
    }

    async loadQueue() {
        try {
            const result = await this.api('GET', `/decisions?status=open${this.quickOnly ? '&effort=quick' : ''}`);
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
                this.loadDesk({ background: true });
                if (this.queueOpen) this.loadQueue();
            } else {
                this.loadCounts();
            }
        }, 250);
        if (data?.event === 'decision.presented' && data.urgency === 'now' && !this.isActive()) {
            window.app?.showToast('Urgent decision', `D-${data.number} is waiting for you`, 'warning', `/app/decision/D-${data.number}`);
        }
    }

    // ---- state ---------------------------------------------------------

    // True while the person has started answering the shown card: then a
    // background change must not replace it.
    engaged() {
        return !!this.choice || !!this.draft.trim() || !!this.review || this.busy;
    }

    applyCounts(desk) {
        this.counts = desk?.counts || this.counts;
        this.updateBadges();
    }

    // Shows a card (or the empty desk). The card is rebuilt only when it is a
    // different card or forced; otherwise nothing in it is touched.
    showCard(card, { force = false } = {}) {
        const same = card && this.card && card.id === this.card.id;
        if (same && !force && this.scroll.querySelector(`.decision-card[data-id="${card.id}"]`)) {
            this.card = { ...this.card, ...card };
            return;
        }
        if (!same) this.resetAnswer();
        this.card = card;
        this.cardClosed = '';
        this.hideBanner();
        this.render();
    }

    resetAnswer() {
        this.choice = '';
        this.draft = '';
        this.fromAudio = false;
    }

    // A background refresh: decides what to do with the shown card given the
    // server desk, without disturbing an answer in progress.
    async reconcile(deskCard) {
        if (this.complement && this.complement.until > Date.now()) {
            // The complement box stays; the next card waits for "Next".
            return;
        }
        if (this.complement && !this.review) {
            this.complement = null;
            this.render();
        }
        const shown = this.card;
        if (deskCard && shown && deskCard.id === shown.id) {
            if (deskCard.version !== shown.version) this.card = { ...shown, ...deskCard };
            return;
        }
        if (!shown || !this.engaged()) {
            this.showCard(deskCard);
            return;
        }
        // The person is answering and the desk moved on: find out why, keep
        // the card and its text, and say so.
        let status = '';
        try {
            const current = await this.api('GET', `/decisions/${encodeURIComponent(shown.id)}`);
            status = current?.status || '';
            if (status && status !== 'answered' && status !== 'cancelled') this.card = { ...shown, version: current.version, status };
        } catch (err) {
            status = '';
        }
        if (status === 'answered' || status === 'cancelled') {
            this.cardClosed = status;
            this.showBanner(`${shown.ref} was ${status} elsewhere. Your text was not sent; copy it if you need it.`, deskCard ? 'Show the next card' : 'Close');
        } else if (deskCard && deskCard.urgency === 'now') {
            this.showBanner(`${deskCard.ref} is urgent and waiting.`, `Open ${deskCard.ref}`, deskCard.ref);
        }
        this.updateActionbar();
    }

    showBanner(text, actionLabel, ref = '') {
        this.banner.textContent = '';
        this.banner.appendChild(this.el('span', 'dq-banner-text', text));
        if (actionLabel) {
            const button = this.el('button', 'btn btn-secondary dq-banner-action', actionLabel);
            button.dataset.decisionAction = 'banner';
            button.dataset.ref = ref;
            button.title = actionLabel;
            this.banner.appendChild(button);
        }
        this.banner.classList.remove('hidden');
    }

    hideBanner() {
        this.banner.classList.add('hidden');
        this.banner.textContent = '';
    }

    // ---- input ---------------------------------------------------------

    onInput(event) {
        const target = event.target;
        if (target?.classList?.contains('decision-text')) {
            this.draft = target.value;
            this.updateActionbar();
        } else if (target?.classList?.contains('decision-complement-text')) {
            this.complementDraft = target.value;
            this.updateActionbar();
        }
    }

    onKey(event) {
        if (!this.isActive() || this.busy) return;
        if (this.review) {
            if (event.key === 'Escape') { event.preventDefault(); this.closeReview(); }
            return;
        }
        if (!this.card || this.complement) return;
        const target = event.target;
        if (target && (target.tagName === 'TEXTAREA' || target.tagName === 'INPUT' || target.isContentEditable)) return;
        if (event.metaKey || event.ctrlKey || event.altKey) return;
        const index = Number(event.key);
        const options = this.card.options || [];
        if (Number.isInteger(index) && index >= 1 && index <= options.length) {
            // A digit selects; sending still goes through the review.
            event.preventDefault();
            this.select(options[index - 1].id);
        }
    }

    async onClick(event) {
        const button = event.target.closest('[data-decision-action]');
        if (!button || !this.root.contains(button) || button.disabled) return;
        const action = button.dataset.decisionAction;
        switch (action) {
            case 'choose':
                return this.select(button.dataset.choice, { focus: true });
            case 'review':
                return this.openReview();
            case 'review-back':
                return this.closeReview();
            case 'review-confirm':
                return this.confirmReview();
            case 'dictate':
                return this.dictate('.decision-text', false);
            case 'dictate-complement':
                return this.dictate('.decision-complement-text', true);
            case 'next':
                this.complement = null;
                this.complementDraft = '';
                this.card = null;
                return this.loadDesk({ present: true });
            case 'later':
                this.toggleLater();
                return;
            case 'snooze':
                return this.snooze(Number(button.dataset.minutes) || 240);
            case 'banner':
                if (button.dataset.ref) return this.openCard(button.dataset.ref);
                this.card = null;
                this.resetAnswer();
                this.hideBanner();
                return this.loadDesk({ present: true });
            case 'quick':
                this.quickOnly = !this.quickOnly;
                this.root.querySelector('[data-decision-action="quick"]')?.setAttribute('aria-pressed', String(this.quickOnly));
                if (!this.engaged()) {
                    this.card = null;
                    await this.loadDesk({ present: true });
                }
                if (this.queueOpen) await this.loadQueue();
                return;
            case 'queue':
                this.queueOpen = !this.queueOpen;
                this.applyQueueVisibility();
                if (this.queueOpen) await this.loadQueue();
                return;
            case 'open-card':
                if (window.matchMedia('(max-width: 768px)').matches) {
                    this.queueOpen = false;
                    this.applyQueueVisibility();
                }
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

    // Selects one answer choice. Changes only attributes and the visibility
    // of the text panel; the focus goes to the field when the person picked
    // "Write my own answer" with a tap (a user gesture, so the phone opens
    // its keyboard), without scrolling the page.
    select(choice, { focus = false } = {}) {
        if (!this.card || this.cardClosed) return;
        this.choice = choice;
        this.scroll.querySelectorAll('[data-decision-action="choose"]').forEach(item => {
            const on = item.dataset.choice === choice;
            item.setAttribute('aria-checked', String(on));
            item.classList.toggle('selected', on);
        });
        const panel = this.scroll.querySelector('.dq-text-panel');
        if (panel) {
            const showText = choice === DECISION_TEXT_CHOICE;
            panel.hidden = !showText;
            if (showText && focus) panel.querySelector('.decision-text')?.focus({ preventScroll: true });
        }
        this.updateActionbar();
    }

    hasOptions(card) {
        return (card?.options || []).length > 0;
    }

    // The answer as it would be sent now, or null when there is none.
    currentAnswer() {
        const card = this.card;
        if (!card) return null;
        if (this.choice === DECISION_TEXT_CHOICE) {
            const text = this.draft.trim();
            return text ? { mode: 'text', text, from_audio: this.fromAudio } : null;
        }
        if (this.choice) {
            const option = (card.options || []).find(o => o.id === this.choice);
            return option ? { mode: 'option', option: option.id } : null;
        }
        return null;
    }

    dictate(selector, complement) {
        if (!window.voiceInput) return;
        window.voiceInput.startRecordingWithCallback((text) => {
            const field = this.root.querySelector(selector);
            if (!field || !text) return;
            field.value = field.value ? `${field.value} ${text}` : text;
            if (complement) {
                this.complementFromAudio = true;
                this.complementDraft = field.value;
            } else {
                this.fromAudio = true;
                this.draft = field.value;
            }
            this.updateActionbar();
        });
    }

    // ---- review and send ----------------------------------------------

    openReview() {
        if (this.busy) return;
        let payload;
        let kind;
        if (this.complement) {
            const text = this.complementDraft.trim();
            if (!text) return;
            kind = 'complement';
            payload = { text, from_audio: this.complementFromAudio };
        } else {
            if (this.cardClosed) return;
            payload = this.currentAnswer();
            if (!payload) return;
            kind = 'answer';
            payload.expected_version = this.card.version;
        }
        const cardId = kind === 'complement' ? this.complement.id : this.card.id;
        const ref = kind === 'complement' ? this.complement.ref : this.card.ref;
        this.review = { kind, payload, cardId, ref };
        // Leave the field so the keyboard closes behind the sheet.
        if (document.activeElement && this.root.contains(document.activeElement)) document.activeElement.blur();
        this.renderReview();
        this.reviewBox.classList.remove('hidden');
        this.reviewBox.querySelector('[data-decision-action="review-confirm"]')?.focus({ preventScroll: true });
    }

    closeReview() {
        this.review = null;
        this.reviewBox.classList.add('hidden');
    }

    renderReview() {
        const body = this.reviewBox.querySelector('.dq-review-body');
        body.textContent = '';
        const { kind, payload, ref } = this.review;
        const question = kind === 'complement' ? this.complement.question : this.card.question;
        body.appendChild(this.el('p', 'dq-review-ref', `${ref} · ${question}`));
        if (kind === 'complement') {
            body.appendChild(this.el('p', 'dq-review-label', `Complement to your answer${payload.from_audio ? ' (dictated)' : ''}:`));
            body.appendChild(this.el('blockquote', 'dq-review-text', payload.text));
        } else if (payload.mode === 'option') {
            const options = this.card.options || [];
            const index = options.findIndex(o => o.id === payload.option);
            body.appendChild(this.el('p', 'dq-review-label', 'You are answering with the option:'));
            body.appendChild(this.el('blockquote', 'dq-review-option', `${index + 1}. ${options[index].label}`));
            body.appendChild(this.el('p', 'dq-review-note', 'No text will be sent.'));
        } else {
            body.appendChild(this.el('p', 'dq-review-label', `You are answering with your text${payload.from_audio ? ' (dictated)' : ''}:`));
            body.appendChild(this.el('blockquote', 'dq-review-text', payload.text));
            if (this.hasOptions(this.card)) body.appendChild(this.el('p', 'dq-review-note', 'No option will be sent.'));
        }
        const confirm = this.reviewBox.querySelector('[data-decision-action="review-confirm"]');
        confirm.textContent = kind === 'complement' ? 'Confirm and send complement' : 'Confirm and send';
    }

    async confirmReview() {
        if (!this.review || this.busy) return;
        const { kind, payload, cardId, ref } = this.review;
        this.busy = true;
        this.setBusy(true);
        try {
            if (kind === 'complement') {
                await this.api('POST', `/decisions/${encodeURIComponent(cardId)}/complement`, payload);
                window.app?.showToast('Decision', `Complement sent to ${ref}`, 'success');
                this.closeReview();
                this.complement = null;
                this.complementDraft = '';
                this.complementFromAudio = false;
                this.card = null;
                this.busy = false;
                await this.loadDesk({ present: true });
                return;
            }
            const answered = await this.api('POST', `/decisions/${encodeURIComponent(cardId)}/answer`, payload);
            const recorded = answered?.answers?.[0];
            const summary = recorded?.option_id
                ? `Option: ${recorded.option_label}`
                : `Text: ${recorded?.text || payload.text || ''}`;
            this.closeReview();
            this.complement = { ref, id: cardId, question: this.card?.question || '', summary, until: Date.now() + DECISION_COMPLEMENT_MS };
            this.complementDraft = '';
            this.complementFromAudio = false;
            this.card = null;
            this.resetAnswer();
            this.hideBanner();
            this.render();
            setTimeout(() => {
                if (this.complement && this.complement.id === cardId && this.complement.until <= Date.now() && !this.review) {
                    this.complement = null;
                    if (this.isActive()) this.loadDesk({ present: true });
                }
            }, DECISION_COMPLEMENT_MS + 500);
            this.loadCounts();
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
            this.closeReview();
        } finally {
            this.busy = false;
            this.setBusy(false);
        }
    }

    toggleLater() {
        const menu = this.actionbar.querySelector('.dq-later-menu');
        if (!menu) return;
        menu.hidden = !menu.hidden;
        this.actionbar.querySelector('[data-decision-action="later"]')?.setAttribute('aria-expanded', String(!menu.hidden));
    }

    async snooze(minutes) {
        if (!this.card || this.busy) return;
        this.busy = true;
        try {
            await this.api('POST', `/decisions/${encodeURIComponent(this.card.id)}/snooze`, { minutes });
            this.card = null;
            this.resetAnswer();
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
        } finally {
            this.busy = false;
        }
        await this.loadDesk({ present: true });
        if (this.queueOpen) await this.loadQueue();
    }

    openDocument() {
        const card = this.card;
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
        this.root.querySelectorAll('.dq-actionbar button, .dq-review button').forEach(button => { button.disabled = busy; });
        if (!busy) this.updateActionbar();
    }

    // ---- phone keyboard ------------------------------------------------

    // When the on-screen keyboard covers the bottom of the page (the visual
    // viewport shrinks), the desk is cut to the visible part so the action
    // bar sits right above the keyboard. Only a style changes: no render.
    watchViewport() {
        const vv = window.visualViewport;
        if (!vv) return;
        const fit = () => {
            if (!this.desk || !this.isActive()) return;
            const covered = window.innerHeight - (vv.height + vv.offsetTop);
            if (covered > 80) {
                const top = this.desk.getBoundingClientRect().top;
                const height = Math.max(160, vv.offsetTop + vv.height - top);
                this.desk.style.height = `${Math.round(height)}px`;
                this.desk.classList.add('dq-keyboard');
            } else if (this.desk.style.height) {
                this.desk.style.height = '';
                this.desk.classList.remove('dq-keyboard');
            }
        };
        vv.addEventListener('resize', fit);
        vv.addEventListener('scroll', fit);
    }

    // ---- rendering -----------------------------------------------------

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

    applyQueueVisibility() {
        this.root.querySelector('[data-decision-action="queue"]')?.setAttribute('aria-pressed', String(this.queueOpen));
        this.root.querySelector('.dq-queue')?.classList.toggle('hidden', !this.queueOpen);
        this.root.querySelector('.dq-layout')?.classList.toggle('queue-open', this.queueOpen);
    }

    renderError(err) {
        this.scroll.textContent = '';
        this.scroll.appendChild(this.el('div', 'decision-empty', `Could not load the decision queue: ${err?.message || err}`));
        this.actionbar.classList.add('hidden');
    }

    el(tag, className, text) {
        const node = document.createElement(tag);
        if (className) node.className = className;
        if (text !== undefined && text !== null) node.textContent = text;
        return node;
    }

    // Rebuilds the scroll area. Called only when the card shown changes, not
    // on background events.
    render() {
        if (!this.scroll) return;
        this.root.querySelector('[data-decision-action="quick"]')?.setAttribute('aria-pressed', String(this.quickOnly));
        this.applyQueueVisibility();
        this.updateBadges();
        this.scroll.textContent = '';
        this.scroll.scrollTop = 0;
        if (this.complement && this.complement.until > Date.now()) {
            this.scroll.appendChild(this.renderComplement());
        } else if (this.card) {
            this.scroll.appendChild(this.renderCard(this.card));
        } else {
            let text = 'Nothing to decide. New questions from agents and sessions appear here.';
            if (this.quickOnly && this.counts.queued > 0) text = 'No quick decisions left. Turn off "Quick only" to see the others.';
            else if (this.counts.snoozed > 0) text = `Nothing to decide now. ${this.counts.snoozed} card(s) come back later.`;
            this.scroll.appendChild(this.el('div', 'decision-empty', text));
        }
        this.renderActionbar();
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

    renderCard(card) {
        const node = this.el('article', `decision-card urgency-${card.urgency}`);
        node.dataset.id = card.id;
        node.dataset.kind = card.kind;

        const meta = this.el('div', 'decision-meta');
        meta.appendChild(this.el('span', 'decision-ref', card.ref));
        meta.appendChild(this.el('span', `decision-chip urgency-${card.urgency}`, DECISION_URGENCY_LABELS[card.urgency] || card.urgency));
        meta.appendChild(this.el('span', 'decision-chip', DECISION_EFFORT_LABELS[card.effort] || card.effort));
        if (card.due_at) {
            const due = new Date(card.due_at);
            const label = `${card.overdue ? 'Overdue · ' : 'Due '}${due.toLocaleString([], { dateStyle: 'short', timeStyle: 'short' })}`;
            meta.appendChild(this.el('span', `decision-chip${card.overdue ? ' overdue' : ''}`, label));
        }
        if (card.owner?.agent) meta.appendChild(this.el('span', 'decision-owner', card.owner.agent));
        if (card.front) meta.appendChild(this.el('span', 'decision-front', card.front));
        node.appendChild(meta);

        const { title, context } = this.splitQuestion(card);
        node.appendChild(this.el('h3', 'decision-question', title));
        if (context) node.appendChild(this.el('p', 'decision-context', context));
        if (card.blocks) node.appendChild(this.el('p', 'decision-note', `Blocked: ${card.blocks}`));
        if (card.authorizes) node.appendChild(this.el('p', 'decision-note', `Authorizes only: ${card.authorizes}`));

        if (card.link || card.artifact_id) {
            const read = this.el('button', 'btn btn-secondary decision-read', card.read_minutes ? `Read the document (${card.read_minutes} min)` : 'Read the document');
            read.dataset.decisionAction = 'read';
            read.title = 'Open the document this card asks about';
            node.appendChild(read);
        }

        const group = this.el('div', 'dq-choices');
        group.setAttribute('role', 'radiogroup');
        group.setAttribute('aria-label', 'Your answer');
        group.appendChild(this.el('div', 'dq-choices-title', 'Your answer'));
        (card.options || []).forEach((option, index) => {
            group.appendChild(this.renderChoice(option.id, `${index + 1}. ${option.label}`, option.consequence, option.id === card.recommended));
        });
        group.appendChild(this.renderChoice(DECISION_TEXT_CHOICE, this.hasOptions(card) ? 'Write my own answer' : 'Write your answer', '', false, 'dq-choice-text'));
        node.appendChild(group);

        const panel = this.el('div', 'dq-text-panel');
        panel.hidden = this.choice !== DECISION_TEXT_CHOICE;
        const row = this.el('div', 'decision-input-row');
        const field = this.el('textarea', 'decision-text');
        field.rows = 4;
        field.placeholder = 'Type or dictate your answer';
        field.setAttribute('aria-label', 'Your answer');
        field.value = this.draft;
        row.appendChild(field);
        const mic = this.el('button', 'btn btn-icon decision-mic');
        mic.dataset.decisionAction = 'dictate';
        mic.title = 'Dictate the answer';
        mic.setAttribute('aria-label', 'Dictate the answer');
        mic.innerHTML = DECISION_MIC_ICON;
        row.appendChild(mic);
        panel.appendChild(row);
        node.appendChild(panel);
        return node;
    }

    renderChoice(id, label, consequence, recommended, extraClass = '') {
        const button = this.el('button', `dq-choice ${extraClass}`.trim());
        button.type = 'button';
        button.dataset.decisionAction = 'choose';
        button.dataset.choice = id;
        button.setAttribute('role', 'radio');
        const on = this.choice === id;
        button.setAttribute('aria-checked', String(on));
        button.classList.toggle('selected', on);
        button.title = id === DECISION_TEXT_CHOICE ? 'Answer with your own text' : 'Select this option';
        const mark = this.el('span', 'dq-choice-mark');
        mark.setAttribute('aria-hidden', 'true');
        button.appendChild(mark);
        const body = this.el('span', 'dq-choice-body');
        body.appendChild(this.el('span', 'dq-choice-label', label));
        if (recommended) body.appendChild(this.el('span', 'dq-choice-recommended', '★ recommended'));
        if (consequence) body.appendChild(this.el('span', 'dq-choice-consequence', consequence));
        button.appendChild(body);
        return button;
    }

    renderComplement() {
        const box = this.el('div', 'decision-complement');
        box.appendChild(this.el('div', 'decision-complement-title', `${this.complement.ref} answered`));
        box.appendChild(this.el('p', 'decision-complement-summary', this.complement.summary));
        box.appendChild(this.el('p', 'decision-complement-hint', 'Anything to add? You can send a complement for 10 minutes.'));
        const row = this.el('div', 'decision-input-row');
        const field = this.el('textarea', 'decision-complement-text');
        field.rows = 3;
        field.placeholder = 'Complement (optional)';
        field.setAttribute('aria-label', 'Complement');
        field.value = this.complementDraft;
        row.appendChild(field);
        const mic = this.el('button', 'btn btn-icon decision-mic');
        mic.dataset.decisionAction = 'dictate-complement';
        mic.title = 'Dictate the complement';
        mic.setAttribute('aria-label', 'Dictate the complement');
        mic.innerHTML = DECISION_MIC_ICON;
        row.appendChild(mic);
        box.appendChild(row);
        return box;
    }

    renderActionbar() {
        const bar = this.actionbar;
        bar.textContent = '';
        const complementOpen = this.complement && this.complement.until > Date.now();
        if (!complementOpen && !this.card) {
            bar.classList.add('hidden');
            return;
        }
        bar.classList.remove('hidden');
        const hint = this.el('div', 'dq-hint');
        hint.setAttribute('aria-live', 'polite');
        bar.appendChild(hint);
        const row = this.el('div', 'dq-actions');
        if (complementOpen) {
            const next = this.el('button', 'btn btn-secondary', 'Next decision');
            next.dataset.decisionAction = 'next';
            next.title = 'Go to the next decision';
            const send = this.el('button', 'btn btn-primary dq-review-btn', 'Review complement');
            send.dataset.decisionAction = 'review';
            send.title = 'Review the complement before sending it';
            row.append(next, send);
        } else {
            const later = this.el('button', 'btn btn-secondary dq-later', 'Later');
            later.dataset.decisionAction = 'later';
            later.title = 'Put this card off';
            later.setAttribute('aria-expanded', 'false');
            const send = this.el('button', 'btn btn-primary dq-review-btn', 'Review answer');
            send.dataset.decisionAction = 'review';
            send.title = 'Review what will be sent';
            row.append(later, send);
            const menu = this.el('div', 'dq-later-menu');
            menu.hidden = true;
            DECISION_SNOOZES.forEach(([minutes, label]) => {
                const item = this.el('button', 'btn btn-secondary', label);
                item.dataset.decisionAction = 'snooze';
                item.dataset.minutes = String(minutes);
                item.title = label;
                menu.appendChild(item);
            });
            bar.appendChild(menu);
        }
        bar.appendChild(row);
        this.updateActionbar();
    }

    // Enables the review button and says what is missing. In place: no
    // rebuild, so it can run on every keystroke.
    updateActionbar() {
        const send = this.actionbar?.querySelector('.dq-review-btn');
        const hint = this.actionbar?.querySelector('.dq-hint');
        if (!send || !hint) return;
        let ready;
        let message;
        if (this.complement && this.complement.until > Date.now()) {
            ready = !!this.complementDraft.trim();
            message = ready ? '' : 'Write a complement to send one, or go to the next decision.';
        } else if (this.cardClosed) {
            ready = false;
            message = 'This card is closed.';
        } else {
            ready = !!this.currentAnswer();
            if (ready) message = '';
            else if (this.choice === DECISION_TEXT_CHOICE) message = 'Write your answer to continue.';
            else message = this.hasOptions(this.card) ? 'Pick an option or write your own answer.' : 'Write your answer to continue.';
        }
        send.disabled = !ready || this.busy;
        hint.textContent = message;
        hint.hidden = !message;
    }

    renderQueue() {
        const list = this.root.querySelector('.decision-queue-list');
        if (!list) return;
        list.textContent = '';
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
            const head = this.el('span', 'decision-queue-head');
            head.appendChild(this.el('span', 'decision-ref', card.ref));
            head.appendChild(this.el('span', `decision-chip urgency-${card.urgency}`, DECISION_URGENCY_LABELS[card.urgency] || card.urgency));
            head.appendChild(this.el('span', 'decision-chip', DECISION_EFFORT_LABELS[card.effort] || card.effort));
            if (card.status !== 'queued') head.appendChild(this.el('span', 'decision-chip', card.status === 'on_desk' ? 'on the desk' : 'later'));
            button.appendChild(head);
            button.appendChild(this.el('span', 'decision-queue-question', card.question));
            item.appendChild(button);
            list.appendChild(item);
        });
    }
}

const DECISION_MIC_ICON = '<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><rect x="9" y="2" width="6" height="12" rx="3"></rect><path d="M5 10v1a7 7 0 0 0 14 0v-1"></path><line x1="12" y1="18" x2="12" y2="22"></line></svg>';

window.decisionQueue = new DecisionQueue();
