/**
 * ArtifactViewer — overlay that shows an HTML artifact stored in OpenPoet.
 *
 * The artifact is HTML/JS written by an agent, so it is never inserted into
 * this page. It is loaded from /api/artifacts/:id/render into an iframe whose
 * sandbox allows scripts and nothing else: the frame runs in an opaque origin
 * (no cookies, no storage, no access to this page) and the response carries a
 * CSP that blocks all network access. This page only ever talks to the frame
 * through postMessage, and treats what comes back as untrusted.
 *
 * Annotations: the server appends a small bridge script to the artifact it
 * serves. The bridge reports where the user selected text or clicked an
 * element and draws the highlights of saved notes. The note itself is typed
 * here, in the OpenPoet page, and its text is never sent into the frame.
 *
 * Questions: a version may declare questions (the server reads them from the
 * artifact when it is published and this page fetches that list). A click on a
 * choice inside the frame only proposes an answer: it is checked against the
 * declared list, staged here, and saved when the user confirms in this page.
 * Comments and free-text answers are typed here and never enter the frame.
 *
 * Usage:
 *   window.artifactViewer.open(artifactId)             // current version
 *   window.artifactViewer.open(artifactId, {version})  // a specific version
 *   window.artifactViewer.open(artifactId, {throwOnError: true}) // reject when it cannot be loaded
 */
class ArtifactViewer {
    constructor() {
        this.overlay = document.getElementById('artifact-viewer-overlay');
        this.nameEl = document.getElementById('artifact-viewer-name');
        this.versionSelect = document.getElementById('artifact-viewer-version');
        this.frame = document.getElementById('artifact-viewer-frame');
        this.statusEl = document.getElementById('artifact-viewer-status');
        this.bannerEl = document.getElementById('artifact-viewer-banner');
        this.bannerTextEl = document.getElementById('artifact-viewer-banner-text');
        this.bannerBtn = document.getElementById('artifact-viewer-banner-open');
        this.framesNoticeEl = document.getElementById('artifact-viewer-frames');
        this.downloadBtn = document.getElementById('artifact-viewer-download');
        this.pdfBtn = document.getElementById('artifact-viewer-pdf');
        this.linkBarEl = document.getElementById('artifact-viewer-link');
        this.linkTextEl = document.getElementById('artifact-viewer-link-text');
        this.linkOpenBtn = document.getElementById('artifact-viewer-link-open');
        this.linkDismissBtn = document.getElementById('artifact-viewer-link-dismiss');
        this.reviewEl = document.getElementById('artifact-viewer-review');
        this.reviewStatusEl = document.getElementById('artifact-viewer-review-status');
        this.reviewActionsEl = document.getElementById('artifact-viewer-review-actions');
        this.fullscreenBtn = document.getElementById('artifact-viewer-fullscreen');
        this.closeBtn = document.getElementById('artifact-viewer-close');

        // Annotations
        this.annotateBtn = document.getElementById('artifact-viewer-annotate');
        this.panelToggleBtn = document.getElementById('artifact-viewer-panel-toggle');
        this.openCountEl = document.getElementById('artifact-viewer-open-count');
        this.panelEl = document.getElementById('artifact-viewer-panel');
        this.tabOpenBtn = document.getElementById('artifact-panel-tab-open');
        this.tabResolvedBtn = document.getElementById('artifact-panel-tab-resolved');
        this.countOpenEl = document.getElementById('artifact-panel-count-open');
        this.countResolvedEl = document.getElementById('artifact-panel-count-resolved');
        this.composerEl = document.getElementById('artifact-panel-composer');
        this.composerQuoteEl = document.getElementById('artifact-composer-quote');
        this.composerTextEl = document.getElementById('artifact-composer-text');
        this.composerSaveBtn = document.getElementById('artifact-composer-save');
        this.composerCancelBtn = document.getElementById('artifact-composer-cancel');
        this.hintEl = document.getElementById('artifact-panel-hint');
        this.listEl = document.getElementById('artifact-panel-list');
        this.sendBtn = document.getElementById('artifact-panel-send');
        this.sendStatusEl = document.getElementById('artifact-panel-send-status');

        // Questions and answers
        this.tabAnswersBtn = document.getElementById('artifact-panel-tab-answers');
        this.countAnswersEl = document.getElementById('artifact-panel-count-answers');
        this.answersEl = document.getElementById('artifact-panel-answers');
        this.confirmBtn = document.getElementById('artifact-panel-confirm');
        this.pendingBarEl = document.getElementById('artifact-viewer-pending');
        this.pendingTextEl = document.getElementById('artifact-viewer-pending-text');
        this.pendingReviewBtn = document.getElementById('artifact-viewer-pending-review');

        this._artifact = null;      // metadata from GET /api/artifacts/:id
        this._version = 0;          // version shown in the frame
        this._openToken = 0;        // guards against out-of-order async opens

        this._annotations = [];     // every annotation of the artifact, oldest first
        this._tab = 'open';         // which annotations the panel and the frame show
        this._annotate = false;     // annotate mode: clicks in the frame pick anchors
        this._bridgeReady = false;  // the frame's bridge announced itself
        this._bridgeMissing = false; // the frame loaded but no bridge announced itself
        this._bridgeTimer = null;
        this._orphaned = new Set(); // annotation ids the bridge could not place
        this._hidden = new Set();   // annotation ids placed in a part of the page that is not shown
        this._framesBlocked = 0;    // nested frames the render guard blocked in the shown version
        this._pendingAnchor = null; // anchor of the note being written
        this._activeAnnotation = 0;
        this._notice = null;        // {text, error, success} shown in the panel hint
        this._sending = false;      // a "Send to agent" request is on its way
        this._sendFailed = false;   // the last "Send to agent" did not reach the session

        this._questions = [];       // questions the shown version declares (from the server, never from the frame)
        this._pending = new Map();  // question id -> {options, text, comment}: chosen but not confirmed yet
        this._activeQuestion = '';
        this._editing = '';         // question being typed: it stays staged until the user leaves its field
        this._writing = null;       // answers being saved or withdrawn right now (question id -> staged answer)
        this._questionReads = 0;    // reads of a version's questions started so far
        this._reads = 0;            // reads of the annotations started so far
        this._readShown = 0;        // the read shown: one started before it is out of date
        this._drawnQuestions = '';  // artifact, version and questions the cards in the panel were built for
        this._intentWindow = { at: 0, count: 0 }; // rate limit for proposals coming from the frame

        this._pendingLink = null;   // a link clicked in the frame, shown until the user opens or dismisses it
        this._printFrame = null;    // the throwaway frame the shown version is printed from
        this._printTimer = null;

        // The page's viewport meta, and the value the app ships with (see _syncPageZoom).
        this._viewportMeta = document.querySelector('meta[name="viewport"]');
        this._lockedViewport = this._viewportMeta?.getAttribute('content') || '';

        if (!this.overlay) return;

        this.tabAnswersBtn?.addEventListener('click', () => this._setTab('answers'));
        this.confirmBtn?.addEventListener('click', () => this._confirmAnswers());
        this.pendingReviewBtn?.addEventListener('click', () => this._reviewAnswers());

        this.annotateBtn?.addEventListener('click', () => this._setAnnotate(!this._annotate));
        this.panelToggleBtn?.addEventListener('click', () => this._setPanelOpen(this.panelEl.classList.contains('hidden')));
        this.tabOpenBtn?.addEventListener('click', () => this._setTab('open'));
        this.tabResolvedBtn?.addEventListener('click', () => this._setTab('resolved'));
        this.composerSaveBtn?.addEventListener('click', () => this._saveAnnotation());
        this.composerCancelBtn?.addEventListener('click', () => this._cancelComposer());
        this.sendBtn?.addEventListener('click', () => this._sendToAgent());
        this.composerTextEl?.addEventListener('keydown', (e) => {
            if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) {
                e.preventDefault();
                this._saveAnnotation();
            }
        });
        window.addEventListener('message', (e) => this._onFrameMessage(e));

        this.closeBtn?.addEventListener('click', () => this.close());
        this.downloadBtn?.addEventListener('click', () => this._download());
        this.pdfBtn?.addEventListener('click', () => this._print());
        this.linkOpenBtn?.addEventListener('click', () => this._openPendingLink());
        this.linkDismissBtn?.addEventListener('click', () => this._dismissLink());
        this.fullscreenBtn?.addEventListener('click', () => this._toggleFullscreen());
        this.bannerBtn?.addEventListener('click', () => {
            this._showVersion(this._artifact?.current_version);
            this._notifyURLStateChanged({ replace: true });
        });
        this.versionSelect?.addEventListener('change', () => {
            this._showVersion(Number(this.versionSelect.value));
            this._notifyURLStateChanged({ replace: true });
        });
        this.overlay.addEventListener('click', (e) => {
            if (e.target === this.overlay) this.close();
        });
        this.overlay.addEventListener('focusin', () => this._syncPageZoom());
        // The element losing focus is still the active one while focusout runs.
        this.overlay.addEventListener('focusout', () => setTimeout(() => this._syncPageZoom(), 0));
        document.addEventListener('keydown', (e) => {
            if (e.key === 'Escape' && this.isOpen()) {
                e.stopPropagation();
                this._onEscape();
            }
        }, true);
    }

    isOpen() {
        return !!this.overlay && !this.overlay.classList.contains('hidden');
    }

    async open(artifactId, opts = {}) {
        if (!this.overlay || !artifactId) return;
        const token = ++this._openToken;
        this.overlay.classList.remove('hidden');
        this._syncPageZoom();
        this._setStatus('Loading artifact…');
        this.nameEl.textContent = 'Artifact';
        this._hideBanner();
        try {
            const artifact = await this._fetchArtifact(artifactId);
            if (token !== this._openToken) return;
            this._endTyping();
            this._artifact = artifact;
            this.nameEl.textContent = artifact.title || 'Artifact';
            this._renderVersions();
            this._renderReview();
            this._resetAnnotations();
            this._showVersion(opts.version || artifact.current_version);
            this._loadAnnotations();
            if (opts.updateURL !== false) this._notifyURLStateChanged({ replace: !!opts.replaceURL });
        } catch (e) {
            if (token !== this._openToken) return;
            console.error('ArtifactViewer: failed to open artifact', e);
            this._artifact = null;
            this._setStatus(/HTTP 404/.test(e?.message || '')
                ? 'This artifact does not exist in this OpenPoet instance. The link may be from another instance, or the artifact was removed.'
                : 'This artifact could not be loaded.');
            if (opts.throwOnError) throw e;
        }
    }

    close(options = {}) {
        if (!this.overlay) return;
        this._endTyping();
        this._openToken++;
        this.overlay.classList.add('hidden');
        this.overlay.classList.remove('is-fullscreen');
        this._syncPageZoom();
        // Unload the artifact so its scripts and timers stop.
        if (this.frame) this.frame.src = 'about:blank';
        this._removePrintFrame();
        this._dismissLink();
        this._artifact = null;
        this._version = 0;
        this._renderReview();
        this._hideBanner();
        this._resetAnnotations();
        if (options.updateURL !== false) this._notifyURLStateChanged();
    }

    // Same contract as DocViewer.dismiss, so URL restoration can treat both alike.
    dismiss(options = {}) {
        if (this.isOpen()) this.close(options);
    }

    getURLState() {
        if (!this.isOpen() || !this._artifact) return null;
        // The version is part of the address only when it is not the current
        // one, so a plain artifact link always opens the latest.
        const version = this._version && this._version !== this._artifact.current_version ? this._version : null;
        return { kind: 'artifact', id: this._artifact.id, projectId: this._artifact.project_id || null, version };
    }

    /** Called by the events WebSocket when any artifact gets a new version. */
    async handleArtifactUpdated(data) {
        if (!this.isOpen() || !this._artifact || !data || data.artifact_id !== this._artifact.id) return;
        if (!(data.version > this._artifact.current_version)) return;
        const wasOnLatest = this._version === this._artifact.current_version;
        try {
            const artifact = await this._fetchArtifact(this._artifact.id);
            if (!this._artifact || artifact.id !== this._artifact.id) return;
            this._artifact = artifact;
            this.nameEl.textContent = artifact.title || 'Artifact';
            this._renderVersions();
            this._renderReview();
            if (this.versionSelect) this.versionSelect.value = String(this._version);
            // Do not swap the page under the reader: offer the new version instead.
            this._updateBanner(wasOnLatest);
        } catch (e) {
            console.error('ArtifactViewer: failed to refresh artifact', e);
        }
    }

    async _fetchArtifact(artifactId) {
        const resp = await fetch(`/api/artifacts/${encodeURIComponent(artifactId)}`);
        if (!resp.ok) throw Object.assign(new Error(`artifact ${artifactId}: HTTP ${resp.status}`), { status: resp.status });
        return resp.json();
    }

    _renderVersions() {
        if (!this.versionSelect || !this._artifact) return;
        this.versionSelect.innerHTML = '';
        for (const version of this._artifact.versions || []) {
            const option = document.createElement('option');
            option.value = String(version.version);
            const when = version.created_at ? new Date(version.created_at).toLocaleString() : '';
            const note = version.change_note ? ` — ${version.change_note}` : '';
            option.textContent = `v${version.version}${when ? ' · ' + when : ''}${note}`;
            this.versionSelect.appendChild(option);
        }
    }

    _showVersion(version) {
        if (!this._artifact || !this.frame) return;
        this._endTyping();
        const known = (this._artifact.versions || []).some(v => v.version === version);
        if (!known) version = this._artifact.current_version;
        this._version = version;
        if (this.versionSelect) this.versionSelect.value = String(version);
        if (this.downloadBtn) this.downloadBtn.title = this._format() === 'markdown' ? 'Download markdown' : 'Download HTML';
        this._dismissLink();
        this._setStatus('Loading artifact…');
        // A new document loads: its bridge has to announce itself again.
        this._bridgeReady = false;
        this._bridgeMissing = false;
        this._orphaned = new Set();
        this._hidden = new Set();
        this._setFramesBlocked(0);
        this._cancelComposer();
        clearTimeout(this._bridgeTimer);
        // Questions belong to a version: forget the previous one's.
        this._questions = [];
        this._pending = new Map();
        this._activeQuestion = '';
        if (this._tab === 'answers') this._tab = 'open';
        this._loadQuestions();
        this.frame.onload = () => {
            // about:blank also fires load (on close); only act for a real page.
            if (this.frame.getAttribute('src') === 'about:blank') return;
            this._setStatus('');
            // The bridge announces itself as the document finishes parsing. If
            // it has not by now, the artifact's markup swallowed it.
            clearTimeout(this._bridgeTimer);
            this._bridgeTimer = setTimeout(() => {
                const missing = !this._bridgeReady;
                if (missing === this._bridgeMissing) return;
                this._bridgeMissing = missing;
                this._renderPanel();
            }, 1500);
        };
        this.frame.src = `/api/artifacts/${encodeURIComponent(this._artifact.id)}/render?v=${version}`;
        this._updateBanner(false);
        this._renderPanel();
    }

    _updateBanner(newVersionArrived) {
        if (!this._artifact) return this._hideBanner();
        const latest = this._artifact.current_version;
        if (this._version === latest) return this._hideBanner();
        if (!this.bannerEl) return;
        this.bannerTextEl.textContent = newVersionArrived
            ? `Version ${latest} was just published. You are viewing version ${this._version}.`
            : `You are viewing version ${this._version}. The latest is version ${latest}.`;
        this.bannerBtn.textContent = `Open version ${latest}`;
        this.bannerEl.classList.remove('hidden');
    }

    // The render guard blocks nested frames (iframe, srcdoc, object, embed):
    // whatever the version put in them is missing from the page and cannot be
    // annotated. Say so, instead of leaving an unexplained gap.
    _setFramesBlocked(count) {
        this._framesBlocked = count;
        if (!this.framesNoticeEl) return;
        this.framesNoticeEl.textContent = count > 0
            ? `This version puts content in nested frames, which OpenPoet blocks (${count} blocked): that content is not shown and cannot be annotated. Ask the agent to republish it as one document.`
            : '';
        this.framesNoticeEl.classList.toggle('hidden', count === 0);
    }

    _hideBanner() {
        this.bannerEl?.classList.add('hidden');
    }

    _setStatus(message) {
        if (!this.statusEl) return;
        this.statusEl.textContent = message || '';
        this.statusEl.classList.toggle('hidden', !message);
    }

    _toggleFullscreen() {
        this.overlay.classList.toggle('is-fullscreen');
    }

    // The app locks page zoom in its viewport meta (maximum-scale=1,
    // user-scalable=no). The artifact's frame is part of this page and a frame
    // cannot be zoomed apart from the page that holds it, so the same lock
    // keeps a phone from pinch-zooming an artifact to read an image or a chart.
    //
    // The lock is lifted while the viewer is open and comes back when it closes,
    // which also returns the page to its normal scale. It comes back too while
    // the user types in one of the viewer's own fields: a zoomed page is hard to
    // use under the keyboard, and iOS zooms by itself into a small text field
    // wherever zoom is allowed.
    _syncPageZoom() {
        const meta = this._viewportMeta;
        if (!meta || !this._lockedViewport) return;
        const focused = document.activeElement;
        const typing = !!focused && this.overlay.contains(focused) &&
            focused.matches('textarea, select, input:not([type="radio"]):not([type="checkbox"])');
        const content = this.isOpen() && !typing
            ? ArtifactViewer.zoomableViewport(this._lockedViewport)
            : this._lockedViewport;
        if (meta.getAttribute('content') === content) return;
        meta.setAttribute('content', content);
        // Chromium takes new zoom limits at the next layout of the page, not when
        // the attribute changes. Nothing else here is sure to cause one (focus
        // moving does not), so make one: both writes land before the next paint.
        const body = document.body;
        body.style.paddingBottom = '1px';
        void body.offsetHeight;
        body.style.paddingBottom = '';
    }

    // The viewport value with the zoom lock taken out; everything else is kept.
    static zoomableViewport(content) {
        const kept = String(content || '').split(',').map(part => part.trim())
            .filter(part => part && !/^(maximum-scale|user-scalable)\s*=/i.test(part));
        return [...kept, 'maximum-scale=5.0', 'user-scalable=yes'].join(', ');
    }

    // An artifact that waits for the user's decision (a proposal of the chat
    // assistant, the verification document of a task) says so under the page,
    // with the buttons that decide it. A proposal is decided here; a
    // verification document is decided by approving or rejecting its task.
    _renderReview() {
        if (!this.reviewEl) return;
        const review = this._artifact?.review;
        this.reviewActionsEl.innerHTML = '';
        if (!review) {
            this.reviewEl.classList.add('hidden');
            return;
        }
        const subject = {
            memory: 'Memory document change', task: 'Task proposal', skill: 'Skill proposal',
            tool: 'Tool run', verification: 'Task verification',
        }[review.kind] || 'Proposal';
        const state = { approved: 'approved', rejected: 'rejected' }[review.status]
            || (review.kind === 'verification' ? 'approve or reject the task to decide it' : 'waiting for your decision');
        this.reviewStatusEl.textContent = `${subject} · ${state}`;
        this.reviewEl.dataset.status = review.status || 'pending';
        const actions = review.kind === 'verification' ? [] : (window.ProposalActions?.build({
            id: this._artifact.id, kind: review.kind, title: this._artifact.title, status: review.status,
            close: () => this.close(),
        }) || []);
        for (const action of actions) {
            const button = document.createElement('button');
            button.className = action.class || 'btn btn-secondary';
            button.textContent = action.label;
            button.addEventListener('click', action.onClick);
            this.reviewActionsEl.appendChild(button);
        }
        this.reviewEl.classList.remove('hidden');
    }

    // The format of the version shown: "html" (a page) or "markdown" (source the
    // server renders into a page).
    _format() {
        const shown = (this._artifact?.versions || []).find(v => v.version === this._version);
        return shown?.format === 'markdown' ? 'markdown' : 'html';
    }

    // Prints the version shown, which is how it is saved as a PDF. The frame the
    // artifact is read in cannot open the print dialog (its sandbox has no
    // modals), and this page cannot print a frame of another origin. So the
    // version is loaded once more, to be printed, in a frame that may open
    // dialogs and is removed when the print dialog closes.
    _print() {
        if (!this._artifact || !this._version) return;
        this._removePrintFrame();
        const frame = document.createElement('iframe');
        frame.className = 'artifact-viewer-print-frame';
        frame.setAttribute('sandbox', 'allow-scripts allow-modals');
        frame.setAttribute('referrerpolicy', 'no-referrer');
        frame.setAttribute('aria-hidden', 'true');
        frame.setAttribute('title', 'Artifact being printed');
        frame.tabIndex = -1;
        frame.src = `/api/artifacts/${encodeURIComponent(this._artifact.id)}/render?v=${this._version}&print=1`;
        this._printFrame = frame;
        // The print step says when the dialog closed. A frame that never does
        // (its markup swallowed the step) does not stay around.
        this._printTimer = setTimeout(() => this._removePrintFrame(), 10 * 60 * 1000);
        document.body.appendChild(frame);
    }

    _removePrintFrame() {
        clearTimeout(this._printTimer);
        this._printTimer = null;
        this._printFrame?.remove();
        this._printFrame = null;
    }

    // A link clicked inside the artifact. The message comes from the frame, so
    // the artifact's own script can send it too: nothing is opened here. The
    // address is shown, in full, and the user decides.
    _onLinkIntent(data) {
        const link = ArtifactViewer.classifyLink(data.href, location.origin);
        if (!link || !this.linkBarEl) return;
        this._pendingLink = link;
        this.linkTextEl.textContent = link.label;
        this.linkTextEl.title = link.label;
        this.linkOpenBtn.textContent = link.inApp ? 'Open' : 'Open in new tab';
        this.linkBarEl.classList.remove('hidden');
    }

    _dismissLink() {
        this._pendingLink = null;
        this.linkBarEl?.classList.add('hidden');
    }

    _openPendingLink() {
        const link = this._pendingLink;
        this._dismissLink();
        if (!link) return;
        if (!link.inApp) {
            window.open(link.url, '_blank', 'noopener,noreferrer');
            return;
        }
        const route = window.app?.constructor?.routeFromAppPath?.(link.path, link.search);
        const artifact = route?.doc?.startsWith('artifact:') ? route.doc.slice('artifact:'.length) : '';
        if (artifact) {
            this.open(artifact, { version: Number(route.v) || undefined });
            return;
        }
        // Anything else in the app is opened the way a link path is: by loading it.
        location.assign(link.path + link.search);
    }

    // What a link clicked in an artifact points at: something in this OpenPoet
    // (an /app/... link path) or an address outside it. Anything else (a
    // relative path, which has nothing to be relative to, or another scheme) is
    // not a link the viewer opens. origin is this page's origin.
    static classifyLink(href, origin) {
        if (typeof href !== 'string') return null;
        href = href.trim();
        if (!href || href.length > 2000 || !/^(\/|[a-z][a-z0-9+.-]*:)/i.test(href)) return null;
        let url;
        try { url = new URL(href, origin + '/'); } catch { return null; }
        if (url.origin === origin) {
            if (!url.pathname.startsWith('/app/')) return null;
            return { inApp: true, path: url.pathname, search: url.search, label: url.pathname + url.search };
        }
        if (!['http:', 'https:', 'mailto:'].includes(url.protocol)) return null;
        return { inApp: false, url: url.href, label: url.href };
    }

    async _download() {
        if (!this._artifact || !this._version) return;
        try {
            const resp = await fetch(`/api/artifacts/${encodeURIComponent(this._artifact.id)}/versions/${this._version}`);
            if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
            const version = await resp.json();
            // Not text/html: this blob URL belongs to the OpenPoet origin, and a
            // browser that opens it instead of saving it (some in-app WebViews
            // ignore the download attribute) must not run the artifact there.
            const blob = new Blob([version.content || ''], { type: 'application/octet-stream' });
            const url = URL.createObjectURL(blob);
            const a = document.createElement('a');
            a.href = url;
            const extension = version.format === 'markdown' ? 'md' : 'html';
            a.download = `${this._fileStem()}-v${this._version}.${extension}`;
            document.body.appendChild(a);
            a.click();
            document.body.removeChild(a);
            setTimeout(() => URL.revokeObjectURL(url), 1000);
        } catch (e) {
            console.error('ArtifactViewer: download failed', e);
            window.app?.showToast?.('Error', 'Failed to download the artifact', 'error');
        }
    }

    _fileStem() {
        return (this._artifact?.title || 'artifact')
            .replace(/[^a-zA-Z0-9\s-]/g, '')
            .trim()
            .replace(/\s+/g, '-')
            .toLowerCase()
            .substring(0, 60) || 'artifact';
    }

    _notifyURLStateChanged(options = {}) {
        window.app?._onDocumentURLStateChanged?.(options);
    }

    // ---- Annotations ----

    /** Called by the events WebSocket when annotations of any artifact change. */
    handleAnnotationsChanged(data) {
        if (!this.isOpen() || !this._artifact || !data || data.artifact_id !== this._artifact.id) return;
        this._loadAnnotations();
    }

    _resetAnnotations() {
        this._annotations = [];
        this._readShown = this._reads; // the reads under way were for what was shown
        this._tab = 'open';
        this._bridgeReady = false;
        this._bridgeMissing = false;
        this._orphaned = new Set();
        this._hidden = new Set();
        this._setFramesBlocked(0);
        this._pendingAnchor = null;
        this._activeAnnotation = 0;
        this._notice = null;
        this._sending = false;
        this._sendFailed = false;
        this._questions = [];
        this._pending = new Map();
        this._activeQuestion = '';
        clearTimeout(this._bridgeTimer);
        this._setAnnotate(false);
        this._setPanelOpen(false);
        this.composerEl?.classList.add('hidden');
        this._renderPanel();
    }

    async _api(method, path, body) {
        const resp = await fetch(path, {
            method,
            headers: body ? { 'Content-Type': 'application/json' } : undefined,
            body: body ? JSON.stringify(body) : undefined,
        });
        let data = null;
        try { data = await resp.json(); } catch {}
        if (!resp.ok) {
            const error = new Error(data?.error || `HTTP ${resp.status}`);
            error.status = resp.status;
            throw error;
        }
        return data;
    }

    _annotationsPath(suffix = '') {
        return `/api/artifacts/${encodeURIComponent(this._artifact.id)}/annotations${suffix}`;
    }

    async _loadAnnotations() {
        if (!this._artifact) return;
        const artifactId = this._artifact.id;
        const read = ++this._reads;
        try {
            const annotations = await this._api('GET', this._annotationsPath());
            if (!this._artifact || this._artifact.id !== artifactId) return;
            if (read <= this._readShown) return;
            if (!Array.isArray(annotations)) throw new Error('unexpected response');
            this._annotations = annotations;
            this._readShown = read;
        } catch (e) {
            console.error('ArtifactViewer: failed to load annotations', e);
            return;
        }
        this._dropRedundantPending();
        this._savePending();
        this._renderPanel();
        this._pushToFrame();
    }

    _setAnnotate(enabled) {
        this._annotate = !!enabled;
        this.annotateBtn?.setAttribute('aria-pressed', String(this._annotate));
        if (this._annotate) {
            this._setPanelOpen(true);
        } else {
            this._cancelComposer();
        }
        this._renderPanel();
        this._pushToFrame();
    }

    _setPanelOpen(open) {
        if (!this.panelEl) return;
        this.panelEl.classList.toggle('hidden', !open);
        this.panelToggleBtn?.setAttribute('aria-pressed', String(open));
        this._renderPendingChrome(); // the "to confirm" bar gives way to the open panel
    }

    _setTab(tab) {
        this._tab = tab === 'resolved' || tab === 'answers' ? tab : 'open';
        this._notice = null;
        this._renderPanel();
        this._pushToFrame();
    }

    // The Answers tab keeps the open notes highlighted in the artifact.
    _visibleAnnotations() {
        return this._annotations.filter(a => (a.status === 'resolved') === (this._tab === 'resolved'));
    }

    _isAnswer(annotation) {
        return annotation.kind === 'answer';
    }

    // Annotations are numbered in creation order; the number is the same in the
    // panel and on the highlight inside the frame.
    _annotationNumber(annotation) {
        return this._annotations.findIndex(a => a.id === annotation.id) + 1;
    }

    _postToFrame(type, payload = {}) {
        const target = this.frame?.contentWindow;
        if (!target || !this._bridgeReady) return;
        // The frame has an opaque origin, so no target origin can be named.
        // Only anchors, ids and statuses are sent — never the text of a note.
        target.postMessage({ source: 'openpoet-artifact-host', type, ...payload }, '*');
    }

    _pushToFrame() {
        this._postToFrame('set-mode', { annotate: this._annotate });
        this._postToFrame('show-annotations', {
            // An answer has no place in the page to highlight.
            annotations: this._visibleAnnotations().filter(a => !this._isAnswer(a)).map(a => ({
                id: a.id, n: this._annotationNumber(a), status: a.status, anchor: a.anchor,
            })),
        });
        this._pushAnswersToFrame();
    }

    // Tells the frame which options are chosen, so the artifact can show them.
    // Only question and option ids go in: they are the artifact's own. What the
    // user typed (a comment, a free-text answer) stays in this page.
    _pushAnswersToFrame() {
        const answers = [];
        for (const question of this._questions) {
            const state = this._answerState(question);
            if (state.kind === 'none') continue;
            answers.push({ question: question.id, options: state.options.slice(), state: state.kind === 'pending' ? 'pending' : 'saved' });
        }
        this._postToFrame('answers', { answers });
    }

    // Messages from the frame come from agent-generated content (the bridge
    // shares the frame with the artifact's own scripts), so every field is
    // checked and nothing here is trusted to be what the bridge would send.
    _onFrameMessage(event) {
        // The frame a version is printed from says when its print dialog closed.
        if (this._printFrame && event.source === this._printFrame.contentWindow) {
            if (event.data?.source === 'openpoet-artifact-print') this._removePrintFrame();
            return;
        }
        if (!this.isOpen() || !this.frame || event.source !== this.frame.contentWindow) return;
        const data = event.data;
        if (!data || typeof data !== 'object' || data.source !== 'openpoet-artifact-bridge') return;
        switch (data.type) {
            case 'ready':
                this._bridgeReady = true;
                this._bridgeMissing = false;
                clearTimeout(this._bridgeTimer);
                this._renderPanel();
                this._pushToFrame();
                break;
            case 'selection': {
                // Once the user has typed something, the note stays attached to
                // the text they were looking at: a later "selection" (which the
                // artifact's own script can forge) must not re-point it.
                if (this._noteInProgress()) break;
                const anchor = ArtifactViewer.sanitizeAnchor(data.anchor);
                if (anchor && this._annotate) this._openComposer(anchor);
                break;
            }
            case 'annotation-click':
                if (Number.isInteger(data.id)) this._activateAnnotation(data.id, { fromFrame: true });
                break;
            case 'anchors':
                if (Array.isArray(data.orphaned)) {
                    this._orphaned = new Set(data.orphaned.filter(Number.isInteger).slice(0, 500));
                    this._hidden = new Set((Array.isArray(data.hidden) ? data.hidden : []).filter(Number.isInteger).slice(0, 500));
                    this._renderPanel();
                }
                break;
            case 'answer-intent':
                this._onAnswerIntent(data);
                break;
            case 'link':
                this._onLinkIntent(data);
                break;
            case 'frames-blocked':
                // Only a count: the notice text is the page's own.
                if (Number.isInteger(data.count) && data.count > 0) this._setFramesBlocked(Math.min(data.count, 9999));
                break;
            case 'key':
                // Escape pressed inside the frame. It may cancel an empty
                // composer or close the viewer, but never throws away text the
                // user typed: the frame cannot be trusted with that.
                if (data.key === 'Escape' && !this._noteInProgress()) this._onEscape();
                break;
        }
    }

    _noteInProgress() {
        return !!this.composerEl && !this.composerEl.classList.contains('hidden') &&
            (this.composerTextEl?.value || '').trim() !== '';
    }

    _onEscape() {
        if (this.composerEl && !this.composerEl.classList.contains('hidden')) {
            this._cancelComposer();
        } else if (this._annotate) {
            this._setAnnotate(false);
        } else {
            this.close();
        }
    }

    _openComposer(anchor) {
        this._pendingAnchor = anchor;
        this._notice = null;
        this._setPanelOpen(true);
        this.composerQuoteEl.textContent = anchor.type === 'text'
            ? anchor.exact
            : (anchor.label ? `<${anchor.tag || 'element'}> ${anchor.label}` : `<${anchor.tag || 'element'}>`);
        this.composerEl.classList.remove('hidden');
        this._renderPanel();
        this.composerTextEl.focus();
    }

    _cancelComposer() {
        if (!this.composerEl) return;
        this._pendingAnchor = null;
        this.composerEl.classList.add('hidden');
        if (this.composerTextEl) this.composerTextEl.value = '';
        this._postToFrame('clear-selection');
    }

    async _saveAnnotation() {
        const body = (this.composerTextEl?.value || '').trim();
        if (!this._artifact || !this._pendingAnchor) return;
        if (!body) {
            this.composerTextEl?.focus();
            return;
        }
        this.composerSaveBtn.disabled = true;
        try {
            await this._api('POST', this._annotationsPath(), {
                version: this._version, anchor: this._pendingAnchor, body,
            });
            this._cancelComposer();
            // Not if the user went on to write an answer: it would hide the field.
            // And at once: an answer may be started while the notes are read.
            if (!this.answersEl?.contains(document.activeElement)) this._setTab('open');
            await this._loadAnnotations();
        } catch (e) {
            console.error('ArtifactViewer: failed to save annotation', e);
            this._notice = { text: `The note could not be saved: ${e.message}`, error: true };
            this._renderPanel();
        } finally {
            this.composerSaveBtn.disabled = false;
        }
    }

    async _changeAnnotation(annotation, action) {
        try {
            await this._api('POST', this._annotationsPath(`/${annotation.id}/${action}`), {});
            await this._loadAnnotations();
        } catch (e) {
            console.error(`ArtifactViewer: failed to ${action} annotation`, e);
            this._notice = { text: `The annotation could not be updated: ${e.message}`, error: true };
            this._renderPanel();
        }
    }

    _activateAnnotation(id, { fromFrame = false } = {}) {
        const annotation = this._annotations.find(a => a.id === id);
        if (!annotation) return;
        this._activeAnnotation = id;
        const tab = annotation.status === 'resolved' ? 'resolved' : 'open';
        if (tab !== this._tab) {
            this._tab = tab;
            this._pushToFrame();
        }
        this._setPanelOpen(true);
        this._renderPanel();
        this.listEl?.querySelector(`[data-annotation-id="${id}"]`)?.scrollIntoView({ block: 'nearest' });
        if (fromFrame) return;
        if (this._isAnswer(annotation)) {
            this._postToFrame('focus-question', { question: annotation.question_id });
        } else {
            this._postToFrame('focus', { id });
        }
    }

    // Tells the session that published the artifact that there are notes to
    // address. The server types the line into the session and, only when that
    // worked, records on each open annotation that it was sent, when and to
    // which session: what the panel shows as sent is read back from there, so
    // it is still shown after a reload.
    async _sendToAgent() {
        const artifact = this._artifact;
        if (!artifact?.session_id || this._sending) return;
        // Answers that were chosen but not confirmed are not saved: the agent
        // would not see them. Confirm first.
        if (this._pending.size > 0) {
            this._reviewAnswers();
            this._notice = { text: `Confirm your ${this._pending.size} pending answer${this._pending.size === 1 ? '' : 's'} first: only confirmed answers reach the agent.`, error: true };
            this._renderPanel();
            return;
        }
        if (!this._annotations.some(a => a.status !== 'resolved')) return;
        const session = ArtifactViewer.shortSessionId(artifact.session_id);
        this._sending = true;
        this._sendFailed = false;
        this._notice = null;
        this._renderPanel();
        let notice;
        try {
            const result = await this._api('POST', `/api/artifacts/${encodeURIComponent(artifact.id)}/send-to-agent`, {});
            const sent = Number(result?.sent) || 0;
            const when = ArtifactViewer.formatSentTime(result?.sent_at);
            // The server says which session it told.
            const target = ArtifactViewer.shortSessionId(result?.session_id) || session;
            notice = {
                text: `Sent to the session that published this artifact (session ${target}): ${sent} annotation${sent === 1 ? '' : 's'}${when ? ` at ${when}` : ''}.`,
                error: false, success: true,
            };
        } catch (e) {
            console.error('ArtifactViewer: send to agent failed', e);
            this._sendFailed = true;
            notice = {
                text: `Not sent to session ${session}: ${ArtifactViewer.sendFailureReason(e)} ` +
                    'The annotations stay open: an agent sees them when it reads this artifact.',
                error: true,
            };
        }
        // The viewer may have moved to another artifact while the request ran.
        if (!this._artifact || this._artifact.id !== artifact.id) return;
        this._sending = false;
        this._notice = notice;
        await this._loadAnnotations();
        this._renderPanel();
    }

    // Whether an annotation was announced to the agent by "Send to agent".
    _isSent(annotation) {
        return !!annotation.sent_at;
    }

    // The Send button and the line next to it: how many open annotations the
    // agent has not been told about, and when the others were sent.
    _renderSendChrome() {
        const open = this._annotations.filter(a => a.status !== 'resolved');
        const unsent = open.filter(a => !this._isSent(a)).length;
        const sent = open.length - unsent;
        const hasSession = !!this._artifact?.session_id;

        this.sendBtn.disabled = open.length === 0 || !hasSession || this._sending;
        if (this._sending) {
            this.sendBtn.textContent = 'Sending…';
        } else if (hasSession && open.length > 0 && unsent === 0) {
            this.sendBtn.textContent = 'Send again';
        } else if (sent > 0 && unsent > 0) {
            this.sendBtn.textContent = `Send to agent (${unsent} new)`;
        } else {
            this.sendBtn.textContent = 'Send to agent';
        }
        this.sendBtn.title = !hasSession
            ? 'This artifact was not published by a session'
            : (open.length > 0 && unsent === 0
                ? 'Every open annotation was already sent. Tell the session again about the open annotations'
                : 'Tell the session that published this artifact to address the open annotations');

        if (!this.sendStatusEl) return;
        let text = '';
        let state = '';
        if (hasSession && open.length > 0) {
            const lastSent = open.filter(a => this._isSent(a)).map(a => a.sent_at).sort().pop();
            const when = ArtifactViewer.formatSentTime(lastSent);
            if (this._sending) {
                text = 'Sending to the agent…';
            } else if (this._sendFailed) {
                text = unsent > 0 ? `Send failed · ${unsent} not sent` : 'Send failed';
                state = 'is-error';
            } else if (unsent === 0) {
                text = `All ${open.length} sent to agent${when ? ` · ${when}` : ''}`;
                state = 'is-sent';
            } else if (sent === 0) {
                text = `${unsent} not sent to agent`;
                state = 'is-unsent';
            } else {
                text = `${unsent} not sent · ${sent} sent${when ? ` ${when}` : ''}`;
                state = 'is-unsent';
            }
        }
        this.sendStatusEl.textContent = text;
        this.sendStatusEl.className = 'artifact-panel-send-status' + (state ? ' ' + state : '') + (text ? '' : ' hidden');
    }

    _renderPanel() {
        if (!this.listEl) return;
        const openCount = this._annotations.filter(a => a.status !== 'resolved').length;
        const resolvedCount = this._annotations.length - openCount;
        this.countOpenEl.textContent = String(openCount);
        this.countResolvedEl.textContent = String(resolvedCount);
        this.openCountEl.textContent = String(openCount);
        this.openCountEl.classList.toggle('hidden', openCount === 0);
        const hasQuestions = this._questions.length > 0;
        if (!hasQuestions && this._tab === 'answers') this._tab = 'open';
        for (const [btn, tab] of [[this.tabOpenBtn, 'open'], [this.tabResolvedBtn, 'resolved'], [this.tabAnswersBtn, 'answers']]) {
            if (!btn) continue;
            btn.classList.toggle('active', this._tab === tab);
            btn.setAttribute('aria-selected', String(this._tab === tab));
        }
        const onAnswers = this._tab === 'answers';
        this.tabAnswersBtn?.classList.toggle('hidden', !hasQuestions);
        if (this.countAnswersEl) {
            const answered = this._questions.filter(q => this._answerState(q).kind !== 'none').length;
            this.countAnswersEl.textContent = `${answered}/${this._questions.length}`;
        }
        this.listEl.classList.toggle('hidden', onAnswers);
        this.answersEl?.classList.toggle('hidden', !onAnswers);
        this._renderPendingChrome();

        // One line of guidance or status above the list.
        let hint = '';
        let hintError = false;
        if (this._notice) {
            hint = this._notice.text;
            hintError = this._notice.error;
        } else if (this._artifact && this._bridgeMissing) {
            hint = 'Annotations cannot be placed on this version: its markup kept the annotation layer from loading.';
            hintError = true;
        } else if (onAnswers && this._pending.size > 0) {
            hint = 'Answers marked "to confirm" are not saved yet. They reach the agent only after you confirm them here.';
        } else if (onAnswers) {
            hint = 'Choose here or tap an option in the artifact. Comments and free-text answers are typed here.';
        } else if (this._annotate && !this._pendingAnchor) {
            hint = 'Select text or click an element in the artifact to add a note.';
        }
        this.hintEl.textContent = hint;
        this.hintEl.classList.toggle('hidden', !hint);
        this.hintEl.classList.toggle('is-error', hintError);
        this.hintEl.classList.toggle('is-success', !!this._notice?.success && !hintError);

        this._renderSendChrome();

        if (onAnswers) {
            this._renderAnswers();
            return;
        }
        this.listEl.innerHTML = '';
        const visible = this._visibleAnnotations();
        if (visible.length === 0) {
            const empty = document.createElement('div');
            empty.className = 'artifact-panel-empty';
            empty.textContent = this._tab === 'resolved'
                ? 'No resolved annotations.'
                : 'No open annotations. Turn on Annotate, then select text or click an element.';
            this.listEl.appendChild(empty);
            return;
        }
        for (const annotation of visible) {
            this.listEl.appendChild(this._renderAnnotation(annotation));
        }
    }

    // Built with DOM nodes and textContent only: quotes come from the artifact
    // and resolution notes from an agent.
    _renderAnnotation(annotation) {
        const resolved = annotation.status === 'resolved';
        const sent = this._isSent(annotation);
        // An open annotation is either sent or still to send. On an artifact
        // no session published there is nobody to send to, so nothing is said.
        const unsent = !resolved && !sent && !!this._artifact?.session_id;
        const item = document.createElement('div');
        item.className = 'artifact-annotation' + (resolved ? ' is-resolved' : '') +
            (sent ? ' is-sent' : '') + (unsent ? ' is-unsent' : '') +
            (annotation.id === this._activeAnnotation ? ' is-active' : '');
        item.dataset.annotationId = String(annotation.id);
        item.tabIndex = 0;

        const el = (tag, className, text) => {
            const node = document.createElement(tag);
            if (className) node.className = className;
            if (text !== undefined) node.textContent = text;
            return node;
        };

        const head = el('div', 'artifact-annotation-head');
        head.appendChild(el('span', 'artifact-annotation-number', String(this._annotationNumber(annotation))));
        head.appendChild(el('span', 'artifact-annotation-tag', `v${annotation.version}`));
        const isAnswer = this._isAnswer(annotation);
        if (isAnswer) head.appendChild(el('span', 'artifact-annotation-tag', `answer · ${annotation.question_id}`));
        if (isAnswer ? !this._questions.some(q => q.id === annotation.question_id) : (this._bridgeReady && this._orphaned.has(annotation.id))) {
            const orphan = el('span', 'artifact-annotation-tag is-orphan', 'not in this version');
            orphan.title = isAnswer
                ? 'The version being shown does not ask this question'
                : 'The annotated text or element was not found in the version being shown';
            head.appendChild(orphan);
        } else if (!isAnswer && this._bridgeReady && this._hidden.has(annotation.id)) {
            const hiddenTag = el('span', 'artifact-annotation-tag is-hidden-part', 'in a closed part');
            hiddenTag.title = 'The annotated text or element is in a part of the page that is not shown right now (a closed tab or section)';
            head.appendChild(hiddenTag);
        }
        // The id or data-id of the panel the note was made in.
        const near = !isAnswer && annotation.anchor && typeof annotation.anchor.near === 'string' ? annotation.anchor.near : '';
        if (near) {
            const nearTag = el('span', 'artifact-annotation-tag is-near', near.replace(/^\[data-id="(.*)"\]$/, '$1'));
            nearTag.title = `Made inside ${near}`;
            head.appendChild(nearTag);
        }
        if (annotation.created_at) {
            head.appendChild(el('span', 'artifact-annotation-time', new Date(annotation.created_at).toLocaleString()));
        }
        item.appendChild(head);

        if (annotation.quote) item.appendChild(el('blockquote', 'artifact-annotation-quote', annotation.quote));
        if (isAnswer) {
            // Option labels were written by the agent: text only, like quotes.
            const chosen = (annotation.answer?.options || []).map(o => o.label || o.id).join(', ');
            if (chosen) item.appendChild(el('div', 'artifact-annotation-answer', `→ ${chosen}`));
            if (annotation.body) item.appendChild(el('div', 'artifact-annotation-body', annotation.body));
        } else {
            item.appendChild(el('div', 'artifact-annotation-body', annotation.body));
        }

        if (resolved && (annotation.resolution_note || annotation.resolved_by)) {
            const resolution = el('div', 'artifact-annotation-resolution');
            resolution.appendChild(el('strong', '', `Resolved${annotation.resolved_by ? ' by ' + annotation.resolved_by : ''}`));
            if (annotation.resolution_note) resolution.appendChild(document.createTextNode(annotation.resolution_note));
            item.appendChild(resolution);
        }

        const actions = el('div', 'artifact-annotation-actions');
        if (sent || unsent) actions.appendChild(this._renderDelivery(annotation, el));
        const action = el('button', 'btn btn-secondary btn-sm', resolved ? 'Reopen' : 'Resolve');
        action.type = 'button';
        action.addEventListener('click', (e) => {
            e.stopPropagation();
            this._changeAnnotation(annotation, resolved ? 'reopen' : 'resolve');
        });
        actions.appendChild(action);
        item.appendChild(actions);

        const activate = () => this._activateAnnotation(annotation.id);
        item.addEventListener('click', activate);
        item.addEventListener('keydown', (e) => {
            if (e.key === 'Enter' && e.target === item) activate();
        });
        return item;
    }

    // The "sent to agent" state of one annotation: when it was sent and to
    // which session, or that it has not been sent yet. Both come from the
    // server, so they are the same after a reload.
    _renderDelivery(annotation, el) {
        const delivery = el('div', 'artifact-annotation-delivery ' + (this._isSent(annotation) ? 'is-sent' : 'is-unsent'));
        if (!this._isSent(annotation)) {
            delivery.appendChild(el('span', 'artifact-annotation-delivery-mark', '○'));
            delivery.appendChild(el('span', '', 'Not sent to agent'));
            delivery.title = 'The agent has not been told about this annotation. Use Send to agent.';
            return delivery;
        }
        const when = ArtifactViewer.formatSentTime(annotation.sent_at);
        const session = annotation.sent_session_id || '';
        delivery.appendChild(el('span', 'artifact-annotation-delivery-mark', '✓'));
        delivery.appendChild(el('span', '', `Sent to agent${when ? ` · ${when}` : ''}`));
        if (session) delivery.appendChild(el('span', 'artifact-annotation-delivery-session', `session ${ArtifactViewer.shortSessionId(session)}`));
        const fullWhen = new Date(annotation.sent_at);
        delivery.title = `Sent to the agent${isNaN(fullWhen) ? '' : ` on ${fullWhen.toLocaleString()}`}${session ? `, session ${session}` : ''}`;
        return delivery;
    }

    // ---- Questions and answers ----

    async _loadQuestions() {
        if (!this._artifact || !this._version) return;
        const artifactId = this._artifact.id;
        const version = this._version;
        const read = ++this._questionReads;
        let questions = [];
        try {
            const view = await this._api('GET', `/api/artifacts/${encodeURIComponent(artifactId)}/questions?v=${version}`);
            questions = Array.isArray(view?.questions) ? view.questions : [];
        } catch (e) {
            console.error('ArtifactViewer: failed to load questions', e);
        }
        if (!this._artifact || this._artifact.id !== artifactId || this._version !== version) return;
        if (read !== this._questionReads) return; // the version was left and shown again
        this._questions = questions;
        this._restorePending();
        this._renderPanel();
        this._pushAnswersToFrame();
    }

    _question(id) {
        return this._questions.find(q => q.id === id) || null;
    }

    _savedAnswer(questionId) {
        return this._annotations.find(a => this._isAnswer(a) && a.status !== 'resolved' && a.question_id === questionId) || null;
    }

    // What a question's answer is right now: a choice waiting for confirmation
    // ('pending'), the saved open answer ('saved'), or nothing ('none').
    _answerState(question) {
        const pending = this._pending.get(question.id);
        if (pending) return { kind: 'pending', options: pending.options, text: pending.text, comment: pending.comment };
        const saved = this._savedAnswer(question.id);
        if (!saved) return { kind: 'none', options: [], text: '', comment: '' };
        const declared = new Set((question.options || []).map(o => o.id));
        const options = (saved.answer?.options || []).map(o => o.id).filter(id => declared.has(id));
        const isText = question.type === 'text';
        return { kind: 'saved', options, text: isText ? saved.body || '' : '', comment: isText ? '' : saved.body || '', version: saved.version, sentAt: saved.sent_at || '' };
    }

    // Stages a change to one answer. Nothing is saved until the user confirms.
    _stage(questionId, change, { rerender = true } = {}) {
        const question = this._question(questionId);
        if (!question) return;
        const current = this._answerState(question);
        const next = {
            options: change.options !== undefined ? change.options : current.options.slice(),
            text: change.text !== undefined ? change.text : current.text,
            comment: change.comment !== undefined ? change.comment : current.comment,
        };
        this._pending.set(questionId, next);
        this._dropRedundantPending();
        this._savePending();
        if (rerender) this._renderPanel(); else this._renderPendingChrome();
        this._pushAnswersToFrame();
    }

    // A staged answer equal to the saved one (or empty with nothing saved) is
    // not a change. It stays while it is being typed: more text may follow, and
    // the saved one may change. So it does while it is being written: the
    // saved one is about to be another.
    _dropRedundantPending() {
        for (const [questionId, pending] of [...this._pending]) {
            if (questionId === this._editing || this._writing?.has(questionId)) continue;
            const question = this._question(questionId);
            if (!question) { this._pending.delete(questionId); continue; }
            const saved = this._savedAnswer(questionId);
            const savedOptions = saved ? (saved.answer?.options || []).map(o => o.id) : [];
            const savedBody = saved ? saved.body || '' : '';
            const pendingBody = (question.type === 'text' ? pending.text : pending.comment).trim();
            const sameOptions = pending.options.length === savedOptions.length && pending.options.every(id => savedOptions.includes(id));
            const empty = pending.options.length === 0 && pendingBody === '';
            if ((saved && sameOptions && pendingBody === savedBody.trim()) || (!saved && empty)) this._pending.delete(questionId);
        }
    }

    // The answer being typed is compared with the saved one like the others.
    _endTyping() {
        this._editing = '';
        this._dropRedundantPending();
        this._savePending();
        this._pushAnswersToFrame();
    }

    // Staged answers survive closing the viewer or reloading the page (they are
    // kept in this page's session storage, per artifact version).
    _pendingKey() {
        return this._artifact && this._version ? `openpoet.artifact.pending.${this._artifact.id}.v${this._version}` : '';
    }

    _savePending() {
        const key = this._pendingKey();
        // Until the questions of this version are loaded, its staged answers are
        // still only in the storage.
        if (!key || this._questions.length === 0) return;
        try {
            if (this._pending.size === 0) sessionStorage.removeItem(key);
            else sessionStorage.setItem(key, JSON.stringify([...this._pending]));
        } catch { /* storage unavailable: staged answers live for this view only */ }
    }

    _restorePending() {
        this._pending = new Map();
        const key = this._pendingKey();
        if (!key) return;
        let stored = [];
        try { stored = JSON.parse(sessionStorage.getItem(key) || '[]'); } catch { stored = []; }
        if (!Array.isArray(stored)) return;
        for (const entry of stored) {
            if (!Array.isArray(entry) || typeof entry[0] !== 'string') continue;
            const question = this._question(entry[0]);
            if (!question) continue;
            const declared = new Set((question.options || []).map(o => o.id));
            const value = entry[1] || {};
            this._pending.set(question.id, {
                options: Array.isArray(value.options) ? value.options.filter(id => declared.has(id)) : [],
                text: typeof value.text === 'string' ? value.text.slice(0, 4000) : '',
                comment: typeof value.comment === 'string' ? value.comment.slice(0, 4000) : '',
            });
        }
        this._dropRedundantPending();
    }

    // A choice clicked inside the frame. The message comes from agent-written
    // content, so it only ever selects among what the server says this version
    // declares, and it is staged, not saved: the user confirms in this page.
    _onAnswerIntent(data) {
        const now = Date.now();
        if (now - this._intentWindow.at > 1000) this._intentWindow = { at: now, count: 0 };
        if (++this._intentWindow.count > 40) return; // a script, not a person
        if (typeof data.question !== 'string' || data.question.length > 64) return;
        if (data.option !== undefined && typeof data.option !== 'string') return;
        const question = this._question(data.question);
        if (!question) return;
        const hasOption = typeof data.option === 'string' && data.option !== '';
        if (!hasOption || question.type === 'text') {
            // Something to type: that happens here, in the panel.
            this._reviewAnswers(question.id, { focusInput: true });
            return;
        }
        if (data.option.length > 64 || !(question.options || []).some(o => o.id === data.option)) return;
        const current = this._answerState(question).options;
        let options;
        if (question.type === 'multi') {
            options = current.includes(data.option) ? current.filter(id => id !== data.option) : [...current, data.option];
        } else {
            options = [data.option];
        }
        this._activeQuestion = question.id;
        // Only this question's card is brought up to date.
        this._stage(question.id, { options }, { rerender: false });
        this._syncQuestionCard(question.id);
    }

    // Brings a card up to date in place. Its controls are never replaced: the
    // user may be typing in one, and a new field has no cursor, closes a phone's
    // keyboard and breaks an accent being composed.
    _syncQuestionCard(questionId) {
        const question = this._question(questionId);
        const card = [...(this.answersEl?.children || [])].find(node => node.dataset?.questionId === questionId);
        if (!question || !card) return;
        const state = this._answerState(question);
        for (const input of card.querySelectorAll('.artifact-question-options input')) {
            input.checked = state.options.includes(input.value);
        }
        // What is typed is staged at every keystroke, so a field differs from
        // the state only when the answer changed elsewhere (another tab, a
        // discard).
        const field = card.querySelector('textarea');
        const body = question.type === 'text' ? state.text : state.comment;
        if (field && field.value !== body) field.value = body;
        this._decorateQuestionCard(card, state);
    }

    // Opens the Answers tab, optionally on one question.
    _reviewAnswers(questionId = '', { focusInput = false } = {}) {
        if (this._questions.length === 0) return;
        if (questionId) this._activeQuestion = questionId;
        this._tab = 'answers';
        this._notice = null;
        this._setPanelOpen(true);
        this._renderPanel();
        this._pushToFrame();
        if (!questionId) return;
        const card = [...(this.answersEl?.children || [])].find(node => node.dataset?.questionId === questionId);
        card?.scrollIntoView({ block: 'nearest' });
        if (focusInput) card?.querySelector('textarea')?.focus();
    }

    // The "N answers to confirm" bar over the artifact and the Confirm button.
    _renderPendingChrome() {
        const pending = this._pending.size;
        if (this.pendingBarEl) {
            // The bar is the way into the panel; with the Answers tab already
            // open the Confirm button is in view.
            const panelOnAnswers = !this.panelEl.classList.contains('hidden') && this._tab === 'answers';
            this.pendingBarEl.classList.toggle('hidden', pending === 0 || panelOnAnswers);
            this.pendingTextEl.textContent = `${pending} answer${pending === 1 ? '' : 's'} to confirm`;
        }
        if (this.confirmBtn) {
            this.confirmBtn.classList.toggle('hidden', pending === 0);
            this.confirmBtn.disabled = !!this._writing;
            this.confirmBtn.textContent = `Confirm ${pending} answer${pending === 1 ? '' : 's'}`;
        }
        if (this.countAnswersEl) {
            const answered = this._questions.filter(q => this._answerState(q).kind !== 'none').length;
            this.countAnswersEl.textContent = `${answered}/${this._questions.length}`;
        }
        for (const card of this.answersEl?.children || []) {
            const question = this._question(card.dataset?.questionId || '');
            if (question) this._decorateQuestionCard(card, this._answerState(question));
        }
    }

    _decorateQuestionCard(card, state) {
        card.classList.toggle('is-pending', state.kind === 'pending');
        card.classList.toggle('is-active', card.dataset.questionId === this._activeQuestion);
        const chip = card.querySelector('.artifact-question-state');
        if (chip) {
            chip.textContent = state.kind === 'pending' ? 'to confirm' : (state.kind === 'saved' ? 'answered' : 'not answered');
            chip.classList.toggle('is-pending', state.kind === 'pending');
            chip.classList.toggle('is-answered', state.kind === 'saved');
        }
        // A saved answer also says whether the agent was told about it.
        const sentChip = card.querySelector('.artifact-question-sent');
        if (sentChip) {
            const show = state.kind === 'saved' && !!this._artifact?.session_id;
            const when = show && state.sentAt ? ArtifactViewer.formatSentTime(state.sentAt) : '';
            sentChip.hidden = !show;
            sentChip.textContent = !show ? '' : (state.sentAt ? `✓ sent to agent${when ? ` · ${when}` : ''}` : '○ not sent to agent');
            sentChip.classList.toggle('is-sent', show && !!state.sentAt);
            sentChip.classList.toggle('is-unsent', show && !state.sentAt);
        }
        const discard = card.querySelector('[data-action="discard"]');
        if (discard) discard.hidden = state.kind !== 'pending';
        const withdraw = card.querySelector('[data-action="withdraw"]');
        if (withdraw) {
            withdraw.hidden = state.kind !== 'saved';
            withdraw.disabled = !!this._writing;
        }
    }

    // The questions of this version as native controls of this page. Prompts
    // and labels were written by the agent: they are set as text. The cards are
    // built once for the questions of a version and then only brought up to date.
    _renderAnswers() {
        if (!this.answersEl) return;
        const wanted = JSON.stringify([this._artifact?.id, this._version, this._questions]);
        if (wanted === this._drawnQuestions) {
            for (const question of this._questions) this._syncQuestionCard(question.id);
            return;
        }
        this._drawnQuestions = wanted;
        this._editing = '';
        this.answersEl.innerHTML = '';
        const el = (tag, className, text) => {
            const node = document.createElement(tag);
            if (className) node.className = className;
            if (text !== undefined) node.textContent = text;
            return node;
        };
        this._questions.forEach((question, index) => {
            const state = this._answerState(question);
            const card = el('div', 'artifact-question');
            card.dataset.questionId = question.id;

            const head = el('div', 'artifact-question-head');
            head.appendChild(el('span', 'artifact-question-id', question.id));
            head.appendChild(el('span', 'artifact-question-state'));
            head.appendChild(el('span', 'artifact-question-sent'));
            card.appendChild(head);
            card.appendChild(el('div', 'artifact-question-prompt', question.prompt));

            if (question.type !== 'text') {
                const options = el('div', 'artifact-question-options');
                options.setAttribute('role', question.type === 'multi' ? 'group' : 'radiogroup');
                options.setAttribute('aria-label', question.prompt);
                for (const option of question.options || []) {
                    const label = el('label', 'artifact-question-option');
                    const input = document.createElement('input');
                    input.type = question.type === 'multi' ? 'checkbox' : 'radio';
                    input.name = `artifact-question-${index}`;
                    input.value = option.id;
                    input.checked = state.options.includes(option.id);
                    input.addEventListener('change', () => {
                        const chosen = [...options.querySelectorAll('input')].filter(i => i.checked).map(i => i.value);
                        this._activeQuestion = question.id;
                        this._stage(question.id, { options: chosen }, { rerender: false });
                    });
                    label.appendChild(input);
                    label.appendChild(el('span', '', option.label));
                    options.appendChild(label);
                }
                card.appendChild(options);
            }
            if (question.type === 'text' || question.comment) {
                const isText = question.type === 'text';
                const input = document.createElement('textarea');
                input.rows = 2;
                input.maxLength = 4000;
                input.placeholder = isText ? 'Your answer' : 'Comment (optional)';
                input.setAttribute('aria-label', isText ? `Answer to: ${question.prompt}` : `Comment on: ${question.prompt}`);
                input.value = isText ? state.text : state.comment;
                // Typing must not rebuild the panel under the cursor.
                input.addEventListener('input', () => {
                    this._activeQuestion = question.id;
                    this._editing = question.id;
                    this._stage(question.id, isText ? { text: input.value } : { comment: input.value }, { rerender: false });
                });
                input.addEventListener('blur', () => {
                    // Another window took the focus: the cursor is still here.
                    if (document.activeElement === input || this._editing !== question.id) return;
                    this._endTyping();
                    this._syncQuestionCard(question.id);
                    this._renderPendingChrome();
                });
                card.appendChild(input);
            }

            const actions = el('div', 'artifact-question-actions');
            const discard = el('button', 'btn btn-secondary btn-sm', 'Discard change');
            discard.type = 'button';
            discard.dataset.action = 'discard';
            discard.addEventListener('click', () => {
                this._pending.delete(question.id);
                this._savePending();
                if (this._editing === question.id) this._editing = '';
                this._renderPanel();
                this._pushAnswersToFrame();
            });
            const withdraw = el('button', 'btn btn-secondary btn-sm', 'Withdraw answer');
            withdraw.type = 'button';
            withdraw.dataset.action = 'withdraw';
            withdraw.addEventListener('click', () => this._withdrawAnswer(question.id));
            actions.appendChild(discard);
            actions.appendChild(withdraw);
            card.appendChild(actions);

            this._decorateQuestionCard(card, state);
            this.answersEl.appendChild(card);
        });
    }

    // Saves or withdraws answers. One write at a time: the buttons are disabled
    // meanwhile, the fields are not. sent has the questions written, each with
    // what was staged for it: only that is forgotten after. Every change stages a
    // new object, so another one was typed while the request ran and is still to
    // confirm. Returns the error, or null; the caller redraws the panel.
    async _writeAnswers(method, suffix, sent, body) {
        const artifactId = this._artifact.id;
        const key = this._pendingKey();
        const replaced = new Set([...sent.keys()].map(questionId => this._savedAnswer(questionId)?.id));
        let error = null;
        this._writing = sent;
        this._renderPendingChrome();
        try {
            const saved = await this._api(method, `/api/artifacts/${encodeURIComponent(artifactId)}/answers${suffix}`, body);
            if (method === 'PUT' && !Array.isArray(saved)) throw new Error('unexpected response');
            if (this._artifact?.id === artifactId) this._showWritten(replaced, method === 'PUT' ? saved : []);
            for (const [questionId, pending] of sent) {
                if (this._pending.get(questionId) === pending) this._pending.delete(questionId);
            }
            this._forgetStored(key, sent);
        } catch (e) {
            error = e;
        }
        // The reads under way may be from before the write, which may have reached
        // the server even if it failed here.
        if (this._artifact?.id === artifactId) this._readShown = this._reads;
        if (error) await this._loadAnnotations();
        this._writing = null;
        if (!error) this._dropRedundantPending();
        this._savePending();
        this._pushToFrame();
        return error;
    }

    // Puts the answers the server stored in the place of the ones (ids) known when
    // the write began.
    _showWritten(replaced, saved) {
        const stored = new Map(saved.map(a => [a.id, a]));
        const kept = this._annotations.filter(a => stored.has(a.id) || !replaced.has(a.id));
        const added = saved.filter(a => !kept.some(k => k.id === a.id));
        this._annotations = [...kept.map(a => stored.get(a.id) || a), ...added];
    }

    // Takes what was saved out of the drafts stored for the version it was
    // written for, which may not be the one shown by now: it would come back
    // there and replace a newer answer.
    _forgetStored(key, sent) {
        try {
            const kept = JSON.parse(sessionStorage.getItem(key) || '[]')
                .filter(([questionId, draft]) => JSON.stringify(draft) !== JSON.stringify(sent.get(questionId)));
            if (kept.length === 0) sessionStorage.removeItem(key);
            else sessionStorage.setItem(key, JSON.stringify(kept));
        } catch { /* storage unavailable: nothing was kept there */ }
    }

    // Saves every staged answer. This click, in this page, is what makes an
    // answer the user's: nothing the frame says is stored before it.
    async _confirmAnswers() {
        // Confirming ends the typing, also where a button takes no focus (Safari).
        this._endTyping();
        if (!this._artifact || this._pending.size === 0) return this._renderPanel();
        const answers = [];
        for (const [questionId, pending] of this._pending) {
            const question = this._question(questionId);
            if (!question) continue;
            if (question.type === 'text') {
                if (!pending.text.trim()) return this._answerProblem(question, 'needs an answer');
                answers.push({ question: questionId, text: pending.text.trim() });
            } else {
                if (pending.options.length === 0) return this._answerProblem(question, 'needs an option');
                answers.push({ question: questionId, options: pending.options, comment: pending.comment.trim() });
            }
        }
        if (answers.length === 0) return;
        const error = await this._writeAnswers('PUT', '', new Map(this._pending), { version: this._version, answers });
        if (error) console.error('ArtifactViewer: failed to save answers', error);
        this._notice = error
            ? { text: `The answers could not be saved: ${error.message}`, error: true }
            : { text: `${answers.length} answer${answers.length === 1 ? '' : 's'} saved. Use Send to agent to tell the session.`, error: false };
        this._renderPanel();
        this._loadAnnotations();
    }

    _answerProblem(question, problem) {
        this._activeQuestion = question.id;
        this._notice = { text: `Question ${question.id} ${problem}. Complete it or discard the change.`, error: true };
        this._renderPanel();
        [...(this.answersEl?.children || [])].find(node => node.dataset?.questionId === question.id)?.scrollIntoView({ block: 'nearest' });
    }

    async _withdrawAnswer(questionId) {
        if (!this._artifact) return;
        const error = await this._writeAnswers('DELETE', `/${encodeURIComponent(questionId)}`, new Map([[questionId, null]]));
        if (error) {
            console.error('ArtifactViewer: failed to withdraw answer', error);
            this._notice = { text: `The answer could not be withdrawn: ${error.message}`, error: true };
        }
        this._renderPanel();
        this._loadAnnotations();
    }
}

/**
 * Returns a bounded copy of an anchor reported by the frame, or null when it
 * is not a usable anchor. The server validates again; this keeps junk from
 * reaching the composer.
 */
ArtifactViewer.sanitizeAnchor = function (anchor) {
    if (!anchor || typeof anchor !== 'object') return null;
    const text = (value, limit) => (typeof value === 'string' ? value.slice(0, limit) : '');
    const selector = text(anchor.selector, 1000);
    // The id or data-id of the panel the anchor sits in, in its one known form.
    const near = /^(#[A-Za-z][\w.:-]{0,79}|\[data-id="[\w.:-]{1,80}"\])$/.test(text(anchor.near, 120)) ? text(anchor.near, 120) : '';
    if (anchor.type === 'text') {
        const exact = text(anchor.exact, 2000);
        if (!exact.trim()) return null;
        const clean = { type: 'text', selector, exact, prefix: text(anchor.prefix, 200), suffix: text(anchor.suffix, 200) };
        if (near) clean.near = near;
        if (Number.isInteger(anchor.start) && Number.isInteger(anchor.end) && anchor.start >= 0 && anchor.end >= anchor.start) {
            clean.start = anchor.start;
            clean.end = anchor.end;
        }
        return clean;
    }
    if (anchor.type === 'element') {
        if (!selector) return null;
        const clean = { type: 'element', selector, tag: text(anchor.tag, 40).toLowerCase(), label: text(anchor.label, 300) };
        if (near) clean.near = near;
        return clean;
    }
    return null;
};

/** The first block of a session id: how a session is named in short. */
ArtifactViewer.shortSessionId = function (sessionId) {
    return String(sessionId || '').split('-')[0].slice(0, 12);
};

/**
 * When an annotation was sent, for a line of the panel: the time for today,
 * the date and the time otherwise. Empty when the value is not a date.
 */
ArtifactViewer.formatSentTime = function (value, now = new Date()) {
    if (!value) return '';
    const date = new Date(value);
    if (isNaN(date)) return '';
    const time = { hour: '2-digit', minute: '2-digit' };
    return date.toDateString() === now.toDateString()
        ? date.toLocaleTimeString([], time)
        : date.toLocaleString([], { day: '2-digit', month: '2-digit', ...time });
};

/**
 * Why a "Send to agent" request failed, as a sentence for the panel: what the
 * server answered ("Session is not running"), or that it did not answer.
 */
ArtifactViewer.sendFailureReason = function (error) {
    if (!error?.status) return 'OpenPoet could not be reached.';
    const message = String(error.message || `HTTP ${error.status}`).replace(/[.\s]+$/, '');
    return `${message}.`;
};

/** Ids of this form in document listings, cards and URLs are artifacts. */
ArtifactViewer.ID_PREFIX = 'artifact:';

document.addEventListener('DOMContentLoaded', () => {
    window.artifactViewer = new ArtifactViewer();
});
