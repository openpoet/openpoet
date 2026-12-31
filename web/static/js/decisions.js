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
// - "Ask for more context" is a third kind of choice in the same group: it
//   never answers. Its review says the card leaves the queue and comes back
//   when the owner updates it (or on its own after 30 minutes without an
//   acknowledgement, 24 hours with one).
// - "Skip" (button, or swiping the card to the left on a touch screen) puts
//   the card at the back of the deck; "‹" goes back to the previous card and
//   "Undo" brings a skipped card back. What was typed on a card stays with
//   that card while the view is open.
// - A card that changes while it is shown (new context or link from its
//   owner) is patched in place: the choice, the text and the focus stay.

const DECISION_URGENCY_LABELS = { now: 'Now', today: 'Today', week: 'This week', whenever: 'Whenever' };
const DECISION_EFFORT_LABELS = { quick: 'Quick', medium: 'Medium', long: 'Long' };
const DECISION_COMPLEMENT_MS = 10 * 60 * 1000;
const DECISION_PROMPTS_SETTING = 'decisions_session_prompts';
const DECISION_TEXT_CHOICE = '__text__';
const DECISION_CONTEXT_CHOICE = '__context__';
const DECISION_UNDO_MS = 6000;
const DECISION_SWIPE_RATIO = 0.35;
const DECISION_SWIPE_EDGE = 24;
const DECISION_LINK_PATTERN = /(https?:\/\/[^\s<>"']+|\/app\/[^\s<>"']+)/g;
const DECISION_RETURN_REASONS = {
    updated: 'came back with new context',
    reasked: 'came back: the session asked again',
    timeout: 'came back without new context (24 h passed)',
    not_received: 'came back: the request was not acknowledged within 30 minutes',
};
const DECISION_SNOOZES = [[60, 'Later (1h)'], [240, 'Later (4h)'], [24 * 60, 'Tomorrow']];

class DecisionQueue {
    constructor() {
        this.root = document.getElementById('view-decisions');
        this.card = null;        // the card shown (may differ from the server desk)
        this.cardClosed = '';    // set when the shown card was closed elsewhere
        this.counts = { open: 0, queued: 0, quick: 0, snoozed: 0, now: 0, on_desk: 0, awaiting_context: 0, skipped: 0, important: 0 };
        this.quickOnly = false;
        this.deck = 'all';       // the flow deck the next card comes from
        this.listDeck = '';      // a list deck shown in the queue panel (waiting, skipped)
        this.decks = [];
        this.history = [];       // refs of the cards shown before, for "‹"
        this.drafts = new Map(); // card id -> what was typed on it
        this.contextDraft = '';
        this.contextFromAudio = false;
        this.undo = null;        // { ref, until }
        this._undoTimer = null;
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
        this.decksBar = this.root.querySelector('.dq-decks');
        this.undoBox = this.root.querySelector('.dq-undo');
        this.root.addEventListener('click', (event) => this.onClick(event));
        this.root.addEventListener('input', (event) => this.onInput(event));
        document.addEventListener('keydown', (event) => this.onKey(event));
        this.watchViewport();
        this.watchSwipe();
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
            // The server keeps a card on the desk that belongs to the deck,
            // or brings up the next card of the deck.
            if (present && !this.complement && (!desk.card || this.deck !== 'all') && desk.counts.queued > 0) {
                desk = await this.api('POST', '/decisions/next', this.deck !== 'all' ? { deck: this.deck } : {});
            }
            this.applyCounts(desk);
            if (background) await this.reconcile(desk.card || null);
            else this.showCard(desk.card || null);
        } catch (err) {
            if (!background) this.renderError(err);
        }
    }

    async openCard(ref, { remember = true } = {}) {
        if (window.app) window.app._pendingDecisionRef = '';
        try {
            const desk = await this.api('POST', `/decisions/${encodeURIComponent(ref)}/open`, {});
            this.applyCounts(desk);
            this.complement = null;
            if (this.card && desk.card && this.card.id === desk.card.id) {
                this.patchCard({ ...this.card, ...desk.card });
                window.app?._syncURLState?.({ replace: true });
                return;
            }
            this.showCard(desk.card || null, { remember });
            window.app?._syncURLState?.({ replace: true });
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
            await this.loadDesk({ present: true });
        }
    }

    async loadQueue() {
        try {
            const deck = this.listDeck || (this.deck !== 'all' ? this.deck : '');
            const result = await this.api('GET', `/decisions?status=open${deck ? `&deck=${encodeURIComponent(deck)}` : ''}`);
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
        if (data?.event === 'decision.context_returned' && (!this.isActive() || this.card?.id !== data.card_id)) {
            window.app?.showToast('Decision', `D-${data.number} is back in the queue with the context you asked for`, 'info', `/app/decision/D-${data.number}`);
        }
    }

    // ---- state ---------------------------------------------------------

    // True while the person has started answering the shown card: then a
    // background change must not replace it.
    engaged() {
        return !!this.choice || !!this.draft.trim() || !!this.contextDraft.trim() || !!this.review || this.busy;
    }

    applyCounts(desk) {
        this.counts = { ...this.counts, ...(desk?.counts || {}) };
        if (Array.isArray(desk?.decks)) {
            this.decks = desk.decks;
            this.renderDecks();
        }
        this.updateBadges();
    }

    // Shows a card (or the empty desk). The card is rebuilt only when it is a
    // different card or forced; otherwise nothing in it is touched.
    showCard(card, { force = false, remember = true } = {}) {
        const same = card && this.card && card.id === this.card.id;
        if (same && !force && this.scroll.querySelector(`.decision-card[data-id="${card.id}"]`)) {
            this.patchCard({ ...this.card, ...card });
            return;
        }
        if (!same) {
            if (this.card) {
                this.saveDraft();
                if (remember && card && this.history[this.history.length - 1] !== this.card.ref) {
                    this.history.push(this.card.ref);
                    if (this.history.length > 50) this.history.shift();
                }
            }
            this.restoreDraft(card);
        }
        this.card = card;
        this.cardClosed = '';
        this.hideBanner();
        this.render();
    }

    resetAnswer() {
        this.choice = '';
        this.draft = '';
        this.fromAudio = false;
        this.contextDraft = '';
        this.contextFromAudio = false;
    }

    // What was typed on a card stays with it while the view is open, so
    // skipping a card and coming back to it loses nothing.
    saveDraft() {
        if (!this.card) return;
        if (this.choice || this.draft.trim() || this.contextDraft.trim()) {
            this.drafts.set(this.card.id, {
                choice: this.choice, draft: this.draft, fromAudio: this.fromAudio,
                contextDraft: this.contextDraft, contextFromAudio: this.contextFromAudio,
            });
        } else {
            this.drafts.delete(this.card.id);
        }
    }

    restoreDraft(card) {
        this.resetAnswer();
        const saved = card && this.drafts.get(card.id);
        if (!saved) return;
        this.choice = saved.choice;
        this.draft = saved.draft;
        this.fromAudio = saved.fromAudio;
        this.contextDraft = saved.contextDraft;
        this.contextFromAudio = saved.contextFromAudio;
        if (this.choice === DECISION_CONTEXT_CHOICE && !this.canRequestContext(card)) this.choice = '';
    }

    // Applies a newer version of the shown card without rebuilding it: the
    // context, the document button, the star, the counters and the banner
    // about a context request change; the choice and the typed text stay.
    patchCard(card) {
        const previous = this.card;
        this.card = card;
        const node = this.scroll.querySelector(`.decision-card[data-id="${card.id}"]`);
        if (!node || !previous) return;
        const changed = [];
        const { context } = this.splitQuestion(card);
        const contextNode = node.querySelector('.decision-context');
        if ((previous.context || '') !== (card.context || '')) {
            if (contextNode) {
                this.linkifyInto(contextNode, context);
            } else if (context) {
                const fresh = this.el('p', 'decision-context');
                this.linkifyInto(fresh, context);
                node.querySelector('.decision-question')?.after(fresh);
            }
            changed.push('context');
        }
        if ((previous.link || '') !== (card.link || '') || (previous.artifact_id || '') !== (card.artifact_id || '')) {
            node.querySelector('.decision-read')?.remove();
            const read = this.renderReadButton(card);
            if (read) node.querySelector('.dq-choices')?.before(read);
            changed.push('link');
        }
        const star = node.querySelector('[data-decision-action="star"]');
        if (star) this.applyStar(star, card.important);
        const status = node.querySelector('.dq-context-status');
        const fresh = this.renderContextStatus(card, changed);
        if (status) status.replaceWith(fresh || this.el('div', 'dq-context-status hidden'));
        if (changed.length) {
            node.querySelectorAll('.dq-changed').forEach(item => item.classList.remove('dq-changed'));
            if (changed.includes('context')) node.querySelector('.decision-context')?.classList.add('dq-changed');
            if (changed.includes('link')) node.querySelector('.decision-read')?.classList.add('dq-changed');
            if (this.review && this.review.kind !== 'complement') {
                this.showBanner(`${card.ref} changed while you were reviewing (${changed.join(', ')}). Check it before you send.`, '');
                this.closeReview();
            }
        }
        // A context choice the card no longer takes is dropped.
        const contextChoice = node.querySelector(`[data-choice="${DECISION_CONTEXT_CHOICE}"]`);
        if (contextChoice) contextChoice.hidden = !this.canRequestContext(card);
        if (this.choice === DECISION_CONTEXT_CHOICE && !this.canRequestContext(card)) this.select('');
        this.updateActionbar();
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
            if (deskCard.version !== shown.version) this.patchCard({ ...shown, ...deskCard });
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
        } else if (target?.classList?.contains('decision-context-text')) {
            this.contextDraft = target.value;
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
            case 'dictate-context':
                return this.dictate('.decision-context-text', false, true);
            case 'review-as-context':
                return this.reviewAsContext();
            case 'skip':
                return this.skip();
            case 'prev':
                return this.previous();
            case 'undo':
                return this.undoSkip();
            case 'star':
                return this.toggleStar();
            case 'deck':
                return this.chooseDeck(button.dataset.deck, button.dataset.flow === 'true');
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
            case 'decline':
                return this.confirmDecline();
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
        const contextPanel = this.scroll.querySelector('.dq-context-panel');
        if (contextPanel) {
            const showContext = choice === DECISION_CONTEXT_CHOICE;
            contextPanel.hidden = !showContext;
            if (showContext && focus) contextPanel.querySelector('.decision-context-text')?.focus({ preventScroll: true });
        }
        this.updateActionbar();
    }

    canRequestContext(card) {
        return !!card && card.context_requestable && !card.awaiting_context;
    }

    ownerName(card) {
        if (card?.owner?.agent) return card.owner.agent;
        if (card?.owner?.type === 'session') return 'the session';
        if (card?.owner?.type === 'automation_client') return 'the agent';
        return 'the owner';
    }

    hasOptions(card) {
        return (card?.options || []).length > 0;
    }

    // A card takes free text unless it has options and its owner declared a
    // strict choice.
    allowsText(card) {
        return !this.hasOptions(card) || card?.allow_custom_answer !== false;
    }

    // The answer as it would be sent now, or null when there is none.
    currentAnswer() {
        const card = this.card;
        if (!card) return null;
        if (this.choice === DECISION_TEXT_CHOICE) {
            const text = this.draft.trim();
            return text ? { mode: 'text', text, from_audio: this.fromAudio } : null;
        }
        if (this.choice === DECISION_CONTEXT_CHOICE) {
            const text = this.contextDraft.trim();
            return text && this.canRequestContext(card) ? { mode: 'context', text, from_audio: this.contextFromAudio } : null;
        }
        if (this.choice) {
            const option = (card.options || []).find(o => o.id === this.choice);
            return option ? { mode: 'option', option: option.id } : null;
        }
        return null;
    }

    dictate(selector, complement, contextRequest = false) {
        if (!window.voiceInput) return;
        window.voiceInput.startRecordingWithCallback((text) => {
            const field = this.root.querySelector(selector);
            if (!field || !text) return;
            field.value = field.value ? `${field.value} ${text}` : text;
            if (complement) {
                this.complementFromAudio = true;
                this.complementDraft = field.value;
            } else if (contextRequest) {
                this.contextFromAudio = true;
                this.contextDraft = field.value;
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
            kind = payload.mode === 'context' ? 'context' : 'answer';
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
        } else if (kind === 'context') {
            const owner = this.ownerName(this.card);
            body.appendChild(this.el('p', 'dq-review-label', `You are asking ${owner} for more context${payload.from_audio ? ' (dictated)' : ''}:`));
            body.appendChild(this.el('blockquote', 'dq-review-text', payload.text));
            body.appendChild(this.el('p', 'dq-review-note dq-review-strong', 'This is not your answer. Nothing is decided.'));
            body.appendChild(this.el('p', 'dq-review-note',
                `${ref} leaves the queue and comes back when ${owner} updates it. If ${owner} does not confirm it got the request within 30 minutes, it comes back then; if ${owner} confirms, it comes back within 24 hours anyway.`));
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
            body.appendChild(this.el('p', 'dq-review-note', 'This answers the card and closes it.'));
            if (this.canRequestContext(this.card) && this.looksLikeContextRequest(payload.text)) {
                const hint = this.el('div', 'dq-review-suggest');
                hint.appendChild(this.el('p', 'dq-review-note', 'This reads like a request for more information, not an answer.'));
                const button = this.el('button', 'btn btn-secondary', 'Send it as a context request instead');
                button.dataset.decisionAction = 'review-as-context';
                button.title = 'Ask the owner for this instead of answering; the card comes back';
                hint.appendChild(button);
                body.appendChild(hint);
            }
        }
        const confirm = this.reviewBox.querySelector('[data-decision-action="review-confirm"]');
        confirm.textContent = kind === 'complement' ? 'Confirm and send complement' : kind === 'context' ? 'Send context request' : 'Confirm and send';
        confirm.title = kind === 'context' ? 'Send this request; the card comes back later' : 'Send this answer';
    }

    // A text answer that asks for something (a question, a link) instead of
    // deciding: offered as a context request in the review.
    looksLikeContextRequest(text) {
        const value = String(text || '').trim();
        if (!value) return false;
        if (/\?\s*$/.test(value)) return true;
        return /\b(link|manda|mande|envia|envie|send me|qual [eé]|which|what is|onde|where|preciso (de|saber)|need (to know|more))\b/i.test(value);
    }

    // Turns the text answer under review into a context request.
    reviewAsContext() {
        if (!this.review || this.review.kind !== 'answer' || this.review.payload.mode !== 'text') return;
        this.contextDraft = this.review.payload.text;
        this.contextFromAudio = !!this.review.payload.from_audio;
        this.draft = '';
        this.fromAudio = false;
        const textField = this.scroll.querySelector('.decision-text');
        if (textField) textField.value = '';
        const contextField = this.scroll.querySelector('.decision-context-text');
        if (contextField) contextField.value = this.contextDraft;
        this.select(DECISION_CONTEXT_CHOICE);
        this.review = { ...this.review, kind: 'context', payload: { mode: 'context', text: this.contextDraft, from_audio: this.contextFromAudio, expected_version: this.card.version } };
        this.renderReview();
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
            if (kind === 'context') {
                await this.api('POST', `/decisions/${encodeURIComponent(cardId)}/request-context`, {
                    text: payload.text, from_audio: !!payload.from_audio, expected_version: payload.expected_version,
                });
                window.app?.showToast('Decision', `${ref} is waiting for context from ${this.ownerName(this.card)}. It comes back to the queue.`, 'success');
                this.closeReview();
                this.drafts.delete(cardId);
                this.resetAnswer();
                this.history.push(ref);
                this.card = null;
                this.busy = false;
                await this.loadDesk({ present: true });
                if (this.queueOpen) await this.loadQueue();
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
            this.drafts.delete(cardId);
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

    // "Excluir card": asks first, then takes the card out of the queue for
    // good, without an answer. Its owner is told the person chose not to
    // answer.
    confirmDecline() {
        if (!this.card || this.busy) return;
        const card = this.card;
        this.toggleLater();
        const run = () => this.decline(card);
        if (typeof window.showConfirmModal === 'function') {
            window.showConfirmModal('Excluir este card?', 'Ele sai da fila sem resposta.', run, 'Excluir', null, 'Cancelar');
        } else if (window.confirm('Excluir este card? Ele sai da fila sem resposta.')) {
            run();
        }
    }

    async decline(card) {
        if (!card || this.busy) return;
        this.busy = true;
        try {
            await this.api('POST', `/decisions/${encodeURIComponent(card.id)}/decline`, { version: card.version });
            if (this.card?.id === card.id) {
                this.card = null;
                this.resetAnswer();
            }
            window.app?.showToast('Decision', `${card.ref} excluído: saiu da fila sem resposta.`, 'info');
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
        } finally {
            this.busy = false;
        }
        await this.loadDesk({ present: true });
        if (this.queueOpen) await this.loadQueue();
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

    // ---- skip, previous, undo, decks, star ----------------------------

    async skip() {
        if (!this.card || this.busy || this.review) return;
        const skipped = this.card;
        this.busy = true;
        this.setBusy(true);
        try {
            const result = await this.api('POST', `/decisions/${encodeURIComponent(skipped.id)}/skip`, this.deck !== 'all' ? { deck: this.deck } : {});
            this.applyCounts(result.desk);
            this.busy = false;
            this.showCard(result.desk?.card || null);
            const waiting = result.skipped?.status === 'snoozed';
            this.showUndo(skipped.ref, waiting ? `${skipped.ref} is back to waiting for context.` : `${skipped.ref} skipped.`);
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
        } finally {
            this.busy = false;
            this.setBusy(false);
        }
        if (this.queueOpen) await this.loadQueue();
    }

    async previous() {
        if (this.busy) return;
        while (this.history.length) {
            const ref = this.history.pop();
            if (ref && ref !== this.card?.ref) return this.openCard(ref, { remember: false });
        }
    }

    showUndo(ref, text) {
        if (!this.undoBox) return;
        clearTimeout(this._undoTimer);
        this.undo = { ref, until: Date.now() + DECISION_UNDO_MS };
        this.undoBox.textContent = '';
        this.undoBox.appendChild(this.el('span', 'dq-undo-text', text));
        const button = this.el('button', 'btn btn-secondary dq-undo-btn', 'Undo');
        button.dataset.decisionAction = 'undo';
        button.title = `Bring ${ref} back`;
        this.undoBox.appendChild(button);
        this.undoBox.classList.remove('hidden');
        this._undoTimer = setTimeout(() => this.hideUndo(), DECISION_UNDO_MS);
    }

    hideUndo() {
        clearTimeout(this._undoTimer);
        this.undo = null;
        if (!this.undoBox) return;
        this.undoBox.classList.add('hidden');
        this.undoBox.textContent = '';
    }

    async undoSkip() {
        const ref = this.undo?.ref;
        this.hideUndo();
        if (ref) await this.openCard(ref, { remember: false });
    }

    async chooseDeck(id, flow) {
        if (!id) return;
        if (!flow) {
            // A list deck (waiting, skipped) opens in the queue panel.
            this.listDeck = this.listDeck === id ? '' : id;
            this.queueOpen = !!this.listDeck || this.queueOpen;
            this.renderDecks();
            this.applyQueueVisibility();
            await this.loadQueue();
            return;
        }
        this.listDeck = '';
        this.deck = id;
        this.quickOnly = id === 'quick';
        this.renderDecks();
        if (!this.engaged()) {
            if (this.card) this.saveDraft();
            this.card = null;
            await this.loadDesk({ present: true });
        }
        if (this.queueOpen) await this.loadQueue();
    }

    applyStar(button, on) {
        button.setAttribute('aria-pressed', String(!!on));
        button.textContent = on ? '★' : '☆';
        button.title = on ? 'Important: tap to remove the star' : 'Mark as important';
        button.setAttribute('aria-label', button.title);
    }

    async toggleStar() {
        if (!this.card || this.busy) return;
        const important = !this.card.important;
        try {
            const card = await this.api('POST', `/decisions/${encodeURIComponent(this.card.id)}/mark`, { important });
            if (this.card && card?.id === this.card.id) this.patchCard({ ...this.card, ...card });
            this.loadCounts();
        } catch (err) {
            window.app?.showToast('Decision', err.message || String(err), 'error');
        }
    }

    renderDecks() {
        const bar = this.decksBar;
        if (!bar) return;
        bar.textContent = '';
        const decks = this.decks.length ? this.decks : [{ id: 'all', label: 'All', count: this.counts.queued, flow: true }];
        decks.forEach(deck => {
            const always = ['all', 'urgent', 'quick', 'important', 'waiting'].includes(deck.id);
            if (!always && !deck.count && this.deck !== deck.id && this.listDeck !== deck.id) return;
            const active = deck.flow ? this.deck === deck.id : this.listDeck === deck.id;
            const button = this.el('button', `dq-deck${deck.flow ? '' : ' dq-deck-list'}`);
            button.type = 'button';
            button.dataset.decisionAction = 'deck';
            button.dataset.deck = deck.id;
            button.dataset.flow = String(!!deck.flow);
            button.setAttribute('aria-pressed', String(active));
            button.title = deck.flow ? `Decide the ${deck.label.toLowerCase()} cards one by one` : `List the ${deck.label.toLowerCase()} cards`;
            button.appendChild(this.el('span', 'dq-deck-label', deck.label));
            button.appendChild(this.el('span', 'dq-deck-count', String(deck.count || 0)));
            bar.appendChild(button);
        });
    }

    // ---- swipe to skip ---------------------------------------------------

    // Swiping the card to the left skips it. Only a touch that starts on the
    // card's text (not on a choice, a field, a button or a link, and not at
    // the screen edges where the system back gesture lives) counts; a mostly
    // vertical move is a scroll; letting go before 35% of the width (and
    // without a quick flick) puts the card back. Nothing is selected or sent.
    watchSwipe() {
        if (!this.scroll) return;
        let gesture = null;
        const reduced = () => window.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
        const reset = (card) => {
            if (!card) return;
            card.style.transform = '';
            card.style.opacity = '';
            card.classList.remove('dq-swiping');
        };
        this.scroll.addEventListener('pointerdown', (event) => {
            if (event.pointerType !== 'touch' || this.busy || this.review || this.complement) return;
            const card = event.target.closest?.('.decision-card');
            if (!card || !this.card || event.target.closest('button, a, textarea, input, select, .dq-choices, .dq-text-panel, .dq-context-panel')) return;
            if (this.desk?.classList.contains('dq-keyboard')) return;
            const active = document.activeElement;
            if (active && (active.tagName === 'TEXTAREA' || active.tagName === 'INPUT')) return;
            if (event.clientX < DECISION_SWIPE_EDGE || event.clientX > window.innerWidth - DECISION_SWIPE_EDGE) return;
            gesture = { card, id: event.pointerId, x: event.clientX, y: event.clientY, t: performance.now(), dx: 0, axis: '' };
        });
        this.scroll.addEventListener('pointermove', (event) => {
            if (!gesture || event.pointerId !== gesture.id) return;
            const dx = event.clientX - gesture.x;
            const dy = event.clientY - gesture.y;
            if (!gesture.axis) {
                if (Math.abs(dx) < 10 && Math.abs(dy) < 10) return;
                gesture.axis = Math.abs(dx) > Math.abs(dy) * 1.3 ? 'x' : 'y';
                if (gesture.axis === 'y') { gesture = null; return; }
                gesture.card.classList.add('dq-swiping');
            }
            gesture.dx = Math.min(0, dx);
            if (!reduced()) {
                gesture.card.style.transform = `translateX(${gesture.dx}px)`;
                gesture.card.style.opacity = String(Math.max(0.4, 1 + gesture.dx / (gesture.card.offsetWidth * 1.5)));
            }
        });
        const finish = (event) => {
            if (!gesture || event.pointerId !== gesture.id) return;
            const { card, dx, t, axis } = gesture;
            gesture = null;
            if (axis !== 'x') { reset(card); return; }
            const velocity = Math.abs(dx) / Math.max(1, performance.now() - t);
            const far = -dx > card.offsetWidth * DECISION_SWIPE_RATIO;
            if (event.type === 'pointerup' && (far || (velocity > 0.6 && -dx > 40))) {
                if (!reduced()) {
                    card.style.transform = `translateX(-${card.offsetWidth}px)`;
                    card.style.opacity = '0';
                }
                this.skip().finally(() => reset(card));
            } else {
                reset(card);
            }
        };
        this.scroll.addEventListener('pointerup', finish);
        this.scroll.addEventListener('pointercancel', finish);
    }

    // ---- links -------------------------------------------------------------

    // Fills a node with text in which http(s) URLs and /app/ paths are links.
    // Built from text nodes and anchors, never from HTML.
    linkifyInto(node, text) {
        node.textContent = '';
        const value = String(text || '');
        let last = 0;
        for (const match of value.matchAll(DECISION_LINK_PATTERN)) {
            let url = match[0];
            const trail = url.match(/[.,;:!?)\]}'"]+$/);
            if (trail) url = url.slice(0, -trail[0].length);
            if (!url) continue;
            const start = match.index;
            if (start > last) node.appendChild(document.createTextNode(value.slice(last, start)));
            node.appendChild(this.linkNode(url));
            last = start + url.length;
        }
        if (last < value.length) node.appendChild(document.createTextNode(value.slice(last)));
    }

    linkNode(url) {
        const link = document.createElement('a');
        link.className = 'decision-link';
        link.href = url;
        link.title = url;
        if (url.startsWith('/app/')) {
            link.textContent = url;
            link.addEventListener('click', (event) => {
                event.preventDefault();
                window.notifBadge?._navigateToLink(url);
            });
            return link;
        }
        link.target = '_blank';
        link.rel = 'noopener noreferrer';
        let label = url;
        try {
            const parsed = new URL(url);
            label = parsed.host + (parsed.pathname.length > 1 ? parsed.pathname : '');
            if (label.length > 48) label = `${label.slice(0, 47)}…`;
        } catch (err) {
            label = url;
        }
        link.textContent = label;
        return link;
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
        const url = window.SafeHTML?.webURL(card.link);
        if (url) window.open(url, '_blank', 'noopener');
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
            const waiting = this.counts.awaiting_context || 0;
            const later = Math.max(0, (this.counts.snoozed || 0) - waiting);
            const parts = [`${this.counts.queued} in queue`, `${this.counts.quick} quick`];
            if (waiting) parts.push(`${waiting} waiting for context`);
            if (later) parts.push(`${later} later`);
            counter.textContent = parts.join(' · ');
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
            const deck = this.decks.find(item => item.id === this.deck);
            if (this.deck !== 'all' && this.counts.queued > 0) text = `No cards left in "${deck?.label || this.deck}". Pick another deck above.`;
            else if (this.counts.snoozed > 0) text = `Nothing to decide now. ${this.counts.snoozed} card(s) come back later (${this.counts.awaiting_context || 0} waiting for context).`;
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
        if (this.history.length) {
            const prev = this.el('button', 'btn btn-icon dq-prev', '‹');
            prev.type = 'button';
            prev.dataset.decisionAction = 'prev';
            prev.title = 'Back to the previous card';
            prev.setAttribute('aria-label', 'Back to the previous card');
            meta.appendChild(prev);
        }
        meta.appendChild(this.el('span', 'decision-ref', card.ref));
        meta.appendChild(this.el('span', `decision-chip urgency-${card.urgency}`, DECISION_URGENCY_LABELS[card.urgency] || card.urgency));
        meta.appendChild(this.el('span', 'decision-chip', DECISION_EFFORT_LABELS[card.effort] || card.effort));
        if (card.due_at) {
            const due = new Date(card.due_at);
            const label = `${card.overdue ? 'Overdue · ' : 'Due '}${due.toLocaleString([], { dateStyle: 'short', timeStyle: 'short' })}`;
            meta.appendChild(this.el('span', `decision-chip${card.overdue ? ' overdue' : ''}`, label));
        }
        if (card.skip_count) meta.appendChild(this.el('span', 'decision-chip dq-skip-chip', `skipped ${card.skip_count}×`));
        if (card.owner?.agent) meta.appendChild(this.el('span', 'decision-owner', card.owner.agent));
        if (card.front) meta.appendChild(this.el('span', 'decision-front', card.front));
        const star = this.el('button', 'btn btn-icon dq-star');
        star.type = 'button';
        star.dataset.decisionAction = 'star';
        this.applyStar(star, card.important);
        meta.appendChild(star);
        node.appendChild(meta);

        node.appendChild(this.renderContextStatus(card, []) || this.el('div', 'dq-context-status hidden'));
        if ((card.skip_count || 0) >= 3) {
            node.appendChild(this.el('p', 'decision-note dq-skip-hint', `You skipped this card ${card.skip_count} times: put it off, ask for more context, or answer it.`));
        }

        const { title, context } = this.splitQuestion(card);
        node.appendChild(this.el('h3', 'decision-question', title));
        if (context) {
            const contextNode = this.el('p', 'decision-context');
            this.linkifyInto(contextNode, context);
            node.appendChild(contextNode);
        }
        if (card.blocks) node.appendChild(this.el('p', 'decision-note', `Blocked: ${card.blocks}`));
        if (card.authorizes) node.appendChild(this.el('p', 'decision-note', `Authorizes only: ${card.authorizes}`));

        const read = this.renderReadButton(card);
        if (read) node.appendChild(read);

        const group = this.el('div', 'dq-choices');
        group.setAttribute('role', 'radiogroup');
        group.setAttribute('aria-label', 'Your answer');
        group.appendChild(this.el('div', 'dq-choices-title', 'Your answer'));
        (card.options || []).forEach((option, index) => {
            group.appendChild(this.renderChoice(option.id, `${index + 1}. ${option.label}`, option.consequence, option.id === card.recommended));
        });
        // Every card takes the person's own words unless its owner declared a
        // strict choice (allow_custom_answer false).
        if (this.allowsText(card)) {
            group.appendChild(this.renderChoice(DECISION_TEXT_CHOICE, this.hasOptions(card) ? 'Write my own answer' : 'Write your answer',
                'Decides and closes the card', false, 'dq-choice-text'));
        }
        if (card.context_requestable) {
            const ask = this.renderChoice(DECISION_CONTEXT_CHOICE, 'Ask for more context',
                `Does not decide. Goes to ${this.ownerName(card)}, and the card comes back updated.`, false, 'dq-choice-context');
            ask.hidden = !this.canRequestContext(card);
            group.appendChild(ask);
        }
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

        if (card.context_requestable) {
            const contextPanel = this.el('div', 'dq-context-panel');
            contextPanel.hidden = this.choice !== DECISION_CONTEXT_CHOICE;
            const contextRow = this.el('div', 'decision-input-row');
            const contextField = this.el('textarea', 'decision-context-text');
            contextField.rows = 3;
            contextField.placeholder = 'What is missing? A question, a link, some information';
            contextField.setAttribute('aria-label', 'What is missing');
            contextField.value = this.contextDraft;
            contextRow.appendChild(contextField);
            const contextMic = this.el('button', 'btn btn-icon decision-mic');
            contextMic.dataset.decisionAction = 'dictate-context';
            contextMic.title = 'Dictate what is missing';
            contextMic.setAttribute('aria-label', 'Dictate what is missing');
            contextMic.innerHTML = DECISION_MIC_ICON;
            contextRow.appendChild(contextMic);
            contextPanel.appendChild(contextRow);
            node.appendChild(contextPanel);
        }
        return node;
    }

    renderReadButton(card) {
        if (!card.link && !card.artifact_id) return null;
        const label = card.read_minutes ? `Read the document (${card.read_minutes} min)`
            : (card.kind === 'read' ? 'Read the document' : (!card.link ? 'Open the artifact' : 'Open the link'));
        const read = this.el('button', 'btn btn-secondary decision-read', label);
        read.dataset.decisionAction = 'read';
        read.title = card.link ? `Open ${card.link}` : 'Open the document this card asks about';
        return read;
    }

    // Where the card stands with the person's context request: waiting for
    // it (opened from the waiting deck), or back with it.
    renderContextStatus(card, changed) {
        const request = card.context_request;
        if (!request) return null;
        const box = this.el('div', 'dq-context-status');
        const owner = this.ownerName(card);
        const time = (value) => value ? new Date(value).toLocaleString([], { dateStyle: 'short', timeStyle: 'short' }) : '';
        if (card.awaiting_context) {
            box.classList.add('waiting');
            let state = request.received_at ? `${owner} got your request` : (request.delivery === 'failed' ? `the request did not reach ${owner}` : `waiting for ${owner} to confirm`);
            if (request.delivery === 'event_only' && !request.received_at) state = `sent to ${owner}; not confirmed yet`;
            box.appendChild(this.el('div', 'dq-context-title', `Waiting for context · ${state}`));
            if (request.return_by) box.appendChild(this.el('div', 'dq-context-sub', `Comes back by ${time(request.return_by)} even without an answer.`));
        } else if (request.returned_at) {
            box.classList.add('returned');
            box.appendChild(this.el('div', 'dq-context-title', `↩ ${DECISION_RETURN_REASONS[request.return_reason] || 'came back'}${changed.length ? ' · just updated' : ''}`));
            if (request.reply) {
                const reply = this.el('p', 'dq-context-reply');
                reply.appendChild(this.el('strong', '', `${owner}: `));
                const text = this.el('span', '');
                this.linkifyInto(text, request.reply);
                reply.appendChild(text);
                box.appendChild(reply);
            }
        } else {
            return null;
        }
        const details = this.el('details', 'dq-context-request');
        details.appendChild(this.el('summary', '', `Your request${request.count > 1 ? ` (#${request.count})` : ''}`));
        details.appendChild(this.el('p', '', request.text));
        box.appendChild(details);
        return box;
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
            const skip = this.el('button', 'btn btn-secondary dq-skip', 'Skip ›');
            skip.dataset.decisionAction = 'skip';
            skip.title = 'Skip: put this card at the back of the deck and see the next one';
            const later = this.el('button', 'btn btn-secondary dq-later', '⋯');
            later.dataset.decisionAction = 'later';
            later.title = 'More: put this card off, or delete it';
            later.setAttribute('aria-label', 'More: put this card off, or delete it');
            later.setAttribute('aria-expanded', 'false');
            const send = this.el('button', 'btn btn-primary dq-review-btn', 'Review answer');
            send.dataset.decisionAction = 'review';
            send.title = 'Review what will be sent';
            row.append(skip, later, send);
            const menu = this.el('div', 'dq-later-menu');
            menu.hidden = true;
            DECISION_SNOOZES.forEach(([minutes, label]) => {
                const item = this.el('button', 'btn btn-secondary', label);
                item.dataset.decisionAction = 'snooze';
                item.dataset.minutes = String(minutes);
                item.title = `Put this card off: ${label}`;
                menu.appendChild(item);
            });
            // Discreet on purpose: last in the "more" menu, never a main button.
            const decline = this.el('button', 'btn btn-secondary dq-decline', 'Excluir card');
            decline.dataset.decisionAction = 'decline';
            decline.title = 'Excluir card: sai da fila sem resposta (card perdido ou sem sentido)';
            menu.appendChild(decline);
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
            else if (this.choice === DECISION_CONTEXT_CHOICE) message = 'Say what is missing to continue.';
            else message = this.hasOptions(this.card) ? 'Pick an option or write your own answer.' : 'Write your answer to continue.';
            const label = this.choice === DECISION_CONTEXT_CHOICE ? 'Review request' : 'Review answer';
            if (send.textContent !== label) send.textContent = label;
            send.title = this.choice === DECISION_CONTEXT_CHOICE ? 'Review the context request before sending it' : 'Review what will be sent';
            const skip = this.actionbar.querySelector('.dq-skip');
            if (skip) skip.disabled = this.busy;
        }
        send.disabled = !ready || this.busy;
        hint.textContent = message;
        hint.hidden = !message;
    }

    renderQueue() {
        const list = this.root.querySelector('.decision-queue-list');
        if (!list) return;
        list.textContent = '';
        if (this.listDeck) {
            const deck = this.decks.find(item => item.id === this.listDeck);
            list.appendChild(this.el('li', 'decision-queue-caption', `${deck?.label || this.listDeck}: ${this.queue.length} card(s)`));
        }
        if (!this.queue.length) {
            list.appendChild(this.el('li', 'decision-queue-empty', this.listDeck ? 'No cards here.' : 'The queue is empty.'));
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
            if (card.important) head.appendChild(this.el('span', 'decision-chip dq-chip-important', '★'));
            if (card.awaiting_context) head.appendChild(this.el('span', 'decision-chip dq-chip-waiting', 'waiting for context'));
            else if (card.status === 'snoozed') head.appendChild(this.el('span', 'decision-chip', 'later'));
            else if (card.status === 'on_desk') head.appendChild(this.el('span', 'decision-chip', 'on the desk'));
            if (card.skipped) head.appendChild(this.el('span', 'decision-chip', 'skipped'));
            if (card.context_request?.returned_at && !card.awaiting_context && card.status !== 'snoozed') head.appendChild(this.el('span', 'decision-chip dq-chip-returned', '↩ context'));
            button.appendChild(head);
            button.appendChild(this.el('span', 'decision-queue-question', card.question));
            item.appendChild(button);
            list.appendChild(item);
        });
    }
}

const DECISION_MIC_ICON = '<svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><rect x="9" y="2" width="6" height="12" rx="3"></rect><path d="M5 10v1a7 7 0 0 0 14 0v-1"></path><line x1="12" y1="18" x2="12" y2="22"></line></svg>';

window.decisionQueue = new DecisionQueue();
